package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/consult"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// replSession holds the per-process state the REPL needs.
type replSession struct {
	// profile is the resolved Runtime Profile the runtime was built with (#387).
	profile golemruntime.Profile
	// mode is the active session Permission Mode (ADR 0003), stored
	// independently of approvalGrants and snapshotted per turn.
	mode                permissionMode
	cliFlags            flags                                                       // startup normalized CLI flags prior to GolemDefaults merge
	activeProfileID     profiles.ID                                                 // currently active Model Profile ID, or "" if loaded from models.json/configless
	capProfileStore     fingerprint.Store                                           // shared fingerprint profile store for /use bundle bootstrap
	capEvidenceLog      func(func(string) (string, bool)) fingerprint.EvidenceStore // shared capability evidence log binder for /use
	credentialStore     config.CredentialStore                                      // OS credential store (or test fake) for /use and /escalate
	observedLog         fingerprint.EvidenceStore                                   // shared passive real-run evidence store (active even under -no-cap-probe)
	summarizer          *swappableSummarizer                                        // atomic runtime summarizer handle retargeted on /use
	sessionRemoteGrants map[remoteGrantKey]bool                                     // structured remote consent reused across /use; cleared on /grants clear
	switchedBundles     []*providerbootstrap.Bundle                                 // bundles built by /use; closed on process exit
	commandsDir         string
	recipes             map[string]recipe.Recipe
	recipeHint          *recipeInvocationHint
	recipeExec          *recipeExecutionHint
	recipeCriteria      []recipe.Criterion
	skillInvoke         *skillInvocation
	secretMatcher       func(string) bool
	mentionRunGH        func(ctx context.Context, args ...string) ([]byte, bool, error)
	canary              *canaryBinding
	orch                *agent.Orchestrator
	runtime             *golemruntime.Runtime
	newOrchestrator     func() *agent.Orchestrator
	tools               []agent.Tool
	baseSystem          string
	// Mid-session mounting (#372). root is the canonical workspace root the
	// gated tools are built over; sysInputs are the composition inputs behind
	// baseSystem (invariant: baseSystem == composeSystem(sysInputs); the
	// -goal planner reads the same inputs through injectedContext); tools[:readToolCount] are
	// the file tools the runtime rebuilds itself; mountAt is where the gated
	// write/exec tools sit (startup order parity); writeToolCount is how many
	// write tools are mounted (exec inserts after them); scratch records
	// -scratch so /allow-write can say promotion stays startup-bound;
	// lateStore is the checkpoint store /allow-write opened (nil when
	// -allow-write owned it at startup, whose store main.go closes itself).
	root             string
	mentionWorkspace *tools.Workspace
	stdinTerminal    bool // real stdin is a TTY; required for live privilege expansion
	sysInputs        systemInputs

	// Live sources of the startup view's notes (#857), set at startup:
	// undoPending is the interrupted-undo checkpoint count (negative when it
	// may exist but is unknown); checkpoints holds the latest known checkpoint
	// summary (populated at startup and updated after turn seal, /undo, /rewind,
	// and /allow-write so /status never queries SQLite); summarizeModel and
	// summarizePriced are summarizeNoticeInputs' summarize head and price.
	// routes are the session's planned routes: the startup network plan's, with
	// the active and dispatch slots replaced at each published /model set.
	undoPending     int
	checkpoints     checkpointSummary
	summarizeModel  string
	summarizePriced bool
	routes          []providerbootstrap.PlannedRoute

	// What /status reads beside the live state (#857). startup is the facts
	// startup recorded. retrieval is the mounted retrieve wrapper, nil when
	// none is mounted; retrievalExplicit is set when retrieval was attempted
	// from an explicit -rag-db, whether or not it opened. activeRoute and
	// dispatchRoute are routes' slots for the active route and its
	// parent-following dispatch route (-1 when absent), which /model set
	// replaces at publication. collisions are the recipes named like built-in
	// commands, replaced by a /recipes reload whose discovery succeeds.
	startup           *startupView
	retrieval         *readyRetrieve
	retrievalExplicit bool
	// retrievalOpts and indexer are what /use rebuilds the mounted retrieval
	// from: the options every reader of this session is opened with, and the
	// background index job (nil when this session runs none).
	retrievalOpts              retrieveOpts
	indexer                    *autoIndexRunner
	activeRoute, dispatchRoute int
	collisions                 []recipeCollision
	recipeIssues               []recipeIssue // the other recipe problems; reload replaces both
	// noticeStyle is stderr's style, stored by the startup view when it
	// prints, so the late-mount commands notice (sess.notice writes to stderr)
	// is emphasized as the startup view's is. Zero (plain) until then.
	noticeStyle consoleStyle

	// Observed evidence is separate from the last successful publication so a
	// failed removal remains pending even after the new evidence is observed.
	projectContext         *projectContextState
	publishedProjectKey    string
	projectContextScripted bool

	gitSnapshot    gitContextSnapshot
	noGitContext   bool
	noCompress     bool
	readToolCount  int
	mountAt        int
	writeToolCount int
	scratch        bool
	lateStore      *checkpointStore
	// lateManager is the background manager /allow-exec created (bgManager
	// aliases it for /jobs); lateStop is its REPL-context binding. Both nil
	// when -allow-exec owned the manager at startup.
	lateManager *tools.BackgroundManager
	lateStop    func() bool
	// verifier is the REPL-mode post-write verification slot (#372, #576),
	// bound to the session root and sandbox policy; the orchestrator verifies
	// through it. Every REPL session has one (armed or disabled at startup
	// under -allow-write, absent until /allow-write otherwise). nil outside
	// the REPL and in narrow tests: every method is nil-safe. An unarmed slot
	// still lets verifyBatch run its post-Verify ctx.Err() check (see run()).
	verifier *tools.VerifierSlot
	// sandbox is the session's frozen sandbox policy (resolveSandbox): what
	// /allow-write builds the verifier under and /allow-exec builds its
	// manager under, the same one startup used.
	sandbox tools.SandboxConfig
	// screenBudget is -credential-screen-budget, frozen at startup: every
	// workspace that runs commands (the /allow-exec mount, the /allow-write
	// verifier) is built with it.
	screenBudget            time.Duration
	maxSteps                int
	maxStepsExplicit        bool
	stderr                  io.Writer
	warnTokens              int
	warnCostUSD             float64
	turnGate                *turnGate
	lazyPreflight           *lazyStartupPreflight
	dispatchChain           []string
	delegateChain           []string
	autoIndexEmbChain       []string
	autoIndexSummarizeChain []string
	// startupBudget is the budget resolved at startup. It is IMMUTABLE and
	// exists only for the AgentFlow planner/driver, which freeze their own
	// request metadata; every REPL reader (status, /context, trace metadata)
	// asks runtime.Budget() instead, because /model set republishes the
	// runtime's budget without touching this field (#376 M4).
	startupBudget   agent.Budget
	color           bool
	noColor         bool // -no-color, for writers styled later (the /grants listing)
	clock           func() time.Time
	retrieveOmitted bool // when true, /tools appends the omission note

	session *session // nil => --no-session (no history, no persistence)
	// strictApproval is -strict-approval (#584), the value the runtime was
	// built with. /grants, /tools and /auto-edits read the active
	// conversation's exposure record only when it is set and a session exists.
	strictApproval bool

	memory       *memory.SQLiteStore // nil => memory disabled (-no-memory or open failed)
	memoryDBPath string              // the database file SQLite opened (the resolved Disk); re-secured after writes
	workspaceID  string              // stable id used to scope memory create/list/search

	records *memory.MemoryRecordStore // nil => agent memory disabled (-agent-memory absent or open failed)

	lastModel string // last routed ActualModel for /model
	// Multi-author tracking and git dirty attribution for self-review
	// visibility and refusal (#847). Retained across /model set and /use;
	// reset on /new and /clear; reloaded on /resume.
	authorModels          []provider.ModelIdentity
	dirtyBaselineCaptured bool
	attributedDirty       map[string]string
	unattributedDirty     map[string]bool
	// consultants is the loaded consultants.json, nil when /consult is
	// disabled; advisory is the single staged consult receipt for the next
	// goal only (#382).
	//
	// interceptorsOn is a DENORMALIZED security gate and must stay honest:
	// InspectAdvisory runs whatever chain sess.orch was built with, and only
	// the FULL chain (-interceptors) scans advisory text and gates @pr:<num>
	// foreign mention screening; the always-on guards (#575) do not. A true
	// gate over a guards-only orchestrator would admit unscanned consultant
	// bytes under a flag the operator never set.
	// main.go sets it from f.interceptors, the same flags value interceptorsFor
	// branches on when newOrchestratorFactory builds sess.orch's chain; any
	// future writer must keep the two on one source.
	consultants       map[string]consult.Consultant
	interceptorsOn    bool
	advisory          *agent.Advisory
	journal           *checkpointJournal // nil unless writes or /rewind opened the store
	rewindOnlyJournal bool               // true when /rewind opened journal without mounted write tools
	changes           *sessionChangeTracker
	decisionLedger    bool                 // opt-in -decision-ledger / /decisions on (ADR 0005)
	decisions         *decisionLedgerStore // nil unless -decision-ledger or /decisions on opened it
	lateDecisions     *decisionLedgerStore // closed by closeLateMounts when opened via /decisions on
	// bgManager owns every background command (#346). nil => background exec
	// disabled (-allow-exec absent or non-interactive mode). Process-scoped by
	// the interactive-process-scope policy: /new, /clear, and successful
	// /resume leave its jobs and handles untouched (grants still clear at
	// those boundaries).
	bgManager *tools.BackgroundManager
	// grants is the session-scoped approval grant store (#341). Built once at
	// startup; cleared unconditionally on /new and /clear, on successful
	// /resume, and via /grants clear; read by the per-run approver. nil only
	// in grant-free contexts (methods are nil-safe; the /auto-edits and
	// /grants commands lazily initialize it).
	grants *approvalGrants
	// generation is the session's monotonic Workspace Mutation Generation
	// counter (ADR 0006 §1b), shared across write/promote tools, checkpoint
	// undo/rewind restores, exec tools, post-write verification, and grants.
	generation *tools.WorkspaceGeneration
	// destAdmission is the destination-consent surface (#477). Its lifetime
	// is deliberately different from grants: conversation resets (/new,
	// /clear, /resume) leave destination authority standing, while
	// /grants clear revokes it and suppresses remembered TOFU destinations for
	// the rest of the process, and the next GOAL re-runs the batch gate.
	// nil in ungated contexts.
	destAdmission  *destinationAdmission
	tofuStore      *destinationTrustStore // interactive TTY REPL persistent TOFU store
	tofuSuppressed *atomic.Bool           // set by /grants clear for the rest of this process
	// headlessApprover is the non-interactive -allow-tool approver (#352). It
	// is non-nil only for one-shot runs that named at least one gated tool;
	// the REPL never has one, and a nil value keeps the pre-#352 fail-safe.
	headlessApprover *headlessApprover
	// machine is the -output-format json/stream-json writer (#352). It is nil
	// in text mode and in the REPL, and every call site treats nil as "no
	// machine output", so no existing path changes shape.
	machine        *machineWriter
	allowWrite     bool
	allowExec      bool
	mcpAttached    bool     // true when external MCP tools are attached (force approver)
	mcpPermissions []string // connected MCP servers for permissions:/status disclosure (#580)
	obs            *observ  // nil unless -trace/-telemetry enabled
	feedback       *feedbackService
	pressureWarn   bool             // enable the one-per-run context-pressure warning line
	pressure       *pressureCapture // latest attempted Runtime turn; owned by the REPL loop
	// usage binds the active profile's prices to the process totals. A nil
	// ledger in narrow tests records and prints nothing.
	usage *usageLedger
	// mixed mirrors what newOrchestratorFactory puts in ContextManager.Mixed, so
	// the renderer can tell whether a tool result's flat Content is what the
	// model actually read. Same -progressive flag, one source.
	mixed bool

	// grounding runs claim-support verification after a completed turn (#348).
	// nil unless -grounding is active AND both retrieval and a verifier chain
	// resolved at startup.
	grounding *groundingService

	thinkModels capChecker
	// selection is the model this session runs on (#376). /think gating and
	// the /model status block read it; a successful /model set replaces it.
	selection modelSelection
	// startupModelOptions is frozen for AgentFlow task/planner consumers.
	// REPL turns and status use runtime.ModelOptions() instead.
	startupModelOptions provider.ModelOptions

	notice func(string) // stderr notices; rebound to control.notice in the REPL

	// control coordinates the prompt, async notices, and Ctrl-C. nil in tests
	// and non-interactive callers, where runREPL falls back to a plain prompt
	// and the caller's interrupt wiring.
	control    *replControl
	interrupts <-chan struct{}
	input      lineSource

	// consentNotShown is set by a slash command whose consent section or
	// question could not be shown (errConsentNotShown); runREPL then ends the
	// session with it before reading another goal.
	consentNotShown error
	// restoreFailed is set if a temporary single-turn runtime override (such
	// as /escalate) fails to restore the primary runtime configuration.
	restoreFailed error
	// recentFailures retains bounded, sanitized failure evidence from recent
	// turns for /escalate handoffs; cleared on /new, /clear, and /resume.
	recentFailures []turnFailureEvidence
	// lastGoal is the newest goal given to a turn, saved or not, for a bare
	// /escalate: a failed goal never reaches the stored history. It is held
	// whole and in memory only, and the handoff screens it before bounding it.
	// Cleared with recentFailures.
	lastGoal string
	// reviewIntent holds only the pre-mention goal of the most recent turn
	// with checkpointed edits. lastGoal can contain unrelated chat or file data.
	reviewIntent string
	// reviewCriteria holds the screened acceptance criteria from the most recent
	// recipe turn with checkpointed edits, sharing reviewIntent's lifecycle.
	reviewCriteria reviewCriteriaState

	// configOrigin and configLoaded are what startup loaded, for the config a
	// repair line names. stdoutFile is the file command output is written to:
	// command writers measure their style on it, never on the writer they are
	// handed (rendererRawWriter is not a file).
	configOrigin config.Origin
	configLoaded bool
	stdoutFile   *os.File

	// goalEditor backs /edit. nil outside the default REPL and in narrow
	// tests that never dispatch it; nil renders the unavailable message.
	goalEditor goalEditor

	// getenv resolves environment variables for session-scoped paths; nil
	// selects os.Getenv via env().
	getenv func(string) string

	// structureGitPath overrides the host git executable used by /structure in
	// tests; empty selects "git".
	structureGitPath string
}

