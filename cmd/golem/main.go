package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/mcpclient"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
	"github.com/kstruzzieri/go-llm/rag"
)

type flags struct {
	version             bool // -version: print build identity and exit
	verbose             bool // -v: print startup details
	configPath          string
	useProfile          string
	useProfileSet       bool
	root                string
	prompt              string
	promptSet           bool // -p was passed (distinguishes an explicit empty prompt)
	ollamaURL           string
	baseURL             string
	baseURLSet          bool // -base-url was passed (distinguishes an explicit empty value)
	noProbe             bool
	noCapProbe          bool
	ragDB               string
	maxSteps            int
	maxStepsSet         bool
	warnTokens          int
	warnTokensSet       bool
	warnCostUSD         float64
	warnCostSet         bool
	inputCeiling        int
	outputReserve       int
	noColor             bool
	noEditor            bool
	noSession           bool
	fresh               bool
	sessionID           string
	allowWrite          bool
	allowExec           bool
	strictApproval      bool // -strict-approval: suspend reusable approvals once a conversation is exposed (#584)
	decisionLedger      bool // -decision-ledger: opt-in signed decision ledger (ADR 0005)
	scratch             bool
	delegate            bool
	delegateSet         bool
	delegateRole        string
	delegateRoleSet     bool
	dispatch            bool
	dispatchSet         bool
	dispatchRole        string
	dispatchRoleSet     bool
	interceptors        bool // -interceptors: full content chain on top of the always-on guards (#514/#439/#575)
	mcpStdio            stringSliceFlag
	mcpHTTP             stringSliceFlag
	mcpTools            stringSliceFlag
	mcpEnv              stringSliceFlag
	allowDestinations   stringSliceFlag
	noRag               bool
	noAutoIndex         bool
	progressive         bool
	grounding           bool
	noProjectContext    bool
	noGitContext        bool
	noCompress          bool
	noMemory            bool
	agentMemory         bool
	trace               bool
	telemetry           bool
	pressureWarn        int
	feedback            bool
	feedbackDB          string
	think               string
	planPath            string
	planWorkers         int
	planWorkersSet      bool
	approveEdits        bool
	approveGates        bool
	agentflowSrc        string
	agentflowEnv        stringSliceFlag // -agentflow-env: parent variable names Agentflow and its gates may receive
	agentflowStatus     bool
	agentflowResume     bool
	jsonOutput          bool
	evidencePath        string
	reviewManifest      string
	taskBriefPath       string // -task-brief: explicit Agentflow task brief for external -plan input
	taskBriefSet        bool
	workflowHandoffPath string // -workflow-handoff: exact route approved and materialized by planning mode
	workflowHandoffSet  bool
	workflowProfile     string // optional Agentflow-selected profile override
	workflowReason      string // required rationale paired with workflowProfile
	wfProfileSet        bool
	wfReasonSet         bool
	goal                string          // AgentFlow planning mode goal (-goal)
	goalSet             bool            // -goal was passed (distinguishes an explicit empty goal)
	approvePlanLock     bool            // -approve-plan-lock: non-interactive planning-mode lock approval
	outputFormat        string          // -output-format: text|json|stream-json (#352)
	outputFormatSet     bool            // -output-format was passed (distinguishes an explicit empty value)
	allowTools          stringSliceFlag // -allow-tool: exact gated tool names for headless runs (#352)

	trustProjectContext    string
	trustProjectContextSet bool

	consultantsConfig string // -consultants-config: explicit consultants.json path (#382)

	runtimeProfile    string // -runtime-profile: inspect|preview|trusted (ADR 0003)
	runtimeProfileSet bool   // -runtime-profile was passed
	profile           string // -profile: soft-deprecated alias for -runtime-profile (#387)
	profileSet        bool   // -profile was passed (distinguishes an explicit empty value)
	mode              string // -mode: plan|ask|edit|auto (ADR 0003)
	modeSet           bool   // -mode was passed
	// -sandbox host|seatbelt|bwrap and -sandbox-network denied|allowed (#576);
	// the Set fields distinguish an explicit value (an explicit -sandbox host
	// still selects Trusted). resolveSandbox turns them into the one policy.
	sandbox           string
	sandboxSet        bool
	sandboxNetwork    string
	sandboxNetworkSet bool
	// The declared toolchain for -sandbox seatbelt (#722): roots and env as
	// typed; run resolves the roots and the developer directory once.
	sandboxReadRoots    stringSliceFlag
	sandboxEnv          stringSliceFlag
	sandboxTempEnv      stringSliceFlag
	sandboxDeveloperDir bool
	// -credential-screen-budget: how long the credential screen may read the
	// workspace before each command. screenBudgetSet distinguishes a typed
	// value: validateFlags checks the range only then, so a zero nobody typed
	// stays the library's default.
	screenBudget    time.Duration
	screenBudgetSet bool
	// suppressAutoTools is resolved, not parsed: true under the Inspect
	// profile and in a native sandbox session, it keeps automatic retrieval
	// and the model memory tools from initializing (applyProfileGates).
	suppressAutoTools bool
}

// parseQuietly parses args without the flag package's own error output, which
// quotes argv (unknown flags, bad values) and so may echo secrets. Help still
// prints fs.Usage to helpOut (nil means stderr, the flag package default);
// every other failure becomes one value-free error.
func parseQuietly(fs *flag.FlagSet, args []string, helpOut io.Writer) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(helpOut)
		fs.Usage()
		return flag.ErrHelp
	}
	return golemText(invalidFlagsText(args))
}

// invalidFlagsText is parseQuietly's failure in golem's words and a count,
// never argv, so a subcommand prints it as its own line (#917).
func invalidFlagsText(args []string) string {
	return fmt.Sprintf("invalid command-line flags in %d argument(s); run with -help for usage", len(args))
}

func parseFlags(args []string) (flags, error) {
	var f flags
	fs := flag.NewFlagSet("golem", flag.ContinueOnError)
	fs.BoolVar(&f.version, "version", false, "print golem build version and exit")
	fs.BoolVar(&f.verbose, "v", false, "print startup details (sessions, memory, guards, model chain, permissions)")
	fs.StringVar(&f.configPath, "config", "", "path to models.json (default: auto-discover)")
	fs.StringVar(&f.useProfile, "use", "", "Model Profile ID to use for this run (e.g. curated/local or user/<name>; mutually exclusive with -config)")
	fs.StringVar(&f.root, "root", ".", "workspace root the tools are scoped to")
	fs.StringVar(&f.ollamaURL, "ollama-url", "", "override Ollama base URL")
	fs.StringVar(&f.baseURL, "base-url", "", "override the openai-compat backend base URL for the active model route (server root, without /v1); used exactly as given, disables discovery")
	fs.BoolVar(&f.noProbe, "no-probe", false, "disable openai-compat backend port discovery; explicit and configured URLs are still used as resolved")
	fs.BoolVar(&f.noCapProbe, "no-cap-probe", false, "disable the active tool-capability probe for undeclared models (catalog and explicit capabilities still apply)")
	fs.StringVar(&f.prompt, "p", "", "one-shot mode: run a single agent turn with this prompt and exit; only the final answer goes to stdout (implies -no-session -no-compress -no-memory; approval-gated tools are unavailable, so -allow-write/-allow-exec are ignored)")
	fs.StringVar(&f.ragDB, "rag-db", "", "path to a prebuilt RAG SQLite DB to enable the retrieve tool")
	fs.IntVar(&f.maxSteps, "max-steps", 0, "max agent steps per prompt (0 => default 16)")
	fs.IntVar(&f.warnTokens, "warn-tokens", defaultWarnTokens, "soft per-turn token warning threshold (0 disables; without this flag, the Model Profile's golem.warn_tokens applies)")
	fs.Float64Var(&f.warnCostUSD, "warn-cost", defaultWarnCostUSD, "soft per-turn estimated USD cost warning threshold (0 disables; without this flag, the Model Profile's golem.warn_cost_usd applies)")
	fs.IntVar(&f.inputCeiling, "input-ceiling", 0, "token input ceiling (0 => derive from model context)")
	fs.IntVar(&f.outputReserve, "output-reserve", 0, "token output reserve")
	fs.BoolVar(&f.noColor, "no-color", false, "disable ANSI styling (automatic for non-terminal output, NO_COLOR, or TERM=dumb)")
	fs.BoolVar(&f.noEditor, "no-editor", false, "disable TTY line editing and history; read plain lines from stdin")
	fs.BoolVar(&f.noSession, "no-session", false, "disable persistent session memory")
	fs.BoolVar(&f.fresh, "fresh", false, "start a new persistent session instead of resuming this workspace")
	fs.BoolVar(&f.allowWrite, "allow-write", false, "enable approval-gated write_file/edit_file tools")
	fs.BoolVar(&f.allowExec, "allow-exec", false, "enable the approval-gated run_command and background command tools (start/status/tail/stop)")
	fs.BoolVar(&f.strictApproval, "strict-approval", false, "suspend reusable approvals (session grants, /auto-edits) after outside content, unknown provenance, command output under Seatbelt or bwrap with network allowed, or a strong workspace detector hit with -interceptors. Each file write or edit, command, background start, verifier run and agent-memory write then asks [y/N] every time or is denied headlessly (including in -p even with -allow-tool). With -sandbox seatbelt|bwrap and -sandbox-network allowed those commands run with network denied (checked at startup). AgentFlow modes only perform the startup check")
	fs.BoolVar(&f.decisionLedger, "decision-ledger", false, "enable the opt-in signed decision ledger recording host approval-boundary events (zero impact when off)")
	fs.DurationVar(&f.screenBudget, "credential-screen-budget", 5*time.Second, "time the credential screen may spend reading the workspace before each command (5s to 5m); a longer budget makes a large workspace usable, not fast: every command waits for the read")
	fs.BoolVar(&f.scratch, "scratch", false, "run approved commands in a disposable snapshot of the workspace with .git omitted (requires -allow-exec): accident isolation on the host runtime, an enforced write boundary under a sandbox runtime; artifacts reach the real workspace only via approved promote_artifact (needs -allow-write)")
	fs.BoolVar(&f.delegate, "delegate", false, "enable the delegate_code tool (route a scoped codegen sub-task to a specialist model)")
	fs.StringVar(&f.delegateRole, "delegate-role", "coding", "model role the delegate_code tool routes to")
	fs.BoolVar(&f.dispatch, "dispatch", false, "enable the dispatch tool (bounded read-only exploration tasks use backend-governed concurrency; ungoverned routing stays serial)")
	fs.StringVar(&f.dispatchRole, "dispatch-role", "", "model role dispatch child agents route to (default: the primary agent chain, so children never force a model swap)")
	fs.BoolVar(&f.interceptors, "interceptors", false, "add the content interceptor pipeline (#436/#437/#438) on top of the always-on guards (#439/#555, always on since #575: argument invariants for named tools, exec-class egress labels, scoped-child refusal reporting): origin-sensitive injection detectors, all-origin supported secret/payment-card blocking across completed turns, exact blocking of configured credentials in tool calls and in request bodies sent to non-loopback openai-compat providers, and a canary; required by /consult; streaming output is not intercepted; risk appears at interactive tool-call and plan-lock prompts and successful REPL/-p stderr footers with or without this flag, but not verifier approval prompts; default off, see docs/security/interceptor-defaults-decision.md")
	fs.Var(&f.mcpStdio, "mcp-stdio", "attach an MCP server over stdio: \"[alias=]command args...\" (repeatable; runs in -root with a minimal environment; forward variables with -mcp-env)")
	fs.Var(&f.mcpHTTP, "mcp-http", "attach an MCP server over streamable HTTP: \"[alias=]https://endpoint\" (repeatable)")
	fs.Var(&f.mcpTools, "mcp-tools", "expose only these original tools of an attached MCP server: \"alias=name[,name...]\"; \"alias=\" exposes none (repeatable; the complete catalog is still verified and pinned)")
	fs.Var(&f.mcpEnv, "mcp-env", "forward named environment variables to an attached stdio MCP server: \"alias=NAME[,NAME...]\" (repeatable; values are read from golem's environment, never from the command line)")
	fs.Var(&f.allowDestinations, "allow-destination", "admit a remote model destination without prompting: \"<provider>/<canonical base URL>\" (repeatable; required for remote destinations in noninteractive runs)")
	fs.BoolVar(&f.noRag, "no-rag", false, "disable the retrieve tool entirely (ignore any auto index)")
	fs.BoolVar(&f.noAutoIndex, "no-auto-index", false, "disable startup auto-index refresh, which otherwise skips detected secret/payment-card files by default; existing auto indexes may still be used")
	fs.BoolVar(&f.progressive, "progressive", false, "generate and retrieve opt-in L0/L1 progressive source summaries; enable mixed context assembly")
	fs.BoolVar(&f.grounding, "grounding", false, "verify the final answer's claims against the retrieval evidence in the final prompt; prints one supported/partial/unsupported line (full report under -trace)")
	fs.StringVar(&f.trustProjectContext, "trust-project-context", "", "approve the exact project document snapshot (sha256: plus 64 lowercase hex digits)")
	fs.StringVar(&f.consultantsConfig, "consultants-config", "", "absolute path of consultants.json (default: <os.UserConfigDir>/go-llm/consultants.json; missing default disables /consult)")
	fs.BoolVar(&f.noProjectContext, "no-project-context", false, "do not load AGENTS.md project-context files into the system prompt")
	fs.BoolVar(&f.noGitContext, "no-git-context", false, "do not inject the repository snapshot (branch, status, recent commits) into the system prompt")
	fs.BoolVar(&f.noCompress, "no-compress", false, "disable post-turn conversation compression into a durable summary")
	fs.BoolVar(&f.noMemory, "no-memory", false, "disable explicit local memories (/remember, /memories, memory_search)")
	fs.BoolVar(&f.agentMemory, "agent-memory", false, "enable agent-authored memory records (agent_memory_* tools, /records; requires sessions)")
	fs.StringVar(&f.sessionID, "session", "", "explicit session id to resume or create (default: per-workspace)")
	// -trace persists a full per-run trace (may contain workspace/user content; for replay/eval),
	// except that a classified secret block suppresses the whole trace.
	// -telemetry appends content-light run metrics only (timings, route, usage,
	// and an optional secret-finding count; no prompt, output, or finding data).
	fs.BoolVar(&f.trace, "trace", false, "persist a content-full run trace per turn (outside the workspace; may contain workspace/user/memory content)")
	fs.BoolVar(&f.telemetry, "telemetry", false, "append content-light run telemetry (timings, route, usage; no prompt/output)")
	fs.IntVar(&f.pressureWarn, "pressure-warn", 75, "context-pressure warn threshold percent 1-100 (0 disables the warning line)")
	fs.BoolVar(&f.feedback, "feedback", false, "enable local behavioral feedback collection and retrieval ranking")
	fs.StringVar(&f.feedbackDB, "feedback-db", "", "override the behavioral feedback DB path (default: per-workspace under the data dir)")
	fs.StringVar(&f.think, "think", "", "reasoning control for the agent model: off, on, low, medium, high (default: model decides); no-op with a notice when the model does not support thinking")
	fs.StringVar(&f.planPath, "plan", "", "AgentFlow task mode (requires AgentFlow 1.x): path to a plan document (JSON) to lock and execute; requires both -approve-plan-edits and -approve-plan-gates; mutually exclusive with -p, -allow-write/-allow-exec, -rag-db, -delegate, -dispatch, and -mcp-*")
	fs.IntVar(&f.planWorkers, "plan-workers", 1, "AgentFlow task mode: maximum workers for the initial parallel plan cohort (positive; requires -plan)")
	fs.BoolVar(&f.approveEdits, "approve-plan-edits", false, "required in task mode: auto-approve step-scoped write/edit (still bounded by the step-scope and .agent guards)")
	fs.BoolVar(&f.approveGates, "approve-plan-gates", false, "required in task mode: auto-run plan-declared validation gates")
	fs.StringVar(&f.agentflowSrc, "agentflow-src", "", "run 'python3 -P -m agentflow' with PYTHONPATH=<checkout>/src instead of the agentflow binary (Python 3.11+)")
	fs.Var(&f.agentflowEnv, "agentflow-env", "forward one named parent environment variable to Agentflow and every gate it runs (repeatable; names only, values are read at launch)")
	fs.BoolVar(&f.agentflowStatus, "agentflow-status", false, "inspect the current Agentflow next action without mutation")
	fs.BoolVar(&f.agentflowResume, "agentflow-resume", false, "resume an existing Agentflow run serially; requires -plan and both plan approvals")
	fs.BoolVar(&f.jsonOutput, "json", false, "with -agentflow-status, relay Agentflow next-action JSON verbatim")
	fs.StringVar(&f.evidencePath, "evidence", "", "optional evidence sidecar JSON object/array recorded before lock in task mode")
	fs.StringVar(&f.reviewManifest, "review-manifest", "", "task mode: Agentflow review manifest to record and execute as finding-linked amendments; requires -plan")
	fs.StringVar(&f.taskBriefPath, "task-brief", "", "task mode: explicit Agentflow task brief JSON for an externally supplied plan (default: conservative exact-fact projection)")
	fs.StringVar(&f.workflowHandoffPath, "workflow-handoff", "", "task mode: approved workflow recommendation already materialized by planning mode")
	fs.StringVar(&f.workflowProfile, "workflow-profile", "", "Agentflow modes: explicitly select a workflow profile; requires -workflow-reason")
	fs.StringVar(&f.workflowReason, "workflow-reason", "", "Agentflow modes: non-empty rationale paired with -workflow-profile")
	fs.StringVar(&f.goal, "goal", "", "AgentFlow planning mode (requires AgentFlow 1.x): author and preview a traceable plan, require approval to lock it, then stop")
	fs.BoolVar(&f.approvePlanLock, "approve-plan-lock", false, "planning mode: print the plan preview and approve the lock without prompting (non-interactive -goal)")
	fs.StringVar(&f.outputFormat, "output-format", "text", "one-shot mode: stdout format — text (the final answer), json (one golem.result.v1 record), or stream-json (one protocol-v1 event per line, then the same record); requires -p")
	fs.StringVar(&f.runtimeProfile, "runtime-profile", "", "Runtime Profile ceiling: inspect (workspace reads only) or trusted (interactive TTY default); preview is reserved")
	fs.StringVar(&f.profile, "profile", "", "deprecated alias for -runtime-profile")
	fs.StringVar(&f.mode, "mode", "", "Permission Mode: plan (read-only), ask (prompt per write/command; interactive TTY default), edit (auto-approve workspace edits), or auto (auto-approve workspace edits and commands)")
	fs.StringVar(&f.sandbox, "sandbox", "", "command and -mcp-stdio sandbox for Trusted sessions: host (default), seatbelt (macOS) or bwrap (Linux); fails closed when unavailable; -mcp-stdio gets read-only workspace access; does not confine /consult, git context, -mcp-http or the /edit editor")
	fs.StringVar(&f.sandboxNetwork, "sandbox-network", "", "network policy for -sandbox seatbelt|bwrap: denied (default) or allowed")
	fs.Var(&f.sandboxReadRoots, "sandbox-read-root", "read-only toolchain directory for -sandbox seatbelt|bwrap commands (repeatable): readable and runnable, never writable; resolved to its canonical spelling at startup; refused if it overlaps the workspace or a credential or data store")
	fs.Var(&f.sandboxEnv, "sandbox-env", "set NAME=VALUE for -sandbox seatbelt|bwrap commands (repeatable) from a closed table: GOMODCACHE=<path inside a -sandbox-read-root>, GOPROXY=off, GOTOOLCHAIN=local, GOFLAGS=-buildvcs=false")
	fs.Var(&f.sandboxTempEnv, "sandbox-temp-env", "point NAME into each -sandbox seatbelt|bwrap command's private temp (repeatable) from a closed table: GOCACHE (<private temp>/gocache)")
	fs.BoolVar(&f.sandboxDeveloperDir, "sandbox-developer-dir", false, "for -sandbox seatbelt: declare the standalone Command Line Tools read-only (requires xcode-select to select them), so git, python3 and Go's VCS stamping run, and set GIT_CONFIG_NOSYSTEM=1, GIT_CONFIG_GLOBAL=/dev/null and PYTHONDONTWRITEBYTECODE=1")
	fs.Var(&f.allowTools, "allow-tool", "one-shot mode: mount and non-interactively approve one exact built-in gated tool by name (repeatable; write_file, edit_file, run_command, start_command, stop_command); creates no session grants; MCP tools and submit_plan are never eligible; requires -p")
	// main() prefixes "golem: " when it prints the error.
	if err := parseQuietly(fs, args, nil); err != nil {
		return flags{}, err
	}
	if fs.NArg() > 0 {
		return flags{}, golemText(fmt.Sprintf("golem: %d unexpected positional argument(s); every option must be a -flag", fs.NArg()))
	}
	f.think = strings.ToLower(f.think)
	switch f.think {
	case "", "off", "on", "low", "medium", "high":
	default:
		return flags{}, newIndexRefusal([]string{"invalid -think " + cappedQuotedField(f.think) + " (want off, on, low, medium, or high)"},
			"golem: invalid -think %q (want off, on, low, medium, or high)", f.think)
	}
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "trust-project-context":
			f.trustProjectContextSet = true
		case "p":
			f.promptSet = true
		case "plan-workers":
			f.planWorkersSet = true
		case "base-url":
			f.baseURLSet = true
		case "output-format":
			f.outputFormatSet = true
		case "goal":
			f.goalSet = true
		case "task-brief":
			f.taskBriefSet = true
		case "workflow-handoff":
			f.workflowHandoffSet = true
		case "workflow-profile":
			f.wfProfileSet = true
		case "workflow-reason":
			f.wfReasonSet = true
		case "runtime-profile":
			f.runtimeProfileSet = true
		case "profile":
			f.profileSet = true
		case "mode":
			f.modeSet = true
		case "sandbox":
			f.sandboxSet = true
		case "sandbox-network":
			f.sandboxNetworkSet = true
		case "credential-screen-budget":
			f.screenBudgetSet = true
		case "use":
			f.useProfileSet = true
		case "max-steps":
			f.maxStepsSet = true
		case "warn-tokens":
			f.warnTokensSet = true
		case "warn-cost":
			f.warnCostSet = true
		case "dispatch":
			f.dispatchSet = true
		case "dispatch-role":
			f.dispatchRoleSet = true
		case "delegate":
			f.delegateSet = true
		case "delegate-role":
			f.delegateRoleSet = true
		}
	})
	return f, nil
}

