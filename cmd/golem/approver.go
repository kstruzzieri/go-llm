package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/provider"
)

// approvalEvent describes one completed host approval decision at replApprover's
// boundary for write-approval provenance and optional decision-ledger capture
// (ADR 0005).
type approvalEvent struct {
	Call           provider.ToolCall
	Approved       bool
	ApprovalMode   string
	Fresh          bool
	ViaGrant       bool
	ViaMode        string
	Reason         string
	VerifierDigest string
}

func writeApprovalModeFor(toolName string, viaGrant, viaFileGrant bool, viaMode permissionMode) string {
	switch toolName {
	case "promote_artifact":
		return agenttools.ApprovalModePromoteArtifact
	case "write_file", "edit_file":
		if viaFileGrant {
			return agenttools.ApprovalModeGrantFile
		}
		if viaGrant {
			return agenttools.ApprovalModeGrantAllEdits
		}
		switch viaMode {
		case modeEdit:
			return agenttools.ApprovalModeModeEdit
		case modeAuto:
			return agenttools.ApprovalModeModeAuto
		default:
			return agenttools.ApprovalModePrompt
		}
	default:
		return ""
	}
}

// replApprover renders a mutation's diff preview and prompts the user for a single
// [y/N] decision over the shared lineSource. It is wired into agent.Request.Approver
// only when a configured tool needs approval; otherwise the runtime's nil-approver
// fail-safe denies every mutating call.
type replApprover struct {
	src         lineSource
	out         io.Writer
	color       bool
	beforeWrite func() error
	// grants is the session grant store (#341). nil disables the grant path
	// entirely (the Agentflow author's plan-lock approver stays per-invocation).
	grants *approvalGrants
	// hostCommands reports that the session's commands run on the host, so a
	// fresh prompt for a command, background start or verifier says the
	// network is not confined (#584).
	hostCommands bool
	// mode is the turn-snapshotted Permission Mode (ADR 0003). Consulted only
	// outside ApproveFresh and only for keyed workspace/command tools on the
	// mode allowlist; never mints session grants and keeps ViaGrant false.
	mode permissionMode
	// allowPrefixGrants gates bounded command-prefix grants (ADR 0004) to
	// interactive TTY REPL sessions only. False on piped/non-TTY input,
	// headless runs, and AgentFlow authoring.
	allowPrefixGrants bool
	// allowFileGrants gates exact-file session grants (ADR 0006) to
	// interactive TTY REPL sessions only. False on piped/non-TTY input,
	// headless runs, and AgentFlow authoring.
	allowFileGrants bool
	// onDecision, when non-nil, receives every completed approval or denial at
	// this host boundary (ADR 0005).
	onDecision func(ctx context.Context, ev approvalEvent)
	// promptDenialReason prompts for an optional one-line operator reason after
	// an interactive denial. Strictly false unless the opt-in decision ledger
	// is enabled (ADR 0005).
	promptDenialReason bool
}

func (a *replApprover) notifyDecision(ctx context.Context, ev approvalEvent) {
	if a != nil && a.onDecision != nil {
		a.onDecision(ctx, ev)
	}
}

// Compile-time assertions: replApprover must satisfy all six approver contracts.
var _ agent.Approver = (*replApprover)(nil)
var _ agent.KeyedApprover = (*replApprover)(nil)
var _ agent.RiskApprover = (*replApprover)(nil)
var _ agent.PrefixApprover = (*replApprover)(nil)
var _ agent.FileApprover = (*replApprover)(nil)
var _ agent.FreshApprover = (*replApprover)(nil)

func newReplApprover(src lineSource, out io.Writer, color bool) *replApprover {
	return &replApprover{src: src, out: out, color: color}
}

// Approve keeps the plain agent.Approver contract: no key, so never grantable.
func (a *replApprover) Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error) {
	d, err := a.ApproveKeyed(ctx, call, preview, "")
	return d.Approved, err
}