// renderPermissions formats the session's effective permissions line,
// including connected MCP server posture even when zero tools are selected.
func (s *replSession) renderPermissions() string {
	return renderPermissionsWithMCP(s.runtime.EffectivePermissions(), s.mcpPermissions)
}

// env returns the session's environment lookup, defaulting to os.Getenv.
func (s *replSession) env() func(string) string {
	if s != nil && s.getenv != nil {
		return s.getenv
	}
	return os.Getenv
}

func (s *replSession) changeTracker() *sessionChangeTracker {
	if s == nil {
		return nil
	}
	if s.changes == nil {
		s.changes = newSessionChangeTracker()
	}
	return s.changes
}

func (s *replSession) bindJournalCallbacks(j *checkpointJournal) {
	if s == nil || j == nil {
		return
	}
	j.setGeneration(s.generation)
	j.setOnCommitted(s.changeTracker().recordMutation)
	j.setOnUndoApplied(s.recordDecisionUndoApplied)
}

// repairFacts is what a command response's repair lines may name: the
// config startup loaded, and the live selection's config and endpoints.
func (s *replSession) repairFacts() repairFacts {
	var cfg *config.Config
	if s.selection.effective != nil {
		cfg = s.selection.effective.Config()
	}
	f := s.selection.flags
	// A REPL routes the agent route, which golem models -probe-all reaches
	// with the same server flags: nothing is elsewhere.
	return newRepairFacts(cfg, s.configOrigin, s.configLoaded, repairRun{
		planning: f.goalSet, ollamaOverride: f.ollamaURL != "", readsSaved: s.selection.readsSaved,
	}, s.selection.resolveEndpoint)
}

// replReadFailure names a goal read that failed in golem's words (#917
// I3-A2, A3, A5): an over-long line, an oversized paste or a terminal read,
// with the errno words of the read's own error, never a stream's path. A
// failure the view already vouches for, a framing sentinel and a lifecycle
// failure alone (a terminal golem could not restore) keep their own words.
// Error() and the chain are err's.
func replReadFailure(err error) error {
	rest, _ := withoutLifecycle(err)
	if rest == nil || describeFailure(err).recognized() {
		return err
	}
	if _, ok := sentinelText(rest); ok {
		return err
	}
	var fact string
	switch {
	case errors.Is(rest, bufio.ErrTooLong):
		fact = "an input line is longer than golem's 1 MiB limit"
	case errors.Is(rest, errPasteTooLarge):
		fact = withErrno("a pasted block is larger than golem's 1 MiB limit", rest)
	default:
		fact = withErrno("golem could not read terminal input", rest)
	}
	return newIndexRefusal([]string{fact}, "%w", err)
}

// runREPL reads lines from in, dispatching slash commands and running every
// other line as an agent goal. A value on interrupts cancels the in-flight Run
// without ending the loop. EOF (Ctrl-D) returns nil. A consent section or
// question that could not be shown returns its errConsentNotShown error
// without reading another goal.
func runREPL(ctx context.Context, src lineSource, out io.Writer, interrupts <-chan struct{}, sess *replSession) error {
	sess.interrupts = interrupts
	sess.input = src
	if sess.control != nil {
		defer sess.control.leavePrompt()
	}
	for {
		if sess.control != nil {
			sess.control.enterPrompt()
		}
		// The source prints the prompt. runREPL must not: the editor arriving
		// in task 5 prints and repaints its own, and two printers double it.
		line, ok, err := src.ReadGoal(ctx, promptText)
		if err != nil {
			if ctx.Err() != nil {
				return nil // ctx canceled at the prompt: exit quietly (idle Ctrl-C quit / shutdown)
			}
			return replReadFailure(err) // scanner failure (e.g. line too long): surface it, as before
		}
		if !ok {
			_, _ = fmt.Fprintln(out)
			return nil // EOF (Ctrl-D)
		}
		if sess.control != nil {
			sess.control.enterTurn()
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rawLine := line
		var hint *recipeInvocationHint
		var execHint *recipeExecutionHint
		var criteria []recipe.Criterion
		var skillInv *skillInvocation
		if strings.HasPrefix(line, "/") {
			forced, exit := dispatchSlash(ctx, out, sess, line)
			hint, sess.recipeHint = sess.recipeHint, nil
			execHint, sess.recipeExec = sess.recipeExec, nil
			criteria, sess.recipeCriteria = sess.recipeCriteria, nil
			skillInv, sess.skillInvoke = sess.skillInvoke, nil
			if err := sess.consentNotShown; err != nil {
				return err
			}
			if err := sess.restoreFailed; err != nil {
				_, _ = fmt.Fprintln(out, "escalate: model restoration failed; REPL stopped")
				return err
			}
			if exit {
				return nil
			}
			if forced == "" && skillInv == nil {
				continue
			}
			if forced != "" {
				// /edit's result is a forced model goal: it falls through to the
				// recording and run below, bypassing slash dispatch exactly once
				// even when it begins with "/".
				line = forced
			}
		}
		// One UTF-8 boundary for every source. The editor rejects malformed
		// bytes at the terminal, but the scanner and /edit never pass through
		// it, and the provider transport is JSON: it would substitute U+FFFD
		// silently, so the model would answer a question the user did not type
		// and history would store bytes arrow recall cannot reproduce. A
		// correctly encoded U+FFFD is fine here -- only x/term cannot represent
		// it -- so validity, not content, is the test.
		if !utf8.ValidString(line) {
			_, _ = fmt.Fprintln(out, invalidUTF8Warning)
			continue
		}
		// Pre-turn boundary (#477 D12): a /grants clear leaves ensure
		// re-armed, and the SAME batch gate re-runs here — before the goal,
		// never mid-turn. Denial (or decline) keeps the session usable for
		// slash commands but runs no goal; a section that could not be shown
		// ends the session.
		if sess.destAdmission != nil {
			if err := sess.destAdmission.ensure(ctx); err != nil {
				_, _ = fmt.Fprintln(out, turnAdmissionLine.failureText(err))
				if errors.Is(err, errConsentNotShown) {
					return err
				}
				_, _ = fmt.Fprintln(out, "The goal does not run; the REPL continues.")
				continue
			}
		}
		// Expand inline REPL context mentions (@file:<path>, @diff, @staged,
		// @pr:<num>) before sending the turn (#945). For workspace skills,
		// expand mentions ONLY on operator-typed <args> — never on SKILL.md
		// bytes (#840). Recall stores the user's unexpanded line so arrow-up
		// history stays concise.
		mentionInput := line
		if skillInv != nil {
			mentionInput = skillInv.rawArgs
		}
		mentionCtx, cancelMentions := interruptContext(ctx, interrupts)
		expanded, mentionErr := expandMentions(mentionCtx, out, sess, mentionInput)
		cancelMentions()
		if mentionErr != nil {
			if errors.Is(mentionErr, context.Canceled) {
				_, _ = fmt.Fprintln(out, "canceled")
			} else {
				_, _ = fmt.Fprintln(out, "mentions: "+describeFailure(mentionErr).line("inline mention could not be expanded"))
			}
			continue
		}
		turnPrompt := expanded.Prompt
		runOpts := turnRunOptions{
			recipeHint:      hint,
			recipeExec:      execHint,
			reviewIntent:    mentionInput,
			reviewCriteria:  criteria,
			foreignExposure: expanded.ForeignExposure,
		}
		recordLine := line
		if skillInv != nil {
			rendered, skillErr := renderWorkspaceSkillTurn(skillInv.skill, expanded.Prompt)
			if skillErr != nil {
				_, _ = fmt.Fprintln(out, describeFailure(skillErr).line("workspace skill could not be prepared"))
				continue
			}
			turnPrompt = rendered
			runOpts.skillName = skillInv.skill.Name
			runOpts.skillGrantKey = skillInv.grantKey
			recordLine = rawLine
		}
		// Record accepted goals after inspection has had a chance to block
		// sensitive content or abort on a canary. Unrelated failures retain
		// existing history.
		_, runErr := runOnceWithOptions(ctx, out, interrupts, sess, turnPrompt, src, runOpts)
		if !interceptor.SensitiveBlocked(runErr) && !canaryAborted(runErr) && !errors.Is(runErr, errRecipeHintRefused) {
			src.RecordGoal(recordLine)
			if sessionSaveRefused(runErr) {
				_, _ = fmt.Fprintln(out, "The next turn uses the latest saved history, without this unsaved turn. Use /new for a separate session.")
			}
		}
		if errors.Is(runErr, errModelRestoreFailed) {
			_, _ = fmt.Fprintln(out, "recipes: model restoration failed; REPL stopped")
			return runErr
		}
		// A tool approval or a recipe hint's destination question that could
		// not be shown: no answer was read, so none may be read as a goal.
		if errors.Is(runErr, errConsentNotShown) {
			return runErr
		}
	}
}

// errOneShotFailed signals a one-shot turn that already reported its failure
// on stderr; main exits non-zero without printing a second message.
var errOneShotFailed = errors.New("one-shot run failed")

// runOneShot executes exactly one agent turn for -p. In text mode only the
// final answer is written to stdout (with a single trailing newline); every
// other line the turn produces — tool progress, warnings, errors — goes to
// stderr via runOnce. A nil line source means no interactive approver exists,
// so absent a #352 headless approver the runtime fail-safe denies any
// approval-gated tool call.
//
// #352: in a machine format, stdout carries the protocol event stream
// (stream-json) or nothing yet (json), and then exactly one golem.result.v1
// record — written on EVERY outcome, including failures and cancellations, so
// a consumer always ends on a result line. The record, not the protocol
// terminal event, completes the stream.
func runOneShot(ctx context.Context, stdout, stderr io.Writer, interrupts <-chan struct{}, sess *replSession, prompt string) error {
	resolveCtx, cancelResolve := interruptContext(sess.sandboxNoticeContext(ctx), interrupts)
	resolvedPrompt, skillName, skillGrantKey, resolveErr := resolveHeadlessTurnPrompt(resolveCtx, stderr, sess, prompt)
	cancelResolve()
	var (
		res    agent.Result
		runErr error
	)
	if resolveErr != nil {
		var skillUntrusted *skillUntrustedError
		var skillRefused *skillRefusalError
		switch {
		case errors.As(resolveErr, &skillUntrusted):
			_, _ = fmt.Fprintln(stderr, skillUntrusted.human())
		case errors.As(resolveErr, &skillRefused):
			_, _ = fmt.Fprintln(stderr, skillRefused.human())
		default:
			_, _ = fmt.Fprintln(stderr, projectContextRefreshLine(resolveErr))
		}
		runErr = resolveErr
	} else {
		res, runErr = runOnceWithOptions(ctx, stderr, interrupts, sess, resolvedPrompt, nil, turnRunOptions{
			skillName:     skillName,
			skillGrantKey: skillGrantKey,
		})
	}
	if sess.machine != nil {
		// Ordinary post-run local errors preserve the captured terminal result
		// while failing the invocation. A detected canary is the exception:
		// the final result fails without an answer even if Runtime already
		// emitted run.finished or a different run.failed. The earlier events
		// remain intact, and Runtime cancellation keeps its precedence.
		rec := sess.machine.buildResult(res, runErr)
		if werr := writeJSONLine(stdout, rec); werr != nil {
			_, _ = fmt.Fprintln(stderr, turnMachineOutputLine.failureText(werr))
			return errOneShotFailed
		}
		if runErr != nil || rec.Status != "completed" {
			return errOneShotFailed // reported in the record; exit 1
		}
		return nil
	}
	if runErr != nil {
		return errOneShotFailed // runOnce already reported the failure on stderr
	}
	if strings.TrimSpace(res.Answer) == "" {
		return golemText("one-shot: model produced no final answer")
	}
	answer := res.Answer
	if isTerminalOutput(stdout) {
		// #433: the progress stream quoted these bytes; reprinting them raw
		// would hand the same controls to the same terminal. Redirected stdout
		// bypasses sanitization. Sanitize before trimming so a final CRLF keeps
		// its CR paired with the newline Fprintln restores.
		answer = sanitizeTerminalStream(answer)
	}
	_, _ = fmt.Fprintln(stdout, strings.TrimRight(answer, "\n"))
	return nil
}

// interruptContext scopes Ctrl-C to one operation and joins its watcher before
// returning to the prompt. Cleanup may also be called by approval/checkpoint code.
func interruptContext(ctx context.Context, interrupts <-chan struct{}) (context.Context, context.CancelFunc) {
	childCtx, cancel := context.WithCancel(ctx)
	if interrupts == nil {
		return childCtx, cancel
	}
	select {
	case <-interrupts:
	default:
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-interrupts:
			cancel()
		case <-childCtx.Done():
		}
	}()
	return childCtx, func() { cancel(); <-stopped }
}

