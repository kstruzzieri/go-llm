package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
	"github.com/kstruzzieri/go-llm/provider"
)

func fileToolCall(toolName, path string) provider.ToolCall {
	args, _ := json.Marshal(map[string]string{"path": path, "content": "x\n"})
	return provider.ToolCall{
		ID:       "call-" + toolName + "-" + path,
		Type:     "function",
		Function: provider.ToolCallFunction{Name: toolName, Arguments: args},
	}
}

func TestExactFileGrantPromptAndNonTTYFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	candA := &agent.ApprovalCandidate{Key: "file:v1:key-a", Label: "a.go"}
	candB := &agent.ApprovalCandidate{Key: "file:v1:key-b", Label: "b.go"}

	t.Run("interactive TTY f grants a.go for write and edit but still prompts b.go", func(t *testing.T) {
		t.Parallel()
		grants := newApprovalGrants()
		var out bytes.Buffer
		var events []approvalEvent
		ap := newReplApprover(newScannerSource(strings.NewReader("f\nn\n"), &out), &out, false)
		ap.grants = grants
		ap.allowFileGrants = true
		ap.onDecision = func(_ context.Context, ev approvalEvent) { events = append(events, ev) }

		// 1. Initial write_file a.go -> prompt [y/f/a/N], answered f -> initial "prompt".
		d1, err := ap.ApproveWithFile(ctx, fileToolCall("write_file", "a.go"), "new file: a.go\n+x\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
		if err != nil || !d1.Approved || d1.ViaGrant {
			t.Fatalf("initial f: d=%+v err=%v", d1, err)
		}
		if !strings.Contains(out.String(), "Apply this change? [y/f/a/N] (y=once, f=this file: a.go, a=all edits this session) ") {
			t.Fatalf("initial prompt missing [y/f/a/N] legend:\n%s", out.String())
		}
		if len(events) != 1 || events[0].ApprovalMode != agenttools.ApprovalModePrompt || events[0].ViaGrant {
			t.Fatalf("initial f decision = %+v, want prompt / ViaGrant=false", events)
		}

		// 2. Subsequent edit_file a.go -> auto-approved by exact-file grant ("grant_file").
		out.Reset()
		d2, err := ap.ApproveWithFile(ctx, fileToolCall("edit_file", "a.go"), "--- a.go\n+++ a.go\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
		if err != nil || !d2.Approved || !d2.ViaGrant {
			t.Fatalf("covered edit_file a.go: d=%+v err=%v", d2, err)
		}
		if !strings.Contains(out.String(), "auto-approved (session file grant: a.go)") {
			t.Fatalf("missing file-grant auto-approved line:\n%s", out.String())
		}
		if len(events) != 2 || events[1].ApprovalMode != agenttools.ApprovalModeGrantFile || !events[1].ViaGrant {
			t.Fatalf("covered decision = %+v, want grant_file / ViaGrant=true", events[1])
		}

		// 3. write_file b.go -> not covered, prompts [y/f/a/N], answered n -> denied.
		out.Reset()
		d3, err := ap.ApproveWithFile(ctx, fileToolCall("write_file", "b.go"), "new file: b.go\n+x\n", agenttools.WriteClassApprovalKey, candB, agent.RiskReport{})
		if err != nil || d3.Approved || d3.ViaGrant {
			t.Fatalf("uncovered b.go: d=%+v err=%v", d3, err)
		}
		if !strings.Contains(out.String(), "Apply this change? [y/f/a/N]") {
			t.Fatalf("b.go did not prompt [y/f/a/N]:\n%s", out.String())
		}
	})

	t.Run("non-TTY fails closed on f", func(t *testing.T) {
		t.Parallel()
		grants := newApprovalGrants()
		var out bytes.Buffer
		ap := newReplApprover(newScannerSource(strings.NewReader("f\nf\nf\nf\n"), &out), &out, false)
		ap.grants = grants
		ap.allowFileGrants = false

		d, err := ap.ApproveWithFile(ctx, fileToolCall("write_file", "a.go"), "new file: a.go\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
		if err != nil || d.Approved || d.ViaGrant {
			t.Fatalf("non-TTY f: d=%+v err=%v, want denied", d, err)
		}
		if grants.count() != 0 {
			t.Fatalf("non-TTY f stored %d grants, want 0", grants.count())
		}
		if strings.Contains(out.String(), "[y/f/a/N]") || !strings.Contains(out.String(), "Please answer y, a, or n (Enter denies): ") {
			t.Fatalf("non-TTY prompt offered f:\n%s", out.String())
		}
	})

	t.Run("harness empty key, promote_artifact, and ApproveFresh refuse f and a", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			ask  func(*replApprover) (agent.ApprovalDecision, error)
		}{
			{
				name: "empty ApprovalKey (harness)",
				ask: func(ap *replApprover) (agent.ApprovalDecision, error) {
					return ap.ApproveWithFile(ctx, fileToolCall("write_file", "CLAUDE.md"), "new file: CLAUDE.md\n", "", candA, agent.RiskReport{})
				},
			},
			{
				name: "promote_artifact",
				ask: func(ap *replApprover) (agent.ApprovalDecision, error) {
					return ap.ApproveWithFile(ctx, fileToolCall("promote_artifact", "a.go"), "promote a.go\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
				},
			},
			{
				name: "exposed strict ApproveFresh",
				ask: func(ap *replApprover) (agent.ApprovalDecision, error) {
					ok, err := ap.ApproveFresh(ctx, fileToolCall("write_file", "a.go"), "new file: a.go\n", true, agent.RiskReport{}, agent.Exposure{Recorded: true, Foreign: true, First: "tool:mcp__x"})
					return agent.ApprovalDecision{Approved: ok}, err
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				grants := newApprovalGrants()
				grants.grantWithLabel(grantScopeFile, candA.Key, candA.Label)
				var out bytes.Buffer
				ap := newReplApprover(newScannerSource(strings.NewReader("f\na\n\n"), &out), &out, false)
				ap.grants = grants
				ap.allowFileGrants = true

				d, err := tc.ask(ap)
				if err != nil || d.Approved || d.ViaGrant {
					t.Fatalf("%s: d=%+v err=%v, want denied", tc.name, d, err)
				}
				if !strings.Contains(out.String(), "Apply this change? [y/N] ") ||
					!strings.Contains(out.String(), "Please answer y or n (Enter denies): ") {
					t.Fatalf("%s output:\n%s", tc.name, out.String())
				}
				if grants.count() != 1 {
					t.Fatalf("%s altered grant count: %d", tc.name, grants.count())
				}
			})
		}
	})
}

func TestExactFileGrantNarrowestFirstPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	candA := &agent.ApprovalCandidate{Key: "file:v1:key-a", Label: "a.go"}
	candB := &agent.ApprovalCandidate{Key: "file:v1:key-b", Label: "b.go"}

	grants := newApprovalGrants()
	grants.grantWithLabel(grantScopeFile, candA.Key, candA.Label)
	grants.grant(grantScopeFiles, agenttools.WriteClassApprovalKey)

	var out bytes.Buffer
	var lastEvent approvalEvent
	ap := newReplApprover(newScannerSource(strings.NewReader(""), &out), &out, false)
	ap.grants = grants
	ap.allowFileGrants = true
	ap.mode = modeEdit
	ap.onDecision = func(_ context.Context, ev approvalEvent) { lastEvent = ev }

	// 1. Both exact-file grant (a.go), blanket all-edits, and mode edit active -> a.go uses grant_file.
	d, err := ap.ApproveWithFile(ctx, fileToolCall("edit_file", "a.go"), "diff a\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
	if err != nil || !d.Approved || !d.ViaGrant || d.ViaMode != "" {
		t.Fatalf("a.go with all active: d=%+v err=%v", d, err)
	}
	if lastEvent.ApprovalMode != agenttools.ApprovalModeGrantFile {
		t.Fatalf("a.go ApprovalMode = %q, want %q", lastEvent.ApprovalMode, agenttools.ApprovalModeGrantFile)
	}

	// 2. b.go has no exact-file grant -> blanket grant_all_edits beats mode_edit.
	d, err = ap.ApproveWithFile(ctx, fileToolCall("edit_file", "b.go"), "diff b\n", agenttools.WriteClassApprovalKey, candB, agent.RiskReport{})
	if err != nil || !d.Approved || !d.ViaGrant || d.ViaMode != "" {
		t.Fatalf("b.go with blanket + mode: d=%+v err=%v", d, err)
	}
	if lastEvent.ApprovalMode != agenttools.ApprovalModeGrantAllEdits {
		t.Fatalf("b.go ApprovalMode = %q, want %q", lastEvent.ApprovalMode, agenttools.ApprovalModeGrantAllEdits)
	}

	// 3. Revoke blanket all-edits -> a.go still uses grant_file, b.go falls back to mode_edit.
	grants.revoke(grantScopeFiles, agenttools.WriteClassApprovalKey)
	d, err = ap.ApproveWithFile(ctx, fileToolCall("edit_file", "a.go"), "diff a\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
	if err != nil || !d.Approved || !d.ViaGrant || lastEvent.ApprovalMode != agenttools.ApprovalModeGrantFile {
		t.Fatalf("a.go after blanket revoke: d=%+v mode=%q err=%v", d, lastEvent.ApprovalMode, err)
	}
	d, err = ap.ApproveWithFile(ctx, fileToolCall("edit_file", "b.go"), "diff b\n", agenttools.WriteClassApprovalKey, candB, agent.RiskReport{})
	if err != nil || !d.Approved || d.ViaGrant || d.ViaMode != string(modeEdit) || lastEvent.ApprovalMode != agenttools.ApprovalModeModeEdit {
		t.Fatalf("b.go after blanket revoke: d=%+v mode=%q err=%v", d, lastEvent.ApprovalMode, err)
	}

	// 4. Mode auto also loses to exact-file grant on a.go and covers b.go when no grant matches.
	ap.mode = modeAuto
	d, err = ap.ApproveWithFile(ctx, fileToolCall("write_file", "a.go"), "diff a\n", agenttools.WriteClassApprovalKey, candA, agent.RiskReport{})
	if err != nil || !d.Approved || !d.ViaGrant || lastEvent.ApprovalMode != agenttools.ApprovalModeGrantFile {
		t.Fatalf("a.go in mode auto: d=%+v mode=%q err=%v", d, lastEvent.ApprovalMode, err)
	}
	d, err = ap.ApproveWithFile(ctx, fileToolCall("write_file", "b.go"), "diff b\n", agenttools.WriteClassApprovalKey, candB, agent.RiskReport{})
	if err != nil || !d.Approved || d.ViaGrant || d.ViaMode != string(modeAuto) || lastEvent.ApprovalMode != agenttools.ApprovalModeModeAuto {
		t.Fatalf("b.go in mode auto: d=%+v mode=%q err=%v", d, lastEvent.ApprovalMode, err)
	}
}

func TestExactFileGrantsSlashCommandsAndStrictSuspension(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Synthetic token (never a real secret) to verify secret redaction in /grants labels.
	syntheticToken := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	secretLabel := "dir/file\x1b[31m/" + syntheticToken + ".go"

	sess := &replSession{
		profile:    golemruntime.ProfileTrusted,
		allowWrite: true,
		grants:     newApprovalGrants(),
		generation: agenttools.NewWorkspaceGeneration(),
	}
	sess.grants.bindGeneration(sess.generation)

	idFile1 := sess.grants.grantWithLabel(grantScopeFile, "file:v1:k1", "pkg/a.go")
	idFile2 := sess.grants.grantWithLabel(grantScopeFile, "file:v1:k2", secretLabel)
	sess.grants.grant(grantScopeFiles, agenttools.WriteClassApprovalKey)
	idExec := sess.grants.grantWithLabel(grantScopeExec, "exec:v4:cmd1", "run_command: echo hi")

	// /auto-edits off revokes only all-edits and reports remaining exact-file grants pointing to /grants.
	var out bytes.Buffer
	dispatchSlash(ctx, &out, sess, "/auto-edits off")
	got := out.String()
	if !strings.Contains(got, "auto-edits: off") ||
		!strings.Contains(got, "2 exact-file grants remain active; use /grants to inspect or revoke") {
		t.Fatalf("/auto-edits off output:\n%s", got)
	}
	if sess.grants.granted(grantScopeFiles, agenttools.WriteClassApprovalKey) {
		t.Fatal("/auto-edits off did not revoke blanket grant")
	}
	if !sess.grants.granted(grantScopeFile, "file:v1:k1") || !sess.grants.granted(grantScopeFile, "file:v1:k2") {
		t.Fatal("/auto-edits off must leave exact-file grants intact")
	}

	// Advancing WorkspaceGeneration invalidates exact exec grants but preserves exact-file grants.
	sess.generation.Advance()
	if sess.grants.granted(grantScopeExec, "exec:v4:cmd1") {
		t.Fatalf("exec grant %s survived generation advance", idExec)
	}
	if !sess.grants.granted(grantScopeFile, "file:v1:k1") || !sess.grants.granted(grantScopeFile, "file:v1:k2") {
		t.Fatal("exact-file grants must survive generation advances")
	}

	// /grants lists stable IDs, "file" scope, and control+secret-sanitized labels.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/grants")
	got = out.String()
	if !strings.Contains(got, idFile1+"  file         pkg/a.go") {
		t.Fatalf("/grants missing file grant 1:\n%s", got)
	}
	if !strings.Contains(got, idFile2+"  file") || strings.Contains(got, "\x1b[31m") || strings.Contains(got, syntheticToken) || !strings.Contains(got, "[REDACTED_SECRET]") {
		t.Fatalf("/grants did not sanitize control/secret label:\n%s", got)
	}

	// /grants revoke <id> removes only that exact-file grant.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/grants revoke "+idFile1)
	if !strings.Contains(out.String(), "revoked session grant "+idFile1+" (file: pkg/a.go)") {
		t.Fatalf("/grants revoke output:\n%s", out.String())
	}
	if sess.grants.granted(grantScopeFile, "file:v1:k1") || !sess.grants.granted(grantScopeFile, "file:v1:k2") {
		t.Fatal("/grants revoke did not target only idFile1")
	}

	// Singular count notice on /auto-edits off when 1 exact-file grant remains.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/auto-edits off")
	if !strings.Contains(out.String(), "1 exact-file grant remains active; use /grants to inspect or revoke") {
		t.Fatalf("/auto-edits off singular notice:\n%s", out.String())
	}

	// /grants clear removes remaining exact-file grants.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/grants clear")
	if sess.grants.count() != 0 {
		t.Fatalf("after /grants clear, count = %d, want 0", sess.grants.count())
	}

	// Strict-approval suspension status for grantScopeFile.
	if !grantSuspendedByStrict(grantScopeFile) {
		t.Fatal("grantSuspendedByStrict(grantScopeFile) = false, want true")
	}
	if got := grantStrictState(grantScopeFile, true, "foreign: mcp__docs"); got != "suspended (foreign: mcp__docs)" {
		t.Fatalf("grantStrictState(file) = %q", got)
	}
	if got := grantStrictState(grantScopeFile, false, ""); got != "active" {
		t.Fatalf("grantStrictState(file, clean) = %q", got)
	}
}

func TestExactFileGrantsClearedOnSessionBoundaries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, cmd := range []string{"/new", "/clear", "/resume user:other"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			sess := newSessionedTestSession(t, &scriptCaller{}, root, "user:active")
			if cmd == "/resume user:other" {
				if _, err := sess.session.store.Save(ctx, conversation.Conversation{ID: "user:other", Title: "other", Messages: []conversation.Message{{Role: "user", Content: "hi"}}}); err != nil {
					t.Fatal(err)
				}
			}
			sess.grants = newApprovalGrants()
			sess.grants.grantWithLabel(grantScopeFile, "file:v1:abc", "a.go")

			var out bytes.Buffer
			dispatchSlash(ctx, &out, sess, cmd)
			if strings.Contains(out.String(), "failed:") {
				t.Fatalf("%s failed: %s", cmd, out.String())
			}
			if sess.grants.count() != 0 {
				t.Fatalf("%s left %d grants, want 0", cmd, sess.grants.count())
			}
		})
	}
}

