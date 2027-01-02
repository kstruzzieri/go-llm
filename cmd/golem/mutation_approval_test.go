package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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

func loadAllStoredApprovals(t *testing.T, store *checkpointStore) map[string]agenttools.MutationApprovalRecord {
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
	out := make(map[string]agenttools.MutationApprovalRecord, len(approvals))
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
	if err != nil || ver != checkpointMigrateSchemaVersion {
		t.Fatalf("migrated version = %d, %v, want %d", ver, err, checkpointMigrateSchemaVersion)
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

func signTestApprovalV2Raw(t *testing.T, signer signing.Signer, body agenttools.MutationReceiptBody, mode string) []byte {
	t.Helper()
	approval, err := agenttools.SignMutationApprovalV2(context.Background(), signer, agenttools.MutationApprovalBodyV2{
		Version:       agenttools.MutationApprovalVersionV2,
		MutationID:    body.MutationID,
		WorkspaceHash: body.WorkspaceHash,
		Path:          body.Path,
		AfterHash:     body.AfterHash,
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		AgentID:       signer.KeyID(),
		ApprovalMode:  mode,
	})
	if err != nil {
		t.Fatalf("SignMutationApprovalV2: %v", err)
	}
	raw, err := signing.MarshalCanonical(approval)
	if err != nil {
		t.Fatalf("MarshalCanonical(v2): %v", err)
	}
	return raw
}

func TestMutationApprovalV2MixedV5StoreAndOfflineAudit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newAuditWorkspaceFixture(t)

	// 1. Legacy receipt with no mutation_approvals row -> unknown.
	legacyBody := f.body("legacy.txt", "absent", auditHashABC)
	f.add(legacyBody, true)
	f.write("legacy.txt", "abc")

	// 2. v1 approval row -> prompt.
	v1Body := f.body("v1.txt", "absent", auditHashABC)
	f.add(v1Body, true)
	f.write("v1.txt", "abc")
	v1Approval, err := agenttools.SignMutationApproval(ctx, f.signer, agenttools.MutationApprovalBody{
		MutationID:    v1Body.MutationID,
		WorkspaceHash: v1Body.WorkspaceHash,
		Path:          v1Body.Path,
		AfterHash:     v1Body.AfterHash,
		Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
		AgentID:       f.signer.KeyID(),
		ApprovalMode:  agenttools.ApprovalModePrompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	v1Raw, err := signing.MarshalCanonical(v1Approval)
	if err != nil {
		t.Fatal(err)
	}
	checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, v1Body.MutationID, string(v1Raw))

	// 3. v2 approval row -> grant_file, store marked schema v5.
	v2Body := f.body("v2.txt", "absent", auditHashNew)
	f.add(v2Body, true)
	f.write("v2.txt", "new")
	v2Raw := signTestApprovalV2Raw(t, f.signer, v2Body, agenttools.ApprovalModeGrantFile)
	checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, v2Body.MutationID, string(v2Raw))
	checkpointSQL(t, f.store.db, `PRAGMA user_version = 5`)
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}

	getenv := testGetenv(f.dataDir)

	// Reopening the v5 store succeeds, keeps user_version = 5, and passes loadMutationSigning.
	reopened, err := openCheckpointStore(ctx, getenv, f.root)
	if err != nil {
		t.Fatalf("openCheckpointStore(v5): %v", err)
	}
	ver, err := reopened.schemaVersion(ctx)
	if err != nil || ver != 5 {
		_ = reopened.Close()
		t.Fatalf("v5 schemaVersion = %d, %v, want 5", ver, err)
	}
	if _, _, err := loadMutationSigning(ctx, getenv, f.root, reopened, nil); err != nil {
		_ = reopened.Close()
		t.Fatalf("loadMutationSigning(mixed v5): %v", err)
	}
	approvals := loadAllStoredApprovals(t, reopened)
	if len(approvals) != 2 {
		_ = reopened.Close()
		t.Fatalf("loaded approvals = %d, want 2", len(approvals))
	}
	if approvals[v1Body.MutationID].Version != agenttools.MutationApprovalVersionV1 ||
		approvals[v1Body.MutationID].Body.ApprovalMode != agenttools.ApprovalModePrompt {
		_ = reopened.Close()
		t.Fatalf("v1 approval mismatch: %+v", approvals[v1Body.MutationID])
	}
	if approvals[v2Body.MutationID].Version != agenttools.MutationApprovalVersionV2 ||
		approvals[v2Body.MutationID].Body.ApprovalMode != agenttools.ApprovalModeGrantFile {
		_ = reopened.Close()
		t.Fatalf("v2 approval mismatch: %+v", approvals[v2Body.MutationID])
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// Read-only snapshot peeking also accepts schema v5.
	sum := peekCheckpointSummary(ctx, getenv, f.root)
	if sum.state != checkpointSummaryAvailable {
		t.Fatalf("peekCheckpointSummary(v5) = %+v, want available", sum)
	}

	// Offline workspace audit succeeds with accurate counts for grant_file, prompt, and unknown.
	res := auditWorkspaceWithEnv(ctx, f.root, getenv)
	assertAuditWorkspace(t, res, "valid", 3, 3, "")
	if res.approvalModes[agenttools.ApprovalModeGrantFile] != 1 ||
		res.approvalModes[agenttools.ApprovalModePrompt] != 1 ||
		res.approvalModes["unknown"] != 1 {
		t.Fatalf("approvalModes = %v, want grant_file=1 prompt=1 unknown=1", res.approvalModes)
	}
	var rendered strings.Builder
	renderAuditResult(&rendered, res)
	if !strings.Contains(rendered.String(), `approvals="grant_file=1,prompt=1,unknown=1"`) {
		t.Fatalf("rendered = %q, want approvals=\"grant_file=1,prompt=1,unknown=1\"", rendered.String())
	}
}

func TestMutationApprovalV2InV4StoreFailsClosedAndEmptyV5Valid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("v2_row_in_v4_store_fails_closed", func(t *testing.T) {
		t.Parallel()
		f := newAuditWorkspaceFixture(t)
		body := f.body("badv4.txt", "absent", auditHashABC)
		f.add(body, true)
		f.write("badv4.txt", "abc")
		v2Raw := signTestApprovalV2Raw(t, f.signer, body, agenttools.ApprovalModeGrantFile)
		// Store remains at schema v4: a v2 row here must fail closed everywhere.
		checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(v2Raw))

		getenv := testGetenv(f.dataDir)
		_, _, err := loadMutationSigning(ctx, getenv, f.root, f.store, nil)
		var histErr mutationHistoryError
		if !errors.As(err, &histErr) {
			t.Fatalf("loadMutationSigning(v2 in v4) = %v, want mutationHistoryError", err)
		}
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, f.root, getenv)
		assertAuditWorkspace(t, res, "violation", 0, 0, "approval-invalid")
		if !res.earlyStop {
			t.Fatal("v2 row in v4 store did not early-stop audit")
		}
	})

	t.Run("v5_store_with_zero_v2_rows_passes", func(t *testing.T) {
		t.Parallel()
		f := newAuditWorkspaceFixture(t)
		body := f.body("v1only.txt", "absent", auditHashABC)
		f.add(body, true)
		f.write("v1only.txt", "abc")
		v1Approval, err := agenttools.SignMutationApproval(ctx, f.signer, agenttools.MutationApprovalBody{
			MutationID:    body.MutationID,
			WorkspaceHash: body.WorkspaceHash,
			Path:          body.Path,
			AfterHash:     body.AfterHash,
			Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			AgentID:       f.signer.KeyID(),
			ApprovalMode:  agenttools.ApprovalModePrompt,
		})
		if err != nil {
			t.Fatal(err)
		}
		v1Raw, err := signing.MarshalCanonical(v1Approval)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(v1Raw))
		checkpointSQL(t, f.store.db, `PRAGMA user_version = 5`)

		getenv := testGetenv(f.dataDir)
		if _, _, err := loadMutationSigning(ctx, getenv, f.root, f.store, nil); err != nil {
			t.Fatalf("loadMutationSigning(v5 without v2 rows): %v", err)
		}
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditWorkspaceWithEnv(ctx, f.root, getenv)
		assertAuditWorkspace(t, res, "valid", 1, 1, "")
		if res.approvalModes[agenttools.ApprovalModePrompt] != 1 {
			t.Fatalf("approvalModes = %v, want prompt=1", res.approvalModes)
		}
	})

	t.Run("empty_v5_store_passes", func(t *testing.T) {
		t.Parallel()
		f := newAuditWorkspaceFixture(t)
		checkpointSQL(t, f.store.db, `PRAGMA user_version = 5`)
		getenv := testGetenv(f.dataDir)
		if _, _, err := loadMutationSigning(ctx, getenv, f.root, f.store, nil); err != nil {
			t.Fatalf("loadMutationSigning(empty v5): %v", err)
		}
		if err := f.store.Close(); err != nil {
			t.Fatal(err)
		}
		assertAuditWorkspace(t, auditWorkspaceWithEnv(ctx, f.root, getenv), "valid", 0, 0, "")
	})
}