// sandboxNoticeContext routes sandbox notices to the session display
// independently of the model's reply. Keep the session's async sink for jobs
// that finish after this turn or while the REPL is at an idle prompt.
func (sess *replSession) sandboxNoticeContext(ctx context.Context) context.Context {
	notify := sess.notice
	if notify == nil {
		return ctx
	}
	return tools.WithSandboxNotice(ctx, func(note string) {
		notify(sandboxNoticeLine(note))
	})
}

// sandboxNoticeLine formats one sandbox notice for the session display. The
// blocked-load note matches exactly and is replaced by Golem's flag advice;
// every other note is shown as sandboxNoteText screens it.
func sandboxNoticeLine(note string) string {
	if note == tools.SeatbeltLoadBlockedNote {
		return "note: a command's error output carries the marker dyld prints when the sandbox blocks a library load; if you confirm which toolchain folder it needs and trust its contents, restart golem with -sandbox-read-root DIR to let commands read and run files there"
	}
	return "note: " + sandboxNoteText(note)
}

// sandboxNoteText is the operator's copy of a post-run sandbox note (#917
// K9): the tools package's own words and the workspace names its credential
// screen let through, which the repair needs. A note that may carry a
// credential has its quoted names withheld (screenQuotedNames); the rest is
// cleaned once, and a span that looks like a credential, in the original
// spelling or the cleaned one, is redacted, so a name the command chose
// cannot carry a secret to the terminal. The model's copy is untouched.
func sandboxNoteText(note string) string { return screenedField(screenQuotedNames(note)) }

// screenQuotedNames withholds every Go-quoted name in a note that may carry a
// credential. The tools package quotes a name holding whitespace, a quote, a
// backslash or a non-graphic rune, so a tab or escape before a token arrives
// as a backslash sequence whose letter joins the token and hides it from a
// scan of the note's bytes (#917 K9). The note is suspect when a scan finds
// anything in the whole note as it arrived or as displayField shows it, in a
// quoted name's spelling, or in the name read back; a finding can run across
// an escape or from one name into the next, so no part of a quoted name is
// kept then. A suspect note's names each become one placeholder; a note with
// no finding keeps its bytes, and screenedField then redacts nothing. A held
// name keeps golem's suffix after its placeholder when the note's structure
// proves it golem's: the name before it, read back, plus the suffix is this
// name (renameAside's to = name + suffix). It is the operator's only handle
// for finding what was set aside. A name cut short has no closing quote: it
// reads to the end of the note, and its cut marker and the note after it are
// kept, with no suffix. Bare names hold no escape, so screenedField's two
// scans see them whole.
func screenQuotedNames(note string) string {
	type quoted struct {
		start, end int    // the span, opening quote through closing quote
		spelling   string // the bytes between the quotes
		value      string // the name read back
		closed     bool
	}
	var names []quoted
	shown := displayField(note)
	suspect := indexDiagnostic(note) != note || indexDiagnostic(shown) != shown
	for i := 0; ; {
		j := strings.IndexByte(note[i:], '"')
		if j < 0 {
			break
		}
		q := quoted{start: i + j}
		value, n, closed := readQuoted(note[q.start+1:])
		q.end, q.value, q.closed = q.start+1+n, value, closed
		q.spelling = strings.TrimSuffix(note[q.start+1:q.end], `"`)
		if !closed {
			q.spelling = note[q.start+1 : q.end]
		}
		suspect = suspect || indexDiagnostic(q.spelling) != q.spelling || indexDiagnostic(value) != value
		names = append(names, q)
		i = q.end
	}
	if !suspect {
		return note
	}
	var b strings.Builder
	last := 0
	for i, q := range names {
		b.WriteString(note[last:q.start])
		b.WriteString(`"` + withheldName)
		if q.closed {
			if suffix := heldSuffix.FindString(q.value); suffix != "" && i > 0 && names[i-1].closed && names[i-1].value+suffix == q.value {
				b.WriteString(suffix)
			}
			b.WriteByte('"')
		} else if k := strings.LastIndex(q.spelling, sandboxNoteCut); k >= 0 {
			// The note after the last cut marker is the tools package's own
			// words: no closing quote came after it.
			b.WriteString(q.spelling[k:])
		}
		last = q.end
	}
	b.WriteString(note[last:])
	return b.String()
}

// withheldName stands for a quoted name in a note that may carry a
// credential; sandboxNoteCut is the tools package's mark on a name it cut.
const (
	withheldName   = "[REDACTED_SECRET]"
	sandboxNoteCut = "…[cut]"
)

// heldSuffix is what the tools package's renameAside appends to a name it
// sets aside: ".golem-held-", the run's 8 lowercase hex digits, and from the
// second of its 100 tries a collision number, 2 to 100.
var heldSuffix = regexp.MustCompile(`\.golem-held-[0-9a-f]{8}(-([2-9]|[1-9][0-9]|100))?$`)

// readQuoted reads a Go-quoted string's body from s through its closing
// quote, or to the end of s: n is the bytes read, closed whether a quote ended
// it. A backslash sequence that does not decode (a cut can split one) reads as
// a space in value, so its letters cannot join a token beside it; only an
// ASCII byte after the backslash is skipped with it, so a lone backslash
// before a multi-byte rune (a cut before "…[cut]") leaves that rune whole.
func readQuoted(s string) (value string, n int, closed bool) {
	var b []byte
	rest := s
	for rest != "" {
		if rest[0] == '"' {
			return string(b), len(s) - len(rest) + 1, true
		}
		r, multibyte, tail, err := strconv.UnquoteChar(rest, '"')
		switch {
		case err != nil:
			b, tail = append(b, ' '), rest[1:]
			if rest[0] == '\\' && len(rest) > 1 && rest[1] < utf8.RuneSelf {
				tail = rest[2:]
			}
		case r < utf8.RuneSelf || !multibyte:
			b = append(b, byte(r))
		default:
			b = utf8.AppendRune(b, r)
		}
		rest = tail
	}
	return string(b), len(s), false
}

// turnLine is one of the lines a turn prints for a failure (#917): golem's
// lead, then the failure view, or fallback, which names what failed there,
// when golem can name nothing.
type turnLine struct{ lead, fallback string }

// failureText is l's line for err, without a newline.
func (l turnLine) failureText(err error) string {
	return l.lead + describeFailure(err).line(l.fallback)
}

// A turn's failure lines, roughly in the order a turn can print them.
var (
	turnAdmissionLine       = turnLine{"destination admission: ", "the model server destinations could not be checked"}
	turnCheckpointBeginLine = turnLine{"checkpoint: ", "the checkpoint journal stopped after a failure, so the goal did not run"}
	turnRenderFlushLine     = turnLine{"warning: render flush incomplete: ", "the last output could not be written"}
	turnTelemetryOffLine    = turnLine{"warning: telemetry disabled: ", "the telemetry file could not be opened"}
	turnSnapshotKeyLine     = turnLine{"warning: snapshot key not carried forward: ", "the runtime could not take the new key"}
	turnCheckpointSealLine  = turnLine{"checkpoint: ", "this turn's checkpoint could not be sealed"}
	turnTelemetryWriteLine  = turnLine{"warning: telemetry write incomplete: ", "the telemetry file could not be written"}
	turnTraceLine           = turnLine{"warning: trace not written: ", "the trace file could not be written"}
	turnErrorLine           = turnLine{"error: ", runFailedText}
	turnSessionNotSavedLine = turnLine{"warning: ", "the session could not be saved"}
	turnAuthorSaveLine      = turnLine{"warning: ", "session authors could not be saved"}
	turnSessionRefreshLine  = turnLine{"warning: session state not refreshed: ", "the saved session could not be reloaded"}
	turnMachineOutputLine   = turnLine{"golem: machine output incomplete: ", "the result record could not be written"}
)

// turnRunOptions carries optional per-turn hints, escalation overrides, and
// exposure metadata for one agent turn (#945, #943).
type turnRunOptions struct {
	recipeHint            *recipeInvocationHint
	recipeExec            *recipeExecutionHint
	skillName             string
	skillGrantKey         string
	foreignExposure       string
	retainForeignExposure bool
	historyProjection     *golemruntime.HistoryProjection
	turnContext           []golemruntime.ContextItem
	escalation            *escalationTurnOptions
	reviewRun             bool
	reviewIntent          string
	reviewCriteria        []recipe.Criterion
}

// runOnce runs a single agent turn, rendering all progress and errors to out.
// It returns the run result so runOneShot can extract the final answer; the
// REPL ignores it.
func runOnce(ctx context.Context, out io.Writer, interrupts <-chan struct{}, sess *replSession, line string, src lineSource) (agent.Result, error) {
	return runOnceWithOptions(ctx, out, interrupts, sess, line, src, turnRunOptions{})
}

func runOnceWithRecipeHint(ctx context.Context, out io.Writer, interrupts <-chan struct{}, sess *replSession, line string, src lineSource, hint *recipeInvocationHint) (agent.Result, error) {
	return runOnceWithOptions(ctx, out, interrupts, sess, line, src, turnRunOptions{recipeHint: hint})
}

// effectiveTurnMaxSteps is the step limit a turn shows and the one it runs
// under. They are always the same number: the runtime holds only a typed
// -max-steps, so a limit from a profile default, a /use switch or a recipe
// reaches the turn here or not at all.
func effectiveTurnMaxSteps(sess *replSession, execHint *recipeExecutionHint) (displayMaxSteps int, turnMaxSteps int) {
	displayMaxSteps = sess.maxSteps
	if execHint == nil || execHint.maxSteps <= 0 {
		return displayMaxSteps, sess.maxSteps
	}
	capped := min(execHint.maxSteps, recipe.MaxStepsLimit)
	if sess.maxStepsExplicit && sess.maxSteps > 0 && capped > sess.maxSteps {
		capped = sess.maxSteps
	}
	return capped, capped
}

// All unattended denials reach the host's Denied bit, even when dispatch has
// no approver or strict suspension bypasses the allowlist. Neither the public
// tool.finished event nor the model-visible result is used as evidence.
type headlessDenialObserver struct {
	sess *replSession
	out  io.Writer
}

func (headlessDenialObserver) OnStep(context.Context, agent.StepEvent) error         { return nil }
func (headlessDenialObserver) OnToolCall(context.Context, agent.ToolCallEvent) error { return nil }
func (headlessDenialObserver) OnToken(context.Context, agent.TokenEvent) error       { return nil }

func (o headlessDenialObserver) OnToolResult(_ context.Context, e agent.ToolResultEvent) error {
	if e.Denied {
		o.sess.recordToolDecision(o.out, approvalEvent{Call: e.Call})
	}
	return nil
}

func (s *replSession) observeHeadlessDenials(out io.Writer, obs agent.Observer) agent.Observer {
	if !s.decisionLedgerActive() {
		return obs
	}
	return composeObserver(headlessDenialObserver{sess: s, out: out}, nil, obs)
}