// ApproveKeyed is the KeyedApprover entry point: the same prompt with no
// interceptor report (the library prefers ApproveWithRisk, so this is reached
// by agenttools.VerifierSlot's approveVerify and by tests).
func (a *replApprover) ApproveKeyed(ctx context.Context, call provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	return a.ApproveWithRisk(ctx, call, preview, key, agent.RiskReport{})
}

// ApproveWithRisk is the ordinary entry to ask, the one prompt body (#514
// D3). It shows the preview and reads an answer. "y"/"yes" (case-insensitive)
// approves. "n", "no", empty Enter, and EOF deny with a nil error. Unrecognized
// or unavailable non-empty choices re-prompt with only the valid choices for
// that prompt up to maxApprovalRetries times before failing closed. A canceled
// context (Ctrl-C) denies and returns the context error so the run aborts.
// The prompt and rendering are action-neutral: run_command and MCP calls get a
// plain preview and run prompt; the agent-memory writes show their arguments;
// all other calls get the diff rendering and "Apply this change?" prompt, with
// the tool name and its arguments in place of an empty preview.
//
// Grant path (#341): grantability requires ALL of a non-empty structural key, a
// grant store, and a tool name on the grantScope allowlist — scope comes from
// the name, never from the key, so a colliding key cannot transfer
// authorization across tools. A grantable call whose (scope, key) already
// holds a session grant auto-approves (ViaGrant) after rendering the same
// preview the prompt would have shown. A grantable prompt offers "a" (always
// this session): approve now and store the grant. MCP tools and submit_plan
// are never on the allowlist. The key is opaque: never parsed, never derived
// from the preview. A write_file or edit_file call with the empty key is a
// demand for a human (#725): a harness target or a spelling the tool could
// not verify. It prompts [y/N] with a notice line after the diff.
func (a *replApprover) ApproveWithRisk(ctx context.Context, call provider.ToolCall, preview, key string, risk agent.RiskReport) (agent.ApprovalDecision, error) {
	return a.ask(ctx, call, preview, key, nil, nil, risk, harnessFileCall(call.Function.Name, key), unmeasuredExecCall(call.Function.Name, key), false, nil)
}

// ApproveWithPrefix is the agent.PrefixApprover entry (ADR 0004): like
// ApproveWithRisk, plus an optional opaque PrefixGrant candidate emitted by
// RunCommand.Plan. Prefix grants are only consulted or offered on interactive
// TTY run_command calls with a non-empty exact key (grantable &&
// allowPrefixGrants && prefixGrantScope == "exec-prefix" && prefixGrant != nil
// && prefixGrant.Key != ""); non-TTY sessions, ungrantable calls, other tools,
// and calls without a candidate stay on the exact-only or [y/N] prompt.
func (a *replApprover) ApproveWithPrefix(ctx context.Context, call provider.ToolCall, preview, key string, prefixGrant *agent.ApprovalCandidate, risk agent.RiskReport) (agent.ApprovalDecision, error) {
	return a.ask(ctx, call, preview, key, prefixGrant, nil, risk, harnessFileCall(call.Function.Name, key), unmeasuredExecCall(call.Function.Name, key), false, nil)
}

// ApproveWithFile is the agent.FileApprover entry (ADR 0006): like
// ApproveWithRisk, plus an optional opaque FileGrant candidate emitted by
// WriteFile.Plan or EditFile.Plan. Exact-file grants are only consulted or
// offered on interactive TTY write_file/edit_file calls with a non-empty
// ApprovalKey and FileGrant.Key; non-TTY sessions, harness targets,
// promote_artifact, exposed -strict-approval, and other tools fail closed on f.
func (a *replApprover) ApproveWithFile(ctx context.Context, call provider.ToolCall, preview, key string, fileGrant *agent.ApprovalCandidate, risk agent.RiskReport) (agent.ApprovalDecision, error) {
	return a.ask(ctx, call, preview, key, nil, fileGrant, risk, harnessFileCall(call.Function.Name, key), unmeasuredExecCall(call.Function.Name, key), false, nil)
}

