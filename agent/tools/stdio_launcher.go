package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// MaxStdioStderrLimit is the upper bound on launcher-owned stderr capture
// (StdioProcessSpec.StderrLimit). Zero discards stderr to /dev/null.
const MaxStdioStderrLimit = 64 * 1024

var stdioEnvNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// StdioProcessSpec describes one read-only sandboxed interactive stdio process
// to start. Stdout is always returned as a raw protocol stream on the started
// process. StderrLimit selects launcher-owned stderr handling: 0 discards
// stderr to /dev/null, and positive values (up to MaxStdioStderrLimit) capture
// a bounded prefix without ever blocking process reaping.
type StdioProcessSpec struct {
	Path          string
	Argv          []string
	Dir           string
	WorkspaceRoot string
	Env           []string
	ExeIdentity   os.FileInfo
	StderrLimit   int
}

type stdioStarter interface {
	startStdio(ctx context.Context, rootIdentity os.FileInfo, spec StdioProcessSpec) (*StdioProcess, error)
}

// StdioProcessLauncher validates a native SandboxConfig once (failing closed
// with ErrSandboxPolicy when host, invalid, unsupported, or unavailable) and
// starts read-only interactive stdio processes confined by that frozen policy.
type StdioProcessLauncher struct {
	cfg           SandboxConfig
	workspaceRoot string
	rootIdentity  os.FileInfo
	starter       stdioStarter
}

// NewStdioProcessLauncher constructs a launcher bound to cfg and root. cfg
// must select a native non-host sandbox runtime; there is no host fallback.
// Every policy, availability, or workspace validation failure wraps
// ErrSandboxPolicy.
func NewStdioProcessLauncher(cfg SandboxConfig, root string) (*StdioProcessLauncher, error) {
	normalized, err := normalizeSandboxConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: %w", ErrSandboxPolicy, err)
	}
	if normalized.isHost() {
		return nil, fmt.Errorf("tools: stdio launcher: %w: native sandbox runtime required", ErrSandboxPolicy)
	}
	backend, err := newExecBackend(normalized)
	if err != nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: %w", ErrSandboxPolicy, err)
	}
	canon, err := CanonicalWorkspaceRoot(root)
	if err != nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: %w", ErrSandboxPolicy, err)
	}
	if err := backend.approval.validateWorkspace(canon); err != nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: %w", ErrSandboxPolicy, err)
	}
	rootInfo, err := os.Lstat(canon)
	if err != nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: %w", ErrSandboxPolicy, err)
	}
	if !rootInfo.IsDir() {
		return nil, fmt.Errorf("tools: stdio launcher: %w: workspace root %q is not a directory", ErrSandboxPolicy, canon)
	}
	starter, ok := backend.execBackend.(stdioStarter)
	if !ok {
		return nil, fmt.Errorf("tools: stdio launcher: %w: runtime %q does not support stdio process launch", ErrSandboxPolicy, normalized.Runtime)
	}
	return &StdioProcessLauncher{
		cfg:           normalized,
		workspaceRoot: canon,
		rootIdentity:  rootInfo,
		starter:       starter,
	}, nil
}

// Config returns a deep copy of the launcher's normalized SandboxConfig.
func (l *StdioProcessLauncher) Config() SandboxConfig {
	if l == nil {
		return SandboxConfig{}
	}
	return l.cfg.Clone()
}

// WorkspaceRoot returns the launcher's canonical workspace root.
func (l *StdioProcessLauncher) WorkspaceRoot() string {
	if l == nil {
		return ""
	}
	return l.workspaceRoot
}

