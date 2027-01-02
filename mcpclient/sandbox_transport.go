package mcpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

const (
	defaultNativeTerminateDuration = 5 * time.Second
	defaultNativeKillDuration      = 5 * time.Second
	nativeStderrLimit              = 16 * 1024
)

var errSandboxedSubprocessHang = errors.New("mcpclient: sandboxed stdio subprocess did not exit after forced kill")

// stdioProcessHandle is the process lifecycle surface nativeStdioConn manages.
// *agenttools.StdioProcess satisfies it in production; tests inject fake
// handles to exercise timeout and StdioWaitError combinations hermetically.
type stdioProcessHandle interface {
	PID() int
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Stderr() []byte
	StderrTruncated() bool
	Terminate() error
	Kill() error
	Wait() error
}

var _ stdioProcessHandle = (*agenttools.StdioProcess)(nil)

// sandboxProvenanceSentinel is a package-private token stamped only onto
// adapterSandboxBinding values built by newAdapterSandboxBinding. Zero-valued
// structs and external wrappers cannot forge it.
type sandboxProvenance struct{ _ [0]func() }

var sandboxProvenanceToken = new(sandboxProvenance)

// adapterSandboxBinding records the verified confinement provenance of an
// mcpclient-built sandboxed stdio tool adapter.
type adapterSandboxBinding struct {
	provenance        *sandboxProvenance
	workspaceRoot     string
	policy            agenttools.SandboxConfig
	workspaceWritable bool
}

func newAdapterSandboxBinding(workspaceRoot string, policy agenttools.SandboxConfig, workspaceWritable bool) *adapterSandboxBinding {
	return &adapterSandboxBinding{
		provenance:        sandboxProvenanceToken,
		workspaceRoot:     workspaceRoot,
		policy:            policy.Clone(),
		workspaceWritable: workspaceWritable,
	}
}

// IsSandboxedTool reports whether tool is a concrete mcpclient-built read-only
// sandboxed stdio tool adapter bound to the exact canonical workspace root and
// normalized native sandbox policy cfg.
//
// It performs no filesystem I/O or availability probes, fails closed on host
// or invalid policies, and rejects nil values, opaque wrappers, HTTP tools,
// unconfined host stdio tools, writable-workspace bindings, and mismatched
// roots or policies.
func IsSandboxedTool(tool agent.Tool, cfg agenttools.SandboxConfig, root string) bool {
	if root == "" {
		return false
	}
	a, ok := tool.(*toolAdapter)
	if !ok || a == nil || a.caller == nil || a.prefixedName == "" || a.remoteName == "" {
		return false
	}
	b := a.sandbox
	if b == nil || b.provenance != sandboxProvenanceToken || b.workspaceWritable {
		return false
	}
	if b.workspaceRoot != root {
		return false
	}
	// Reject host policies even if both sides pass SandboxConfig{}.
	if agenttools.SandboxPolicyEqual(cfg, agenttools.SandboxConfig{}) ||
		agenttools.SandboxPolicyEqual(b.policy, agenttools.SandboxConfig{}) {
		return false
	}
	return agenttools.SandboxPolicyEqual(b.policy, cfg)
}

// canonicalizeSandboxConfig validates and canonicalizes a non-host native
// SandboxConfig without running availability probes, verifying parity with
// agenttools.SandboxPolicyEqual. Every failure wraps agenttools.ErrSandboxPolicy.
func canonicalizeSandboxConfig(cfg agenttools.SandboxConfig) (agenttools.SandboxConfig, error) {
	if !agenttools.SandboxPolicyEqual(cfg, cfg) {
		return agenttools.SandboxConfig{}, fmt.Errorf("mcpclient: invalid sandbox policy: %w", agenttools.ErrSandboxPolicy)
	}
	if agenttools.SandboxPolicyEqual(cfg, agenttools.SandboxConfig{}) {
		return agenttools.SandboxConfig{}, fmt.Errorf("mcpclient: native sandbox runtime required: %w", agenttools.ErrSandboxPolicy)
	}
	c := cfg.Clone()
	if c.CPULimit == 0 {
		c.CPULimit = 0
	}
	slices.Sort(c.DropCaps)
	c.DropCaps = slices.Compact(c.DropCaps)
	slices.Sort(c.ReadOnlyRoots)
	c.ReadOnlyRoots = slices.Compact(c.ReadOnlyRoots)
	slices.SortFunc(c.Env, func(a, b agenttools.SandboxEnv) int {
		return strings.Compare(a.Name, b.Name)
	})
	slices.Sort(c.TempEnv)
	c.TempEnv = slices.Compact(c.TempEnv)
	if !agenttools.SandboxPolicyEqual(c, cfg) {
		return agenttools.SandboxConfig{}, fmt.Errorf("mcpclient: sandbox policy canonicalization mismatch: %w", agenttools.ErrSandboxPolicy)
	}
	return c, nil
}

