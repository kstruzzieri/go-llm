package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestEmptyKeyReadersAudit(t *testing.T) {
	execCall := provider.ToolCall{
		ID:       "c-exec",
		Type:     "function",
		Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{"argv":["/bin/echo","hi"]}`)},
	}
	startCall := provider.ToolCall{
		ID:       "c-start",
		Type:     "function",
		Function: provider.ToolCallFunction{Name: "start_command", Arguments: json.RawMessage(`{"argv":["/bin/echo","hi"]}`)},
	}
	verifyCall := verifyToolCall()

	t.Run("harnessFileCall stays limited to files scope", func(t *testing.T) {
		if !harnessFileCall("write_file", "") || !harnessFileCall("edit_file", "") {
			t.Fatal("write_file/edit_file with empty key must be classified as harnessFileCall")
		}
		for _, name := range []string{"run_command", "start_command", verifyToolName, "stop_command", "promote_artifact"} {
			if harnessFileCall(name, "") {
				t.Errorf("harnessFileCall(%q, \"\") = true, want false", name)
			}
		}
	})

	t.Run("modeAutoApproves requires non-empty key", func(t *testing.T) {
		for _, name := range []string{"run_command", "start_command", verifyToolName, "write_file", "edit_file"} {
			if modeAutoApproves(modeAuto, name, "") {
				t.Errorf("modeAutoApproves(auto, %q, \"\") = true, want false", name)
			}
		}
		if !modeAutoApproves(modeAuto, verifyToolName, "verify:v3:abc") {
			t.Fatal("modeAutoApproves must still auto-approve measurable verify_command")
		}
		if !modeAutoApproves(modeAuto, "run_command", "exec:v4:abc") {
			t.Fatal("modeAutoApproves must still auto-approve measurable run_command")
		}
	})

	t.Run("replApprover unmeasurable exec start and verify prompts cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			call provider.ToolCall
			stem string
		}{
			{"run_command", execCall, "Run this command? [y/N] "},
			{"start_command", startCall, "Start this background command? [y/N] "},
			{"verify_command", verifyCall, "Run this verification command? [y/N] "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Refuses a, s, p; shows fixed reason line without raw error and without harness notice; asks in mode auto.
				var out strings.Builder
				g := newApprovalGrants()
				ap := newReplApprover(newScannerSource(strings.NewReader("a\ns\np\nn\n"), &out), &out, false)
				ap.grants = g
				ap.mode = modeAuto
				ap.allowPrefixGrants = true

				d, err := ap.ApproveWithPrefix(t.Context(), tc.call, "preview\n", "", &agent.ApprovalCandidate{Key: "exec-prefix:v2:x", Label: "go test"}, agent.RiskReport{})
				if err != nil || d.Approved || d.ViaGrant || d.ViaMode != "" {
					t.Fatalf("expected prompted denial, got d=%+v err=%v", d, err)
				}
				rendered := out.String()
				if !strings.Contains(rendered, agenttools.UnmeasuredExecApprovalNotice) {
					t.Fatalf("missing unmeasured reason line:\n%s", rendered)
				}
				if strings.Contains(rendered, "harness file:") || strings.Contains(rendered, agenttools.HarnessApprovalNotice) {
					t.Fatalf("empty exec/verify key must never print harness-file notice:\n%s", rendered)
				}
				if !strings.Contains(rendered, tc.stem) {
					t.Fatalf("expected %q prompt, got:\n%s", tc.stem, rendered)
				}
				if g.count() != 0 {
					t.Fatalf("unmeasurable call stored %d grants", g.count())
				}

				// Answering y approves once.
				out.Reset()
				ap2 := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
				ap2.grants = g
				ap2.mode = modeAuto
				d2, err := ap2.ApproveWithPrefix(t.Context(), tc.call, "preview\n", "", nil, agent.RiskReport{})
				if err != nil || !d2.Approved || d2.ViaGrant || d2.ViaMode != "" {
					t.Fatalf("expected one-time y approval, got d=%+v err=%v", d2, err)
				}
			})
		}
	})

	t.Run("approvalGrants rejects empty keys and verify scope", func(t *testing.T) {
		g := newApprovalGrants()
		if g.grantWithLabel(grantScopeExec, "", "cmd") != "" || g.grantWithLabel(grantScopeVerify, "verify:v3:x", "v") != "" {
			t.Fatal("grant store accepted empty key or verify scope")
		}
		if g.granted(grantScopeExec, "") || g.granted(grantScopeVerify, "verify:v3:x") || g.count() != 0 {
			t.Fatal("grant store reported granted for empty key or verify scope")
		}
	})

	t.Run("headlessApprover and trackedHeadlessApprover unchanged for empty exec key", func(t *testing.T) {
		var notices strings.Builder
		allow, err := newAllowToolSet([]string{"run_command", "start_command"})
		if err != nil {
			t.Fatal(err)
		}
		ha := newHeadlessApprover(allow).withNotices(&notices)
		var events []approvalEvent
		tha := &trackedHeadlessApprover{
			inner: ha,
			onDecision: func(_ context.Context, ev approvalEvent) {
				events = append(events, ev)
			},
		}
		for _, c := range []provider.ToolCall{execCall, startCall} {
			d, err := tha.ApproveKeyed(t.Context(), c, "preview", "")
			if err != nil || !d.Approved || d.ViaGrant {
				t.Fatalf("%s: headless empty key = (%+v, %v), want approved", c.Function.Name, d, err)
			}
		}
		if notices.Len() != 0 {
			t.Fatalf("unexpected headless notices for empty exec key: %q", notices.String())
		}
		if len(events) != 2 {
			t.Fatalf("trackedHeadlessApprover events = %d, want 2", len(events))
		}
	})

	t.Run("taskApprover unchanged for empty exec key", func(t *testing.T) {
		var notices strings.Builder
		ta := taskApprover{edits: true, notices: &notices}
		d, err := ta.ApproveKeyed(t.Context(), execCall, "preview", "")
		if err != nil || !d.Approved {
			t.Fatalf("taskApprover empty exec key = (%+v, %v), want approved", d, err)
		}
		if notices.Len() != 0 {
			t.Fatalf("unexpected taskApprover notices: %q", notices.String())
		}
	})

	t.Run("strictApprover ApproveFresh shows unmeasured notice and never harness notice", func(t *testing.T) {
		out, ok, err := askFresh(t, nil, execCall, false, foreignExposure, "y\n")
		if err != nil || !ok {
			t.Fatalf("ApproveFresh(unmeasured exec): ok=%v err=%v", ok, err)
		}
		if !strings.Contains(out, agenttools.UnmeasuredExecApprovalNotice) {
			t.Fatalf("ApproveFresh missing unmeasured notice:\n%s", out)
		}
		if strings.Contains(out, "harness file:") {
			t.Fatalf("ApproveFresh printed harness notice for exec:\n%s", out)
		}
	})
}

func TestWorkspaceGenerationInvalidatesExactExecGrantsAndPreservesGoTestPrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	binDir := t.TempDir()
	extGo := filepath.Join(binDir, "go")
	extPytest := filepath.Join(binDir, "pytest")
	for _, p := range []string{extGo, extPytest} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	if err := os.WriteFile(filepath.Join(root, "pkg.go"), []byte("package p\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	gen := agenttools.NewWorkspaceGeneration()
	grants := newApprovalGrants()
	grants.bindGeneration(gen)
	type grantChange struct{ action, id, scope string }
	var changes []grantChange
	grants.onChange = func(action, id, scope string) {
		changes = append(changes, grantChange{action: action, id: id, scope: scope})
	}

	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	rc := agenttools.NewRunCommand(ws, nil)
	rc.SetGeneration(gen)

	// Plan go test ./... (gets both exact key and prefix key) and pytest (exact only).
	goPlan, err := rc.Plan(t.Context(), json.RawMessage(`{"argv":["go","test","./..."]}`))
	if err != nil || goPlan.ApprovalKey == "" || goPlan.PrefixGrant == nil {
		t.Fatalf("go test Plan: %+v err=%v", goPlan, err)
	}
	pyPlan, err := rc.Plan(t.Context(), json.RawMessage(`{"argv":["pytest"]}`))
	if err != nil || pyPlan.ApprovalKey == "" || pyPlan.PrefixGrant != nil {
		t.Fatalf("pytest Plan: %+v err=%v", pyPlan, err)
	}

	// Store exact go test, prefix go test, and exact pytest grants.
	goExactID := grants.grantWithLabel(grantScopeExec, goPlan.ApprovalKey, "run_command: go test ./...")
	grants.grantWithLabel(grantScopeExecPrefix, goPlan.PrefixGrant.Key, goPlan.PrefixGrant.Label)
	pyExactID := grants.grantWithLabel(grantScopeExec, pyPlan.ApprovalKey, "run_command: pytest")
	if grants.count() != 3 {
		t.Fatalf("count = %d, want 3", grants.count())
	}
	changes = nil

	// Tracked write advances generation -> exact go test AND exact pytest are removed; go test prefix survives!
	wf := agenttools.NewWriteFile(ws, nil)
	wf.SetGeneration(gen)
	rawW := json.RawMessage(`{"path":"pkg.go","content":"package p\n// changed\n"}`)
	if _, err := wf.Plan(t.Context(), rawW); err != nil {
		t.Fatal(err)
	}
	if res, err := wf.Invoke(t.Context(), rawW); err != nil || res.IsError {
		t.Fatalf("WriteFile.Invoke: %+v err=%v", res, err)
	}

	wantChanges := []grantChange{
		{action: "revoked", id: goExactID, scope: grantScopeExec},
		{action: "revoked", id: pyExactID, scope: grantScopeExec},
	}
	if len(changes) != len(wantChanges) || changes[0] != wantChanges[0] || changes[1] != wantChanges[1] {
		t.Fatalf("grant revocation events = %+v, want %+v", changes, wantChanges)
	}

	if grants.granted(grantScopeExec, goPlan.ApprovalKey) {
		t.Fatal("exact go test grant must stop matching after a tracked write")
	}
	if grants.granted(grantScopeExec, pyPlan.ApprovalKey) {
		t.Fatal("exact pytest grant must stop matching after a tracked write")
	}
	if !grants.granted(grantScopeExecPrefix, goPlan.PrefixGrant.Key) {
		t.Fatal("go test exec-prefix:v2: grant must survive a tracked write")
	}
	if list := grants.list(); len(list) != 1 || list[0].scope != grantScopeExecPrefix {
		t.Fatalf("/grants list after write = %+v, want only the surviving exec-prefix grant", list)
	}

	// Replacing the go binary invalidates even the exec-prefix:v2: grant (new key).
	if err := os.WriteFile(extGo, []byte("#!/bin/sh\necho changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	goPlan2, err := rc.Plan(t.Context(), json.RawMessage(`{"argv":["go","test","./..."]}`))
	if err != nil || goPlan2.PrefixGrant == nil {
		t.Fatalf("go test Plan after go rewrite: %+v err=%v", goPlan2, err)
	}
	if goPlan2.PrefixGrant.Key == goPlan.PrefixGrant.Key {
		t.Fatal("changing the go binary must change the exec-prefix:v2: key")
	}
	if grants.granted(grantScopeExecPrefix, goPlan2.PrefixGrant.Key) {
		t.Fatal("old exec-prefix grant must not cover rewritten go binary")
	}
}

func TestWorkspaceGenerationUndoRewindAndSessionResets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	gen := agenttools.NewWorkspaceGeneration()
	grants := newApprovalGrants()
	grants.bindGeneration(gen)

	store := openTestStore(t, root)
	writeTools, journal, err := buildWriteToolsWithGeneration(root, store, testStoreGetenv(store), nil, gen)
	if err != nil {
		t.Fatal(err)
	}
	wf := writeTools[0].(*agenttools.WriteFile)

	// Perform one checkpointed write so /undo has a checkpoint to revert.
	if err := journal.beginTurn(t.Context(), "create file", func() {}); err != nil {
		t.Fatal(err)
	}
	rawW := json.RawMessage(`{"path":"hello.txt","content":"v1\n"}`)
	if _, err := wf.Plan(t.Context(), rawW); err != nil {
		t.Fatal(err)
	}
	if res, err := wf.Invoke(t.Context(), rawW); err != nil || res.IsError {
		t.Fatalf("WriteFile: %+v err=%v", res, err)
	}
	if _, err := journal.sealTurn(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Grant an exact command AFTER the write.
	grants.grantWithLabel(grantScopeExec, "exec:v4:after-write", "run_command: bash build.sh")
	if !grants.granted(grantScopeExec, "exec:v4:after-write") {
		t.Fatal("grant not active before undo")
	}

	// Rejected /undo (file diverged externally) must NOT advance generation or invalidate grants.
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("external-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var divergedOut strings.Builder
	genBeforeRejectedUndo := gen.Current()
	journal.undo(t.Context(), &divergedOut, 1)
	if gen.Current() != genBeforeRejectedUndo {
		t.Fatalf("rejected /undo advanced generation: before=%d after=%d", genBeforeRejectedUndo, gen.Current())
	}
	if !grants.granted(grantScopeExec, "exec:v4:after-write") {
		t.Fatal("rejected /undo must not invalidate exact exec grant")
	}

	// Restore matching file content so /undo succeeds; /undo advances generation before removing hello.txt and invalidates the exact grant.
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var undoOut strings.Builder
	genBeforeUndo := gen.Current()
	journal.undo(t.Context(), &undoOut, 1)
	if gen.Current() <= genBeforeUndo {
		t.Fatalf("/undo did not advance generation: before=%d after=%d out=%s", genBeforeUndo, gen.Current(), undoOut.String())
	}
	if grants.granted(grantScopeExec, "exec:v4:after-write") || grants.count() != 0 {
		t.Fatalf("/undo did not invalidate exact exec grant: count=%d", grants.count())
	}

	// Perform another checkpointed write so /rewind (rewindGroups) also proves generation advancement and grant revocation.
	if err := journal.beginTurn(t.Context(), "create rewind target", func() {}); err != nil {
		t.Fatal(err)
	}
	if _, err := wf.Plan(t.Context(), rawW); err != nil {
		t.Fatal(err)
	}
	if res, err := wf.Invoke(t.Context(), rawW); err != nil || res.IsError {
		t.Fatalf("WriteFile for rewind: %+v err=%v", res, err)
	}
	sealedRewind, err := journal.sealTurn(t.Context())
	if err != nil || sealedRewind.id == 0 {
		t.Fatalf("sealTurn for rewind: sealed=%+v err=%v", sealedRewind, err)
	}
	var rewindRevoked []string
	grants.onChange = func(action, id, scope string) {
		if action == "revoked" && scope == grantScopeExec {
			rewindRevoked = append(rewindRevoked, id)
		}
	}
	rewindGrantID := grants.grantWithLabel(grantScopeExec, "exec:v4:before-rewind", "run_command: bash build.sh")
	var rewindOut strings.Builder
	genBeforeRewind := gen.Current()
	if !journal.rewindGroups(t.Context(), &rewindOut, []int64{sealedRewind.id}, false) {
		t.Fatalf("rewindGroups failed: %s", rewindOut.String())
	}
	if gen.Current() <= genBeforeRewind {
		t.Fatalf("/rewind did not advance generation: before=%d after=%d", genBeforeRewind, gen.Current())
	}
	if grants.granted(grantScopeExec, "exec:v4:before-rewind") || grants.count() != 0 {
		t.Fatalf("/rewind did not invalidate exact exec grant: count=%d", grants.count())
	}
	if len(rewindRevoked) != 1 || rewindRevoked[0] != rewindGrantID {
		t.Fatalf("/rewind revoked events = %v, want [%s]", rewindRevoked, rewindGrantID)
	}
	grants.onChange = nil

	// Session resets (/clear, /new) clear grants and advance generation.
	sess := newExposureSession(t)
	sess.generation = agenttools.NewWorkspaceGeneration()
	sess.grants.bindGeneration(sess.generation)
	g0 := sess.generation.Current()
	sess.grants.grant(grantScopeExec, "exec:v4:s1")
	_ = slashOutput(t, sess, "/clear")
	if sess.generation.Current() != g0+1 || sess.grants.count() != 0 {
		t.Fatalf("/clear: gen=%d want %d, grants=%d", sess.generation.Current(), g0+1, sess.grants.count())
	}
	sess.grants.grant(grantScopeExec, "exec:v4:s2")
	_ = slashOutput(t, sess, "/new")
	if sess.generation.Current() != g0+2 || sess.grants.count() != 0 {
		t.Fatalf("/new: gen=%d want %d, grants=%d", sess.generation.Current(), g0+2, sess.grants.count())
	}

	// Failed /resume must NOT clear grants or advance generation; successful /resume MUST.
	sess.grants.grant(grantScopeExec, "exec:v4:s3")
	gBeforeResume := sess.generation.Current()
	_ = slashOutput(t, sess, "/resume user:does-not-exist")
	if sess.generation.Current() != gBeforeResume || !sess.grants.granted(grantScopeExec, "exec:v4:s3") {
		t.Fatalf("failed /resume changed gen or grants: gen=%d want %d, granted=%v",
			sess.generation.Current(), gBeforeResume, sess.grants.granted(grantScopeExec, "exec:v4:s3"))
	}
	const resumeTargetID = "user:resumed-freshness"
	seedExposed(t, sess, resumeTargetID, agent.Exposure{Recorded: true})
	if out := slashOutput(t, sess, "/resume "+resumeTargetID); sess.session.id != resumeTargetID {
		t.Fatalf("/resume failed: %s", out)
	}
	if sess.generation.Current() != gBeforeResume+1 || sess.grants.count() != 0 {
		t.Fatalf("successful /resume: gen=%d want %d, grants=%d",
			sess.generation.Current(), gBeforeResume+1, sess.grants.count())
	}

	// Mid-prompt generation advance prevents storing a stale grant when user answers "a".
	genMid := agenttools.NewWorkspaceGeneration()
	grantsMid := newApprovalGrants()
	grantsMid.bindGeneration(genMid)
	var midOut strings.Builder
	apMid := newReplApprover(&hookLineSource{
		lineSource: newScannerSource(strings.NewReader("a\n"), &midOut),
		onRead:     func() { genMid.Advance() },
	}, &midOut, false)
	apMid.grants = grantsMid
	d, err := apMid.ApproveKeyed(t.Context(), provider.ToolCall{
		ID:       "c-mid",
		Type:     "function",
		Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{"argv":["/bin/echo","hi"]}`)},
	}, "preview", "exec:v4:mid")
	if err != nil || !d.Approved {
		t.Fatalf("mid-prompt approve: d=%+v err=%v", d, err)
	}
	if grantsMid.count() != 0 {
		t.Fatalf("mid-prompt generation advance still stored a stale grant: count=%d", grantsMid.count())
	}
}