// Start launches spec under the launcher's frozen native read-only sandbox
// policy. ctx scopes only admission and process launch; once Start returns,
// the process outlives ctx until closed/terminated and reaped via Wait.
func (l *StdioProcessLauncher) Start(ctx context.Context, spec StdioProcessSpec) (*StdioProcess, error) {
	if l == nil || l.starter == nil {
		return nil, fmt.Errorf("tools: stdio launcher: %w: uninitialized launcher", ErrSandboxPolicy)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec.Argv = slices.Clone(spec.Argv)
	spec.Env = slices.Clone(spec.Env)
	if spec.WorkspaceRoot == "" {
		spec.WorkspaceRoot = l.workspaceRoot
	} else if spec.WorkspaceRoot != l.workspaceRoot {
		return nil, errors.New("tools: stdio process workspace root does not match launcher")
	}
	if err := validateStdioProcessSpec(spec); err != nil {
		return nil, err
	}
	return l.starter.startStdio(ctx, l.rootIdentity, spec)
}

func validateStdioProcessSpec(spec StdioProcessSpec) error {
	if spec.Path == "" || len(spec.Argv) == 0 || spec.Dir == "" {
		return errors.New("tools: stdio process requires a non-empty argv, executable path, and working directory")
	}
	if strings.IndexByte(spec.Path, 0) >= 0 || !posixCleanAbs(spec.Path) {
		return errors.New("tools: stdio process executable path must be a clean absolute POSIX path")
	}
	for i, arg := range spec.Argv {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("tools: stdio process argv[%d] contains NUL byte", i)
		}
	}
	if strings.IndexByte(spec.Dir, 0) >= 0 || !posixCleanAbs(spec.Dir) || !pathCovers(spec.WorkspaceRoot, spec.Dir) {
		return fmt.Errorf("tools: stdio process working directory %q must be canonical and inside workspace %q", spec.Dir, spec.WorkspaceRoot)
	}
	if spec.ExeIdentity == nil {
		return errors.New("tools: stdio process requires executable identity")
	}
	if spec.StderrLimit < 0 || spec.StderrLimit > MaxStdioStderrLimit {
		return fmt.Errorf("tools: stdio process StderrLimit %d must be between 0 and %d", spec.StderrLimit, MaxStdioStderrLimit)
	}
	return nil
}

// verifyStdioWorkingDir checks that dir resolves to itself (no symlinks) and
// names an existing directory inside workspaceRoot.
func verifyStdioWorkingDir(dir, workspaceRoot string) error {
	canonDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("tools: stdio working directory: %w", err)
	}
	if canonDir != dir || !pathCovers(workspaceRoot, canonDir) {
		return fmt.Errorf("tools: stdio working directory %q must be canonical and inside workspace %q", dir, workspaceRoot)
	}
	fi, err := os.Stat(canonDir)
	if err != nil {
		return fmt.Errorf("tools: stdio working directory: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("tools: stdio working directory %q is not a directory", dir)
	}
	return nil
}

// StdioProcess is one live sandboxed interactive stdio process owned by the
// caller. The caller owns closing Stdin and Stdout and calling Wait to reap
// the process and clean up backend resources.
type StdioProcess struct {
	pid       int
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderr    *stdioStderrBuffer
	terminate func() error
	kill      func() error
	wait      func() error
}

// PID returns the managed process group leader's PID on the host.
func (p *StdioProcess) PID() int {
	if p == nil {
		return 0
	}
	return p.pid
}

// Stdin returns the write end of the process's stdin pipe.
func (p *StdioProcess) Stdin() io.WriteCloser {
	if p == nil {
		return nil
	}
	return p.stdin
}

// Stdout returns the read end of the process's stdout pipe.
func (p *StdioProcess) Stdout() io.ReadCloser {
	if p == nil {
		return nil
	}
	return p.stdout
}

// Stderr returns a copy of the bounded stderr bytes captured by the launcher
// so far (or nil if stderr capture was disabled or nothing was written). Safe
// for concurrent use; final after Wait returns.
func (p *StdioProcess) Stderr() []byte {
	if p == nil || p.stderr == nil {
		return nil
	}
	return p.stderr.bytes()
}

// StderrTruncated reports whether stderr output exceeded StdioProcessSpec.StderrLimit.
func (p *StdioProcess) StderrTruncated() bool {
	if p == nil || p.stderr == nil {
		return false
	}
	return p.stderr.wasTruncated()
}

