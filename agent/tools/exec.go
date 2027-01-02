package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

const (
	execStdoutCap      = 32 * 1024
	execStderrCap      = 32 * 1024
	execRuntimeCap     = 80 * 1024
	execDefaultTimeout = 60 * time.Second
	execMaxTimeout     = 600 * time.Second
	execWaitDelay      = 2 * time.Second
	fingerprintLen     = 12
)

// execApprovalKeyPrefix namespaces exec grant keys (#341) so a command
// fingerprint can never collide with another tool class's key. The v4 tag
// names the ADR 0006 fingerprint recipe (argv, cwd, canonical workspace root,
// env NAME=value pairs, effective and requested timeouts, resolved and
// canonical executable paths, verified OS file identity on Linux/Darwin, and
// bounded SHA-256 executable content digest), so any future recipe change is
// an explicit migration. v3 -> v4 (#1045 / ADR 0006): adds descriptor-based
// executable identity and content measurement.
// Unexported: the key is opaque to consumers.
const execApprovalKeyPrefix = "exec:v4:"

var (
	defaultExecEnvAllowlist = []string{"PATH", "HOME", "LANG", "USER", "TMPDIR"}
	errExecUnsupported      = errors.New("exec unsupported on this platform")
)

type runCommandArgs struct {
	Argv           []string `json:"argv"`
	Dir            string   `json:"dir"`
	TimeoutSeconds *int     `json:"timeout_seconds"`
}

type execSpec struct {
	Path string
	Argv []string
	Dir  string
	Env  []string
	// WorkspaceRoot is the canonical root of the Workspace the plan was
	// resolved and re-checked against. Sandboxing backends scope their
	// allowances to it; the host runner ignores it.
	WorkspaceRoot string
	// ExeIdentity, DirIdentity and RootIdentity are the os.FileInfo identities
	// recheckExecPlan compared before setup/launch (#553). Scratch validates its
	// snapshot against them, and the sandbox backends verify the executable
	// target they resolve matches ExeIdentity. Scratch rewrites only a
	// workspace-local executable spelling so Path names the clone; on Linux
	// and Darwin it then restamps ExeIdentity with the object that clone path
	// resolves to (an internal link to an external file is stamped with that
	// external object), and elsewhere ExeIdentity is left unchanged and
	// unused. External spellings keep the approved identity. After the
	// scratch rewrite Dir and WorkspaceRoot point into the clone while
	// DirIdentity and RootIdentity still describe the approved host source
	// objects, and consumers compare identities only (os.SameFile or
	// statIdentity), never the captured mode, size, or mtime. They never
	// affect the approval key. They bind the approved object, not its bytes
	// (an in-place rewrite keeps the identity), and do not make launch atomic.
	ExeIdentity  os.FileInfo
	DirIdentity  os.FileInfo
	RootIdentity os.FileInfo
	// Screen screens the command's stdout and stderr for credential-path
	// content. recheckExecPlan builds it just before the run; the by-value
	// copies the sandbox backends and scratch make share it, and both capture
	// sites (the unix runner and the background manager) refuse a spec
	// without one. Whoever received the spec from recheckExecPlan releases it.
	Screen *outputScreen

	// sandboxNotice is the host's display sink, captured at approval recheck
	// so a background job can report cleanup even after the originating turn.
	sandboxNotice func(string)
}

type sandboxNoticeKey struct{}

// WithSandboxNotice installs the host's receiver for screened post-run sandbox
// notices on commands started under ctx. Background jobs can report after the
// turn returns. The receiver must be concurrency-safe and return promptly.
func WithSandboxNotice(ctx context.Context, receive func(string)) context.Context {
	return context.WithValue(ctx, sandboxNoticeKey{}, receive)
}

// reportSandboxNotes delivers the same bounded, screened notes to the operator
// and the tool result. Child-process stdout and stderr never enter this path.
func (s execSpec) reportSandboxNotes(notes []string) []string {
	if s.sandboxNotice != nil {
		for _, note := range notes {
			s.sandboxNotice(note)
		}
	}
	return notes
}

type execResult struct {
	ExitCode        int
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	TimedOut        bool
	// Notes are backend diagnostics (#576), such as a refused Seatbelt
	// private-temp cleanup. They never change ExitCode, TimedOut or the
	// runner's error.
	Notes []string
}

// commandRunner is the OS-process seam. Run returns a non-nil error ONLY for infra
// failures (spawn error, timeout-kill, unsupported platform). A normal exit —
// including non-zero — returns nil error with ExitCode set. Stdout/Stderr are
// already bounded to the tool's self-caps by the runner.
type commandRunner interface {
	Run(ctx context.Context, spec execSpec) (execResult, error)
}

// execPending is the state Plan computes and Invoke consumes, keyed by raw-args hash.
type execPending struct {
	path              string
	identity          os.FileInfo
	argv              []string
	dir               string
	dirLabel          string
	dirIdentity       os.FileInfo
	workspaceRoot     string
	workspaceIdentity os.FileInfo
	env               []string
	envNames          []string
	timeout           time.Duration
	requestedTO       int
	clamped           bool
	measured          bool
	measurement       execMeasurement
	generation        uint64
	hasGeneration     bool
	fingerprint       string
	sandbox           sandboxApproval // stamped by the owning tool, NOT by prepareExecPlan
	scratch           scratchApproval // stamped by the owning tool (#443); zero = disabled
	// narrowed is the network-denied backend the call was approved to run on
	// while approvals were suspended (#584); nil runs on the tool's own
	// backend. Stamped by the owning tool together with sandbox.
	narrowed *resolvedExecBackend
	// prefixRealExe is the canonical EvalSymlinks target validated when Plan
	// emitted a PrefixGrant (ADR 0004). Non-empty causes recheckExecPlan to
	// re-verify external go executable identity and real path before launch.
	prefixRealExe string
}

