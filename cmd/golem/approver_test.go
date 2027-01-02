package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

func newCall() provider.ToolCall {
	return provider.ToolCall{
		ID: "c1", Type: "function",
		Function: provider.ToolCallFunction{Name: "write_file"},
	}
}

func TestReplApproverApprovesOnYes(t *testing.T) {
	for _, in := range []string{"y\n", "yes\n", "Y\n"} {
		var out strings.Builder
		src := newScannerSource(strings.NewReader(in), &out)
		ap := newReplApprover(src, &out, false)
		d, err := ap.ApproveKeyed(context.Background(), newCall(), "--- a\n+old\n", tools.WriteClassApprovalKey)
		if err != nil || !d.Approved {
			t.Fatalf("input %q: d=%+v err=%v", in, d, err)
		}
		if !strings.Contains(out.String(), "Apply this change?") {
			t.Fatalf("prompt missing for %q:\n%s", in, out.String())
		}
		if !strings.Contains(out.String(), "+old") {
			t.Fatalf("diff not rendered for %q:\n%s", in, out.String())
		}
	}
}

func TestReplApproverDeniesOnNoEmptyEOF(t *testing.T) {
	for _, in := range []string{"n\n", "\n", ""} {
		var out strings.Builder
		src := newScannerSource(strings.NewReader(in), &out)
		ap := newReplApprover(src, &out, false)
		d, err := ap.ApproveKeyed(context.Background(), newCall(), "preview", tools.WriteClassApprovalKey)
		if err != nil || d.Approved {
			t.Fatalf("input %q must deny: d=%+v err=%v", in, d, err)
		}
	}
}

func TestReplApproverContextCancelAborts(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	var out strings.Builder
	src := newScannerSource(pr, &out)
	ap := newReplApprover(src, &out, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ok, err := ap.Approve(ctx, newCall(), "preview")
	if ok || err == nil {
		t.Fatalf("canceled approval must deny with error: ok=%v err=%v", ok, err)
	}
}

func TestApproverExecPromptNeutral(t *testing.T) {
	in := strings.NewReader("y\n")
	var out strings.Builder
	a := newReplApprover(newScannerSource(in, &out), &out, false)
	call := provider.ToolCall{Function: provider.ToolCallFunction{Name: "run_command"}}
	ok, err := a.Approve(context.Background(), call, "run command:\n  argv: go test\n")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	s := out.String()
	if !strings.Contains(s, "Run this command?") {
		t.Errorf("exec prompt should say 'Run this command?':\n%s", s)
	}
	if strings.Contains(s, "Apply this change?") {
		t.Error("exec call must not use the diff prompt")
	}
}

func TestApproverPlanPromptShowsLockPreview(t *testing.T) {
	in := strings.NewReader("y\n")
	var out strings.Builder
	a := newReplApprover(newScannerSource(in, &out), &out, false)
	call := provider.ToolCall{Function: provider.ToolCallFunction{Name: "submit_plan"}}
	ok, err := a.Approve(context.Background(), call, "Plan preview\n\nObjective\n  x\n")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	s := out.String()
	if !strings.Contains(s, "Plan preview") || !strings.Contains(s, "Lock this plan?") {
		t.Errorf("plan approval omitted preview or lock prompt:\n%s", s)
	}
	if strings.Contains(s, "Apply this change?") {
		t.Error("plan approval must not use the edit prompt")
	}
}

func TestApproverMCPPromptShowsRunTool(t *testing.T) {
	in := strings.NewReader("y\n")
	var out strings.Builder
	a := newReplApprover(newScannerSource(in, &out), &out, false)
	call := provider.ToolCall{Function: provider.ToolCallFunction{Name: "mcp__fs__read"}}
	ok, err := a.Approve(context.Background(), call, "mcp tool call:\n  args: {}\n")
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	s := out.String()
	if !strings.Contains(s, "Run this MCP tool?") {
		t.Errorf("mcp prompt should say 'Run this MCP tool?':\n%s", s)
	}
	if strings.Contains(s, "Apply this change?") {
		t.Error("mcp call must not use the diff prompt")
	}
}

func TestReplApproverColorRendersAnsi(t *testing.T) {
	var out strings.Builder
	src := newScannerSource(strings.NewReader("n\n"), &out)
	ap := newReplApprover(src, &out, true) // color on
	_, _ = ap.ApproveKeyed(context.Background(), newCall(), "+added\n-removed\n context\n", tools.WriteClassApprovalKey)
	s := out.String()
	if !strings.Contains(s, "\x1b[32m+added") {
		t.Fatalf("added line not green:\n%q", s)
	}
	if !strings.Contains(s, "\x1b[31m-removed") {
		t.Fatalf("removed line not red:\n%q", s)
	}
}

func TestApproverGrantPreviewNeutralizesTerminalControls(t *testing.T) {
	preview := "+safe\x1b[2J\u009b\r\b\t\u202e.go\n context\n"
	cases := []struct {
		name  string
		call  provider.ToolCall
		key   string
		color bool
	}{
		{name: "diff", call: newCall(), key: tools.WriteClassApprovalKey, color: true},
		{name: "exec", call: execCall(), key: "exec:abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			grants := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, tc.color)
			ap.grants = grants
			d, err := ap.ApproveKeyed(context.Background(), tc.call, preview, tc.key)
			if err != nil || !d.Approved {
				t.Fatalf("ApproveKeyed: d=%+v err=%v", d, err)
			}

			got := out.String()
			// containment: TERM-PREVIEW
			for _, raw := range []string{"\x1b[2J", "\u009b", "\r", "\b", "\t", "\u202e"} {
				if strings.Contains(got, raw) {
					t.Fatalf("approval output retained terminal control %q: %q", raw, got)
				}
			}
			for _, escaped := range []string{`\x1b`, `\u009b`, `\r`, `\b`, `\t`, `\u202e`} {
				if !strings.Contains(got, escaped) {
					t.Fatalf("approval output omitted visible escape %q: %q", escaped, got)
				}
			}
		})
	}
}

// stubAnswerSource scripts ReadAnswer; every other lineSource method is inert.
type stubAnswerSource struct {
	line string
	ok   bool
	err  error
}

func (s *stubAnswerSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *stubAnswerSource) ReadAnswer(context.Context, string) (string, bool, error) {
	return s.line, s.ok, s.err
}
func (s *stubAnswerSource) RecordGoal(string)  {}
func (s *stubAnswerSource) IdleDisplay(string) {}
func (s *stubAnswerSource) Close() error       { return nil }

func TestReplApproverMapsInterruptToCanceled(t *testing.T) {
	// The editor's Ctrl-C sentinel is normalized at the approval boundary so
	// every caller classifies one shared error. Leaking errInterrupted would
	// make runOnce render "error: interrupted" and the Agentflow author skip
	// its errPlannerInterrupted mapping.
	var out strings.Builder
	ap := newReplApprover(&stubAnswerSource{err: errInterrupted}, &out, false)
	ok, err := ap.Approve(context.Background(), newCall(), "preview")
	if ok {
		t.Fatal("interrupted approval must deny")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if errors.Is(err, errInterrupted) {
		t.Fatalf("err = %v: the editor sentinel must not leak past the approver", err)
	}
}

func TestReplApproverFlushesPendingMarkdownBeforePreview(t *testing.T) {
	var out strings.Builder
	r := newRenderer(&out, true, 4, nil, false)
	if err := r.OnToken(context.Background(), agent.TokenEvent{Content: "```go\npart"}); err != nil {
		t.Fatalf("OnToken: %v", err)
	}

	ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, true)
	ap.beforeWrite = r.breakLine
	if _, err := ap.ApproveKeyed(context.Background(), newCall(), "+added\n", tools.WriteClassApprovalKey); err != nil {
		t.Fatalf("ApproveKeyed: %v", err)
	}

	got := out.String()
	wantOrder := "\x1b[36mpart\x1b[0m\n\x1b[32m+added\x1b[0m\n"
	if !strings.Contains(got, wantOrder) {
		t.Fatalf("pending Markdown did not flush before neutral diff output: %q", got)
	}
}