// Terminate requests process termination while the leader is unreaped.
//
// Platform behavior is explicit:
//   - macOS Seatbelt: sends SIGTERM to the managed process group so the child
//     can exit gracefully before an optional Kill escalation.
//   - Linux Bubblewrap (--new-session --unshare-pid --die-with-parent):
//     graceful shutdown is delivered via Stdin EOF; Terminate triggers forced
//     sandbox teardown (PID-namespace kill) because the isolated session cannot
//     receive a graceful process-group SIGTERM through the namespace monitor.
//
// Idempotent after exit/seal. Signal failures other than gone-process errors
// (ESRCH/EPERM) are returned.
func (p *StdioProcess) Terminate() error {
	if p == nil || p.terminate == nil {
		return nil
	}
	return p.terminate()
}

// Kill forces termination of the managed process group (and PID namespace on
// Linux Bubblewrap) while the leader is unreaped. Idempotent after exit/seal.
// Signal failures other than gone-process errors (ESRCH/EPERM) are returned.
func (p *StdioProcess) Kill() error {
	if p == nil || p.kill == nil {
		return nil
	}
	return p.kill()
}

// Wait waits for the process to exit, seals the process group with a final
// SIGKILL while the leader is still unreaped, reaps the leader, finishes any
// bounded stderr drain, and runs backend cleanup (e.g. Seatbelt private temp
// removal). Idempotent; subsequent calls return the first result.
//
// Any failure is returned as *StdioWaitError so callers can inspect ExitErr,
// ObserveErr, SignalErr, and CleanupErr independently without masking cleanup,
// signal, or observation failures behind an expected exit status.
func (p *StdioProcess) Wait() error {
	if p == nil || p.wait == nil {
		return nil
	}
	return p.wait()
}

// StdioWaitError reports one or more failures from StdioProcess.Wait while
// keeping exit status, exit-observation failure, process-group signal failure,
// and backend cleanup failure distinct. Unwrap exposes every non-nil component
// so errors.As / errors.Is still match *exec.ExitError and wrapped causes.
type StdioWaitError struct {
	ExitErr    error
	ObserveErr error
	SignalErr  error
	CleanupErr error
}

// Error formats all non-nil failure components.
func (e *StdioWaitError) Error() string {
	if e == nil {
		return ""
	}
	var parts []string
	if e.ExitErr != nil {
		parts = append(parts, "exit: "+e.ExitErr.Error())
	}
	if e.ObserveErr != nil {
		parts = append(parts, "observe: "+e.ObserveErr.Error())
	}
	if e.SignalErr != nil {
		parts = append(parts, "signal: "+e.SignalErr.Error())
	}
	if e.CleanupErr != nil {
		parts = append(parts, "cleanup: "+e.CleanupErr.Error())
	}
	if len(parts) == 0 {
		return "tools: stdio wait failed"
	}
	return "tools: stdio wait: " + strings.Join(parts, "; ")
}

// Unwrap returns every non-nil component error in fixed order.
func (e *StdioWaitError) Unwrap() []error {
	if e == nil {
		return nil
	}
	var errs []error
	if e.ExitErr != nil {
		errs = append(errs, e.ExitErr)
	}
	if e.ObserveErr != nil {
		errs = append(errs, e.ObserveErr)
	}
	if e.SignalErr != nil {
		errs = append(errs, e.SignalErr)
	}
	if e.CleanupErr != nil {
		errs = append(errs, e.CleanupErr)
	}
	return errs
}

// NonExitErr returns all failures other than ExitErr (observation, signal, and
// cleanup failures), or nil if only ExitErr occurred. Shutdown callers that
// expect a non-zero or signal exit can check NonExitErr so cleanup, signal,
// and observation errors are never masked.
func (e *StdioWaitError) NonExitErr() error {
	if e == nil {
		return nil
	}
	return errors.Join(e.ObserveErr, e.SignalErr, e.CleanupErr)
}