func runOnceWithOptions(ctx context.Context, out io.Writer, interrupts <-chan struct{}, sess *replSession, line string, src lineSource, opts turnRunOptions) (_ agent.Result, retErr error) {
	hint := opts.recipeHint
	execHint := opts.recipeExec
	esc := opts.escalation
	turnMode := sess.effectiveMode()
	turnReadOnly := (execHint != nil && execHint.readOnly) || turnMode == modePlan
	displayMaxSteps, turnMaxSteps := effectiveTurnMaxSteps(sess, execHint)
	if esc != nil {
		displayMaxSteps, turnMaxSteps = esc.maxSteps, esc.maxSteps
	}

	runCtx, cancel := interruptContext(sess.sandboxNoticeContext(ctx), interrupts)
	defer cancel()
	if esc == nil {
		if err := refreshProjectContext(runCtx, out, sess); err != nil {
			_, _ = fmt.Fprintln(out, projectContextRefreshLine(err))
			return agent.Result{}, err
		}
		if opts.skillGrantKey != "" {
			if sess.projectContext == nil || !sess.projectContext.trusted(sess.grants) || sess.projectContext.grantKey != opts.skillGrantKey {
				refusal := newSkillUntrustedRefusal(opts.skillName)
				_, _ = fmt.Fprintln(out, refusal.human())
				return agent.Result{}, refusal
			}
		}
		sess.lastGoal = line
	}

	rend := newRenderer(out, sess.color, displayMaxSteps, sess.clock, sess.mixed)
	rend.warnPressure = sess.pressureWarn
	renderOut := rend.rawWriter()
	writeRunLine := func(format string, args ...any) {
		_ = rend.breakLine()
		_, _ = fmt.Fprintf(renderOut, format+"\n", args...)
	}
	// A nil source means no interactive approver is available -- one-shot mode
	// in production, read-only sessions in tests. It is capability absence, not
	// a mode assertion: the runtime's nil-approver fail-safe then denies every
	// gated call.
	//
	// #352: -allow-tool installs a non-interactive approver instead. It is
	// checked FIRST because a headless run has no line source by construction,
	// so the interactive branch could never be reached for it.
	var approver agent.Approver
	onApprovalDecision := func(actx context.Context, ev approvalEvent) {
		if ev.Approved && ev.ApprovalMode != "" {
			if tj := sess.turnJournal(); tj != nil {
				tj.recordCallApproval(agent.ToolCallScope(actx), ev.ApprovalMode)
			}
		}
		sess.recordToolDecision(renderOut, ev)
	}
	switch {
	case turnReadOnly:
		// Read-only recipe turns cannot approve writes or commands.
	case sess.headlessApprover != nil:
		approver = &trackedHeadlessApprover{
			inner:      sess.headlessApprover,
			onDecision: onApprovalDecision,
		}
	case src != nil && needsApprover(sess.allowWrite, sess.allowExec, sess.mcpAttached):
		ap := newReplApprover(src, renderOut, sess.color)
		ap.beforeWrite = rend.breakLine
		ap.grants = sess.grants
		ap.hostCommands = !nativeSandbox(sess.sandbox)
		ap.mode = turnMode
		ap.allowPrefixGrants = sess.stdinTerminal
		ap.allowFileGrants = sess.stdinTerminal
		ap.onDecision = onApprovalDecision
		ap.promptDenialReason = sess.decisionLedgerActive()
		approver = ap
	}

	if esc == nil && sess.canary.needsRenewal() {
		if err := sess.renewCanary(); err != nil {
			writeRunLine("%s", errCanaryUnavailable)
			return agent.Result{}, errCanaryUnavailable
		}
	}

	// #946: pause contended background auto-index work and drain any single
	// admitted background request before preflight or foreground inference.
	endTurn, gateErr := sess.turnGate.BeginTurn(runCtx)
	if gateErr != nil {
		if runCtx.Err() != nil {
			writeRunLine("canceled")
		} else {
			writeRunLine("%s", turnErrorLine.failureText(gateErr))
		}
		return agent.Result{}, gateErr
	}
	defer endTurn()

	if esc == nil {
		if err := sess.ensurePreflight(runCtx, renderOut); err != nil {
			reportLazyPreflightError(runCtx, renderOut, sess, err)
			return agent.Result{}, err
		}
	}

	if esc == nil && hint != nil {
		restore, err := applyRecipeModelHint(runCtx, renderOut, sess, *hint)
		if err != nil {
			_ = rend.breakLine()
			_, _ = io.WriteString(renderOut, refusalText(runCtx, sess, "recipes: ", "the hinted chain failed its tool-capability check", callerRecipeRefused, err))
			if refused := (*recipeHintRefusedError)(nil); errors.As(err, &refused) && refused.grantRetained {
				_, _ = fmt.Fprintln(renderOut, destinationGrantRetainedNotice)
			}
			return agent.Result{}, err
		}
		if restore != nil {
			defer func() {
				if restoreErr := restore(context.WithoutCancel(runCtx)); restoreErr != nil {
					retErr = errors.Join(retErr, &modelRestoreError{cause: restoreErr})
				}
			}()
		}
	}

	// Arm the durable checkpoint journal for this turn (#355). A refusal
	// (interrupted undo pending, or the journal latched by an earlier
	// failure) blocks the model turn before the provider is called and
	// before any telemetry sink opens for a run that will never happen;
	// slash commands remain usable. Read-only recipe turns cannot mutate files,
	// so they skip arming the write journal.
	if tj := sess.turnJournal(); tj != nil && !turnReadOnly {
		sess.bindJournalCallbacks(tj)
		if jerr := tj.beginTurn(runCtx, line, cancel); jerr != nil {
			if canaryAborted(jerr) {
				sess.canary.burn()
			}
			writeRunLine("%s", turnCheckpointBeginLine.failureText(jerr))
			if ferr := rend.finish(); ferr != nil {
				writeRunLine("%s", turnRenderFlushLine.failureText(ferr))
			}
			return agent.Result{}, jerr
		}
		if approver != nil {
			tj.setRequireApproval(true)
		}
	}

	var (
		runID     = conversation.NewID()
		startedAt time.Time
		sink      *agenttrace.TelemetrySink
	)
	if sess.obs != nil {
		runID = sess.obs.nextRunID()
		startedAt = sess.obs.clock()
		var serr error
		if sink, serr = sess.obs.startSink(runID, startedAt); serr != nil {
			writeRunLine("%s", turnTelemetryOffLine.failureText(serr))
		}
		if sink != nil {
			defer func() { _ = sink.Close() }()
		}
	}
	var feedbackObserver agent.Observer
	if sess.feedback != nil {
		feedbackObserver = sess.feedback.observer(runID)
	}
	// Grounding capture is per turn: the recorder holds only what THIS turn
	// retrieved, and the collector only observes when the feature is active. A
	// typed nil would still satisfy agent.Observer, so the variable stays an
	// interface and composeObserver drops it when it is nil.
	var (
		groundCollector *groundingCollector
		groundObserver  agent.Observer
	)
	if sess.grounding != nil {
		sess.grounding.beginTurn()
		groundCollector = &groundingCollector{}
		groundObserver = groundCollector
	}
	observer := composeObserver(rend, sink, feedbackObserver, groundObserver)
	if approver == nil || sess.headlessApprover != nil {
		observer = sess.observeHeadlessDenials(renderOut, observer)
	}

	// Trace metadata only: the runtime builds the real agent.Request. Tools,
	// Approver, and Options are deliberately absent — the runtime supplies its
	// own tools and model options (both from golem.Options), and the approver
	// travels on the Turn below.
	traceSys := traceSystem(sess.sysInputs)
	if esc != nil && esc.system != "" {
		traceSys = esc.system
	}
	reqHistorySummary := sess.session.historySummary() // nil-safe: nil session => empty
	reqHistory := sess.session.history()               // nil-safe: nil session => nil
	if opts.historyProjection != nil {
		reqHistorySummary = opts.historyProjection.Summary
		reqHistory = opts.historyProjection.History
	}
	req := agent.Request{
		Goal:           line,
		System:         traceSys,
		HistorySummary: reqHistorySummary,
		History:        reqHistory,
		MaxSteps:       displayMaxSteps,
		Budget:         sess.runtime.Budget(),
		// Mirrors golem.Runtime.Run's turn request; TestFinalAnswerRecoveryWire_TraceAndTelemetry
		// pins both (two requests sent, and the trace says true) (#767).
		RecoverThinkingOnlyAnswer: true,
		// Mirrors the turn request below (#947).
		SoftLandOnStepCap: true,
	}
	// A session's id is its provider session id (#533). Without one (-p,
	// -no-session) the turn gets a fresh random id that only keys provider
	// cache affinity: OpenCode Go refuses a request without one (#911), and
	// the runtime loads and saves nothing for it.
	threadID, sessionID := "", ""
	if sess.session != nil {
		threadID = sess.session.id
	} else {
		sessionID = rand.Text()
	}
	// #947 / #946: interactive TTY REPL turns prompt before summarizing so the
	// user can continue seamlessly (+10 steps). Piped REPLs (!stdinTerminal)
	// and one-shot (-p, src == nil) never prompt interactively and soft-land
	// automatically.
	interactiveTTY := src != nil && sess.stdinTerminal
	var onStepCap func(context.Context, agent.StepCapEvent) (agent.StepCapDecision, error)
	if interactiveTTY {
		onStepCap = func(pctx context.Context, ev agent.StepCapEvent) (agent.StepCapDecision, error) {
			return promptStepCap(pctx, src, renderOut, rend.breakLine, ev, func(extra int) {
				rend.maxSteps = ev.MaxSteps + extra
			}, func() {
				if rend.maxSteps == 0 {
					rend.maxSteps = ev.MaxSteps
				}
			})
		}
	}
	warnOut := sess.stderr
	if warnOut == nil {
		warnOut = renderOut
	}
	turnWarnTokens, turnWarnCostUSD := sess.warnTokens, sess.warnCostUSD
	turnUsage := sess.usage
	if esc != nil {
		turnWarnTokens, turnWarnCostUSD = esc.warnTokens, esc.warnCostUSD
		turnUsage = esc.usage
	}
	turnPrices := turnUsage.rates()
	guardrail := newTurnUsageGuardrail(
		turnWarnTokens, turnWarnCostUSD, turnPrices,
		interactiveTTY, src, renderOut, warnOut, rend.breakLine,
	)
	var onBeforeNextCall func(context.Context, agent.BeforeNextCallEvent) (agent.BeforeNextCallDecision, error)
	if guardrail != nil {
		onBeforeNextCall = guardrail.Check
	}
	// The capture is composed FIRST, ahead of the renderer/sink/feedback/
	// grounding fanout above: that fanout stops at the first observer error,
	// and the /context sample must already be recorded when the renderer's
	// pressure warning fails to write. Nesting keeps the existing
	// renderer-then-sink order intact.
	turnPressure := &pressureCapture{runID: runID}
	if esc == nil {
		sess.pressure = turnPressure
	}
	observer = composeObserver(turnPressure, nil, observer)
	var turnInstructions string
	if turnReadOnly && (sess.allowWrite || sess.allowExec || sess.mcpAttached || sess.sysInputs.delegate) {
		if execHint != nil && execHint.readOnly {
			turnInstructions = "This turn is running in read-only mode (recipe read_only: true). Only read-only inspection tools are available; do not attempt to modify files or execute commands."
		} else {
			turnInstructions = "This turn is running in read-only mode (permission mode: plan). Only read-only inspection tools are available; do not attempt to modify files or execute commands."
		}
	}
	turnAdvisory := sess.advisory // staged by /consult; consumed by this turn only (#382)
	if esc != nil {
		// Unauthorized staged /consult advice is strictly excluded from /escalate (#943).
		turnAdvisory = nil
	}
	turn := golemruntime.Turn{
		ThreadID:     threadID,
		SessionID:    sessionID,
		RunID:        runID,
		Message:      line,
		Instructions: turnInstructions,
		Context:      opts.turnContext,
		Approver:     approver, // nil when read-only => runtime fail-safe denies Write/Exec
		Observer:     observer,
		Advisory:     turnAdvisory,
		// The Run rotates the snapshot key if its text exposes it (#430).
		SystemKeys:            sess.sysInputs.systemKeys(),
		SoftLandOnStepCap:     true,
		OnStepCap:             onStepCap,
		OnBeforeNextCall:      onBeforeNextCall,
		ReadOnly:              turnReadOnly,
		MaxSteps:              turnMaxSteps,
		ForeignExposure:       opts.foreignExposure,
		HistoryProjection:     opts.historyProjection,
		RetainForeignExposure: opts.retainForeignExposure,
	}
	wasAcquired := false
	if tj := sess.turnJournal(); tj != nil {
		wasAcquired = tj.acquired()
	}
	var preDirty map[string]string
	var preDirtyOK bool
	if !opts.reviewRun {
		preDirty, preDirtyOK = sess.capturePreTurnGitBaseline(runCtx)
	}
	if sess.decisionLedgerActive() {
		sess.recordDecisionGoalSubmitted(renderOut, line)
	}
	res, runErr := sess.runtime.Run(runCtx, turn, sess.machine.sink())
	// Seal immediately after Run on every path: writes applied before an
	// interrupt or provider error must stay undoable. The error is joined
	// with the run error below, after the session-persistence demotion, so
	// that demotion can never swallow a durability failure.
	var (
		savedCP footerCheckpoint
		sealErr error
	)
	if tj := sess.turnJournal(); tj != nil && !turnReadOnly {
		var sealed sealedCheckpoint
		sealed, sealErr = tj.sealTurn(ctx)
		savedCP = footerCheckpoint{ID: sealed.id, Files: sealed.files}
		if savedCP.ID > 0 || (!wasAcquired && tj.acquired()) {
			sess.refreshCheckpoints(ctx)
		}
	}
	sess.feedback.finishRun(runID)
	// On every path: a rotated snapshot key already reached the wire, and the
	// next goal must not frame the snapshot under the exposed key again.
	if err := adoptSnapshotKey(sess, res.SystemKeys); err != nil {
		writeRunLine("%s", turnSnapshotKeyLine.failureText(err))
	}
	// An interrupted approval surfaces as context.Canceled from inside the run
	// and races the interrupt watcher's cancel(). Synchronize the derived
	// context here so status and rendering never depend on scheduler order: an
	// interrupted approval IS a cancellation. This deliberately flips the
	// recorded trace/telemetry status for that case from error to canceled.
	if errors.Is(runErr, context.Canceled) {
		cancel()
	}
	// Inspect both trees before demoting session errors or presenting a seal
	// failure: either can carry a canary abort or sensitive block with a
	// sensitive side-error.
	sensitiveBlock := interceptor.SensitiveBlocked(runErr) || interceptor.SensitiveBlocked(sealErr)
	canaryBlock := canaryAborted(runErr) || canaryAborted(sealErr)
	if canaryBlock {
		sess.canary.burn()
	}
	// A sealed checkpoint proves that edits landed even if the turn later
	// failed. Never retain a blocked goal or replace intent on a chat turn.
	if savedCP.Files > 0 {
		sess.reviewIntent = ""
		sess.reviewCriteria = reviewCriteriaState{}
		if !sensitiveBlock && !canaryBlock {
			sess.reviewIntent = screenReviewIntent(sess, opts.reviewIntent)
			sess.reviewCriteria = screenReviewCriteria(sess, opts.reviewCriteria)
		}
	}
	var sessionSaveErr error
	if res.Answer != "" &&
		errors.Is(runErr, golemruntime.ErrSessionPersistence) &&
		!sessionSaveRefused(runErr) &&
		!sensitiveBlock && !canaryBlock &&
		!errors.Is(runErr, context.Canceled) &&
		!errors.Is(runErr, context.DeadlineExceeded) {
		sessionSaveErr = runErr
		runErr = nil
	}
	if sealErr != nil {
		runErr = errors.Join(runErr, sealErr)
		if !sensitiveBlock && !canaryBlock {
			writeRunLine("%s", turnCheckpointSealLine.failureText(sealErr))
		}
	}
	// One goal is all a staged advisory buys, and only a turn that survives the
	// whole reconciliation above consumes it. Deciding right after Run would
	// read a runErr that neither the session-persistence demotion nor the seal
	// join had settled yet: an answered-but-unpersisted turn would keep an
	// advisory it had already spent, and a turn that failed to seal would lose
	// one it never got to use.
	//
	// res.Answer != "" is the plan's D6 carve-out, not an accident: a turn that
	// finishes cleanly with no content never put the advice to work, so the
	// slot survives for the retry exactly as a failed turn's does.
	if esc == nil {
		if runErr == nil && res.Answer != "" {
			sess.advisory = nil
		}
		// A policy refusal or context exhaustion can fail every subsequent goal
		// with the same advice. Drop the optional input and let the user retry.
		dropReason := ""
		switch {
		case errors.Is(runErr, agent.ErrAdvisoryBlocked):
			dropReason = "interceptor refusal"
		case errors.Is(runErr, agent.ErrContextExhausted):
			dropReason = "context exhaustion"
		}
		if dropReason != "" && sess.advisory != nil {
			writeRunLine("dropped staged advice from %s after %s", sess.advisory.Source, dropReason)
			sess.advisory = nil
		}
	}
	// A failed tail flush loses only buffered display bytes on the progress
	// stream; the run itself completed. Demoting it to a warning keeps a good
	// one-shot answer printable and records telemetry as the success it was.
	if ferr := rend.finish(); ferr != nil && runErr == nil {
		writeRunLine("%s", turnRenderFlushLine.failureText(ferr))
	}

	// The agent run's outcome is SNAPSHOTTED here, before grounding, because
	// grounding is a post-run model call that can block, time out, or be
	// interrupted.
	//
	// The end time is load-bearing: taken after grounding it would fold the
	// verifier's wall time into the agent run's recorded duration. The status is
	// ordering insurance rather than a live guard — runStatus returns
	// "completed" whenever runErr is nil, ahead of its cancellation case, and
	// grounding runs only when the status already IS "completed" and never
	// touches runErr, so recomputing it later would agree today. It is
	// snapshotted anyway so that a future change to runStatus's precedence
	// cannot silently relabel a completed answer as canceled because its
	// verifier was interrupted.
	status, partial := runStatus(runErr, runCtx.Err() != nil)
	endedStr := ""
	// Post-run observability on EVERY exit path. Uses the parent ctx (not runCtx)
	// so a canceled turn still flushes its partial trace.
	if sess.obs != nil {
		endedStr = sess.obs.clock().UTC().Format(time.RFC3339Nano)
		// Telemetry's root run span closes from its own clock, so it must finish
		// BEFORE grounding runs or the span absorbs the verifier's wall time.
		if sink != nil {
			if ferr := sink.Finish(res, status); ferr != nil {
				writeRunLine("%s", turnTelemetryWriteLine.failureText(ferr))
			}
		}
	}
	// Outside the obs block on purpose: ordinary sessions run with
	// observability off. Every path after Run reaches here exactly once.
	turnUsage.addRun(res)
	runDuration := rend.now().Sub(rend.runStart)

	if !sensitiveBlock && !canaryBlock {
		sess.recordTurnFailureEvidence(res, runErr)
	}

	// Grounding verification (#348). Only a completed run has a final answer
	// worth judging, and only runCtx makes Ctrl-C during the judge prompt. It
	// never assigns to res, res.Usage, or runErr: a verifier outcome is not an
	// agent outcome. Skipped for /escalate so the isolated turn never dials the
	// primary profile's grounding router.
	var groundingRaw json.RawMessage
	if esc == nil && sess.grounding != nil && status == "completed" {
		rep, diag, show := sess.grounding.verify(runCtx, res.Answer, groundCollector, func() {
			// Only fires when a model call is actually being made. Two sequential
			// verifier calls on a local backend can take tens of seconds, and the
			// answer has already finished streaming, so without this the REPL
			// looks hung until the verdict lands.
			_ = rend.writeDim(groundingCheckingLine)
		})
		if show {
			// Dim, like the run footer: this is a status line about the turn, not
			// part of the answer. Writing it through the renderer also keeps it
			// ordered against the streamed answer instead of racing the markdown
			// buffer, and a failed write costs only display bytes.
			_ = rend.writeDim(groundingSummaryLine(rep, diag))
			if raw, merr := json.Marshal(rep); merr == nil {
				groundingRaw = raw
				// #352: the machine surface reuses the SAME marshalled report
				// the trace records, so the two can never disagree.
				sess.machine.setGrounding(raw)
			}
		}
	}

	if sess.obs != nil && sess.obs.trace && canaryBlock {
		writeRunLine("warning: trace not written: canary detected")
	}
	if sess.obs != nil && sess.obs.trace && sensitiveBlock && !canaryBlock {
		writeRunLine("warning: trace not written: sensitive content detected")
	}
	if sess.obs != nil && sess.obs.trace && !sensitiveBlock && !canaryBlock {
		traceTools := sess.tools
		if esc != nil && len(esc.tools) > 0 {
			traceTools = esc.tools
		}
		if turnReadOnly {
			// The runtime decides which extras a read-only turn keeps
			// (memory search and dispatch stay mounted), so ask it.
			traceTools = sess.runtime.ReadOnlyTurnTools()
		}
		meta := agenttrace.TraceMeta{
			Goal:                      req.Goal,
			System:                    turn.SystemPrompt(req.System),
			HistorySummary:            req.HistorySummary,
			History:                   req.History,
			MaxSteps:                  req.MaxSteps,
			Budget:                    req.Budget,
			ToolSchemaHash:            toolSchemaHash(traceTools),
			RecoverThinkingOnlyAnswer: req.RecoverThinkingOnlyAnswer,
			SoftLandOnStepCap:         req.SoftLandOnStepCap,
			ModelHint:                 lastRoutedModel(res),
		}
		startedStr := startedAt.UTC().Format(time.RFC3339Nano)
		if terr := sess.obs.writeTrace(runID, startedStr, endedStr, meta, res, status, partial, runErr, groundingRaw); terr != nil {
			writeRunLine("%s", turnTraceLine.failureText(terr))
		}
	}

	// The runtime saved the retained exposure although the turn itself was not
	// saved. A session with nothing stored has nothing to reload.
	reloadRetained := func() {
		if !opts.retainForeignExposure || sess.session == nil {
			return
		}
		if _, err := sess.session.switchTo(context.WithoutCancel(ctx), sess.session.id); err != nil && !errors.Is(err, conversation.ErrNotFound) {
			writeRunLine("%s", turnSessionRefreshLine.failureText(err))
		}
	}
	recordTurnAuthors := func() {
		if opts.reviewRun || sensitiveBlock || canaryBlock {
			return
		}
		var turnModels modelIdentityResolver
		if esc != nil && esc.models != nil {
			turnModels = esc.models
		} else if resolver, ok := sess.selection.models.(modelIdentityResolver); ok {
			turnModels = resolver
		}
		if err := sess.recordTurnAuthors(context.WithoutCancel(ctx), res, turnModels, preDirty, preDirtyOK); err != nil {
			writeRunLine("%s", turnAuthorSaveLine.failureText(err))
		}
	}
	if runErr != nil {
		reloadRetained()
		recordTurnAuthors()
		if runCtx.Err() != nil && !sensitiveBlock && !canaryBlock {
			writeRunLine("canceled")
			rend.checkpointHint(savedCP)
			return res, runErr
		}
		writeRunLine("%s", turnErrorLine.failureText(runErr))
		if !sensitiveBlock && !canaryBlock {
			rend.checkpointHint(savedCP)
		}
		return res, runErr
	}
	if esc == nil {
		if m := lastRoutedModel(res); m != "" {
			sess.lastModel = m
		}
	}
	if sessionSaveErr != nil {
		reloadRetained()
		writeRunLine("%s", turnSessionNotSavedLine.failureText(sessionSaveErr))
	} else if sess.session != nil && (res.Answer != "" || opts.retainForeignExposure) {
		if _, err := sess.session.switchTo(ctx, sess.session.id); err != nil {
			writeRunLine("%s", turnSessionRefreshLine.failureText(err))
		}
	}
	recordTurnAuthors()
	rend.finalFooter(res, runDuration, turnPrices, savedCP)
	return res, nil
}