// ApproveFresh is the agent.FreshApprover entry (#584): a strict run whose
// conversation is exposed asks here about this one call. It prints the
// suspension notice, and on the host runtime "network is not confined" for a
// command, background start or verifier, then runs the one prompt body with
// the empty key, no prefix or file candidate, and fresh=true, so neither
// session grants (exact, exact-file, or prefix) nor Permission Mode
// auto-approval are consulted or stored, the question is [y/N], and "a", "f",
// "s", and "p" are refused (re-prompting with [y/N] choices only and failing
// closed on empty/n/no/EOF/retry cap). keyed decides only the #725 harness
// notice and ADR 0006 §1a unmeasured-executable notice: a call that planned
// without a key keeps its reason line.
func (a *replApprover) ApproveFresh(ctx context.Context, call provider.ToolCall, preview string, keyed bool, risk agent.RiskReport, exposure agent.Exposure) (bool, error) {
	notice := []string{suspendedNotice(exposure)}
	scope := grantScope(call.Function.Name)
	if a.hostCommands && (scope == grantScopeExec || scope == grantScopeVerify) {
		notice = append(notice, "network is not confined")
	}
	harness := scope == grantScopeFiles && !keyed
	unmeasured := (scope == grantScopeExec || scope == grantScopeVerify) && !keyed
	d, err := a.ask(ctx, call, preview, "", nil, nil, risk, harness, unmeasured, true, notice)
	return d.Approved, err
}

// suspendedNotice is the line a fresh prompt opens with (#584).
func suspendedNotice(e agent.Exposure) string {
	kind, label := exposureSource(e)
	why := "this conversation's provenance is unknown"
	switch kind {
	case "workspace":
		why = "workspace detector hit"
	case "foreign":
		why = "outside content entered this conversation"
	}
	if label != "" {
		why += " (" + label + ")"
	}
	return "reusable approvals suspended: " + why + "; /new or /clear starts fresh"
}

// exposureSource reads an exposed record for the strict notice and /grants
// (#584): the kind and label of the first exposing source. Classify the
// original prefix before stripping "tool:" so a tool name cannot impersonate
// a detector. Screen the bounded label here so the notice, exposure header
// and grant rows all show one inert line with recognized secrets redacted.
// Missing records and unknown records without First read as unknown
// "history". A foreign record without First has no label.
func exposureSource(e agent.Exposure) (kind, label string) {
	if !e.Recorded {
		return "unknown", "history"
	}
	label = strings.TrimPrefix(conversation.BoundExposureFirst(e.First), "tool:")
	label = screenedField(promptfence.FlattenLine(label))
	if e.Foreign {
		if strings.HasPrefix(e.First, "detector:") {
			return "workspace", label
		}
		return "foreign", label
	}
	if label == "" {
		label = "history"
	}
	return "unknown", label
}