func TestMutationApprovalV2InvalidRowsFailAuditAndSigning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name            string
		wantAuditCode   string
		wantSigningKeyE bool
		setup           func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody)
	}{
		{
			name:          "tampered_v2_mode",
			wantAuditCode: "approval-invalid",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				raw := signTestApprovalV2Raw(t, f.signer, body, agenttools.ApprovalModeGrantFile)
				tampered := bytes.Replace(raw, []byte(`"grant_file"`), []byte(`"prompt"`), 1)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(tampered))
			},
		},
		{
			name:          "cross_domain_v2_signed_under_v1",
			wantAuditCode: "approval-invalid",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				v2Body := agenttools.MutationApprovalBodyV2{
					Version:       agenttools.MutationApprovalVersionV2,
					MutationID:    body.MutationID,
					WorkspaceHash: body.WorkspaceHash,
					Path:          body.Path,
					AfterHash:     body.AfterHash,
					Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
					AgentID:       f.signer.KeyID(),
					ApprovalMode:  agenttools.ApprovalModeGrantFile,
				}
				payload, err := signing.MarshalCanonical(v2Body)
				if err != nil {
					t.Fatal(err)
				}
				sig, err := f.signer.Sign(ctx, agenttools.MutationApprovalDomain, payload)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := signing.MarshalCanonical(agenttools.MutationApprovalV2{Body: v2Body, Signature: sig})
				if err != nil {
					t.Fatal(err)
				}
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(raw))
			},
		},
		{
			name:          "noncanonical_v2_json",
			wantAuditCode: "approval-invalid",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				raw := signTestApprovalV2Raw(t, f.signer, body, agenttools.ApprovalModeGrantFile)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, " "+string(raw))
			},
		},
		{
			name:            "wrong_key_v2",
			wantAuditCode:   "approval-invalid",
			wantSigningKeyE: true,
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				other, _, err := signing.LoadOrCreateEd25519(filepath.Join(t.TempDir(), "signing", "other.pem"))
				if err != nil {
					t.Fatal(err)
				}
				raw := signTestApprovalV2Raw(t, other, body, agenttools.ApprovalModeGrantFile)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(raw))
			},
		},
		{
			name:          "unbound_path_v2",
			wantAuditCode: "approval-binding",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				wrong := body
				wrong.Path = "different.txt"
				raw := signTestApprovalV2Raw(t, f.signer, wrong, agenttools.ApprovalModeGrantFile)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, body.MutationID, string(raw))
			},
		},
		{
			name:          "grant_file_on_inverse_receipt",
			wantAuditCode: "approval-binding",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				inv := storeInverse(body, rand.Text())
				f.add(inv, true)
				if err := os.Remove(filepath.Join(f.root, body.Path)); err != nil {
					t.Fatal(err)
				}
				raw := signTestApprovalV2Raw(t, f.signer, inv, agenttools.ApprovalModeGrantFile)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, inv.MutationID, string(raw))
			},
		},
		{
			name:          "orphaned_v2_row",
			wantAuditCode: "approval-binding",
			setup: func(t *testing.T, f *auditWorkspaceFixture, body agenttools.MutationReceiptBody) {
				orphan := body
				orphan.MutationID = rand.Text()
				raw := signTestApprovalV2Raw(t, f.signer, orphan, agenttools.ApprovalModeGrantFile)
				checkpointSQL(t, f.store.db, `PRAGMA foreign_keys = OFF`)
				checkpointSQL(t, f.store.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, orphan.MutationID, string(raw))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newAuditWorkspaceFixture(t)
			body := f.body("file.txt", "absent", auditHashABC)
			f.add(body, true)
			f.write("file.txt", "abc")
			checkpointSQL(t, f.store.db, `PRAGMA user_version = 5`)
			tc.setup(t, f, body)

			getenv := testGetenv(f.dataDir)
			_, _, err := loadMutationSigning(ctx, getenv, f.root, f.store, nil)
			if tc.wantSigningKeyE {
				var keyErr *signingKeyError
				if !errors.As(err, &keyErr) {
					t.Fatalf("loadMutationSigning(%s) = %v, want *signingKeyError", tc.name, err)
				}
			} else {
				var histErr mutationHistoryError
				if !errors.As(err, &histErr) {
					t.Fatalf("loadMutationSigning(%s) = %v, want mutationHistoryError", tc.name, err)
				}
			}

			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			res := auditWorkspaceWithEnv(ctx, f.root, getenv)
			if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != tc.wantAuditCode {
				t.Fatalf("audit(%s) = %+v, want violation/%s", tc.name, res, tc.wantAuditCode)
			}
		})
	}

	// An orphaned v2 approval row in a receipt-empty v5 store must fail before creating a key.
	t.Run("orphaned_v2_row_without_receipts_does_not_create_key", func(t *testing.T) {
		t.Parallel()
		root, data := t.TempDir(), t.TempDir()
		getenv := testGetenv(data)
		s, err := openCheckpointStore(ctx, getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		tempSigner, _, err := signing.LoadOrCreateEd25519(filepath.Join(t.TempDir(), "signing", "temp.pem"))
		if err != nil {
			t.Fatal(err)
		}
		orphanBody := agenttools.MutationReceiptBody{
			Kind:          "intent",
			MutationID:    rand.Text(),
			WorkspaceHash: s.workspaceHash,
			Path:          "orphan.txt",
			BeforeHash:    "absent",
			AfterHash:     auditHashABC,
			Timestamp:     time.Now().UTC().Format(time.RFC3339Nano),
			AgentID:       tempSigner.KeyID(),
		}
		raw := signTestApprovalV2Raw(t, tempSigner, orphanBody, agenttools.ApprovalModeGrantFile)
		checkpointSQL(t, s.db, `PRAGMA user_version = 5`)
		checkpointSQL(t, s.db, `PRAGMA foreign_keys = OFF`)
		checkpointSQL(t, s.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, orphanBody.MutationID, string(raw))

		_, _, err = loadMutationSigning(ctx, getenv, root, s, nil)
		var histErr mutationHistoryError
		if !errors.As(err, &histErr) {
			t.Fatalf("loadMutationSigning(orphan in empty store) = %v, want mutationHistoryError", err)
		}
		keyPath := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
		if _, statErr := os.Lstat(keyPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("orphan v2 row created signing key: %v", statErr)
		}
	})
}