// stepCapContinueSteps is the per-continuation step increment offered by the
// interactive REPL prompt when a turn reaches its step cap (#947).
const stepCapContinueSteps = 10

// promptStepCap asks the user in an interactive REPL how to handle a turn that
// reached its step limit (#947): continue for +10 steps (default on Enter),
// synthesize a tool-free wrap-up summary, or stop immediately without an extra
// model call. EOF stops cleanly; Ctrl-C normalizes to context.Canceled; a
// prompt write failure wraps errConsentNotShown so runREPL ends cleanly.
func promptStepCap(ctx context.Context, src lineSource, out io.Writer, beforeWrite func() error, ev agent.StepCapEvent, onContinue func(extra int), onSummarize func()) (agent.StepCapDecision, error) {
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return agent.StepCapDecision{}, questionNotShown(err)
		}
	}
	prompt := fmt.Sprintf("Reached step limit (%d/%d). Continue for +%d steps, or summarize now? [C]ontinue / [s]ummarize / [q]uit ",
		ev.StepsUsed, ev.MaxSteps, stepCapContinueSteps)
	line, ok, err := src.ReadAnswer(ctx, prompt)
	if errors.Is(err, errInterrupted) {
		_, _ = fmt.Fprintln(out)
		return agent.StepCapDecision{}, context.Canceled
	}
	if err != nil {
		_, _ = fmt.Fprintln(out)
		return agent.StepCapDecision{}, err
	}
	if !ok {
		_, _ = fmt.Fprintln(out)
		return agent.StepCapDecision{Action: agent.StepCapStop}, nil
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "c", "continue":
		if onContinue != nil {
			onContinue(stepCapContinueSteps)
		}
		return agent.StepCapDecision{Action: agent.StepCapContinue, ExtraSteps: stepCapContinueSteps}, nil
	case "s", "summarize":
		if onSummarize != nil {
			onSummarize()
		}
		return agent.StepCapDecision{Action: agent.StepCapSummarize}, nil
	case "q", "quit":
		return agent.StepCapDecision{Action: agent.StepCapStop}, nil
	default:
		return agent.StepCapDecision{Action: agent.StepCapStop}, nil
	}
}

// sessionSaveRefused reports a session-persistence failure that refused the
// write outright: a lost revision CAS, or a SQLite lock timeout, which is a
// refused write just like a lost CAS and keeps its original SQL error. These
// stay run errors instead of demoting to "session not saved" warnings, and the
// REPL explains that the next turn continues without the unsaved turn.
func sessionSaveRefused(err error) bool {
	if !errors.Is(err, golemruntime.ErrSessionPersistence) {
		return false
	}
	var sqliteErr *sqlite.Error
	return errors.Is(err, conversation.ErrConflict) ||
		(errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY)
}