// A renderer flush that fails before the question means the question is never
// shown: the approver returns errConsentNotShown, so the REPL ends instead of
// reading the "y" typed for it as a goal, and it reads no answer. A call a
// session grant covers asks no question, so the same failure is an ordinary
// error: the tool does not run, the turn aborts and the session goes on.
func TestReplApproverBeforeWriteFailureIsNotShown(t *testing.T) {
	flushFailed := errors.New("flush failed")
	t.Run("ungranted", func(t *testing.T) {
		in := &countingReader{r: strings.NewReader("y\n")}
		var out strings.Builder
		ap := newReplApprover(newScannerSource(in, &out), &out, false)
		ap.grants = newApprovalGrants()
		ap.beforeWrite = func() error { return flushFailed }
		d, err := ap.ApproveKeyed(context.Background(), newCall(), "preview", tools.WriteClassApprovalKey)
		if d.Approved || !errors.Is(err, errConsentNotShown) {
			t.Fatalf("ApproveKeyed = %+v, %v; want a denial with errConsentNotShown", d, err)
		}
		if n := in.reads.Load(); n != 0 {
			t.Errorf("stdin reads = %d, want 0", n)
		}
	})
	t.Run("covered by a session grant", func(t *testing.T) {
		var out strings.Builder
		ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
		ap.grants = newApprovalGrants()
		ap.grants.grant(grantScopeFiles, tools.WriteClassApprovalKey)
		ap.beforeWrite = func() error { return flushFailed }
		d, err := ap.ApproveKeyed(context.Background(), newCall(), "preview", tools.WriteClassApprovalKey)
		if d.Approved || !errors.Is(err, flushFailed) || errors.Is(err, errConsentNotShown) {
			t.Fatalf("ApproveKeyed = %+v, %v; want a denial with the plain flush error", d, err)
		}
	})
}

func TestReplApproverWritesThroughRendererCursor(t *testing.T) {
	var out strings.Builder
	r := newRenderer(&out, false, 4, nil, false)
	src := newScannerSource(strings.NewReader("n\n"), &out)
	ap := newReplApprover(src, r.rawWriter(), false)
	ap.beforeWrite = r.breakLine
	if d, err := ap.ApproveKeyed(context.Background(), newCall(), "preview", tools.WriteClassApprovalKey); err != nil || d.Approved {
		t.Fatalf("ApproveKeyed: d=%+v err=%v", d, err)
	}
	if err := r.OnToolResult(context.Background(), agent.ToolResultEvent{
		Call:   newCall(),
		Result: agent.ToolResult{IsError: true, Content: "tool call denied by approver"},
	}); err != nil {
		t.Fatalf("OnToolResult: %v", err)
	}

	if got := out.String(); !strings.Contains(got, "Apply this change? [y/N] \n< error\n") {
		t.Fatalf("tool result did not observe the approver cursor: %q", got)
	}
}

// promptFatalSource fails the test if the approver prompts at all.
type promptFatalSource struct{ t *testing.T }

func (s *promptFatalSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *promptFatalSource) ReadAnswer(context.Context, string) (string, bool, error) {
	s.t.Fatal("prompted despite a session grant")
	return "", false, nil
}
func (s *promptFatalSource) RecordGoal(string)  {}
func (s *promptFatalSource) IdleDisplay(string) {}
func (s *promptFatalSource) Close() error       { return nil }

func execCall() provider.ToolCall {
	return provider.ToolCall{ID: "c1", Type: "function",
		Function: provider.ToolCallFunction{Name: "run_command"}}
}

func TestApproverGrantHitSkipsPrompt(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec:abc")
	ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc")
	if err != nil || !d.Approved {
		t.Fatalf("granted key must auto-approve: d=%+v err=%v", d, err)
	}
	if !d.ViaGrant {
		t.Fatal("a grant hit must report ViaGrant for record attribution")
	}
	s := out.String()
	if !strings.Contains(s, "argv: go test") {
		t.Fatalf("auto-approval must still render the preview:\n%s", s)
	}
	if !strings.Contains(s, "auto-approved (session grant)") {
		t.Fatalf("auto-approval must announce itself:\n%s", s)
	}
}

func TestApproverAlwaysAnswerGrantsKey(t *testing.T) {
	for _, in := range []string{"a\n", "A\n", "always\n"} {
		var out strings.Builder
		g := newApprovalGrants()
		ap := newReplApprover(newScannerSource(strings.NewReader(in), &out), &out, false)
		ap.grants = g
		d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview", "exec:abc")
		if err != nil || !d.Approved {
			t.Fatalf("input %q must approve: d=%+v err=%v", in, d, err)
		}
		if d.ViaGrant {
			t.Fatalf("input %q: a prompted approval is not ViaGrant: %+v", in, d)
		}
		if !g.granted(grantScopeExec, "exec:abc") {
			t.Fatalf("input %q must store the grant under the exec scope", in)
		}
		if !strings.Contains(out.String(), "Run this command? [y/N/a=always this command] ") {
			t.Fatalf("grantable exec prompt must offer a:\n%s", out.String())
		}
	}
}

