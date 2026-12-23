package main

import (
	"context"
	"fmt"
	"io"

	golemruntime "github.com/kstruzzieri/go-llm/golem"
)

// permissionMode is the session-level operational posture within the active
// Runtime Profile (ADR 0003). Stored on replSession independently of
// approvalGrants and snapshotted per turn in runOnceWithOptions.
type permissionMode string

const (
	// modePlan runs turns read-only (Turn.ReadOnly = true), withholding writes,
	// commands, delegate_code, and MCP while keeping workspace reads and
	// Trusted-host read-only tools (git_*, dispatch, retrieve, memory_search).
	modePlan permissionMode = "plan"
	// modeAsk prompts interactively for every approval-gated write or command.
	modeAsk permissionMode = "ask"
	// modeEdit auto-approves keyed workspace write_file/edit_file calls while
	// leaving verify_command, run_command, and start_command prompted.
	modeEdit permissionMode = "edit"
	// modeAuto auto-approves keyed workspace write_file/edit_file and keyed
	// run_command/start_command/verify_command calls. Entering auto on an
	// unsandboxed host requires one explicit [y/N] confirmation.
	modeAuto permissionMode = "auto"
)

// parsePermissionMode maps an exact lowercase mode name to its permissionMode.
// Errors are value-free so command-line secrets are never echoed.
func parsePermissionMode(s string) (permissionMode, error) {
	switch permissionMode(s) {
	case modePlan, modeAsk, modeEdit, modeAuto:
		return permissionMode(s), nil
	default:
		return "", golemText("golem: -mode must be plan, ask, edit, or auto")
	}
}

// isMutating reports whether m auto-approves workspace mutations or commands
// (edit or auto). Mutating modes require Runtime Profile Trusted, are rejected
// in -p and under Inspect, acquire the checkpoint lease eagerly, and reset to
// ask on /new, /clear, and successful /resume.
func (m permissionMode) isMutating() bool {
	return m == modeEdit || m == modeAuto
}

// modeAutoApproves reports whether m auto-approves the named tool with the
// given structural approval key (ADR 0003).
//
// Hard boundaries structurally excluded:
//   - empty approvalKey (""): covers harnessFileCall, stop_command,
//     promote_artifact, mcp__*, submit_plan, agent_memory_*, and any unkeyed call.
//   - edit mode never auto-approves verify_command (arbitrary .golem.json code)
//     or any exec tool.
//   - exposed -strict-approval routes through ApproveFresh, which never calls
//     this function.
func modeAutoApproves(m permissionMode, toolName, approvalKey string) bool {
	if approvalKey == "" {
		return false
	}
	switch m {
	case modeEdit:
		return toolName == "write_file" || toolName == "edit_file"
	case modeAuto:
		return toolName == "write_file" || toolName == "edit_file" ||
			toolName == "run_command" || toolName == "start_command" ||
			toolName == verifyToolName
	default:
		return false
	}
}

// validateModeFlags validates -mode syntax and mode/profile compatibility
// before normalization or resource construction.
func validateModeFlags(f flags) error {
	if !f.modeSet {
		return nil
	}
	m, err := parsePermissionMode(f.mode)
	if err != nil {
		return err
	}
	if agentflowMode(f) {
		return golemText("golem: -mode does not apply to " + afModes)
	}
	if f.promptSet && m.isMutating() {
		return golemText("golem: -mode " + string(m) + " is not allowed with -p; use -allow-tool for headless mutations")
	}
	if f.promptSet && m == modePlan && len(f.allowTools) > 0 {
		// A one-shot run cannot leave plan, so every allowed tool would be
		// withheld after the run had taken the checkpoint lease for it.
		return golemText("golem: -mode plan conflicts with -allow-tool")
	}
	return nil
}