func buildStdioWaitError(exitErr, observeErr, signalErr, cleanupErr error) error {
	if exitErr == nil && observeErr == nil && signalErr == nil && cleanupErr == nil {
		return nil
	}
	return &StdioWaitError{
		ExitErr:    exitErr,
		ObserveErr: observeErr,
		SignalErr:  signalErr,
		CleanupErr: cleanupErr,
	}
}

// classifyStdioReapErr separates a normal non-zero/signal exit (*exec.ExitError)
// from an infrastructure reap failure so Wait never masks a failed reap inside
// ExitErr (where NonExitErr would ignore it).
func classifyStdioReapErr(reapErr error) (exitErr, observeErr error) {
	if reapErr == nil {
		return nil, nil
	}
	var ee *exec.ExitError
	if errors.As(reapErr, &ee) {
		return reapErr, nil
	}
	return nil, fmt.Errorf("reap stdio process: %w", reapErr)
}

// stdioStderrBuffer is the launcher-owned bounded stderr sink. Write always
// consumes every byte and never blocks or fails, so a noisy child can never
// stall process reaping.
type stdioStderrBuffer struct {
	mu        sync.Mutex
	cap       int
	buf       []byte
	truncated bool
}

func (b *stdioStderrBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.cap - len(b.buf); room > 0 {
		if len(p) <= room {
			b.buf = append(b.buf, p...)
		} else {
			b.buf = append(b.buf, p[:room]...)
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *stdioStderrBuffer) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) == 0 {
		return nil
	}
	out := make([]byte, len(b.buf))
	copy(out, b.buf)
	return out
}

func (b *stdioStderrBuffer) wasTruncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// isLoaderControlEnv reports whether name controls dynamic-linker / shared-
// library / libc-loader resolution and must be rejected from sandboxed stdio
// child environments.
func isLoaderControlEnv(name string) bool {
	upper := strings.ToUpper(name)
	if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") || strings.HasPrefix(upper, "RTLD_") {
		return true
	}
	switch upper {
	case "GLIBC_TUNABLES", "GCONV_PATH", "GETCONF_DIR", "HOSTALIASES",
		"LOCPATH", "NLSPATH", "MALLOC_TRACE", "RESOLV_HOST_CONF",
		"LIBPATH", "SHLIB_PATH":
		return true
	}
	return false
}

// filterAbsoluteUnixPath preserves #578 PATH filtering: keep only absolute
// entries (starting with "/") in order, dropping empty and relative entries.
// Returns "" when no absolute entry remains, signaling that PATH must be
// omitted rather than forwarded empty.
func filterAbsoluteUnixPath(list string) string {
	entries := strings.Split(list, ":")
	kept := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.HasPrefix(entry, "/") {
			kept = append(kept, entry)
		}
	}
	return strings.Join(kept, ":")
}