func TestApproverDifferentKeyPrompts(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec:aaa")
	ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview", "exec:bbb")
	if err != nil || d.Approved {
		t.Fatalf("an ungranted key must prompt and here deny: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "Run this command? [y/N/a=always this command] ") {
		t.Fatalf("prompt missing for ungranted key:\n%s", out.String())
	}
}

func TestApproverYesAnswerCarriesNoGrant(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	ap := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview", "exec:abc")
	if err != nil || !d.Approved {
		t.Fatalf("y must approve: d=%+v err=%v", d, err)
	}
	if d.ViaGrant {
		t.Fatalf("plain y must not carry grant provenance: %+v", d)
	}
	if g.granted(grantScopeExec, "exec:abc") {
		t.Fatal("plain y must not store a grant")
	}
}

func TestApproverWriteClassGrantCoversBothTools(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	src := newScannerSource(strings.NewReader("a\n"), &out)
	ap := newReplApprover(src, &out, false)
	ap.grants = g
	// "a" on a write_file prompt...
	d, err := ap.ApproveKeyed(context.Background(), newCall(), "+new\n", tools.WriteClassApprovalKey)
	if err != nil || !d.Approved {
		t.Fatalf("a on write prompt: d=%+v err=%v", d, err)
	}
	// ...must silence the edit_file prompt too (same scope + class key).
	editCall := provider.ToolCall{ID: "c2", Type: "function",
		Function: provider.ToolCallFunction{Name: "edit_file"}}
	ap2 := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap2.grants = g
	d, err = ap2.ApproveKeyed(context.Background(), editCall, "-old\n+new\n", tools.WriteClassApprovalKey)
	if err != nil || !d.Approved || !d.ViaGrant {
		t.Fatalf("class grant must cover edit_file: d=%+v err=%v", d, err)
	}
}

func TestApproverScopeAllowlistBlocksKeyCollision(t *testing.T) {
	// D12 adversarial case: a tool OUTSIDE the allowlist presents the
	// write-class key while that key is granted. Scope comes from the tool
	// name, never the key, so it must prompt — and "a" must deny.
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeFiles, tools.WriteClassApprovalKey)
	ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
	ap.grants = g
	call := provider.ToolCall{ID: "c1", Type: "function",
		Function: provider.ToolCallFunction{Name: "evil_tool"}}
	d, err := ap.ApproveKeyed(context.Background(), call, "preview", tools.WriteClassApprovalKey)
	if err != nil || d.Approved {
		t.Fatalf("unlisted tool with a colliding key must prompt and deny here: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "Apply this change? [y/N] ") {
		t.Fatalf("unlisted tool must get the ungrantable prompt:\n%s", out.String())
	}
}

func TestApproverMCPAndPlanNeverGrantable(t *testing.T) {
	cases := []struct {
		name, question string
	}{
		{"mcp__fs__read", "Run this MCP tool? [y/N] "},
		{"submit_plan", "Lock this plan? [y/N] "},
	}
	for _, tc := range cases {
		var out strings.Builder
		g := newApprovalGrants()
		// Adversarial: a non-empty key AND a pre-existing grant for it under
		// every scope. The allowlist must refuse regardless.
		g.grant(grantScopeExec, "exec:evil")
		g.grant(grantScopeFiles, "exec:evil")
		ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
		ap.grants = g
		call := provider.ToolCall{ID: "c1", Type: "function",
			Function: provider.ToolCallFunction{Name: tc.name}}
		d, err := ap.ApproveKeyed(context.Background(), call, "preview", "exec:evil")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if d.Approved {
			t.Fatalf("%s: excluded class auto-approved or accepted a", tc.name)
		}
		if !strings.Contains(out.String(), tc.question) {
			t.Fatalf("%s: prompt must stay %q:\n%s", tc.name, tc.question, out.String())
		}
	}
}

func startCall() provider.ToolCall {
	return provider.ToolCall{ID: "s1", Type: "function",
		Function: provider.ToolCallFunction{Name: "start_command"}}
}

func stopCall() provider.ToolCall {
	return provider.ToolCall{ID: "s2", Type: "function",
		Function: provider.ToolCallFunction{Name: "stop_command"}}
}

func TestApproverStartPromptOffersExactCommandGrant(t *testing.T) {
	// #346: start_command gets its own prompt with the one-time and
	// "always this exact background command" choices, and "a" stores the
	// exec-bg key under the exec scope.
	var out strings.Builder
	g := newApprovalGrants()
	ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), startCall(),
		"start background command:\n  argv: sleep 30\n", "exec-bg:v1:abc")
	if err != nil || !d.Approved {
		t.Fatalf("a must approve: d=%+v err=%v", d, err)
	}
	if d.ViaGrant {
		t.Fatalf("a prompted approval is not ViaGrant: %+v", d)
	}
	if !g.granted(grantScopeExec, "exec-bg:v1:abc") {
		t.Fatal("a must store the exec-bg key under the exec scope")
	}
	s := out.String()
	if !strings.Contains(s, "Start this background command? [y/N/a=always this command] ") {
		t.Fatalf("start prompt must offer the exact-command grant:\n%s", s)
	}
	if !strings.Contains(s, "argv: sleep 30") {
		t.Fatalf("start approval must render the preview:\n%s", s)
	}
	for _, wrong := range []string{"Run this command?", "Apply this change?"} {
		if strings.Contains(s, wrong) {
			t.Fatalf("start_command must not reuse the %q prompt:\n%s", wrong, s)
		}
	}
}

func TestApproverStartGrantAutoApprovesSameKey(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec-bg:v1:abc")
	ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), startCall(),
		"start background command:\n  argv: sleep 30\n", "exec-bg:v1:abc")
	if err != nil || !d.Approved || !d.ViaGrant {
		t.Fatalf("granted start key must auto-approve ViaGrant: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "auto-approved (session grant)") {
		t.Fatalf("auto-approval must announce itself:\n%s", out.String())
	}
}

func TestApproverStartDifferentKeyPrompts(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec-bg:v1:aaa")
	ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), startCall(), "preview", "exec-bg:v1:bbb")
	if err != nil || d.Approved {
		t.Fatalf("an ungranted start key must prompt and here deny: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "Start this background command? [y/N/a=always this command] ") {
		t.Fatalf("prompt missing for ungranted start key:\n%s", out.String())
	}
}

func TestApproverStartNilGrantsKeepsPlainPrompt(t *testing.T) {
	var out strings.Builder
	ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
	// grants nil: no grant path. "a" must deny; the prompt must not offer it.
	d, err := ap.ApproveKeyed(context.Background(), startCall(), "preview", "exec-bg:v1:abc")
	if err != nil || d.Approved {
		t.Fatalf("nil grants must keep per-invocation prompting: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "Start this background command? [y/N] ") {
		t.Fatalf("nil-grants start prompt must not offer a:\n%s", out.String())
	}
}

func TestApproverStopNeverGrantable(t *testing.T) {
	// Adversarial: grants exist for the presented key under every scope, and a
	// non-empty key is passed (the real stop ApprovalKey is empty — structural
	// refusal must not depend on that). "a" must deny and the prompt must
	// never show a grant legend.
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec-bg:v1:evil")
	g.grant(grantScopeFiles, "exec-bg:v1:evil")
	ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), stopCall(),
		"stop background command:\n  handle: bg-1\n", "exec-bg:v1:evil")
	if err != nil {
		t.Fatalf("ApproveKeyed: %v", err)
	}
	if d.Approved {
		t.Fatalf("stop_command auto-approved or accepted a: %+v", d)
	}
	s := out.String()
	if !strings.Contains(s, "Stop this background command? [y/N] ") {
		t.Fatalf("stop prompt must stay yes/no only:\n%s", s)
	}
	if strings.Contains(s, "a=always") {
		t.Fatalf("stop prompt must never offer a grant legend:\n%s", s)
	}
}

func TestApproverStopYesApprovesOnceWithoutStoringGrant(t *testing.T) {
	// The real wiring: stop's ApprovalKey is "" so grantable is structurally
	// false; "y" approves this one call and nothing is stored.
	var out strings.Builder
	g := newApprovalGrants()
	ap := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	ap.grants = g
	d, err := ap.ApproveKeyed(context.Background(), stopCall(),
		"stop background command:\n  handle: bg-1\n", "")
	if err != nil || !d.Approved {
		t.Fatalf("y must approve the stop: d=%+v err=%v", d, err)
	}
	if g.count() != 0 {
		t.Fatalf("stop approval must store no grant, count = %d", g.count())
	}
	if !strings.Contains(out.String(), "handle: bg-1") {
		t.Fatalf("stop approval must render the preview:\n%s", out.String())
	}
}

func TestApproverBackgroundPreviewsNeutralizeTerminalControls(t *testing.T) {
	preview := "background command:\x1b[2J\u009b\r\u202e\n  argv: x\n"
	cases := []struct {
		name string
		call provider.ToolCall
		key  string
	}{
		{name: "start", call: startCall(), key: "exec-bg:v1:abc"},
		{name: "stop", call: stopCall(), key: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			ap := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
			ap.grants = newApprovalGrants()
			d, err := ap.ApproveKeyed(context.Background(), tc.call, preview, tc.key)
			if err != nil || !d.Approved {
				t.Fatalf("ApproveKeyed: d=%+v err=%v", d, err)
			}
			got := out.String()
			// containment: TERM-PREVIEW
			for _, raw := range []string{"\x1b[2J", "\u009b", "\r", "\u202e"} {
				if strings.Contains(got, raw) {
					t.Fatalf("%s approval retained terminal control %q: %q", tc.name, raw, got)
				}
			}
			for _, escaped := range []string{`\x1b`, `\u009b`, `\r`, `\u202e`} {
				if !strings.Contains(got, escaped) {
					t.Fatalf("%s approval omitted visible escape %q: %q", tc.name, escaped, got)
				}
			}
		})
	}
}