// resolveMode selects the initial Permission Mode after Runtime Profile
// resolution (ADR 0003):
//   - explicit -mode wins;
//   - Inspect defaults to plan;
//   - Trusted interactive TTY defaults to ask;
//   - Trusted non-TTY / headless defaults to ask (preserving explicit flag and
//     headless -allow-tool flows without forcing Turn.ReadOnly).
func resolveMode(f flags, profile golemruntime.Profile) permissionMode {
	if f.modeSet {
		m, _ := parsePermissionMode(f.mode)
		return m
	}
	if profile == golemruntime.ProfileInspect {
		return modePlan
	}
	return modeAsk
}

const (
	hostAutoWarning = "auto mode auto-approves workspace edits and shell commands without prompting on the unsandboxed host (your files and network)."
	hostAutoPrompt  = "Enable auto mode on the unsandboxed host? [y/N] "
)

// confirmHostAutoStartup enforces the explicit [y/N] confirmation before
// activating -mode auto on an unsandboxed host at CLI startup (ADR 0003).
// Non-TTY invocations (including redirected stderr) fail closed unless a
// native sandbox is selected.
func confirmHostAutoStartup(ctx context.Context, stdin io.Reader, stderr io.Writer, stdinTerm, stderrTerm bool, promptYN func(context.Context, string) (bool, error)) error {
	if !stdinTerm || !stderrTerm {
		return golemText("golem: -mode auto on an unsandboxed host requires an interactive terminal for confirmation (or pass -sandbox seatbelt|bwrap)")
	}
	if _, err := fmt.Fprintln(stderr, "warning: "+hostAutoWarning); err != nil {
		return questionNotShown(err)
	}
	if promptYN == nil {
		promptYN = startupPromptYN(stdin, stderr)
	}
	ok, err := promptYN(ctx, hostAutoPrompt)
	if err != nil {
		return err
	}
	if !ok {
		return golemText("golem: auto mode on unsandboxed host was declined")
	}
	return nil
}

func (s *replSession) effectiveMode() permissionMode {
	if s == nil || s.mode == "" {
		return modeAsk
	}
	return s.mode
}

// resetMutatingMode resets edit or auto back to ask at session lifecycle
// boundaries (/new, /clear, successful /resume), preserving safe plan/ask
// posture (ADR 0003).
func (s *replSession) resetMutatingMode() bool {
	if s != nil && s.mode.isMutating() {
		s.mode = modeAsk
		return true
	}
	return false
}

func modeDescription(m permissionMode) string {
	switch m {
	case modePlan:
		return "read-only; writes and commands withheld"
	case modeAsk:
		return "prompt per write or command"
	case modeEdit:
		return "auto-approving workspace edits; commands and verification still prompt"
	case modeAuto:
		return "auto-approving workspace edits, commands, and verification"
	default:
		return ""
	}
}

func modeStatusSummary(sess *replSession) string {
	m := sess.effectiveMode()
	if sess.profile == golemruntime.ProfileInspect && m != modePlan {
		return string(m) + " (read-only under inspect)"
	}
	return string(m)
}

func formatModeLine(ctx context.Context, sess *replSession, m permissionMode) string {
	desc := modeDescription(m)
	if sess.profile == golemruntime.ProfileInspect {
		return fmt.Sprintf("mode: %s (runtime profile: inspect — only workspace read tools are available)", m)
	}
	if m.isMutating() {
		_, suspended := strictExposure(ctx, sess)
		if suspended {
			return fmt.Sprintf("mode: %s (%s; suspended: this conversation is exposed)", m, desc)
		}
	}
	return fmt.Sprintf("mode: %s (%s)", m, desc)
}

