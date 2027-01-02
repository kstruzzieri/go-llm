package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
)

// systemInputs are the CLI-owned prompt composition inputs (#372): every
// value main.go uses at startup, held so a mid-session mount recomposes with
// exactly one input changed. replSession keeps the invariant
// baseSystem == composeSystem(sysInputs) at all times; a mount MUST derive
// its inputs from the live session (next := sess.sysInputs; next.allowWrite
// = true), never from a fresh struct carrying only the changed flag. The Git
// snapshot (#354) is the gitContext fragment; /git-context refresh recomposes
// through the same mount path with the tool list unchanged. There is no
// fragment registry in golem.Runtime by design — composition is a CLI concern
// and this is its one path.
type systemInputs struct {
	canary string
	// headless is non-nil only for a -allow-tool one-shot (#352): the prompt
	// is built from the exact mounted set. No command recomposes it (no REPL
	// there); a snapshot-key rotation after the goal only swaps the key.
	headless       *golemruntime.HeadlessToolCaps
	allowWrite     bool
	allowExec      bool
	delegate       bool
	dispatch       bool
	memory         bool
	projectContext string // raw fenced project-context block; "" when none
	gitContext     string // raw fenced Git snapshot block (#354); "" when none
	// snapshotKey is the key projectContext and gitContext are framed under;
	// "" when neither is set. composeSystem never reads it: each Run gets it
	// as its system key (systemKeys) and may rotate it (adoptSnapshotKey).
	snapshotKey string
	agentMemory bool
	sessionUp   bool
}

// composeSystem is the one composition path. Order and separators are the
// startup sequence byte-for-byte; the delegate fragment's write-awareness is
// derived the way startup's buildWrite was (flag OR a headless write cap).
func composeSystem(in systemInputs) string {
	var system string
	headlessWrite := in.headless != nil && (in.headless.WriteFile || in.headless.EditFile)
	if in.headless != nil {
		system = golemruntime.SystemPromptHeadless(*in.headless)
	} else {
		system = buildSystemPrompt(in.allowWrite, in.allowExec)
	}
	system += delegateSystemFragment(in.delegate, in.allowWrite || headlessWrite)
	system += dispatchSystemFragment(in.dispatch)
	system += memorySystemFragment(in.memory)
	injected := injectedContext(in)
	agentMemory := agentMemorySystemFragment(in.agentMemory, in.sessionUp)
	if injected != "" && agentMemory != "" {
		agentMemory = "\n\n" + strings.TrimPrefix(agentMemory, " ")
	}
	system += injected + agentMemory
	if in.canary != "" {
		system += "\n\n" + in.canary
	}
	return system
}

// systemKeys is the snapshot key as agent.Request.SystemKeys, nil when the
// prompt frames no snapshot.
func (in systemInputs) systemKeys() []string {
	if in.snapshotKey == "" {
		return nil
	}
	return []string{in.snapshotKey}
}

// injectedContext is the untrusted-data suffix every model-facing prompt
// carries (#354 D10): project context, then Git context, each behind the
// blank-line separator startup always used; "" when both are absent. It owns
// order and separators only — loading and the shared 16 KiB budget belong to
// the callers that produce the two blocks.
func injectedContext(in systemInputs) string {
	var s string
	if in.projectContext != "" {
		s += "\n\n" + in.projectContext
	}
	if in.gitContext != "" {
		s += "\n\n" + in.gitContext
	}
	return s
}

// mount installs add at index at of the tool list together with the system
// recomposed from in, in ONE runtime replacement. On error the session is
// untouched: the candidate list is built on a clone, and fields are assigned
// only after Replace succeeds.
func (s *replSession) mount(at int, add []agent.Tool, in systemInputs) error {
	cand := slices.Insert(slices.Clone(s.tools), at, add...)
	system := composeSystem(in)
	if err := s.runtime.Replace(system, cand[s.readToolCount:]); err != nil {
		return err
	}
	s.tools, s.sysInputs, s.baseSystem = cand, in, system
	return nil
}