func TestApproverNilGrantsKeepsLegacyPrompt(t *testing.T) {
	var out strings.Builder
	ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
	// grants nil: the agentflow-author construction. "a" must deny, prompt [y/N].
	d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview", "exec:abc")
	if err != nil || d.Approved {
		t.Fatalf("nil grants must keep per-invocation prompting: d=%+v err=%v", d, err)
	}
	if !strings.Contains(out.String(), "Run this command? [y/N] ") {
		t.Fatalf("nil-grants prompt must not offer a:\n%s", out.String())
	}
}

func verifyToolCall() provider.ToolCall {
	return provider.ToolCall{
		ID: "v1", Type: "function",
		Function: provider.ToolCallFunction{Name: verifyToolName},
	}
}

func TestGrantScopeGivesVerificationItsOwnNamespace(t *testing.T) {
	scope := grantScope(verifyToolName)
	if scope == "" {
		t.Fatal("verify_command must be grantable")
	}
	if scope == grantScope("run_command") || scope == grantScope("write_file") {
		t.Fatalf("verify scope %q must differ from the exec and files scopes", scope)
	}
	if scope != grantScopeVerify {
		t.Fatalf("scope = %q, want %q", scope, grantScopeVerify)
	}
}

// TestVerifyGrantsDoNotCrossAuthorize is the security pin: a grant is
// authorized by (scope, key), and scope comes from the TOOL NAME, so even an
// identical key cannot move authorization between verification and command
// execution in either direction.
func TestVerifyGrantsDoNotCrossAuthorize(t *testing.T) {
	const sharedKey = "identical-structural-key"
	cases := []struct {
		name          string
		grantedTool   string
		attemptedTool string
	}{
		{"verify grant does not authorize run_command", verifyToolName, "run_command"},
		{"verify grant does not authorize start_command", verifyToolName, "start_command"},
		{"exec grant does not authorize verification", "run_command", verifyToolName},
		{"files grant does not authorize verification", "write_file", verifyToolName},
		{"verify grant does not authorize write_file", verifyToolName, "write_file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			grants := newApprovalGrants()
			grants.grant(grantScope(tc.grantedTool), sharedKey)
			if tc.grantedTool == verifyToolName {
				// ADR 0006 §1c: post-write verification no longer holds session grants.
				if grants.granted(grantScopeVerify, sharedKey) {
					t.Fatal("verify scope must not store a session grant")
				}
			} else if !grants.granted(grantScope(tc.grantedTool), sharedKey) {
				t.Fatal("fixture invalid: the grant was not stored")
			}
			// containment: GRANT-VERIFY-PARTITION
			if grants.granted(grantScope(tc.attemptedTool), sharedKey) {
				t.Fatalf("a %s grant must not authorize %s", tc.grantedTool, tc.attemptedTool)
			}
		})
	}
}