// handleMode implements REPL /mode [plan|ask|edit|auto] (ADR 0003).
func handleMode(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if len(fields) == 1 {
		_, _ = fmt.Fprintln(out, formatModeLine(ctx, sess, sess.effectiveMode()))
		return
	}
	if len(fields) != 2 {
		_, _ = fmt.Fprintln(out, "usage: /mode [plan|ask|edit|auto]")
		return
	}
	target, err := parsePermissionMode(fields[1])
	if err != nil {
		_, _ = fmt.Fprintln(out, "usage: /mode [plan|ask|edit|auto]")
		return
	}
	cur := sess.effectiveMode()
	if sess.profile != golemruntime.ProfileTrusted {
		if target.isMutating() {
			_, _ = fmt.Fprintf(out, "cannot switch to %s in runtime profile %s: restart with -runtime-profile trusted\n", target, sess.profile)
			return
		}
		if target == cur {
			_, _ = fmt.Fprintf(out, "mode: %s (unchanged)\n", cur)
			return
		}
		sess.mode = target
		_, _ = fmt.Fprintln(out, formatModeLine(ctx, sess, target))
		return
	}

	if target == cur && (!target.isMutating() || (sess.allowWrite && (sess.journal == nil || sess.journal.acquired()) && (target != modeAuto || sess.allowExec))) {
		_, _ = fmt.Fprintf(out, "mode: %s (unchanged)\n", cur)
		return
	}

	if !target.isMutating() {
		sess.mode = target
		_, _ = fmt.Fprintln(out, formatModeLine(ctx, sess, target))
		return
	}

	// Host auto confirmation BEFORE acquiring the checkpoint lease or mounting
	// additional tools so a declined transition leaves zero side effects.
	if target == modeAuto && !nativeSandbox(sess.sandbox) && cur != modeAuto {
		if !sess.stdinTerminal || sess.input == nil {
			_, _ = fmt.Fprintln(out, "/mode auto on an unsandboxed host requires an interactive terminal (or start with -sandbox seatbelt|bwrap)")
			return
		}
		if _, err := fmt.Fprintln(out, "warning: "+hostAutoWarning); err != nil {
			sess.consentNotShown = &commandConsentError{command: "/mode", err: questionNotShown(err)}
			return
		}
		answer, answered, aborted := readRewindAnswer(ctx, sess, out, hostAutoPrompt)
		if aborted {
			if sess.consentNotShown != nil {
				sess.consentNotShown = &commandConsentError{command: "/mode", err: sess.consentNotShown}
			}
			return
		}
		if !answered || !confirmYes(answer) {
			_, _ = fmt.Fprintf(out, "auto mode canceled; staying in %s mode\n", cur)
			return
		}
	}

	// Eager checkpoint lease acquisition and capability mounting for live
	// transitions into edit/auto. When auto needs both writes and exec, mount
	// them atomically so an exec failure never leaves a partial write mount or
	// leaked checkpoint lease.
	if target == modeAuto && !sess.allowWrite && !sess.allowExec {
		if !mountWriteAndExecTools(ctx, out, sess) {
			_, _ = fmt.Fprintln(out, "mode not changed")
			return
		}
		sess.mode = target
		_, _ = fmt.Fprintln(out, formatModeLine(ctx, sess, target))
		return
	}

	if sess.allowWrite {
		if sess.journal != nil {
			if ferr := sess.journal.fatalErr(); ferr != nil {
				_, _ = fmt.Fprintln(out, "mode not changed: "+phaseFailureText(ferr, "the checkpoint journal stopped after an earlier failure")+
					"; fix the cause, then restart golem")
				return
			}
			if !sess.journal.acquired() {
				receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
				if err := sess.journal.ensureAcquired(ctx, receipt); err != nil {
					_, _ = fmt.Fprintln(out, "mode not changed: checkpoint store: "+describeFailure(err).line("it could not be opened"))
					return
				}
				sess.refreshCheckpoints(ctx)
				if sess.undoPending > 0 {
					_, _ = fmt.Fprintf(out, "an interrupted undo exists (%d checkpoint(s)); /undo resumes it\n", sess.undoPending)
				} else if sess.undoPending < 0 {
					_, _ = fmt.Fprintln(out, "an interrupted undo may exist; /undo resumes it")
				}
			}
		}
	} else {
		if !mountWriteTools(ctx, out, sess) {
			_, _ = fmt.Fprintln(out, "mode not changed")
			return
		}
	}

	if target == modeAuto && !sess.allowExec {
		if !mountExecTools(ctx, out, sess) {
			_, _ = fmt.Fprintln(out, "mode not changed")
			return
		}
	}

	sess.mode = target
	_, _ = fmt.Fprintln(out, formatModeLine(ctx, sess, target))
}