// Seams for the mount paths: tests count constructions through them to prove
// a refused mount opens nothing (#387), inject a verifier the slot must refuse
// or a startup policy failure (#576), and a slot refusal after the writes
// publish. Production never reassigns them.
var (
	buildExecMountFn      = buildExecMount
	openCheckpointStoreFn = openCheckpointStore
	buildVerifierFn       = buildVerifier
	setVerifierFn         = (*agenttools.VerifierSlot).Set
	disableVerifierFn     = (*agenttools.VerifierSlot).Disable
)

// refuseLateMountOutsideTrusted prints the restart guidance and reports true
// when the session profile is anything but Trusted. It fails closed (Inspect,
// the zero value, and the unconstructible Preview all refuse) and is the first
// check of both handlers, so a refused mount opens no store, key or manager.
func refuseLateMountOutsideTrusted(out io.Writer, sess *replSession, command, flag string) bool {
	if sess.profile == golemruntime.ProfileTrusted {
		return false
	}
	_, _ = fmt.Fprintf(out, "%s is unavailable in profile %s: restart with -runtime-profile trusted %s\n", command, sess.profile, flag)
	return true
}

// handleAllowWrite implements /allow-write (#372): the startup -allow-write
// sequence (store, journal, recovery, then the verifier) applied to the
// live session, atomically with the recomposed system prompt. Recovery runs
// before the mount exactly as at startup and is idempotent, so a retry after
// a failed replacement is safe. The verifier is built under the session's
// sandbox policy and checked against the slot BEFORE the mount (#576): a
// policy that cannot be honored, or a command the slot refuses, publishes
// neither the writes nor the verifier. Every failure path closes the store,
// so the workspace lease is never leaked. Mounting never grants approval: the
// first write prompts exactly as it would after the flag.
func handleAllowWrite(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if refuseLateMountOutsideTrusted(out, sess, "/allow-write", "-allow-write") {
		return
	}
	if len(fields) != 1 {
		_, _ = fmt.Fprintln(out, "usage: /allow-write")
		return
	}
	if sess.allowWrite {
		// ADR 0003: a live /allow-write transition on a session whose write
		// tools were mounted with a lazy checkpoint journal acquires the
		// exclusive checkpoint lease eagerly and fails closed if contended.
		if sess.journal != nil && !sess.journal.acquired() {
			if !sess.stdinTerminal {
				_, _ = fmt.Fprintln(out, "/allow-write requires an interactive terminal; for scripted input, start with -allow-write")
				return
			}
			if ferr := sess.journal.fatalErr(); ferr != nil {
				_, _ = fmt.Fprintln(out, "writes not enabled: "+phaseFailureText(ferr, "the checkpoint journal stopped after an earlier failure")+
					"; fix the cause, then restart golem to enable writes")
				return
			}
			receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
			if err := sess.journal.ensureAcquired(ctx, receipt); err != nil {
				_, _ = fmt.Fprintln(out, "writes not enabled: "+describeFailure(err).line("the checkpoint store could not be opened"))
				return
			}
			sess.refreshCheckpoints(ctx)
			_, _ = fmt.Fprintln(out, "writes enabled (checkpoint lease acquired; /auto-edits, /undo, /checkpoints available)")
			notePlanWithholdsWrites(out, sess)
			if sess.undoPending > 0 {
				_, _ = fmt.Fprintf(out, "an interrupted undo exists (%d checkpoint(s)); /undo resumes it\n", sess.undoPending)
			} else if sess.undoPending < 0 {
				_, _ = fmt.Fprintln(out, "an interrupted undo may exist; /undo resumes it")
			}
			return
		}
		_, _ = fmt.Fprintln(out, "writes already enabled")
		notePlanWithholdsWrites(out, sess)
		return
	}
	mountWriteTools(ctx, out, sess)
}

// notePlanWithholdsWrites follows a "writes enabled" line in mode plan, whose
// turns stay read-only whatever is mounted.
func notePlanWithholdsWrites(out io.Writer, sess *replSession) {
	if sess.effectiveMode() == modePlan {
		_, _ = fmt.Fprintln(out, "mode plan still withholds them; /mode ask to use them")
	}
}