type execPlanCache struct {
	plans pendingPlanCache[execPending]
}

func (c *execPlanCache) store(ctx context.Context, argsHash string, p execPending) {
	c.plans.store(ctx, argsHash, p)
}

func (c *execPlanCache) consume(ctx context.Context, argsHash string) (execPending, bool) {
	return c.plans.consume(ctx, argsHash)
}

// cappedBuffer stores at most cap bytes but ALWAYS consumes every Write, so a child
// writing to a full pipe never blocks (no pipe-deadlock); excess is discarded and
// flagged.
type cappedBuffer struct {
	cap       int
	buf       []byte
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.cap - len(c.buf); room > 0 {
		if len(p) <= room {
			c.buf = append(c.buf, p...)
		} else {
			c.buf = append(c.buf, p[:room]...)
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

// RunCommand is the argv-first, approval-gated exec tool. PlanningTool: Plan validates
// and previews; Invoke re-checks and spawns through the runner seam. Each spawn
// first walks the workspace and its output is screened for the values of the
// workspace's credential files; a failed or bounded read withholds both streams.
type RunCommand struct {
	ws      *Workspace
	runner  commandRunner
	sandbox sandboxApproval // zero value = host; set by the sandboxed constructors
	// scratchRT is the shared scratch engine (#443); nil = scratch disabled
	// and behavior is byte-identical to pre-#443.
	scratchRT *scratchRuntime
	// gen is the optional session WorkspaceGeneration counter (ADR 0006 §1b).
	gen *WorkspaceGeneration
	execPlanCache
}

func NewRunCommand(ws *Workspace, runner commandRunner) *RunCommand {
	return &RunCommand{ws: ws, runner: runner}
}

// SetGeneration attaches an optional session WorkspaceGeneration counter for
// pre-launch freshness enforcement (ADR 0006 §1b). Nil disables tracking.
func (t *RunCommand) SetGeneration(gen *WorkspaceGeneration) {
	if t != nil {
		t.gen = gen
	}
}

// NewExecTools builds the foreground-only exec tool set bound to one Workspace
// over root, using the platform's real runner. Retained for existing callers;
// cmd/golem registers NewExecToolsWithBackground under -allow-exec.
func NewExecTools(root string) ([]agent.Tool, error) {
	return newExecTools(root, 0, nil)
}

// newExecTools is NewExecTools with a credential screen budget (zero: the
// default) and optional workspace mutation generation counter.
func newExecTools(root string, budget time.Duration, gen *WorkspaceGeneration) ([]agent.Tool, error) {
	ws, err := newBudgetedWorkspace(root, budget)
	if err != nil {
		return nil, err
	}
	rc := NewRunCommand(ws, newPlatformRunner())
	rc.gen = gen
	return []agent.Tool{rc}, nil
}

// NewSandboxedExecTools builds the foreground-only exec tool set with the
// isolation runtime selected by cfg (#440). The zero config is exactly
// NewExecTools. Unimplemented or invalid configs fail closed. For the
// combined foreground+background set, build a NewSandboxedBackgroundManager
// and pass it to NewExecToolsWithBackground instead.
func NewSandboxedExecTools(root string, cfg SandboxConfig) ([]agent.Tool, error) {
	return newSandboxedExecTools(root, cfg, 0, nil)
}

// newSandboxedExecTools is NewSandboxedExecTools with a credential screen
// budget (zero: the default) and optional workspace mutation generation counter.
func newSandboxedExecTools(root string, cfg SandboxConfig, budget time.Duration, gen *WorkspaceGeneration) ([]agent.Tool, error) {
	backend, err := newExecBackend(cfg)
	if err != nil {
		return nil, fmt.Errorf("tools: build exec tools: %w: %w", ErrSandboxPolicy, err)
	}
	ws, err := newBudgetedWorkspace(root, budget)
	if err != nil {
		return nil, err
	}
	if err := checkFactoryRoots(backend.approval, ws); err != nil {
		return nil, err
	}
	rc := NewRunCommand(ws, backend)
	rc.sandbox = backend.approval
	rc.gen = gen
	return []agent.Tool{rc}, nil
}

// NewExecToolsWithOptions builds the foreground exec tool set with the
// frozen per-factory policy in opts (#443). Zero options delegate to
// NewExecTools and stay byte-identical; an enabled scratch policy adds the
// shared scratch runtime and the scratch_changes query tool. A promotion
// journal without scratch is a misconfiguration and fails construction.
func NewExecToolsWithOptions(root string, opts ExecToolsOptions) ([]agent.Tool, error) {
	if _, err := normalizeScratchConfig(opts.Scratch); err != nil {
		// Fail closed: a disabled config with fields set is a dropped
		// Enabled flag, never a request for direct execution.
		return nil, err
	}
	if !opts.Scratch.Enabled {
		if opts.PromotionJournal != nil {
			return nil, fmt.Errorf("tools: promotion journal requires an enabled scratch config")
		}
		return newExecTools(root, opts.CredentialScreenBudget, opts.Generation)
	}
	ws, err := newBudgetedWorkspace(root, opts.CredentialScreenBudget)
	if err != nil {
		return nil, err
	}
	rt, err := newScratchRuntime(root, opts.Scratch, opts.PromotionJournal, SandboxRuntimeHost)
	if err != nil {
		return nil, err
	}
	rc := NewRunCommand(ws, newPlatformRunner())
	rc.scratchRT = rt
	rc.gen = opts.Generation
	tools := []agent.Tool{rc, ScratchChanges{rt: rt}}
	if opts.PromotionJournal != nil {
		pa := NewPromoteArtifact(ws, rt)
		pa.SetGeneration(opts.Generation)
		tools = append(tools, pa)
	}
	return tools, nil
}

// NewSandboxedExecToolsWithOptions composes a sandbox runtime (#440-#442)
// with the scratch policy (#443). The layers stay orthogonal: scratch
// rewrites execSpec.WorkspaceRoot before dispatch and the backend binds its
// write policy to whatever root it receives.
func NewSandboxedExecToolsWithOptions(root string, sandbox SandboxConfig, opts ExecToolsOptions) ([]agent.Tool, error) {
	if _, err := normalizeScratchConfig(opts.Scratch); err != nil {
		return nil, err
	}
	if !opts.Scratch.Enabled {
		if opts.PromotionJournal != nil {
			return nil, fmt.Errorf("tools: promotion journal requires an enabled scratch config")
		}
		return newSandboxedExecTools(root, sandbox, opts.CredentialScreenBudget, opts.Generation)
	}
	backend, err := newExecBackend(sandbox)
	if err != nil {
		return nil, fmt.Errorf("tools: build exec tools: %w: %w", ErrSandboxPolicy, err)
	}
	ws, err := newBudgetedWorkspace(root, opts.CredentialScreenBudget)
	if err != nil {
		return nil, err
	}
	if err := checkFactoryRoots(backend.approval, ws); err != nil {
		return nil, err
	}
	rt, err := newScratchRuntime(root, opts.Scratch, opts.PromotionJournal, backend.sandbox.Runtime)
	if err != nil {
		return nil, err
	}
	rc := NewRunCommand(ws, backend)
	rc.sandbox = backend.approval
	rc.scratchRT = rt
	rc.gen = opts.Generation
	tools := []agent.Tool{rc, ScratchChanges{rt: rt}}
	if opts.PromotionJournal != nil {
		pa := NewPromoteArtifact(ws, rt)
		pa.SetGeneration(opts.Generation)
		tools = append(tools, pa)
	}
	return tools, nil
}

func (t *RunCommand) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name: "run_command",
		Description: "Run a command directly (argv-first, NO shell: no metacharacters, globbing, or pipes). " +
			"Returns the exit code plus bounded stdout/stderr. The command is shown to the user and runs only after they approve it. " +
			"A non-zero exit code is a normal result to read and react to, not an error. " +
			"Commands that name a credential file (.env and .env.* other than .env.example, .env.sample, .env.template and .env.dist; .netrc, _netrc, .npmrc, .pypirc, .git-credentials; anything under .ssh, .gnupg, .aws or .kube), or that use a credential directory or .git as dir, are refused, and the content of those files is withheld from output.",
		Parameters: json.RawMessage(`{
  "type":"object",
  "properties":{
    "argv":{"type":"array","items":{"type":"string"},"description":"command and arguments; argv[0] is the executable, run without a shell"},
    "dir":{"type":"string","description":"working directory relative to the workspace root (default: root)"},
    "timeout_seconds":{"type":"integer","description":"optional time limit; default 60, max 600"}
  },
  "required":["argv"]
}`),
	}
}

func (t *RunCommand) baseEffect() agent.Effect {
	return agent.Effect{
		Class:     agent.Read | agent.Write | agent.Exec | agent.Network,
		Approval:  agent.ApprovalAlways,
		Timeout:   execDefaultTimeout,
		OutputCap: execRuntimeCap,
	}
}

func (t *RunCommand) Effect() agent.Effect { return t.baseEffect() }

// Origin is the default for planning and setup errors. Command output
// carries the origin of the policy the command ran under (#819).
func (*RunCommand) Origin() agent.Origin { return agent.OriginWorkspace }

// Plan validates args, resolves cwd + executable + env + timeout, renders the preview,
// and stashes a pending plan keyed by the raw-args hash. It never spawns the command.
// While ctx's run has approvals suspended, a native (non-host) backend whose policy
// allows network is swapped for its network-denied variant (#584), whose first build
// probes the runtime; the preview and key then name that variant. Any failure, a
// failed variant build included, returns an error so dispatch reports it without
// prompting for approval.
func (t *RunCommand) Plan(ctx context.Context, raw json.RawMessage) (agent.ToolPlan, error) {
	eff := t.baseEffect()
	if err := t.sandbox.validateWorkspace(t.ws.root); err != nil {
		return agent.ToolPlan{Effect: eff}, err
	}
	var args runCommandArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return agent.ToolPlan{Effect: eff}, fmt.Errorf("invalid arguments: %w", err)
	}
	timeout, requested, clamped, err := resolveExecTimeout(args.TimeoutSeconds)
	if err != nil {
		return agent.ToolPlan{Effect: eff}, err
	}
	p, err := prepareExecPlan(ctx, t.ws, args.Argv, args.Dir, timeout, requested, clamped, t.gen)
	if err != nil {
		return agent.ToolPlan{Effect: eff}, err
	}
	p.sandbox = t.sandbox
	narrowed, err := t.variant().forContext(ctx)
	if err != nil {
		return agent.ToolPlan{Effect: eff}, err
	}
	if narrowed != nil {
		p.sandbox, p.narrowed = narrowed.approval, narrowed
	}
	if t.scratchRT != nil {
		p.scratch = t.scratchRT.approval
	}
	var approvalKey string
	var prefixGrant *agent.ApprovalCandidate
	if p.measured {
		approvalKey = execApprovalKeyPrefix + p.scratch.keyComponent + p.sandbox.keyComponent + p.fingerprint
		prefixGrant, p.prefixRealExe = buildExecPrefixGrant(t.ws, p)
	}
	t.store(ctx, ContentHash(raw), p)
	// The credential screen's pre-run walk is bounded by its budget, which is
	// added here and never to the fingerprinted timeout.
	eff.Timeout = timeout + t.ws.screenBudget()
	if t.scratchRT != nil {
		// The outer effect budget covers setup + command + capture + cleanup + grace;
		// Invoke gives each phase its own bounded child context (D6).
		outer, err := scratchOuterTimeout(t.scratchRT.cfg, timeout)
		if err != nil {
			return agent.ToolPlan{Effect: eff}, err
		}
		eff.Timeout = outer + t.ws.screenBudget()
	}
	return agent.ToolPlan{
		Effect:      eff,
		Preview:     renderExecPreview(p, args.Argv[0]),
		ApprovalKey: approvalKey,
		PrefixGrant: prefixGrant,
	}, nil
}