// ask is the one prompt body behind ApproveWithFile, ApproveWithPrefix,
// ApproveWithRisk, and ApproveFresh. notice lines print after beforeWrite and
// before the preview; harness adds the #725 notice after a diff; unmeasured
// adds the ADR 0006 §1a fixed notice after an exec/background/verify preview.
func (a *replApprover) ask(ctx context.Context, call provider.ToolCall, preview, key string, prefixGrant, fileGrant *agent.ApprovalCandidate, risk agent.RiskReport, harness, unmeasured, fresh bool, notice []string) (agent.ApprovalDecision, error) {
	scope := grantScope(call.Function.Name)
	// ADR 0006 §1c: post-write verification no longer offers a reusable grant
	// because every write batch advances the workspace mutation generation.
	grantable := !fresh && key != "" && a.grants != nil && scope != "" && scope != grantScopeVerify
	prefixScope := prefixGrantScope(call.Function.Name)
	prefixGrantable := grantable && a.allowPrefixGrants &&
		prefixScope != "" && prefixGrant != nil && prefixGrant.Key != ""
	prefixLabel := ""
	if prefixGrantable {
		prefixLabel = shortGrantLabel(sanitizeGrantLabel(prefixGrant.Label, defaultGrantLabel(prefixScope)))
	}
	fileScope := fileGrantScope(call.Function.Name)
	fileGrantable := grantable && a.allowFileGrants &&
		fileScope != "" && fileGrant != nil && fileGrant.Key != ""
	fileLabel := ""
	if fileGrantable {
		fileLabel = shortGrantLabel(sanitizeGrantLabel(fileGrant.Label, defaultGrantLabel(fileScope)))
	}
	var planGen uint64
	var hasPlanGen bool
	if grantable && scope == grantScopeExec {
		planGen, hasPlanGen = a.grants.captureGeneration(ctx)
	}
	// Decided before anything prints, so a failed flush knows whether a
	// question would have followed. Precedence is narrowest first (ADR 0006
	// §3c): active exact-file grant -> active blanket all-edits / exact exec
	// grant -> active exec-prefix grant -> active Permission Mode -> prompt.
	fileCovered := fileGrantable && a.grants.granted(fileScope, fileGrant.Key)
	exactCovered := !fileCovered && grantable && a.grants.grantedAt(ctx, scope, key)
	prefixCovered := !fileCovered && !exactCovered && prefixGrantable && a.grants.granted(prefixScope, prefixGrant.Key)
	covered := fileCovered || exactCovered || prefixCovered
	modeCovered := !fresh && !covered && modeAutoApproves(a.mode, call.Function.Name, key)
	if a.beforeWrite != nil {
		if err := a.beforeWrite(); err != nil {
			if covered || modeCovered {
				// No question: the tool does not run, the turn aborts, and
				// the session goes on.
				return agent.ApprovalDecision{}, err
			}
			// The question will not be asked, so it ends the REPL rather
			// than leave the line typed for it to be read as a goal.
			return agent.ApprovalDecision{}, questionNotShown(err)
		}
	}
	for _, line := range notice {
		_, _ = fmt.Fprintln(a.out, line)
	}
	isExec := call.Function.Name == "run_command"
	isStart := call.Function.Name == "start_command"
	isStop := call.Function.Name == "stop_command"
	isMCP := strings.HasPrefix(call.Function.Name, "mcp__")
	isPlan := call.Function.Name == submitPlanToolName
	isVerify := call.Function.Name == verifyToolName
	preview = sanitizeApprovalPreview(preview)
	// The preview still renders here; only the question moves, because the
	// source owns prompt printing and the editor repaints its prompt on every
	// asynchronous write.
	var question string
	switch {
	case isPlan:
		a.renderPlain(preview)
		question = "Lock this plan? [y/N] "
	case isVerify:
		// #347, ADR 0006 §1c: an argv and a cwd, not a diff — rendered plain
		// like exec. Post-write verification never offers a reusable grant, so
		// the prompt stays [y/N].
		a.renderPlain(preview)
		if unmeasured {
			_, _ = fmt.Fprintln(a.out, agenttools.UnmeasuredExecApprovalNotice)
		}
		question = "Run this verification command? [y/N] "
	case isExec:
		a.renderPlain(preview)
		if unmeasured {
			_, _ = fmt.Fprintln(a.out, agenttools.UnmeasuredExecApprovalNotice)
		}
		if grantable && prefixGrantable {
			question = fmt.Sprintf("Run this command? [y/s/p/N] (y=once, s=exact session, p=prefix: %s — runs changed workspace test code this session) ", prefixLabel)
		} else {
			question = grantQuestion("Run this command?", grantable, "a=always this command")
		}
	case isStart:
		// #346: the grant covers this exact background command (the exec-bg
		// key), one-time approval otherwise.
		a.renderPlain(preview)
		if unmeasured {
			_, _ = fmt.Fprintln(a.out, agenttools.UnmeasuredExecApprovalNotice)
		}
		question = grantQuestion("Start this background command?", grantable, "a=always this command")
	case isStop:
		// stop_command's ApprovalKey is "" by frozen contract, so grantable is
		// structurally false; the prompt stays yes/no and never shows a legend.
		a.renderPlain(preview)
		question = "Stop this background command? [y/N] "
	case isMCP:
		a.renderPlain(preview)
		question = "Run this MCP tool? [y/N] "
	// #584: the agent-memory writes ask only in an exposed strict
	// conversation. They do not plan, so the preview is empty and the
	// arguments are the display. Neither has a grant scope.
	case call.Function.Name == agenttools.AgentMemoryCreateToolName:
		_, _ = fmt.Fprintln(a.out, "agent memory note:")
		a.renderPlain(memoryNoteText(call.Function.Arguments))
		question = "Save this agent memory note? [y/N] "
	case call.Function.Name == agenttools.AgentMemoryPromoteToolName:
		a.renderPlain(memoryPromoteLine(call.Function.Arguments))
		question = "Promote this agent memory record? [y/N] "
	default:
		if preview == "" {
			// A tool that does not plan has no preview; show the call itself
			// rather than an empty diff.
			a.renderPlain(rawArgsLine(call.Function.Name + " " + string(call.Function.Arguments)))
		} else {
			a.renderDiff(preview)
		}
		// #725: an empty file-tool key marks a harness file. grantable is
		// already false, so the prompt is [y/N]; the notice says why.
		if harness {
			_, _ = fmt.Fprintln(a.out, "harness file: "+agenttools.HarnessApprovalNotice)
		}
		// The legend spells out the asymmetry: an exec grant covers one exact
		// command, while for write/edit "f" covers this exact canonical path
		// and "a" covers the whole write class (/auto-edits on).
		if grantable && fileGrantable {
			question = fmt.Sprintf("Apply this change? [y/f/a/N] (y=once, f=this file: %s, a=all edits this session) ", fileLabel)
		} else {
			question = grantQuestion("Apply this change?", grantable, "a=all edits this session")
		}
	}
	// #514 D3: the run's cumulative report, between the preview and the
	// decision, on the prompted and the grant-covered path alike. #439 D6:
	// the same line carries this call's egress badge when the report's
	// current-call findings hold one.
	if line := riskLine(risk); line != "" {
		_, _ = fmt.Fprintln(a.out, line)
	}
	if fileCovered {
		_, _ = fmt.Fprintf(a.out, "auto-approved (session file grant: %s)\n", fileLabel)
		a.notifyDecision(ctx, approvalEvent{
			Call:         call,
			Approved:     true,
			ApprovalMode: writeApprovalModeFor(call.Function.Name, true, true, ""),
			ViaGrant:     true,
		})
		return agent.ApprovalDecision{Approved: true, ViaGrant: true}, nil
	}
	if exactCovered {
		_, _ = fmt.Fprintln(a.out, "auto-approved (session grant)")
		a.notifyDecision(ctx, approvalEvent{
			Call:         call,
			Approved:     true,
			ApprovalMode: writeApprovalModeFor(call.Function.Name, true, false, ""),
			ViaGrant:     true,
		})
		return agent.ApprovalDecision{Approved: true, ViaGrant: true}, nil
	}
	if prefixCovered {
		_, _ = fmt.Fprintf(a.out, "auto-approved (session prefix grant: %s)\n", prefixLabel)
		a.notifyDecision(ctx, approvalEvent{
			Call:     call,
			Approved: true,
			ViaGrant: true,
		})
		return agent.ApprovalDecision{Approved: true, ViaGrant: true}, nil
	}
	if modeCovered {
		_, _ = fmt.Fprintf(a.out, "auto-approved (mode: %s)\n", a.mode)
		a.notifyDecision(ctx, approvalEvent{
			Call:         call,
			Approved:     true,
			ApprovalMode: writeApprovalModeFor(call.Function.Name, false, false, a.mode),
			ViaMode:      string(a.mode),
		})
		return agent.ApprovalDecision{Approved: true, ViaMode: string(a.mode)}, nil
	}
	decision := approvalEvent{Call: call, Fresh: fresh}
	if isVerify && a.onDecision != nil {
		// verify_command has synthetic {} arguments, even for different
		// commands. Bind the decision to exactly what the host displayed.
		decision.VerifierDigest = agenttools.ContentHash([]byte(preview))
	}
	prompt := question
	for attempt := 0; ; attempt++ {
		line, ok, err := a.src.ReadAnswer(ctx, prompt)
		if errors.Is(err, errInterrupted) {
			_, _ = fmt.Fprintln(a.out)
			// Normalized here, at the approval boundary, so runOnce and the
			// Agentflow author classify one shared error: an interrupted approval
			// IS a cancellation, and the editor-local sentinel must not leak into
			// either caller's error taxonomy.
			return agent.ApprovalDecision{}, context.Canceled
		}
		if err != nil {
			_, _ = fmt.Fprintln(a.out)
			return agent.ApprovalDecision{}, err // ctx canceled: abort the run
		}
		if !ok {
			_, _ = fmt.Fprintln(a.out)
			a.notifyDecision(ctx, decision)
			return agent.ApprovalDecision{}, nil // EOF: deny
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			decision.Approved = true
			decision.ApprovalMode = writeApprovalModeFor(call.Function.Name, false, false, "")
			a.notifyDecision(ctx, decision)
			return agent.ApprovalDecision{Approved: true}, nil
		case "", "n", "no":
			_, _ = fmt.Fprintln(a.out)
			if a.promptDenialReason {
				line, ok, err = a.src.ReadAnswer(ctx, "Denial reason (optional, Enter to skip): ")
				if err == nil && ok {
					decision.Reason = screenDecisionReason(line)
				} else if errors.Is(err, errInterrupted) {
					err = context.Canceled
				}
			}
			// The denial stands even if the optional prompt failed. Propagate
			// the error so its unread answer cannot become a later approval or goal.
			a.notifyDecision(ctx, decision)
			return agent.ApprovalDecision{}, err
		case "f", "file":
			// ADR 0006 §3c, §4c: store an exact-file grant for this verified
			// canonical path, and record this initial diff-reviewed write as
			// "prompt" (v1). Later grant-covered writes record "grant_file" (v2).
			if fileGrantable {
				a.grants.grantWithLabel(fileScope, fileGrant.Key, fileGrant.Label)
				a.notifyDecision(ctx, approvalEvent{
					Call:         call,
					Approved:     true,
					ApprovalMode: writeApprovalModeFor(call.Function.Name, false, false, ""),
					Fresh:        fresh,
				})
				return agent.ApprovalDecision{Approved: true}, nil
			}
		case "s", "session":
			if grantable && prefixGrantable {
				a.grants.grantWithLabelAt(scope, key, exactGrantLabel(call, scope), planGen, hasPlanGen)
				a.notifyDecision(ctx, approvalEvent{Call: call, Approved: true, Fresh: fresh})
				return agent.ApprovalDecision{Approved: true}, nil
			}
		case "a", "always":
			// Compatibility alias: even on [y/s/p/N] prompts, "a"/"always" grants
			// ONLY the exact session key so operator muscle memory never widens
			// scope to a prefix (ADR 0004).
			if grantable {
				a.grants.grantWithLabelAt(scope, key, exactGrantLabel(call, scope), planGen, hasPlanGen)
				a.notifyDecision(ctx, approvalEvent{
					Call:         call,
					Approved:     true,
					ApprovalMode: writeApprovalModeFor(call.Function.Name, false, false, ""),
					Fresh:        fresh,
				})
				return agent.ApprovalDecision{Approved: true}, nil
			}
		case "p", "prefix":
			if prefixGrantable {
				a.grants.grantWithLabel(prefixScope, prefixGrant.Key, prefixGrant.Label)
				a.notifyDecision(ctx, approvalEvent{Call: call, Approved: true, Fresh: fresh})
				return agent.ApprovalDecision{Approved: true}, nil
			}
		}
		if attempt >= maxApprovalRetries {
			_, _ = fmt.Fprintln(a.out, "too many unrecognized responses; denied")
			a.notifyDecision(ctx, decision)
			return agent.ApprovalDecision{}, nil
		}
		prompt = approvalRetryQuestion(grantable, prefixGrantable, fileGrantable)
	}
}