// mountWriteTools mounts write_file/edit_file, acquires the exclusive
// checkpoint lease eagerly, runs startup recovery, and arms the post-write
// verifier atomically. Shared by /allow-write and /mode edit|auto.
func mountWriteTools(ctx context.Context, out io.Writer, sess *replSession) bool {
	if !sess.stdinTerminal {
		_, _ = fmt.Fprintln(out, "/allow-write requires an interactive terminal; for scripted input, start with -allow-write")
		return false
	}
	// fail prints what failed (#917): golem's words for the step, then the
	// failure view, or the step's fallback. It releases the store when one was
	// opened; a close failure is its own line, never dropped: the startup twin
	// joins it into run's error, and a damaged store must be visible here too.
	fail := func(step turnLine, err error, store *checkpointStore) {
		_, _ = fmt.Fprintln(out, "writes not enabled: "+step.failureText(err))
		if store != nil {
			if cerr := store.Close(); cerr != nil {
				_, _ = fmt.Fprintln(out, "close checkpoint store: "+describeFailure(cerr).line("the store did not close cleanly"))
			}
		}
	}
	// D6 parity: -allow-write fails closed on ANY checkpoint lifecycle
	// failure; here that means nothing mounts and the session is unchanged.
	// If /rewind already acquired the workspace checkpoint journal in this
	// session, reuse it rather than colliding with our own exclusive flock.
	receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
	var (
		store      *checkpointStore
		ownedStore *checkpointStore
		journal    *checkpointJournal
		writeTools []agent.Tool
		recovered  bool
		err        error
	)
	if sess.journal != nil {
		// A latched journal refuses every turn until golem restarts. Mounting
		// writes on one a failed /rewind left behind would block the read-only
		// chat that still works, with no way back: this command is one-way.
		if ferr := sess.journal.fatalErr(); ferr != nil {
			_, _ = fmt.Fprintln(out, "writes not enabled: "+phaseFailureText(ferr, "the checkpoint journal stopped after an earlier failure")+
				"; fix the cause, then restart golem to enable writes")
			return false
		}
		if !sess.journal.acquired() {
			if err := sess.journal.ensureAcquired(ctx, receipt); err != nil {
				fail(turnLine{"", "the checkpoint store could not be opened"}, err, nil)
				return false
			}
			recovered = true
		}
		journal = sess.journal
		store = journal.currentStore()
		if store == nil {
			fail(turnLine{"", "the checkpoint store could not be opened"}, errors.New("golem: checkpoint store closed"), nil)
			return false
		}
		writeTools = agenttools.NewMutatingToolsWithGeneration(journal.ws, journal, sess.generation)
	} else {
		store, err = openCheckpointStoreFn(ctx, sess.env(), sess.root)
		if err != nil {
			fail(turnLine{"", "the checkpoint store could not be opened"}, err, nil)
			return false
		}
		ownedStore = store
		writeTools, journal, err = buildWriteToolsWithGeneration(sess.root, store, sess.env(), receipt, sess.generation)
		if err != nil {
			fail(turnLine{"", "the write tools could not be built"}, err, ownedStore)
			return false
		}
	}
	// Recovery is durable and one-shot (each interrupted turn is sealed into
	// a checkpoint as it is recovered) and reports each result NOW: a later
	// failure must not hide work a retry can never rediscover.
	if !recovered {
		if err := journal.recoverStartup(ctx, receipt); err != nil {
			fail(turnLine{"", "checkpoint recovery could not finish"}, err, ownedStore)
			return false
		}
	}
	sum, err := store.countSummary(ctx)
	if err != nil {
		fail(turnLine{"checkpoint state: ", "it could not be read"}, err, ownedStore)
		return false
	}
	// #347: .golem.json is read only once writes are enabled, as at startup.
	// A repository mistake is a notice; a policy failure, or a command the
	// slot would refuse, fails the mount here, before anything publishes.
	// reason is the slot's disabled reason; vline is the notice's line, the
	// headline startup shows for it.
	verifier, notice, err := buildVerifierFn(sess.root, sess.sandbox, sess.screenBudget)
	reason, vline := notice.text, partsText(notice.problem.headline)
	if err != nil {
		fail(turnLine{"verifier: ", "the post-write verifier could not be set up"}, err, ownedStore)
		return false
	}
	if err := sess.verifier.Accepts(verifier); err != nil {
		fail(turnLine{"verifier: ", "the verify command does not match the session root or sandbox policy"}, err, ownedStore)
		return false
	}
	// Derived from the LIVE inputs: a fresh struct would erase the other
	// capability and every other fragment.
	next := sess.sysInputs
	next.allowWrite = true
	if err := sess.mount(sess.mountAt, writeTools, next); err != nil {
		fail(turnLine{"runtime: ", "the write tools could not be installed"}, err, ownedStore)
		return false
	}
	sess.writeToolCount = len(writeTools)
	if ownedStore != nil {
		sess.journal, sess.lateStore = journal, ownedStore
	}
	sess.bindJournalCallbacks(sess.journal)
	sess.rewindOnlyJournal = false
	sess.allowWrite = true
	// The command lands in the slot the REPL orchestrator was built with.
	// Accepts above means Set should not refuse it now; if it ever does, the
	// writes are already published, so the slot is disabled visibly rather
	// than left looking absent.
	sess.verifier.SetGeneration(sess.generation)
	if reason == "" {
		if err := setVerifierFn(sess.verifier, verifier); err != nil {
			reason, vline = "verification disabled: "+err.Error(), "write access is on; post-write verification is off for this session"
		}
	}
	if reason != "" {
		disableVerifierFn(sess.verifier, reason)
	}
	_, _ = fmt.Fprintln(out, "writes enabled (approval per change; /auto-edits, /undo, /checkpoints available)")
	if sess.notice != nil {
		ep := sess.runtime.EffectivePermissions()
		sess.notice(commandsLine(ep, sess.stdinTerminal, sess.noticeStyle))
		sess.notice(renderPermissionsWithMCP(ep, sess.mcpPermissions))
	}
	sess.undoPending = sum.undoing
	sess.checkpoints = sum
	if sum.undoing > 0 {
		_, _ = fmt.Fprintf(out, "an interrupted undo exists (%d checkpoint(s)); /undo resumes it\n", sum.undoing)
	}
	if reason != "" {
		_, _ = fmt.Fprintln(out, vline)
	}
	if sess.scratch {
		// D9: the exec set was frozen at startup without a promotion journal;
		// rebuilding it would re-key scratch approvals and orphan captured
		// outcomes, so promotion stays as it was.
		_, _ = fmt.Fprintln(out, "scratch: promote_artifact stays unavailable (bound at startup; restart with -allow-exec -scratch -allow-write)")
	}
	return true
}