// lastRoutedModel returns the ActualModel of the last step that carried a
// RouteOutcome, or "" if none did.
func lastRoutedModel(res agent.Result) string {
	for i := len(res.Steps) - 1; i >= 0; i-- {
		if oc := res.Steps[i].RouteOutcome; oc != nil {
			return oc.ActualModel.String()
		}
	}
	return ""
}

// dispatchSlash handles a slash command; returns true to exit the REPL.
// dispatchSlash handles one slash command. A non-empty forced return is a
// goal the caller must run as a model goal -- /edit's result, which bypasses
// slash dispatch exactly once even when it begins with "/".
func dispatchSlash(ctx context.Context, out io.Writer, sess *replSession, line string) (forced string, exit bool) {
	sess.recipeHint = nil
	sess.recipeExec = nil
	sess.recipeCriteria = nil
	sess.skillInvoke = nil
	fields := strings.Fields(line)
	cmd := fields[0]
	switch cmd {
	case "/exit", "/quit":
		return "", true
	case "/trust":
		handleTrust(ctx, out, sess, fields)
	case "/destinations":
		handleDestinations(ctx, out, sess, fields)
	case "/decisions":
		handleDecisions(ctx, out, sess, fields)
	case "/help":
		_, _ = fmt.Fprint(out, golemHelp)
		if len(sess.recipes) != 0 {
			_, _ = fmt.Fprintln(out, "recipe commands:")
			printRecipeEntries(out, sess.recipes)
		}
		if skills := sess.unshadowedWorkspaceSkills(); len(skills) != 0 {
			if sess.projectContext.trusted(sess.grants) {
				_, _ = fmt.Fprintln(out, "workspace skill commands:")
			} else {
				_, _ = fmt.Fprintln(out, "workspace skill commands (approve with /trust to enable):")
			}
			printSkillEntries(out, skills)
		}
	case "/recipes":
		handleRecipes(out, sess, fields)
	case "/context":
		handleContext(out, sess, fields)
	case "/clear":
		// Reset semantics (#341 D8, ADR 0003, ADR 0006 §1b): approval grants
		// drop, the workspace mutation generation advances, and mutating
		// Permission Modes (edit/auto) reset to ask unconditionally, before
		// the session branch — under --no-session a live approver can still
		// hold grants or an active mutating mode.
		sess.grants.clear()
		sess.generation.Advance()
		if sess.resetMutatingMode() {
			_, _ = fmt.Fprintln(out, "mode reset to ask")
		}
		sess.advisory = nil
		sess.recentFailures, sess.lastGoal, sess.reviewIntent, sess.reviewCriteria = nil, "", "", reviewCriteriaState{}
		if sess.session == nil {
			sess.changes.reset()
			sess.resetAuthorState()
			_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		} else if err := sess.session.clear(ctx); err != nil {
			_, _ = fmt.Fprintln(out, "clear failed: "+describeFailure(err).line("the session could not be cleared"))
		} else {
			sess.changes.reset()
			sess.resetAuthorState()
			sess.pressure = nil
			_, _ = fmt.Fprintln(out, "session cleared")
			// Conversation deletion deliberately does not cascade into agent
			// memory (separate storage concepts); say so to avoid surprise.
			if sess.records != nil {
				_, _ = fmt.Fprintln(out, "agent-memory records kept (see /records)")
			}
		}
	case "/new":
		// Session switch (#341 D8, ADR 0003, ADR 0006 §1b): grants never
		// outlive the session they were given in, the workspace mutation
		// generation advances, and mutating Permission Modes reset to ask.
		sess.grants.clear()
		sess.generation.Advance()
		if sess.resetMutatingMode() {
			_, _ = fmt.Fprintln(out, "mode reset to ask")
		}
		sess.advisory = nil
		sess.recentFailures, sess.lastGoal, sess.reviewIntent, sess.reviewCriteria = nil, "", "", reviewCriteriaState{}
		if sess.session == nil {
			sess.changes.reset()
			sess.resetAuthorState()
			_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		} else {
			candidate := *sess.session
			candidate.renew()
			if err := sess.renewCanary(); err != nil {
				_, _ = fmt.Fprintln(out, "new failed: "+describeFailure(err).line("a new session could not be started"))
			} else {
				*sess.session = candidate
				sess.changes.reset()
				sess.resetAuthorState()
				sess.pressure = nil
				_, _ = fmt.Fprintf(out, "session: %s (new)\n", sess.session.id)
			}
		}
	case "/sessions":
		if sess.session == nil {
			_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		} else if err := printSessions(ctx, out, sess.session); err != nil {
			_, _ = fmt.Fprintln(out, "sessions failed: "+describeFailure(err).line("the saved sessions could not be listed"))
		}
	case "/search-sessions":
		if sess.session == nil {
			_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		} else if q := strings.TrimSpace(strings.TrimPrefix(line, cmd)); q == "" {
			_, _ = fmt.Fprintln(out, "usage: /search-sessions <query>")
		} else if err := printSessionSearch(ctx, out, sess.session, q); err != nil {
			_, _ = fmt.Fprintln(out, "session search failed: "+describeFailure(err).line("the saved sessions could not be searched"))
		}
	case "/resume":
		if sess.session == nil {
			_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		} else if len(fields) != 2 {
			_, _ = fmt.Fprintln(out, "usage: /resume <session-id>")
		} else if id, err := resolveSessionID(sessionIDOpts{explicit: fields[1]}); err != nil {
			// Built from the id as typed, as startup's -session problem is:
			// an explicit id is refused only for its characters.
			_, _ = fmt.Fprintln(out, "resume failed: "+cappedQuotedField(fields[1])+" is not a valid session id; use a printed golem:, workspace:, or user: id, or a bare name using A-Z a-z 0-9 . _ -")
		} else if info, loaded, err := sess.resumeSession(ctx, id); err != nil {
			// A session that loaded but whose canary could not be renewed
			// was not resumed; the active session is unchanged either way.
			// That phase leads, so a recognized cause (a closed runtime)
			// cannot read as a failed load. A load failure is the view's
			// own sentence ("no saved session matches").
			line := describeFailure(err).line("the session could not be loaded")
			if loaded {
				line = phaseFailureText(err, "the session could not be resumed")
			}
			_, _ = fmt.Fprintln(out, "resume failed: "+line)
		} else {
			// resumeSession has already cleared the outgoing grants.
			if sess.resetMutatingMode() {
				_, _ = fmt.Fprintln(out, "mode reset to ask")
			}
			sess.pressure = nil
			sess.advisory = nil
			sess.recentFailures, sess.lastGoal, sess.reviewIntent, sess.reviewCriteria = nil, "", "", reviewCriteriaState{}
			sess.changes.reset()
			sess.syncAuthorsFromSession()
			_, _ = fmt.Fprintln(out, info.line())
		}
	case "/consult":
		handleConsult(ctx, out, sess, line)
	case "/model":
		handleModel(ctx, out, sess, fields)
	case "/mode":
		handleMode(ctx, out, sess, fields)
	case "/use":
		handleUse(ctx, out, sess, fields)
	case "/escalate":
		handleEscalate(ctx, out, sess, line)
	case "/review":
		handleReview(ctx, out, sess, line)
	case "/profile":
		handleProfileDisambiguation(out)
	case "/status":
		handleStatus(out, sess)
	case "/undo":
		if sess.journal == nil {
			_, _ = fmt.Fprintln(out, disabledHint(sess, "writes", "/allow-write", "-allow-write"))
			return "", false
		}
		n := 1
		switch {
		case len(fields) == 1:
		case len(fields) == 2:
			v, err := strconv.Atoi(fields[1])
			if err != nil || v < 1 {
				_, _ = fmt.Fprintln(out, "usage: /undo [n]")
				return "", false
			}
			n = v
		default:
			_, _ = fmt.Fprintln(out, "usage: /undo [n]")
			return "", false
		}
		if !sess.journal.acquired() {
			receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
			if err := sess.journal.ensureAcquired(ctx, receipt); err != nil {
				_, _ = fmt.Fprintln(out, "undo failed: "+describeFailure(err).line("the checkpoint store could not be opened"))
				return "", false
			}
		}
		sess.journal.undo(ctx, out, n)
		// The interrupted-undo and checkpoint-count notes read these counts;
		// recount even when the undo was interrupted, since that is when an
		// undoing group is most likely.
		sess.refreshCheckpoints(ctx)
	case "/rewind":
		handleRewind(ctx, out, sess, fields)
	case "/checkpoints":
		if len(fields) != 1 && (len(fields) != 2 || fields[1] != "list") {
			_, _ = fmt.Fprintln(out, "usage: /checkpoints [list]")
		} else if sess.journal != nil && sess.journal.acquired() {
			sess.journal.listCheckpoints(ctx, out)
		} else if sess.root != "" {
			listCheckpointsReadOnly(ctx, out, sess.env(), sess.root)
		} else {
			_, _ = fmt.Fprintln(out, disabledHint(sess, "writes", "/allow-write", "-allow-write"))
		}
	case "/changes":
		handleChanges(ctx, out, sess, fields)
	case "/jobs":
		handleJobs(ctx, out, sess, fields)
	case "/remember":
		handleRemember(ctx, out, sess, line)
	case "/forget":
		handleForget(ctx, out, sess, fields)
	case "/memories":
		handleMemories(ctx, out, sess, fields)
	case "/records":
		handleRecords(ctx, out, sess, fields)
	case "/tools":
		for _, t := range sess.tools {
			_, _ = fmt.Fprintf(out, "%s (%s)\n", t.Spec().Name, effectClassName(t.Effect().Class))
		}
		if sess.retrieveOmitted {
			_, _ = fmt.Fprintln(out, "retrieve omitted: no RAG index configured")
		}
		if sess.allowWrite {
			_, suspended := strictExposure(ctx, sess)
			_, _ = fmt.Fprintln(out, autoEditLine(sess, suspended))
		}
	case "/auto-edits":
		if !sess.allowWrite {
			_, _ = fmt.Fprintln(out, disabledHint(sess, "writes", "/allow-write", "-allow-write"))
			return "", false
		}
		sess.ensureGrants(out)
		switch {
		case len(fields) == 1:
			_, suspended := strictExposure(ctx, sess)
			_, _ = fmt.Fprintln(out, autoEditLine(sess, suspended))
		case len(fields) == 2 && fields[1] == "on":
			sess.grants.grant(grantScopeFiles, tools.WriteClassApprovalKey)
			_, suspended := strictExposure(ctx, sess)
			_, _ = fmt.Fprintln(out, autoEditLine(sess, suspended))
		case len(fields) == 2 && fields[1] == "off":
			sess.grants.revoke(grantScopeFiles, tools.WriteClassApprovalKey)
			_, suspended := strictExposure(ctx, sess)
			_, _ = fmt.Fprintln(out, autoEditLine(sess, suspended))
			if n := sess.grants.countScope(grantScopeFile); n > 0 {
				noun := "exact-file grants remain"
				if n == 1 {
					noun = "exact-file grant remains"
				}
				state := "active"
				if suspended {
					state = "held (suspended)"
				}
				_, _ = fmt.Fprintf(out, "note: %d %s %s; use /grants to inspect or revoke\n", n, noun, state)
			}
		default:
			_, _ = fmt.Fprintln(out, "usage: /auto-edits [on|off]")
		}
	case "/grants":
		sess.ensureGrants(out)
		switch {
		case len(fields) == 1:
			entries := sess.grants.list()
			_, _ = fmt.Fprintf(out, "session grants: %d\n", len(entries))
			exposure, suspended, reason := strictExposureView(ctx, sess)
			if exposure != "" {
				_, _ = fmt.Fprintln(out, exposure)
			}
			if sess.allowWrite {
				_, _ = fmt.Fprintln(out, autoEditLine(sess, suspended))
			}
			for _, e := range entries {
				if sess.strictApproval {
					_, _ = fmt.Fprintf(out, "  %s  %-11s  %s  %s\n", e.id, grantDisplayScope(e.scope), grantStrictState(e.scope, suspended, reason), e.label)
					continue
				}
				_, _ = fmt.Fprintf(out, "  %s  %-11s  %s\n", e.id, grantDisplayScope(e.scope), e.label)
			}
			if sess.destAdmission != nil {
				sess.destAdmission.render(out, styleFor(out, sess.noColor))
			}
		case len(fields) == 3 && fields[1] == "revoke":
			removed, ok := sess.grants.revokeByID(fields[2])
			if !ok {
				_, _ = fmt.Fprintln(out, "session grant not found")
				return "", false
			}
			_, _ = fmt.Fprintf(out, "revoked session grant %s (%s: %s)\n", removed.id, grantDisplayScope(removed.scope), removed.label)
			if note := modeApprovalNote(sess); note != "" {
				_, _ = fmt.Fprintln(out, note)
			}
		case len(fields) == 2 && fields[1] == "clear":
			sess.grants.clear()
			revokedDest := len(sess.sessionRemoteGrants) > 0
			sess.sessionRemoteGrants = nil
			sess.suppressTOFU()
			if sess.destAdmission != nil {
				sess.destAdmission.revoke()
				revokedDest = true
			}
			if revokedDest {
				_, _ = fmt.Fprintln(out, "session grants cleared (destination grants revoked)")
			} else {
				_, _ = fmt.Fprintln(out, "session grants cleared")
			}
			if note := modeApprovalNote(sess); note != "" {
				_, _ = fmt.Fprintln(out, note)
			}
		default:
			_, _ = fmt.Fprintln(out, "usage: /grants [revoke <id> | clear]")
		}
	case "/edit":
		// Capability is independent of the line editor: -no-editor selects
		// the scanner for input but leaves /edit available on a real TTY. A
		// piped script must never spawn an interactive editor.
		if sess.goalEditor == nil || !sess.goalEditor.Available() {
			_, _ = fmt.Fprintln(out, "/edit requires an interactive terminal")
			return "", false
		}
		seed := strings.TrimSpace(strings.TrimPrefix(line, cmd))
		// The editor owns the screen for its lifetime, and golem cannot repaint
		// what it does not draw. Notices are held and flushed afterwards rather
		// than painted over it.
		if sess.control != nil {
			sess.control.suspendNotices()
			defer sess.control.resumeNotices()
		}
		text, err := sess.goalEditor.Compose(ctx, seed)
		switch {
		case errors.Is(err, errEditTooLarge):
			_, _ = fmt.Fprintln(out, goalLimitWarning)
		case err != nil:
			_, _ = fmt.Fprintln(out, "edit failed: "+editFailureText(err))
		default:
			// Non-empty text is the forced goal; empty aborts to the prompt.
			return strings.TrimSpace(text), false
		}
	case "/allow-write":
		handleAllowWrite(ctx, out, sess, fields)
	case "/allow-exec":
		handleAllowExec(ctx, out, sess, fields)
	case "/git-context":
		handleGitContext(ctx, out, sess, fields)
	case "/structure":
		handleStructure(ctx, out, sess, fields)
	case "/compact":
		handleCompact(ctx, out, sess, fields)
	case "/think":
		handleThink(ctx, out, sess, fields)
	default:
		if r, ok := sess.recipes[strings.TrimPrefix(cmd, "/")]; ok {
			return invokeRecipe(out, sess, r, line, cmd), false
		}
		if invokeWorkspaceSkillSlash(ctx, out, sess, line, cmd) {
			return "", false
		}
		printUnknownCommand(out, sess, cmd)
	}
	return "", false
}