type hookLineSource struct {
	lineSource
	onRead func()
}

func (h *hookLineSource) ReadAnswer(ctx context.Context, prompt string) (string, bool, error) {
	if h.onRead != nil {
		h.onRead()
	}
	return h.lineSource.ReadAnswer(ctx, prompt)
}

func TestWorkspaceGenerationMidApprovalAdvanceBlocksGrantStorageAndLaunchInAskAndAuto(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	script := filepath.Join(root, "act.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []permissionMode{modeAsk, modeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			gen := agenttools.NewWorkspaceGeneration()
			grants := newApprovalGrants()
			grants.bindGeneration(gen)

			ws, err := agenttools.NewWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			rc := agenttools.NewRunCommand(ws, nil)
			rc.SetGeneration(gen)

			var out strings.Builder
			ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
			ap.grants = grants
			ap.mode = mode
			ap.onDecision = func(context.Context, approvalEvent) {
				// Simulate a tracked write landing right at approval completion before Invoke.
				gen.Advance()
			}

			orch := agent.New(
				&scriptCaller{responses: []agent.ModelResult{
					call("run_command", map[string]any{"argv": []string{"./act.sh"}}),
					answerStep("done"),
				}},
				agent.ContextManager{},
			)
			res, err := orch.Run(t.Context(), agent.Request{
				Tools:    []agent.Tool{rc},
				Approver: ap,
				Goal:     "run",
			}, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(res.ToolCalls) != 1 || !res.ToolCalls[0].IsError {
				t.Fatalf("expected fail-closed launch error, got %+v", res.ToolCalls)
			}
			found := false
			for _, m := range res.Messages {
				if m.Role == "tool" && strings.Contains(m.Content, "workspace changed since approval; retry") {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected 'workspace changed since approval; retry' observation, got %+v", res.Messages)
			}
			if grants.count() != 0 {
				t.Fatalf("stale grant remained after generation advance: count=%d", grants.count())
			}
		})
	}
}