// prepareExecPlan is the ONE place command preparation happens, shared by the
// foreground run_command Plan, the background start_command tool (#346), and
// post-write verification (#347, ADR 0006): argv validation (empty/blank/NUL),
// dir resolution through the Workspace chokepoint, sanitized-env construction,
// executable resolution and descriptor-based measurement, owned slice copies,
// and the canonical approval fingerprint. Timeout parsing stays with callers.
func prepareExecPlan(ctx context.Context, ws *Workspace, argv []string, dir string, timeout time.Duration, requestedTimeout int, clamped bool, gen *WorkspaceGeneration) (execPending, error) {
	if len(argv) == 0 {
		return execPending{}, fmt.Errorf("argv is required and must be non-empty")
	}
	if strings.TrimSpace(argv[0]) == "" {
		return execPending{}, fmt.Errorf("argv[0] must not be blank")
	}
	for _, a := range argv {
		if strings.IndexByte(a, 0) >= 0 {
			return execPending{}, fmt.Errorf("argv must not contain NUL bytes")
		}
	}
	var genVal uint64
	hasGen := gen != nil
	if hasGen {
		genVal = gen.Current()
		gen.recordCall(ctx, genVal)
	}
	cwd, dirLabel, dirIdentity, err := resolveExecDir(ws, dir)
	if err != nil {
		return execPending{}, err
	}
	rootIdentity, err := os.Lstat(ws.root)
	if err != nil {
		return execPending{}, fmt.Errorf("workspace root: %w", err)
	}
	env, envNames := buildExecEnv(os.LookupEnv)
	path, fi, err := resolveExecutable(ws, cwd, argv[0], pathFromEnv(env))
	if err != nil {
		return execPending{}, fmt.Errorf("resolve %q: %w", argv[0], err)
	}
	owned := append([]string(nil), argv...) // caller may mutate its slice after Plan
	m, merr := measureExecutable(ctx, path, fi)
	if merr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(merr, ctxErr) {
			return execPending{}, merr
		}
		return execPending{
			path: path, identity: fi, argv: owned, dir: cwd, dirLabel: dirLabel,
			dirIdentity: dirIdentity, workspaceRoot: ws.root, workspaceIdentity: rootIdentity,
			env: env, envNames: envNames, timeout: timeout,
			requestedTO: requestedTimeout, clamped: clamped,
			generation: genVal, hasGeneration: hasGen,
		}, nil
	}
	return execPending{
		path: path, identity: fi, argv: owned, dir: cwd, dirLabel: dirLabel,
		dirIdentity: dirIdentity, workspaceRoot: ws.root, workspaceIdentity: rootIdentity,
		env: env, envNames: envNames, timeout: timeout,
		requestedTO: requestedTimeout, clamped: clamped,
		measured:      true,
		measurement:   m,
		generation:    genVal,
		hasGeneration: hasGen,
		fingerprint:   commandFingerprint(owned, cwd, ws.root, env, timeout, requestedTimeout, m),
	}, nil
}