// mergeStdioEnv enforces one explicit environment merge policy across both
// Seatbelt and Bubblewrap:
//   - Rejects malformed entries, invalid names, NUL bytes, and duplicates
//     (never echoing values or malformed raw strings in errors).
//   - Treats TMPDIR and every SandboxConfig.EffectiveEnv name as backend-owned
//     and rejects any conflicting explicit addition.
//   - Rejects dynamic-loader control variables (LD_*, DYLD_*, etc.).
//   - Applies #578 PATH filtering (drops empty/relative entries; omits PATH if
//     no absolute entry remains).
//   - Appends backend-owned TMPDIR and cfg.EffectiveEnv(privateTemp) and sorts
//     deterministically by variable name. Always returns a non-nil slice.
func mergeStdioEnv(specEnv []string, cfg SandboxConfig, privateTemp string) ([]string, error) {
	if privateTemp == "" || strings.IndexByte(privateTemp, 0) >= 0 {
		return nil, errors.New("tools: stdio env requires a valid private temp path")
	}
	effective := cfg.EffectiveEnv(privateTemp)
	owned := make(map[string]bool, len(effective)+1)
	owned["TMPDIR"] = true
	for _, kv := range effective {
		name, _, _ := strings.Cut(kv, "=")
		owned[name] = true
	}

	seen := make(map[string]bool, len(specEnv))
	merged := make([]string, 0, len(specEnv)+len(effective)+1)
	for i, kv := range specEnv {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, fmt.Errorf("tools: stdio env entry %d contains NUL byte", i+1)
		}
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !stdioEnvNameRE.MatchString(name) {
			return nil, fmt.Errorf("tools: stdio env entry %d is not a valid NAME=value entry", i+1)
		}
		if seen[name] {
			return nil, fmt.Errorf("tools: stdio env entry %d repeats variable %s", i+1, name)
		}
		if owned[name] {
			return nil, fmt.Errorf("tools: stdio env entry %d conflicts with backend-owned variable %s", i+1, name)
		}
		if isLoaderControlEnv(name) {
			return nil, fmt.Errorf("tools: stdio env entry %d uses disallowed loader-control variable %s", i+1, name)
		}
		seen[name] = true
		if name == "PATH" {
			value = filterAbsoluteUnixPath(value)
			if value == "" {
				continue
			}
		}
		merged = append(merged, name+"="+value)
	}
	merged = append(merged, "TMPDIR="+privateTemp)
	merged = append(merged, effective...)
	slices.SortFunc(merged, func(a, b string) int {
		na, _, _ := strings.Cut(a, "=")
		nb, _, _ := strings.Cut(b, "=")
		return strings.Compare(na, nb)
	})
	return merged, nil
}

// encodeBwrapEnvArgs encodes approved NAME=VALUE pairs as NUL-separated bwrap
// --setenv arguments for bwrap --args FD. This keeps explicit environment
// values out of /proc/<pid>/cmdline while outer bwrap/prlimit keeps an empty
// process environment. Errors never echo environment values.
func encodeBwrapEnvArgs(env []string) ([]byte, error) {
	seen := make(map[string]bool, len(env))
	var buf bytes.Buffer
	for i, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, fmt.Errorf("tools: bwrap stdio env entry %d contains NUL byte", i+1)
		}
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !stdioEnvNameRE.MatchString(name) {
			return nil, fmt.Errorf("tools: bwrap stdio env entry %d is malformed", i+1)
		}
		if seen[name] {
			return nil, fmt.Errorf("tools: bwrap stdio env entry %d repeats variable %s", i+1, name)
		}
		seen[name] = true
		buf.WriteString("--setenv\x00")
		buf.WriteString(name)
		buf.WriteByte(0)
		buf.WriteString(value)
		buf.WriteByte(0)
	}
	return buf.Bytes(), nil
}

// writeBwrapArgsFD streams payload into w (the parent end of the bwrap --args
// pipe) and closes w, accounting for every write, short-write, and close error
// without ever echoing payload bytes. If ctx ends while writing, onCancel runs
// and w is closed to unblock the writer before returning ctx.Err().
func writeBwrapArgsFD(ctx context.Context, w io.WriteCloser, payload []byte, onCancel func()) error {
	var closeOnce sync.Once
	var closeErr error
	closeW := func() error {
		closeOnce.Do(func() {
			closeErr = w.Close()
		})
		return closeErr
	}
	done := make(chan struct{})
	var resultErr error
	go func() {
		defer close(done)
		var writeErr error
		if len(payload) > 0 {
			n, err := w.Write(payload)
			if err != nil {
				writeErr = err
			} else if n != len(payload) {
				writeErr = io.ErrShortWrite
			}
		}
		cErr := closeW()
		if writeErr != nil {
			resultErr = fmt.Errorf("tools: bwrap stdio write env args: %w", writeErr)
			return
		}
		if cErr != nil {
			resultErr = fmt.Errorf("tools: bwrap stdio close env args: %w", cErr)
			return
		}
	}()
	select {
	case <-done:
		return resultErr
	case <-ctx.Done():
		if onCancel != nil {
			onCancel()
		}
		_ = closeW()
		<-done
		return ctx.Err()
	}
}