// refreshCheckpoints updates the in-memory checkpoint counts used by startup
// notes and /status so /status never queries SQLite.
func (s *replSession) refreshCheckpoints(ctx context.Context) {
	if s == nil || s.journal == nil || !s.journal.acquired() {
		return
	}
	sum, err := s.journal.store.countSummary(context.WithoutCancel(ctx))
	if err != nil {
		s.undoPending = -1
		s.checkpoints = checkpointSummary{state: checkpointSummaryUnavailable}
		return
	}
	s.undoPending = sum.undoing
	s.checkpoints = sum
}

// turnJournal returns the checkpoint journal that should wrap model turns, or
// nil when /rewind opened the store without mounting write tools so read-only
// chat turns are not armed or blocked by the write journal.
func (s *replSession) turnJournal() *checkpointJournal {
	if s == nil || s.journal == nil || s.rewindOnlyJournal {
		return nil
	}
	return s.journal
}

// ensureCheckpointJournal lazily acquires the workspace's exclusive checkpoint
// store and journal when a Trusted session confirms /rewind without having
// opened writes at startup. Any failure closes the store so the lease never
// leaks and retries remain possible; a successful open stores lateStore so
// closeLateMounts releases it on exit and /allow-write reuses it.
func (s *replSession) ensureCheckpointJournal(ctx context.Context, out io.Writer) error {
	if s.journal != nil {
		if s.journal.acquired() {
			return nil
		}
		receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
		if err := s.journal.ensureAcquired(ctx, receipt); err != nil {
			return err
		}
		s.refreshCheckpoints(ctx)
		return nil
	}
	store, err := openCheckpointStoreFn(ctx, s.env(), s.root)
	if err != nil {
		return err
	}
	fail := func(stepErr error) error {
		if cerr := store.Close(); cerr != nil {
			_, _ = fmt.Fprintln(out, "close checkpoint store: "+describeFailure(cerr).line("the store did not close cleanly"))
		}
		return stepErr
	}
	receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
	journal, err := buildCheckpointJournal(ctx, s.root, store, s.env(), receipt)
	if err != nil {
		return fail(err)
	}
	if err := journal.recoverStartup(ctx, receipt); err != nil {
		return fail(err)
	}
	s.journal = journal
	s.bindJournalCallbacks(journal)
	s.lateStore = store
	s.rewindOnlyJournal = !s.allowWrite && s.writeToolCount == 0
	s.refreshCheckpoints(ctx)
	return nil
}

// readRewindAnswer reads one interactive answer for /rewind. A consent-surface
// display failure records sess.consentNotShown and suppresses follow-up text;
// Ctrl-C, EOF, or read errors cancel without acquiring a writer lease.
func readRewindAnswer(ctx context.Context, sess *replSession, out io.Writer, prompt string) (answer string, answered bool, aborted bool) {
	qCtx, cancel := interruptContext(ctx, sess.interrupts)
	defer cancel()
	line, ok, err := sess.input.ReadAnswer(qCtx, prompt)
	if errors.Is(err, errConsentNotShown) {
		sess.consentNotShown = err
		return "", false, true
	}
	if err != nil || !ok {
		if errors.Is(err, errInterrupted) || errors.Is(err, context.Canceled) || !ok {
			_, _ = fmt.Fprintln(out)
		}
		return "", false, false
	}
	return strings.TrimSpace(line), true, false
}

func confirmYes(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

// handleRewind implements /rewind (#944): browse completed checkpoints
// read-only, acquire the exclusive checkpoint lease only on explicit
// confirmation, resume any interrupted undo first, revalidate the selected
// checkpoint IDs and ordering against the leased store, and restore them.
func handleRewind(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if sess.journal == nil && sess.profile != golemruntime.ProfileTrusted {
		_, _ = fmt.Fprintln(out, disabledHint(sess, "writes", "/allow-write", "-allow-write"))
		return
	}
	if len(fields) != 1 {
		_, _ = fmt.Fprintln(out, "usage: /rewind")
		return
	}
	if sess.journal == nil && sess.root == "" {
		_, _ = fmt.Fprintln(out, disabledHint(sess, "writes", "/allow-write", "-allow-write"))
		return
	}
	if sess.journal == nil && !sess.stdinTerminal {
		_, _ = fmt.Fprintln(out, "/rewind requires an interactive terminal; for scripted input, start with -allow-write")
		return
	}
	if sess.input == nil {
		_, _ = fmt.Fprintln(out, "/rewind requires an interactive terminal")
		return
	}

	var browse rewindBrowseResult
	if sess.journal != nil && sess.journal.acquired() {
		var err error
		browse, err = browseRewindFromStore(ctx, sess.journal.store, sess.journal.verifier)
		if err != nil {
			_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("the checkpoints could not be listed"))
			return
		}
	} else {
		var (
			status checkpointSnapshotStatus
			err    error
		)
		browse, status, err = browseRewindReadOnly(ctx, sess.env(), sess.root)
		switch status {
		case checkpointSnapshotMissing:
			_, _ = fmt.Fprintln(out, "no checkpoints")
			return
		case checkpointSnapshotOK:
			if err != nil {
				_, _ = fmt.Fprintln(out, "checkpoints unavailable")
				return
			}
		default:
			_, _ = fmt.Fprintln(out, "checkpoints unavailable")
			return
		}
	}

	if browse.openCount > 0 {
		_, _ = fmt.Fprintln(out, "an unrecovered checkpoint exists from an interrupted turn")
		answer, answered, aborted := readRewindAnswer(ctx, sess, out, "Recover interrupted turn now? [y/N] ")
		if aborted {
			return
		}
		if !answered || !confirmYes(answer) {
			_, _ = fmt.Fprintln(out, "rewind canceled")
			return
		}
		if sess.journal == nil || !sess.journal.acquired() {
			if err := sess.ensureCheckpointJournal(ctx, out); err != nil {
				_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("the checkpoint store could not be opened"))
				return
			}
		} else {
			receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
			err := sess.journal.recoverStartup(ctx, receipt)
			// Recount on failure too: a seal can land and still report one.
			sess.refreshCheckpoints(ctx)
			if err != nil {
				_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("checkpoint recovery could not finish"))
				return
			}
		}
		_, _ = fmt.Fprintln(out, "recovery finished; run /rewind again to select a checkpoint")
		return
	}

	if len(browse.undoingIDs) > 0 {
		_, _ = fmt.Fprintf(out, "an interrupted undo exists (%d checkpoint(s)); /rewind must resume it first\n", len(browse.undoingIDs))
		answer, answered, aborted := readRewindAnswer(ctx, sess, out, "Resume interrupted undo now? [y/N] ")
		if aborted {
			return
		}
		if !answered || !confirmYes(answer) {
			_, _ = fmt.Fprintln(out, "rewind canceled")
			return
		}
		if err := sess.ensureCheckpointJournal(ctx, out); err != nil {
			_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("the checkpoint store could not be opened"))
			return
		}
		sess.journal.rewindGroups(ctx, out, browse.undoingIDs, true)
		sess.refreshCheckpoints(ctx)
		return
	}

	if browse.unverifiable {
		_, _ = fmt.Fprintln(out, "receipt history unverifiable; cannot rewind")
		return
	}
	if len(browse.completed) == 0 {
		_, _ = fmt.Fprintln(out, "no checkpoints")
		return
	}

	for i, c := range browse.completed {
		fileCount := len(c.files)
		if fileCount == 0 {
			fileCount = c.fileRows
		}
		_, _ = fmt.Fprintf(out, "%3d  #%d  %s  %s  %s  %s %s\n",
			i+1, c.id, c.createdAt.Local().Format("2006-01-02 15:04:05"),
			plural(fileCount, "file", "files"), formatCheckpointBytes(c.bytes), c.goal, c.label)
		if len(c.files) > 0 {
			_, _ = fmt.Fprintf(out, "     files: %s\n", formatRewindPaths(c.files))
		}
	}

	pickPrompt := fmt.Sprintf("Rewind to before which checkpoint? [1-%d, or Enter to cancel] ", len(browse.completed))
	pickAnswer, answered, aborted := readRewindAnswer(ctx, sess, out, pickPrompt)
	if aborted {
		return
	}
	if !answered || pickAnswer == "" || strings.EqualFold(pickAnswer, "q") || strings.EqualFold(pickAnswer, "quit") {
		_, _ = fmt.Fprintln(out, "rewind canceled")
		return
	}
	pick, err := strconv.Atoi(pickAnswer)
	if err != nil || pick < 1 || pick > len(browse.completed) {
		_, _ = fmt.Fprintln(out, "invalid selection; rewind canceled")
		return
	}

	chosen := browse.completed[:pick]
	distinctFiles := make(map[string]struct{})
	for _, c := range chosen {
		for _, p := range c.files {
			distinctFiles[p] = struct{}{}
		}
	}
	confirmPrompt := fmt.Sprintf("Revert %s (%s, back through checkpoint #%d)? [y/N] ",
		plural(pick, "checkpoint", "checkpoints"),
		plural(len(distinctFiles), "file", "files"),
		chosen[pick-1].id)
	confirmAnswer, answered, aborted := readRewindAnswer(ctx, sess, out, confirmPrompt)
	if aborted {
		return
	}
	if !answered || !confirmYes(confirmAnswer) {
		_, _ = fmt.Fprintln(out, "rewind canceled")
		return
	}

	if err := sess.ensureCheckpointJournal(ctx, out); err != nil {
		_, _ = fmt.Fprintln(out, "rewind failed: "+describeFailure(err).line("the checkpoint store could not be opened"))
		return
	}
	wantIDs := make([]int64, pick)
	for i, c := range chosen {
		wantIDs[i] = c.id
	}
	sess.journal.rewindGroups(ctx, out, wantIDs, false)
	sess.refreshCheckpoints(ctx)
}

// handleJobs implements /jobs (#346): pull-based visibility over the session's
// background jobs plus a user-direct stop. The stop is user-initiated, so it
// never routes through the model-call approver; a failed stop names the
// handle typed, never the manager's text (#917). Context expiry mirrors the model
// path (stop_command): the kill is already issued, so it reports the stop as
// requested rather than printing a raw context error.
func handleJobs(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if sess.bgManager == nil {
		_, _ = fmt.Fprintln(out, disabledHint(sess, "exec", "/allow-exec", "-allow-exec"))
		return
	}
	switch {
	case len(fields) == 1:
		jobs := sess.bgManager.List()
		if len(jobs) == 0 {
			_, _ = fmt.Fprintln(out, "no background jobs")
			return
		}
		for _, st := range jobs {
			_, _ = fmt.Fprintln(out, renderJobLine(st))
		}
	case len(fields) == 3 && fields[1] == "stop":
		// Bound the reap wait to 10s, matching the model path's tool-call
		// timeout (bgToolTimeout); expiry lands in the still-reaping branch
		// below, so the prompt is never blocked indefinitely.
		stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		st, err := sess.bgManager.Stop(stopCtx, fields[2])
		renderJobStopResult(out, fields[2], st, err)
	default:
		_, _ = fmt.Fprintln(out, "usage: /jobs [stop <handle>]")
	}
}