// renderMCPSandboxView formats a stdio connection's confinement posture as a
// single control-free line for ConnectionView.Sandbox and Inspection.String.
// Unconfined host stdio renders as "unconfined".
func renderMCPSandboxView(cfg *agenttools.SandboxConfig) string {
	if cfg == nil {
		return "unconfined"
	}
	norm, err := canonicalizeSandboxConfig(*cfg)
	if err != nil {
		norm = cfg.Clone()
	}
	network := "denied"
	if norm.Runtime == agenttools.SandboxRuntimeBwrap {
		network = "ip-denied"
	}
	if norm.AllowNetwork {
		network = "allowed"
	}
	memory, cpu, caps := "none", "none", "[]"
	if norm.MemoryCapMB > 0 {
		memory = fmt.Sprintf("%dMiB", norm.MemoryCapMB)
		if norm.Runtime == agenttools.SandboxRuntimeBwrap {
			memory += "/process"
		}
	}
	if norm.CPULimit > 0 {
		cpu = strconv.FormatFloat(norm.CPULimit, 'g', -1, 64)
	}
	if len(norm.DropCaps) > 0 {
		caps = quoteSandboxList(norm.DropCaps)
	}
	line := fmt.Sprintf(
		"runtime=%s workspace=ro network=%s memory_cap=%s cpu_limit=%s drop_caps=%s",
		strconv.QuoteToGraphic(string(norm.Runtime)), network, memory, cpu, caps,
	)
	if norm.Runtime == agenttools.SandboxRuntimeSeatbelt || norm.Runtime == agenttools.SandboxRuntimeBwrap {
		line += " temp=private"
	}
	if len(norm.ReadOnlyRoots) > 0 {
		line += " read_only_roots=" + quoteSandboxList(norm.ReadOnlyRoots)
	}
	if norm.DeveloperDirectory != "" {
		line += " developer_directory=" + strconv.QuoteToGraphic(norm.DeveloperDirectory)
	}
	if env := norm.EffectiveEnv("<private temp>"); len(env) > 0 {
		line += " env=" + quoteSandboxList(env)
	}
	return line
}

func quoteSandboxList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = strconv.QuoteToGraphic(s)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

// nativeStdioTransport launches a sandboxed MCP stdio server via
// agenttools.StdioProcessLauncher and frames newline-delimited JSON-RPC over
// stdin/stdout using gomcp.IOTransport with manager-independent process
// shutdown and reaping.
type nativeStdioTransport struct {
	launcher          *agenttools.StdioProcessLauncher
	spec              agenttools.StdioProcessSpec
	terminateDuration time.Duration
	killDuration      time.Duration
	onStart           func(pid int) // test-only hook observing host PID at spawn
}

type nativeConnectResult struct {
	conn gomcp.Connection
	ctrl *nativeStdioConn
}

func (t *nativeStdioTransport) connectOwned(ctx context.Context) (nativeConnectResult, error) {
	spec := t.spec
	if spec.StderrLimit <= 0 {
		spec.StderrLimit = nativeStderrLimit
	}
	proc, err := t.launcher.Start(ctx, spec)
	if err != nil {
		return nativeConnectResult{}, err
	}
	if t.onStart != nil {
		t.onStart(proc.PID())
	}
	ctrl := newNativeStdioConn(proc, t.launcher.Config().Runtime, t.terminateDuration, t.killDuration)
	ctrl.watchSetup(ctx)

	ioTr := &gomcp.IOTransport{
		Reader: &nativeStdioReader{ctrl: ctrl},
		Writer: &nativeStdioWriter{ctrl: ctrl},
	}
	conn, err := ioTr.Connect(ctx)
	if err != nil {
		_ = ctrl.close()
		return nativeConnectResult{}, err
	}
	return nativeConnectResult{conn: conn, ctrl: ctrl}, nil
}

func (t *nativeStdioTransport) Connect(ctx context.Context) (gomcp.Connection, error) {
	res, err := t.connectOwned(ctx)
	if err != nil {
		return nil, err
	}
	return res.conn, nil
}