// shouldStartAutoIndex reports whether default REPL startup should run the
// background auto-index job. Flags only: auto-path and embed-chain errors are
// handled at the wiring site.
func shouldStartAutoIndex(f flags) bool {
	return !f.promptSet && !f.goalSet && !f.noAutoIndex && !f.noRag && f.ragDB == "" && !f.suppressAutoTools
}

func shouldPlanSummarize(f flags, autoErr, embChainErr error) bool {
	return !f.noCompress || (f.progressive && autoIndexEnabled(f, autoErr, embChainErr))
}

func destinationAdmissionInteractive(f flags, terminal bool) bool {
	return terminal && lineSourceModeFor(f) != sourceNone
}

// destinationTrustEligibleMode reports whether persistent interactive TOFU
// destination trust is active: strictly interactive TTY REPL sessions only.
// Headless -p, AgentFlow -plan/-goal, piped REPLs, and subcommands never
// read or persist TOFU records.
func destinationTrustEligibleMode(f flags, terminal bool) bool {
	return isREPLMode(f) && terminal
}

// autoIndexEnabled is the wiring gate for the background auto-index job:
// the flag decision plus the two startup resolution errors (auto index path,
// embedding chain) that force the immediate enableRetrieve path instead.
func autoIndexEnabled(f flags, autoErr, embChainErr error) bool {
	return shouldStartAutoIndex(f) && autoErr == nil && embChainErr == nil
}

// validateFlags rejects flag values flag.Parse cannot police.
func validateFlags(f flags) error {
	// First, so a profile error is never shadowed by a later mode check and
	// always runs before one-shot normalization drops a conflicting flag.
	if err := validateProfile(f); err != nil {
		return err
	}
	if err := validateModeFlags(f); err != nil {
		return err
	}
	if err := validateSandboxFlags(f); err != nil {
		return err
	}
	if f.useProfileSet && strings.TrimSpace(f.useProfile) == "" {
		return golemText("golem: -use requires a Model Profile ID (e.g. curated/local)")
	}
	if f.useProfile != "" && f.configPath != "" {
		return golemText("golem: -use and -config are mutually exclusive")
	}
	if f.useProfile != "" {
		if _, err := profiles.ParseID(f.useProfile); err != nil {
			return golemText("golem: -use must be a valid Model Profile ID (curated/<slug> or user/<slug>)")
		}
	}
	if f.screenBudgetSet && (f.screenBudget < agenttools.MinCredentialScreenBudget || f.screenBudget > agenttools.MaxCredentialScreenBudget) {
		text := fmt.Sprintf("golem: -credential-screen-budget %s is outside %s to %s", f.screenBudget, agenttools.MinCredentialScreenBudget, agenttools.MaxCredentialScreenBudget)
		return golemText(text)
	}
	if f.warnTokensSet && f.warnTokens < 0 {
		return golemText("golem: -warn-tokens must be >= 0")
	}
	if f.warnCostSet && (math.IsNaN(f.warnCostUSD) || math.IsInf(f.warnCostUSD, 0) || f.warnCostUSD < 0) {
		return golemText("golem: -warn-cost must be a finite number >= 0")
	}
	if err := agentflow.ValidateEnvNames(f.agentflowEnv); err != nil {
		return newIndexRefusal([]string{agentflowEnvRefusalFact(f.agentflowEnv)},
			"golem: -agentflow-env: %w", err)
	}
	if f.trustProjectContextSet {
		if f.noProjectContext {
			return golemText("-trust-project-context conflicts with -no-project-context")
		}
		if _, err := parseProjectContextDigest(f.trustProjectContext); err != nil {
			// /trust reads only err != nil; main's line names the format.
			return golemText(projectContextDigestFormat)
		}
	}
	if f.scratch && !f.allowExec {
		return golemText("golem: -scratch requires -allow-exec")
	}
	if f.agentflowStatus && f.agentflowResume {
		return golemText("golem: -agentflow-status and -agentflow-resume are mutually exclusive")
	}
	if f.jsonOutput && !f.agentflowStatus {
		return golemText("golem: -json is valid only with -agentflow-status")
	}
	if f.agentflowStatus || f.agentflowResume {
		mode := "-agentflow-status"
		if f.agentflowResume {
			mode = "-agentflow-resume"
		}
		if f.agentflowStatus && (f.planPath != "" || f.planWorkersSet || f.approveEdits || f.approveGates || f.taskBriefPath != "" || f.workflowHandoffPath != "") {
			return golemText("golem: " + mode + " is read-only and does not accept task execution flags")
		}
		if f.agentflowResume && f.planPath == "" {
			return golemText("golem: " + mode + " requires -plan")
		}
		if f.agentflowResume && f.planWorkers != 1 {
			return golemText("golem: " + mode + " requires -plan-workers=1")
		}
		if f.promptSet || f.goalSet || f.reviewManifest != "" || f.evidencePath != "" ||
			f.wfProfileSet || f.wfReasonSet || f.workflowProfile != "" || f.workflowReason != "" ||
			f.ragDB != "" || f.delegate || f.dispatch || len(f.mcpStdio) > 0 || len(f.mcpHTTP) > 0 || len(f.mcpTools) > 0 || len(f.mcpEnv) > 0 ||
			f.allowWrite || f.allowExec || f.approvePlanLock {
			return golemText("golem: " + mode + " cannot be combined with planning, setup, review, or ambient tool flags")
		}
	}
	if f.promptSet && strings.TrimSpace(f.prompt) == "" {
		// runCLI's one usage wrapper gives exit 2: -p is set and the
		// AgentFlow modes refused it above (#917 I3).
		return golemText("golem: -p requires a non-empty prompt")
	}
	// #352: the requires-p check comes FIRST, so a non-headless invocation gets
	// a plain mode error (exit 1) and never reaches the headless-classified
	// value check below.
	if f.outputFormatSet && !f.promptSet {
		return golemText("golem: -output-format requires -p (one-shot mode)")
	}
	// A zero-value flags struct is used by tests and helpers; parseFlags always
	// supplies the real default, "text". An explicitly empty value is invalid.
	if f.outputFormat != "" || f.outputFormatSet {
		if _, err := parseOutputFormat(f.outputFormat); err != nil {
			return err
		}
	}
	// Reject AgentFlow mode conflicts before newAllowToolSet can return
	// a one-shot usage error (exit 2) for an invalid tool name.
	if f.planPath != "" && f.promptSet {
		return golemText("golem: -plan (task mode) is incompatible with -p (one-shot)")
	}
	if f.goalSet && f.promptSet {
		return golemText("golem: -goal (planning mode) is incompatible with -p (one-shot)")
	}
	if len(f.allowTools) > 0 && !f.promptSet {
		return golemText("golem: -allow-tool requires -p (one-shot mode); the REPL approves interactively")
	}
	if _, err := newAllowToolSet(f.allowTools); err != nil {
		return err
	}
	if f.promptSet && (f.fresh || f.sessionID != "") {
		return golemText("golem: -p (one-shot) is incompatible with -session and -fresh")
	}
	if f.fresh && f.sessionID != "" {
		return golemText("golem: -fresh and -session are mutually exclusive")
	}
	if f.noRag && f.ragDB != "" {
		return golemText("golem: -no-rag and -rag-db are mutually exclusive")
	}
	if f.dispatchRole != "" && !f.dispatch {
		return golemText("golem: -dispatch-role requires -dispatch")
	}
	if f.pressureWarn < 0 || f.pressureWarn > 100 {
		return golemText("golem: -pressure-warn must be between 0 and 100")
	}
	if f.feedbackDB != "" && !f.feedback {
		return golemText("golem: -feedback-db requires -feedback")
	}
	if f.planWorkers < 0 || (f.planWorkersSet && f.planWorkers < 1) {
		return golemText("golem: -plan-workers must be positive")
	}
	if f.planPath == "" && (f.planWorkersSet || f.planWorkers > 1) {
		return golemText("golem: -plan-workers is valid only with -plan (task mode)")
	}
	if f.reviewManifest != "" && f.planPath == "" {
		return golemText("golem: -review-manifest is valid only with -plan (task mode)")
	}
	if f.taskBriefSet && strings.TrimSpace(f.taskBriefPath) == "" {
		return golemText("golem: -task-brief requires a non-empty path")
	}
	if f.taskBriefPath != "" && f.planPath == "" {
		return golemText("golem: -task-brief is valid only with -plan (task mode)")
	}
	if f.workflowHandoffSet && strings.TrimSpace(f.workflowHandoffPath) == "" {
		return golemText("golem: -workflow-handoff requires a non-empty path")
	}
	if f.workflowHandoffPath != "" && f.planPath == "" {
		return golemText("golem: -workflow-handoff is valid only with -plan (task mode)")
	}
	profileSet := f.wfProfileSet || f.workflowProfile != ""
	reasonSet := f.wfReasonSet || f.workflowReason != ""
	if profileSet != reasonSet ||
		(profileSet && (strings.TrimSpace(f.workflowProfile) == "" || strings.TrimSpace(f.workflowReason) == "")) {
		return golemText("golem: -workflow-profile and a non-empty -workflow-reason must be supplied together")
	}
	if (profileSet || reasonSet) && f.planPath == "" && !f.goalSet {
		return golemText("golem: -workflow-profile/-workflow-reason apply only to -goal or -plan Agentflow modes")
	}
	if f.workflowHandoffPath != "" && (profileSet || reasonSet) {
		return golemText("golem: -workflow-handoff already binds the approved route; do not pass -workflow-profile/-workflow-reason")
	}
	if f.planPath != "" && (f.allowWrite || f.allowExec) {
		return golemText("golem: -plan (task mode) uses -approve-plan-edits/-approve-plan-gates; do not pass -allow-write/-allow-exec")
	}
	if f.planPath != "" && f.ragDB != "" {
		return golemText("golem: -plan (task mode) does not use RAG; do not pass -rag-db")
	}
	if f.planPath != "" && f.delegate {
		return golemText("golem: -plan (task mode) does not attach delegate_code; proof-mode tools are built from the locked plan")
	}
	if f.planPath != "" && f.dispatch {
		return golemText("golem: -plan (task mode) does not attach dispatch; proof-mode tools are built from the locked plan")
	}
	if f.planPath != "" && (len(f.mcpStdio) > 0 || len(f.mcpHTTP) > 0 || len(f.mcpTools) > 0 || len(f.mcpEnv) > 0) {
		return golemText("golem: -plan (task mode) does not attach MCP tools; proof-mode tools are built from the locked plan")
	}
	if f.planPath != "" && (!f.approveEdits || !f.approveGates) {
		return golemText("golem: -plan (task mode) requires both -approve-plan-edits and -approve-plan-gates")
	}
	if f.goalSet && strings.TrimSpace(f.goal) == "" {
		return golemText("golem: -goal requires a non-empty goal")
	}
	if f.goalSet && f.planPath != "" {
		return golemText("golem: -goal (planning mode) is incompatible with -plan (task execution)")
	}
	if f.goalSet && (f.allowWrite || f.allowExec) {
		return golemText("golem: -goal (planning mode) is read-only; do not pass -allow-write/-allow-exec")
	}
	if f.goalSet && f.ragDB != "" {
		return golemText("golem: -goal (planning mode) does not use RAG; do not pass -rag-db")
	}
	if f.goalSet && f.delegate {
		return golemText("golem: -goal (planning mode) does not attach delegate_code")
	}
	if f.goalSet && f.dispatch {
		return golemText("golem: -goal (planning mode) does not attach dispatch")
	}
	if f.goalSet && (len(f.mcpStdio) > 0 || len(f.mcpHTTP) > 0 || len(f.mcpTools) > 0 || len(f.mcpEnv) > 0) {
		return golemText("golem: -goal (planning mode) does not attach MCP tools")
	}
	if f.goalSet && f.evidencePath != "" {
		return golemText("golem: -goal (planning mode) authors no evidence; do not pass -evidence")
	}
	if f.goalSet && (f.approveEdits || f.approveGates) {
		return golemText("golem: -goal (planning mode) does not execute; -approve-plan-edits/-approve-plan-gates apply to -plan")
	}
	if f.approvePlanLock && !f.goalSet {
		return golemText("golem: -approve-plan-lock applies to -goal (planning mode) only")
	}
	return nil
}

// applyTaskMode forces the same non-interactive, ambient-state-free defaults for
// AgentFlow task mode (-plan) that one-shot mode forces for -p, plus disabling
// RAG/auto-index: task mode drives a locked plan with a step-scoped toolset and
// must not open sessions, memory, compression, RAG, or the auto-index worker.
// It reports the flags in asked (the flags as passed) that it ignores.
func applyTaskMode(asked, f flags) (flags, []ignoredFlags) {
	if f.planPath == "" {
		return f, nil
	}
	ignored := agentflowIgnored(asked, modeTask)
	f.grounding = false
	f.noSession = true
	f.noCompress = true
	f.noMemory = true
	f.agentMemory = false
	f.noAutoIndex = true
	f.noRag = true
	return f, ignored
}

// applyGoalMode forces the same non-interactive, ambient-state-free defaults for
// AgentFlow planning mode (-goal) that task mode forces for -plan: the planner
// runs read-only with no session, memory, compression, RAG, auto-index, or
// feedback. Project-context (-no-project-context) is deliberately left untouched:
// AGENTS.md instructions are planning input, not ambient conversational state.
// It reports the flags in asked (the flags as passed) that it ignores.
func applyGoalMode(asked, f flags) (flags, []ignoredFlags) {
	if !f.goalSet {
		return f, nil
	}
	ignored := agentflowIgnored(asked, modePlanning)
	f.grounding = false
	// The planner force-disables extended thinking on its request, and
	// -think sets nothing else, so the flag cannot take effect. Clearing
	// it here also skips the think chain lookup entirely -- registry
	// metadata reads for a mode that authors one plan and exits (#476 D4).
	f.think = ""
	f.noSession = true
	f.noCompress = true
	f.noMemory = true
	f.agentMemory = false
	f.noAutoIndex = true
	f.noRag = true
	f.feedback = false
	f.feedbackDB = ""
	return f, ignored
}

