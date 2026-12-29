package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

// listVerified lets tests inspect the entire signed workspace history across session switches.
func (s *decisionLedgerStore) listVerified(ctx context.Context) ([]DecisionLedgerEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []DecisionLedgerEntry
	err := s.walkVerified(ctx, s.verifier, func(e DecisionLedgerEntry) { entries = append(entries, e) })
	return entries, err
}

func enableTestDecisionLedger(t *testing.T, sess *replSession, out *bytes.Buffer) {
	t.Helper()
	dispatchSlash(t.Context(), out, sess, "/decisions on")
	if !sess.decisionLedgerActive() {
		t.Fatalf("enable decision ledger: %s", out.String())
	}
	t.Cleanup(func() { _ = sess.closeLateMounts() })
}

func TestDecisionLedger_SessionViews(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root, data := t.TempDir(), t.TempDir()
	getenv := testGetenv(data)
	var out bytes.Buffer
	open := func(id string) *replSession {
		t.Helper()
		s := &replSession{root: root, getenv: getenv}
		if id != "" {
			s.session = &session{id: id}
		}
		enableTestDecisionLedger(t, s, &out)
		return s
	}
	// Independent sessions and stateless invocations share one workspace chain.
	for _, id := range []string{"user:other", ""} {
		s := open(id)
		s.recordDecisionEntry(&out, DecisionLedgerBody{
			EventType: DecisionEventApprovalDenied, ToolName: "write_file", Target: "other.txt",
			ReasonAuthor: "operator", Reason: "private note",
		})
		if err := s.closeLateMounts(); err != nil {
			t.Fatal(err)
		}
	}
	current := open("user:current")
	current.recordDecisionEntry(&out, DecisionLedgerBody{
		EventType: DecisionEventApprovalDenied, ToolName: "write_file", Target: "current.txt",
	})
	if err := current.closeLateMounts(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"user:current", ""} {
		s := open(id)
		for _, cmd := range []string{"/decisions", "/decisions export"} {
			out.Reset()
			dispatchSlash(ctx, &out, s, cmd)
			got := out.String()
			if strings.Contains(got, "other.txt") || strings.Contains(got, "private note") ||
				strings.Contains(got, "current.txt") != (id != "") || strings.Contains(got, "failed") || strings.Contains(got, "error:") {
				t.Fatalf("%s in session %q: %s", cmd, id, got)
			}
		}
		if err := s.closeLateMounts(); err != nil {
			t.Fatal(err)
		}
	}
	// Filtering must never skip verification of another session's entries.
	s := open("user:current")
	if _, err := s.decisions.db.ExecContext(ctx, "UPDATE decision_entries SET entry_hash = 'invalid' WHERE sequence = 1"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	dispatchSlash(ctx, &out, s, "/decisions export")
	if !strings.Contains(out.String(), "export failed") || strings.Contains(out.String(), "current.txt") {
		t.Fatalf("export with invalid history: %s", out.String())
	}
}

func TestDecisionLedger_ReviewAdvisory(t *testing.T) {
	dir := initReviewTestRepo(t)
	writeFixtureFile(t, dir, "main.go", "package main\n\n// review change\n")
	for _, tc := range []struct {
		name, reply string
		staged      bool
	}{
		{"invalid", "invalid review", false},
		{"accepted", sampleValidReviewJSON(nil, nil, "approve"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, tc.reply, nil, "")
			h.sess.getenv = testGetenv(t.TempDir())
			var out bytes.Buffer
			enableTestDecisionLedger(t, h.sess, &out)
			dispatchSlash(t.Context(), &out, h.sess, "/review")
			entries, err := h.sess.decisions.listVerified(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !tc.staged {
				if h.sess.advisory != nil || len(entries) != 0 || !strings.Contains(out.String(), "review failed") {
					t.Fatalf("invalid review changed the ledger: %s", out.String())
				}
				return
			}
			if h.sess.advisory == nil || len(entries) != 1 || entries[0].Body.EventType != DecisionEventAdvisoryStaged ||
				entries[0].Body.Scope != "review" || entries[0].Body.Digest != h.sess.advisory.Digest {
				t.Fatalf("expected one signed review advisory: %s", out.String())
			}
		})
	}
}

func TestDecisionLedger_AllSixEventTypesAndExport(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	root, data := t.TempDir(), t.TempDir()
	getenv := testGetenv(data)

	// Step 1: Turn with write_file denied (with operator reason containing a synthetic secret),
	// then a second write_file approved to create a checkpoint we can /undo.
	secretGoal := "unique-goal-prompt-text-must-not-appear-in-ledger"
	argsDeny, _ := json.Marshal(map[string]string{"path": "denied.txt", "content": "nope\n"})
	argsAllow, _ := json.Marshal(map[string]string{"path": "kept.txt", "content": "ok\n"})
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: argsDeny}},
			{ID: "c2", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: argsAllow}},
		}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	sess, cpStore := newWriteProvenanceSession(t, root, data, caller, modeAsk, nil)

	// Enable ledger via /decisions on.
	var out bytes.Buffer
	dispatchSlash(ctx, &out, sess, "/decisions on")
	if !sess.decisionLedgerActive() {
		t.Fatalf("/decisions on failed: %s", out.String())
	}
	t.Cleanup(func() { _ = sess.closeLateMounts() })

	// 1. goal_submitted + 2. approval_denied (with secret-bearing operator reason) + write for later undo.
	out.Reset()
	// Synthetic GitHub token format for secretscan screening (never real).
	syntheticSecret := "ghp_" + strings.Repeat("A", 36)
	input := "n\nnot ready; token " + syntheticSecret + "\x1b[31m\ny\n"
	src := newScannerSource(strings.NewReader(input), &out)
	if _, err := runOnce(ctx, &out, nil, sess, secretGoal, src); err != nil {
		t.Fatalf("runOnce: %v\n%s", err, out.String())
	}

	// 3. grant_changed (created, revoked, cleared).
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/auto-edits on")
	dispatchSlash(ctx, &out, sess, "/auto-edits off")
	dispatchSlash(ctx, &out, sess, "/grants clear")

	// 4. strict_fresh_approval via ApproveFresh.
	var freshOut bytes.Buffer
	ap := newReplApprover(newScannerSource(strings.NewReader("y\n"), &freshOut), &freshOut, false)
	ap.onDecision = func(_ context.Context, ev approvalEvent) {
		if ev.Approved && ev.Fresh {
			sess.recordDecisionEntry(&freshOut, DecisionLedgerBody{
				EventType: DecisionEventStrictFreshApproval,
				ToolName:  ev.Call.Function.Name,
				Target:    decisionTargetForToolCall(ev.Call),
			})
		}
	}
	cmdArgs, _ := json.Marshal(map[string]any{"argv": []string{"echo", "SECRET_ARG_NEVER_IN_LEDGER"}})
	freshCall := provider.ToolCall{
		ID:       "cfresh",
		Type:     "function",
		Function: provider.ToolCallFunction{Name: "run_command", Arguments: cmdArgs},
	}
	approved, err := ap.ApproveFresh(ctx, freshCall, "echo SECRET_ARG_NEVER_IN_LEDGER", true, agent.RiskReport{}, agent.Exposure{Recorded: true, Foreign: true, First: "tool:web"})
	if err != nil || !approved {
		t.Fatalf("ApproveFresh = (%v, %v), want (true, nil)", approved, err)
	}

	// 5. advisory_staged.
	advDigest := agenttools.ContentHash([]byte("consultant answer"))
	sess.recordDecisionAdvisoryStaged(&out, "claude-reviewer", advDigest)

	// 6. undo_applied.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/undo")
	if !strings.Contains(out.String(), "undid kept.txt") {
		t.Fatalf("/undo output = %q", out.String())
	}

	// Verify all 6 event types are recorded, signed, hash-chained, and content-light.
	entries, err := sess.decisions.listVerified(ctx)
	if err != nil {
		t.Fatalf("listVerified: %v", err)
	}
	seenTypes := map[string]bool{}
	var deniedEntry *DecisionLedgerEntry
	var goalEntry *DecisionLedgerEntry
	var strictEntry *DecisionLedgerEntry
	var undoEntry *DecisionLedgerEntry
	for i := range entries {
		e := entries[i]
		seenTypes[e.Body.EventType] = true
		switch e.Body.EventType {
		case DecisionEventApprovalDenied:
			deniedEntry = &entries[i]
		case DecisionEventGoalSubmitted:
			goalEntry = &entries[i]
		case DecisionEventStrictFreshApproval:
			strictEntry = &entries[i]
		case DecisionEventUndoApplied:
			undoEntry = &entries[i]
		}
	}
	for _, want := range []string{
		DecisionEventGoalSubmitted,
		DecisionEventApprovalDenied,
		DecisionEventGrantChanged,
		DecisionEventStrictFreshApproval,
		DecisionEventAdvisoryStaged,
		DecisionEventUndoApplied,
	} {
		if !seenTypes[want] {
			t.Fatalf("missing event type %q; got %v", want, seenTypes)
		}
	}

	// Goal digest only; raw goal prompt must never appear.
	if goalEntry.Body.Digest != agenttools.ContentHash([]byte(secretGoal)) {
		t.Fatalf("goal digest = %q, want sha256(goal)", goalEntry.Body.Digest)
	}
	// Denial reason labeled operator-authored, secret-redacted, control-stripped.
	if deniedEntry == nil || deniedEntry.Body.ReasonAuthor != "operator" {
		t.Fatalf("denied entry = %+v, want ReasonAuthor=operator", deniedEntry)
	}
	if strings.Contains(deniedEntry.Body.Reason, syntheticSecret) {
		t.Fatalf("raw secret leaked into denial reason: %q", deniedEntry.Body.Reason)
	}
	if strings.Contains(deniedEntry.Body.Reason, "\x1b") {
		t.Fatalf("ANSI escape leaked into denial reason: %q", deniedEntry.Body.Reason)
	}
	if !strings.Contains(deniedEntry.Body.Reason, "not ready") {
		t.Fatalf("denial reason lost operator text: %q", deniedEntry.Body.Reason)
	}
	// Strict fresh command target must be sha256 digest, never raw argv.
	if strictEntry == nil || !strings.HasPrefix(strictEntry.Body.Target, "sha256:") || strings.Contains(strictEntry.Body.Target, "SECRET_ARG") {
		t.Fatalf("strict entry target = %q, want sha256 digest only", strictEntry.Body.Target)
	}
	// Undo entry includes paths and inverse receipt IDs.
	if undoEntry == nil || len(undoEntry.Body.Paths) != 1 || undoEntry.Body.Paths[0] != "kept.txt" || len(undoEntry.Body.ReceiptIDs) != 1 {
		t.Fatalf("undo entry = %+v, want kept.txt + 1 inverse receipt ID", undoEntry)
	}

	// Verify /decisions and /decisions export Markdown output.
	out.Reset()
	dispatchSlash(ctx, &out, sess, "/decisions")
	if !strings.Contains(out.String(), "verified entries") || !strings.Contains(out.String(), "approval_denied") {
		t.Fatalf("/decisions output:\n%s", out.String())
	}

	out.Reset()
	dispatchSlash(ctx, &out, sess, "/decisions export")
	md := out.String()
	for _, want := range []string{
		"## Signed Decision Ledger",
		DecisionLedgerDomain,
		"| # | Timestamp (UTC) | Event | Summary |",
		"`goal_submitted`",
		"`approval_denied`",
		"`grant_changed`",
		"`strict_fresh_approval`",
		"`advisory_staged`",
		"`undo_applied`",
		"operator reason:",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("/decisions export missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, syntheticSecret) || strings.Contains(md, secretGoal) || strings.Contains(md, "SECRET_ARG_NEVER_IN_LEDGER") {
		t.Fatalf("/decisions export leaked secret or raw prompt/argv:\n%s", md)
	}

	// Close writers and verify offline via golem audit -scope decisions and -scope all.
	if err := sess.closeLateMounts(); err != nil {
		t.Fatal(err)
	}
	if err := cpStore.Close(); err != nil {
		t.Fatal(err)
	}
	res := auditDecisionsWithEnv(ctx, root, getenv)
	if res.outcome != "valid" || res.checked != int64(len(entries)) {
		t.Fatalf("auditDecisions = %+v, want valid checked=%d", res, len(entries))
	}

	// Verify -scope all includes decisions when ledger is present.
	var auditOut, auditErr bytes.Buffer
	realScanners := auditScanners{
		workspace: func(ctx context.Context, r string) auditResult { return auditWorkspaceWithEnv(ctx, r, getenv) },
		memory: func(context.Context, string) auditResult {
			return auditResult{scope: "memory", assurance: "signed", outcome: "not-present"}
		},
		proofs:    auditProofs,
		decisions: func(ctx context.Context, r string) auditResult { return auditDecisionsWithEnv(ctx, r, getenv) },
	}
	if err := runAuditWith(ctx, []string{"-root", root, "-scope", "all"}, &auditOut, &auditErr, realScanners); err != nil {
		t.Fatalf("runAuditWith -scope all: %v\nstdout=%s\nstderr=%s", err, auditOut.String(), auditErr.String())
	}
	if !strings.Contains(auditOut.String(), "decisions: outcome=valid assurance=\"signed\"") {
		t.Fatalf("-scope all missing decisions line:\n%s", auditOut.String())
	}
}