func TestWorkspaceGenerationConcurrentAdvanceNoDeadlockOrRace(t *testing.T) {
	gen := agenttools.NewWorkspaceGeneration()
	grants := newApprovalGrants()
	grants.bindGeneration(gen)

	// Re-entrant onChange callback proves no grant lock is held across notifications.
	grants.mu.Lock()
	grants.onChange = func(action, id, scope string) {
		_ = grants.count()
		_ = grants.list()
	}
	grants.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				key := fmt.Sprintf("exec:v4:k-%d-%d", worker, j%5)
				id := grants.grantWithLabel(grantScopeExec, key, "run_command: echo")
				_ = grants.granted(grantScopeExec, key)
				_ = grants.list()
				_ = grants.count()
				if j%7 == 0 && id != "" {
					_, _ = grants.revokeByID(id)
				}
				if j%3 == 0 {
					gen.Advance()
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestVerifierSlotWithReplApproverModeAutoAndUnmeasurable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses execute-only 0111 read restrictions")
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeBytes, err := os.ReadFile(selfExe)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "check-bin")
	if err := os.WriteFile(bin, exeBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, err := agenttools.NewVerifyCommand(ws, []string{"./check-bin", "-test.run=^$"}, "", 10_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := agenttools.NewVerifierSlot(root, agenttools.SandboxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	gen := agenttools.NewWorkspaceGeneration()
	slot.SetGeneration(gen)
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}

	// Measurable verifier auto-approves in /mode auto without prompting or storing a grant.
	var out strings.Builder
	grants := newApprovalGrants()
	grants.bindGeneration(gen)
	ap := newReplApprover(&promptFatalSource{t: t}, &out, false)
	ap.grants = grants
	ap.mode = modeAuto
	obs, err := slot.Verify(t.Context(), ap)
	if err != nil || !strings.Contains(obs, "status: passed") {
		t.Fatalf("mode auto measurable Verify: obs=%q err=%v", obs, err)
	}
	if grants.count() != 0 {
		t.Fatalf("mode auto stored %d grants for verifier", grants.count())
	}

	// Unmeasurable (0111 native binary) verifier prompts [y/N] with fixed notice even in /mode auto, and runs once when approved with y.
	if err := os.Chmod(bin, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bin, 0o755) })
	out.Reset()
	apPrompt := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
	apPrompt.grants = grants
	apPrompt.mode = modeAuto
	obs2, err := slot.Verify(t.Context(), apPrompt)
	if err != nil || !strings.Contains(obs2, "status: passed") {
		t.Fatalf("mode auto unmeasurable Verify(y): obs=%q err=%v", obs2, err)
	}
	if !strings.Contains(out.String(), agenttools.UnmeasuredExecApprovalNotice) ||
		!strings.Contains(out.String(), "Run this verification command? [y/N] ") {
		t.Fatalf("expected unmeasured notice and [y/N] prompt in mode auto:\n%s", out.String())
	}
}
