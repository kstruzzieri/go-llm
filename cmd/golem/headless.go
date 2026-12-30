package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

// outputFormat is the -output-format selection (#352). text is the default and
// is byte-identical to golem's pre-#352 one-shot output; the two machine
// formats put machine-readable objects on stdout and leave every diagnostic
// on stderr.
type outputFormat uint8

const (
	// outputText is the zero value on purpose: an unset -output-format and an
	// explicit "text" are the same mode, so no call site needs a set/unset bit.
	outputText outputFormat = iota
	outputJSON
	outputStreamJSON
)

// parseOutputFormat maps the flag value to a mode. Matching is exact and
// case-sensitive: this is a machine contract, and accepting "JSON" or
// "stream_json" today would make them contract forever.
func parseOutputFormat(v string) (outputFormat, error) {
	switch v {
	case "text":
		return outputText, nil
	case "json":
		return outputJSON, nil
	case "stream-json":
		return outputStreamJSON, nil
	}
	return 0, newIndexRefusal([]string{"invalid -output-format " + cappedQuotedField(v) + " (want text, json, or stream-json)"},
		"golem: invalid -output-format %q (want text, json, or stream-json)", v)
}

// machine reports whether this format writes machine-readable objects to
// stdout instead of the plain answer.
func (f outputFormat) machine() bool { return f == outputJSON || f == outputStreamJSON }

// allowToolNames is the frozen set of built-in gated tools that -allow-tool can
// authorize (#352). This ticket freezes it as public contract for scripting
// consumers, so adding a name here is a contract change.
//
// Deliberately absent:
//   - verify_command   — a synthetic approval identity, never a registered
//     tool; the model cannot call it (agent/tools/verify_slot.go).
//   - submit_plan      — planning mode only, and -goal is incompatible with -p.
//   - mcp__*           — excluded by the issue; MCP tools stay mounted under
//     -p and stay denied.
//   - command_status,
//     command_tail     — mounted alongside start_command but never gated, so
//     there is no authorization to grant (see allowToolCompanions).
var allowToolNames = []string{"write_file", "edit_file", "run_command", "start_command", "stop_command"}

// allowToolCompanions names the UNGATED tools a named tool needs to be usable.
// start_command's output is readable only through command_status/command_tail;
// mounting them is a dependency closure, not an authorization expansion,
// because neither ever prompts.
var allowToolCompanions = map[string][]string{
	"start_command": {"command_status", "command_tail"},
}

// allowToolSet is the exact-name authorization set built from -allow-tool. It
// is consulted by name only: the approver never parses a preview and never
// parses or derives from an ApprovalKey, mirroring the #341 discipline that
// scope comes from the tool name and never from the key. The approver does
// test the key for emptiness, to deny harness file writes (#725), but the set
// itself never sees the key.
type allowToolSet struct{ names map[string]struct{} }

// newAllowToolSet validates every name against the frozen list and returns the
// authorization set. An unknown or excluded name is a usage error: it must fail
// before the run rather than silently authorizing nothing.
func newAllowToolSet(values []string) (allowToolSet, error) {
	allowed := make(map[string]struct{}, len(allowToolNames))
	for _, n := range allowToolNames {
		allowed[n] = struct{}{}
	}
	set := allowToolSet{names: make(map[string]struct{}, len(values))}
	for _, v := range values {
		if _, ok := allowed[v]; !ok {
			want := strings.Join(allowToolNames, ", ")
			return allowToolSet{}, newUsageError(
				[]string{"unknown -allow-tool " + cappedQuotedField(v) + " (want one of: " + want + ")"},
				"golem: unknown -allow-tool %q (want one of: %s)", v, want)
		}
		set.names[v] = struct{}{}
	}
	return set, nil
}

// authorized reports whether this exact tool name was named by -allow-tool.
func (s allowToolSet) authorized(name string) bool {
	if s.names == nil {
		return false
	}
	_, ok := s.names[name]
	return ok
}