// renderJobStopResult reports /jobs stop for the handle the user typed. A
// failure names that handle, quoted once, never the manager's text.
func renderJobStopResult(out io.Writer, handle string, st tools.JobStatus, err error) {
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// Early return by contract: the kill is already issued; the manager
			// finishes reaping on its own.
			_, _ = fmt.Fprintf(out, "stop requested for %s; still reaping\n", st.Handle)
			return
		}
		_, _ = fmt.Fprintln(out, "stop failed: "+describeFailure(err).line("job "+cappedQuotedField(handle)+" could not be stopped; /jobs lists the handles"))
		return
	}
	switch {
	case st.State == "killed":
		_, _ = fmt.Fprintf(out, "stopped %s (killed)\n", st.Handle)
	case st.ExitKnown:
		_, _ = fmt.Fprintf(out, "already finished: %s (exit %d)\n", st.Handle, st.ExitCode)
	default:
		_, _ = fmt.Fprintf(out, "already finished: %s (%s)\n", st.Handle, st.State)
	}
	for _, line := range jobNoteLines(st.Notes) {
		_, _ = fmt.Fprintf(out, "  %s\n", line)
	}
}

// renderJobLine renders one /jobs listing entry: a line with the handle, state
// (with exit code when known), pid, then argv through the dedicated
// control-safe renderer, followed by one indented, labeled, and screened line
// per backend note line (#576, #871).
func renderJobLine(st tools.JobStatus) string {
	state := st.State
	if st.ExitKnown {
		state = fmt.Sprintf("%s exit=%d", st.State, st.ExitCode)
	}
	line := fmt.Sprintf("%s  %s  pid=%d  %s", st.Handle, state, st.PID, renderJobArgv(st.Argv))
	for _, n := range jobNoteLines(st.Notes) {
		line += "\n  " + n
	}
	return line
}

// jobNoteLines splits multi-line backend cleanup notes (such as heldGitProcess
// and seatbeltProcess post-run git-check notes joined with "\n") and formats
// each non-empty line through sandboxNoticeLine so every line carries its own
// "note: " prefix, control-character escaping, and credential screening.
func jobNoteLines(notes []string) []string {
	var out []string
	for _, entry := range notes {
		for _, line := range strings.Split(entry, "\n") {
			if line == "" {
				continue
			}
			out = append(out, sandboxNoticeLine(line))
		}
	}
	return out
}

// jobArgvDisplayCap bounds the rendered argv to one terminal-friendly line.
const jobArgvDisplayCap = 60

// renderJobArgv renders a job's argv as ONE control-safe display line. Every
// non-graphic rune — C0 controls including newline/CR, DEL, the C1 range
// including U+009B (CSI), and the bidi format controls U+202A-202E and
// U+2066-2069 (category Cf, non-graphic) — renders as its escaped form via
// strconv.QuoteToGraphic, and the result is rune-safely truncated to
// jobArgvDisplayCap runes plus an ellipsis (escape-then-truncate, so a cut can
// only ever land between graphic runes). It deliberately differs from
// sanitizeApprovalPreview, which keeps newlines: approval previews are
// multi-line by design, a listing line never is. Presentation only.
func renderJobArgv(argv []string) string {
	joined := strings.Join(argv, " ")
	var b strings.Builder
	for _, r := range joined {
		if unicode.IsGraphic(r) {
			b.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteToGraphic(string(r))
		b.WriteString(quoted[1 : len(quoted)-1])
	}
	line := b.String()
	runes := []rune(line)
	if len(runes) > jobArgvDisplayCap {
		return string(runes[:jobArgvDisplayCap]) + "..."
	}
	return line
}

// disabledHint is the "capability not mounted" message for /undo, /checkpoints,
// /auto-edits and /jobs. Only a Trusted session can mount the capability
// in-session with the matching /allow-* command; every other profile refuses
// that command (refuseLateMountOutsideTrusted), so they get a restart hint
// instead. Like that refusal it fails closed: anything but Trusted restarts (#387).
func disabledHint(sess *replSession, what, command, flag string) string {
	if sess.profile == golemruntime.ProfileTrusted {
		return fmt.Sprintf("%s disabled; run %s or start with %s", what, command, flag)
	}
	return fmt.Sprintf("%s disabled in profile %s: restart with -runtime-profile trusted %s", what, sess.profile, flag)
}

// autoEditState reports the write-class grant as a toggle state. The "a"
// answer on a write/edit prompt and /auto-edits on set the same grant, so
// this is the single source of truth for both.
func autoEditState(sess *replSession) string {
	if sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		return "on"
	}
	return "off"
}

// autoEditLine renders autoEditState for output. Under -strict-approval an
// "on" grant that the conversation's exposure suspends says so (#584): the
// toggle must never lie.
//
// The toggle covers the session grant only. While mode edit or auto approves
// edits without one, an "off" line says so and names the way to stop it.
func autoEditLine(sess *replSession, suspended bool) string {
	state := autoEditState(sess)
	var notes []string
	if state == "off" {
		if note := modeApprovalNote(sess); note != "" {
			notes = append(notes, note)
		}
	}
	if suspended && (state == "on" || len(notes) > 0) {
		notes = append(notes, "suspended: this conversation is exposed")
	}
	if len(notes) > 0 {
		state += " (" + strings.Join(notes, "; ") + ")"
	}
	return "auto-edits: " + state
}

// modeApprovalNote says that the Permission Mode is approving calls without a
// session grant, or "" when it is not. /auto-edits and /grants clear end only
// grants, so both print it: neither may read as "you will be asked again".
func modeApprovalNote(sess *replSession) string {
	if m := sess.effectiveMode(); m.isMutating() {
		return "mode " + string(m) + " still auto-approves; /mode ask stops it"
	}
	return ""
}

// strictExposure is the -strict-approval view of the active conversation
// (#584): the /grants exposure line and whether reusable approvals are
// suspended in it.
func strictExposure(ctx context.Context, sess *replSession) (line string, suspended bool) {
	line, suspended, _ = strictExposureView(ctx, sess)
	return line, suspended
}

// strictExposureView is the single-read -strict-approval view for /grants
// (#584, #412): the top-level exposure line, whether tool grants are
// suspended, and the bounded control-safe suspension reason for each suspended
// grant row. Strict off returns "", false, ""; without a session each turn
// starts clean. Neither reads the record. An unreadable record shows as
// unknown, never as its error, and counts as suspended; a turn whose thread
// fails to load aborts anyway.
func strictExposureView(ctx context.Context, sess *replSession) (line string, suspended bool, reason string) {
	switch {
	case !sess.strictApproval:
		return "", false, ""
	case sess.session == nil:
		return "exposure: clean (--no-session: each turn starts fresh)", false, ""
	}
	exp, err := sess.runtime.ThreadExposure(ctx, sess.session.id)
	switch {
	case err != nil:
		return "exposure: unknown (could not read the record)", true, "unknown: could not read the record"
	case !exp.Exposed():
		if sess.interceptorsOn {
			return "exposure: clean (strong workspace detector hits are tracked; command output counts when Seatbelt or bwrap allows network)", false, ""
		}
		return "exposure: clean (command output counts only when Seatbelt or bwrap allows network)", false, ""
	}
	kind, label := exposureSource(exp)
	line = "exposure: " + kind
	reason = kind
	if label != "" {
		line += " (" + label + ")"
		reason = kind + ": " + label
	}
	return line, true, reason
}

const golemHelp = `commands:
  /help          show this help
  /status        show destinations, guards, permissions and the model chain
  /recipes [reload]
                 list recipe commands or reload the user command directory
  /tools         list registered tools and their effect class
  /model [set <role|name>]
                 show the selected model chain, ceiling, thinking, and last routed model; set switches the model for the rest of this process
  /mode [plan|ask|edit|auto]
                 show or switch the session Permission Mode (plan=read-only, ask=prompt per action, edit=auto-approve workspace edits, auto=auto-approve edits and commands)
  /use [<profile-id> | --default <profile-id>]
                 list Model Profiles, switch the current session's Model Profile, or switch and persist it as the default
  /escalate [profile-id] [prompt...]
                 run one tool-capable turn against an escalation Model Profile (or golem.escalation_profile) with a bounded handoff and return to the primary profile
  /review [--with <consultant>] [--no-self-review] [target]
                 run an isolated read-only structured code review (zero prior history; optional --with consultant comparison by location) and stage the result for the next goal
  /consult <name> <prompt>
                 ask a configured external consultant; the admitted answer is shown and staged as fenced advice for the next goal only
  /consult drop  discard staged advice without clearing history or grants
  /context       inspect the last assembled request
  /compact       compact the active session's history
  /clear         delete the active session's history
  /new           start a new session (keeps history of the old one)
  /sessions      list saved sessions
  /search-sessions <query>
                 search saved sessions
  /resume <id>   switch to a saved session
  /edit [seed]   compose a goal in $VISUAL/$EDITOR (quoting unsupported)
  /undo [n]      revert the last n completed turns' writes (when writes are enabled)
  /rewind        interactively pick a checkpoint to revert to (Trusted profile)
  /checkpoints   list turn checkpoints, newest first (read-only)
                 receipts verified: authentic receipts, not live files; unconfirmed: missing applied evidence;
                 unsigned: undo unavailable; invalid receipts: invalid evidence or metadata
  /changes       list session-changed files grouped by approval mode, plus unverified file-grant and blanket-approved changes
  /jobs [stop <handle>]
                 list background jobs, or stop one (when exec is enabled)
  /auto-edits [on|off]
                 show or set session auto-approval for write/edit tools
  /trust [sha256:<digest>]
                 inspect project documents or approve their exact snapshot
  /destinations [revoke <id> | clear]
                 list, revoke, or clear remembered remote model destinations
  /decisions [on|off|export]
                 show, toggle, or export the opt-in signed decision ledger as PR-ready Markdown
  /grants [revoke <id> | clear]
                 list active session approval grants with IDs and scopes, revoke one by ID, or clear them all (clear also suppresses remembered destinations for this session)
  /allow-write   enable the approval-gated write_file/edit_file tools for the rest of this session (Trusted profile only)
  /allow-exec    enable the approval-gated command tools for the rest of this session (Trusted profile only)
  /git-context refresh
                 re-capture the repository snapshot (branch, status, recent commits) in the system prompt
  /structure [base]
                 show touched Go packages and import changes against base (default HEAD) and check optional .golem-structure.json rules
  /think [off|on|low|medium|high|default]
                 show or set reasoning control for the rest of this process
  /remember [--global] <text>
                 save a memory (workspace scope unless --global)
  /forget <id>   delete a saved memory
  /memories [--promote <id> | --localize <id>]
                 list saved memories, or change a memory's scope
  /records [--forget <id> | --promote <id> <semantic|episodic>]
                 list agent-memory records, forget one, or promote one (with -agent-memory)
  /exit, /quit   leave golem
any other line is sent to the agent as a goal.
inline mentions in REPL prompts: @file:<path>, @diff, @staged, @pr:<num>.
approval prompts offering "a", "f", or "s" grant for the rest of this session;
the prompt names the scope: s/a=exact command (invalidated by golem writes),
p=bounded session prefix (interactive TTY run_command only, e.g.
workspace-local go test; survives golem writes), f=this exact file (interactive
TTY write_file/edit_file only), and a=all edits this session enables
auto-approval for every write/edit (same as /auto-edits on).
`

func printSessions(ctx context.Context, out io.Writer, s *session) error {
	summaries, err := s.store.List(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "sessions:")
	if len(summaries) == 0 {
		_, _ = fmt.Fprintln(out, "  (none)")
		return nil
	}
	for _, sum := range summaries {
		title := strings.TrimSpace(sum.Title)
		if title == "" {
			title = "(untitled)"
		}
		_, _ = fmt.Fprintf(out, "  %s  %s  updated %s  %s\n",
			sum.ID,
			plural(sum.MessageCount, "message", "messages"),
			sum.UpdatedAt.Format("2006-01-02 15:04"),
			title,
		)
	}
	return nil
}

func printSessionSearch(ctx context.Context, out io.Writer, s *session, query string) error {
	results, err := s.store.Search(ctx, query, conversation.SearchOptions{Limit: 10})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "session search:")
	if len(results) == 0 {
		_, _ = fmt.Fprintln(out, "  (no matches)")
		return nil
	}
	for _, res := range results {
		title := strings.TrimSpace(res.Title)
		if title == "" {
			title = "(untitled)"
		}
		snippet := strings.TrimSpace(strings.ReplaceAll(res.Snippet, "\n", " "))
		if snippet == "" {
			snippet = title
		}
		_, _ = fmt.Fprintf(out, "  %s  updated %s  %s\n    %s\n",
			res.ID,
			res.UpdatedAt.Format("2006-01-02 15:04"),
			title,
			snippet,
		)
	}
	return nil
}