// recheckExecPlan re-resolves and re-checks the approved cwd, workspace root,
// and executable (path equality, os.SameFile identity, and for measured plans
// canonical target, OS file identity, and SHA-256 digest) before setup/launch,
// so an escape/symlink, root substitution, binary swap, or in-place rewrite
// before this check is caught. It is not atomic with spawn: a swap or rewrite
// after the check (or an in-place change to an unmeasurable one-time command)
// remains the documented launch residual (#484). On success it returns an
// owned execSpec snapshot carrying the compared identities for scratch and
// backend checks; on mismatch a descriptive error the caller renders
// model-visible. Shared by foreground Invoke, background start, and verifier.
// After the identity checks it builds the spec's output screen from the
// workspace's credential files: a done ctx is returned wrapped, and a root
// that was replaced or cannot be opened or listed means the command must not
// run. The caller owns the returned screen and releases it.
func recheckExecPlan(ctx context.Context, ws *Workspace, pp execPending) (execSpec, error) {
	dir, _, dirIdentity, err := resolveExecDir(ws, pp.dirLabel)
	if err != nil || dir != pp.dir || pp.dirIdentity == nil || !os.SameFile(dirIdentity, pp.dirIdentity) {
		return execSpec{}, errors.New("working directory changed since approval; retry")
	}
	rootIdentity, rootErr := os.Lstat(ws.root)
	if rootErr != nil || ws.root != pp.workspaceRoot || pp.workspaceIdentity == nil ||
		!os.SameFile(rootIdentity, pp.workspaceIdentity) {
		return execSpec{}, errors.New("workspace root changed since approval; retry")
	}
	path, fi, rerr := resolveExecutable(ws, pp.dir, pp.argv[0], pathFromEnv(pp.env))
	if rerr != nil || path != pp.path || !os.SameFile(fi, pp.identity) {
		return execSpec{}, errors.New("executable changed since approval; retry")
	}
	if pp.measured {
		m, merr := measureExecutable(ctx, path, fi)
		if merr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(merr, ctxErr) {
				return execSpec{}, merr
			}
			return execSpec{}, errors.New("executable changed since approval; retry")
		}
		if !m.equal(pp.measurement) {
			return execSpec{}, errors.New("executable changed since approval; retry")
		}
	}
	if pp.prefixRealExe != "" {
		rechecked := pp
		rechecked.path = path
		rechecked.identity = fi
		if realExe, ok := validateExternalGoExecutable(rechecked); !ok || realExe != pp.prefixRealExe {
			return execSpec{}, errors.New("executable changed since approval; retry")
		}
	}
	screen, err := buildOutputScreen(ctx, ws)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return execSpec{}, err // already wraps ctxErr
		}
		return execSpec{}, errors.New("credential screen failed; command not run: " + toolErrMessage(err))
	}
	notice, _ := ctx.Value(sandboxNoticeKey{}).(func(string))
	// Env is []string{} and never []string(nil): os/exec treats a nil Env as
	// "inherit the parent environment", which would silently defeat the
	// allowlist when none of its variables are set.
	return execSpec{
		Path:          pp.path,
		Argv:          append([]string(nil), pp.argv...),
		Dir:           pp.dir,
		Env:           append([]string{}, pp.env...),
		WorkspaceRoot: ws.root,
		ExeIdentity:   pp.identity,
		DirIdentity:   pp.dirIdentity,
		RootIdentity:  pp.workspaceIdentity,
		Screen:        screen,
		sandboxNotice: notice,
	}, nil
}