// empty reports whether -allow-tool authorized nothing.
func (s allowToolSet) empty() bool { return len(s.names) == 0 }

// stdinPromptSentinel is the -p value that means "read the prompt from stdin".
// A literal prompt of "-" is unreachable by design and documented as such.
const stdinPromptSentinel = "-"

// stdinPromptRequested reports whether -p asked for the stdin prompt path.
func stdinPromptRequested(f flags) bool {
	return f.promptSet && f.prompt == stdinPromptSentinel
}

// resolveStdinPrompt reads the one-shot prompt from stdin for "-p -" (#352).
//
// It refuses a terminal outright rather than hanging on a read the caller
// almost certainly did not intend, and bounds the read at maxGoalBytes — the
// same ceiling main.go already installs as the runtime's MaxMessageBytes, so
// the CLI can never admit a prompt the runtime would then reject as an invalid
// request. Every refusal is a usage error, so it exits 2.
//
// The bytes are returned verbatim: trailing newlines are the caller's content,
// and only the emptiness check trims.
func resolveStdinPrompt(stdin io.Reader, isTTY bool) (string, error) {
	if isTTY {
		const text = `-p - reads the prompt from stdin; pipe or redirect input (e.g. echo "..." | golem -p -)`
		return "", newUsageError([]string{text}, "golem: "+text)
	}
	// cap+1 so a prompt exactly at the cap is admitted and the first byte over
	// it is observable.
	buf, err := io.ReadAll(io.LimitReader(stdin, maxGoalBytes+1))
	if err != nil {
		return "", newUsageError([]string{withErrno("read prompt from stdin", err)}, "golem: read prompt from stdin: %w", err)
	}
	if len(buf) > maxGoalBytes {
		return "", newUsageError([]string{fmt.Sprintf("-p - prompt exceeds %d bytes", maxGoalBytes)}, "golem: -p - prompt exceeds %d bytes", maxGoalBytes)
	}
	if strings.TrimSpace(string(buf)) == "" {
		return "", newUsageError([]string{"-p requires a non-empty prompt"}, "golem: -p requires a non-empty prompt")
	}
	return string(buf), nil
}

// filterAllowedTools narrows a built gated-tool set to what -allow-tool named,
// preserving the builder's order (#352).
//
// It admits a named tool plus that tool's UNGATED companions: start_command's
// result is only readable through command_status/command_tail, so mounting
// start_command without them mounts a tool whose output can never be observed.
// Neither companion ever prompts, so this widens usability, not authorization —
// the approver still authorizes by exact name, and stop_command (gated) is
// never a companion.
//
// A named tool that was never built is simply absent: this filters, it never
// fabricates.
func filterAllowedTools(built []agent.Tool, allow allowToolSet) []agent.Tool {
	if allow.empty() {
		return nil
	}
	mount := make(map[string]struct{}, len(built))
	for name := range allow.names {
		mount[name] = struct{}{}
		for _, companion := range allowToolCompanions[name] {
			mount[companion] = struct{}{}
		}
	}
	var out []agent.Tool
	for _, tool := range built {
		if _, ok := mount[tool.Spec().Name]; ok {
			out = append(out, tool)
		}
	}
	return out
}

// headlessApprover is the non-interactive approver -allow-tool installs for
// one-shot runs (#352). It replaces the nil-approver fail-safe (which denies
// everything) with an exact-name allowlist, and nothing else changes: there is
// no prompt, no preview rendering, no grant store, and no session state.
//
// Authorization is by tool name ONLY. The preview is never parsed — it is
// model-influenced text — and the ApprovalKey is never parsed or compared,
// keeping the #341 rule that a colliding key can never transfer authorization
// across tools. The key is tested for emptiness and nothing else: a
// write_file or edit_file call with the empty key means the tool demanded a
// human (an agent instruction or harness configuration target, or a spelling
// it could not verify), the library's "always prompt" signal, and a headless run has no one to prompt, so it is denied even when
// the tool is named (#725), the same test the interactive approver makes.
//
// It never records a grant: an approval authorizes exactly the call in front of
// it, and the process exits at the end of the turn.
type headlessApprover struct {
	allow allowToolSet
	// notices receives one line per harness file denial; nil is silent.
	notices io.Writer
}

