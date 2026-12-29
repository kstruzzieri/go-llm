package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/signing"
)

func loadAllStoredApprovals(t *testing.T, store *checkpointStore) map[string]agenttools.MutationApproval {
	t.Helper()
	ctx := context.Background()
	entries, err := store.scanReceipts(ctx, 0, 100)
	if err != nil {
		t.Fatalf("scanReceipts: %v", err)
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.mutationID
	}
	approvals, err := store.loadApprovals(ctx, ids)
	if err != nil {
		t.Fatalf("loadApprovals: %v", err)
	}
	out := make(map[string]agenttools.MutationApproval, len(approvals))
	for id, a := range approvals {
		out[id] = a.approval
	}
	return out
}

func newWriteProvenanceSession(t *testing.T, root, dataDir string, caller agent.ModelCaller, mode permissionMode, headlessAllow []string) (*replSession, *checkpointStore) {
	t.Helper()
	ctx := context.Background()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil && !os.IsExist(err) {
		t.Fatalf("mkdir .git: %v", err)
	}
	getenv := testGetenv(dataDir)
	store, err := openCheckpointStore(ctx, getenv, root)
	if err != nil {
		t.Fatalf("openCheckpointStore: %v", err)
	}
	writeTools, journal, err := buildWriteTools(root, store, getenv, nil)
	if err != nil {
		_ = store.Close()
		t.Fatalf("buildWriteTools: %v", err)
	}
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
	t.Cleanup(func() {
		_ = rt.Close()
		_ = store.Close()
	})
	var ha *headlessApprover
	if len(headlessAllow) > 0 {
		set, err := newAllowToolSet(headlessAllow)
		if err != nil {
			t.Fatalf("newAllowToolSet: %v", err)
		}
		ha = headlessApproverFor(set)
	}
	sess := &replSession{
		profile:          golemruntime.ProfileTrusted,
		mode:             mode,
		orch:             orch,
		runtime:          rt,
		tools:            writeTools,
		root:             root,
		stdinTerminal:    len(headlessAllow) == 0,
		allowWrite:       len(headlessAllow) == 0,
		journal:          journal,
		changes:          newSessionChangeTracker(),
		grants:           newApprovalGrants(),
		headlessApprover: ha,
		getenv:           getenv,
		maxSteps:         8,
	}
	sess.bindJournalCallbacks(journal)
	return sess, store
}

func writeCallScript(path, content string) *scriptCaller {
	args, _ := json.Marshal(map[string]string{"path": path, "content": content})
	return &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID:       "call-1",
			Type:     "function",
			Function: provider.ToolCallFunction{Name: "write_file", Arguments: args},
		}}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
}