// resolveExecDir resolves the optional dir argument through the Workspace chokepoint,
// returning the absolute cwd and a human label. Empty -> workspace root (label "").
// The label is the workspace-relative path passed in, or "" for root; callers that need
// a display string should substitute "(workspace root)" when the label is empty.
func resolveExecDir(ws *Workspace, dir string) (abs, label string, identity os.FileInfo, err error) {
	if strings.TrimSpace(dir) == "" || filepath.Clean(dir) == "." {
		fi, err := os.Lstat(ws.root)
		if err != nil {
			return "", "", nil, err
		}
		if !fi.IsDir() {
			return "", "", nil, errNotDir
		}
		return ws.root, "", fi, nil
	}
	abs, identity, err = ws.resolveDir(dir)
	if err != nil {
		return "", "", nil, fmt.Errorf("dir %q: %w", dir, err)
	}
	return abs, dir, identity, nil
}

// Invoke consumes the pending plan (fail-closed on hash mismatch), re-checks it via
// recheckExecPlan, then spawns through the backend the plan was approved for. Non-zero
// exit is a normal observation; only infra failures are tool errors.
func (t *RunCommand) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	pp, ok := t.consume(ctx, ContentHash(raw))
	if !ok {
		return errResult("exec preview missing; retry"), nil
	}
	// Refuse a plan approved in the other suspension state (#584) — e.g. when
	// exposure flips during approval or direct callers share an unscoped
	// context — rather than run with network the approver was told was denied,
	// or the reverse.
	if t.variant().active(ctx) != (pp.narrowed != nil) {
		return errResult(approvalStateChanged), nil
	}
	spec, err := recheckExecPlan(ctx, t.ws, pp)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return errResult("command canceled"), nil
		}
		return errResult(err.Error()), nil
	}
	defer spec.Screen.release()
	if err := checkGenerationFresh(t.gen, pp); err != nil {
		return errResult(err.Error()), nil
	}
	if t.scratchRT != nil {
		return t.invokeScratched(ctx, pp, spec)
	}
	// The run gets its own approved timeout, so the walk's time, which the
	// outer effect budget covers, is not charged to the command.
	runCtx, cancelRun := context.WithTimeout(ctx, pp.timeout)
	res, runErr := t.runnerFor(pp).Run(runCtx, spec)
	cancelRun()
	var out agent.ToolResult
	switch {
	case runErr == nil:
		out = agent.ToolResult{Content: formatExecResult(res)}
	case res.TimedOut:
		out = execErr(fmt.Sprintf("command timed out after %s", pp.timeout), res.Notes)
	case errors.Is(runErr, context.Canceled):
		out = execErr("command canceled", res.Notes)
	default:
		out = execErr("command failed to run: "+runErr.Error(), res.Notes)
	}
	out.Origin = pp.sandbox.outputOrigin()
	return out, nil
}

// variant returns the network-denied variant of t's backend (#584): nil for a
// backend without one and for a raw runner, which host-only constructors use.
func (t *RunCommand) variant() *networkVariant {
	b, _ := t.runner.(resolvedExecBackend)
	return b.variant
}

// runnerFor returns the backend pp was approved to run on.
func (t *RunCommand) runnerFor(pp execPending) commandRunner {
	if pp.narrowed != nil {
		return *pp.narrowed
	}
	return t.runner
}