// disarmLateExec stops the late manager's REPL-context binding. main.go's
// interactive branch defers it AFTER cancelREPL, so on the normal exit path
// it runs BEFORE the context is canceled and the late manager is then shut
// down synchronously by closeLateMounts in its ordered LIFO slot, exactly
// as the startup manager's deferred stopAfter arranges. When cancelREPL was
// invoked directly (an idle Ctrl-C quit) the binding has already fired and
// this is a no-op. Nil-safe and idempotent.
func (s *replSession) disarmLateExec() {
	if s == nil || s.lateStop == nil {
		return
	}
	s.lateStop()
	s.lateStop = nil
}

// closeLateMounts releases exactly what /allow-write and /allow-exec opened
// after startup: the late manager and the late checkpoint store. On the
// normal exit path disarmLateExec has already run, so the shutdown here is
// the one that stops the jobs; if the binding fired first (an idle Ctrl-C
// quit, or a caller that never disarmed), Shutdown's sync.Once simply joins
// it. Startup-owned resources keep main.go's own defers and are never
// touched here. Safe to call more than once.
func (s *replSession) closeLateMounts() error {
	s.disarmLateExec()
	if s.lateManager != nil {
		s.lateManager.Shutdown()
		s.lateManager = nil
	}
	var errs []error
	if s.lateDecisions != nil {
		d := s.lateDecisions
		s.lateDecisions = nil
		errs = append(errs, d.Close())
	}
	if s.lateStore != nil {
		store := s.lateStore
		s.lateStore = nil
		errs = append(errs, store.Close())
	}
	return errors.Join(errs...)
}