type nativeStdioConn struct {
	proc              stdioProcessHandle
	runtime           agenttools.SandboxRuntime
	terminateDuration time.Duration
	killDuration      time.Duration

	admitOnce     sync.Once
	setupAdmitted chan struct{}
	setupDone     chan struct{}
	setupCanceled atomic.Bool

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

func newNativeStdioConn(proc stdioProcessHandle, runtime agenttools.SandboxRuntime, terminateDuration, killDuration time.Duration) *nativeStdioConn {
	if terminateDuration <= 0 {
		terminateDuration = defaultNativeTerminateDuration
	}
	if killDuration <= 0 {
		killDuration = defaultNativeKillDuration
	}
	return &nativeStdioConn{
		proc:              proc,
		runtime:           runtime,
		terminateDuration: terminateDuration,
		killDuration:      killDuration,
		setupAdmitted:     make(chan struct{}),
	}
}

// watchSetup tears down the process if setupCtx ends before admitSetup
// promotes the connection to a live session. This unblocks any SDK Write or
// cancellation Notify blocked on a full stdin pipe inside Client.Connect.
func (c *nativeStdioConn) watchSetup(setupCtx context.Context) {
	if setupCtx == nil {
		return
	}
	c.setupDone = make(chan struct{})
	go func() {
		defer close(c.setupDone)
		select {
		case <-setupCtx.Done():
			c.setupCanceled.Store(true)
			_ = c.close()
		case <-c.setupAdmitted:
		}
	}()
}

func (c *nativeStdioConn) wasSetupCanceled() bool {
	return c.setupCanceled.Load()
}

// admitSetup detaches the connection from its setup context and waits for the
// setup watcher goroutine to exit so later cancellation of setupCtx cannot
// affect the admitted session.
func (c *nativeStdioConn) admitSetup() {
	c.admitOnce.Do(func() { close(c.setupAdmitted) })
	if c.setupDone != nil {
		<-c.setupDone
	}
}

func (c *nativeStdioConn) isClosed() bool {
	return c.closed.Load()
}

func (c *nativeStdioConn) close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		c.admitOnce.Do(func() { close(c.setupAdmitted) })

		var stdinErr error
		if stdin := c.proc.Stdin(); stdin != nil {
			if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				stdinErr = err
			}
		}

		waitCh := make(chan error, 1)
		go func() {
			waitCh <- c.proc.Wait()
		}()

		await := func(d time.Duration) (error, bool) {
			timer := time.NewTimer(d)
			defer timer.Stop()
			select {
			case err := <-waitCh:
				return err, true
			case <-timer.C:
				return nil, false
			}
		}

		var waitErr, termErr, killErr error
		var exited bool
		if waitErr, exited = await(c.terminateDuration); !exited {
			termErr = c.proc.Terminate()
			if c.runtime == agenttools.SandboxRuntimeSeatbelt && termErr == nil {
				// macOS Seatbelt delivers graceful process-group SIGTERM; wait
				// one grace window before escalating to SIGKILL.
				waitErr, exited = await(c.terminateDuration)
			}
			if !exited {
				if c.runtime == agenttools.SandboxRuntimeSeatbelt {
					killErr = c.proc.Kill()
				}
				if waitErr, exited = await(c.killDuration); !exited && c.runtime != agenttools.SandboxRuntimeSeatbelt {
					// Linux Bubblewrap's Terminate already triggers forced
					// PID-namespace teardown; issue Kill idempotently if still
					// unreaped after killDuration.
					killErr = c.proc.Kill()
					waitErr, exited = await(c.killDuration)
				}
				if !exited {
					waitErr = errSandboxedSubprocessHang
				}
			}
		}

		var stdoutErr error
		if stdout := c.proc.Stdout(); stdout != nil {
			if err := stdout.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				stdoutErr = err
			}
		}

		sigExtra := errors.Join(termErr, killErr)
		var procErr error
		var stdioWaitErr *agenttools.StdioWaitError
		switch {
		case errors.As(waitErr, &stdioWaitErr):
			merged := &agenttools.StdioWaitError{
				ExitErr:    stdioWaitErr.ExitErr,
				ObserveErr: stdioWaitErr.ObserveErr,
				SignalErr:  errors.Join(sigExtra, stdioWaitErr.SignalErr),
				CleanupErr: stdioWaitErr.CleanupErr,
			}
			var exitOnly *exec.ExitError
			hasUnexpectedExit := merged.ExitErr != nil && !errors.As(merged.ExitErr, &exitOnly)
			if merged.NonExitErr() != nil || hasUnexpectedExit {
				procErr = merged
			}
		case waitErr != nil:
			if sigExtra != nil {
				procErr = errors.Join(waitErr, &agenttools.StdioWaitError{SignalErr: sigExtra})
			} else {
				procErr = waitErr
			}
		case sigExtra != nil:
			procErr = &agenttools.StdioWaitError{SignalErr: sigExtra}
		}

		c.closeErr = errors.Join(stdinErr, stdoutErr, procErr)
	})
	return c.closeErr
}

type nativeStdioReader struct{ ctrl *nativeStdioConn }

func (r *nativeStdioReader) Read(p []byte) (int, error) {
	return r.ctrl.proc.Stdout().Read(p)
}

func (r *nativeStdioReader) Close() error {
	return r.ctrl.close()
}

type nativeStdioWriter struct{ ctrl *nativeStdioConn }

func (w *nativeStdioWriter) Write(p []byte) (int, error) {
	return w.ctrl.proc.Stdin().Write(p)
}

func (w *nativeStdioWriter) Close() error {
	// gomcp.IOTransport's rwc.Close() closes Reader then Writer and joins both
	// errors; trigger ctrl.close() for completeness if Writer is ever closed
	// directly, without duplicating closeErr in rwc.Close().
	_ = w.ctrl.close()
	return nil
}

var (
	_ io.ReadCloser  = (*nativeStdioReader)(nil)
	_ io.WriteCloser = (*nativeStdioWriter)(nil)
)