// invokeScratched runs one approved command inside a scratch session (#443):
// setup, the command, and capture each get their own bounded child context so
// a slow snapshot can never eat the approved command budget. Every delivered
// result leads with the scratch id (scratch-first rendering, so command
// output can never truncate it); a parent-run cancellation discards the
// unreachable outcome instead of publishing it.
func (t *RunCommand) invokeScratched(ctx context.Context, pp execPending, spec execSpec) (agent.ToolResult, error) {
	setupCtx, cancelSetup := context.WithTimeout(ctx, t.scratchRT.cfg.SnapshotTimeout)
	session, rewritten, err := beginScratchSession(setupCtx, t.scratchRT, spec)
	cancelSetup()
	if err != nil {
		// Fail closed: scratch never silently degrades to direct host
		// execution.
		return errResult("scratch snapshot failed; command not run: " + err.Error()), nil
	}
	out := t.runScratched(ctx, pp, session, rewritten)
	out.Origin = pp.sandbox.outputOrigin()
	return out, nil
}

// runScratched runs the command in its prepared session and renders the
// outcome. Every return follows the hand-off to the backend, so the caller
// stamps them all with one origin.
func (t *RunCommand) runScratched(ctx context.Context, pp execPending, session *scratchSession, rewritten execSpec) agent.ToolResult {
	runCtx, cancelRun := context.WithTimeout(ctx, pp.timeout)
	res, runErr := t.runnerFor(pp).Run(runCtx, rewritten)
	cancelRun()

	if ctx.Err() != nil {
		session.discard()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return execErr("scratch effect budget exhausted; result discarded", res.Notes)
		}
		return execErr("command canceled", res.Notes)
	}
	if t.scratchRT.beforeCapture != nil {
		t.scratchRT.beforeCapture()
	}
	captureCtx, cancelCapture := context.WithTimeout(ctx, t.scratchRT.cfg.CaptureTimeout)
	session.finish(captureCtx)
	cancelCapture()
	if ctx.Err() != nil {
		session.discard()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return execErr("scratch effect budget exhausted; result discarded", res.Notes)
		}
		return execErr("command canceled", res.Notes)
	}
	summary := renderScratchResultLine(t.scratchRT, session.id)

	if runErr != nil {
		if res.TimedOut {
			return execErr(summary+fmt.Sprintf("command timed out after %s", pp.timeout), res.Notes)
		}
		if errors.Is(runErr, context.Canceled) {
			return execErr(summary+"command canceled", res.Notes)
		}
		return execErr(summary+"command failed to run: "+runErr.Error(), res.Notes)
	}
	return agent.ToolResult{Content: summary + formatExecResult(res)}
}

// renderScratchResultLine is the bounded scratch-first line every scratched
// result starts with: id, change counts, and pointers — never content.
func renderScratchResultLine(rt *scratchRuntime, id string) string {
	out, status := rt.store.get(id)
	if status != scratchStatusCaptured {
		return fmt.Sprintf("scratch: id=%s status=pending\n", id)
	}
	promotable := 0
	for _, c := range out.changes {
		if c.promotable {
			promotable++
		}
	}
	line := fmt.Sprintf("scratch: id=%s changes=%d promotable=%d", id, len(out.changes), promotable)
	if out.truncated {
		line += " truncated"
	}
	if out.captureErr != "" {
		line += " capture-error"
	}
	if out.cleanupErr != "" {
		line += " cleanup-error"
	}
	if len(out.changes) > 0 || out.truncated || out.captureErr != "" || out.cleanupErr != "" {
		line += " (details: scratch_changes)"
	}
	return line + "\n"
}

// resolveExecTimeout maps timeout_seconds to an effective duration. nil -> default;
// <= 0 -> error; > max -> clamp (requested retained for the preview).
func resolveExecTimeout(sec *int) (eff time.Duration, requested int, clamped bool, err error) {
	if sec == nil {
		return execDefaultTimeout, 0, false, nil
	}
	if *sec <= 0 {
		return 0, 0, false, fmt.Errorf("timeout_seconds must be positive")
	}
	requested = *sec
	maxSeconds := int(execMaxTimeout / time.Second)
	if *sec > maxSeconds {
		return execMaxTimeout, requested, true, nil
	}
	d := time.Duration(*sec) * time.Second
	return d, requested, false, nil
}

// buildExecEnv returns the sanitized child env (only the allowlist names present in
// the parent) as "K=V" entries plus the sorted list of names actually exposed. The
// parent's full env (including secrets) is otherwise dropped. lookup is injected for
// testability (production passes os.LookupEnv).
// NOTE: HOME is passed through by design, so approved commands may read files under
// the user's home directory. This is an approval gate, not a filesystem sandbox.
func buildExecEnv(lookup func(string) (string, bool)) (env []string, names []string) {
	for _, k := range defaultExecEnvAllowlist {
		if v, ok := lookup(k); ok {
			env = append(env, k+"="+v)
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return env, names
}

// pathFromEnv extracts the PATH value from a built env slice ("" if absent).
func pathFromEnv(env []string) string {
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			return v
		}
	}
	return ""
}

var errNotExecutable = errors.New("not an executable file")