// applyOneShotMode forces the scripting-safe defaults -p implies: no session
// persistence, no post-turn compression, no memory DB, and no approval-gated
// tools (there is no interactive approver to answer the prompt, so
// -allow-write/-allow-exec are dropped as a problem instead of dangling
// unanswerable approvals). It reports the flags in asked (the flags as
// passed) that it ignores; the gates and the names both read asked, so an
// entry always names a flag. No earlier mode changes the allow flags or
// -scratch, so f and asked agree on them.
func applyOneShotMode(asked, f flags) (flags, []ignoredFlags) {
	if !f.promptSet {
		return f, nil
	}
	var ignored []ignoredFlags
	f.noSession = true
	f.noCompress = true
	f.noMemory = true
	if asked.allowWrite || asked.allowExec {
		var names []string
		if asked.allowWrite {
			names = append(names, "-allow-write")
		}
		if asked.allowExec {
			names = append(names, "-allow-exec")
		}
		ignored = append(ignored, ignoredFlags{mode: modeOneShot, kind: ignoredApproval, flags: names})
		f.allowWrite = false
		f.allowExec = false
		if asked.scratch {
			ignored = append(ignored, ignoredFlags{mode: modeOneShot, kind: ignoredScratch, flags: []string{"-scratch"}})
			f.scratch = false
		}
	}
	return f, ignored
}

// normalizeFlags applies the mode rules to asked, the flags as passed, in
// run's order: task mode, planning mode, one-shot, then agent memory's session
// gate. It returns the effective flags, every
// flag a mode or gate ignored (rows A1-A9, in recorded order, each naming
// only flags in asked), and whether agent memory survives its gate.
// Normalization is the mode functions'; nothing here changes a flag.
func normalizeFlags(asked flags) (f flags, ignored []ignoredFlags, wantAgentMemory bool) {
	f, ignored = applyTaskMode(asked, asked)
	f, goal := applyGoalMode(asked, f)
	f, oneShot := applyOneShotMode(asked, f)
	ignored = append(append(ignored, goal...), oneShot...)
	wantAgentMemory, agentMemory := agentMemoryRequest(asked, f)
	if agentMemory != nil {
		ignored = append(ignored, *agentMemory)
	}
	return f, ignored, wantAgentMemory
}

// startupInfo is the startup lines decided before the session is built. The
// classifiers below split them: startupFixedDetails and startupStartDetails
// go to the -v details.
type startupInfo struct {
	backendLine       string
	activeUseCase     string // the mode's routing use case (#476 D5)
	suppliedByUseCase string // Defaults key that supplied the active role
	retrieveLine      string // "" for a partial index, which is a problem
	retrieveOmitted   bool
	retrieveRequested bool   // -rag-db, -no-rag, or auto suppress the generic no-index notice
	inputCeilingLine  string // "" for a default ceiling, which is a problem
	sessionLine       string
	memoryLine        string
	agentMemoryLine   string
	mcpLine           string
	delegateLine      string
	scratchLine       string
	dispatchLine      string // set only for -dispatch-role; a parent-following dispatch is a live detail
	interceptorLine   string
	consultLine       string
	// backendDetails are the backend details no chain check changes (#857
	// C2); mcpDetails the MCP truncation details (C14). Each sits with the
	// line it explains.
	backendDetails []string
	mcpDetails     []string
}

// summarizeNoticeInputs derives the three summarize-notice fields from the
// planned chains and the bundle's prices. An empty chain gives "" (recommendation
// mode runs with an empty active chain, and a skipped summarize route has none),
// so indexing never panics. priced is true only when the summarize model has a
// configured price with a nonzero Input or Output: a $0 price has no cost to
// lower.
func summarizeNoticeInputs(summarize, active []string, prices map[provider.ModelKey]config.ModelPrice) (summarizeModel, activeModel string, priced bool) {
	if len(summarize) > 0 {
		summarizeModel = summarize[0]
	}
	if len(active) > 0 {
		activeModel = active[0]
	}
	if key, ok := parseSelector(summarizeModel); ok {
		p := prices[key]
		priced = p.Input != 0 || p.Output != 0
	}
	return summarizeModel, activeModel, priced
}

// startupFixedDetails are the -v detail lines that cannot change after
// startup: the backend line first, its details after it, the MCP details
// after the MCP line. The discovery-miss and bootstrap details are not
// fixed: the view inserts them after the backend's (startupView.fixed).
// Their untrusted fields were cleaned where each line was built.
func startupFixedDetails(info startupInfo) []string {
	var out []string
	for _, group := range [][]string{
		{info.backendLine}, info.backendDetails,
		{info.memoryLine, info.agentMemoryLine, info.mcpLine}, info.mcpDetails,
		{info.delegateLine, info.scratchLine, info.dispatchLine, info.interceptorLine, info.consultLine},
	} {
		for _, l := range group {
			if l != "" {
				out = append(out, l)
			}
		}
	}
	if info.activeUseCase == config.UseCasePlanning && info.suppliedByUseCase != "" && info.suppliedByUseCase != info.activeUseCase {
		out = append(out, "planning route: using defaults."+info.suppliedByUseCase)
	}
	return out
}