// handleAllowExec implements /allow-exec (#372): the startup -allow-exec set
// (foreground run_command plus the #346 background tools over one manager)
// mounted live, atomically with the recomposed system prompt. Scratch is
// startup-only (-scratch requires -allow-exec), so the set is always the
// scratch-less legacy one, built with the session's credential screen budget.
// A rejected replacement shuts the unpublished
// manager down and leaves the session unchanged.
func handleAllowExec(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if refuseLateMountOutsideTrusted(out, sess, "/allow-exec", "-allow-exec") {
		return
	}
	if len(fields) != 1 {
		_, _ = fmt.Fprintln(out, "usage: /allow-exec")
		return
	}
	if sess.allowExec {
		_, _ = fmt.Fprintln(out, "exec already enabled")
		return
	}
	mountExecTools(ctx, out, sess)
}

// mountExecTools mounts foreground and background command tools atomically.
// Shared by /allow-exec and /mode auto.
func mountExecTools(ctx context.Context, out io.Writer, sess *replSession) bool {
	if !sess.stdinTerminal {
		_, _ = fmt.Fprintln(out, "/allow-exec requires an interactive terminal; for scripted input, start with -allow-exec")
		return false
	}
	// The session's frozen policy, the one startup used (#576).
	manager, execTools, err := buildExecMountFn(sess.root, sess.sandbox, agenttools.ExecToolsOptions{
		CredentialScreenBudget: sess.screenBudget,
		Generation:             sess.generation,
	})
	if err != nil {
		_, _ = fmt.Fprintln(out, "exec not enabled: "+describeFailure(err).line("the command tools could not be built"))
		return false
	}
	// Derived from the LIVE inputs, inserted after any mounted write tools so
	// either enable order ends in the startup order.
	next := sess.sysInputs
	next.allowExec = true
	if err := sess.mount(sess.mountAt+sess.writeToolCount, execTools, next); err != nil {
		manager.Shutdown()
		_, _ = fmt.Fprintln(out, "exec not enabled: runtime: "+describeFailure(err).line("the command tools could not be installed"))
		return false
	}
	sess.bgManager, sess.lateManager, sess.allowExec = manager, manager, true
	// #346 host-lifetime parity: ctx is replCtx in production, so an idle
	// Ctrl-C quit tears the jobs down like a startup manager's. The stop
	// function is kept so main.go's deferred disarmLateExec can retire the
	// binding before cancelREPL, leaving closeLateMounts the ordered
	// shutdown on the normal exit path.
	sess.lateStop = context.AfterFunc(ctx, manager.Shutdown)
	_, _ = fmt.Fprintln(out, "exec enabled (approval per command; /jobs available)")
	if sess.notice != nil {
		ep := sess.runtime.EffectivePermissions()
		sess.notice(commandsLine(ep, sess.stdinTerminal, sess.noticeStyle))
		sess.notice(renderPermissionsWithMCP(ep, sess.mcpPermissions))
	}
	return true
}