func TestMutationApprovalV2NoBumpAndUndoRewindOnV5Store(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()

	t.Run("v4_live_write_and_reopen_stays_v4_with_zero_decision_ledger_bytes", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		getenv := testGetenv(data)
		sess, store := newWriteProvenanceSession(t, root, data, writeCallScript("stayv4.txt", "hello\n"), modeAsk, nil)
		var out bytes.Buffer
		src := newScannerSource(strings.NewReader("y\n"), &out)
		if _, err := runOnce(ctx, &out, nil, sess, "write stayv4.txt", src); err != nil {
			t.Fatalf("runOnce: %v\n%s", err, out.String())
		}
		ver, err := store.schemaVersion(ctx)
		if err != nil || ver != 4 {
			t.Fatalf("after live write schemaVersion = %d, %v, want 4", ver, err)
		}
		approvals := loadAllStoredApprovals(t, store)
		if len(approvals) != 1 {
			t.Fatalf("approvals = %d, want 1", len(approvals))
		}
		for _, a := range approvals {
			if a.Version != agenttools.MutationApprovalVersionV1 {
				t.Fatalf("live write emitted v%d approval, want v1", a.Version)
			}
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}

		// Reopening keeps user_version = 4.
		reopened, err := openCheckpointStore(ctx, getenv, root)
		if err != nil {
			t.Fatalf("reopen v4: %v", err)
		}
		ver, err = reopened.schemaVersion(ctx)
		if err != nil || ver != 4 {
			_ = reopened.Close()
			t.Fatalf("reopened schemaVersion = %d, %v, want 4", ver, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}

		// Ledger-disabled zero-byte-change invariant: no decisions directory or DB created.
		dbPath, err := decisionLedgerDBPath(getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Dir(dbPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("decision ledger directory created when disabled: %v", err)
		}
	})

	for _, cmd := range []string{"/undo", "/rewind"} {
		t.Run("v5_grant_file_checkpoint_"+strings.TrimPrefix(cmd, "/"), func(t *testing.T) {
			root, data := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
			getenv := testGetenv(data)
			seedStore, err := openCheckpointStore(ctx, getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			signer, _, err := loadMutationSigning(ctx, getenv, root, seedStore, nil)
			if err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}

			// Seed one completed checkpoint backed by a v2 grant_file approval in a v5 store.
			prior := []byte("before\n")
			after := []byte("after\n")
			if err := os.WriteFile(filepath.Join(root, "scoped.txt"), after, 0o600); err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}
			now := time.Now().UTC().Format(time.RFC3339Nano)
			mutID := rand.Text()
			intentBody := agenttools.MutationReceiptBody{
				Kind:          "intent",
				MutationID:    mutID,
				WorkspaceHash: seedStore.workspaceHash,
				Path:          "scoped.txt",
				BeforeHash:    agenttools.ContentHash(prior),
				AfterHash:     agenttools.ContentHash(after),
				Timestamp:     now,
				AgentID:       signer.KeyID(),
			}
			intentReceipt, err := agenttools.SignMutationReceipt(ctx, signer, intentBody)
			if err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}
			intentRaw, err := signing.MarshalCanonical(intentReceipt)
			if err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}
			appliedBody := intentBody
			appliedBody.Kind = "applied"
			appliedReceipt, err := agenttools.SignMutationReceipt(ctx, signer, appliedBody)
			if err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}
			appliedRaw, err := signing.MarshalCanonical(appliedReceipt)
			if err != nil {
				_ = seedStore.Close()
				t.Fatal(err)
			}
			v2Raw := signTestApprovalV2Raw(t, signer, intentBody, agenttools.ApprovalModeGrantFile)

			checkpointSQL(t, seedStore.db, `INSERT INTO mutation_receipts(mutation_id, intent_json, applied_json) VALUES (?, ?, ?)`, mutID, string(intentRaw), string(appliedRaw))
			checkpointSQL(t, seedStore.db, `INSERT INTO mutation_approvals(mutation_id, approval_json) VALUES (?, ?)`, mutID, string(v2Raw))
			checkpointSQL(t, seedStore.db, `INSERT INTO checkpoints(id, created_at, goal, state) VALUES (1, ?, 'edit scoped.txt', 'completed')`, now)
			checkpointSQL(t, seedStore.db, `INSERT INTO checkpoint_files(checkpoint_id, path, prior_content, prior_hash, existed, after_hash, summary, at, applied, restored, forward_mutation_id) VALUES (1, 'scoped.txt', ?, ?, 1, ?, 'edit', ?, 1, 0, ?)`, prior, intentBody.BeforeHash, intentBody.AfterHash, now, mutID)
			checkpointSQL(t, seedStore.db, `PRAGMA user_version = 5`)
			if err := seedStore.Close(); err != nil {
				t.Fatal(err)
			}

			// Reopen through the live Golem session path and execute /undo or /rewind.
			sess, store := newWriteProvenanceSession(t, root, data, &scriptCaller{}, modeAsk, nil)
			if cmd == "/rewind" {
				sess.input = &scriptedRewindSource{answers: []string{"1", "y"}}
			}
			var out bytes.Buffer
			dispatchSlash(ctx, &out, sess, cmd)
			gotBytes, err := os.ReadFile(filepath.Join(root, "scoped.txt"))
			if err != nil {
				t.Fatalf("read restored file: %v\noutput:\n%s", err, out.String())
			}
			if string(gotBytes) != string(prior) {
				t.Fatalf("after %s content = %q, want %q\noutput:\n%s", cmd, string(gotBytes), string(prior), out.String())
			}
			ver, err := store.schemaVersion(ctx)
			if err != nil || ver != 5 {
				t.Fatalf("after %s schemaVersion = %d, %v, want 5", cmd, ver, err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			// Offline audit passes on the v5 store with grant_file=1 and undo=1.
			res := auditWorkspaceWithEnv(ctx, root, getenv)
			assertAuditWorkspace(t, res, "valid", 2, 1, "")
			if res.approvalModes[agenttools.ApprovalModeGrantFile] != 1 || res.approvalModes[agenttools.ApprovalModeUndo] != 1 {
				t.Fatalf("audit approvalModes = %v, want grant_file=1 undo=1", res.approvalModes)
			}
			var rendered strings.Builder
			renderAuditResult(&rendered, res)
			if !strings.Contains(rendered.String(), `approvals="grant_file=1,undo=1"`) {
				t.Fatalf("rendered = %q, want approvals=\"grant_file=1,undo=1\"", rendered.String())
			}

			// Decision ledger stays completely untouched when disabled.
			dbPath, err := decisionLedgerDBPath(getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Dir(dbPath)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("decision ledger directory created when disabled: %v", err)
			}
		})
	}
}