func TestChangesSeparateFileGrantAndBlanketReporting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sess := &replSession{changes: newSessionChangeTracker()}
	sess.changes.recordMutation("M1", "prompted.go", agenttools.ApprovalModePrompt, "", time.Now())
	sess.changes.recordMutation("M2", "scoped.go", agenttools.ApprovalModeGrantFile, "", time.Now())
	sess.changes.recordMutation("M3", "blanket.go", agenttools.ApprovalModeGrantAllEdits, "", time.Now())
	sess.changes.recordMutation("M4", "mode_ed.go", agenttools.ApprovalModeModeEdit, "", time.Now())

	var out bytes.Buffer
	dispatchSlash(ctx, &out, sess, "/changes")
	got := out.String()

	for _, want := range []string{
		"approved at a prompt (1):",
		"session file grant (1):",
		"scoped.go  verify: not_run",
		"session grant (/auto-edits) (1):",
		"mode edit (1):",
		"unverified file-grant-approved changes (1):",
		"scoped.go  session file grant  verify: not_run",
		"unverified blanket-approved changes (2):",
		"blanket.go  session grant (/auto-edits)  verify: not_run",
		"mode_ed.go  mode edit  verify: not_run",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("/changes missing %q:\n%s", want, got)
		}
	}
	// Ensure scoped.go is NOT listed under unverified blanket-approved changes.
	_, afterBlanket, ok := strings.Cut(got, "unverified blanket-approved changes (2):")
	if !ok || strings.Contains(afterBlanket, "scoped.go") {
		t.Fatalf("scoped.go leaked into blanket unverified list:\n%s", got)
	}
	// Ensure neither section claims read or reviewed.
	lower := strings.ToLower(got)
	if strings.Contains(lower, "reviewed") || strings.Contains(lower, " read") {
		t.Fatalf("/changes must never claim read/reviewed:\n%s", got)
	}

	// Passing verification clears both unverified short lists.
	sess.changes.recordVerify(agenttools.VerifyOutcomePassed)
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/changes")
	got = out.String()
	if !strings.Contains(got, "unverified file-grant-approved changes: none (all file-grant-approved changes passed post-write verification)") ||
		!strings.Contains(got, "unverified blanket-approved changes: none (all blanket-approved changes passed post-write verification)") {
		t.Fatalf("after passing verify:\n%s", got)
	}

	// New grant_file edit re-enters only the file-grant unverified list, not blanket.
	sess.changes.recordMutation("M5", "scoped2.go", agenttools.ApprovalModeGrantFile, "", time.Now())
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/changes")
	got = out.String()
	if !strings.Contains(got, "unverified file-grant-approved changes (1):") ||
		!strings.Contains(got, "scoped2.go  session file grant  verify: not_run") ||
		!strings.Contains(got, "unverified blanket-approved changes: none (all blanket-approved changes passed post-write verification)") {
		t.Fatalf("after second grant_file edit:\n%s", got)
	}
}