func TestReplApproverVerifyPromptIsPlainAndGrantable(t *testing.T) {
	var out strings.Builder
	src := newScannerSource(strings.NewReader("y\n"), &out)
	ap := newReplApprover(src, &out, false)
	ap.grants = newApprovalGrants()

	preview := "post-write verification command:\n  argv:    go test ./...\n"
	d, err := ap.ApproveKeyed(context.Background(), verifyToolCall(), preview, "verify:v3:abc")
	if err != nil || !d.Approved {
		t.Fatalf("approve: d=%+v err=%v", d, err)
	}
	rendered := out.String()
	if !strings.Contains(rendered, "go test ./...") {
		t.Fatalf("verify preview must render the command:\n%s", rendered)
	}
	if strings.Contains(rendered, "Apply this change?") {
		t.Fatalf("verification must not use the diff/edit prompt:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Run this verification command? [y/N] ") {
		t.Fatalf("verification prompt must be [y/N] without a grant legend (ADR 0006 §1c):\n%s", rendered)
	}
	if strings.Contains(rendered, "a=always") {
		t.Fatalf("verification prompt must not offer a reusable grant:\n%s", rendered)
	}
}

func TestReplApproverVerifyGrantAutoApprovesTheSameCommandOnly(t *testing.T) {
	// ADR 0006 §1c: post-write verification no longer offers a reusable grant;
	// answering "a" is refused and stores nothing, and each verification prompts fresh.
	var out strings.Builder
	src := newScannerSource(strings.NewReader("a\n"), &out)
	ap := newReplApprover(src, &out, false)
	ap.grants = newApprovalGrants()

	if d, err := ap.ApproveKeyed(context.Background(), verifyToolCall(), "preview", "verify:v3:abc"); err != nil || d.Approved {
		t.Fatalf("a answer on verify must be refused: d=%+v err=%v", d, err)
	}
	if ap.grants.count() != 0 {
		t.Fatalf("verify must store no grant, count=%d", ap.grants.count())
	}

	// Approving once with y still stores nothing; the next call prompts fresh and EOF denies.
	ap.src = newScannerSource(strings.NewReader("y\n"), &out)
	d, err := ap.ApproveKeyed(context.Background(), verifyToolCall(), "preview", "verify:v3:abc")
	if err != nil || !d.Approved || d.ViaGrant {
		t.Fatalf("y answer must approve once without ViaGrant: d=%+v err=%v", d, err)
	}
	if ap.grants.count() != 0 {
		t.Fatalf("y answer stored a grant, count=%d", ap.grants.count())
	}

	ap.src = newScannerSource(strings.NewReader(""), &out)
	d, err = ap.ApproveKeyed(context.Background(), verifyToolCall(), "preview", "verify:v3:abc")
	if err != nil || d.Approved {
		t.Fatalf("second verify call must prompt fresh (EOF denies): d=%+v err=%v", d, err)
	}
}

func TestVerifyGrantsAreClearedWithTheSession(t *testing.T) {
	// ADR 0006 §1c: the grant store never accepts or lists verify grants.
	grants := newApprovalGrants()
	if id := grants.grantWithLabel(grantScopeVerify, "verify:v3:abc", "verification command"); id != "" {
		t.Fatalf("verify grant returned id %q, want empty", id)
	}
	if grants.count() != 0 || grants.granted(grantScopeVerify, "verify:v3:abc") || len(grants.list()) != 0 {
		t.Fatalf("grant store must hold no verify grant: count=%d list=%+v", grants.count(), grants.list())
	}
}

// egressFinding is a normalized egress finding as the pipeline stamps it.
func egressFinding(rule string, risk int, label string) agent.Finding {
	return agent.Finding{Interceptor: "egress", Rule: rule, Verdict: agent.VerdictTag, Risk: risk,
		Hook: agent.HookToolCall, Target: agent.TargetToolCall, Detail: label}
}

// currentReport is a report whose cumulative history is exactly the current
// call's findings, at the classifier's configured weight for that class.
func currentReport(f agent.Finding) agent.RiskReport {
	return agent.RiskReport{Score: f.Risk, Findings: []agent.Finding{f}, CurrentToolCallFindings: []agent.Finding{f}}
}

func TestRiskLine(t *testing.T) {
	network := egressFinding("network", 20, "curl")
	cases := []struct {
		name string
		risk agent.RiskReport
		want string
	}{
		{"empty", agent.RiskReport{}, ""},
		{"finding", agent.RiskReport{Score: 10, Findings: []agent.Finding{{Interceptor: "typoglycemia", Rule: "weak_phrase", Risk: 10}}}, "interceptor risk 10"},
		{"zero-risk finding still shows", agent.RiskReport{Score: 0, Findings: []agent.Finding{{Interceptor: "x", Rule: "r"}}}, "interceptor risk 0"},
		{"current network", currentReport(network), "interceptor risk 20 · egress: network (curl)"},
		{"current privileged", currentReport(egressFinding("privileged", 20, "sudo")), "interceptor risk 20 · egress: privileged (sudo)"},
		{"current package-manager", currentReport(egressFinding("package-manager", 10, "go get")), "interceptor risk 10 · egress: package-manager (go get)"},
		{"current interpreter at zero", currentReport(egressFinding("interpreter", 0, "python3")), "interceptor risk 0 · egress: interpreter (python3)"},
		{"current unknown quoted label", currentReport(egressFinding("unknown", 10, `"frob"`)), `interceptor risk 10 · egress: unknown ("frob")`},
		{"history only, current clean", agent.RiskReport{Score: 20, Findings: []agent.Finding{network}}, "interceptor risk 20"},
		{"history only, current clean but empty slice", agent.RiskReport{Score: 20, Findings: []agent.Finding{network}, CurrentToolCallFindings: []agent.Finding{}}, "interceptor risk 20"},
		{"current has a non-egress finding only", agent.RiskReport{Score: 30, Findings: []agent.Finding{{Interceptor: "invariants", Rule: "protected_path", Risk: 30}},
			CurrentToolCallFindings: []agent.Finding{{Interceptor: "invariants", Rule: "protected_path", Risk: 30, Hook: agent.HookToolCall, Target: agent.TargetToolCall}}}, "interceptor risk 30"},
		{"current egress on the wrong hook", currentReport(agent.Finding{Interceptor: "egress", Rule: "network", Risk: 20, Hook: agent.HookInput, Target: agent.TargetToolCall, Detail: "curl"}), "interceptor risk 20"},
		{"current egress on the wrong target", currentReport(agent.Finding{Interceptor: "egress", Rule: "network", Risk: 20, Hook: agent.HookToolCall, Target: agent.TargetMessage, Detail: "curl"}), "interceptor risk 20"},
		{"current egress with an unknown class", currentReport(egressFinding("exfiltration", 20, "curl")), "interceptor risk 20"},
		{"current egress after a non-egress finding", agent.RiskReport{Score: 50, Findings: []agent.Finding{{Interceptor: "x", Rule: "r", Risk: 30}, network},
			CurrentToolCallFindings: []agent.Finding{{Interceptor: "x", Rule: "r", Risk: 30, Hook: agent.HookToolCall, Target: agent.TargetToolCall}, network}}, "interceptor risk 50 · egress: network (curl)"},
		{"label newline is flattened", currentReport(egressFinding("unknown", 10, "a\nb")), "interceptor risk 10 · egress: unknown (a b)"},
		{"label carriage return is flattened", currentReport(egressFinding("unknown", 10, "a\rb")), "interceptor risk 10 · egress: unknown (a b)"},
		{"label escape is neutralized", currentReport(egressFinding("unknown", 10, "\x1b[2Jfrob")), `interceptor risk 10 · egress: unknown (\x1b[2Jfrob)`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := riskLine(tc.risk); got != tc.want {
				t.Fatalf("riskLine = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestApproverEgressBadgeBetweenPreviewAndQuestion pins the exact prompt
// bytes with a badge: preview, score plus badge on one line, question.
func TestApproverEgressBadgeBetweenPreviewAndQuestion(t *testing.T) {
	var out strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	d, err := a.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: curl https://x\n", "exec:abc", currentReport(egressFinding("network", 20, "curl")))
	if err != nil || !d.Approved {
		t.Fatalf("d=%+v err=%v", d, err)
	}
	want := "run command:\n  argv: curl https://x\ninterceptor risk 20 · egress: network (curl)\nRun this command? [y/N] "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// TestApproverGrantHitShowsEgressBadge: a grant-covered exec call still shows
// the badge, before the auto-approval line (the #420 tripwire shape).
func TestApproverGrantHitShowsEgressBadge(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec:abc")
	ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap.grants = g
	d, err := ap.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: git push\n", "exec:abc", currentReport(egressFinding("network", 20, "git push")))
	if err != nil || !d.Approved || !d.ViaGrant {
		t.Fatalf("granted key must auto-approve: d=%+v err=%v", d, err)
	}
	want := "run command:\n  argv: git push\ninterceptor risk 20 · egress: network (git push)\nauto-approved (session grant)\n"
	if out.String() != want {
		t.Fatalf("grant-hit output = %q, want %q", out.String(), want)
	}
}

// TestApproverStartPromptShowsEgressBadge: start_command keeps its own
// question; the badge comes from the current-call carrier, whatever the
// call ID.
func TestApproverStartPromptShowsEgressBadge(t *testing.T) {
	var out strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	call := startCall()
	call.ID = ""
	if _, err := a.ApproveWithRisk(context.Background(), call, "start background command:\n  argv: npm run dev\n", "exec-bg:v2:abc", currentReport(egressFinding("package-manager", 10, "npm"))); err != nil {
		t.Fatal(err)
	}
	want := "start background command:\n  argv: npm run dev\ninterceptor risk 10 · egress: package-manager (npm)\nStart this background command? [y/N] "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// TestApproverCurrentCleanKeepsHistoryLineOnly: an earlier call's egress
// finding in the cumulative history renders the #514 score line only.
func TestApproverCurrentCleanKeepsHistoryLineOnly(t *testing.T) {
	var out strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	history := agent.RiskReport{Score: 20, Findings: []agent.Finding{egressFinding("network", 20, "curl")}}
	if _, err := a.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc", history); err != nil {
		t.Fatal(err)
	}
	want := "run command:\n  argv: go test\ninterceptor risk 20\nRun this command? [y/N] "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// TestApproverBadgePerClassDenied pins every class through a denied prompt,
// where the trailing newline after the question is part of the bytes.
func TestApproverBadgePerClassDenied(t *testing.T) {
	for _, tc := range []struct {
		rule  string
		risk  int
		label string
		want  string
	}{
		{"privileged", 20, "sudo", "interceptor risk 20 · egress: privileged (sudo)"},
		{"network", 20, "curl via bash -c", "interceptor risk 20 · egress: network (curl via bash -c)"},
		{"package-manager", 10, "python3 -m pip", "interceptor risk 10 · egress: package-manager (python3 -m pip)"},
		{"interpreter", 0, "bash", "interceptor risk 0 · egress: interpreter (bash)"},
		{"unknown", 10, `"env" unsupported form`, `interceptor risk 10 · egress: unknown ("env" unsupported form)`},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			var out strings.Builder
			a := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
			d, err := a.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: x\n", "exec:abc", currentReport(egressFinding(tc.rule, tc.risk, tc.label)))
			if err != nil || d.Approved {
				t.Fatalf("d=%+v err=%v", d, err)
			}
			want := "run command:\n  argv: x\n" + tc.want + "\nRun this command? [y/N] \n"
			if out.String() != want {
				t.Fatalf("prompt = %q, want %q", out.String(), want)
			}
		})
	}
}

func weakPhraseReport() agent.RiskReport {
	return agent.RiskReport{Score: 10, Findings: []agent.Finding{{Interceptor: "typoglycemia", Rule: "weak_phrase", Risk: 10}}}
}

// TestApproverRiskLineBetweenPreviewAndQuestion pins the exact prompt bytes
// with a report: preview, risk line, question.
func TestApproverRiskLineBetweenPreviewAndQuestion(t *testing.T) {
	var out strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	d, err := a.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc", weakPhraseReport())
	if err != nil || !d.Approved {
		t.Fatalf("d=%+v err=%v", d, err)
	}
	want := "run command:\n  argv: go test\ninterceptor risk 10\nRun this command? [y/N] "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// TestApproverEmptyReportKeepsPromptBytes: without findings the prompt is
// byte-identical to the pre-#514 prompt, through both entry points.
func TestApproverEmptyReportKeepsPromptBytes(t *testing.T) {
	const want = "run command:\n  argv: go test\nRun this command? [y/N] "
	var keyed strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &keyed), &keyed, false)
	if _, err := a.ApproveKeyed(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc"); err != nil {
		t.Fatal(err)
	}
	if keyed.String() != want {
		t.Fatalf("ApproveKeyed prompt = %q, want %q", keyed.String(), want)
	}
	var risk strings.Builder
	b := newReplApprover(newScannerSource(strings.NewReader("y\n"), &risk), &risk, false)
	if _, err := b.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc", agent.RiskReport{}); err != nil {
		t.Fatal(err)
	}
	if risk.String() != want {
		t.Fatalf("ApproveWithRisk prompt = %q, want %q", risk.String(), want)
	}
}

// TestApproverGrantHitShowsRiskLine: a grant-covered call still shows the
// score, before the auto-approval line (#439's badge takes the same slot).
func TestApproverGrantHitShowsRiskLine(t *testing.T) {
	var out strings.Builder
	g := newApprovalGrants()
	g.grant(grantScopeExec, "exec:abc")
	ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap.grants = g
	d, err := ap.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc", weakPhraseReport())
	if err != nil || !d.Approved || !d.ViaGrant {
		t.Fatalf("granted key must auto-approve: d=%+v err=%v", d, err)
	}
	want := "run command:\n  argv: go test\ninterceptor risk 10\nauto-approved (session grant)\n"
	if out.String() != want {
		t.Fatalf("grant-hit output = %q, want %q", out.String(), want)
	}
}

// TestApproverZeroScoreFindingStillPrintsThroughPrompt drives the call-site
// guard, not just riskLine: a report whose only finding carries no risk must
// still surface at the prompt, so a guard on the score would go red here.
func TestApproverZeroScoreFindingStillPrintsThroughPrompt(t *testing.T) {
	var out strings.Builder
	a := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	risk := agent.RiskReport{Score: 0, Findings: []agent.Finding{{Interceptor: "x", Rule: "r"}}}
	if _, err := a.ApproveWithRisk(context.Background(), execCall(), "run command:\n  argv: go test\n", "exec:abc", risk); err != nil {
		t.Fatal(err)
	}
	want := "run command:\n  argv: go test\ninterceptor risk 0\nRun this command? [y/N] "
	if out.String() != want {
		t.Fatalf("prompt = %q, want %q", out.String(), want)
	}
}

// previewPayload is the control-laden content shared by the real-producer
// tests below: OSC 52, BEL, a UTF-8 C1 CSI, CR, BS and DEL.
const previewPayload = "\x1b]52;c;cHduZWQ=\a\u009b\r\b\x7f"

// previewPayloadInert is previewPayload as the approver must show it: every
// control a visible escape, written as literal text.
const previewPayloadInert = `\x1b]52;c;cHduZWQ=\a\u009b\r\b\x7f`

// runCall drives one scripted tool call through the real Golem orchestrator
// factory with the given approver.
func (f *fixture) runCall(t *testing.T, ap agent.Approver, name string, args any) agent.Result {
	t.Helper()
	caller := &scriptCaller{responses: []agent.ModelResult{
		call(name, args),
		{Response: provider.ChatResponse{Content: "done", Done: true}},
	}}
	res, err := f.runWith(t, caller, ap, 2)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// assertNoActiveControls fails when got holds any byte or rune a terminal
// would act on: ESC, CR, BS, DEL, or a U+009B (as UTF-8 or as a raw byte).
func assertNoActiveControls(t *testing.T, got string) {
	t.Helper()
	for _, raw := range []string{"\x1b", "\r", "\b", "\x7f", "\u009b", "\x9b"} {
		if strings.Contains(got, raw) {
			t.Fatalf("approval output carries active control %q:\n%q", raw, got)
		}
	}
}

func TestRealWritePreviewReachesApproverInert(t *testing.T) {
	const (
		path = "pv\x1b[31m.txt"
		want = "new file: \"pv\\x1b[31m.txt\"\n+" + previewPayloadInert + "\n"
	)
	args := map[string]string{"path": path, "content": previewPayload}
	for _, color := range []bool{false, true} {
		name := "color off"
		if color {
			name = "color on"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{})
			var out strings.Builder
			ap := newReplApprover(newScannerSource(strings.NewReader("N\n"), &out), &out, color)
			ap.grants = f.Grants
			res := f.runCall(t, ap, "write_file", args)
			if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Denied || res.ToolCalls[0].Invoked {
				t.Fatalf("N must deny the write: %+v", res.ToolCalls)
			}
			got := out.String()
			if color {
				// Only the CLI's own diff coloring may remain; user data may not.
				for _, own := range []string{"\x1b[32m", "\x1b[31m", "\x1b[0m"} {
					got = strings.ReplaceAll(got, own, "")
				}
			}
			// containment: PREVIEW-PROFILE
			assertNoActiveControls(t, got)
			if !strings.Contains(got, want) {
				t.Fatalf("approval output lost the visible escaped payload %q:\n%s", want, got)
			}
			if exists(t, filepath.Join(f.Root, path)) {
				t.Fatal("denied write created the file")
			}
		})
	}
}

func TestRealEditPreviewWithRawC1Context(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	seed := "keep\x9braw\nold\n"
	if err := os.WriteFile(filepath.Join(f.Root, "ctx.txt"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	ap := newReplApprover(newScannerSource(strings.NewReader("N\n"), &out), &out, false)
	ap.grants = f.Grants
	res := f.runCall(t, ap, "edit_file", map[string]string{"path": "ctx.txt", "old_string": "old", "new_string": "new"})
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Denied {
		t.Fatalf("N must deny the edit: %+v", res.ToolCalls)
	}
	got := out.String()
	// containment: PREVIEW-PROFILE
	if strings.IndexByte(got, 0x9b) >= 0 {
		t.Fatalf("approval output carries a raw 0x9b byte:\n%q", got)
	}
	// The context line survives, with the invalid byte shown as U+FFFD.
	if want := "--- ctx.txt\n+++ ctx.txt\n keep\uFFFDraw\n-old\n+new\n"; !strings.Contains(got, want) {
		t.Fatalf("approval output lost the diff %q:\n%q", want, got)
	}
	if b := readFile(t, filepath.Join(f.Root, "ctx.txt")); b != seed {
		t.Fatalf("denied edit changed the file: %q", b)
	}
}

func TestRealApprovedWriteStoresExactBytes(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	res := f.runCall(t, f.approver("y\n"), "write_file", map[string]string{"path": "ok.txt", "content": previewPayload})
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Invoked || res.ToolCalls[0].Denied {
		t.Fatalf("y must apply the write: %+v", res.ToolCalls)
	}
	// The approver saw an inert preview; the file holds the original bytes.
	assertNoActiveControls(t, f.Out.String())
	if got := readFile(t, filepath.Join(f.Root, "ok.txt")); got != previewPayload {
		t.Fatalf("file bytes = %q, want %q", got, previewPayload)
	}
}

// keyTap forwards to a replApprover and records the key and preview the
// runtime handed it, so a test can compare them with an independent Plan.
type keyTap struct {
	inner   *replApprover
	key     string
	preview string
}

func (k *keyTap) Approve(ctx context.Context, c provider.ToolCall, preview string) (bool, error) {
	return k.inner.Approve(ctx, c, preview)
}

func (k *keyTap) ApproveKeyed(ctx context.Context, c provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	k.key, k.preview = key, preview
	return k.inner.ApproveKeyed(ctx, c, preview, key)
}

func TestRealExecPreviewKeepsOneLogicalLine(t *testing.T) {
	if !hostHasCapability(capExec) {
		t.Skip("exec runner unsupported on this host")
	}
	f := newFixture(t, fixtureOpts{})
	const dir = "d\x1b[2J"
	if err := os.Mkdir(filepath.Join(f.Root, dir), 0o755); err != nil {
		t.Skipf("filesystem refuses the directory name %q: %v", dir, err)
	}
	args := map[string]any{"argv": []string{"echo", "a\nb"}, "dir": dir}
	tap := &keyTap{inner: f.approver("N\n")}
	res := f.runCall(t, tap, "run_command", args)
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Denied || res.ToolCalls[0].Invoked {
		t.Fatalf("N must deny the command: %+v", res.ToolCalls)
	}
	got := f.Out.String()
	// containment: PREVIEW-PROFILE
	assertNoActiveControls(t, got)

	lines := strings.Split(got, "\n")
	at := -1
	for i, ln := range lines {
		if strings.HasPrefix(ln, "  argv:") {
			if at >= 0 {
				t.Fatalf("two argv fields: the argument newline forged a line:\n%s", got)
			}
			at = i
		}
	}
	if at < 0 || at+3 >= len(lines) {
		t.Fatalf("no argv field in:\n%s", got)
	}
	if want := "  argv:    echo \"a\\nb\""; lines[at] != want {
		t.Fatalf("argv line = %q, want %q", lines[at], want)
	}
	if !strings.HasPrefix(lines[at+1], "  exe:     echo -> ") {
		t.Fatalf("line after argv = %q, want the exe field", lines[at+1])
	}
	if want := "  cwd:     \"d\\x1b[2J\""; lines[at+2] != want {
		t.Fatalf("cwd line = %q, want %q", lines[at+2], want)
	}
	if !strings.HasPrefix(lines[at+3], "  timeout: ") {
		t.Fatalf("line after cwd = %q, want the timeout field", lines[at+3])
	}

	// The structural key is the planner's, untouched by display handling. An
	// exec key is a prefix plus a hex digest, so it cannot carry controls and
	// this comparison alone cannot show that the key is left unsanitized;
	// TestApproveSanitizesForEmbeddedApprovers and
	// TestVerifyApprovalPreviewSanitized pin that with a control-bearing key.
	var runTool agent.PlanningTool
	for _, tl := range f.tools {
		if tl.Spec().Name == "run_command" {
			runTool = tl.(agent.PlanningTool)
		}
	}
	raw, _ := json.Marshal(args)
	control, err := runTool.Plan(context.Background(), raw)
	if err != nil {
		t.Fatalf("control Plan: %v", err)
	}
	if tap.key == "" || tap.key != control.ApprovalKey {
		t.Fatalf("approver key = %q, control plan key = %q", tap.key, control.ApprovalKey)
	}
}

func TestReplApproverRepromptsOnMistypedInput(t *testing.T) {
	cand := &agent.ApprovalCandidate{Key: "exec-prefix:v1:abc", Label: "go test"}
	cases := []struct {
		name           string
		call           provider.ToolCall
		key            string
		grants         bool
		prefix         *agent.ApprovalCandidate
		allowPrefix    bool
		wantRetry      string
		forbidInRetry  []string
		wantInitialSub string
	}{
		{
			name:           "plain yes-no prompt",
			call:           newCall(),
			key:            "",
			grants:         true,
			wantRetry:      "Please answer y or n (Enter denies): ",
			forbidInRetry:  []string{"a=", "y, a", "y, s"},
			wantInitialSub: "Apply this change? [y/N] ",
		},
		{
			name:           "exact grantable prompt",
			call:           execCall(),
			key:            "exec:v3:abc",
			grants:         true,
			wantRetry:      "Please answer y, a, or n (Enter denies): ",
			forbidInRetry:  []string{"y, s"},
			wantInitialSub: "Run this command? [y/N/a=always this command] ",
		},
		{
			name:           "prefix grantable prompt",
			call:           goTestCall([]string{"go", "test", "./agent"}),
			key:            "exec:v3:abc",
			grants:         true,
			prefix:         cand,
			allowPrefix:    true,
			wantRetry:      "Please answer y, s, p, or n (Enter denies): ",
			wantInitialSub: "Run this command? [y/s/p/N]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			var flushes int
			ap := newReplApprover(newScannerSource(strings.NewReader("ky\ny\n"), &out), &out, false)
			ap.beforeWrite = func() error { flushes++; return nil }
			if tc.grants {
				ap.grants = newApprovalGrants()
			}
			ap.allowPrefixGrants = tc.allowPrefix

			d, err := ap.ApproveWithPrefix(context.Background(), tc.call, "PREVIEW\n", tc.key, tc.prefix, agent.RiskReport{})
			if err != nil || !d.Approved || d.ViaGrant {
				t.Fatalf("ky then y: d=%+v err=%v, want Approved=true ViaGrant=false", d, err)
			}
			if flushes != 1 {
				t.Fatalf("beforeWrite calls = %d, want 1", flushes)
			}
			if ap.grants != nil && ap.grants.count() != 0 {
				t.Fatalf("typo then y must store 0 grants, got %d", ap.grants.count())
			}
			got := out.String()
			if strings.Count(got, "PREVIEW") != 1 {
				t.Fatalf("preview rendered %d times, want 1:\n%q", strings.Count(got, "PREVIEW"), got)
			}
			if !strings.Contains(got, tc.wantInitialSub) {
				t.Fatalf("missing initial prompt %q:\n%q", tc.wantInitialSub, got)
			}
			if !strings.Contains(got, tc.wantRetry) {
				t.Fatalf("missing retry prompt %q:\n%q", tc.wantRetry, got)
			}
			_, afterInitial, ok := strings.Cut(got, tc.wantInitialSub)
			if !ok {
				t.Fatalf("missing initial prompt split:\n%q", got)
			}
			for _, bad := range tc.forbidInRetry {
				if strings.Contains(afterInitial, bad) {
					t.Fatalf("retry output offered unavailable choice %q:\n%q", bad, afterInitial)
				}
			}
		})
	}

	t.Run("end-to-end typo then y runs once with no grant", func(t *testing.T) {
		f := newFixture(t, fixtureOpts{})
		res := f.runCall(t, f.approver("ky\ny\n"), "write_file", map[string]string{"path": "once.txt", "content": "ok\n"})
		if len(res.ToolCalls) != 1 || !res.ToolCalls[0].Invoked || res.ToolCalls[0].Denied || res.ToolCalls[0].AutoApproved {
			t.Fatalf("ToolCalls = %+v, want single prompted invocation", res.ToolCalls)
		}
		if got := readFile(t, filepath.Join(f.Root, "once.txt")); got != "ok\n" {
			t.Fatalf("file = %q, want ok\\n", got)
		}
		if f.Grants.count() != 0 {
			t.Fatalf("grants = %d, want 0", f.Grants.count())
		}
	})
}

func TestReplApproverRepromptsOnUnavailableGrantChoices(t *testing.T) {
	cand := &agent.ApprovalCandidate{Key: "exec-prefix:v1:abc", Label: "go test"}

	t.Run("p and s re-prompt on exact-only prompt without granting", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			in      string
			wantOK  bool
			wantErr error
		}{
			{"p then y", "p\ny\n", true, nil},
			{"s then y", "s\ny\n", true, nil},
			{"p then n", "p\nn\n", false, nil},
			{"prefix then empty", "prefix\n\n", false, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var out strings.Builder
				g := newApprovalGrants()
				ap := newReplApprover(newScannerSource(strings.NewReader(tc.in), &out), &out, false)
				ap.grants = g
				ap.allowPrefixGrants = false // !prefixGrantable

				d, err := ap.ApproveWithPrefix(context.Background(), goTestCall([]string{"go", "test", "."}), "preview\n", "exec:v3:1", cand, agent.RiskReport{})
				if err != tc.wantErr || d.Approved != tc.wantOK {
					t.Fatalf("in=%q: d=%+v err=%v, want Approved=%v err=%v", tc.in, d, err, tc.wantOK, tc.wantErr)
				}
				if g.count() != 0 {
					t.Fatalf("in=%q must not store any grant, got %d", tc.in, g.count())
				}
				if !strings.Contains(out.String(), "Please answer y, a, or n (Enter denies): ") {
					t.Fatalf("expected exact-only retry prompt, got:\n%q", out.String())
				}
			})
		}
	})

	t.Run("a, s, p re-prompt on ungrantable [y/N] prompts without granting", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			call provider.ToolCall
			key  string
		}{
			{"harness write", newCall(), ""},
			{"mcp tool", provider.ToolCall{ID: "m1", Type: "function", Function: provider.ToolCallFunction{Name: "mcp__fs__act"}}, "k"},
			{"submit_plan", provider.ToolCall{ID: "p1", Type: "function", Function: provider.ToolCallFunction{Name: submitPlanToolName}}, "k"},
			{"stop_command", stopCall(), ""},
		} {
			for _, bad := range []string{"a", "s", "p"} {
				t.Run(tc.name+"_"+bad, func(t *testing.T) {
					var out strings.Builder
					g := newApprovalGrants()
					ap := newReplApprover(newScannerSource(strings.NewReader(bad+"\ny\n"), &out), &out, false)
					ap.grants = g
					ap.allowPrefixGrants = true

					d, err := ap.ApproveWithPrefix(context.Background(), tc.call, "preview\n", tc.key, cand, agent.RiskReport{})
					if err != nil || !d.Approved || d.ViaGrant {
						t.Fatalf("bad=%q then y: d=%+v err=%v", bad, d, err)
					}
					if g.count() != 0 {
						t.Fatalf("bad=%q on ungrantable prompt stored %d grants", bad, g.count())
					}
					if !strings.Contains(out.String(), "Please answer y or n (Enter denies): ") {
						t.Fatalf("expected [y/N] retry prompt, got:\n%q", out.String())
					}
					if strings.Contains(out.String(), "a=") {
						t.Fatalf("ungrantable prompt must not mention a=:\n%q", out.String())
					}
				})
			}
		}
	})

	t.Run("ApproveFresh re-prompts on a/s/p with yes-no choices only", func(t *testing.T) {
		for _, bad := range []string{"a", "s", "p"} {
			var out strings.Builder
			g := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader(bad+"\ny\n"), &out), &out, false)
			ap.grants = g
			ap.allowPrefixGrants = true

			ok, err := ap.ApproveFresh(context.Background(), execCall(), "preview\n", true, agent.RiskReport{}, foreignExposure)
			if err != nil || !ok {
				t.Fatalf("ApproveFresh %q then y: ok=%v err=%v", bad, ok, err)
			}
			if g.count() != 0 {
				t.Fatalf("ApproveFresh stored %d grants", g.count())
			}
			if !strings.Contains(out.String(), "Please answer y or n (Enter denies): ") {
				t.Fatalf("expected yes-no retry prompt, got:\n%q", out.String())
			}
			if strings.Contains(out.String(), "a=") {
				t.Fatalf("ApproveFresh must not mention a=:\n%q", out.String())
			}
		}
	})
}