func TestWriteApprovalProvenance_AllSixPaths(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()

	// Path 1: Interactive per-call approval ("prompt").
	t.Run("interactive_prompt", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		sess, store := newWriteProvenanceSession(t, root, data, writeCallScript("a.txt", "hello\n"), modeAsk, nil)
		var out bytes.Buffer
		src := newScannerSource(strings.NewReader("y\n"), &out)
		if _, err := runOnce(ctx, &out, nil, sess, "write a.txt", src); err != nil {
			t.Fatalf("runOnce: %v\n%s", err, out.String())
		}
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 1 {
			t.Fatalf("approvals count = %d, want 1\noutput:\n%s", len(approvals), out.String())
		}
		for _, a := range approvals {
			if a.Body.ApprovalMode != agenttools.ApprovalModePrompt || a.Body.Path != "a.txt" {
				t.Fatalf("approval = %+v, want prompt for a.txt", a.Body)
			}
		}
		// Close store cleanly so offline audit can inspect it.
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, root, testGetenv(data))
		if res.outcome != "valid" || res.approvalModes[agenttools.ApprovalModePrompt] != 1 {
			t.Fatalf("audit = %+v, want valid with prompt=1", res)
		}
	})

	// Path 2: Blanket session/mode grants (grant_all_edits, mode_edit, mode_auto).
	for _, tc := range []struct {
		name     string
		mode     permissionMode
		autoEdit bool
		wantMode string
	}{
		{"grant_all_edits", modeAsk, true, agenttools.ApprovalModeGrantAllEdits},
		{"mode_edit", modeEdit, false, agenttools.ApprovalModeModeEdit},
		{"mode_auto", modeAuto, false, agenttools.ApprovalModeModeAuto},
	} {
		t.Run("blanket_"+tc.name, func(t *testing.T) {
			root, data := t.TempDir(), t.TempDir()
			sess, store := newWriteProvenanceSession(t, root, data, writeCallScript("b.txt", "content\n"), tc.mode, nil)
			if tc.autoEdit {
				sess.grants.grant(grantScopeFiles, agenttools.WriteClassApprovalKey)
			}
			var out bytes.Buffer
			src := newScannerSource(strings.NewReader(""), &out)
			if _, err := runOnce(ctx, &out, nil, sess, "write b.txt", src); err != nil {
				t.Fatalf("runOnce: %v\n%s", err, out.String())
			}
			approvals := loadAllStoredApprovals(t, store)
			if len(approvals) != 1 {
				t.Fatalf("approvals count = %d, want 1\noutput:\n%s", len(approvals), out.String())
			}
			for _, a := range approvals {
				if a.Body.ApprovalMode != tc.wantMode {
					t.Fatalf("approval mode = %q, want %q", a.Body.ApprovalMode, tc.wantMode)
				}
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			res := auditWorkspaceWithEnv(ctx, root, testGetenv(data))
			if res.outcome != "valid" || res.approvalModes[tc.wantMode] != 1 {
				t.Fatalf("audit = %+v, want valid with %s=1", res, tc.wantMode)
			}
		})
	}

	// Path 3: Headless -allow-tool write_file.
	t.Run("headless_allow_tool", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		sess, store := newWriteProvenanceSession(t, root, data, writeCallScript("c.txt", "headless\n"), modeAsk, []string{"write_file"})
		var out bytes.Buffer
		if _, err := runOnce(ctx, &out, nil, sess, "write c.txt", nil); err != nil {
			t.Fatalf("runOnce: %v\n%s", err, out.String())
		}
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 1 {
			t.Fatalf("approvals count = %d, want 1\noutput:\n%s", len(approvals), out.String())
		}
		for _, a := range approvals {
			if a.Body.ApprovalMode != agenttools.ApprovalModeHeadlessAllowTool {
				t.Fatalf("approval mode = %q, want %q", a.Body.ApprovalMode, agenttools.ApprovalModeHeadlessAllowTool)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, root, testGetenv(data))
		if res.outcome != "valid" || res.approvalModes[agenttools.ApprovalModeHeadlessAllowTool] != 1 {
			t.Fatalf("audit = %+v, want valid with headless_allow_tool=1", res)
		}
	})

	// Path 4: Late /allow-write (cmd/golem/mount.go).
	t.Run("late_allow_write", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		caller := writeCallScript("late.txt", "mounted late\n")
		orch := agent.New(caller, agent.ContextManager{})
		rt, err := golemruntime.New(ctx, golemruntime.Options{
			Root:         root,
			Profile:      golemruntime.ProfileTrusted,
			Orchestrator: orch,
		})
		if err != nil {
			t.Fatalf("golemruntime.New: %v", err)
		}
		slot, err := agenttools.NewVerifierSlot(root, agenttools.SandboxConfig{})
		if err != nil {
			t.Fatal(err)
		}
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			mode:          modeAsk,
			orch:          orch,
			runtime:       rt,
			root:          root,
			stdinTerminal: true,
			verifier:      slot,
			grants:        newApprovalGrants(),
			changes:       newSessionChangeTracker(),
			getenv:        testGetenv(data),
			maxSteps:      8,
		}
		t.Cleanup(func() {
			_ = sess.closeLateMounts()
			_ = rt.Close()
		})
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/allow-write")
		if !sess.allowWrite || sess.journal == nil {
			t.Fatalf("/allow-write did not mount writes: %s", out.String())
		}
		out.Reset()
		src := newScannerSource(strings.NewReader("y\n"), &out)
		if _, err := runOnce(ctx, &out, nil, sess, "write late.txt", src); err != nil {
			t.Fatalf("runOnce after /allow-write: %v\n%s", err, out.String())
		}
		store := sess.journal.currentStore()
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 1 {
			t.Fatalf("approvals count = %d, want 1\noutput:\n%s", len(approvals), out.String())
		}
		for _, a := range approvals {
			if a.Body.ApprovalMode != agenttools.ApprovalModePrompt || a.Body.Path != "late.txt" {
				t.Fatalf("approval = %+v, want prompt for late.txt", a.Body)
			}
		}
		if err := sess.closeLateMounts(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, root, testGetenv(data))
		if res.outcome != "valid" || res.approvalModes[agenttools.ApprovalModePrompt] != 1 {
			t.Fatalf("audit = %+v, want valid with prompt=1", res)
		}
	})

	// Path 5: Scratch promotion (promote_artifact).
	t.Run("promote_artifact", func(t *testing.T) {
		if !scratchPromotionOn(runtime.GOOS) {
			t.Skip("scratch promotion unsupported on " + runtime.GOOS)
		}
		root, data := t.TempDir(), t.TempDir()
		getenv := testGetenv(data)
		store, err := openCheckpointStore(ctx, getenv, root)
		if err != nil {
			t.Fatalf("openCheckpointStore: %v", err)
		}
		writeTools, journal, err := buildWriteTools(root, store, getenv, nil)
		if err != nil {
			_ = store.Close()
			t.Fatalf("buildWriteTools: %v", err)
		}
		execOpts, _ := scratchExecOptions(true, journal)
		mgr, execTools, err := buildExecMount(root, agenttools.SandboxConfig{}, execOpts)
		if err != nil {
			_ = store.Close()
			t.Fatalf("buildExecMount: %v", err)
		}
		allTools := append(writeTools, execTools...)
		var capturedScratchID string
		// Dynamic caller: step 1 runs a command in scratch creating promo.txt,
		// step 2 extracts the scratch_id from the tool observation and calls promote_artifact.
		step := 0
		caller := funcCaller(func(_ context.Context, req provider.ChatRequest) (agent.ModelResult, error) {
			step++
			switch step {
			case 1:
				args, _ := json.Marshal(map[string]any{
					"argv": []string{"/bin/sh", "-c", "printf 'promoted\\n' > promo.txt"},
				})
				return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
					ID:       "c1",
					Type:     "function",
					Function: provider.ToolCallFunction{Name: "run_command", Arguments: args},
				}}}}, nil
			case 2:
				for i := len(req.Messages) - 1; i >= 0; i-- {
					if req.Messages[i].Role == "tool" {
						for _, ln := range strings.Split(req.Messages[i].Content, "\n") {
							if strings.HasPrefix(ln, "scratch: id=") {
								for _, f := range strings.Fields(ln) {
									if id, ok := strings.CutPrefix(f, "id="); ok {
										capturedScratchID = id
										break
									}
								}
							}
						}
						break
					}
				}
				args, _ := json.Marshal(map[string]string{
					"id":   capturedScratchID,
					"path": "promo.txt",
				})
				return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
					ID:       "c2",
					Type:     "function",
					Function: provider.ToolCallFunction{Name: "promote_artifact", Arguments: args},
				}}}}, nil
			default:
				return agent.ModelResult{Response: provider.ChatResponse{Content: "promoted"}}, nil
			}
		})
		orch := agent.New(caller, agent.ContextManager{})
		rt, err := golemruntime.New(ctx, golemruntime.Options{
			Root:         root,
			Profile:      golemruntime.ProfileTrusted,
			Tools:        allTools,
			Orchestrator: orch,
		})
		if err != nil {
			mgr.Shutdown()
			_ = store.Close()
			t.Fatalf("golemruntime.New: %v", err)
		}
		t.Cleanup(func() {
			mgr.Shutdown()
			_ = rt.Close()
			_ = store.Close()
		})
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			mode:          modeAsk,
			orch:          orch,
			runtime:       rt,
			tools:         allTools,
			root:          root,
			stdinTerminal: true,
			allowWrite:    true,
			allowExec:     true,
			scratch:       true,
			journal:       journal,
			changes:       newSessionChangeTracker(),
			grants:        newApprovalGrants(),
			getenv:        getenv,
			maxSteps:      8,
		}
		sess.bindJournalCallbacks(journal)
		var out bytes.Buffer
		// Approve run_command ("y") and promote_artifact ("y").
		src := newScannerSource(strings.NewReader("y\ny\n"), &out)
		if _, err := runOnce(ctx, &out, nil, sess, "promote file", src); err != nil {
			t.Fatalf("runOnce promote_artifact: %v\n%s", err, out.String())
		}
		if capturedScratchID == "" {
			t.Fatalf("did not capture scratch_id; output:\n%s", out.String())
		}
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 1 {
			t.Fatalf("approvals count = %d, want 1\noutput:\n%s", len(approvals), out.String())
		}
		for _, a := range approvals {
			if a.Body.ApprovalMode != agenttools.ApprovalModePromoteArtifact || a.Body.Path != "promo.txt" {
				t.Fatalf("approval = %+v, want promote_artifact for promo.txt", a.Body)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, root, getenv)
		if res.outcome != "valid" || res.approvalModes[agenttools.ApprovalModePromoteArtifact] != 1 {
			t.Fatalf("audit = %+v, want valid with promote_artifact=1", res)
		}
	})

	// Path 6: Undo / rewind inverse mutation ("undo").
	t.Run("undo_inverse", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		sess, store := newWriteProvenanceSession(t, root, data, writeCallScript("u.txt", "temp\n"), modeAsk, nil)
		var out bytes.Buffer
		src := newScannerSource(strings.NewReader("y\n"), &out)
		if _, err := runOnce(ctx, &out, nil, sess, "write u.txt", src); err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/undo")
		if !strings.Contains(out.String(), "undid u.txt") {
			t.Fatalf("/undo output = %q", out.String())
		}
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 2 {
			t.Fatalf("approvals count = %d, want 2 (forward + undo)", len(approvals))
		}
		modes := map[string]int{}
		for _, a := range approvals {
			modes[a.Body.ApprovalMode]++
		}
		if modes[agenttools.ApprovalModePrompt] != 1 || modes[agenttools.ApprovalModeUndo] != 1 {
			t.Fatalf("modes = %v, want prompt=1 undo=1", modes)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, root, testGetenv(data))
		if res.outcome != "valid" || res.approvalModes[agenttools.ApprovalModePrompt] != 1 || res.approvalModes[agenttools.ApprovalModeUndo] != 1 {
			t.Fatalf("audit = %+v, want valid with prompt=1 undo=1", res)
		}
	})
}