func TestDecisionLedger_FeatureOffInvariance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx := context.Background()
	root, data := t.TempDir(), t.TempDir()
	getenv := testGetenv(data)

	argsDeny, _ := json.Marshal(map[string]string{"path": "x.txt", "content": "nope\n"})
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: argsDeny}},
		}}},
		{Response: provider.ChatResponse{Content: "denied ok"}},
	}}
	sess, cpStore := newWriteProvenanceSession(t, root, data, caller, modeAsk, nil)
	if sess.decisionLedgerActive() {
		t.Fatal("decision ledger must be off by default")
	}

	var out bytes.Buffer
	// Only one answer ("n\n") supplied; if a denial-reason prompt appeared it would read EOF or print the extra prompt.
	src := newScannerSource(strings.NewReader("n\n"), &out)
	if _, err := runOnce(ctx, &out, nil, sess, "try writing x.txt", src); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if strings.Contains(out.String(), "Denial reason") {
		t.Fatalf("feature-off run must never prompt for denial reason:\n%s", out.String())
	}

	// No decisions directory or DB file may exist on disk.
	dbPath, err := decisionLedgerDBPath(getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("feature-off created decision ledger file %s: err=%v", dbPath, err)
	}
	if _, err := os.Stat(filepath.Dir(dbPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("feature-off created decisions dir %s: err=%v", filepath.Dir(dbPath), err)
	}

	// Offline audit -scope decisions reports not-present when off; -scope all omits decisions line.
	if err := cpStore.Close(); err != nil {
		t.Fatal(err)
	}
	res := auditDecisionsWithEnv(ctx, root, getenv)
	if res.outcome != "not-present" {
		t.Fatalf("auditDecisions when absent = %+v, want not-present", res)
	}
	var auditOut, auditErr bytes.Buffer
	realScanners := auditScanners{
		workspace: func(ctx context.Context, r string) auditResult { return auditWorkspaceWithEnv(ctx, r, getenv) },
		memory: func(context.Context, string) auditResult {
			return auditResult{scope: "memory", assurance: "signed", outcome: "not-present"}
		},
		proofs:    auditProofs,
		decisions: func(ctx context.Context, r string) auditResult { return auditDecisionsWithEnv(ctx, r, getenv) },
	}
	if err := runAuditWith(ctx, []string{"-root", root, "-scope", "all"}, &auditOut, &auditErr, realScanners); err != nil {
		t.Fatalf("runAuditWith -scope all: %v\n%s", err, auditOut.String())
	}
	if strings.Contains(auditOut.String(), "decisions:") {
		t.Fatalf("-scope all must omit decisions when absent:\n%s", auditOut.String())
	}
	if _, err := os.Stat(filepath.Join(data, "golem", checkpointDirectory)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("feature off created checkpoint storage: %v", err)
	}
}