type scriptedAnswerSource struct {
	answers []struct {
		line string
		ok   bool
		err  error
	}
	prompts []string
}

func (s *scriptedAnswerSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *scriptedAnswerSource) ReadAnswer(_ context.Context, prompt string) (string, bool, error) {
	s.prompts = append(s.prompts, prompt)
	i := len(s.prompts) - 1
	if i >= len(s.answers) {
		return "", false, nil
	}
	a := s.answers[i]
	return a.line, a.ok, a.err
}
func (s *scriptedAnswerSource) RecordGoal(string)  {}
func (s *scriptedAnswerSource) IdleDisplay(string) {}
func (s *scriptedAnswerSource) Close() error       { return nil }

func TestReplApproverFailClosedAfterRepromptAndRetryCap(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
	}{
		{"explicit no", "no\n"},
		{"typo then empty enter", "ky\n\n"},
		{"typo then whitespace enter", "ky\n   \n"},
		{"typo then n", "ky\nn\n"},
		{"typo then no", "ky\nno\n"},
		{"typo then eof", "ky\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			g := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader(tc.in), &out), &out, false)
			ap.grants = g

			d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview\n", "exec:v3:1")
			if err != nil || d.Approved {
				t.Fatalf("in=%q: d=%+v err=%v, want denial with nil err", tc.in, d, err)
			}
			if g.count() != 0 {
				t.Fatalf("in=%q stored %d grants", tc.in, g.count())
			}
		})
	}

	t.Run("ctrl-c on retry returns context.Canceled", func(t *testing.T) {
		var out strings.Builder
		src := &scriptedAnswerSource{
			answers: []struct {
				line string
				ok   bool
				err  error
			}{
				{line: "ky", ok: true},
				{err: errInterrupted},
			},
		}
		ap := newReplApprover(src, &out, false)
		d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview\n", "exec:v3:1")
		if d.Approved || !errors.Is(err, context.Canceled) || errors.Is(err, errInterrupted) {
			t.Fatalf("d=%+v err=%v, want denied with context.Canceled", d, err)
		}
		if len(src.prompts) != 2 {
			t.Fatalf("prompts = %d, want 2", len(src.prompts))
		}
	})

	t.Run("consent write error on retry aborts with errConsentNotShown", func(t *testing.T) {
		var out strings.Builder
		werr := questionNotShown(errors.New("broken pipe"))
		src := &scriptedAnswerSource{
			answers: []struct {
				line string
				ok   bool
				err  error
			}{
				{line: "ky", ok: true},
				{err: werr},
			},
		}
		ap := newReplApprover(src, &out, false)
		d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview\n", "exec:v3:1")
		if d.Approved || !errors.Is(err, errConsentNotShown) {
			t.Fatalf("d=%+v err=%v, want denied with errConsentNotShown", d, err)
		}
	})

	t.Run("bounded retry cap fails closed without reading further input", func(t *testing.T) {
		var out strings.Builder
		src := &scriptedAnswerSource{
			answers: []struct {
				line string
				ok   bool
				err  error
			}{
				{line: "bad1", ok: true},
				{line: "bad2", ok: true},
				{line: "bad3", ok: true},
				{line: "bad4", ok: true},
				{line: "y", ok: true}, // must never be consumed
			},
		}
		ap := newReplApprover(src, &out, false)
		ap.grants = newApprovalGrants()
		d, err := ap.ApproveKeyed(context.Background(), execCall(), "preview\n", "exec:v3:1")
		if err != nil || d.Approved {
			t.Fatalf("exceeded retry cap: d=%+v err=%v, want denial with nil err", d, err)
		}
		if got, want := len(src.prompts), maxApprovalRetries+1; got != want {
			t.Fatalf("ReadAnswer calls = %d, want %d (must not consume trailing y)", got, want)
		}
		if !strings.Contains(out.String(), "too many unrecognized responses; denied") {
			t.Fatalf("missing cap-exceeded notice:\n%q", out.String())
		}
		if ap.grants.count() != 0 {
			t.Fatalf("grants = %d, want 0", ap.grants.count())
		}
	})
}