func TestExactFileGrantEndToEndV2ProvenanceSchemaV5AuditAndUndo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	dataDir := t.TempDir()
	getenv := testGetenv(dataDir)

	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openCheckpointStore(ctx, getenv, root)
	if err != nil {
		t.Fatalf("openCheckpointStore: %v", err)
	}
	gen := agenttools.NewWorkspaceGeneration()
	writeTools, journal, err := buildWriteToolsWithGeneration(root, store, getenv, nil, gen)
	if err != nil {
		_ = store.Close()
		t.Fatalf("buildWriteToolsWithGeneration: %v", err)
	}
	caller := &scriptCaller{}
	orch := agent.New(caller, agent.ContextManager{})
	rt, err := golemruntime.New(ctx, golemruntime.Options{
		Root:         root,
		Profile:      golemruntime.ProfileTrusted,
		Tools:        writeTools,
		Orchestrator: orch,
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("golemruntime.New: %v", err)
	}
	closedStore := false
	t.Cleanup(func() {
		_ = rt.Close()
		if !closedStore {
			_ = store.Close()
		}
	})

	grants := newApprovalGrants()
	grants.bindGeneration(gen)
	sess := &replSession{
		profile:       golemruntime.ProfileTrusted,
		mode:          modeAsk,
		orch:          orch,
		runtime:       rt,
		tools:         writeTools,
		root:          root,
		stdinTerminal: true,
		allowWrite:    true,
		journal:       journal,
		changes:       newSessionChangeTracker(),
		grants:        grants,
		generation:    gen,
		getenv:        getenv,
		maxSteps:      8,
	}
	sess.bindJournalCallbacks(journal)

	// Seed an exact exec grant so we verify that a grant_file-covered write
	// still advances WorkspaceGeneration and invalidates exact exec grants.
	grants.grantWithLabel(grantScopeExec, "exec:v4:demo", "run_command: echo hi")

	// Turn 1: write_file a.go (answered y -> v1 prompt) + write_file b.go (answered f -> initial v1 prompt + stores exact-file grant).
	wA, _ := json.Marshal(map[string]string{"path": "a.go", "content": "package a\n"})
	wB, _ := json.Marshal(map[string]string{"path": "b.go", "content": "package b\n"})
	caller.responses = []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: wA}},
			{ID: "c2", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: wB}},
		}}},
		{Response: provider.ChatResponse{Content: "turn 1 done"}},
	}
	var out bytes.Buffer
	src := newScannerSource(strings.NewReader("y\nf\n"), &out)
	if _, err := runOnce(ctx, &out, nil, sess, "turn 1", src); err != nil {
		t.Fatalf("turn 1: %v\n%s", err, out.String())
	}

	// After y and initial f (no grant-covered write yet), schema MUST stay v4!
	if ver, err := store.schemaVersion(ctx); err != nil || ver != 4 {
		t.Fatalf("schemaVersion after y + initial f = %d, %v, want 4", ver, err)
	}
	// Exact exec grant was invalidated by Turn 1 writes, while exact-file grant for b.go survived.
	if grants.granted(grantScopeExec, "exec:v4:demo") {
		t.Fatal("exact exec grant must be invalidated by Turn 1 writes")
	}
	if grants.countScope(grantScopeFile) != 1 {
		t.Fatalf("exact-file grant count = %d, want 1", grants.countScope(grantScopeFile))
	}

	// Re-seed an exact exec grant before Turn 2 to confirm a grant_file-covered write invalidates it too.
	grants.grantWithLabel(grantScopeExec, "exec:v4:demo2", "run_command: echo hi2")

	// Turn 2: edit_file b.go (auto-approved by exact-file grant -> v2 grant_file, bumps v4 -> v5!),
	// write_file c.go (answered a -> v1 prompt + blanket all-edits),
	// edit_file c.go (auto-approved by blanket -> v1 grant_all_edits).
	eB, _ := json.Marshal(map[string]string{"path": "b.go", "old_string": "package b", "new_string": "package b2"})
	wC, _ := json.Marshal(map[string]string{"path": "c.go", "content": "package c\n"})
	eC, _ := json.Marshal(map[string]string{"path": "c.go", "old_string": "package c", "new_string": "package c2"})
	caller.i = 0
	caller.responses = []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c3", Type: "function", Function: provider.ToolCallFunction{Name: "edit_file", Arguments: eB}},
			{ID: "c4", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: wC}},
			{ID: "c5", Type: "function", Function: provider.ToolCallFunction{Name: "edit_file", Arguments: eC}},
		}}},
		{Response: provider.ChatResponse{Content: "turn 2 done"}},
	}
	out.Reset()
	src2 := newScannerSource(strings.NewReader("a\n"), &out)
	if _, err := runOnce(ctx, &out, nil, sess, "turn 2", src2); err != nil {
		t.Fatalf("turn 2: %v\n%s", err, out.String())
	}

	// Exact exec grant must be invalidated by grant_file write.
	if grants.granted(grantScopeExec, "exec:v4:demo2") {
		t.Fatal("grant_file-covered write must advance generation and invalidate exact exec grant")
	}

	// Schema MUST now be v5 with exactly one v2 row (b.go grant_file) and four v1 rows.
	if ver, err := store.schemaVersion(ctx); err != nil || ver != 5 {
		t.Fatalf("schemaVersion after grant_file write = %d, %v, want 5", ver, err)
	}
	approvals := loadAllStoredApprovals(t, store)
	var v1Count, v2Count, grantFileCount, grantAllCount, promptCount int
	for _, a := range approvals {
		switch a.Version {
		case agenttools.MutationApprovalVersionV1:
			v1Count++
		case agenttools.MutationApprovalVersionV2:
			v2Count++
		}
		switch a.Body.ApprovalMode {
		case agenttools.ApprovalModeGrantFile:
			grantFileCount++
		case agenttools.ApprovalModeGrantAllEdits:
			grantAllCount++
		case agenttools.ApprovalModePrompt:
			promptCount++
		}
	}
	if v1Count != 4 || v2Count != 1 || grantFileCount != 1 || grantAllCount != 1 || promptCount != 3 {
		t.Fatalf("stored approvals counts: v1=%d v2=%d grant_file=%d grant_all_edits=%d prompt=%d",
			v1Count, v2Count, grantFileCount, grantAllCount, promptCount)
	}

	// /changes reports grant_file and blanket-approved changes separately.
	var changesOut bytes.Buffer
	dispatchSlash(ctx, &changesOut, sess, "/changes")
	cGot := changesOut.String()
	if !strings.Contains(cGot, "session file grant (1):") ||
		!strings.Contains(cGot, "unverified file-grant-approved changes (1):") ||
		!strings.Contains(cGot, "b.go  session file grant  verify: not_run") ||
		!strings.Contains(cGot, "unverified blanket-approved changes (1):") ||
		!strings.Contains(cGot, "c.go  session grant (/auto-edits)  verify: not_run") {
		t.Fatalf("/changes output:\n%s", cGot)
	}

	// /undo reverts Turn 2 (including the v2 grant_file mutation on b.go) and writes v1 undo rows.
	var undoOut bytes.Buffer
	dispatchSlash(ctx, &undoOut, sess, "/undo")
	if strings.Contains(undoOut.String(), "failed") || strings.Contains(undoOut.String(), "refused") {
		t.Fatalf("/undo failed:\n%s", undoOut.String())
	}
	gotB, err := os.ReadFile(filepath.Join(root, "b.go"))
	if err != nil || string(gotB) != "package b\n" {
		t.Fatalf("b.go after /undo = %q, %v, want package b\\n", string(gotB), err)
	}

	// Close store so offline audit and reopen see clean state.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	closedStore = true

	// Decision ledger off: zero bytes/files created in decision-ledger directory.
	if entries, err := os.ReadDir(filepath.Join(dataDir, "golem", "decisions")); err == nil && len(entries) > 0 {
		t.Fatalf("decision ledger off must create no files, found %d", len(entries))
	}

	// Offline `golem audit -scope workspace` passes with outcome=valid and exact approvals counts.
	auditRes := auditWorkspaceWithEnv(ctx, root, getenv)
	if auditRes.outcome != "valid" {
		t.Fatalf("auditWorkspaceWithEnv = %+v, want outcome=valid", auditRes)
	}
	var rendered strings.Builder
	renderAuditResult(&rendered, auditRes)
	if !strings.Contains(rendered.String(), `approvals="grant_all_edits=1,grant_file=1,prompt=3,undo=3"`) {
		t.Fatalf("audit rendered = %q, want approvals=\"grant_all_edits=1,grant_file=1,prompt=3,undo=3\"", rendered.String())
	}

	// Workbench runview reads back the real schema v5 store cleanly.
	rv := runview.NewReader(runview.Options{WorkspaceRoot: root, Getenv: getenv})
	snap := rv.Snapshot(ctx, opsview.Snapshot{})
	if snap.Receipts.State != runview.LedgerStateOK {
		t.Fatalf("runview Receipts.State = %q, want %q", snap.Receipts.State, runview.LedgerStateOK)
	}
	if snap.Receipts.Counts.Total != 8 || snap.Receipts.Counts.VerifiedApplied != 8 || snap.Receipts.Counts.Invalid != 0 {
		t.Fatalf("runview Receipts.Counts = %+v, want Total=8 VerifiedApplied=8 Invalid=0", snap.Receipts.Counts)
	}

	// Reopening the v5 store stays v5 and passes loadMutationSigning.
	reopened, err := openCheckpointStore(ctx, getenv, root)
	if err != nil {
		t.Fatalf("reopen v5 store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	if ver, err := reopened.schemaVersion(ctx); err != nil || ver != 5 {
		t.Fatalf("reopened schemaVersion = %d, %v, want 5", ver, err)
	}
	if _, _, err := loadMutationSigning(ctx, getenv, root, reopened, nil); err != nil {
		t.Fatalf("loadMutationSigning(reopened v5): %v", err)
	}
}

