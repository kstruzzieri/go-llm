package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/provider"
)

func enableDenialLedger(t *testing.T, sess *replSession) {
	t.Helper()
	sess.getenv = testGetenv(t.TempDir())
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/decisions on")
	if !sess.decisionLedgerActive() {
		t.Fatalf("enable ledger: %s", out.String())
	}
	t.Cleanup(func() { _ = sess.closeLateMounts() })
}

func TestDecisionLedgerHeadlessDenials(t *testing.T) {
	mcp := call("mcp__fake__do", map[string]string{"value": "private argument"})
	mcpDigest := "sha256:" + agenttools.ContentHash(mcp.Response.ToolCalls[0].Function.Arguments)
	for _, tc := range []struct {
		name, tool, target string
		allowWrite         bool
		steps              []agent.ModelResult
	}{
		{"nil approver", "mcp__fake__do", mcpDigest, false, []agent.ModelResult{mcp}},
		{"ordinary allowlist denial", "mcp__fake__do", mcpDigest, true, []agent.ModelResult{mcp}},
		{"strict suspension", "write_file", "blocked.txt", true, []agent.ModelResult{fetch(), writeOut("blocked.txt")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &scriptCaller{responses: append(tc.steps, answerStep("done"))}
			invoked := false
			sess := newStrictSession(t, caller, mcpFakeTool{invoked: &invoked}, foreignStub{})
			sess.session = nil // one-shot turns have no session history
			if tc.allowWrite {
				allow, err := newAllowToolSet([]string{"write_file"})
				if err != nil {
					t.Fatal(err)
				}
				sess.headlessApprover = headlessApproverFor(allow)
			}
			enableDenialLedger(t, sess)
			var stdout, stderr strings.Builder
			if err := runOneShot(t.Context(), &stdout, &stderr, nil, sess, "test goal"); err != nil {
				t.Fatalf("runOneShot: %v\n%s", err, stderr.String())
			}
			if invoked || stdout.String() != "done\n" || strings.Contains(stderr.String(), "Denial reason") {
				t.Fatalf("invoked=%v stdout=%q stderr=%q", invoked, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(filepath.Join(sess.root, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("denied write: stat error = %v", err)
			}
			entries, err := sess.decisions.listVerified(t.Context())
			if err != nil || len(entries) != 2 || entries[0].Body.EventType != DecisionEventGoalSubmitted {
				t.Fatalf("want one goal and one denial, got %+v, %v", entries, err)
			}
			d := entries[1].Body
			if d.EventType != DecisionEventApprovalDenied || d.ToolName != tc.tool || d.Target != tc.target || d.Reason != "" || d.ReasonAuthor != "" {
				t.Fatalf("unexpected headless decision: %+v", d)
			}
		})
	}
}

func TestDecisionLedgerAgentFlowDenials(t *testing.T) {
	t.Run("plan lock", func(t *testing.T) {
		t.Setenv("TMPDIR", t.TempDir()) // includes the plan saved on denial
		root := t.TempDir()
		submit := submitPlanCall(validIRJSON(t))
		sess := newTestSession(t, &scriptCaller{responses: []agent.ModelResult{submit}}, root)
		sess.root = root
		enableDenialLedger(t, sess)
		ap := newReplApprover(newScannerSource(strings.NewReader("n\nrevise scope\n"), io.Discard), io.Discard, false)
		client := &stubLocker{}
		err := runAgentflowAuthorWithClient(t.Context(), io.Discard, io.Discard, nil, sess, flags{goal: "plan", goalSet: true}, root, client, ap)
		if !errors.Is(err, errPlannerApprovalDenied) || client.inits != 0 || client.locks != 0 {
			t.Fatalf("expected rejected plan without proof changes: %v", err)
		}
		entries, err := sess.decisions.listVerified(t.Context())
		if err != nil || len(entries) != 2 || entries[0].Body.EventType != DecisionEventGoalSubmitted {
			t.Fatalf("expected goal and denial: %d entries, %v", len(entries), err)
		}
		denied := entries[1].Body
		if denied.EventType != DecisionEventApprovalDenied || denied.ToolName != submitPlanToolName ||
			denied.Reason != "revise scope" || denied.Target != "sha256:"+agenttools.ContentHash(submit.Response.ToolCalls[0].Function.Arguments) {
			t.Fatalf("plan denial = %+v", denied)
		}
	})
	t.Run("task edit", func(t *testing.T) {
		root := t.TempDir()
		writeFixtureFile(t, root, "CLAUDE.md", "keep\n")
		step := agentflow.Step{ID: "P1", Files: []string{"CLAUDE.md"}}
		plan := &agentflow.Plan{AllowedFiles: step.Files, Steps: []agentflow.Step{step}}
		caller := &scriptCaller{responses: []agent.ModelResult{writeOut("CLAUDE.md"), answerStep("done")}}
		sess := newTestSession(t, caller, root)
		sess.root = root
		enableDenialLedger(t, sess)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		runStep, err := newTaskStepRunner(root, plan, &fakeAF{}, sess.orch, sess, true, io.Discard, nil, cancel)
		if err != nil {
			t.Fatal(err)
		}
		if err := runStep(ctx, step, "A-P1", "step"); err != nil {
			t.Fatal(err)
		}
		entries, err := sess.decisions.listVerified(ctx)
		if err != nil || len(entries) != 1 || entries[0].Body.EventType != DecisionEventApprovalDenied ||
			entries[0].Body.Target != "CLAUDE.md" || readFile(t, filepath.Join(root, "CLAUDE.md")) != "keep\n" {
			t.Fatalf("expected denied task edit: %+v, %v", entries, err)
		}
	})
}

func TestDecisionLedgerStrictInteractiveDispatch(t *testing.T) {
	sess := newStrictSession(t, &scriptCaller{responses: []agent.ModelResult{
		fetch(), writeOut("yes.txt"), writeOut("no.txt"), answerStep("done"),
	}}, foreignStub{})
	enableDenialLedger(t, sess)
	strictTurn(t, sess, "y\nn\nwait\n")
	entries, err := sess.decisions.listVerified(t.Context())
	if err != nil || len(entries) != 3 {
		t.Fatalf("want goal, fresh approval and denial, got %+v, %v", entries, err)
	}
	approved, denied := entries[1].Body, entries[2].Body
	if approved.EventType != DecisionEventStrictFreshApproval || approved.ToolName != "write_file" || approved.Target != "yes.txt" {
		t.Fatalf("unexpected fresh approval: %+v", approved)
	}
	if denied.EventType != DecisionEventApprovalDenied || denied.Target != "no.txt" || denied.Reason != "wait" || denied.ReasonAuthor != "operator" {
		t.Fatalf("unexpected denial: %+v", denied)
	}
}

func TestDecisionLedgerDenialReasonPromptFailure(t *testing.T) {
	sess, _ := newWriteProvenanceSession(t, t.TempDir(), t.TempDir(), writeCallScript("blocked.txt", "x"), modeAsk, nil)
	enableDenialLedger(t, sess)
	// The approval prints, then the reason prompt fails before it can read.
	src := newScannerSource(strings.NewReader("go\nn\ny\n"), &promptThenFail{prompt: "Apply this change?"})
	if err := runREPL(t.Context(), src, io.Discard, nil, sess); !errors.Is(err, errConsentNotShown) {
		t.Fatalf("runREPL error = %v, want errConsentNotShown", err)
	}
	if line, ok, err := src.lr.ReadLine(t.Context()); err != nil || !ok || line != "y" {
		t.Fatalf("queued answer = %q, %v, %v, want y still unread", line, ok, err)
	}
	entries, err := sess.decisions.listVerified(t.Context())
	if err != nil || len(entries) != 2 || entries[1].Body.EventType != DecisionEventApprovalDenied || entries[1].Body.Reason != "" {
		t.Fatalf("want one denial without a reason, got %+v, %v", entries, err)
	}
}

func TestDecisionLedgerVerifierTargets(t *testing.T) {
	sess := &replSession{root: t.TempDir()}
	enableDenialLedger(t, sess)
	ap := newReplApprover(newScannerSource(strings.NewReader("n\n\ny\n"), io.Discard), io.Discard, false)
	ap.promptDenialReason = true
	ap.onDecision = func(_ context.Context, ev approvalEvent) { sess.recordToolDecision(io.Discard, ev) }
	call := provider.ToolCall{Function: provider.ToolCallFunction{Name: verifyToolName, Arguments: []byte("{}")}}
	if yes, err := ap.Approve(t.Context(), call, "first command"); yes || err != nil {
		t.Fatalf("denial: %v %v", yes, err)
	}
	if yes, err := ap.ApproveFresh(t.Context(), call, "second command", true, agent.RiskReport{}, agent.Exposure{}); !yes || err != nil {
		t.Fatalf("fresh approval: %v %v", yes, err)
	}
	entries, err := sess.decisions.listVerified(t.Context())
	if err != nil || len(entries) != 2 {
		t.Fatalf("verifier decisions: %d, %v", len(entries), err)
	}
	for i, preview := range []string{"first command", "second command"} {
		if got := entries[i].Body.Target; got != "sha256:"+agenttools.ContentHash([]byte(preview)) {
			t.Errorf("verification target %d = %q", i, got)
		}
	}
}

func TestDecisionLedgerDenialReasonInterrupted(t *testing.T) {
	src := &scriptedAnswerSource{answers: []struct {
		line string
		ok   bool
		err  error
	}{{line: "n", ok: true}, {err: errInterrupted}}}
	ap := newReplApprover(src, io.Discard, false)
	ap.promptDenialReason = true
	approved, err := ap.Approve(t.Context(), execCall(), "preview")
	if approved || !errors.Is(err, context.Canceled) || errors.Is(err, errInterrupted) {
		t.Fatalf("Approve = %v, %v, want denial and context.Canceled", approved, err)
	}
}