var (
	_ agent.Approver      = (*headlessApprover)(nil)
	_ agent.KeyedApprover = (*headlessApprover)(nil)
)

func newHeadlessApprover(allow allowToolSet) *headlessApprover {
	return &headlessApprover{allow: allow}
}

// headlessApproverFor returns the -allow-tool approver, or nil when nothing was
// authorized. A nil approver is the pre-#352 behavior: the runtime's fail-safe
// denies every gated call.
func headlessApproverFor(allow allowToolSet) *headlessApprover {
	if allow.empty() {
		return nil
	}
	return newHeadlessApprover(allow)
}

// withNotices sets the writer harness file denials are reported to (#725) and
// returns a. A nil receiver returns nil, so headlessApproverFor's "nothing
// authorized" result passes through unchanged.
func (a *headlessApprover) withNotices(w io.Writer) *headlessApprover {
	if a != nil {
		a.notices = w
	}
	return a
}

// Approve satisfies the plain contract by delegating; no key, same answer.
func (a *headlessApprover) Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error) {
	d, err := a.ApproveKeyed(ctx, call, preview, "")
	return d.Approved, err
}

// ApproveKeyed approves iff the exact tool name was named by -allow-tool and
// the call is not a harness file write (#725, #784), which it denies with one
// line to the notices writer, plus harnessReasonNotice when the preview has a
// reason line. A canceled context denies and returns the error so the run
// aborts, matching the interactive approver's cancellation semantics.
func (a *headlessApprover) ApproveKeyed(ctx context.Context, call provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	if err := ctx.Err(); err != nil {
		return agent.ApprovalDecision{}, err
	}
	if harnessFileCall(call.Function.Name, key) {
		if a.notices != nil {
			_, _ = fmt.Fprintf(a.notices, "golem: denied %s: harness file, -allow-tool does not cover it (%s)\n",
				call.Function.Name, agenttools.HarnessApprovalNotice)
			if hasHarnessReason(preview) {
				_, _ = fmt.Fprintln(a.notices, harnessReasonNotice)
			}
		}
		return agent.ApprovalDecision{}, nil
	}
	// ViaGrant stays false by construction: this decision came from a flag, not
	// from a session grant, and reporting otherwise would mislabel the run
	// record and the tool-result event.
	return agent.ApprovalDecision{Approved: a.allow.authorized(call.Function.Name)}, nil
}

// trackedHeadlessApprover wraps a headlessApprover for one turn so approved
// write calls record headless_allow_tool provenance on the turn's checkpoint
// journal without mutating the shared headlessApprover (ADR 0005).
type trackedHeadlessApprover struct {
	inner      *headlessApprover
	onDecision func(ctx context.Context, ev approvalEvent)
}

var (
	_ agent.Approver      = (*trackedHeadlessApprover)(nil)
	_ agent.KeyedApprover = (*trackedHeadlessApprover)(nil)
)

func (a *trackedHeadlessApprover) Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error) {
	d, err := a.ApproveKeyed(ctx, call, preview, "")
	return d.Approved, err
}

func (a *trackedHeadlessApprover) ApproveKeyed(ctx context.Context, call provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	d, err := a.inner.ApproveKeyed(ctx, call, preview, key)
	if err != nil {
		return d, err
	}
	// The dispatch observer records all unattended denials, including the
	// ones that never reach this approver. Only approvals need call scope.
	if d.Approved && a.onDecision != nil {
		mode := ""
		if call.Function.Name == "write_file" || call.Function.Name == "edit_file" {
			mode = agenttools.ApprovalModeHeadlessAllowTool
		}
		a.onDecision(ctx, approvalEvent{
			Call:         call,
			Approved:     d.Approved,
			ApprovalMode: mode,
		})
	}
	return d, nil
}