type funcCaller func(context.Context, provider.ChatRequest) (agent.ModelResult, error)

func (f funcCaller) Chat(ctx context.Context, req provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	return f(ctx, req)
}

func TestLegacyV3AuditAndMigrationShowsUnknownApprovalMode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newAuditWorkspaceFixture(t)
	body := f.body("legacy.txt", "absent", auditHashABC)
	f.add(body, true)
	if err := os.WriteFile(filepath.Join(f.root, "legacy.txt"), []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Simulate an unmigrated schema v3 checkpoint store (no mutation_approvals table).
	checkpointSQL(t, f.store.db, `DROP TABLE mutation_approvals`)
	checkpointSQL(t, f.store.db, `PRAGMA user_version = 3`)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	getenv := testGetenv(f.dataDir)

	// Offline audit on v3 succeeds and reports unknown=1.
	res := auditWorkspaceWithEnv(ctx, f.root, getenv)
	if res.outcome != "valid" || res.checked != 1 || res.approvalModes["unknown"] != 1 {
		t.Fatalf("v3 audit = %+v, want valid with unknown=1", res)
	}
	var rendered strings.Builder
	renderAuditResult(&rendered, res)
	if !strings.Contains(rendered.String(), `approvals="unknown=1"`) {
		t.Fatalf("rendered = %q, want approvals=\"unknown=1\"", rendered.String())
	}

	// Opening with current binary migrates v3 -> v4 additively without rewriting legacy receipt.
	migrated, err := openCheckpointStore(ctx, getenv, f.root)
	if err != nil {
		t.Fatalf("openCheckpointStore v3->v4: %v", err)
	}
	ver, err := migrated.schemaVersion(ctx)
	if err != nil || ver != checkpointSchemaVersion {
		t.Fatalf("migrated version = %d, %v, want %d", ver, err, checkpointSchemaVersion)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	resAfter := auditWorkspaceWithEnv(ctx, f.root, getenv)
	if resAfter.outcome != "valid" || resAfter.checked != 1 || resAfter.approvalModes["unknown"] != 1 {
		t.Fatalf("migrated v4 audit = %+v, want valid with unknown=1", resAfter)
	}
}

func TestAuditWorkspaceTamperedApprovalFailsWithViolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("tampered_approval_mode", func(t *testing.T) {
		t.Parallel()
		f := newAuditWorkspaceFixture(t)
		body := f.body("tamper.txt", "absent", auditHashABC)
		f.add(body, true)
		if err := os.WriteFile(filepath.Join(f.root, "tamper.txt"), []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
		approval, err := agenttools.SignMutationApproval(ctx, f.signer, agenttools.MutationApprovalBody{
			MutationID:    body.MutationID,
			WorkspaceHash: body.WorkspaceHash,
			Path:          body.Path,
			AfterHash:     body.AfterHash,
			Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			AgentID:       f.signer.KeyID(),
			ApprovalMode:  agenttools.ApprovalModeModeEdit,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Tamper mode without re-signing.
		approval.Body.ApprovalMode = agenttools.ApprovalModePrompt
		raw, err := signing.MarshalCanonical(approval)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(raw))
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}

		res := auditWorkspaceWithEnv(ctx, f.root, testGetenv(f.dataDir))
		if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != "approval-invalid" {
			t.Fatalf("tampered approval audit = %+v, want violation/approval-invalid", res)
		}
	})

	t.Run("orphan_approval_row", func(t *testing.T) {
		t.Parallel()
		f := newAuditWorkspaceFixture(t)
		checkpointSQL(t, f.store.db, `PRAGMA foreign_keys = OFF`)
		checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, '{}')`, rand.Text())
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}

		res := auditWorkspaceWithEnv(ctx, f.root, testGetenv(f.dataDir))
		if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != "approval-binding" {
			t.Fatalf("orphan approval audit = %+v, want violation/approval-binding", res)
		}
	})
}

func TestChangesViewSessionReset(t *testing.T) {
	t.Parallel()
	for _, cmd := range []string{"/clear", "/new"} {
		t.Run(strings.TrimPrefix(cmd, "/"), func(t *testing.T) {
			t.Parallel()
			sess := newCanarySession(t, &captureCaller{answer: "ok"})
			sess.changeTracker().recordMutation("M1", "pending.go", agenttools.ApprovalModeModeEdit, "", time.Now())
			store, entropy := sess.session.store, sess.canary.entropy
			sess.session.store = canaryDeleteFailureStore{store}
			sess.canary.entropy = errorCanaryReader{}
			var out bytes.Buffer
			dispatchSlash(t.Context(), &out, sess, cmd)
			dispatchSlash(t.Context(), &out, sess, "/changes")
			if !strings.Contains(out.String(), "failed:") || !strings.Contains(out.String(), "pending.go  mode edit  verify: not_run") {
				t.Fatalf("failed %s lost unverified changes:\n%s", cmd, out.String())
			}

			sess.session.store, sess.canary.entropy = store, entropy
			out.Reset()
			dispatchSlash(t.Context(), &out, sess, cmd)
			dispatchSlash(t.Context(), &out, sess, "/changes")
			if strings.Contains(out.String(), "failed:") || !strings.Contains(out.String(), "no changes recorded in this session") {
				t.Fatalf("successful %s kept old changes:\n%s", cmd, out.String())
			}
		})
	}
}

func TestChangesViewAndUnverifiedBlanketShortList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("empty_session", func(t *testing.T) {
		t.Parallel()
		sess := &replSession{changes: newSessionChangeTracker()}
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/changes")
		got := out.String()
		if !strings.Contains(got, "no changes recorded in this session") ||
			!strings.Contains(got, "no blanket-approved changes in this session") {
			t.Fatalf("/changes empty = %q", got)
		}
	})

	t.Run("prompt_only_has_empty_short_list_and_never_claims_reviewed", func(t *testing.T) {
		t.Parallel()
		sess := &replSession{changes: newSessionChangeTracker()}
		sess.changes.recordMutation("M1", "main.go", agenttools.ApprovalModePrompt, "", time.Now())
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/changes")
		got := out.String()
		if !strings.Contains(got, "approved at a prompt (1):") {
			t.Fatalf("missing prompt label:\n%s", got)
		}
		if !strings.Contains(got, "no blanket-approved changes in this session") {
			t.Fatalf("missing explicit empty blanket note:\n%s", got)
		}
		lower := strings.ToLower(got)
		if strings.Contains(lower, "reviewed") || strings.Contains(lower, " read") {
			t.Fatalf("/changes must never claim changes were read or reviewed:\n%s", got)
		}
	})

	t.Run("mixed_session_verifier_progression", func(t *testing.T) {
		t.Parallel()
		sess := &replSession{changes: newSessionChangeTracker()}
		sess.changes.recordMutation("M1", "prompted.go", agenttools.ApprovalModePrompt, "", time.Now())
		sess.changes.recordMutation("M2", "blanket1.go", agenttools.ApprovalModeModeEdit, "", time.Now())
		sess.changes.recordMutation("M3", "blanket2.go", agenttools.ApprovalModeGrantAllEdits, "", time.Now())
		// First verify fails -> both blanket files remain on short list with verify: failed.
		sess.changes.recordVerify(agenttools.VerifyOutcomeFailed)
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/changes")
		got := out.String()
		if !strings.Contains(got, "unverified blanket-approved changes (2):") ||
			!strings.Contains(got, "blanket1.go  mode edit  verify: failed") ||
			!strings.Contains(got, "blanket2.go  session grant (/auto-edits)  verify: failed") {
			t.Fatalf("after failed verify:\n%s", got)
		}

		// Passing verify clears short list.
		sess.changes.recordVerify(agenttools.VerifyOutcomePassed)
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/changes")
		got = out.String()
		if !strings.Contains(got, "unverified blanket-approved changes: none (all blanket-approved changes passed post-write verification)") {
			t.Fatalf("after passed verify:\n%s", got)
		}

		// New blanket edit after passing verify re-enters short list with verify: not_run.
		sess.changes.recordMutation("M4", "blanket3.go", agenttools.ApprovalModeModeAuto, "", time.Now())
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/changes")
		got = out.String()
		if !strings.Contains(got, "unverified blanket-approved changes (1):") ||
			!strings.Contains(got, "blanket3.go  mode auto  verify: not_run") {
			t.Fatalf("after new blanket edit:\n%s", got)
		}
	})
}