// isExecutableFile reports whether fi is a regular file with any execute bit set.
func isExecutableFile(fi os.FileInfo) bool {
	return fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// resolveExecutable resolves argv0 to the executable path that will run, by case:
//   - bare name (no separator): searched on the sanitized PATH (symlinks followed —
//     system binaries are commonly symlinked);
//   - absolute path: stat'd as given (symlinks followed);
//   - relative with a separator: resolved under the planned cwd through the Workspace
//     chokepoint (containment + never-follow-symlink), the only case where in-workspace
//     symlink/containment rules apply.
//
// The returned os.FileInfo is used by Invoke for an os.SameFile identity re-check.
func resolveExecutable(ws *Workspace, dir, argv0, pathValue string) (string, os.FileInfo, error) {
	if argv0 == "" {
		return "", nil, fmt.Errorf("empty executable")
	}
	if !strings.ContainsRune(argv0, os.PathSeparator) && !strings.ContainsRune(argv0, '/') {
		return customLookPath(pathValue, argv0)
	}
	if filepath.IsAbs(argv0) {
		clean := filepath.Clean(argv0)
		fi, err := os.Stat(clean) // follow symlinks: allow Homebrew-style links
		if err != nil {
			return "", nil, err
		}
		if !isExecutableFile(fi) {
			return "", nil, errNotExecutable
		}
		return clean, fi, nil
	}
	// relative with separator: contain under the planned cwd via the Workspace.
	abs := filepath.Join(dir, argv0)
	rel, err := filepath.Rel(ws.root, abs)
	if err != nil {
		return "", nil, err
	}
	resolved, fi, err := ws.resolveFile(rel) // Lstat: rejects symlink + non-regular + escape
	if err != nil {
		return "", nil, err
	}
	if !isExecutableFile(fi) {
		return "", nil, errNotExecutable
	}
	return resolved, fi, nil
}

// customLookPath searches pathValue (os.PathListSeparator-delimited) for name,
// mirroring exec.LookPath semantics over an explicit PATH: the first directory holding
// an executable regular file wins. Empty PATH entries are skipped (no implicit cwd).
// Returned paths are absolute so cmd.Dir cannot change what the approved path means.
func customLookPath(pathValue, name string) (string, os.FileInfo, error) {
	for _, dir := range strings.Split(pathValue, string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		candidate, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		fi, err := os.Stat(candidate) // follow symlinks
		if err != nil {
			continue
		}
		if isExecutableFile(fi) {
			return candidate, fi, nil
		}
	}
	return "", nil, fmt.Errorf("executable %q not found in PATH", name)
}

// commandFingerprint is a stable hash over the approval-relevant inputs of the
// exact command (#341, #442, ADR 0006 v4 recipe): argv, resolved cwd, the
// canonical workspace root, the sanitized env as NAME=value pairs, effective
// and requested timeouts, and the descriptor-verified executable measurement
// (resolved path, canonical symlink target, OS file identity on Linux/Darwin,
// and bounded SHA-256 content digest). Returns the FULL digest — the approval
// key uses all of it; display call sites truncate to fingerprintLen. Uses NUL
// separators so field boundaries cannot be forged by embedded content.
func commandFingerprint(argv []string, cwd, workspaceRoot string, env []string, timeout time.Duration, requestedTimeout int, m execMeasurement) string {
	h := sha256.New()
	write := func(s string) { _, _ = h.Write([]byte(s)); _, _ = h.Write([]byte{0}) }
	write("argv")
	for _, a := range argv {
		write(a)
	}
	write("cwd")
	write(cwd)
	write("workspace_root")
	write(workspaceRoot)
	write("env")
	for _, kv := range env { // sanitized NAME=value pairs, deterministic allowlist order
		write(kv)
	}
	write("timeout")
	write(timeout.String())
	write("requested_timeout")
	write(strconv.Itoa(requestedTimeout))
	write("exe")
	write(m.resolvedPath)
	write("exe_real")
	write(m.canonicalPath)
	if m.hasIdentity {
		write("exe_dev")
		write(strconv.FormatUint(m.dev, 10))
		write("exe_ino")
		write(strconv.FormatUint(m.ino, 10))
	}
	write("exe_sha256")
	write(m.digest)
	return hex.EncodeToString(h.Sum(nil)) // full digest; callers truncate for display only
}

// fmtTimeout formats a duration as seconds (e.g. "60s") for the approval preview.
func fmtTimeout(d time.Duration) string {
	return fmt.Sprintf("%ds", int(d.Seconds()))
}

// quoteArgForPreview returns a quoted form of arg when it is empty or contains
// whitespace, quotes, backslashes or a non-graphic rune, so escaped values
// cannot impersonate literal arguments. Simple arguments stay bare.
func quoteArgForPreview(arg string) string {
	if arg == "" {
		return `""`
	}
	for _, r := range arg {
		if r == '"' || r == '\\' || unicode.IsSpace(r) || !unicode.IsGraphic(r) {
			return strconv.QuoteToGraphic(arg)
		}
	}
	return arg
}

// renderArgvForPreview renders an argv slice so that each argument containing
// whitespace or that is empty is shown quoted, and simple arguments are bare.
func renderArgvForPreview(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = quoteArgForPreview(a)
	}
	return strings.Join(parts, " ")
}