func TestExactFileGrantRewindAndStrictGrantsRendering(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	dataDir := t.TempDir()
	getenv := testGetenv(dataDir)

	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openCheckpointStore(ctx, getenv, root)
	if err != nil {
		t.Fatalf("openCheckpointStore: %v", err)
	}
	gen := agenttools.NewWorkspaceGeneration()
	writeTools, journal, err := buildWriteToolsWithGeneration(root, store, getenv, nil, gen)
	if err != nil {
		_ = store.Close()
		t.Fatalf("buildWriteToolsWithGeneration: %v", err)
	}
	caller := &scriptCaller{}
	orch := agent.New(caller, agent.ContextManager{})
	sess := newSessionedTestSession(t, caller, root, "user:strict-rewind")
	rt, err := golemruntime.New(ctx, golemruntime.Options{
		Root:           root,
		Profile:        golemruntime.ProfileTrusted,
		Tools:          writeTools,
		Orchestrator:   orch,
		SessionStore:   sess.session.store,
		StrictApproval: true,
	})
	if err != nil {
		_ = store.Close()
		t.Fatalf("golemruntime.New: %v", err)
	}
	closedStore := false
	t.Cleanup(func() {
		_ = rt.Close()
		if !closedStore {
			_ = store.Close()
		}
	})

	sess.runtime = rt
	sess.orch = orch
	sess.tools = writeTools
	sess.allowWrite = true
	sess.stdinTerminal = true
	sess.strictApproval = true
	sess.journal = journal
	sess.changes = newSessionChangeTracker()
	sess.grants = newApprovalGrants()
	sess.generation = gen
	sess.grants.bindGeneration(gen)
	sess.getenv = getenv
	sess.maxSteps = 8
	sess.bindJournalCallbacks(journal)

	// Turn 1: write_file x.go answered f (v1 prompt + exact-file grant).
	wX, _ := json.Marshal(map[string]string{"path": "x.go", "content": "v1\n"})
	caller.responses = []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: wX}},
		}}},
		{Response: provider.ChatResponse{Content: "done 1"}},
	}
	var out bytes.Buffer
	if _, err := runOnce(ctx, &out, nil, sess, "turn 1", newScannerSource(strings.NewReader("f\n"), &out)); err != nil {
		t.Fatalf("turn 1: %v\n%s", err, out.String())
	}

	// Turn 2: edit_file x.go auto-approved by exact-file grant (v2 grant_file -> schema v5).
	eX, _ := json.Marshal(map[string]string{"path": "x.go", "old_string": "v1", "new_string": "v2"})
	caller.i = 0
	caller.responses = []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c2", Type: "function", Function: provider.ToolCallFunction{Name: "edit_file", Arguments: eX}},
		}}},
		{Response: provider.ChatResponse{Content: "done 2"}},
	}
	out.Reset()
	if _, err := runOnce(ctx, &out, nil, sess, "turn 2", newScannerSource(strings.NewReader(""), &out)); err != nil {
		t.Fatalf("turn 2: %v\n%s", err, out.String())
	}
	if ver, err := store.schemaVersion(ctx); err != nil || ver != 5 {
		t.Fatalf("schemaVersion = %d, %v, want 5", ver, err)
	}

	// Expose the conversation and verify /grants + /auto-edits off show suspended state for the file grant.
	conv, err := sess.session.store.Load(ctx, sess.session.id)
	if err != nil {
		t.Fatalf("load thread: %v", err)
	}
	conv.Exposure = conversation.Exposure{Recorded: true, Foreign: true, First: "tool:mcp__docs__get"}
	if _, err := sess.session.store.Save(ctx, *conv); err != nil {
		t.Fatalf("save exposed thread: %v", err)
	}
	var grantsOut bytes.Buffer
	dispatchSlash(ctx, &grantsOut, sess, "/grants")
	if !strings.Contains(grantsOut.String(), "file         suspended (foreign: mcp__docs__get)  x.go") {
		t.Fatalf("exposed /grants output:\n%s", grantsOut.String())
	}
	var autoOut bytes.Buffer
	dispatchSlash(ctx, &autoOut, sess, "/auto-edits off")
	if !strings.Contains(autoOut.String(), "1 exact-file grant remains held (suspended); use /grants to inspect or revoke") {
		t.Fatalf("exposed /auto-edits off output:\n%s", autoOut.String())
	}

	// /rewind back to checkpoint #1 reverts the v2 grant_file turn cleanly and keeps offline audit valid.
	sess.input = &scriptedRewindSource{answers: []string{"1", "y"}}
	var rewindOut bytes.Buffer
	dispatchSlash(ctx, &rewindOut, sess, "/rewind")
	if strings.Contains(rewindOut.String(), "failed") || strings.Contains(rewindOut.String(), "refused") {
		t.Fatalf("/rewind failed:\n%s", rewindOut.String())
	}
	gotX, err := os.ReadFile(filepath.Join(root, "x.go"))
	if err != nil || string(gotX) != "v1\n" {
		t.Fatalf("x.go after /rewind = %q, %v, want v1\\n", string(gotX), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	closedStore = true

	res := auditWorkspaceWithEnv(ctx, root, getenv)
	if res.outcome != "valid" {
		t.Fatalf("audit after /rewind on v5 store = %+v, want valid", res)
	}
	var rendered strings.Builder
	renderAuditResult(&rendered, res)
	if !strings.Contains(rendered.String(), `approvals="grant_file=1,prompt=1,undo=1"`) {
		t.Fatalf("audit after /rewind = %q, want approvals=\"grant_file=1,prompt=1,undo=1\"", rendered.String())
	}
}