// mountWriteAndExecTools atomically mounts both write and command tools in one
// runtime replacement for /mode auto transitions when neither capability is
// mounted yet. Exec tools are built before acquiring the checkpoint lease so
// any construction or replacement failure leaves the session and lease
// untouched.
func mountWriteAndExecTools(ctx context.Context, out io.Writer, sess *replSession) bool {
	if !sess.stdinTerminal {
		_, _ = fmt.Fprintln(out, "/mode auto requires an interactive terminal to mount writes and commands; for scripted input, start with -allow-write -allow-exec")
		return false
	}
	manager, execTools, err := buildExecMountFn(sess.root, sess.sandbox, agenttools.ExecToolsOptions{
		CredentialScreenBudget: sess.screenBudget,
		Generation:             sess.generation,
	})
	if err != nil {
		_, _ = fmt.Fprintln(out, "exec not enabled: "+describeFailure(err).line("the command tools could not be built"))
		return false
	}
	fail := func(step turnLine, err error, store *checkpointStore) {
		manager.Shutdown()
		_, _ = fmt.Fprintln(out, "writes not enabled: "+step.failureText(err))
		if store != nil {
			if cerr := store.Close(); cerr != nil {
				_, _ = fmt.Fprintln(out, "close checkpoint store: "+describeFailure(cerr).line("the store did not close cleanly"))
			}
		}
	}
	receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
	var (
		store      *checkpointStore
		ownedStore *checkpointStore
		journal    *checkpointJournal
		writeTools []agent.Tool
		recovered  bool
	)
	if sess.journal != nil {
		if ferr := sess.journal.fatalErr(); ferr != nil {
			manager.Shutdown()
			_, _ = fmt.Fprintln(out, "writes not enabled: "+phaseFailureText(ferr, "the checkpoint journal stopped after an earlier failure")+
				"; fix the cause, then restart golem to enable writes")
			return false
		}
		if !sess.journal.acquired() {
			if err := sess.journal.ensureAcquired(ctx, receipt); err != nil {
				fail(turnLine{"", "the checkpoint store could not be opened"}, err, nil)
				return false
			}
			recovered = true
		}
		journal = sess.journal
		store = journal.currentStore()
		if store == nil {
			fail(turnLine{"", "the checkpoint store could not be opened"}, errors.New("golem: checkpoint store closed"), nil)
			return false
		}
		writeTools = agenttools.NewMutatingToolsWithGeneration(journal.ws, journal, sess.generation)
	} else {
		store, err = openCheckpointStoreFn(ctx, sess.env(), sess.root)
		if err != nil {
			fail(turnLine{"", "the checkpoint store could not be opened"}, err, nil)
			return false
		}
		ownedStore = store
		writeTools, journal, err = buildWriteToolsWithGeneration(sess.root, store, sess.env(), receipt, sess.generation)
		if err != nil {
			fail(turnLine{"", "the write tools could not be built"}, err, ownedStore)
			return false
		}
	}
	if !recovered {
		if err := journal.recoverStartup(ctx, receipt); err != nil {
			fail(turnLine{"", "checkpoint recovery could not finish"}, err, ownedStore)
			return false
		}
	}
	sum, err := store.countSummary(ctx)
	if err != nil {
		fail(turnLine{"checkpoint state: ", "it could not be read"}, err, ownedStore)
		return false
	}
	verifier, notice, err := buildVerifierFn(sess.root, sess.sandbox, sess.screenBudget)
	reason, vline := notice.text, partsText(notice.problem.headline)
	if err != nil {
		fail(turnLine{"verifier: ", "the post-write verifier could not be set up"}, err, ownedStore)
		return false
	}
	if err := sess.verifier.Accepts(verifier); err != nil {
		fail(turnLine{"verifier: ", "the verify command does not match the session root or sandbox policy"}, err, ownedStore)
		return false
	}
	combined := make([]agent.Tool, 0, len(writeTools)+len(execTools))
	combined = append(combined, writeTools...)
	combined = append(combined, execTools...)
	next := sess.sysInputs
	next.allowWrite = true
	next.allowExec = true
	if err := sess.mount(sess.mountAt, combined, next); err != nil {
		fail(turnLine{"runtime: ", "the write and command tools could not be installed"}, err, ownedStore)
		return false
	}
	sess.writeToolCount = len(writeTools)
	if ownedStore != nil {
		sess.journal, sess.lateStore = journal, ownedStore
	}
	sess.bindJournalCallbacks(sess.journal)
	sess.rewindOnlyJournal = false
	sess.allowWrite = true
	sess.bgManager, sess.lateManager, sess.allowExec = manager, manager, true
	sess.lateStop = context.AfterFunc(ctx, manager.Shutdown)
	sess.verifier.SetGeneration(sess.generation)
	if reason == "" {
		if err := setVerifierFn(sess.verifier, verifier); err != nil {
			reason, vline = "verification disabled: "+err.Error(), "write access is on; post-write verification is off for this session"
		}
	}
	if reason != "" {
		disableVerifierFn(sess.verifier, reason)
	}
	_, _ = fmt.Fprintln(out, "writes enabled (approval per change; /auto-edits, /undo, /checkpoints available)")
	_, _ = fmt.Fprintln(out, "exec enabled (approval per command; /jobs available)")
	if sess.notice != nil {
		ep := sess.runtime.EffectivePermissions()
		sess.notice(commandsLine(ep, sess.stdinTerminal, sess.noticeStyle))
		sess.notice(renderPermissionsWithMCP(ep, sess.mcpPermissions))
	}
	sess.undoPending = sum.undoing
	sess.checkpoints = sum
	if sum.undoing > 0 {
		_, _ = fmt.Fprintf(out, "an interrupted undo exists (%d checkpoint(s)); /undo resumes it\n", sum.undoing)
	}
	if reason != "" {
		_, _ = fmt.Fprintln(out, vline)
	}
	return true
}