// maxApprovalRetries bounds consecutive unrecognized non-empty responses on one
// approval prompt before failing closed (1 initial prompt + up to 3 retries).
const maxApprovalRetries = 3

// approvalRetryQuestion returns a concise re-prompt listing only the choices
// valid for this prompt's grantability.
func approvalRetryQuestion(grantable, prefixGrantable, fileGrantable bool) string {
	switch {
	case grantable && prefixGrantable:
		return "Please answer y, s, p, or n (Enter denies): "
	case grantable && fileGrantable:
		return "Please answer y, f, a, or n (Enter denies): "
	case grantable:
		return "Please answer y, a, or n (Enter denies): "
	default:
		return "Please answer y or n (Enter denies): "
	}
}

// exactGrantLabel builds the /grants display label for an exact or class
// session grant. It is display metadata only and never participates in key
// derivation. An exec grant names its whole command with recognized secrets
// redacted, so the user can tell which ID to revoke; the approval prompt
// already showed the same command.
func exactGrantLabel(call provider.ToolCall, scope string) string {
	if scope != grantScopeExec {
		return defaultGrantLabel(scope)
	}
	if label := agenttools.ExecGrantLabel(call.Function.Name, call.Function.Arguments); label != "" {
		return label
	}
	return call.Function.Name
}