// startupStartDetails are the -v detail lines true at startup only: the
// session, retrieval as it started, and a healthy input ceiling. /status
// shows its own retrieve row instead.
func startupStartDetails(info startupInfo) []string {
	// The generic no-index notice is only meaningful when retrieve was NOT
	// requested. When -rag-db was given but failed, a specific "retrieve
	// disabled: ..." warning already explains why.
	noIndex := ""
	if info.retrieveOmitted && !info.retrieveRequested {
		noIndex = "retrieve unavailable: no RAG index configured; using file/search tools"
	}
	var out []string
	for _, l := range []string{info.sessionLine, info.retrieveLine, noIndex, info.inputCeilingLine} {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// startupDispatchLine is the dispatch detail for chain, its head cleaned.
func startupDispatchLine(chain []string) string {
	head := "model recommendation"
	if len(chain) > 0 {
		head = displayField(chain[0])
	}
	return "dispatch: enabled -> " + head
}

// startupDelegateLine is the delegate detail, its selector cleaned.
func startupDelegateLine(head string) string {
	return "delegate: enabled -> " + displayField(head)
}

// startupMCPLine is the MCP detail, each blocked alias cleaned.
func startupMCPLine(attached, configured int, blocked []string) string {
	line := fmt.Sprintf("mcp: attached %d tool(s) from %d configured server(s)", attached, configured)
	if len(blocked) > 0 {
		cleaned := make([]string, len(blocked))
		for i, b := range blocked {
			cleaned[i] = displayField(b)
		}
		line += fmt.Sprintf("; blocked %d alias(es): %s", len(blocked), strings.Join(cleaned, ", "))
	}
	return line
}

// interceptorsFor is the ONE place the flag becomes a chain (#514 D2, #575):
// the startup orchestrator, every factory-built orchestrator, and every
// dispatch child derive exactly this list from the production flags value.
// Without -interceptors it is Golem's always-on deterministic guards; with it,
// the session's configured-secret guard when the binding carries one (#424,
// first, before the detectors), the full default chain, and the canary.
// Never empty.
func interceptorsFor(f flags, canary *canaryBinding) []agent.Interceptor {
	return interceptorsForWith(f, canary, canary.configuredInterceptor())
}

// defaultGuards is Golem's always-on subset of interceptor.Defaults (#575 D2,
// D4), selected by concrete type so construction and relative order stay the
// library's. ponytail: a new Defaults member stays off until it is named
// here, which keeps widening the default an explicit decision.
func defaultGuards() []agent.Interceptor {
	var out []agent.Interceptor
	for _, ic := range interceptor.Defaults() {
		switch ic.(type) {
		case interceptor.Invariants, interceptor.Egress, interceptor.ChildScopeDenials:
			out = append(out, ic)
		}
	}
	// Fail closed, like interceptor.mustInvariants: a re-typed or removed
	// library guard must not silently shrink the always-on set.
	if len(out) != 3 {
		panic(fmt.Sprintf("golem: default guards: matched %d of 3 in interceptor.Defaults", len(out)))
	}
	return out
}

// interceptorsNotice names the installed chain in the startup notice. The
// names come from the instances themselves, so the list cannot drift from
// what runs; the guards-only suffix is fixed text. The guards-only chain
// (#575) never claims "enabled".
func interceptorsNotice(full bool, ics []agent.Interceptor) string {
	names := make([]string, len(ics))
	for i, ic := range ics {
		names[i] = ic.Name()
	}
	if full {
		return "interceptors: enabled (" + strings.Join(names, ", ") + ")"
	}
	return "guards: " + strings.Join(names, ", ") + " (always on; -interceptors adds detectors, secrets, configured secrets, canary)"
}

// newOrchestratorFactory returns the session's orchestrator constructor. The
// session builds one per agentflow parallel worker on top of the startup
// orchestrator, and every one must see the same context policy: -progressive
// drives BOTH the Retrieve renderer and #331 mixed context assembly, from one
// flag.
//
// It takes flags rather than a bool so the production call site cannot pass a
// value other than the one -progressive parsed into.
//
// With -dispatch it also installs the per-run dispatch invocation cap, and
// with a workspace-declared verifier (#347) the post-write verification hook.
// It always installs interceptorsFor's chain: the deterministic guards, or
// the full default chain with -interceptors (#514/#439/#575).
// A typed-nil verifier would satisfy the interface and panic on first use
// (#347); the factory normalizes the concrete slot type it can receive so
// that guarantee does not rest on every call site.
func newOrchestratorFactory(caller agent.ModelCaller, f flags, verifier agent.Verifier, canary *canaryBinding) func() *agent.Orchestrator {
	return newOrchestratorFactoryChain(caller, f, verifier, interceptorsFor(f, canary))
}

// newOrchestratorFactoryChain is newOrchestratorFactory with the chain
// supplied by the caller instead of derived from the flags. Production always
// reaches it through newOrchestratorFactory; the #517 Secrets workflow table
// uses it to run Golem's exact composition under the guards-only chain and
// under guards plus Secrets.
func newOrchestratorFactoryChain(caller agent.ModelCaller, f flags, verifier agent.Verifier, chain []agent.Interceptor) func() *agent.Orchestrator {
	var opts []agent.Option
	if verifier = nonNilVerifier(verifier); verifier != nil {
		opts = append(opts, agent.WithVerifier(verifier))
	}
	if f.dispatch {
		// #282 coordination: cap dispatch INVOCATIONS per run so the parent
		// cannot bypass child-local limits by re-dispatching fresh children;
		// with the library's per-call task cap this bounds total children per
		// run. The option fails fast on a Run whose tool set omits the named
		// tool — sound here because -dispatch is rejected in -plan/-goal and
		// agentflow modes, so every Run through this factory carries the
		// dispatch tool.
		opts = append(opts, agent.WithToolInvocationLimit(agent.ToolInvocationLimit{
			Tool: agenttools.DispatchToolName,
			Max:  agenttools.DefaultDispatchCallsPerRun,
		}))
	}
	// #514 D2 / #575: the same chain on every orchestrator this factory
	// builds; dispatch children receive it through newDispatchTool from the
	// same flags value.
	opts = append(opts, agent.WithInterceptors(chain...))
	return func() *agent.Orchestrator {
		return agent.New(caller, golemruntime.NewContextManager(f.progressive), opts...)
	}
}

// isREPLMode reports the plain interactive REPL: not one-shot, not task or
// planning mode, not an Agentflow status/resume query. It is the only mode
// that dispatches slash commands, so it is the only mode whose orchestrator
// carries the #372 verifier slot.
func isREPLMode(f flags) bool {
	return !f.promptSet && f.planPath == "" && !f.goalSet && !f.agentflowStatus && !f.agentflowResume
}

func shouldShowAgentflowHint(f flags) bool { return isREPLMode(f) }

// nonNilVerifier maps a typed-nil *agenttools.VerifierSlot to a true nil
// interface, so agent.WithVerifier is never handed a value that only looks
// installed (#347).
func nonNilVerifier(v agent.Verifier) agent.Verifier {
	if s, ok := v.(*agenttools.VerifierSlot); ok && s == nil {
		return nil
	}
	return v
}

func main() {
	var fc fatalContext
	err := runCLI(&fc, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, productionRunHooks())
	os.Exit(finishCLI(err, fc, os.Stderr))
}

func productionRunHooks() runHooks {
	return runHooks{credentialStore: providerbootstrap.CommandCredentialStore()}
}

// finishCLI is main's final writer: it writes err's human line to stderr, if
// it has one, and returns the exit code main passes to os.Exit. A nil err and
// help (-h / -help) return 0 and write nothing.
func finishCLI(err error, fc fatalContext, stderr io.Writer) int {
	if err == nil {
		return 0
	}
	// -h / -help: the flag package already printed usage to stderr; help
	// is not a failure, so exit cleanly without a spurious "golem:" line.
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var statusErr *agentflowStatusExit
	if errors.As(err, &statusErr) {
		if statusErr.diagnostic != "" {
			_, _ = io.WriteString(stderr, golemLine(statusErr.diagnostic)+"\n")
		}
		return statusErr.ExitCode()
	}
	if code, ok := auditExitCode(err); ok {
		return code
	}
	// A command that rendered its own failure only needs the exit status.
	if !printsFailureLine(err) {
		return exitCodeFor(err)
	}
	_, _ = io.WriteString(stderr, fatalText(err, fc.facts, responseStyle(stderr, fc.noColor), fc.verbose, fc.headless))
	return exitCodeFor(err)
}

// printsFailureLine reports whether main writes a "golem: ..." line for err.
// It is false for help, an agentflow status exit with no diagnostic, an audit
// exit, and the failures whose own output is already rendered. run uses it so
// the blank line that sets that line off is written only when a line follows.
func printsFailureLine(err error) bool {
	if errors.Is(err, flag.ErrHelp) {
		return false
	}
	var statusErr *agentflowStatusExit
	if errors.As(err, &statusErr) {
		return statusErr.diagnostic != ""
	}
	if _, ok := auditExitCode(err); ok {
		return false
	}
	var cancelled *reportedModelsCancellation
	if errors.As(err, &cancelled) || errors.Is(err, errAllCheckPlansRefused) {
		return false
	}
	return !errors.Is(err, errIndexFailed) && !errors.Is(err, errOneShotFailed) && !errors.Is(err, errAgentflowTaskFailed) && !errors.Is(err, errSourceFailed)
}

// fatalContext is what main's final line needs from the run that failed: its
// repair facts and its -no-color choice. run fills it once they are known; a
// failure before then renders with none, and names nothing it cannot back.
type fatalContext struct {
	facts   repairFacts
	noColor bool
	verbose bool // -v: a fatal chain check shows its entries' Detail: lines
	// headless is a run with no session to restart: a fatal chain check's
	// repair says to run again (#917).
	headless bool
}

// fatalLine is main's final human text for err, newline included. A consent
// surface that could not be shown and a destination denial, a subcommand's
// included, read the failure view's facts on one line (#917), after the
// command or listing that failed when golem typed it. A failed chain check is
// drawn from its outcomes, with rf's repairs, in style. A failed golem models
// -json listing names its provider and bounded detail. A refused redirect is
// a fixed sentence: its text holds the server's Location. Anything else reads
// the failure view, "golem stopped" when golem can name nothing (#917).
// Each opens with one "golem: " (golemLine). Only the text changes, never
// err. It is fatalText without -v.
func fatalLine(err error, rf repairFacts, style consoleStyle) string {
	return fatalText(err, rf, style, false, false)
}

// fatalText is fatalLine with -v: a failed chain check's entries also show
// their Detail: lines when verbose (#857 Decision 11).
func fatalText(err error, rf repairFacts, style consoleStyle, verbose, headless bool) string {
	if errors.Is(err, errConsentNotShown) {
		return golemLine(consentLead(err)+describeFailure(err).line(consentNotShownText)) + "\n"
	}
	if oe, ok := preflightOutcomesOf(err); ok {
		return renderFatalPreflight(oe, rf, style, verbose, headless)
	}
	if denied := (*provider.DestinationDeniedError)(nil); errors.As(err, &denied) {
		lead := ""
		if failed := (*modelsInventoryError)(nil); errors.As(err, &failed) {
			lead = failed.lead()
		}
		return golemLine(lead+describeFailure(err).line(destinationNotAdmittedText)) + "\n"
	}
	if errors.Is(err, provider.ErrRedirectRefused) {
		return golemLine(redirectRefusedText) + "\n"
	}
	if failed := (*modelsInventoryError)(nil); errors.As(err, &failed) {
		return golemLine(failed.line()) + "\n"
	}
	// Everything else is the failure view: golem's facts and at most a safe
	// cause, never err's own text (#917 §6.7).
	return golemLine(describeFailure(err).line(fatalFallbackText)) + "\n"
}

// fatalFallbackText is main's last line when golem can name nothing.
const fatalFallbackText = "golem stopped"

// consentLead names the command whose question could not be shown, when golem
// typed it: a slash command, or a recipe's model hint.
func consentLead(err error) string {
	if c := (*commandConsentError)(nil); errors.As(err, &c) {
		return c.command + ": "
	}
	if errors.Is(err, errRecipeHintRefused) {
		return recipeHintRefusedLead
	}
	return ""
}

// redirectRefusedText is the human text of a refused redirect. The guard
// returns provider.ErrRedirectRefused inside the *url.Error net/http
// builds from the server's Location header, so the error's text is the
// server's and no configured name is typed beside it (#857 X1).
const redirectRefusedText = "a model server answered with a redirect, which golem does not follow; check that the provider's base_url is the address the server serves"

// golemLine is s behind one "golem: ". Many errors are built as
// "golem: ...", and main must not print the prefix twice. Only the text
// changes, never err.
func golemLine(s string) string {
	return "golem: " + strings.TrimPrefix(s, "golem: ")
}

// rootRepair is the way out of a -root golem cannot use.
const rootRepair = "pass an existing directory to -root, or run golem from it"

// rootFact names the -root that failed and what is wrong with it: the typed
// value, or the working directory when -root kept its default.
func rootFact(typed, what string) string {
	if typed == "." {
		return "the working directory " + what
	}
	return "-root " + cappedQuotedField(typed) + " " + what
}

// rootRefusal is a -root that could not be resolved. Its Error() is the
// "resolve root: " text it replaced.
func rootRefusal(typed string, err error) error {
	return newIndexRefusal([]string{withErrno(rootFact(typed, "could not be resolved"), err), rootRepair}, "resolve root: %w", err)
}

// renderFatalPreflight is main's final text for a failed chain check: one
// summary and every entry, worded for a startup that does not happen, with
// their Detail: lines when verbose. The backend warnings folded into the
// error are machine text; the failure flush draws them as problems (#857).
func renderFatalPreflight(oe *preflightOutcomeError, rf repairFacts, style consoleStyle, verbose, headless bool) string {
	entries := outcomeEntries(groupOutcomes(oe.outcomes, rf, false), callerFatal, rf)
	if headless { // no session to restart
		entries = rewordRestart(entries, "then run again")
	}
	return renderCommandResponse(style, "golem: ", fatalSummary(oe, rf), entries, verbose, true) + "\n"
}

// fatalSummary names the chain whose check failed.
func fatalSummary(oe *preflightOutcomeError, rf repairFacts) string {
	const failed = " chain failed its tool-capability check"
	chain := chainAgent
	if len(oe.outcomes) > 0 {
		chain = oe.outcomes[0].chain // one check, one chain
	}
	switch {
	case chain == chainDispatch:
		return "the dispatch" + failed
	case chain == chainRecommend:
		for _, o := range oe.outcomes {
			if o.cause != outcomeLookupFailed || o.key.Provider != "" {
				return recommendationUnconfirmed
			}
		}
		return "model recommendation could not list any models"
	case rf.defaultsKey == "defaults.planning": // a -goal run
		return "the planning" + failed
	}
	return "the agent" + failed
}

// discardIfConsentNotShown is run's last step when a consent surface could not
// be shown (errConsentNotShown): golem is about to exit without reading what
// the user typed or pasted for it, and the shell it exits to would run that
// input. On a terminal stdin it discards the queued input; on any other error,
// or a stdin that is not a terminal, it does nothing. A failed discard is
// joined into runErr, so the user learns the input may reach the shell.
func discardIfConsentNotShown(runErr error, stdin *os.File, isTerminal func(int) bool, discard func(*os.File) error) error {
	if !errors.Is(runErr, errConsentNotShown) || stdin == nil || !isTerminal(int(stdin.Fd())) {
		return runErr
	}
	if err := discard(stdin); err != nil {
		return errors.Join(runErr, &typeaheadDiscardError{cause: err})
	}
	return runErr
}

func colorEnabled(out *os.File, noColor bool) bool {
	fd := int(out.Fd())
	ops := consoleTermOps{}
	return colorPermitted(noColor) && ops.IsTerminal(fd) && ops.supportsANSI(fd)
}

// colorPermitted holds the flag/environment gates separately from the TTY
// probe so their truth table is testable without a terminal.
func colorPermitted(noColor bool) bool {
	return !noColor && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

// runHooks exposes only the process lifecycle boundaries that package tests
// must control or observe deterministically. A zero value is the production
// path; it neither replaces composition nor coordinates shutdown.
type runHooks struct {
	canaryEntropy       io.Reader
	openFeedback        func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error)
	startAutoIndex      func() func()
	afterAutoIndexStart func(lineSourceMode, *readyRetrieve, *feedbackService) error
	afterCheckpointOpen func(*checkpointStore) error
	// forceLazyPreflight enables lazy interactive provider preflight in piped
	// cross-OS tests where stdin is not a TTY (#946). Production leaves it false.
	forceLazyPreflight bool
	// turnGateOptions shortens the turn gate's windows in tests (#946).
	turnGateOptions []turnGateOption
	// afterBackgroundReady runs once in the interactive branch, after the exec
	// tools are registered and the background manager's replCtx shutdown
	// binding is in place (#346). It receives the real manager (nil when
	// -allow-exec is off), the registered exec tools, and the REPL cancel
	// function, so lifecycle tests can start real jobs and drive host-context
	// cancellation through run.
	afterBackgroundReady func(*agenttools.BackgroundManager, []agent.Tool, context.CancelFunc)
	// afterSessionReady runs once, immediately after the replSession is built
	// and every startup decision that can disable a feature has been applied.
	// It is the only place a test can observe what the session actually got
	// (#348 wires -grounding through five separate points), and returning an
	// error stops the run before any input is read.
	afterSessionReady func(*replSession) error
	closed            func(string)
	// stdinTerminal overrides realTermOps{}.IsTerminal(stdin) for deterministic
	// interactive TTY posture tests without requiring a PTY.
	stdinTerminal *bool
	// stderrTerminal overrides realTermOps{}.IsTerminal(stderr) for
	// deterministic startup confirmation tests when stderr is redirected.
	stderrTerminal *bool
	// confirmHostAuto overrides the startup [y/N] confirmation reader for
	// -mode auto on an unsandboxed host.
	confirmHostAuto func(context.Context, string) (bool, error)
	// credentialStore supplies the OS credential store (productionRunHooks) or
	// an in-memory fake in tests (#690). nil disables store lookups so unit
	// tests never touch the host OS Keychain.
	credentialStore config.CredentialStore
}

func formatFeedbackReport(report feedbackReport) string {
	reasons := make([]string, 0, len(report.reasons))
	for reason, count := range report.reasons {
		if count != 0 {
			reasons = append(reasons, fmt.Sprintf("%s:%d", reason, count))
		}
	}
	if report.attempted == 0 && report.completed == 0 && report.dropped == 0 && len(reasons) == 0 && report.presentationDuplicates == 0 && report.presentationJoinMisses == 0 {
		return ""
	}
	sort.Strings(reasons)
	dropReasons := "none"
	if len(reasons) > 0 {
		dropReasons = strings.Join(reasons, ",")
	}
	return fmt.Sprintf("behavioral feedback: attempted=%d completed=%d dropped=%d drop_reasons=%s duplicates=%d join_misses=%d",
		report.attempted, report.completed, report.dropped, dropReasons, report.presentationDuplicates, report.presentationJoinMisses)
}

// runtimeWarning is the golem.Runtime OnWarning the CLI installs: each
// warning is one stderr line worded from its type, never from its text.
func runtimeWarning(stderr io.Writer) func(error) {
	return func(err error) {
		var compression *golemruntime.CompressionWarning
		var hardening *golemruntime.SessionHardeningWarning
		line := "warning: a background session step failed"
		switch {
		case errors.As(err, &compression) && compression.Saving:
			line = "warning: the compressed conversation was not saved: " + causeOr(err, "the session database reported an error")
		case errors.As(err, &compression):
			line = withCause("warning: conversation compression failed", err)
		case errors.As(err, &hardening):
			line = "warning: session files could not be secured: " + causeOr(err, "their permissions could not be set")
		}
		_, _ = fmt.Fprintln(stderr, line)
	}
}

// retrievalCloseLine is the late line for a retrieval store that failed to
// close at exit.
func retrievalCloseLine(err error) string {
	return "warning: retrieval close failed: " + causeOr(err, "the index database reported an error")
}

// run is runCLI with no fatal context, as the in-process tests call it.
func run(args []string, stdin *os.File, stdout, stderr *os.File, testHooks ...runHooks) error {
	return runCLI(nil, args, stdin, stdout, stderr, testHooks...)
}

// runCLI is golem's whole run. fc, when not nil, receives what main's final
// line needs as soon as run knows it.
func runCLI(fc *fatalContext, args []string, stdin *os.File, stdout, stderr *os.File, testHooks ...runHooks) (runErr error) {
	// Registered first so it runs last: withLineSource has closed the line
	// source, so the terminal is cooked again, before queued input is dropped.
	defer func() {
		runErr = discardIfConsentNotShown(runErr, stdin, realTermOps{}.IsTerminal, discardTypedAhead)
	}()
	// One per run: startup blocks on stderr are one blank line apart. On a
	// failure, a last separator sets main's fatal line one block below them.
	spacer := &blockSpacer{}
	// The startup view: recorded as setup decides, printed once at the mode's
	// transition (startupView.transition).
	view := &startupView{}
	turnStarted := false // set just before a turn, plan or REPL runs: output after it is not a startup block, so no separator
	defer func() {
		if runErr != nil && !turnStarted && printsFailureLine(runErr) {
			spacer.separate(stderr)
		}
	}()
	var hooks runHooks
	if len(testHooks) > 0 {
		hooks = testHooks[0]
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "mcp":
			return runMCPTrust(context.Background(), args[1:], stdout, stderr)
		case "audit":
			return runAudit(context.Background(), args[1:], stdout, stderr)
		case "credentials":
			return runCredentials(args[1:], stdin, stdout, stderr, hooks.credentialStore)
		case "destinations":
			return runDestinations(context.Background(), args[1:], stdout, stderr)
		case "index":
			return runIndexWithStore(context.Background(), args[1:], stdout, stderr, hooks.credentialStore)
		case "models":
			return runModelsWithStore(context.Background(), args[1:], stdout, stderr, hooks.credentialStore)
		case "ops":
			return runOps(context.Background(), args[1:], stdin, stdout, stderr)
		case "source":
			return runSourceWithStore(context.Background(), args[1:], stdin, stdout, stderr, hooks.credentialStore)
		case "use":
			return runUse(context.Background(), args[1:], stdout, stderr)
		case "workbench":
			deps := defaultWorkbenchDeps()
			deps.storedKeys = storedKeyPresence(hooks.credentialStore)
			return runWorkbenchCommand(context.Background(), args[1:], stdin, stdout, stderr, deps)
		default:
			// Unquoted: the argument may be a pasted secret.
			return golemText("unknown command (did you mean \"audit\", \"credentials\", \"destinations\", \"index\", \"models\", \"ops\", \"source\", \"use\", \"workbench\", or \"mcp\"?)")
		}
	}

	f, err := parseFlags(args)
	if err != nil {
		// #352: promptSet is unknowable on a parse failure, so headless intent
		// comes from the raw argv. flag.ErrHelp survives the wrap for main()'s
		// exit-0 check.
		return maybeUsageError(err, argsRequestOneShot(args))
	}
	if f.version && (f.promptSet || f.outputFormatSet || len(f.allowTools) > 0) {
		return maybeUsageError(golemText("golem: -version cannot be combined with one-shot flags"), headlessExitApplies(f))
	}
	if f.version {
		_, _ = fmt.Fprintln(stdout, versionString())
		return nil
	}
	if err := validateFlags(f); err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}
	// #352: resolve "-p -" immediately after validation and before anything
	// else reads f.prompt. The TTY probe uses the run() stdin descriptor, so
	// tests drive it with ordinary files.
	if stdinPromptRequested(f) {
		p, perr := resolveStdinPrompt(stdin, realTermOps{}.IsTerminal(int(stdin.Fd())))
		if perr != nil {
			return perr
		}
		f.prompt = p
	}
	if f.promptSet {
		if len(f.prompt) > maxGoalBytes {
			return newUsageError([]string{fmt.Sprintf("-p prompt exceeds %d bytes", maxGoalBytes)}, "golem: -p prompt exceeds %d bytes", maxGoalBytes)
		}
		if !utf8.ValidString(f.prompt) {
			return newUsageError([]string{"-p prompt must be valid UTF-8"}, "golem: -p prompt must be valid UTF-8")
		}
	}
	// #352: the value was validated above, so this cannot fail; the error is
	// still checked rather than discarded.
	outFormat, ferr := parseOutputFormat(f.outputFormat)
	if ferr != nil {
		return maybeUsageError(ferr, headlessExitApplies(f))
	}
	mcpServers, merr := parseMCPServers(f.mcpStdio, f.mcpHTTP)
	if merr != nil {
		return maybeUsageError(golemText("golem: invalid MCP server specification"), headlessExitApplies(f))
	}
	mcpServers, merr = applyMCPTools(mcpServers, f.mcpTools)
	if merr != nil {
		return maybeUsageError(fmt.Errorf("golem: %w", merr), headlessExitApplies(f))
	}
	// #857: the ignored-flag problems name only flags as passed. They are
	// recorded now, so the failure flush prints them; the
	// -allow-write/-allow-exec entry (approval) learns what -allow-tool
	// mounted once the gated tools are built.
	f, ignored, wantAgentMemory := normalizeFlags(f)
	approvalAt := -1 // the approval entry's index in view.problems
	var approval ignoredFlags
	for _, ig := range ignored {
		if ig.kind == ignoredApproval {
			approvalAt, approval = len(view.problems), ig
		}
		view.problems = append(view.problems, ig.problem())
	}
	stdinTerm := stdin != nil && realTermOps{}.IsTerminal(int(stdin.Fd()))
	if hooks.stdinTerminal != nil {
		stdinTerm = *hooks.stdinTerminal
	}
	interactiveTTY := isREPLMode(f) && stdinTerm
	// #387 / ADR 0003: resolved after normalization, so a dropped flag selects
	// nothing; bare interactive TTY REPL defaults to Trusted + ask, while piped
	// non-TTY REPL and headless -p stay Inspect + plan.
	profile, profileNotice, profileReason := resolveProfileFor(f, interactiveTTY)
	resolvedMode := resolveMode(f, profile)
	view.profileReason = profileReason
	// #576: the one frozen policy every exec mount, verifier, slot and the
	// runtime receive; validateFlags already rejected bad values.
	sandbox := resolveSandbox(f)
	f = applyProfileGates(f, profile, sandbox)
	cliFlags := f // before the profile's golem defaults: what /use merges the next profile's onto
	if p := feedbackNoRagProblem(f); p != nil {
		view.problems = append(view.problems, *p)
	}
	retrievalEnabled := !f.suppressAutoTools && !f.noRag

	root, err := filepath.Abs(f.root)
	if err != nil {
		return maybeUsageError(rootRefusal(f.root, err), headlessExitApplies(f))
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return maybeUsageError(rootRefusal(f.root, err), headlessExitApplies(f))
	}
	// #576: a native backend this host cannot honor fails here, before any
	// config, store, session, MCP connection or provider is touched, and never
	// falls back to host. Descriptors the launcher left inheritable are
	// cleared first, before this probe or any spawn; host sessions keep them.
	if nativeSandbox(sandbox) {
		clearInheritedDescriptors()
		// #722, #934: once per run and after the descriptors are cleared, since
		// the developer directory comes from a spawned xcode-select. Sandbox
		// flag/setup refusals classify as caller usage errors (exit 2) under -p
		// like every other pre-run flag check.
		if sandbox, err = declareToolchain(context.Background(), sandbox, f); err != nil {
			return maybeUsageError(err, headlessExitApplies(f))
		}
		if err := validateSandbox(sandbox, root); err != nil {
			return maybeUsageError(sandboxRefusal(sandbox, false, err), headlessExitApplies(f))
		}
		// #584: -strict-approval runs an exposed conversation's commands on
		// the network-denied copy; a copy this host cannot run refuses here.
		if f.strictApproval && sandbox.AllowNetwork {
			denied := sandbox
			denied.AllowNetwork = false
			if err := validateSandbox(denied, root); err != nil {
				return maybeUsageError(sandboxRefusal(denied, true, err), headlessExitApplies(f))
			}
		}
	}
	mcpServers, merr = withMCPPolicyAndSandbox(root, mcpServers, len(f.mcpStdio), f.mcpEnv, sandbox)
	if merr != nil {
		return maybeUsageError(fmt.Errorf("golem: %w", merr), headlessExitApplies(f))
	}

	ctx := context.Background()
	if f.agentflowStatus {
		return runAgentflowStatus(ctx, stdout, root, f.agentflowSrc, f.agentflowEnv, f.jsonOutput)
	}

	stderrTerm := stderr != nil && realTermOps{}.IsTerminal(int(stderr.Fd()))
	if hooks.stderrTerminal != nil {
		stderrTerm = *hooks.stderrTerminal
	}
	if bannerEligible(f, stdinTerm, stderrTerm) {
		// Not a consent surface: a failed write is ignored.
		_ = spacer.writeBlock(stderr, renderBanner(styleFor(stderr, f.noColor), baseVersion()))
	}

	// ADR 0003: activating -mode auto on an unsandboxed host requires one
	// explicit [y/N] confirmation BEFORE contacting providers or acquiring
	// the exclusive checkpoint lease.
	if isREPLMode(f) && resolvedMode == modeAuto && !nativeSandbox(sandbox) {
		if err := confirmHostAutoStartup(ctx, stdin, stderr, stdinTerm, stderrTerm, hooks.confirmHostAuto); err != nil {
			return err
		}
	}

	compactStartup := interactiveTTY && !f.verbose

	projectState, pendingTrust, deferredProject, err := preflightProjectContextDeferred(ctx, stderr, root, f, spacer, compactStartup)
	if err != nil {
		reportPreRunFailure(stdout, outFormat, "project_context_untrusted", err)
		return err
	}
	view.skillCollisions = projectState.skillCollisions
	view.skills = projectState.skillIssues
	if skillErr := checkStartupHeadlessSkill(root, f, &projectState, pendingTrust); skillErr != nil {
		_, _ = fmt.Fprintln(stderr, describeFailure(skillErr).line("workspace skill refused"))
		reportPreRunFailure(stdout, outFormat, "project_context_untrusted", skillErr)
		return skillErr
	}
	view.deferredProject = deferredProject
	defer func() {
		if runErr != nil && !view.printed {
			view.flushDeferredProject(stderr, spacer)
		}
	}()
	grants := newApprovalGrants()
	generation := agenttools.NewWorkspaceGeneration()
	grants.bindGeneration(generation)

	// #352: config load/resolution failures are caller errors (exit 2) on the
	// headless surface; the classification stops at these pure-config sites —
	// provider bootstrap, discovery, and probing below stay exit 1 (a provider
	// failure is never caller misuse).
	cfg, origin, activeProfileID, err := loadStartupConfig(ctx, f, interactiveTTY)
	if err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}
	warnLiteralAPIKeys(stderr, spacer, cfg)
	// #943: merge advisory profile "golem" defaults AFTER Runtime
	// Profile and sandbox are resolved from explicit CLI flags, and BEFORE
	// route planning and destination admission.
	var defaultNotices []attentionEntry
	f, defaultNotices = applyGolemDefaults(f, cfg, profile, sandbox)
	view.problems = append(view.problems, defaultNotices...)
	loaded := cfg != nil
	autoDBPath, autoWorkspaceID, autoErr := indexDBPathForWorkspace(os.Getenv, root)

	// #477 required ordering: resolve every enabled route and build the
	// frozen network plan BEFORE any outbound byte, admit the manifest,
	// only then discover, bootstrap, refresh, probe, or infer.
	//
	// The active route is mode-selected (#476 D3): plan authoring in -goal
	// mode routes as "planning", everything else as "agent". One value feeds
	// admission, discovery targeting, preflight, the input ceiling, and the
	// caller, so no seam can quietly disagree about which route is live.
	// Defensive guard (I2 §C): validated models.json already guarantees route
	// planning succeeds; kept checked rather than discarded (#934).
	activeRoute, err := planActiveRoute(cfg, f.goalSet)
	if err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}
	plan := chainPlanFor(activeRoute)
	// Embedding is feature-gated, not optional-recommend: an absent or
	// unresolvable embedding default disables RAG later with the same
	// warning it always has, and plans no route.
	embChain, embChainErr := embeddingChain(cfg)
	routes := []providerbootstrap.PlannedRoute{activeRoute}
	var summarizeRoute providerbootstrap.PlannedRoute
	if shouldPlanSummarize(f, autoErr, embChainErr) {
		// Defensive guard (I2 §C): validated config already checks defaults.summarize.
		summarizeRoute, err = providerbootstrap.PlanOptionalUseCaseRoute(cfg, config.UseCaseSummarize)
		if err != nil {
			return maybeUsageError(err, headlessExitApplies(f))
		}
		routes = append(routes, summarizeRoute)
	}
	if embChainErr == nil && retrievalEnabled {
		routes = append(routes, providerbootstrap.PlannedRoute{UseCase: embeddingUseCase, Chain: embChain})
	}
	if f.grounding {
		routes = append(routes, groundingRoutes(cfg)...)
	}
	var dchain []string
	var droles [][]string
	// The dispatch route's slot when it follows the parent (a /model set
	// replaces it); -dispatch-role keeps its own route.
	dispatchSlot := -1
	if f.dispatch {
		// -dispatch is rejected in goal mode at validation, so whenever this
		// branch runs the active route IS the agent route the children
		// default to.
		dentries, derr := resolveDispatchChain(cfg, f.dispatchRole, activeRoute)
		if derr != nil {
			return maybeUsageError(derr, headlessExitApplies(f))
		}
		droute := dispatchRoute(dentries)
		dchain, droles = droute.Chain, droute.Roles
		if f.dispatchRole == "" {
			dispatchSlot = len(routes)
		}
		routes = append(routes, droute)
	}
	var delegateChain []string
	if f.delegate {
		delegateChain, err = resolveDelegateChain(cfg, f.delegateRole)
		if err != nil {
			return maybeUsageError(err, headlessExitApplies(f))
		}
		routes = append(routes, providerbootstrap.PlannedRoute{UseCase: delegateUseCase, Chain: delegateChain})
	}

	explicitURL, urlSource, err := explicitBaseURL(f.baseURL, f.baseURLSet, os.LookupEnv)
	if err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}
	targetKey, _, targetOK := openAICompatTargetFromRoute(cfg, activeRoute)
	var override compatURLOverride
	if explicitURL != "" && targetOK {
		// The explicit override lands in the EFFECTIVE config before the
		// manifest derives (I9): what the user consents to is what dials.
		override = compatURLOverride{provider: targetKey, url: explicitURL, source: urlSource}
	}
	eff, err := providerbootstrap.Materialize(cfg, f.ollamaURL, override.provider, override.url)
	if err != nil {
		return maybeUsageError(destinationURLRefusal(err, cfg, f.ollamaURL, override), headlessExitApplies(f))
	}
	warnCredentialLookupErrors(stderr, spacer, eff, eff.ResolveCredentials(origin.Source, hooks.credentialStore))
	// Retained on sess.selection: a mid-session /model set plans its
	// candidate under the SAME options, so the two plans cannot disagree
	// about which metadata edges exist. Defensive guard (I2 §C): Materialize
	// and route planning already validated inputs; kept checked rather than discarded.
	planOpts := providerbootstrap.PlanOptions{CapabilityProbes: !f.noCapProbe}
	netPlan, err := providerbootstrap.BuildNetworkPlan(eff, routes, planOpts)
	if err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}

	gate := provider.NewDestinationGate()
	interactive := destinationAdmissionInteractive(f, stdinTerm)
	tofuEligible := destinationTrustEligibleMode(f, stdinTerm)
	tofuSuppressed := new(atomic.Bool)
	var tofuStore *destinationTrustStore
	var tofuStoreErr error
	if tofuEligible {
		tofuStore, tofuStoreErr = newDestinationTrustStore(os.Getenv, root)
	}
	keySources := keySourceLines(eff.Config())
	admCfg := destinationAdmissionConfig{
		Gate:             gate,
		Edges:            netPlan.Edges,
		AllowFlags:       f.allowDestinations,
		Interactive:      interactive,
		Out:              stderr,
		KeySources:       keySources,
		RemoteIdentities: remoteGrantIdentities(eff.Config()),
		NoColor:          f.noColor,
		Spacer:           spacer,
		TOFUEligible:     tofuEligible,
		TOFUStore:        tofuStore,
		TOFUStoreErr:     tofuStoreErr,
		TOFUOrigin:       tofuOriginForConfig(origin, activeProfileID, root),
		TOFUSuppressed:   tofuSuppressed,
		QuietCovered:     compactStartup,
	}
	if tofuEligible {
		admCfg.PromptChoice = startupPromptChoice(stdin, stderr)
	} else {
		admCfg.PromptYN = startupPromptYN(stdin, stderr)
	}
	adm, err := newDestinationAdmission(admCfg)
	if err != nil {
		return maybeUsageError(err, headlessExitApplies(f))
	}
	if err := adm.ensure(ctx); err != nil {
		// #352: a destination-admission denial is a typed local policy
		// decision — a caller error (exit 2) on the headless surface, and one
		// of the two pre-run failures that still writes a result record.
		reportPreRunFailure(stdout, outFormat, resultCodeDestDenied, err)
		return maybeUsageError(err, headlessExitApplies(f))
	}
	// The failure flush (#857): a setup step that fails after admission
	// prints the problems recorded so far, once, before main's fatal line.
	// Registered after the separator defer, so it runs first and the fatal
	// line keeps its blank line. flushFacts is set once bootstrap can name
	// repairs; problems recorded before then need none.
	var flushFacts func() repairFacts
	defer func() {
		if runErr != nil {
			view.flush(stderr, spacer, flushFacts, f)
		}
	}()
	// Problems whose inputs were settled before admission are recorded now,
	// so any later setup failure flushes them. Their repairs need only the
	// config's path, known before bootstrap.
	earlyFacts := repairFacts{configPath: shortHome(configRepairPath(origin, loaded)), loaded: loaded}
	// retrievalProblem says a retrieval problem is listed, so -grounding's
	// own entry can point at it.
	retrievalProblem := autoErr != nil && retrievalEnabled && f.ragDB == ""
	if retrievalProblem {
		p, _, _ := indexDBPath(os.Getenv, root)
		view.addStore(storeIssueFor(os.Getenv, root, featureAutoIndex, p, autoErr))
	}
	// #477 D8: the summarize chain is the frozen route resolved before
	// admission; a recommend route is the empty chain.
	if f.progressive && autoIndexEnabled(f, autoErr, embChainErr) && len(summarizeRoute.Chain) == 0 {
		view.problems = append(view.problems, progressivePartialProblem(earlyFacts))
	}
	// -no-rag keeps retrieval off whatever is built below; the other
	// -grounding problems wait for the retrieval build.
	if p := groundingProblem(f, false, false, false, "", earlyFacts); p != nil && f.noRag {
		view.problems = append(view.problems, *p)
	}

	// Keep admitted sessions through tool assembly, and close them on every
	// later startup failure as well as normal exit. No provider probe precedes this.
	mcpManager, mcpWarns, mcpErr := connectMCP(ctx, root, mcpServers, f.promptSet)
	var mcpDetails []string // C14, placed with the MCP line in the -v details
	defer func() {
		if mcpManager != nil {
			_ = mcpManager.Close()
		}
	}()
	// Emit trust decisions now: a later provider failure must not hide a pin
	// already created at first contact (#857 C13-C15). In -p every refusal
	// keeps its frozen line: it can be the only explanation of the fatal
	// refusal below. In the REPL a refused alias is a problem, and one the pin
	// store blocked is the store's entry, recorded below.
	for _, warning := range mcpWarns {
		var (
			first   *mcpclient.FirstPinNotice
			cut     *mcpclient.TruncationNotice
			blocked *pinUnavailableError
			refusal *mcpclient.AdmissionError
		)
		switch {
		case errors.As(warning, &first):
			_, _ = fmt.Fprintln(stderr, mcpFirstPinLine(first))
		case errors.As(warning, &cut):
			mcpDetails = append(mcpDetails, mcpTruncationDetail(cut))
		case f.promptSet:
			_, _ = fmt.Fprintln(stderr, mcpPromptWarningFor(warning, nativeSandbox(sandbox)))
		case errors.As(warning, &blocked):
		case errors.As(warning, &refusal):
			view.problems = append(view.problems, mcpRefusalProblemFor(refusal, nativeSandbox(sandbox)))
		default:
			// Unreachable today (mcpclient reports notices and refusals only);
			// fixed text, since an unknown error's text is not known safe.
			_, _ = fmt.Fprintln(stderr, mcpUnknownWarning)
		}
	}
	mcpBlocked := mcpBlockedAliases(mcpWarns)
	if mcpErr != nil || (f.promptSet && len(mcpBlocked) > 0) {
		err := golemText("golem: MCP catalog admission failed")
		// An AdmissionError returned directly by connectMCP has no warning
		// line above, so print its approved facts once before main's fatal
		// line. Per-server warnings under -p were already printed above, and
		// main's fatal line names catalog admission failure once (#934).
		var refusal *mcpclient.AdmissionError
		if mcpErr != nil && errors.As(mcpErr, &refusal) {
			_, _ = fmt.Fprintln(stderr, "mcp: "+strings.Join(mcpRefusalFactsFor(refusal, "startup", nativeSandbox(sandbox)), "; "))
		}
		reportPreRunFailure(stdout, outFormat, "mcp_untrusted", err)
		return err
	}
	// A pin store that cannot open blocks every alias, each named above; the
	// store is one problem, in the data-directory entry when that is why.
	for _, w := range mcpWarns {
		if pse := (*pinStoreError)(nil); errors.As(w, &pse) {
			view.addStore(storeIssueFor(os.Getenv, root, featureMCPPins, "", pse))
			break
		}
	}

	// Guarded, loopback-only discovery runs strictly after admission: each
	// probe (scan candidate, or the configured URL alone for a provider with
	// an api_key) goes through its own bound no-redirect client, and a
	// hit re-pins the target provider's admitted destination to the
	// discovered loopback URL before any client is constructed.
	startupCtx, stopStartup := capabilitySignalContext(ctx)
	defer stopStartup()
	// Generation checks render their own cancelled line. Discovery and
	// metadata checks need one here. Never start a turn on an interrupt.
	progress := probeProgressPrinter(stderr, configuredKeys(cfg, netPlan.Routes))
	cancelledCheck := false
	cancelStartup := func() error {
		if !cancelledCheck {
			_, _ = fmt.Fprintln(stderr, "cancelled")
		}
		return &reportedModelsCancellation{startupCtx.Err()}
	}
	// Interactive TTY REPL defers network-dependent provider prep (backend port
	// discovery, provider inventory refresh, uncached registry lookups,
	// Ollama /api/show probes, and unresolved capability preflight) until
	// before the first inference call so the prompt is ready in <1s (#946).
	// Headless (-p), AgentFlow, and scripted non-TTY runs remain synchronous.
	lazyInteractive := isREPLMode(f) && (stdinTerm || hooks.forceLazyPreflight)

	var initFGChains, initBGChains [][]string
	if plan.useRecommend {
		initFGChains = append(initFGChains, nil)
	} else if len(plan.chain) > 0 {
		initFGChains = append(initFGChains, plan.chain)
	}
	if f.dispatch && len(dchain) > 0 {
		initFGChains = append(initFGChains, dchain)
	}
	if f.delegate && len(delegateChain) > 0 {
		initFGChains = append(initFGChains, delegateChain)
	}
	if autoIndexEnabled(f, autoErr, embChainErr) {
		if len(embChain) > 0 {
			initBGChains = append(initBGChains, embChain)
		}
		if f.progressive && len(summarizeRoute.Chain) > 0 {
			initBGChains = append(initBGChains, summarizeRoute.Chain)
		}
	}
	initFGKeys, initFGWildcards := foregroundModelKeys(eff.Config(), initFGChains)
	initBGKeys := backgroundModelKeys(eff.Config(), initBGChains)
	tGate := newTurnGate(detectSameHostContention(eff.Config(), initFGChains, initBGChains), initFGKeys, initFGWildcards, initBGKeys, hooks.turnGateOptions...)

	backendRes, err := resolveBackend(startupCtx, eff.Config(), backendResolveOpts{
		flagBaseURL:    f.baseURL,
		flagSet:        f.baseURLSet,
		noProbe:        f.noProbe || lazyInteractive,
		lookupEnv:      os.LookupEnv,
		prober:         openaicompat.DiscoverBaseURL,
		activeRoute:    &activeRoute,
		guardCandidate: discoveryCandidateGuard(startupCtx, targetKey),
	})
	if startupCtx.Err() != nil {
		return cancelStartup()
	}
	if err != nil {
		return err
	}
	// #857 C1-C3: recorded now, so a failure before bootstrap names them;
	// C1 is redrawn with the full repair facts once bootstrap returns.
	view.backendIssues = backendRes.issues
	view.backend, _ = backendProblems(backendRes.issues, earlyFacts)
	if backendRes.source == "discovered" {
		pinned, perr := provider.NewDestination(backendRes.providerKey, backendRes.baseURL)
		if perr != nil {
			return fmt.Errorf("golem: pin discovered backend: %w", perr)
		}
		if perr := adm.pinLoopback(backendRes.providerKey, pinned); perr != nil {
			return perr
		}
	}

	// With probing on, routing reads and writes capability answers in the
	// evidence log. -no-cap-probe attaches no log to the registry (so routing
	// skips active probes and stored probe answers), while still opening the
	// shared store for passive real-run observation (#741) and derived input
	// ceilings.
	var evidenceLog fingerprint.EvidenceStore
	var observedLog fingerprint.EvidenceStore
	var profileStore fingerprint.Store
	var capEvidenceFactory func(func(string) (string, bool)) fingerprint.EvidenceStore
	evidenceCfgPtr := &atomic.Pointer[config.Config]{}
	evidenceCfgPtr.Store(eff.Config())
	capStatus := fingerprint.StoreDisabled
	capHandle, capIssue := openCapProbeStore(startupCtx, os.Getenv, root)
	if capHandle != nil {
		capStatus = capHandle.Status()
		profileStore = capHandle.Profiles()
		capEvidenceFactory = capHandle.AutomaticProbeLog
		observedLog = capHandle.Log()
		if !f.noCapProbe {
			evidenceLog = capHandle.AutomaticProbeLog(func(name string) (string, bool) {
				curCfg := evidenceCfgPtr.Load()
				if curCfg == nil {
					return "", false
				}
				pc, ok := curCfg.Providers[name]
				return pc.APIKey, ok
			})
		}
		defer func() { _ = capHandle.Close() }()
	}
	// Passive real-run observation is best-effort; surface capability-store
	// open issues only when active probing or derived input ceilings depend on
	// the store.
	if !f.noCapProbe || f.inputCeiling <= 0 {
		view.addStore(capIssue)
	}

	// The usage ledger exists before bootstrap so bootstrap-time model calls
	// (Task 4.3's probe observers) have somewhere to record.
	usage := newUsageLedger(nil)
	bootCfg, bootCredStore := bootstrapCredentialInput(cfg, eff.Config(), backendRes.source == "discovered", hooks.credentialStore)
	bundle, err := providerbootstrap.New(startupCtx, providerbootstrap.Options{
		Config:                          bootCfg, // nil => default Ollama provider
		OllamaURLOverride:               f.ollamaURL,
		OpenAICompatURLOverrideProvider: backendRes.providerKey,
		OpenAICompatURLOverride:         backendRes.baseURL,
		FingerprintProfileStore:         profileStore,
		EvidenceLog:                     evidenceLog, // nil when -no-cap-probe or open fully failed
		CapabilityProbeProgress: func(p provider.CapabilityProbeProgress) {
			if p.Stage == "cancelled" {
				cancelledCheck = true
			}
			progress(p)
		},
		DestinationGate: gate,
		ActiveProviders: netPlan.ActiveProviders,
		// #424: -interceptors also refuses a non-loopback openai-compat
		// request body carrying a configured credential, using the same
		// snapshot the configured_secrets guard is built from.
		ContentGuard: f.interceptors,
		// Task 4.3: probe calls are side-task usage, priced by the full
		// provider/model key.
		ProbeUsageObserver: func(k provider.ModelKey, u provider.Usage) {
			usage.addSide("probe", k.String(), u)
		},
		SkipInitialRefresh: lazyInteractive,
		SlotProbeGate:      tGate.TryAcquireProbe,
		ConfigOrigin:       origin.Source,
		CredentialStore:    bootCredStore,
	})
	if err != nil {
		if startupCtx.Err() != nil {
			return cancelStartup()
		}
		// #352: a provider failure during pre-run bootstrap is a provider
		// failure (exit 1), never caller misuse; machine modes still get
		// their result record.
		err = fmt.Errorf("bootstrap providers: %w", err)
		reportPreRunFailure(stdout, outFormat, resultCodeProviderPreRun, err)
		return err
	}
	defer func() { _ = bundle.Close() }()
	usage.prices = priceLookup(bundle.Prices)
	evidenceCfgPtr.Store(bundle.Config)

	resolveEndpoint := newPreflightEndpointResolver(bundle.Config, f.ollamaURL, backendRes.providerKey, backendRes.diagSource())
	var resolver toolCallResolver
	if !f.noCapProbe && evidenceLog != nil {
		resolver = bundle.Models // concrete *provider.ModelRegistry; always non-nil after bootstrap
	}
	repairs := func() repairFacts {
		return newRepairFacts(bundle.Config, origin, loaded, repairRun{
			planning: f.goalSet, ollamaOverride: f.ollamaURL != "", readsSaved: readsSavedAnswers(resolver, capStatus),
			probeAllElsewhere: probeAllElsewhere(cfg, activeRoute, backendRes, explicitURL, f.noProbe),
		}, resolveEndpoint)
	}
	flushFacts = repairs
	// The backend problems no check changes (#857 C1) and the C2 detail,
	// with the full repair facts. A discovery miss (C3) and the bootstrap
	// problems (C4-C6) are facts, worded where the entries and details are
	// assembled against the checks drawn beside them, so /status weighs them
	// against its own check (Decisions 3 and 4).
	view.bootstrap = bootstrapIssues(bundle.Warnings, func(p string) []string { return edgePurposes(netPlan.Edges, p) }, resolveEndpoint)
	var backendDetails []string
	view.backend, backendDetails = backendProblems(backendRes.issues, repairs())
	if fc != nil {
		fc.facts, fc.noColor, fc.verbose, fc.headless = repairs(), f.noColor, f.verbose, !isREPLMode(f)
	}
	var (
		prep             preparedModel
		thinkOpts        provider.ModelOptions
		inputCeiling     inputCeilingResolution
		inputCeilingLine string
		lazyPreflight    *lazyStartupPreflight
	)
	startupObs := newObservedEvidenceRecorder(observedLog, bundle.Effective)
	if lazyInteractive {
		initialCeiling := f.inputCeiling
		if initialCeiling <= 0 {
			initialCeiling = agent.DefaultInputCeiling
		}
		initialBudget := agent.Budget{InputCeiling: initialCeiling, OutputReserve: f.outputReserve}
		if f.pressureWarn > 0 {
			initialBudget.Pressure = agent.PressureThresholdsForWarn(float64(f.pressureWarn) / 100)
		}
		prep = preparedModel{
			plan:   plan,
			budget: initialBudget,
			caller: newActiveChainCallerWithObserver(bundle.Router, plan, startupObs),
		}
		// The requested setting, until the preflight checks it against the
		// model: /think, /status and a /use or /model set before the first
		// goal all read it from the runtime.
		thinkOpts = thinkModelOptions(f.think)
		inputCeiling = inputCeilingResolution{ceiling: initialCeiling, source: inputCeilingPending}
		if f.inputCeiling > 0 {
			inputCeiling.source = inputCeilingExplicit
			inputCeilingLine = inputCeiling.line()
		}
		lazyPreflight = &lazyStartupPreflight{
			cfg:            cfg,
			eff:            eff,
			bundle:         bundle,
			activeRoute:    activeRoute,
			plan:           plan,
			netPlan:        netPlan,
			f:              f,
			origin:         origin,
			loaded:         loaded,
			explicitURL:    explicitURL,
			targetKey:      targetKey,
			gate:           gate,
			adm:            adm,
			profileStore:   profileStore,
			evidenceLog:    evidenceLog,
			observedLog:    observedLog,
			capStatus:      capStatus,
			droles:         slices.Clone(droles),
			delegateChain:  slices.Clone(delegateChain),
			summarizeChain: slices.Clone(summarizeRoute.Chain),
			embChain:       slices.Clone(embChain),
			embChainErr:    embChainErr,
			autoErr:        autoErr,
			usage:          usage,
			stderr:         stderr,
			credStore:      hooks.credentialStore,
			evidenceCfg:    evidenceCfgPtr,
		}
	} else {
		// The ONE post-admission preparation sequence (#376 M4): preflight,
		// thinking, ceiling, budget, caller — shared with /model set so the two
		// paths cannot drift. It runs HERE, after admission installed the gate,
		// because it reads model metadata and may probe.
		//
		// In goal mode f.think is always "" (applyGoalMode clears it and records
		// a problem), so thinking performs no chain lookups there by construction.
		prep, err = prepareModel(startupCtx, modelPreparation{
			models:          bundle.Models,
			router:          bundle.Router,
			plan:            plan,
			resolveEndpoint: resolveEndpoint,
			resolver:        resolver,
			observed:        startupObs,
			think:           f.think,
			inputCeiling:    f.inputCeiling,
			outputReserve:   f.outputReserve,
			pressureWarn:    f.pressureWarn,
		})
		if startupCtx.Err() != nil {
			return cancelStartup()
		}
		// The chain checks are the view's (#857); prep.warnings and
		// backendRes.warns stay the machine text the failure below folds into
		// its error. The human view draws the failed check's entries and, in the
		// flush, the provider problems they leave.
		if err != nil {
			if po, ok := preflightOutcomesOf(err); ok {
				view.failedCheck = po.outcomes
			}
			if len(backendRes.warns) > 0 {
				err = fmt.Errorf("%s\n%w", strings.Join(backendRes.warns, "\n"), err)
			}
			if isPreflightCapabilityError(err) {
				return maybeUsageError(err, headlessExitApplies(f))
			}
			// #352: remaining preflight failures depend on provider lookup/probing —
			// the same class as bootstrap.
			reportPreRunFailure(stdout, outFormat, resultCodeProviderPreRun, err)
			return err
		}

		view.chain = prep.outcomes
		thinkOpts = prep.thinkOpts
		if prep.thinkIgnored != nil {
			view.problems = append(view.problems, prep.thinkIgnored.problem())
		}
		inputCeiling = prep.ceiling
		inputCeilingLine = inputCeiling.line()
		if inputCeiling.source == inputCeilingDefault {
			view.problems = append(view.problems, inputCeiling.problem(repairs()))
			view.ceilingEntry = len(view.problems)
			inputCeilingLine = ""
		}
	}

	feedbackOpener := hooks.openFeedback
	if feedbackOpener == nil {
		feedbackOpener = openFeedbackService
	}
	feedbackSvc, feedbackIssue := openConfiguredFeedback(ctx, f.feedback && !f.noRag, root, f.feedbackDB, os.Getenv,
		func(line string) { _, _ = fmt.Fprintln(stderr, line) }, feedbackOpener)
	view.addStore(feedbackIssue)
	defer func() {
		report, closeErr := feedbackSvc.close()
		if line := formatFeedbackReport(report); line != "" {
			_, _ = fmt.Fprintln(stderr, line)
		}
		if closeErr != nil {
			_, _ = fmt.Fprintln(stderr, "behavioral feedback close failed: "+causeOr(closeErr, "the feedback database reported an error"))
		}
		if hooks.closed != nil {
			hooks.closed("feedback")
		}
	}()
	feedbackWeighter := feedbackSvc.behavioralWeighter()

	// Grounding (#348) is resolved BEFORE retrieval so its recorder can be
	// threaded into every retriever generation golem builds. The missing
	// route is held rather than reported: if retrieval also turns out to be
	// unavailable, that is the one problem worth listing.
	var (
		groundingRec     *evidenceRecorder
		groundingSvc     *groundingService
		groundingMissing string
	)
	if f.grounding {
		groundingRec = newEvidenceRecorder(groundingEvidenceMaxBytes)
		groundingSvc, groundingMissing = newGroundingService(bundle.Config, bundle.Router, groundingRec, usage)
		if groundingSvc == nil {
			groundingRec = nil // no verifier: capture nothing and wrap nothing
		}
	}
	// #477 D8: embChain/embChainErr resolved once at plan time above.
	var retrieve agent.Tool
	retrieveLine := ""
	retrieveRequested := f.ragDB != "" || f.noRag
	var ready *readyRetrieve
	var mountedRetrieval *readyRetrieve // whichever branch below mounts, for /status and /use
	retrievalOpts := retrieveOpts{
		noRag:       f.noRag,
		ragDB:       f.ragDB,
		autoDBPath:  autoDBPath,
		workspaceID: autoWorkspaceID,
		weighter:    feedbackWeighter,
		progressive: f.progressive,
		recorder:    groundingRec,
		usage:       usage,
	}
	if autoIndexEnabled(f, autoErr, embChainErr) {
		// Install a valid prior immutable generation before the background
		// refresh starts. The controller remains warming only on a true first run.
		ready = newReadyRetrieve()
		defer func() {
			if closeErr := ready.close(); closeErr != nil {
				_, _ = fmt.Fprintln(stderr, retrievalCloseLine(closeErr))
			}
			if hooks.closed != nil {
				hooks.closed("retrieval")
			}
		}()
		retrieve, mountedRetrieval = ready.liveTool(), ready
		rr := enableRetrieve(ctx, bundle.Config, bundle.Router, retrievalOpts)
		if rr.issue != nil {
			view.problems = append(view.problems, rr.issue.problem(repairs()))
			retrievalProblem = true
		}
		if rr.reader != nil {
			ready.install(rr.reader)
			retrieveLine = rr.line + "; refresh in background"
			if rr.partial != nil {
				view.problems = append(view.problems, rr.partial.problem())
				retrieveLine = ""
			}
		} else {
			retrieveLine = "retrieve: auto-index warming in background"
		}
		// Defensive only: the non-nil wrapper already makes retrieveOmitted
		// false, which is what actually suppresses the generic no-index notice.
		retrieveRequested = true
	} else if retrievalEnabled {
		rr := enableRetrieve(ctx, bundle.Config, bundle.Router, retrievalOpts)
		if rr.reader != nil {
			// Route the explicit generation through the same readyRetrieve
			// controller + LiveRetrieve adapter the auto path uses: acquire
			// admits calls through reader.inflight under lock, so close()
			// drains in-flight retrievals before the store and feedback service
			// shut down. A raw rr.tool would bypass admission and let shutdown
			// close both under an active retrieval. Local on purpose: the outer
			// `ready` gates background-refresh wiring, which an explicit
			// -rag-db run must never start.
			wrapped := newReadyRetrieve()
			wrapped.install(rr.reader)
			retrieve, mountedRetrieval = wrapped.liveTool(), wrapped
			defer func() {
				if closeErr := wrapped.close(); closeErr != nil {
					_, _ = fmt.Fprintln(stderr, retrievalCloseLine(closeErr))
				}
				if hooks.closed != nil {
					hooks.closed("retrieval")
				}
			}()
		}
		if rr.issue != nil {
			view.problems = append(view.problems, rr.issue.problem(repairs()))
			retrievalProblem = true
		}
		retrieveLine = rr.line
		if rr.partial != nil {
			view.problems = append(view.problems, rr.partial.problem())
			retrieveLine = ""
		}
		retrieveRequested = retrieveRequested || rr.suppressNotice
	}
	// Defensive guard (I2 §C): root was EvalSymlinks-verified above; only a
	// TOCTOU disappearance can fail here, and the error is checked rather than discarded.
	workspace, tools, err := buildWorkspaceTools(root)
	if err != nil {
		return err
	}
	// Everything appended after this point (retrieve, dispatch, memory, write,
	// exec, delegate, MCP) lands in tools[readToolCount:], which is what the
	// consumer runtime receives as EXTRA tools — it rebuilds the base file
	// tools from its own workspace. Reorderings must keep the file tools first.
	readToolCount := len(tools)
	if retrieve != nil {
		tools = append(tools, retrieve)
	}
	// Under Inspect retrieval is excluded by profile, not missing an index, so
	// neither the startup notice nor /tools reports it as omitted.
	retrieveOmitted := retrieve == nil && !f.suppressAutoTools

	// A warming readyRetrieve counts as available: its later generation is built
	// through the same recorder.
	if p := groundingProblem(f, retrieve != nil, retrievalProblem, embChainErr != nil, groundingMissing, repairs()); p != nil {
		if !f.noRag { // -no-rag's was recorded after admission
			view.problems = append(view.problems, *p)
		}
		groundingSvc = nil
	}

	// Dispatch is built here, before memory/write/exec/delegate/MCP are
	// appended, so the child-visible set is exactly the read-only tools above.
	// dispatchNotice is the late-binding seam for per-child completion lines:
	// it starts on plain stderr (the one-shot path keeps that) and the
	// interactive branch rebinds it to replControl.notice before any turn can
	// invoke dispatch, mirroring feedbackSvc.warn.
	var dispatchNotice *feedbackNotifier
	// Defensive guards (I2 §C): canary entropy and configured-secret matcher
	// construction are kept checked rather than discarded; #917 bounds any failure.
	canary, err := newCanaryBinding(f.interceptors, hooks.canaryEntropy)
	if err != nil {
		return err
	}
	if canary != nil {
		// #424: the exact guard comes with the full chain only (-interceptors),
		// frozen from the bundle's matcher before any chain is built, so every
		// orchestrator and dispatch child this session builds shares it. A
		// config that resolved no credential installs it with an empty set.
		configured, err := interceptor.NewConfiguredSecrets(bundle.SecretMatcher)
		if err != nil {
			return err
		}
		canary.configured = configured
	}

	dispatchLine := ""
	if f.dispatch {
		// #477 D8: dchain was resolved at plan time and its reachability
		// admitted; re-resolving here could diverge from the manifest.
		childCeiling := inputCeiling.ceiling
		if f.dispatchRole != "" && !lazyInteractive {
			// The run-level preflight and input ceiling above cover plan.chain
			// only. An explicit dispatch chain needs its own tool-capability
			// gate (children always carry the file tools, so a chain without
			// tool_call would otherwise fail only at invocation time) and its
			// own context-derived ceiling.
			// Labelled "dispatch", not the routing use case, so a dispatch-only
			// entry is not reported as an agent fallback.
			// A failed check is main's to draw; a passing one is the view's.
			_, douts, perr := preflightToolCapable(startupCtx, bundle.Models, chainRoute{
				chain: dchain, roles: droles, label: dispatchPreflightLabel, kind: chainDispatch,
			}, resolveEndpoint, resolver)
			if startupCtx.Err() != nil {
				return cancelStartup()
			}
			if perr != nil {
				view.failedCheck = douts
			} else {
				view.dispatch = douts
			}
			if perr != nil {
				if isPreflightCapabilityError(perr) {
					return maybeUsageError(perr, headlessExitApplies(f))
				}
				reportPreRunFailure(stdout, outFormat, resultCodeProviderPreRun, perr)
				return perr
			}
			// Same constant the dispatch caller below routes with, so the
			// child's ceiling and the child's route can never disagree.
			limit, err := resolveInputCeiling(startupCtx, bundle.Models, dchain, dispatchUseCase, f.inputCeiling, f.outputReserve, resolver != nil)
			if startupCtx.Err() != nil {
				return cancelStartup()
			}
			if err != nil {
				reportPreRunFailure(stdout, outFormat, resultCodeProviderPreRun, err)
				return err
			}
			childCeiling = limit.ceiling
		}
		dispatchNotice = newFeedbackNotifier(func(line string) {
			_, _ = fmt.Fprintln(stderr, line)
		})
		if lazyPreflight != nil {
			lazyPreflight.dispatchNotice = dispatchNotice
		}
		fan := resolveDispatchFanout(bundle.Router.SlotCapacity, dchain)
		caller := newRouterChainCallerWithObserver(bundle.Router, dchain, dispatchUseCase, startupObs)
		// Defensive guard (I2 §C): caller and limits are built validly above.
		dpt, derr := newDispatchTool(caller, f, agent.Budget{InputCeiling: childCeiling, OutputReserve: f.outputReserve}, fan, dispatchNotice.notify, tools, canary)
		if derr != nil {
			return derr
		}
		tools = append(tools, dpt)
		// A parent-following dispatch is a live detail (it follows /model
		// set); only an explicit role's line is fixed.
		if f.dispatchRole != "" {
			dispatchLine = startupDispatchLine(dchain)
		}
	}
	if startupCtx.Err() != nil {
		return cancelStartup()
	}
	stopStartup() // the REPL and one-shot modes own their own interrupts
	interceptorLine := interceptorsNotice(f.interceptors, interceptorsFor(f, canary))
	// #575 D5: /consult admits staged advice only under the FULL chain. The
	// always-on guards never inspect advisory text, so the gate follows the
	// flag, not "a chain is installed".
	interceptorsOn := f.interceptors

	consultants, cerr := loadConsultants(f.consultantsConfig)
	if cerr != nil {
		return maybeUsageError(cerr, headlessExitApplies(f))
	}
	consultLine := ""
	if len(consultants) > 0 {
		consultLine = fmt.Sprintf("consult: %s", plural(len(consultants), "consultant", "consultants"))
	}

	// Durable receipts are immediate stderr lines, outside the spacer and the
	// startup view: a later startup failure must not drop them.
	receipt := func(line string) { _, _ = fmt.Fprintln(stderr, line) }
	mrt := openMemoryRuntime(ctx, os.Getenv, root, !f.noMemory, wantAgentMemory, receipt)
	for _, si := range mrt.issues {
		view.addStore(si)
	}
	// Human memory (/remember, /forget, /memories) stays open under Inspect;
	// only the model-facing tool and its prompt fragment are gated (#387).
	memoryEnabled := mrt.user != nil
	agentMemoryEnabled := mrt.records != nil
	if memoryEnabled && !f.suppressAutoTools {
		tools = append(tools, agenttools.MemorySearch{S: mrt.user, WorkspaceID: workspaceID(root), Limit: 8})
	}
	// #944 Part 2: mount the four concrete read-only VCS library tools on
	// Trusted host sessions only (excluded from Inspect, Native Trusted
	// -sandbox, and AgentFlow -plan/-goal modes). Parent-only (after dispatch).
	if shouldMountGitReadTools(f) {
		tools = append(tools, agenttools.NewGitReadTools(workspace)...)
	}
	defer func() {
		if mrt.db != nil {
			_ = mrt.db.Close()
		}
	}()

	// #352: -allow-tool mounts gated tools for a headless run. The set was
	// already validated in validateFlags, so this cannot fail here; the error
	// is still checked rather than discarded. The write/exec construction
	// below is shared: -allow-write/-allow-exec drive it interactively,
	// -allow-tool drives it headlessly. Neither can be true at the same time
	// as the other for a given kind, because applyOneShotMode clears both
	// allow flags whenever -p is set.
	allowTools, aterr := newAllowToolSet(f.allowTools)
	if aterr != nil {
		return aterr
	}
	// ADR 0003: interactive TTY Trusted sessions mount workspace write and
	// exec tools out of the box (with a lazy checkpoint lease unless -allow-write
	// or -mode edit|auto declares immediate write intent). Piped non-TTY REPL
	// and headless -p mount only what was explicitly requested.
	ttyTrustedREPL := interactiveTTY && profile == golemruntime.ProfileTrusted
	effectiveAllowWrite := f.allowWrite || ttyTrustedREPL || (isREPLMode(f) && resolvedMode.isMutating())
	effectiveAllowExec := f.allowExec || ttyTrustedREPL || (isREPLMode(f) && resolvedMode == modeAuto)
	eagerCheckpointLease := f.allowWrite || (isREPLMode(f) && resolvedMode.isMutating()) ||
		allowTools.authorized("write_file") || allowTools.authorized("edit_file")
	buildWrite := effectiveAllowWrite || allowTools.authorized("write_file") || allowTools.authorized("edit_file")
	buildExec := effectiveAllowExec || allowTools.authorized("run_command") ||
		allowTools.authorized("start_command") || allowTools.authorized("stop_command")

	// #372: resources /allow-write and /allow-exec open after startup are
	// released here, in the same LIFO slot as their startup twins (after
	// runtime.Close). sess is assigned once the session is built below.
	var sess *replSession
	defer func() {
		if sess == nil {
			return
		}
		for _, b := range sess.switchedBundles {
			_ = b.Close()
		}
		// The ledger event fires only when a late resource actually existed,
		// so sessions that never mounted keep their exact shutdown sequence.
		hadLate := sess.lateStore != nil || sess.lateManager != nil
		runErr = errors.Join(runErr, checkpointClosed(sess.closeLateMounts()))
		if hadLate && hooks.closed != nil {
			hooks.closed("late-mounts")
		}
	}()
	// #372: the gated write/exec tools are inserted here at startup and by
	// /allow-write and /allow-exec, so a mid-session mount reproduces the
	// startup order (and toolSchemaHash) exactly.
	mountAt := len(tools)
	writeToolCount := 0
	var gatedMounted []agent.Tool // what -allow-tool mounted, for the approval entry

	var journal *checkpointJournal
	undoPending := 0
	var checkpointSum checkpointSummary
	var verifyCmd *agenttools.VerifyCommand
	var verifyNotice verifierNotice
	if buildWrite {
		if eagerCheckpointLease {
			// D6 / ADR 0003: explicit -allow-write, -mode edit|auto, and
			// headless write -allow-tool acquire the exclusive checkpoint lease
			// eagerly and fail closed on any lifecycle failure.
			cpStore, cerr := openCheckpointStore(ctx, os.Getenv, root)
			if cerr != nil {
				return fmt.Errorf("golem: checkpoint store: %w", cerr)
			}
			defer func() { runErr = errors.Join(runErr, checkpointClosed(cpStore.Close())) }()
			if hooks.afterCheckpointOpen != nil {
				if err := hooks.afterCheckpointOpen(cpStore); err != nil {
					return err
				}
			}
			wt, j, werr := buildWriteToolsWithGeneration(root, cpStore, os.Getenv, receipt, generation)
			if werr != nil {
				return werr
			}
			if rerr := j.recoverStartup(ctx, receipt); rerr != nil {
				return checkpointStepError("checkpoint recovery could not finish", "golem: checkpoint recovery: %w", rerr)
			}
			sum, ierr := cpStore.countSummary(ctx)
			if ierr != nil {
				return checkpointStepError("the checkpoint store could not be read", "golem: checkpoint state: %w", ierr)
			}
			undoPending = sum.undoing
			checkpointSum = sum
			mounted := wt
			if !effectiveAllowWrite {
				mounted = filterAllowedTools(wt, allowTools)
				gatedMounted = append(gatedMounted, mounted...)
			}
			tools = append(tools, mounted...)
			writeToolCount = len(mounted)
			journal = j
		} else {
			// ADR 0003: bare interactive TTY golem, -mode ask, and -mode plan
			// mount write tools without acquiring the checkpoint lease at
			// startup. The lease is acquired lazily post-approval / pre-mutation
			// inside checkpointJournal.Prepare (or on /undo, /rewind confirm,
			// /mode edit|auto, or /allow-write) and held until process exit.
			// Keep undoPending at 0 until the lease is acquired so an
			// unrecovered store reports only "checkpoints unavailable" at
			// startup rather than duplicating both notes; beginTurn still
			// enforces D5 on mutating turns via snapshot peek + Prepare recheck.
			checkpointSum = peekCheckpointSummary(ctx, os.Getenv, root)
			writeWS, werr := agenttools.NewWorkspace(root)
			if werr != nil {
				return fmt.Errorf("golem: build write tools: %w", werr)
			}
			lazyEmit := func(line string) {
				if sess != nil && sess.notice != nil {
					sess.notice(line)
					return
				}
				receipt(line)
			}
			j := newLazyCheckpointJournal(writeWS, root, os.Getenv, lazyEmit)
			j.setGeneration(generation)
			defer func() { runErr = errors.Join(runErr, checkpointClosed(j.Close())) }()
			wt := agenttools.NewMutatingToolsWithGeneration(writeWS, j, generation)
			tools = append(tools, wt...)
			writeToolCount = len(wt)
			journal = j
		}

		// #347: read only here under interactive write enablement and by the
		// REPL's /allow-write (#372); both are REPL-only, so no other mode ever
		// touches .golem.json. Deliberately gated on effectiveAllowWrite, NOT
		// buildWrite: a headless -allow-tool run must not read .golem.json or
		// mount post-write verification — verify_command is not an -allow-tool
		// name.
		if effectiveAllowWrite {
			var verr error
			if verifyCmd, verifyNotice, verr = buildVerifierFn(root, sandbox, f.screenBudget); verr != nil {
				return fmt.Errorf("golem: verifier: %w", verr)
			}
			if verifyNotice.text != "" {
				view.problems = append(view.problems, verifyNotice.problem)
			}
		}
	} else if isREPLMode(f) {
		checkpointSum = peekCheckpointSummary(ctx, os.Getenv, root)
	}

	// Background manager (#346): constructed when interactive -allow-exec
	// survives to this point (one-shot already forced allowExec false;
	// -plan/-goal reject it at flag validation) or when #352's -allow-tool
	// named an exec tool — one manager per invocation either way, so every
	// manager gets the replCtx lifetime binding below. buildExecMount shuts
	// the manager down itself when the tool set fails to build (the
	// closed("background") hook still fires for that reaped manager), and the
	// deferred Shutdown is registered as soon as a manager is published, so
	// no error path leaks a process; sync.Once makes it safe beside the
	// AfterFunc path.
	scratchLine := ""
	var bgManager *agenttools.BackgroundManager
	var bgExecTools []agent.Tool
	if buildExec {
		// Scratch policy (#443): frozen at construction. Scratch is interactive,
		// so its checkpoint journal exists when writes are mounted: always in a
		// terminal Trusted session (ADR 0003), else only under -allow-write.
		// Without a journal, scratch still captures and queries but
		// promote_artifact is absent.
		execOpts, line := scratchExecOptions(f.scratch, journal)
		execOpts.CredentialScreenBudget = f.screenBudget
		execOpts.Generation = generation
		scratchLine = line
		// #372: the same seam /allow-exec uses; a build failure has already
		// shut the unpublished manager down.
		mgr, et, eerr := buildExecMount(root, sandbox, execOpts)
		if eerr != nil {
			if hooks.closed != nil {
				// buildExecMount already shut down any manager it built; none
				// exists when the backend itself could not be constructed.
				hooks.closed("background")
			}
			return eerr
		}
		bgManager = mgr
		defer func() {
			bgManager.Shutdown()
			if hooks.closed != nil {
				hooks.closed("background")
			}
		}()
		bgExecTools = et
		if effectiveAllowExec {
			tools = append(tools, et...)
		} else {
			filtered := filterAllowedTools(et, allowTools)
			tools = append(tools, filtered...)
			gatedMounted = append(gatedMounted, filtered...)
		}
	}
	if approvalAt >= 0 {
		for _, t := range gatedMounted {
			approval.mounted = append(approval.mounted, t.Spec().Name)
		}
		view.problems[approvalAt] = approval.problem()
	}

	delegateLine := ""
	if f.delegate {
		// Defensive guard (I2 §C): resolveDelegateChain already rejected empty chains.
		dt, dchain, derr := buildDelegateToolWithObserver(bundle.Router, f.delegateRole, delegateChain, nil, usage, startupObs)
		if derr != nil {
			return derr
		}
		tools = append(tools, dt)
		delegateLine = startupDelegateLine(dchain[0])
	}

	mcpAttached := false
	mcpLine := ""
	var mcpPermissions []string
	if len(mcpServers) > 0 {
		count := 0
		if mcpManager != nil {
			mcpTools := mcpManager.Tools()
			tools = append(tools, mcpTools...)
			count = len(mcpTools)
			mcpAttached = count > 0
			mcpPermissions = connectedMCPPermissions(mcpServers, len(f.mcpStdio), mcpManager, mcpWarns, sandbox)
		}
		mcpLine = startupMCPLine(count, len(mcpServers), mcpBlocked)
	}

	// #372: replSession owns composition. These are the same inputs the
	// inline sequence used; composeSystem renders them once here and again
	// on every mid-session mount, with exactly one input changed.
	sysIn := systemInputs{
		allowWrite: effectiveAllowWrite,
		allowExec:  effectiveAllowExec,
		delegate:   f.delegate,
		dispatch:   f.dispatch,
		memory:     memoryEnabled && !f.suppressAutoTools,
	}
	if canary != nil {
		sysIn.canary = canary.active.fragment
	}
	if !allowTools.empty() {
		// #352/F6: a selectively mounted run gets a prompt built from the
		// EXACT mounted set; the group prompt would advertise tools that do
		// not exist and an interactive approval flow that never happens.
		sysIn.headless = &golemruntime.HeadlessToolCaps{
			WriteFile:    allowTools.authorized("write_file"),
			EditFile:     allowTools.authorized("edit_file"),
			RunCommand:   allowTools.authorized("run_command"),
			StartCommand: allowTools.authorized("start_command"),
			StopCommand:  allowTools.authorized("stop_command"),
		}
	}
	// #354: Git context is captured first because its rendered payload is
	// reserved out of the shared 16 KiB injected-context budget and project
	// context renders into the remainder (D3). Both absences (not a
	// repository, no git) are silent; a genuine capture failure warns once
	// and injects nothing (D8). The composed order is project then Git
	// regardless of capture order (injectedContext).
	var gitSnap gitContextSnapshot
	if !f.noGitContext {
		if snap, gerr := loadGitContext(ctx, "git", root); gerr != nil {
			view.problems = append(view.problems, gitContextProblem(gerr))
		} else {
			gitSnap = snap
			if snap.Absence == gitContextPresent {
				sysIn.gitContext = snap.Block
			}
		}
	}
	sysIn = projectContextInputs(sysIn, projectState.docs, gitSnap, pendingTrust)
	gitSnap.Block = sysIn.gitContext

	var sessn *session
	var sessionLine string
	view.sessionState = "persistence off"
	if !f.noSession {
		switch dbPath, derr := sessionDBPathForWorkspace(os.Getenv, root); {
		case derr != nil:
			p, _ := sessionDBPath(os.Getenv)
			view.addStore(storeIssueFor(os.Getenv, root, featureSessions, p, derr))
		default:
			if id, ierr := resolveSessionID(sessionIDOpts{fresh: f.fresh, explicit: f.sessionID, root: root}); ierr != nil {
				view.problems = append(view.problems, invalidSessionProblem(f.sessionID))
			} else if s, info, oerr := openSession(ctx, dbPath, id); oerr != nil {
				issue := storeIssueFor(os.Getenv, root, featureSessions, dbPath, oerr)
				issue.explicit = f.sessionID != ""
				view.addStore(issue)
			} else {
				sessn = s
				sessionLine = info.line()
				view.sessionState = "new session"
				if info.resumed {
					view.sessionState = "resumed session"
				}
			}
		}
	}
	defer func() { _ = sessn.Close() }() // nil-safe

	// Composed after the session block (not beside memory) so the agent-memory
	// framing can reflect whether the session actually opened: without one,
	// create/promote deterministically error, so the model must not be told to
	// use them. baseSystem is consumed only at replSession construction below
	// and is the exact string the runtime receives.
	sysIn.agentMemory, sysIn.sessionUp = agentMemoryEnabled, sessn != nil
	baseSystem := composeSystem(sysIn)

	if agentMemoryEnabled {
		tools = appendAgentMemoryTools(tools, mrt.records, mrt.dbPath, workspaceID(root), sessn)
	}

	memoryLine := ""
	if memoryEnabled {
		memoryLine = "memory: enabled"
	}
	agentMemoryLine, notesDisabled := agentMemoryNotice(agentMemoryEnabled, sessn != nil)
	if notesDisabled {
		view.problems = append(view.problems, workingNotesProblem())
	}
	summarizeModel, _, summarizePriced := summarizeNoticeInputs(summarizeRoute.Chain, plan.chain, bundle.Prices)
	info := startupInfo{
		backendLine:       backendRes.notice,
		activeUseCase:     plan.useCase,
		suppliedByUseCase: plan.suppliedByUseCase,
		retrieveLine:      retrieveLine,
		retrieveOmitted:   retrieveOmitted,
		retrieveRequested: retrieveRequested,
		inputCeilingLine:  inputCeilingLine,
		sessionLine:       sessionLine,
		memoryLine:        memoryLine,
		agentMemoryLine:   agentMemoryLine,
		mcpLine:           mcpLine,
		delegateLine:      delegateLine,
		scratchLine:       scratchLine,
		dispatchLine:      dispatchLine,
		interceptorLine:   interceptorLine,
		consultLine:       consultLine,
		backendDetails:    backendDetails,
		mcpDetails:        mcpDetails,
	}
	view.addFixedDetails(info)
	view.startDetails = append(view.startDetails, startupStartDetails(info)...)
	// A headless run has no golem section, so its profile selection is a
	// start detail; AgentFlow modes make no profile claim (profileNotice "").
	if !isREPLMode(f) && profileNotice != "" {
		view.startDetails = append(view.startDetails, profileNotice)
	}
	view.agentflowNote = shouldShowAgentflowHint(f) && agentflowStateDetected(root)

	// #477 D8: the summarize chain comes from the frozen route resolved
	// before admission — never re-resolved here. A recommend route is the
	// empty chain, which NewRouterSummarizer routes non-strict, unchanged.
	summarizeChain := summarizeRoute.Chain
	var sourceSummarizer rag.SourceSummaryGenerator
	if f.progressive && autoIndexEnabled(f, autoErr, embChainErr) {
		// With no summarize route, its problem was recorded after admission.
		sourceSummarizer = routerSourceSummaryGenerator(bundle.Router, summarizeChain, usage)
	}

	// #372/#576: every REPL session verifies through one library slot bound
	// to the root and sandbox policy: armed or disabled here under a startup
	// -allow-write, absent until /allow-write otherwise. There is no direct
	// runner, so a native runtime can accept only nil or this slot. One-shot
	// carries none. The interface is assigned only from a non-nil pointer so
	// a typed nil never reaches the factory.
	//
	// An unarmed slot verifies nothing, but it is not byte-identical to a nil
	// verifier: agent.verifyBatch still runs its post-Verify ctx.Err() check.
	// That is reachable only once writes are mounted with the slot unarmed (a
	// startup -allow-write, or a later /allow-write, that found no
	// .golem.json): a cancellation landing during a write batch then surfaces
	// from verifyBatch instead of from the next model call. Both end the run
	// as canceled.
	var decisionStore *decisionLedgerStore
	if f.decisionLedger {
		ds, derr := openDecisionLedgerStore(ctx, os.Getenv, root, receipt)
		if derr != nil {
			return fmt.Errorf("golem: decision ledger: %w", derr)
		}
		decisionStore = ds
		defer func() { runErr = errors.Join(runErr, decisionStore.Close()) }()
	}

	var orchVerifier agent.Verifier
	var verifySlot *agenttools.VerifierSlot
	if isREPLMode(f) || effectiveAllowWrite {
		// Defensive guards (I2 §C): root, sandbox, and verifyCmd were validated above.
		slot, serr := agenttools.NewVerifierSlot(root, sandbox)
		if serr != nil {
			return fmt.Errorf("golem: verifier slot: %w", serr)
		}
		slot.SetGeneration(generation)
		if verifyNotice.text != "" {
			disableVerifierFn(slot, verifyNotice.text)
		}
		if serr := slot.Set(verifyCmd); serr != nil {
			return fmt.Errorf("golem: verifier: %w", serr)
		}
		verifySlot, orchVerifier = slot, slot
	}
	newOrchestrator := newOrchestratorFactory(prep.caller, f, orchVerifier, canary)
	orch := newOrchestrator()

	obsv, failedPath, err := newObservChecked(os.Getenv, root, f.trace, f.telemetry, time.Now)
	if err != nil {
		return observSetupError(err, failedPath)
	}

	budget := prep.budget
	var summarizerHolder *swappableSummarizer
	var summarizer conversation.Summarizer
	if !f.noCompress {
		summarizerHolder = newSwappableSummarizer(agent.NewRouterSummarizerWithUsage(bundle.Router, summarizeChain, func(model string, u provider.Usage) {
			usage.addSide("summarize", model, u)
		}))
		summarizer = summarizerHolder.Summarize
	}
	runtime, err := golemruntime.New(ctx, golemruntime.Options{
		Root:    root,
		System:  baseSystem,
		Profile: profile,
		Sandbox: sandbox,
		Tools:   tools[readToolCount:],
		// The typed limit only: the runtime never lets a turn exceed it. A
		// profile's advisory max_steps goes per turn (effectiveTurnMaxSteps),
		// so /use can raise it as well as lower it.
		MaxSteps: cliFlags.maxSteps,
		Budget:   budget,
		// The REPL line reader accepts lines up to 1 MiB; keep the runtime's
		// message bound in lockstep so a pasted log or diff is not rejected.
		MaxMessageBytes: maxGoalBytes,
		FailureMessage:  runFailureMessage, //golem:machine-line the runtime's run.failed message (stream-json, golem.result.v1)
		ModelOptions:    thinkOpts,
		Summarizer:      summarizer,
		// The CLI is the trusted host: -trace records include model reasoning.
		RetainReasoning:    true,
		DisableCompression: f.noCompress,
		StrictApproval:     f.strictApproval,
		OnWarning:          runtimeWarning(stderr),
		Orchestrator:       orch,
	})
	if err != nil {
		// A -root that names a file resolves; the runtime refuses it here.
		if fi, serr := os.Stat(root); serr == nil && !fi.IsDir() {
			return newIndexRefusal([]string{rootFact(f.root, "is not a directory"), rootRepair}, "%w", err)
		}
		return err
	}
	defer func() {
		_ = runtime.Close()
		if hooks.closed != nil {
			hooks.closed("runtime")
		}
	}()
	renderOut := stdout
	if f.promptSet {
		renderOut = stderr
	}
	var autoEmbChain, autoSumChain []string
	if autoIndexEnabled(f, autoErr, embChainErr) {
		autoEmbChain = slices.Clone(embChain)
		if f.progressive {
			autoSumChain = slices.Clone(summarizeRoute.Chain)
		}
	}
	sess = &replSession{
		notice:                  func(line string) { _, _ = fmt.Fprintln(stderr, line) },
		profile:                 profile,
		mode:                    resolvedMode,
		cliFlags:                cliFlags,
		activeProfileID:         activeProfileID,
		capProfileStore:         profileStore,
		capEvidenceLog:          capEvidenceFactory,
		credentialStore:         hooks.credentialStore,
		observedLog:             observedLog,
		summarizer:              summarizerHolder,
		canary:                  canary,
		orch:                    orch,
		runtime:                 runtime,
		newOrchestrator:         newOrchestrator,
		tools:                   tools,
		baseSystem:              baseSystem,
		root:                    root,
		mentionWorkspace:        workspace,
		stdinTerminal:           stdinTerm,
		undoPending:             undoPending,
		checkpoints:             checkpointSum,
		summarizeModel:          summarizeModel,
		summarizePriced:         summarizePriced,
		routes:                  routes,
		sysInputs:               sysIn,
		gitSnapshot:             gitSnap,
		noGitContext:            f.noGitContext,
		noCompress:              f.noCompress,
		readToolCount:           readToolCount,
		mountAt:                 mountAt,
		writeToolCount:          writeToolCount,
		scratch:                 f.scratch,
		verifier:                verifySlot,
		sandbox:                 sandbox,
		screenBudget:            f.screenBudget,
		maxSteps:                f.maxSteps,
		maxStepsExplicit:        cliFlags.maxStepsSet && cliFlags.maxSteps > 0,
		stderr:                  stderr,
		warnTokens:              f.warnTokens,
		warnCostUSD:             f.warnCostUSD,
		turnGate:                tGate,
		lazyPreflight:           lazyPreflight,
		dispatchChain:           slices.Clone(dchain),
		delegateChain:           slices.Clone(delegateChain),
		autoIndexEmbChain:       autoEmbChain,
		autoIndexSummarizeChain: autoSumChain,
		secretMatcher:           bundle.SecretMatcher,
		startupBudget:           budget,
		color:                   colorEnabled(renderOut, f.noColor),
		noColor:                 f.noColor,
		retrieveOmitted:         retrieveOmitted,
		session:                 sessn,
		strictApproval:          f.strictApproval,
		decisionLedger:          f.decisionLedger,
		decisions:               decisionStore,
		journal:                 journal,
		changes:                 newSessionChangeTracker(),
		bgManager:               bgManager,
		grants:                  grants,
		generation:              generation,
		destAdmission:           adm,
		tofuStore:               tofuStore,
		tofuSuppressed:          tofuSuppressed,
		headlessApprover:        headlessApproverFor(allowTools).withNotices(stderr),
		machine:                 newMachineWriter(stdout, outFormat),
		configOrigin:            origin,
		configLoaded:            loaded,
		stdoutFile:              stdout,
		allowWrite:              effectiveAllowWrite,
		allowExec:               effectiveAllowExec,
		mcpAttached:             mcpAttached,
		mcpPermissions:          mcpPermissions,
		consultants:             consultants,
		interceptorsOn:          interceptorsOn,
		memory:                  mrt.user,
		memoryDBPath:            mrt.dbPath,
		records:                 mrt.records,
		workspaceID:             workspaceID(root),
		obs:                     obsv,
		feedback:                feedbackSvc,
		pressureWarn:            f.pressureWarn > 0,
		usage:                   usage,
		mixed:                   f.progressive,
		grounding:               groundingSvc,
		thinkModels:             bundle.Models,
		selection: modelSelection{
			requested:              startupSelector(cfg, activeRoute),
			requestedKind:          startupSelectorKind(cfg, activeRoute),
			chain:                  slices.Clone(plan.chain),
			useCase:                plan.useCase,
			useRecommend:           plan.useRecommend,
			ceilingSource:          inputCeiling.source,
			ceilingFallbackFrom:    inputCeiling.fallbackFrom,
			ceilingReason:          inputCeiling.fallbackReason,
			ceilingSelectors:       inputCeiling.fallbackSelectors,
			ceilingFailedLookups:   inputCeiling.failedLookups,
			ceilingHasUsableWindow: inputCeiling.hasUsableWindow,
			ceilingExplicitReserve: inputCeiling.explicitReserve,
			// The frozen inputs a later /model set re-prepares from: exactly
			// the values used above, never re-resolved (#376 M2).
			effective:       bundle.Effective,
			models:          bundle.Models,
			router:          bundle.Router,
			resolveEndpoint: resolveEndpoint,
			resolver:        resolver,
			observedLog:     observedLog,
			readsSaved:      readsSavedAnswers(resolver, capStatus),
			planOpts:        planOpts,
			flags:           f,
			orchVerifier:    orchVerifier,
			dispatchNotify:  dispatchNotifySink(dispatchNotice),
		},
		startupModelOptions: thinkOpts,

		projectContext:         &projectState,
		projectContextScripted: scriptedProjectContext(f),
	}
	// What /status reads beside the live state (#857).
	sess.startup, sess.retrieval, sess.retrievalExplicit = view, mountedRetrieval, f.ragDB != "" && retrievalEnabled
	sess.bindJournalCallbacks(journal)
	if verifySlot != nil {
		verifySlot.SetOnOutcome(sess.changeTracker().recordVerify)
	}
	sess.retrievalOpts = retrievalOpts
	sess.activeRoute, sess.dispatchRoute = 0, dispatchSlot
	sess.selection.checkOutcomes = prep.outcomes
	sess.syncAuthorsFromSession()
	sess.bindDecisionGrants(stderr)
	if pendingTrust {
		projectState.approve(grants, projectState.digest)
		sess.publishedProjectKey = projectState.grantKey
		if compactStartup {
			view.deferredPublished = true
		} else if lineSourceModeFor(f) != sourceREPL {
			showPublishedProjectContext(stderr, sess, nil, spacer)
		}
	}

	if sess.maxSteps == 0 {
		sess.maxSteps = 16 // mirror agent defaultMaxSteps so the footer's k/max is accurate
	}
	if lineSourceModeFor(f) == sourceREPL {
		if base, err := os.UserConfigDir(); err == nil {
			sess.commandsDir = golemmeta.CommandsDir(base)
		}
	}
	if hooks.afterSessionReady != nil {
		if err := hooks.afterSessionReady(sess); err != nil {
			return err
		}
	}

	interrupts := make(chan struct{}, 1)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, interruptSignals()...)
	defer signal.Stop(sigCh)

	// Interactive REPL routes Ctrl-C through replControl: mid-turn cancels the
	// turn; a first idle Ctrl-C hints and a second quits. It also reprints the
	// prompt under async auto-index notices so the prompt is never buried. The
	// one-shot (-p) path keeps the plain cancel-the-turn wiring and stderr
	// notices.
	replCtx := ctx
	notice := sess.notice
	onInterrupt := func() {
		select {
		case interrupts <- struct{}{}:
		default:
		}
	}
	if !f.promptSet {
		var cancelREPL context.CancelFunc
		replCtx, cancelREPL = context.WithCancel(ctx)
		defer cancelREPL()
		// #372: registered after cancelREPL so it runs first (LIFO): on the
		// normal exit path a late manager's replCtx binding is retired
		// before the context is canceled, and closeLateMounts then shuts it
		// down in its ordered slot, exactly as stopAfter below arranges for a
		// startup manager. An idle Ctrl-C quit calls cancelREPL directly,
		// so there the binding fires first and closeLateMounts joins it.
		defer sess.disarmLateExec()
		ctrl := newReplControl(stdout, stderr, interrupts, cancelREPL)
		sess.control = ctrl
		if feedbackSvc != nil {
			feedbackSvc.warn.set(ctrl.notice)
		}
		if dispatchNotice != nil {
			dispatchNotice.set(ctrl.notice)
		}
		notice = ctrl.notice
		sess.notice = ctrl.notice
		onInterrupt = ctrl.interrupt
		if bgManager != nil {
			// replCtx is the manager's host lifetime (#346): idle Ctrl-C quit
			// and any other REPL-context cancellation tear every background job
			// down even while run is still unwinding. Deferred AFTER the
			// construction-time Shutdown defer, so LIFO stops an unstarted
			// callback before normal deferred shutdown; Shutdown's sync.Once
			// makes an already-running callback and normal teardown safe and
			// blocking.
			stopAfter := context.AfterFunc(replCtx, bgManager.Shutdown)
			defer stopAfter()
		}
		if hooks.afterBackgroundReady != nil {
			hooks.afterBackgroundReady(bgManager, bgExecTools, cancelREPL)
		}
	}
	go func() {
		for range sigCh {
			onInterrupt()
		}
	}()

	// indexer is nil unless auto-indexing is enabled. It is started late so
	// the REPL branch can bind the idle display first and stop it before the
	// source closes; every other mode never starts it at all. /use restarts it
	// over the new profile's bundle.
	var indexer *autoIndexRunner
	startupIndex := indexTarget{
		cfg: bundle.Config, router: bundle.Router, embChain: embChain,
		recorder: groundingRec, summarize: sourceSummarizer, usage: usage,
	}
	if ready != nil {
		indexer = &autoIndexRunner{launch: func(t indexTarget) func() {
			// Launched after startup construction succeeds so async notices never
			// interleave the synchronous startup block, and setup errors do not race
			// the background job against deferred provider cleanup.
			autoCtx, cancelAuto := context.WithCancel(ctx)
			autoDone := make(chan struct{})
			go func() {
				defer close(autoDone)
				rawEmbedder := newChainEmbedder(func(rc context.Context, rreq provider.RoutingRequest) (embedExecutor, error) {
					return t.router.Route(rc, rreq)
				}, t.embChain, t.usage)
				runAutoIndex(autoCtx, autoIndexJob{
					root:          root,
					dbPath:        autoDBPath,
					workspaceID:   autoWorkspaceID,
					cfg:           t.cfg,
					router:        t.router,
					embedder:      wrapBackgroundEmbedder(rawEmbedder, tGate),
					probeEmbedder: rawEmbedder,
					embChain:      t.embChain,
					weighter:      feedbackWeighter,
					progressive:   f.progressive,
					recorder:      t.recorder,
					usage:         t.usage,
					summarize:     wrapBackgroundSummarizer(t.summarize, tGate),
					ready:         ready,
					gate:          tGate,
					yield:         lazyPreflight.yieldIndex,
					notice:        notice,
				})
			}()
			return func() {
				cancelAuto()
				<-autoDone
			}
		}}
	}
	if hooks.startAutoIndex != nil {
		indexer = &autoIndexRunner{launch: func(indexTarget) func() { return hooks.startAutoIndex() }}
	}
	sess.indexer = indexer

	// beginWork is every mode's switch from setup to work: the startup view,
	// then the auto-index job, so its notices never interleave the view.
	// stop is deferred by the caller; it is a no-op when nothing started.
	beginWork := func(mode lineSourceMode) (stop func(), err error) {
		view.transition(stderr, spacer, sess, f, repairs())
		if indexer == nil {
			return func() {}, nil
		}
		indexer.start(startupIndex)
		stop = indexer.stop
		if hooks.afterAutoIndexStart != nil {
			if err := hooks.afterAutoIndexStart(mode, mountedRetrieval, feedbackSvc); err != nil {
				return stop, err
			}
		}
		return stop, nil
	}

	// One boundary for both AgentFlow routes, after setup hooks: the project
	// context refresh runs first, inside the invocation's interrupt context, so
	// a trust failure is reported before the startup view (C10-14). Internal
	// planner/task steps keep this captured snapshot.
	runAgentflow := func(mode lineSourceMode, src lineSource) error {
		runCtx, cancel := interruptContext(sess.sandboxNoticeContext(ctx), interrupts)
		defer cancel()
		if err := refreshProjectContext(runCtx, stderr, sess); err != nil {
			return err
		}
		if f.goalSet {
			resolvedGoal, _, _, skillErr := resolveHeadlessTurnPrompt(runCtx, stderr, sess, f.goal)
			if skillErr != nil {
				return skillErr
			}
			f.goal = resolvedGoal
		}
		stop, err := beginWork(mode)
		defer stop()
		if err != nil {
			return err
		}
		turnStarted = true
		if f.goalSet {
			return runAgentflowAuthor(runCtx, src, stdout, stderr, interrupts, sess, f, root)
		}
		return runAgentflowTask(runCtx, stdout, stderr, interrupts, sess, f, root)
	}

	// Final dispatch. A line source is created only where an interactive read
	// can actually happen, so the modes that never read stdin open no reader.
	//
	// Auto-indexing is orthogonal to input and every branch must start it when
	// enabled (through beginWork): shouldStartAutoIndex excludes only -p and
	// -goal, so -plan wants the background refresh without wanting a reader.
	// Only the REPL has to bind the idle display first, which is why it begins
	// work inside its source. Keeping the call in all three branches makes that
	// invariant structural -- a branch that forgets it leaves the retrieve
	// wrapper on its warming message for the whole run while the startup view
	// has already announced a refresh that never starts.
	switch lineSourceModeFor(f) {
	case sourceAnswerOnly:
		// Interactive -goal reads only the plan-lock approval: a source, but
		// no idle display and no history.
		return withLineSource(newInput(inputConfig{
			Stdin:       stdin,
			Stdout:      stdout,
			Stderr:      stderr,
			NoEditor:    f.noEditor,
			Getenv:      os.Getenv,
			Root:        root,
			OnInterrupt: onInterrupt,
		}), func(src lineSource) error {
			return runAgentflow(sourceAnswerOnly, src)
		})
	case sourceNone:
		if f.goalSet || f.planPath != "" {
			return runAgentflow(sourceNone, nil)
		}
		// runOneShot refreshes project context itself, after the view.
		stop, err := beginWork(sourceNone)
		defer stop()
		if err != nil {
			return err
		}
		turnStarted = true
		return runOneShot(ctx, stdout, stderr, interrupts, sess, f.prompt)
	}

	loadRecipes(sess)
	view.collisions, view.recipes = sess.collisions, sess.recipeIssues
	view.skillCollisions, view.skills = sess.effectiveSkillProblems()
	// An approved REPL receipt needs the live recipe catalog to distinguish
	// runnable skills from names shadowed by a recipe.
	if pendingTrust && !compactStartup {
		showPublishedProjectContext(stderr, sess, nil, spacer)
	}

	// /edit is wired regardless of -no-editor: the flag disables the inline
	// line editor, not external composition. Availability is still gated on
	// real terminals at dispatch time.
	base, derr := dataDirBase(os.Getenv)
	if derr != nil {
		// Reported, not discarded. Leaving goalEditor nil rendered "/edit
		// requires an interactive terminal", which sends a user with a HOME-less
		// environment hunting a terminal problem that does not exist. The
		// error's own text names nothing the repair needs.
		view.addStore(storeIssueFor(os.Getenv, root, featureEditDrafts, "", derr))
	} else {
		// A read-only look at the drafts location: inside the workspace it is
		// a problem now, and Compose's own guard still refuses each draft.
		if dir := filepath.Join(base, "golem"); errors.Is(validatePathOutsideWorkspace(dir, root), pathguard.ErrInsideRoot) {
			view.addStore(storeIssueFor(os.Getenv, root, featureEditDrafts, dir, pathguard.ErrInsideRoot))
		}
		sess.goalEditor = &ttyGoalEditor{
			stdin: stdin, stdout: stdout, stderr: stderr,
			getenv:  os.Getenv,
			ops:     realTermOps{},
			run:     runEditorProcess,
			dataDir: filepath.Join(base, "golem"),
			root:    root,
		}
	}
	return withLineSource(newInput(inputConfig{
		Stdin:      stdin,
		Stdout:     stdout,
		Stderr:     stderr,
		NoEditor:   f.noEditor,
		UseHistory: true, // only the default REPL reads goals worth recalling
		// A history that cannot open joins the startup problems; recall
		// keeps this session's goals.
		HistoryIssue: view.addStore,
		Getenv:       os.Getenv,
		Root:         root,
		// Raw mode disables ISIG, so the editor sees Ctrl-C as an in-band
		// byte; it delivers the event to the same policy owner the SIGINT
		// handler uses, keeping one interrupt taxonomy for both modes.
		OnInterrupt: onInterrupt,
		OnInput:     tGate.NotifyInput,
	}), func(src lineSource) error {
		// #477 / #943: post-startup re-admissions (after /grants clear or
		// /destinations revoke) prompt through the SAME lineSource as every
		// other read, never a second stdin reader racing the editor.
		if tofuEligible {
			sess.destAdmission.setPromptChoice(lineSourcePromptChoice(src))
		} else {
			sess.destAdmission.setPrompt(lineSourcePromptYN(src))
		}
		// ...and draw the section above that question on the stream the line
		// source prints to (inputConfig.Out defaults to Stdout), not stderr.
		sess.destAdmission.setReplOut(stdout)
		// Bound before the auto-index goroutine can emit a notice, so no
		// asynchronous message is ever rendered through the default display
		// while a source exists.
		if sess.control != nil {
			sess.control.setIdleDisplay(src.IdleDisplay)
			// Leave prompt mode and unbind after the notice producer is joined
			// and before the source closes, so shutdown notices and late Ctrl-C
			// events never render through a closed source or print a trailing
			// prompt after exit.
			defer func() {
				sess.control.leavePrompt()
				sess.control.setIdleDisplay(nil)
			}()
		}
		// After the recipe, editor and source setup, so their output lands
		// above the view. stop cancels and joins the auto-index writer before
		// withLineSource closes the source, so no notice can reach a closed
		// source.
		stop, err := beginWork(sourceREPL)
		defer stop()
		if err != nil {
			return err
		}
		turnStarted = true
		return runREPL(replCtx, src, stdout, interrupts, sess)
	})
}

func interruptSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}