func TestDecisionLedger_WriteFailureSurfacesVisibly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, data := t.TempDir(), t.TempDir()
	store, err := openDecisionLedgerStore(ctx, testGetenv(data), root, nil)
	if err != nil {
		t.Fatalf("openDecisionLedgerStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.injectAppendErr = func() error { return errors.New("simulated disk full") }

	sess := &replSession{
		decisionLedger: true,
		decisions:      store,
	}
	var out bytes.Buffer
	sess.recordDecisionGoalSubmitted(&out, "some goal")
	if !strings.Contains(out.String(), "decision ledger error:") {
		t.Fatalf("write failure was not surfaced visibly: %q", out.String())
	}
}

func TestAuditDecisions_DetectsTamperAndDroppedEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	seedLedger := func(t *testing.T) (string, func(string) string, *decisionLedgerStore) {
		t.Helper()
		root, data := t.TempDir(), t.TempDir()
		getenv := testGetenv(data)
		store, err := openDecisionLedgerStore(ctx, getenv, root, nil)
		if err != nil {
			t.Fatalf("openDecisionLedgerStore: %v", err)
		}
		for _, g := range []string{"goal-1", "goal-2", "goal-3"} {
			if _, err := store.append(ctx, DecisionLedgerBody{
				EventType: DecisionEventGoalSubmitted,
				Digest:    agenttools.ContentHash([]byte(g)),
			}); err != nil {
				t.Fatalf("append %s: %v", g, err)
			}
		}
		return root, getenv, store
	}

	t.Run("tampered_entry_signature", func(t *testing.T) {
		t.Parallel()
		root, getenv, store := seedLedger(t)
		// Modify entry 2's JSON digest without re-signing.
		var raw string
		if err := store.db.QueryRowContext(ctx, `SELECT entry_json FROM decision_entries WHERE sequence = 2`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		tampered := strings.Replace(raw, agenttools.ContentHash([]byte("goal-2")), agenttools.ContentHash([]byte("goal-tampered")), 1)
		newHash := agenttools.ContentHash([]byte(tampered))
		if _, err := store.db.ExecContext(ctx, `UPDATE decision_entries SET entry_json = ?, entry_hash = ? WHERE sequence = 2`, tampered, newHash); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditDecisionsWithEnv(ctx, root, getenv)
		if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != "decision-invalid" {
			t.Fatalf("tampered entry audit = %+v, want violation/decision-invalid", res)
		}
	})

	t.Run("dropped_middle_entry", func(t *testing.T) {
		t.Parallel()
		root, getenv, store := seedLedger(t)
		if _, err := store.db.ExecContext(ctx, `DELETE FROM decision_entries WHERE sequence = 2`); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditDecisionsWithEnv(ctx, root, getenv)
		if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != "decision-chain" {
			t.Fatalf("dropped entry audit = %+v, want violation/decision-chain", res)
		}
	})

	t.Run("dropped_first_entry", func(t *testing.T) {
		t.Parallel()
		root, getenv, store := seedLedger(t)
		if _, err := store.db.ExecContext(ctx, `DELETE FROM decision_entries WHERE sequence = 1`); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		res := auditDecisionsWithEnv(ctx, root, getenv)
		if res.outcome != "violation" || len(res.diagnostics) == 0 || res.diagnostics[0].code != "decision-chain" {
			t.Fatalf("dropped first entry audit = %+v, want violation/decision-chain", res)
		}
	})
}