// sanitizeApprovalPreview keeps its name for the callers that render untrusted
// text (this approver, render.go, ops_table.go); the shared implementation
// lives in agent.SanitizePreview so embedded approvers get the same rules.
func sanitizeApprovalPreview(preview string) string {
	return agent.SanitizePreview(preview)
}

// grantQuestion appends the grant answer only when this call can be granted.
// The legend names the grant's real scope in the prompt itself, because the
// two grantable classes are asymmetric (exact command vs whole write class)
// and a bare "a" would let the user assume the narrower one.
func grantQuestion(q string, grantable bool, legend string) string {
	if grantable {
		return q + " [y/N/" + legend + "] "
	}
	return q + " [y/N] "
}

// riskLine renders the run's cumulative interceptor score for a prompt (#514
// D3) and, when the report carries the approved call's own egress
// classification, the #439 badge on the same line. Findings, not the score,
// gate the line: a zero-risk finding is still something the human should
// see. The badge label is the one place a finding detail reaches a prompt,
// so the suffix is flattened to one line first (the preview sanitizer keeps
// newlines on purpose) and then neutralized like a preview.
func riskLine(risk agent.RiskReport) string {
	if len(risk.Findings) == 0 {
		return ""
	}
	line := fmt.Sprintf("interceptor risk %d", risk.Score)
	if f, ok := currentEgress(risk); ok {
		line += sanitizeApprovalPreview(promptfence.FlattenLine(" · egress: " + f.Rule + " (" + f.Detail + ")"))
	}
	return line
}