// renderExecPreview builds the human approval preview (never parsed, never fed to the
// model). It lists names + source class for env, never values.
func renderExecPreview(p execPending, originalArgv0 string) string {
	var b strings.Builder
	dirDisplay := p.dirLabel
	if dirDisplay == "" {
		dirDisplay = "(workspace root)"
	}
	b.WriteString("run command:\n")
	fmt.Fprintf(&b, "  argv:    %s\n", renderArgvForPreview(p.argv))
	fmt.Fprintf(&b, "  exe:     %s -> %s\n", quoteArgForPreview(originalArgv0), quoteArgForPreview(p.path))
	if p.dirLabel != "" {
		dirDisplay = quoteArgForPreview(dirDisplay)
	}
	fmt.Fprintf(&b, "  cwd:     %s\n", dirDisplay)
	if p.clamped {
		fmt.Fprintf(&b, "  timeout: %s (requested %ds, clamped)\n", fmtTimeout(p.timeout), p.requestedTO)
	} else {
		fmt.Fprintf(&b, "  timeout: %s\n", fmtTimeout(p.timeout))
	}
	parts := make([]string, len(p.envNames))
	for i, n := range p.envNames {
		parts[i] = n + "(parent)"
	}
	fmt.Fprintf(&b, "  env:     %s\n", strings.Join(parts, ", "))
	if p.sandbox.preview != "" {
		fmt.Fprintf(&b, "  sandbox: %s\n", p.sandbox.preview)
	}
	if p.scratch.preview != "" {
		fmt.Fprintf(&b, "  scratch: %s\n", p.scratch.preview)
	}
	// The stored fingerprint is the full digest (the approval key uses all of
	// it); the id line stays the short display form.
	id := p.fingerprint
	if id == "" {
		id = "unmeasured"
	} else if len(id) > fingerprintLen {
		id = id[:fingerprintLen]
	}
	fmt.Fprintf(&b, "  id:      %s\n", id)
	return b.String()
}

// ExecGrantLabel renders a run_command or start_command call's raw arguments
// as the one-line label of the exact session grant that covers it: the tool,
// any requested timeout and directory, then the whole argv. Each of these is
// part of the grant's key, so calls that need separate grants read
// differently, unless a redacted secret or something outside the call, such as
// a replaced executable, sets them apart. The bounds come before the argv
// because the model writes the argv, which could otherwise imitate them.
//
// Secrets the scanner recognizes are redacted. Any other argument shows as the
// model wrote it. The label is display text, never parsed and never part of a
// key. It is "" for any other tool, and for arguments the tool would refuse.
func ExecGrantLabel(toolName string, raw json.RawMessage) string {
	var args runCommandArgs
	var err error
	switch toolName {
	case "run_command":
		err = json.Unmarshal(raw, &args)
	case "start_command": // decoded as the tool does, which ignores a timeout
		var start startCommandArgs
		err = json.Unmarshal(raw, &start)
		args.Argv, args.Dir = start.Argv, start.Dir
	default:
		return ""
	}
	if err != nil || len(args.Argv) == 0 {
		return ""
	}
	timeout, requested, clamped, err := resolveExecTimeout(args.TimeoutSeconds)
	if err != nil {
		return ""
	}
	dir := args.Dir
	if strings.TrimSpace(dir) == "" || filepath.Clean(dir) == "." {
		dir = "" // the workspace root, as resolveExecDir reads it
	}
	// Each argument is scanned as the model wrote it, because quoting it first
	// would break up a multi-line key. The line is scanned again for a flag
	// whose value is the next argument.
	for i, arg := range args.Argv {
		args.Argv[i] = redactSecrets(arg)
	}
	return toolName + grantBounds(timeout, requested, clamped, dir) + ": " +
		redactSecrets(renderArgvForPreview(args.Argv))
}

// grantBounds renders what a grant's key binds besides the command and what a
// plain call leaves out: a requested timeout and a directory other than the
// workspace root. A clamped timeout names the request too, because the key
// holds both. It is "" when there is neither.
func grantBounds(timeout time.Duration, requested int, clamped bool, dir string) string {
	var bounds []string
	if requested != 0 {
		bounds = append(bounds, "timeout: "+fmtTimeout(timeout))
	}
	if clamped {
		bounds = append(bounds, fmt.Sprintf("requested %ds", requested))
	}
	if dir != "" {
		bounds = append(bounds, "dir: "+quoteArgForPreview(redactSecrets(dir)))
	}
	if len(bounds) == 0 {
		return ""
	}
	return " (" + strings.Join(bounds, ", ") + ")"
}

// redactSecrets returns text with recognized secrets replaced.
func redactSecrets(text string) string {
	return secretscan.Redact(text, secretscan.Scan(text))
}

// formatExecResult renders the model-facing observation (spec §10.3). Truncation
// markers are appended in-band when a stream was capped.
func formatExecResult(r execResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit code: %d\n", r.ExitCode)
	// Notes precede the command-controlled streams, so output cannot forge one.
	b.WriteString(renderNotes(r.Notes))
	b.WriteString("--- stdout ---\n")
	b.Write(r.Stdout)
	if r.StdoutTruncated {
		b.WriteString("\n… [truncated]")
	}
	b.WriteString("\n--- stderr ---\n")
	b.Write(r.Stderr)
	if r.StderrTruncated {
		b.WriteString("\n… [truncated]")
	}
	return b.String()
}

// renderNotes renders one "note: " line per line of each backend note; no
// notes renders "".
func renderNotes(notes []string) string {
	var b strings.Builder
	for _, n := range noteLines(notes) {
		b.WriteString("note: " + n + "\n")
	}
	return b.String()
}

// noteLines splits each note into its lines: a background job's post-run
// check reports its notes as one multi-line note.
func noteLines(notes []string) []string {
	var out []string
	for _, n := range notes {
		out = append(out, strings.Split(n, "\n")...)
	}
	return out
}

// execErr is errResult with one "note: " line per line of each backend note
// appended, so a timeout, cancellation or spawn failure still reports them
// (#576).
func execErr(msg string, notes []string) agent.ToolResult {
	for _, n := range noteLines(notes) {
		msg += "\nnote: " + n
	}
	return errResult(msg)
}