// egressName and egressClasses come from the classifier itself, so the badge
// accepts exactly the classes it emits.
var (
	egressName    = interceptor.Egress{}.Name()
	egressClasses = map[string]bool{
		interceptor.EgressPrivileged:     true,
		interceptor.EgressNetwork:        true,
		interceptor.EgressPackageManager: true,
		interceptor.EgressInterpreter:    true,
		interceptor.EgressUnknown:        true,
	}
)

// currentEgress returns the first egress classification among the approved
// call's own findings (#439 D6). Only CurrentToolCallFindings is consulted:
// cumulative history may hold an earlier call's badge, and provider IDs may
// be empty or reused, so neither identifies this call. A finding is accepted
// only when it came from the egress interceptor on the tool-call hook with a
// tool-call target and names a known class.
func currentEgress(risk agent.RiskReport) (agent.Finding, bool) {
	for _, f := range risk.CurrentToolCallFindings {
		if f.Interceptor == egressName && f.Hook == agent.HookToolCall && f.Target == agent.TargetToolCall && egressClasses[f.Rule] {
			return f, true
		}
	}
	return agent.Finding{}, false
}

// memoryNoteText renders an agent_memory_create call's note as the tool will
// store it: decoded as the tool decodes it and trimmed as the tool trims it.
// Each sanitized line is marked "| " and a size line follows, so a note
// cannot fake its own header or push the real one off screen and still end
// right above the question. A note over the tool's limit shows only its size,
// since it will not be saved. Arguments that do not decode, or a note that is
// empty after trimming, show as the one-line raw arguments.
func memoryNoteText(args json.RawMessage) string {
	var a struct {
		Content string `json:"content"`
	}
	if json.Unmarshal(args, &a) != nil {
		return rawArgsLine(string(args))
	}
	note := strings.TrimSpace(a.Content)
	if note == "" {
		return rawArgsLine(string(args))
	}
	n := strings.Count(note, "\n") + 1
	lines := "lines"
	if n == 1 {
		lines = "line"
	}
	size := fmt.Sprintf("(note: %d %s, %d bytes", n, lines, len(note))
	if len(note) > agenttools.MaxAgentMemoryContentBytes {
		return fmt.Sprintf("%s: over the %d-byte limit, so it will not be saved)", size, agenttools.MaxAgentMemoryContentBytes)
	}
	var b strings.Builder
	for _, line := range strings.Split(sanitizeApprovalPreview(note), "\n") {
		b.WriteString(strings.TrimRight("| "+line, " "))
		b.WriteByte('\n')
	}
	return b.String() + size + ")"
}

// memoryPromoteLine is an agent_memory_promote call as one sanitized line,
// or the raw arguments when they do not decode to an id and a kind.
func memoryPromoteLine(args json.RawMessage) string {
	var a struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	if json.Unmarshal(args, &a) != nil || a.ID == "" || a.Kind == "" {
		return rawArgsLine(string(args))
	}
	return rawArgsLine("promote agent memory record " + a.ID + " to " + a.Kind)
}

// rawArgsLine makes model-written call text one inert display line.
func rawArgsLine(s string) string {
	return sanitizeApprovalPreview(promptfence.FlattenLine(s))
}

// renderPlain prints a non-diff preview verbatim (no +/- coloring).
func (a *replApprover) renderPlain(preview string) {
	_, _ = fmt.Fprintln(a.out, strings.TrimRight(preview, "\n"))
}

func (a *replApprover) renderDiff(preview string) {
	if !a.color {
		_, _ = fmt.Fprintln(a.out, preview)
		return
	}
	for _, ln := range strings.Split(strings.TrimRight(preview, "\n"), "\n") {
		switch {
		case strings.HasPrefix(ln, "+"):
			_, _ = fmt.Fprintf(a.out, "\x1b[32m%s\x1b[0m\n", ln) // green add
		case strings.HasPrefix(ln, "-"):
			_, _ = fmt.Fprintf(a.out, "\x1b[31m%s\x1b[0m\n", ln) // red remove
		default:
			_, _ = fmt.Fprintln(a.out, ln)
		}
	}
}
