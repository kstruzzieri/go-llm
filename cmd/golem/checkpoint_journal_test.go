package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
)

// newJournalFixture builds a checkpointJournal over a real Workspace and a
// fresh test store, plus the REAL mutating tools bound to that journal: the
// lifecycle tests drive write_file/edit_file, not synthetic Record calls.
func newJournalFixture(t *testing.T) (*checkpointJournal, []agent.Tool, string) {
	t.Helper()
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	s := openTestStore(t, root)
	j := newTestCheckpointJournal(t, ws, s)
	return j, agenttools.NewMutatingTools(ws, j), root
}

func toolByName(t *testing.T, tools []agent.Tool, name string) agent.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Spec().Name == name {
			return tool
		}
	}
	t.Fatalf("tool %s not found", name)
	return nil
}

// applyTool runs Plan then Invoke on the named tool with args, mirroring
// dispatch, and returns the tool result (internal Go errors fail the test
// unless wantInternal).
func applyTool(t *testing.T, tools []agent.Tool, name string, args map[string]any) agent.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	tool := toolByName(t, tools, name)
	pt, ok := tool.(agent.PlanningTool)
	if !ok {
		t.Fatalf("%s is not a PlanningTool", name)
	}
	if _, perr := pt.Plan(context.Background(), raw); perr != nil {
		t.Fatalf("%s Plan: %v", name, perr)
	}
	res, ierr := tool.Invoke(context.Background(), raw)
	if ierr != nil {
		t.Fatalf("%s Invoke internal error: %v", name, ierr)
	}
	return res
}

// beginTestTurn arms the journal with a cancellable run context and fails the
// test if the turn is refused.
func beginTestTurn(t *testing.T, j *checkpointJournal, goal string) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := j.beginTurn(context.Background(), goal, cancel); err != nil {
		t.Fatalf("beginTurn: %v", err)
	}
	return ctx, cancel
}

func mustSealTurn(t *testing.T, j *checkpointJournal) {
	t.Helper()
	if _, err := j.sealTurn(context.Background()); err != nil {
		t.Fatalf("sealTurn: %v", err)
	}
}

func TestCheckpointJournalGroupsRealWrites(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "one turn, three writes")
	if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"}); res.IsError {
		t.Fatalf("write a.txt: %s", res.Content)
	}
	if res := applyTool(t, tools, "write_file", map[string]any{"path": "b.txt", "content": "B1\n"}); res.IsError {
		t.Fatalf("write b.txt: %s", res.Content)
	}
	if res := applyTool(t, tools, "edit_file", map[string]any{"path": "a.txt", "old_string": "A1", "new_string": "A2"}); res.IsError {
		t.Fatalf("edit a.txt: %s", res.Content)
	}
	mustSealTurn(t, j)

	infos, err := j.store.list(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 1 || infos[0].state != checkpointCompleted || infos[0].files != 3 {
		t.Fatalf("infos = %+v, want one completed checkpoint with 3 files", infos)
	}
	groups, err := j.store.newestCompleted(context.Background(), 1)
	if err != nil {
		t.Fatalf("newestCompleted: %v", err)
	}
	g := groups[0]
	// Reverse mutation order: the edit of a.txt is newest.
	if g.files[0].path != "a.txt" || g.files[1].path != "b.txt" || g.files[2].path != "a.txt" {
		t.Fatalf("order = %s,%s,%s", g.files[0].path, g.files[1].path, g.files[2].path)
	}
	if string(g.files[2].priorContent) != "A0\n" || !g.files[2].existed {
		t.Fatalf("first write prior = %+v", g.files[2])
	}
	if g.files[1].existed {
		t.Fatalf("b.txt create marked existed")
	}
	if string(g.files[0].priorContent) != "A1\n" {
		t.Fatalf("edit prior = %q, want the intermediate content", g.files[0].priorContent)
	}
	for _, f := range g.files {
		if !f.applied {
			t.Fatalf("file %s not applied after commit", f.path)
		}
	}
}

func TestCheckpointJournalMutationFreeTurnLeavesNoRow(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "just chatting")
	mustSealTurn(t, j)
	infos, err := j.store.list(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("infos = %+v, want none for a mutation-free turn", infos)
	}
}

func TestCheckpointJournalSeparateTurnsSeparateCheckpoints(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "turn one")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	_, _ = beginTestTurn(t, j, "turn two")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A2\n"})
	mustSealTurn(t, j)

	infos, err := j.store.list(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(infos) != 2 || infos[0].goal != "turn two" || infos[1].goal != "turn one" {
		t.Fatalf("infos = %+v", infos)
	}
}

func TestCheckpointJournalCanonicalAliasSharesChain(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "aliases")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "./a.txt", "content": "A2\n"})
	mustSealTurn(t, j)
	groups, err := j.store.newestCompleted(context.Background(), 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v %d", err, len(groups))
	}
	for _, f := range groups[0].files {
		if f.path != "a.txt" {
			t.Fatalf("stored path = %q, want canonical a.txt", f.path)
		}
	}
	if len(groups[0].files) != 2 {
		t.Fatalf("files = %d, want 2 records on one chain", len(groups[0].files))
	}
}

func TestCheckpointJournalRecordCompatibilityRefuses(t *testing.T) {
	t.Parallel()
	j, _, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("after-a.txt"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, _ := beginTestTurn(t, j, "compat")
	j.Record(testRec("a.txt", "A0", true))
	_, sealErr := j.sealTurn(context.Background())
	if ctx.Err() == nil || sealErr == nil {
		t.Fatal("Record must latch and cancel: it did not observe a mutation")
	}
	entries, err := j.store.scanReceipts(context.Background(), 0, 100)
	if err != nil || len(entries) != 0 {
		t.Fatalf("Record manufactured evidence: %d, %v", len(entries), err)
	}

}

func TestCheckpointPrepareSerializesThroughResolution(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "serialize")

	p1, err := j.Prepare(testRec("a.txt", "A0", true))
	if err != nil {
		t.Fatalf("first Prepare: %v", err)
	}
	done := make(chan int64, 1)
	entered := make(chan struct{})
	go func() {
		close(entered) // handshake: the goroutine is about to call Prepare
		p2, err := j.Prepare(testRec("b.txt", "B0", true))
		if err != nil {
			done <- -1
			return
		}
		if err := j.ws.WriteFileAtomic("b.txt", []byte("after-b.txt")); err != nil {
			done <- -1
			return
		}
		if err := p2.Commit(); err != nil {
			done <- -1
			return
		}
		done <- 1
	}()
	<-entered
	// The second Prepare must block until p1 resolves. A negative assertion
	// needs a grace window: a non-serializing implementation finishes its
	// SQLite insert well inside 100ms of polling, while a correct one stays
	// blocked on the serialization slot for the entire window.
	for i := 0; i < 100; i++ {
		select {
		case <-done:
			t.Fatal("second Prepare completed before the first resolved")
		case <-time.After(time.Millisecond):
		}
	}
	if err := j.ws.WriteFileAtomic("a.txt", []byte("after-a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := p1.Commit(); err != nil {
		t.Fatalf("commit p1: %v", err)
	}
	if got := <-done; got != 1 {
		t.Fatalf("second prepare/commit failed")
	}
	mustSealTurn(t, j)
	groups, err := j.store.newestCompleted(context.Background(), 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	// Reverse order: b.txt (second) first — DB order matched resolution order.
	if groups[0].files[0].path != "b.txt" || groups[0].files[1].path != "a.txt" {
		t.Fatalf("order = %s,%s", groups[0].files[0].path, groups[0].files[1].path)
	}
}

func TestCheckpointJournalPrepareFailureLatchesAndCancels(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	ctx, _ := beginTestTurn(t, j, "doomed")
	if err := j.store.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	if !res.IsError {
		t.Fatal("want tool error when prepare fails")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("prepare failure changed workspace")
	}
	if ctx.Err() == nil {
		t.Fatal("prepare failure must cancel the run context (D7)")
	}
	if _, err := j.sealTurn(context.Background()); err == nil {
		t.Fatal("sealTurn must surface the latched failure")
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("beginTurn must refuse while the journal is latched")
	}
}

func TestCheckpointJournalCommitFailureLatchesAndCancels(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	ctx, _ := beginTestTurn(t, j, "doomed")
	p, err := j.Prepare(testRec("a.txt", "A0", true))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := j.ws.WriteFileAtomic("a.txt", []byte("after-a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := j.store.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if err := p.Commit(); err == nil {
		t.Fatal("want commit error on a dead store")
	}
	if ctx.Err() == nil {
		t.Fatal("commit failure must cancel the run context (D7)")
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("beginTurn must refuse while latched")
	}
}

func TestCheckpointJournalSealFailureLatches(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	if err := j.store.db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	if _, err := j.sealTurn(context.Background()); err == nil {
		t.Fatal("want seal failure on a dead store")
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("beginTurn must refuse after a seal failure")
	}
}

func TestCheckpointJournalHardeningFailureLatches(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	ctx, _ := beginTestTurn(t, j, "turn")
	// Point the store's hardening target at a directory: SecureDBFiles then
	// fails on every mutation, and per the spec a hardening failure is an
	// operation failure.
	j.store.dbPath = t.TempDir()
	res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	if !res.IsError {
		t.Fatal("want tool error when hardening fails")
	}
	if ctx.Err() == nil {
		t.Fatal("hardening failure must cancel the run context")
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("beginTurn must refuse after a hardening failure")
	}
}

func TestCheckpointMarkRestoredHardeningFailureLatches(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)

	ctx := context.Background()
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v, %d group(s)", err, len(groups))
	}
	group := groups[0]
	if err := j.store.markUndoing(ctx, []int64{group.id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}

	dbPath := j.store.dbPath
	badDBPath := t.TempDir()
	j.crashAfterRestore = func(string) { j.store.dbPath = badDBPath }
	group.state = checkpointUndoing
	var out bytes.Buffer
	if j.restoreGroups(ctx, &out, []checkpointGroup{group}) {
		t.Fatal("restoreFile reported success despite hardening failure")
	}
	// The record committed before hardening failed: the line never says the
	// file was not restored or its record not saved (#917 B5).
	if want := "undid a.txt\nundo failed for a.txt: the undo was recorded, but the checkpoint database files could not be re-secured\nundo interrupted; run /undo to resume\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A0\n" {
		t.Fatalf("a.txt = %q,%v, want restored A0", got, ok)
	}

	// markRestored committed before hardening failed. Clear the completed undo
	// so beginTurn can only refuse because the journal latched the failure.
	j.store.dbPath = dbPath
	if err := j.store.deleteRestored(ctx, group.id); err != nil {
		t.Fatalf("deleteRestored cleanup: %v", err)
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil ||
		!strings.Contains(err.Error(), "checkpoint journal disabled") {
		t.Fatalf("beginTurn = %v, want refusal from latched markRestored failure", err)
	}
}

func TestCheckpointDeleteRestoredHardeningFailureLatches(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	ctx := context.Background()
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v, %d group(s)", err, len(groups))
	}
	if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	for _, f := range groups[0].files {
		if err := j.store.testCommitInverse(ctx, f.id); err != nil {
			t.Fatalf("markRestored: %v", err)
		}
	}
	groups, err = j.store.undoingGroups(ctx)
	if err != nil || len(groups) != 1 {
		t.Fatalf("undoingGroups: %v, %d group(s)", err, len(groups))
	}

	j.store.dbPath = t.TempDir()
	var out bytes.Buffer
	if j.restoreGroups(ctx, &out, groups) {
		t.Fatal("restoreGroups reported success despite hardening failure")
	}
	// The delete committed before hardening failed: the line never says the
	// checkpoint could not be removed (#917 B5).
	if want := "undid checkpoint: turn [receipts verified]\nundo failed: the undo was recorded, but the checkpoint database files could not be re-secured\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Fatalf("delete did not commit before hardening failed: %v", ids)
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("post-delete hardening failure must latch")
	}
}

func TestCheckpointResumeReceiptsOnHardeningFailure(t *testing.T) {
	t.Parallel()
	for _, reconciled := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed-inverse=%t", reconciled), func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			beginTestTurn(t, j, "turn")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"}); res.IsError {
				t.Fatal(res.Content)
			}
			mustSealTurn(t, j)
			ctx := t.Context()
			groups, err := j.store.newestCompleted(ctx, 1)
			if err != nil || len(groups) != 1 {
				t.Fatalf("completed groups: %v, %v", groups, err)
			}
			if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
				t.Fatal(err)
			}
			want := "undo target reached; no applied receipt\nundid a.txt\n"
			if reconciled {
				f := groups[0].files[0]
				if err := j.store.testCommitInverse(ctx, f.id); err != nil {
					t.Fatal(err)
				}
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET restored=0, inverse_mutation_id=NULL WHERE id=?`, f.id)
				want = "undid a.txt (reconciled applied receipt)\n"
			}
			j.store.dbPath = t.TempDir()
			out := runUndo(t, j, 1)
			if !strings.HasPrefix(out, want+"undo failed for a.txt: ") || strings.Count(out, want) != 1 {
				t.Errorf("committed undo receipt missing before failure: %q", out)
			}
		})
	}
}

func TestCheckpointQuotaWithHardeningFailureLatches(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	j.store.maxPriorBytes = 100
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("x", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, _ := beginTestTurn(t, j, "quota and hardening")
	j.store.dbPath = t.TempDir()
	res := applyTool(t, tools, "write_file", map[string]any{"path": "big.txt", "content": "new\n"})
	if !res.IsError {
		t.Fatal("want quota refusal")
	}
	if ctx.Err() == nil {
		t.Fatal("failure must cancel the current turn")
	}
	if _, err := j.sealTurn(context.Background()); !errors.Is(err, errCheckpointQuota) {
		t.Fatalf("sealTurn = %v, want quota error retained", err)
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("combined quota and hardening failure must latch")
	}
}

func TestCheckpointQuotaCancelsTurnWithoutPoisoningJournal(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	j.store.maxPriorBytes = 100
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("x", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, _ := beginTestTurn(t, j, "quota turn")
	if res := applyTool(t, tools, "write_file", map[string]any{"path": "small.txt", "content": "s\n"}); res.IsError {
		t.Fatalf("small write: %s", res.Content)
	}
	// Overwriting big.txt needs 200 prior bytes; the cap is 100 and nothing
	// is prunable -> expected policy refusal.
	res := applyTool(t, tools, "write_file", map[string]any{"path": "big.txt", "content": "new\n"})
	if !res.IsError {
		t.Fatal("want quota refusal")
	}
	if ctx.Err() == nil {
		t.Fatal("quota refusal must cancel the current turn")
	}
	// big.txt untouched: the refusal happened before the workspace write.
	got, err := os.ReadFile(filepath.Join(root, "big.txt"))
	if err != nil || len(got) != 200 {
		t.Fatalf("big.txt = %d bytes,%v want untouched 200", len(got), err)
	}
	_, serr := j.sealTurn(context.Background())
	if serr == nil || !errors.Is(serr, errCheckpointQuota) {
		t.Fatalf("sealTurn = %v, want the quota refusal surfaced", serr)
	}
	// The applied small write is sealed and the journal is NOT poisoned.
	infos, err := j.store.list(context.Background())
	if err != nil || len(infos) != 1 || infos[0].state != checkpointCompleted || infos[0].files != 1 {
		t.Fatalf("infos = %+v, %v — want the applied work sealed", infos, err)
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err != nil {
		t.Fatalf("beginTurn after quota refusal must be allowed: %v", err)
	}
}

func TestCheckpointJournalBeginTurnRefusedWhileUndoing(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	groups, err := j.store.newestCompleted(context.Background(), 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	err = j.beginTurn(context.Background(), "blocked", func() {})
	if !errors.Is(err, errInterruptedUndoPending) {
		t.Fatalf("beginTurn = %v, want errInterruptedUndoPending", err)
	}
}

func TestCheckpointJournalCanceledBeginTurnDoesNotLatch(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := j.beginTurn(ctx, "canceled", func() {}); !errors.Is(err, context.Canceled) {
		t.Fatalf("beginTurn = %v, want context.Canceled", err)
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err != nil {
		t.Fatalf("fresh turn refused after transient cancellation: %v", err)
	}
}

func TestCheckpointRecoveryForwardWindows(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	s := openTestStore(t, root)
	ctx := context.Background()

	// Stage one crashed turn with three windows:
	// a.txt: prepared, write never landed (live == prior).
	// b.txt: prepared create, rename landed (live == new content), no commit.
	// c.txt: prepared + committed, seal never ran.
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.testPrepareIntent(ctx, "crashed", testNow, testRec("a.txt", "A0", true)); err != nil {
		t.Fatalf("prepare a: %v", err)
	}
	if _, _, err := s.testPrepareIntent(ctx, "crashed", testNow, testRec("b.txt", "", false)); err != nil {
		t.Fatalf("prepare b: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("B1"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, fc, err := s.testPrepareIntent(ctx, "crashed", testNow, testRec("c.txt", "", false))
	if err != nil {
		t.Fatalf("prepare c: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "c.txt"), []byte("C1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.testCommitIntent(ctx, fc); err != nil {
		t.Fatalf("commit c: %v", err)
	}

	j := newTestCheckpointJournal(t, ws, s)
	notice, err := recoverJoined(ctx, j)
	if err != nil {
		t.Fatalf("recoverStartup: %v", err)
	}
	if notice == "" {
		t.Fatal("want a startup notice for a recovered checkpoint")
	}
	groups, err := s.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v %d", err, len(groups))
	}
	var paths []string
	for _, f := range groups[0].files {
		paths = append(paths, f.path)
		if !f.applied {
			t.Errorf("%s not applied after recovery", f.path)
		}
	}
	// a.txt's never-landed intent is dropped; b and c survive as applied.
	if len(paths) != 2 || paths[0] != "c.txt" || paths[1] != "b.txt" {
		t.Fatalf("recovered rows = %v, want [c.txt b.txt]", paths)
	}
}

func TestCheckpointRecoveryDropsAllNeverLandedIntents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.testPrepareIntent(ctx, "crashed", testNow, testRec("a.txt", "A0", true)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	j := newTestCheckpointJournal(t, ws, s)
	notice, err := recoverJoined(ctx, j)
	if err != nil {
		t.Fatalf("recoverStartup: %v", err)
	}
	if !strings.Contains(notice, "1 unconfirmed mutation attempt(s)") {
		t.Fatalf("missing unresolved evidence notice: %q", notice)
	}
	if ids := listIDs(t, s); len(ids) != 0 {
		t.Fatalf("ids = %v, want the empty recovered checkpoint deleted", ids)
	}
}

func TestCheckpointRecoveryReadErrorFailsStartup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.testPrepareIntent(ctx, "crashed", testNow, testRec("a.txt", "A0", true)); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// Replace the file with a symlink: classification must refuse to guess.
	if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hosts", filepath.Join(root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	j := newTestCheckpointJournal(t, ws, s)
	if err := j.recoverStartup(ctx, nil); err == nil {
		t.Fatal("recoverStartup must fail on an unclassifiable path")
	}
	// The row stays open for a later, informed decision.
	groups, gerr := s.loadGroups(ctx, checkpointOpen, 0, false)
	if gerr != nil || len(groups) != 1 || len(groups[0].files) != 1 {
		t.Fatalf("open groups after failed recovery = %+v, %v", groups, gerr)
	}
}

func TestCheckpointRecoveryPathErrorIsControlSafe(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	path := "safe.txt\nforged: recovery succeeded\x1b[31m"
	ctx := context.Background()
	if _, _, err := j.store.testPrepareIntent(ctx, "crashed", testNow, testRec(path, "A0", true)); err != nil {
		t.Fatalf("prepareIntent: %v", err)
	}
	j.ws.SetScopeGuard(func(rel string, _ bool) error {
		return &os.PathError{Op: "open", Path: rel, Err: os.ErrPermission}
	})

	err := j.recoverStartup(ctx, nil)
	if err == nil {
		t.Fatal("recoverStartup succeeded despite the path error")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("recoverStartup error = %v, want wrapped permission error", err)
	}
	got := err.Error()
	if strings.Contains(got, "\nforged:") || strings.Contains(got, "\x1b") {
		t.Fatalf("recovery error contains a forged line or ANSI escape: %q", got)
	}
	if want := "safe.txt\\nforged: recovery succeeded\\x1b[31m"; !strings.Contains(got, want) {
		t.Fatalf("recoverStartup error = %q, want control-safe path %q", got, want)
	}
}

// runUndo executes /undo's engine directly, returning its printed output.
func runUndo(t *testing.T, j *checkpointJournal, n int) string {
	t.Helper()
	var out bytes.Buffer
	j.undo(context.Background(), &out, n)
	return out.String()
}

// readWorkspace returns file bytes, or nil,false when absent.
func readWorkspace(t *testing.T, root, rel string) ([]byte, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if os.IsNotExist(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return b, true
}

func TestCheckpointUndoMultiFileTurn(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "b.txt", "content": "B1\n"})
	mustSealTurn(t, j)

	out := runUndo(t, j, 1)
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A0\n" {
		t.Errorf("a.txt = %q,%v, want A0 restored; output: %s", got, ok, out)
	}
	if _, ok := readWorkspace(t, root, "b.txt"); ok {
		t.Errorf("b.txt still exists, want the created file removed")
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints after undo = %v, want none", ids)
	}
}

func TestCheckpointUndoPathOutputIsControlSafe(t *testing.T) {
	t.Parallel()
	j, tools, _ := newJournalFixture(t)
	path := "safe.txt\nforged: undid checkpoint\x1b[31m"
	_, _ = beginTestTurn(t, j, "turn")
	if res := applyTool(t, tools, "write_file", map[string]any{"path": path, "content": "A1\n"}); res.IsError {
		t.Fatalf("write malicious path: %s", res.Content)
	}
	mustSealTurn(t, j)

	out := runUndo(t, j, 1)
	if strings.Contains(out, "\nforged:") || strings.Contains(out, "\x1b") {
		t.Fatalf("undo output contains a forged line or ANSI escape: %q", out)
	}
	if want := "undid safe.txt\\nforged: undid checkpoint\\x1b[31m\n"; !strings.Contains(out, want) {
		t.Fatalf("undo output = %q, want control-safe path line %q", out, want)
	}
}

func TestCheckpointUndoDoubleWrite(t *testing.T) {
	t.Parallel()
	// Same path written twice in ONE turn: only reverse mutation order can
	// unwind it — forward order hits a hash mismatch on the older record.
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "double write")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A2\n"})
	mustSealTurn(t, j)

	runUndo(t, j, 1)
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A0\n" {
		t.Errorf("a.txt = %q,%v, want A0", got, ok)
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none", ids)
	}
}

func TestCheckpointUndoMultiTurnChain(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "t1")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	_, _ = beginTestTurn(t, j, "t2")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A2\n"})
	mustSealTurn(t, j)

	runUndo(t, j, 2)
	if _, ok := readWorkspace(t, root, "a.txt"); ok {
		t.Errorf("a.txt exists, want absent after unwinding both turns")
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none", ids)
	}
}

func TestCheckpointUndoCanonicalPathAliases(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "t1")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	_, _ = beginTestTurn(t, j, "t2")
	applyTool(t, tools, "write_file", map[string]any{"path": "./a.txt", "content": "A2\n"})
	mustSealTurn(t, j)

	runUndo(t, j, 2)
	if _, ok := readWorkspace(t, root, "a.txt"); ok {
		t.Errorf("a.txt exists, want absent (aliases must share one chain)")
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none", ids)
	}
}

func TestCheckpointUndoCaseAliasesShareChain(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	probe := filepath.Join(root, "CaseProbe")
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
		t.Fatal(err)
	}
	probeInfo, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(filepath.Join(root, "caseprobe"))
	if err != nil || !os.SameFile(probeInfo, aliasInfo) {
		t.Skip("filesystem is case-sensitive")
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}

	_, _ = beginTestTurn(t, j, "t1")
	applyTool(t, tools, "write_file", map[string]any{"path": "Case.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	_, _ = beginTestTurn(t, j, "t2")
	applyTool(t, tools, "write_file", map[string]any{"path": "case.txt", "content": "A2\n"})
	mustSealTurn(t, j)

	out := runUndo(t, j, 2)
	if strings.Contains(out, "cannot undo") {
		t.Fatalf("case aliases split the undo chain: %s", out)
	}
	if _, ok := readWorkspace(t, root, "Case.txt"); ok {
		t.Error("Case.txt exists, want absent after unwinding both turns")
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none", ids)
	}
}

func TestCheckpointUndoCreatedFileAlreadyAbsent(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "create")
	applyTool(t, tools, "write_file", map[string]any{"path": "gone.txt", "content": "G1\n"})
	mustSealTurn(t, j)
	if err := os.Remove(filepath.Join(root, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	runUndo(t, j, 1)
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none (already-absent create is the desired end state)", ids)
	}
}

// An unreachable root reads as not-exist too; it must not pass for the
// already-absent end state while the created file lives on in the moved root.
func TestCheckpointUndoCreatedFileRefusesUnreachableRoot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		replaced bool
	}{
		{name: "vanished"},
		{name: "replaced", replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			_, _ = beginTestTurn(t, j, "create")
			applyTool(t, tools, "write_file", map[string]any{"path": "gone.txt", "content": "G1\n"})
			mustSealTurn(t, j)
			moved := root + "-moved"
			if err := os.Rename(root, moved); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(moved) })
			if tc.replaced {
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
			}

			out := runUndo(t, j, 1)
			if out != "cannot undo gone.txt: file changed since golem wrote it\n" {
				t.Fatalf("undo with unreachable root = %q, want refusal", out)
			}
			if _, err := os.Stat(filepath.Join(moved, "gone.txt")); err != nil {
				t.Fatalf("refused undo must leave the created file in the moved root: %v", err)
			}
			if ids := listIDs(t, j.store); len(ids) != 1 {
				t.Fatalf("checkpoints = %v, want the checkpoint kept while the root is unreachable; output: %s", ids, out)
			}

			if tc.replaced {
				if err := os.Remove(root); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(moved, root); err != nil {
				t.Fatal(err)
			}
			out = runUndo(t, j, 1)
			if _, ok := readWorkspace(t, root, "gone.txt"); ok {
				t.Errorf("gone.txt still exists after undo with the root restored; output: %s", out)
			}
			if ids := listIDs(t, j.store); len(ids) != 0 {
				t.Errorf("checkpoints = %v, want none after undo with the root restored", ids)
			}
		})
	}
}

func TestCheckpointUndoRefusesWhenTooFew(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "only")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)

	out := runUndo(t, j, 3)
	if !strings.Contains(out, "cannot undo 3: only 1 checkpoint(s) available") {
		t.Errorf("output = %q", out)
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A1\n" {
		t.Errorf("a.txt = %q,%v, want untouched", got, ok)
	}
}

func TestCheckpointUndoNothingToUndo(t *testing.T) {
	t.Parallel()
	j, _, _ := newJournalFixture(t)
	if out := runUndo(t, j, 1); !strings.Contains(out, "nothing to undo") {
		t.Errorf("output = %q", out)
	}
}

func TestCheckpointUndoDivergenceZeroPartialWrites(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	// b.txt pre-exists so its record is a MODIFY: absence, symlink, and
	// directory replacement are then divergences, not the tolerated
	// created-file-already-absent case.
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("B0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "b.txt", "content": "B1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "c.txt", "content": "C1\n"})
	mustSealTurn(t, j)

	divergences := []struct {
		name   string
		mutate func(t *testing.T)
		bState string // expected b.txt content after refused undo ("" = absent)
	}{
		{"rewritten", func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("B-ext\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "B-ext\n"},
		{"removed", func(t *testing.T) {
			if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"symlink", func(t *testing.T) {
			_ = os.Remove(filepath.Join(root, "b.txt"))
			if err := os.Symlink("/etc/hosts", filepath.Join(root, "b.txt")); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"directory", func(t *testing.T) {
			_ = os.Remove(filepath.Join(root, "b.txt"))
			if err := os.Mkdir(filepath.Join(root, "b.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, d := range divergences {
		t.Run(d.name, func(t *testing.T) {
			d.mutate(t)
			out := runUndo(t, j, 1)
			if !strings.Contains(out, "cannot undo b.txt: file changed since golem wrote it") {
				t.Errorf("output = %q, want the exact refusal for b.txt", out)
			}
			// ZERO partial writes on every divergence class.
			if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A1\n" {
				t.Errorf("a.txt = %q,%v, want untouched A1", got, ok)
			}
			if got, ok := readWorkspace(t, root, "c.txt"); !ok || string(got) != "C1\n" {
				t.Errorf("c.txt = %q,%v, want untouched C1", got, ok)
			}
			infos, err := j.store.list(context.Background())
			if err != nil || len(infos) != 1 || infos[0].state != checkpointCompleted {
				t.Errorf("infos = %+v, %v — records must stay completed", infos, err)
			}
			// wantB documents the staged state; symlink/dir classes leave
			// non-regular entries readWorkspace cannot read, so only check
			// the regular-file classes.
			if d.name == "rewritten" {
				if got, _ := readWorkspace(t, root, "b.txt"); string(got) != d.bState {
					t.Errorf("b.txt = %q, want %q untouched", got, d.bState)
				}
			}
			// Restore b.txt to the recorded after state for the next class.
			_ = os.RemoveAll(filepath.Join(root, "b.txt"))
			if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("B1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckpointUndoResumeSkipsRestoredEvenAfterUserEdit(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	applyTool(t, tools, "write_file", map[string]any{"path": "b.txt", "content": "B1\n"})
	mustSealTurn(t, j)
	ctx := context.Background()

	// Simulate a crash mid-undo: intent committed, the newest file (b.txt in
	// reverse order) restored on disk AND flagged, a.txt untouched.
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	b := groups[0].files[0]
	if b.path != "b.txt" {
		t.Fatalf("reverse order: first file = %s, want b.txt", b.path)
	}
	if err := os.Remove(filepath.Join(root, "b.txt")); err != nil {
		t.Fatal(err)
	}
	if err := j.store.testCommitInverse(ctx, b.id); err != nil {
		t.Fatalf("markRestored: %v", err)
	}
	// The user recreates b.txt after the crash: a restored row must be
	// skipped regardless of the file's current state.
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("B-user\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runUndo(t, j, 1)
	if !strings.Contains(out, "resumed interrupted undo") {
		t.Errorf("output = %q, want resume message", out)
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A0\n" {
		t.Errorf("a.txt = %q,%v, want A0 restored by resume", got, ok)
	}
	if got, ok := readWorkspace(t, root, "b.txt"); !ok || string(got) != "B-user\n" {
		t.Errorf("b.txt = %q,%v, want the user's post-crash content untouched", got, ok)
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none after completed resume", ids)
	}
}

func TestCheckpointUndoResumeIdempotentAfterContentRestore(t *testing.T) {
	t.Parallel()
	// Crash BETWEEN the content restore and the progress flag: live state is
	// already the target; resume must mark, not rewrite or refuse.
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	ctx := context.Background()
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runUndo(t, j, 1)
	if !strings.Contains(out, "resumed interrupted undo") {
		t.Errorf("output = %q", out)
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A0\n" {
		t.Errorf("a.txt = %q,%v, want A0", got, ok)
	}
	if ids := listIDs(t, j.store); len(ids) != 0 {
		t.Errorf("checkpoints = %v, want none", ids)
	}
}

func TestCheckpointUndoInterruptedTakesPriorityOverN(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "t1")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	_, _ = beginTestTurn(t, j, "t2")
	applyTool(t, tools, "write_file", map[string]any{"path": "b.txt", "content": "B1\n"})
	mustSealTurn(t, j)
	ctx := context.Background()
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}

	out := runUndo(t, j, 2) // n=2 must NOT touch t1 while a resume is pending
	if !strings.Contains(out, "resumed interrupted undo") {
		t.Errorf("output = %q", out)
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || string(got) != "A1\n" {
		t.Errorf("a.txt = %q,%v — /undo 2 touched t1 during a resume", got, ok)
	}
	if _, ok := readWorkspace(t, root, "b.txt"); ok {
		t.Errorf("b.txt exists, want the resume to have removed it")
	}
}

func TestCheckpointUndoResumeDivergenceRetainsRecord(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	_, _ = beginTestTurn(t, j, "turn")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
	mustSealTurn(t, j)
	ctx := context.Background()
	groups, err := j.store.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("A-ext\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	out := runUndo(t, j, 1)
	if !strings.Contains(out, "cannot undo a.txt: file changed since golem wrote it") {
		t.Errorf("output = %q", out)
	}
	infos, err := j.store.list(ctx)
	if err != nil || len(infos) != 1 || infos[0].state != checkpointUndoing {
		t.Errorf("infos = %+v, %v — the undoing record must be retained", infos, err)
	}
	if got, _ := readWorkspace(t, root, "a.txt"); string(got) != "A-ext\n" {
		t.Errorf("a.txt = %q, want the divergent content untouched", got)
	}
}

// --- #443 Task 8: tracked-mode guard on durable undo ---

// prepareTrackedCreate simulates a promotion inside the open turn: the file
// lands with the recorded mode and the journal sees a tracked create.
func prepareTrackedCreate(t *testing.T, j *checkpointJournal, root, rel, content string, mode os.FileMode) {
	t.Helper()
	rec := agenttools.MutationRecord{
		Path:        rel,
		Existed:     false,
		AfterHash:   agenttools.ContentHash([]byte(content)),
		Summary:     "promote " + rel,
		At:          time.Now(),
		TrackedMode: true,
		AfterMode:   mode,
	}
	prepared, err := j.Prepare(rec)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	p := filepath.Join(root, rel)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	if err := prepared.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestCheckpointUndoTrackedModeGuard(t *testing.T) {
	t.Parallel()
	j, _, root := newJournalFixture(t)
	beginTestTurn(t, j, "promote artifact")
	prepareTrackedCreate(t, j, root, "promoted.txt", "artifact", 0o640)
	mustSealTurn(t, j)

	p := filepath.Join(root, "promoted.txt")
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	j.undo(context.Background(), &out, 1)
	if !strings.Contains(out.String(), "cannot undo") {
		t.Fatalf("mode drift with identical bytes must refuse before any change: %q", out.String())
	}
	if _, err := os.Lstat(p); err != nil {
		t.Fatal("refused undo must not delete the file")
	}

	if err := os.Chmod(p, 0o640); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	j.undo(context.Background(), &out, 1)
	if !strings.Contains(out.String(), "undid checkpoint") {
		t.Fatalf("exact mode must permit undo: %q", out.String())
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("undo must delete the promoted create, err=%v", err)
	}
}

// TestCheckpointUndoTrackedModeChain covers the simulation case: a tracked
// create in one turn, then a legacy write_file update of the same path in a
// later turn. WriteFileAtomic preserves permission bits, so the simulated
// state after undoing the legacy update carries the live mode, and the
// tracked create's guard must accept it end to end.
func TestCheckpointUndoTrackedModeChain(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	beginTestTurn(t, j, "promote artifact")
	prepareTrackedCreate(t, j, root, "chain.txt", "first", 0o640)
	mustSealTurn(t, j)

	beginTestTurn(t, j, "legacy update")
	res := applyTool(t, tools, "write_file", map[string]any{"path": "chain.txt", "content": "second"})
	if res.IsError {
		t.Fatalf("legacy update failed: %s", res.Content)
	}
	mustSealTurn(t, j)

	fi, err := os.Lstat(filepath.Join(root, "chain.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("fixture assumption broken: WriteFileAtomic changed the mode to %v", fi.Mode().Perm())
	}

	var out strings.Builder
	j.undo(context.Background(), &out, 2)
	if strings.Contains(out.String(), "cannot undo") {
		t.Fatalf("chain undo must accept the carried mode: %q", out.String())
	}
	if _, err := os.Lstat(filepath.Join(root, "chain.txt")); !os.IsNotExist(err) {
		t.Fatalf("chain undo must remove the created file, err=%v", err)
	}
}

func TestCheckpointUndoLegacyRecordsIgnoreMode(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	beginTestTurn(t, j, "legacy create")
	res := applyTool(t, tools, "write_file", map[string]any{"path": "legacy.txt", "content": "bytes"})
	if res.IsError {
		t.Fatalf("write failed: %s", res.Content)
	}
	mustSealTurn(t, j)
	if err := os.Chmod(filepath.Join(root, "legacy.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	j.undo(context.Background(), &out, 1)
	if strings.Contains(out.String(), "cannot undo") {
		t.Fatalf("legacy records must keep byte-hash-only semantics: %q", out.String())
	}
}

// Removing intent/applied recording, or attributing equal bytes to no operation,
// must fail this real write/edit sequence.
func TestCheckpointJournalSignedRealTransitions(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	beginTestTurn(t, j, "signed transitions")
	operations := []struct {
		tool          string
		args          map[string]any
		before, after string
	}{
		{"write_file", map[string]any{"path": "./a.txt", "content": "abc"}, "absent", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
		{"write_file", map[string]any{"path": "a.txt", "content": "abc"}, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
		{"edit_file", map[string]any{"path": "a.txt", "old_string": "abc", "new_string": "x"}, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"},
		{"write_file", map[string]any{"path": "a.txt", "content": ""}, "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
	}
	for _, op := range operations {
		if res := applyTool(t, tools, op.tool, op.args); res.IsError {
			t.Fatal(res.Content)
		}
	}
	mustSealTurn(t, j)
	entries, err := j.store.scanReceipts(context.Background(), 0, 100)
	if err != nil || len(entries) != len(operations) {
		t.Fatalf("receipts = %d, %v; want four signed operations", len(entries), err)
	}
	seen := map[string]bool{}
	for i, entry := range entries {
		intent, err := agenttools.DecodeMutationReceipt(entry.intentJSON)
		if err != nil {
			t.Fatal(err)
		}
		applied, err := agenttools.DecodeMutationReceipt(entry.appliedJSON)
		if err != nil {
			t.Fatal(err)
		}
		if intent.Body.Kind != "intent" || applied.Body.Kind != "applied" || intent.Body.Path != "a.txt" || intent.Body.BeforeHash != operations[i].before || intent.Body.AfterHash != operations[i].after || intent.Body.AfterMode != nil || intent.Body.UndoOf != "" || len(intent.Body.WorkspaceHash) != 64 || seen[intent.Body.MutationID] {
			t.Fatalf("wrong transition: %+v", intent.Body)
		}
		seen[intent.Body.MutationID] = true
		if err := matchingAppliedReceipt(intent, applied); err != nil {
			t.Fatal(err)
		}
		if err := agenttools.VerifyMutationReceipt(context.Background(), j.verifier, intent); err != nil {
			t.Fatal(err)
		}
		if err := agenttools.VerifyMutationReceipt(context.Background(), j.verifier, applied); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := readWorkspace(t, root, "a.txt"); !ok || len(got) != 0 {
		t.Fatalf("truncate = %q,%v", got, ok)
	}
}

func newTestCheckpointJournal(t *testing.T, ws *agenttools.Workspace, store *checkpointStore) *checkpointJournal {
	t.Helper()
	signer, err := signing.NewHMAC(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return newCheckpointJournal(ws, store, signer, signer)
}

// Wrap only the cryptographic dependency to observe order or force a hardware/key
// failure. Filesystem mutation and SQLite persistence remain real.
type journalTestSigner struct {
	signing.Signer
	sign func(context.Context, agenttools.MutationReceiptBody) error
}

func (s journalTestSigner) Sign(ctx context.Context, domain string, payload []byte) (signing.Signature, error) {
	var body agenttools.MutationReceiptBody
	if err := json.Unmarshal(payload, &body); err != nil {
		return signing.Signature{}, err
	}
	if err := s.sign(ctx, body); err != nil {
		return signing.Signature{}, err
	}
	return s.Signer.Sign(ctx, domain, payload)
}

func TestCheckpointJournalSigningOrderAndFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"", "intent", "applied"} {
		t.Run("fail-"+failure, func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			runCtx, _ := beginTestTurn(t, j, "sign order")
			calls := []string{}
			j.signer = journalTestSigner{Signer: j.signer, sign: func(ctx context.Context, body agenttools.MutationReceiptBody) error {
				if ctx.Err() != nil {
					t.Fatal("signer received canceled bookkeeping context")
				}
				calls = append(calls, body.Kind)
				got, err := os.ReadFile(filepath.Join(root, "a.txt"))
				if err != nil {
					t.Fatal(err)
				}
				want := "old"
				if body.Kind == "applied" {
					want = "abc"
				}
				if string(got) != want {
					t.Fatalf("%s signed with file = %q, want %q", body.Kind, got, want)
				}
				rows, err := j.store.scanReceipts(context.Background(), 0, 100)
				if err != nil {
					t.Fatal(err)
				}
				wantRows := 0
				if body.Kind == "applied" {
					wantRows = 1
				}
				if len(rows) != wantRows || len(rows) > 0 && rows[0].appliedJSON != nil {
					t.Fatal("sign/persist order violated")
				}
				if body.Kind == failure {
					return errors.New("test signer failure")
				}
				return nil
			}}
			tool := toolByName(t, tools, "write_file")
			raw := json.RawMessage(`{"path":"a.txt","content":"abc"}`)
			if _, err := tool.(agent.PlanningTool).Plan(runCtx, raw); err != nil {
				t.Fatal(err)
			}
			res, invokeErr := tool.Invoke(runCtx, raw)
			entries, err := j.store.scanReceipts(context.Background(), 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "" {
				if res.IsError || invokeErr != nil || strings.Join(calls, ",") != "intent,applied" || len(entries) != 1 || entries[0].appliedJSON == nil {
					t.Fatalf("successful write evidence = %d, %v", len(entries), invokeErr)
				}
				return
			}
			if !res.IsError && invokeErr == nil || runCtx.Err() == nil || j.beginTurn(context.Background(), "next", func() {}) == nil {
				t.Fatalf("sign failure did not halt/latch: %v", invokeErr)
			}
			got, _ := os.ReadFile(filepath.Join(root, "a.txt"))
			if failure == "intent" {
				if string(got) != "old" || len(entries) != 0 || strings.Join(calls, ",") != "intent" {
					t.Fatal("failed intent signing allowed write/evidence")
				}
			} else if string(got) != "abc" || len(entries) != 1 || entries[0].appliedJSON != nil || invokeErr == nil {
				t.Fatal("landed signer failure lost uncertainty")
			}
		})
	}
}

func TestCheckpointJournalCommitRequiresObservedAfterState(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"missing-create", "different-bytes", "mode-drift", "directory"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			j, _, root := newJournalFixture(t)
			ctx, _ := beginTestTurn(t, j, "after-state")
			rec := agenttools.MutationRecord{Path: "a.txt", AfterHash: agenttools.ContentHash([]byte("abc")), TrackedMode: true, AfterMode: 0600}
			p, err := j.Prepare(rec)
			if err != nil {
				t.Fatal(err)
			}
			switch state {
			case "different-bytes":
				err = os.WriteFile(filepath.Join(root, "a.txt"), []byte("external"), 0600)
			case "mode-drift":
				err = os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0644)
			case "directory":
				err = os.Mkdir(filepath.Join(root, "a.txt"), 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Commit(); err == nil || ctx.Err() == nil {
				t.Fatal("unobserved after-state accepted")
			}
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 1 || entries[0].appliedJSON != nil {
				t.Fatalf("mismatch manufactured success: %d,%v", len(entries), err)
			}
			if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
				t.Fatal("after-state mismatch did not latch")
			}
		})
	}
}

func TestCheckpointJournalLandedCommitCancellationAndFailures(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"canceled", "transaction", "hardening"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			j, _, _ := newJournalFixture(t)
			ctx, cancel := beginTestTurn(t, j, "landed")
			p, err := j.Prepare(agenttools.MutationRecord{Path: "a.txt", AfterHash: agenttools.ContentHash([]byte("abc"))})
			if err != nil {
				t.Fatal(err)
			}
			if err := j.ws.WriteFileAtomic("a.txt", []byte("abc")); err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "canceled":
				cancel()
			case "transaction":
				checkpointSQL(t, j.store.db, `CREATE TRIGGER fail_commit BEFORE UPDATE OF applied ON checkpoint_files BEGIN SELECT RAISE(ABORT,'receipt commit failed'); END`)
			case "hardening":
				j.store.dbPath = t.TempDir()
			}
			err = p.Commit()
			if (err == nil) != (fault == "canceled") {
				t.Fatalf("commit %s = %v", fault, err)
			}
			if ctx.Err() == nil {
				t.Fatal("failure must cancel run")
			}
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 1 || (entries[0].appliedJSON != nil) != (fault != "transaction") {
				t.Fatalf("persisted receipt outcome = %d,%v", len(entries), err)
			}
			prior := append([]byte(nil), entries[0].appliedJSON...)
			if err := p.Commit(); err == nil {
				t.Fatal("resolved handle committed twice")
			}
			entries, err = j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 1 || !bytes.Equal(prior, entries[0].appliedJSON) {
				t.Fatal("repeated commit changed evidence")
			}
			if fault != "canceled" && j.beginTurn(context.Background(), "next", func() {}) == nil {
				t.Fatal("commit failure did not latch")
			}
		})
	}
}

func TestCheckpointJournalFailedWriteDiscardsUnusedIntent(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	beginTestTurn(t, j, "failed write")
	j.signer = journalTestSigner{Signer: j.signer, sign: func(_ context.Context, body agenttools.MutationReceiptBody) error {
		if body.Kind == "intent" {
			j.ws.SetScopeGuard(func(_ string, write bool) error {
				if write {
					return os.ErrPermission
				}
				return nil
			})
		}
		return nil
	}}
	res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"})
	if !res.IsError {
		t.Fatal("write unexpectedly succeeded")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("failed write changed workspace")
	}
	entries, err := j.store.scanReceipts(context.Background(), 0, 10)
	if err != nil || len(entries) != 0 {
		t.Fatal("definite failed write retained unused evidence")
	}
	mustSealTurn(t, j)
}

func TestCheckpointJournalRealPromotionReceipt(t *testing.T) {
	t.Parallel()
	for _, postVerifyFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(postVerifyFailure), func(t *testing.T) {
			t.Parallel()
			j, _, root := newJournalFixture(t)
			tools, err := agenttools.NewExecToolsWithOptions(root, agenttools.ExecToolsOptions{Scratch: agenttools.ScratchConfig{Enabled: true}, PromotionJournal: j})
			if err != nil {
				t.Fatal(err)
			}
			run := applyTool(t, tools, "run_command", map[string]any{"argv": []string{"/bin/sh", "-c", "printf abc > artifact.txt; chmod 640 artifact.txt"}})
			if run.IsError {
				t.Fatal(run.Content)
			}
			fields := strings.Fields(run.Content)
			if len(fields) < 2 || !strings.HasPrefix(fields[1], "id=scr-") {
				t.Fatalf("missing captured scratch id: %q", run.Content)
			}
			id := strings.TrimPrefix(fields[1], "id=")
			ctx, _ := beginTestTurn(t, j, "promote")
			// This deterministic external edit happens after Commit's live observation,
			// preserving the tool's own post-commit verification/error responsibility.
			if postVerifyFailure {
				j.signer = journalTestSigner{Signer: j.signer, sign: func(_ context.Context, body agenttools.MutationReceiptBody) error {
					if body.Kind == "applied" {
						return os.Chmod(filepath.Join(root, "artifact.txt"), 0600)
					}
					return nil
				}}
			}
			res := applyTool(t, tools, "promote_artifact", map[string]any{"id": id, "path": "artifact.txt"})
			if res.IsError != postVerifyFailure || postVerifyFailure && !strings.Contains(res.Content, "indeterminate: post-commit verification failed") {
				t.Fatalf("promotion result = %+v", res)
			}
			if ctx.Err() != nil {
				t.Fatal("successful receipt changed the promotion verification policy")
			}
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 1 || entries[0].appliedJSON == nil {
				t.Fatalf("landed promotion receipt = %d,%v", len(entries), err)
			}
			receipt, err := agenttools.DecodeMutationReceipt(entries[0].appliedJSON)
			if err != nil {
				t.Fatal(err)
			}
			if receipt.Body.BeforeHash != "absent" || receipt.Body.AfterHash != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" || receipt.Body.AfterMode == nil || *receipt.Body.AfterMode != 0640 {
				t.Fatalf("tracked promotion receipt = %+v", receipt.Body)
			}
			if err := agenttools.VerifyMutationReceipt(context.Background(), j.verifier, receipt); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCheckpointRecoveryAuthenticatesBeforeProgress(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"intent-signature", "applied-signature", "path", "missing-reference"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			j, tools, _ := newJournalFixture(t)
			beginTestTurn(t, j, "crash before seal")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); res.IsError {
				t.Fatal(res.Content)
			}
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 1 {
				t.Fatal("missing receipt")
			}
			switch fault {
			case "intent-signature", "applied-signature":
				raw := entries[0].intentJSON
				column := "intent_json"
				if fault == "applied-signature" {
					raw = entries[0].appliedJSON
					column = "applied_json"
				}
				receipt, err := agenttools.DecodeMutationReceipt(raw)
				if err != nil {
					t.Fatal(err)
				}
				receipt.Signature.Bytes[0] ^= 1
				raw, err = signing.MarshalCanonical(receipt)
				if err != nil {
					t.Fatal(err)
				}
				checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET `+column+` = ?`, string(raw))
			case "path":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET path = 'other.txt'`)
			case "missing-reference":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id = NULL`)
			}
			if err := j.recoverStartup(context.Background(), nil); err == nil {
				t.Fatal("untrusted checkpoint recovered")
			}
			groups, err := j.store.loadGroups(context.Background(), checkpointOpen, 0, false)
			if err != nil || len(groups) != 1 || len(groups[0].files) != 1 {
				t.Fatal("invalid recovery changed progress")
			}
		})
	}
}

func TestCheckpointJournalAbortFailureLatches(t *testing.T) {
	t.Parallel()
	j, _, root := newJournalFixture(t)
	ctx, _ := beginTestTurn(t, j, "abort fails")
	p, err := j.Prepare(testRec("a.txt", "", false))
	if err != nil {
		t.Fatal(err)
	}
	checkpointSQL(t, j.store.db, `CREATE TRIGGER fail_abort BEFORE DELETE ON mutation_receipts BEGIN SELECT RAISE(ABORT,'abort failed'); END`)
	if err := p.Abort(); err == nil || ctx.Err() == nil {
		t.Fatal("failed Abort did not cancel")
	}
	entries, err := j.store.scanReceipts(context.Background(), 0, 10)
	if err != nil || len(entries) != 1 || entries[0].appliedJSON != nil {
		t.Fatal("failed Abort lost uncertainty")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("Abort mutated workspace")
	}
	if err := j.beginTurn(context.Background(), "next", func() {}); err == nil {
		t.Fatal("failed Abort did not latch")
	}
}

// Literal hashes are independent of the encoder and ContentHash under test.
func TestCheckpointUndoSignedInverseTransitions(t *testing.T) {
	t.Parallel()
	for _, create := range []bool{false, true} {
		t.Run(fmt.Sprint(create), func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			if !create {
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			beginTestTurn(t, j, "inverse")
			applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"})
			mustSealTurn(t, j)
			before, _ := j.store.scanReceipts(context.Background(), 0, 10)
			out := runUndo(t, j, 1)
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(entries) != 2 {
				t.Fatalf("inverse evidence = %d,%v; output %s", len(entries), err, out)
			}
			inverse, err := authenticateCheckpointReceipt(context.Background(), j.verifier, entries[1])
			if err != nil {
				t.Fatal(err)
			}
			target := "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
			if create {
				target = "absent"
			}
			b := inverse.Body
			if b.MutationID == before[0].mutationID || b.UndoOf != before[0].mutationID || b.Path != "a.txt" || b.WorkspaceHash != j.store.workspaceHash || b.BeforeHash != "2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881" || b.AfterHash != target || b.AfterMode != nil || entries[1].appliedJSON == nil {
				t.Fatalf("inverse = %+v", b)
			}
			if len(listIDs(t, j.store)) != 0 {
				t.Fatal("inverse did not complete checkpoint")
			}
		})
	}
}

func TestCheckpointUndoAuthenticatesWholeBatch(t *testing.T) {
	t.Parallel()
	for _, resume := range []bool{false, true} {
		for _, fault := range []string{"signature", "applied-signature", "signed-field", "path", "hash", "mode", "prior-blob", "unsigned", "unsigned-create", "dangling"} {
			t.Run(fmt.Sprintf("resume-%v/%s", resume, fault), func(t *testing.T) {
				t.Parallel()
				j, tools, root := newJournalFixture(t)
				for _, path := range []string{"a.txt", "b.txt"} {
					if fault == "unsigned-create" {
						continue
					}
					if err := os.WriteFile(filepath.Join(root, path), []byte("abc"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				beginTestTurn(t, j, "batch")
				for _, path := range []string{"a.txt", "b.txt"} {
					applyTool(t, tools, "write_file", map[string]any{"path": path, "content": "x"})
				}
				mustSealTurn(t, j)
				groups, _ := j.store.newestCompleted(context.Background(), 1)
				f := groups[0].files[1] // Bad later restore must stop the good first restore.
				if resume {
					if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
						t.Fatal(err)
					}
				}
				switch fault {
				case "signature", "applied-signature", "signed-field":
					entry, err := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
					if err != nil {
						t.Fatal(err)
					}
					rawReceipt, column := entry.intentJSON, "intent_json"
					if fault == "applied-signature" {
						rawReceipt, column = entry.appliedJSON, "applied_json"
					}
					receipt := mustDecodeCrashReceipt(t, rawReceipt)
					if fault == "signed-field" {
						receipt.Body.Timestamp = "2026-01-02T00:00:00Z"
					} else {
						receipt.Signature.Bytes[0] ^= 1
					}
					raw, err := signing.MarshalCanonical(receipt)
					if err != nil {
						t.Fatal(err)
					}
					checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET `+column+`=? WHERE mutation_id=?`, string(raw), entry.mutationID)
				case "path":
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET path='forged.txt' WHERE id=?`, f.id)
				case "hash":
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET prior_hash=after_hash WHERE id=?`, f.id)
				case "mode":
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET after_mode=0 WHERE id=?`, f.id)
				case "prior-blob":
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET prior_content=? WHERE id=?`, []byte("forged"), f.id)
				case "unsigned", "unsigned-create":
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id=NULL WHERE id=?`, f.id)
				case "dangling":
					checkpointSQL(t, j.store.db, `PRAGMA foreign_keys=OFF`)
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id='missing' WHERE id=?`, f.id)
				}
				out := runUndo(t, j, 1)
				for _, path := range []string{"a.txt", "b.txt"} {
					got, _ := readWorkspace(t, root, path)
					if string(got) != "x" {
						t.Fatalf("untrusted batch mutated %s to %q: %s", path, got, out)
					}
				}
				if !strings.Contains(out, "undo failed") {
					t.Fatalf("missing authenticity refusal: %s", out)
				}
			})
		}
	}
}

func TestCheckpointUndoAlreadyTargetDoesNotSign(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"absent", "same-byte", "interrupted", "restored", "restored-without-inverse"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			if state != "absent" {
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			beginTestTurn(t, j, "target")
			content := "x"
			if state == "same-byte" {
				content = "abc"
			}
			applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": content})
			mustSealTurn(t, j)
			groups, _ := j.store.newestCompleted(context.Background(), 1)
			f := groups[0].files[0]
			if state == "absent" {
				if err := os.Remove(filepath.Join(root, "a.txt")); err != nil {
					t.Fatal(err)
				}
			}
			if state == "interrupted" || strings.HasPrefix(state, "restored") {
				if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
					t.Fatal(err)
				}
				if state != "restored-without-inverse" {
					forward, err := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
					if err != nil {
						t.Fatal(err)
					}
					inv := storeInverse(mustDecodeCrashReceipt(t, forward.intentJSON).Body, strings.Repeat("Z", 26))
					if err := j.store.prepareInverseIntent(context.Background(), f.id, storeReceiptJSON(t, inv)); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0600); err != nil {
					t.Fatal(err)
				}
				if strings.HasPrefix(state, "restored") {
					if err := j.store.recoverRestored(context.Background(), f.id); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("user"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, _ := j.store.scanReceipts(context.Background(), 0, 10)
			j.signer = journalTestSigner{Signer: j.signer, sign: func(context.Context, agenttools.MutationReceiptBody) error {
				t.Fatal("already-target operation signed")
				return nil
			}}
			out := runUndo(t, j, 1)
			after, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(after) != len(before) {
				t.Fatalf("fabricated evidence: %v", err)
			}
			for i := range before {
				if !bytes.Equal(before[i].intentJSON, after[i].intentJSON) || !bytes.Equal(before[i].appliedJSON, after[i].appliedJSON) {
					t.Fatal("changed historical receipt")
				}
			}
			if !strings.Contains(out, "[unconfirmed]") {
				t.Fatalf("unconfirmed completion missing: %s", out)
			}
			if state == "interrupted" && !strings.Contains(out, "undo target reached; interrupted attempt has no applied receipt") {
				t.Fatalf("notice missing: %s", out)
			}
			if len(listIDs(t, j.store)) != 0 {
				t.Fatal("target recovery retained checkpoint")
			}
			if strings.HasPrefix(state, "restored") {
				got, _ := readWorkspace(t, root, "a.txt")
				if string(got) != "user" {
					t.Fatal("restored row overwrote user edit")
				}
			}
		})
	}
}

func TestCheckpointUndoRetainedCompletedInversePreventsReplay(t *testing.T) {
	t.Parallel()
	for _, live := range []string{"x", "user"} {
		t.Run(live, func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			beginTestTurn(t, j, "original")
			applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"})
			mustSealTurn(t, j)
			groups, _ := j.store.newestCompleted(context.Background(), 1)
			f := groups[0].files[0]
			entry, err := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
			if err != nil {
				t.Fatal(err)
			}
			addUnreferencedReceiptPage(t, j, mustDecodeCrashReceipt(t, entry.intentJSON).Body)
			runUndo(t, j, 1)
			entries, err := j.store.scanReceipts(context.Background(), 0, 200)
			if err != nil || len(entries) != 102 || entries[101].appliedJSON == nil {
				t.Fatalf("completed inverse missing: %d,%v", len(entries), err)
			}
			checkpointSQL(t, j.store.db, `INSERT INTO checkpoints(id,created_at,goal,state) VALUES(?,?,?,'completed')`, groups[0].id, formatCheckpointTime(testNow), "recreated")
			checkpointSQL(t, j.store.db, `INSERT INTO checkpoint_files(checkpoint_id,path,prior_content,prior_hash,existed,after_hash,summary,at,applied,restored,forward_mutation_id) VALUES(?,?,?,?,1,?,'','2026-01-01T00:00:00Z',1,0,?)`, groups[0].id, f.path, f.priorContent, f.priorHash, f.afterHash, f.forwardMutationID.String)
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte(live), 0600); err != nil {
				t.Fatal(err)
			}
			j.signer = journalTestSigner{Signer: j.signer, sign: func(context.Context, agenttools.MutationReceiptBody) error {
				t.Fatal("replay signed again")
				return nil
			}}
			out := runUndo(t, j, 1)
			got, _ := readWorkspace(t, root, "a.txt")
			if string(got) != live || len(listIDs(t, j.store)) != 0 {
				t.Fatalf("completed inverse replayed or not reconciled: %q; %s", got, out)
			}
			after, _ := j.store.scanReceipts(context.Background(), 0, 200)
			if len(after) != 102 || !bytes.Equal(after[101].appliedJSON, entries[101].appliedJSON) {
				t.Fatal("completed receipt replaced")
			}
		})
	}
}

func TestCheckpointEvidenceReauthenticatesPrunedHistory(t *testing.T) {
	t.Parallel()
	for _, column := range []string{"intent_json", "applied_json"} {
		t.Run(column, func(t *testing.T) {
			t.Parallel()
			j, tools, _ := newJournalFixture(t)
			ctx := context.Background()
			beginTestTurn(t, j, "retained history")
			for _, path := range []string{"a.txt", "b.txt"} {
				applyTool(t, tools, "write_file", map[string]any{"path": path, "content": "x"})
			}
			mustSealTurn(t, j)
			entries, err := j.store.scanReceipts(ctx, 0, 2)
			if err != nil || len(entries) != 2 {
				t.Fatalf("forward receipts: %d, %v", len(entries), err)
			}
			// Put the two inverses on a later page than their originals, then
			// remove the snapshots through ordinary undo. Listing still needs
			// to authenticate and bind the retained originals in a batch.
			addUnreferencedReceiptPage(t, j, mustDecodeCrashReceipt(t, entries[0].intentJSON).Body)
			runUndo(t, j, 1)
			if len(listIDs(t, j.store)) != 0 {
				t.Fatal("undo did not remove snapshots")
			}
			if _, err := j.checkpointEvidenceFor(ctx, nil); err != nil {
				t.Fatalf("valid retained history: %v", err)
			}
			raw := entries[0].intentJSON
			if column == "applied_json" {
				raw = entries[0].appliedJSON
			}
			receipt := mustDecodeCrashReceipt(t, raw)
			receipt.Signature.Bytes[0] ^= 1
			changed, err := signing.MarshalCanonical(receipt)
			if err != nil {
				t.Fatal(err)
			}
			checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET `+column+`=? WHERE mutation_id=?`, string(changed), entries[0].mutationID)
			if _, err := j.checkpointEvidenceFor(ctx, nil); err == nil {
				t.Fatal("a later command reused authentication of changed retained history")
			}
		})
	}
}

func TestCheckpointUndoInverseLineagePreflight(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"missing-original", "wrong-original", "inverse-original", "workspace", "path", "hashes", "other-row"} {
		for _, resume := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/resume-%v", fault, resume), func(t *testing.T) {
				t.Parallel()
				j, tools, root := newJournalFixture(t)
				beginTestTurn(t, j, "lineage")
				for _, path := range []string{"a.txt", "b.txt"} {
					applyTool(t, tools, "write_file", map[string]any{"path": path, "content": "x"})
				}
				mustSealTurn(t, j)
				groups, _ := j.store.newestCompleted(context.Background(), 1)
				f := groups[0].files[1]
				entry, _ := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
				inverse := storeInverse(mustDecodeCrashReceipt(t, entry.intentJSON).Body, strings.Repeat("Q", 26))
				switch fault {
				case "missing-original":
					inverse.UndoOf = ""
				case "wrong-original":
					inverse.UndoOf = strings.Repeat("Z", 26)
				case "inverse-original":
					previous := inverse
					previous.MutationID = strings.Repeat("P", 26)
					checkpointSQL(t, j.store.db, `INSERT INTO mutation_receipts(mutation_id,intent_json) VALUES(?,?)`, previous.MutationID, string(storeReceiptJSON(t, previous)))
					inverse.UndoOf = previous.MutationID
				case "workspace":
					inverse.WorkspaceHash = strings.Repeat("0", 64)
				case "path":
					inverse.Path = "other.txt"
				case "hashes":
					inverse.BeforeHash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
				case "other-row":
					other, _ := j.store.loadReceipt(context.Background(), groups[0].files[0].forwardMutationID.String)
					inverse = storeInverse(mustDecodeCrashReceipt(t, other.intentJSON).Body, inverse.MutationID)
				}
				// Empty undo_of with an absence target violates portable shape; use a valid
				// forward create to test an inverse reference that does not name an original.
				if fault == "missing-original" {
					inverse.BeforeHash, inverse.AfterHash = "absent", inverse.BeforeHash
				}
				checkpointSQL(t, j.store.db, `INSERT INTO mutation_receipts(mutation_id,intent_json) VALUES(?,?)`, inverse.MutationID, string(storeReceiptJSON(t, inverse)))
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET inverse_mutation_id=? WHERE id=?`, inverse.MutationID, f.id)
				if resume {
					if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
						t.Fatal(err)
					}
				}
				out := runUndo(t, j, 1)
				for _, path := range []string{"a.txt", "b.txt"} {
					got, _ := readWorkspace(t, root, path)
					if string(got) != "x" {
						t.Fatalf("bad lineage modified %s: %s", path, out)
					}
				}
				if !strings.Contains(out, "undo failed") {
					t.Fatalf("lineage accepted: %s", out)
				}
			})
		}
	}
}

func TestCheckpointUndoRetryUsesFreshIdentity(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	beginTestTurn(t, j, "retry")
	applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"})
	mustSealTurn(t, j)
	groups, _ := j.store.newestCompleted(context.Background(), 1)
	f := groups[0].files[0]
	if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
		t.Fatal(err)
	}
	entry, _ := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
	inverse := storeInverse(mustDecodeCrashReceipt(t, entry.intentJSON).Body, strings.Repeat("R", 26))
	raw := storeReceiptJSON(t, inverse)
	if err := j.store.prepareInverseIntent(context.Background(), f.id, raw); err != nil {
		t.Fatal(err)
	}
	out := runUndo(t, j, 1)
	entries, err := j.store.scanReceipts(context.Background(), 0, 10)
	if err != nil || len(entries) != 3 {
		t.Fatalf("retry evidence = %d,%v; %s", len(entries), err, out)
	}
	if entries[1].appliedJSON != nil || !bytes.Equal(entries[1].intentJSON, raw) || entries[2].appliedJSON == nil || entries[2].mutationID == inverse.MutationID {
		t.Fatal("retry reused or resolved uncertain identity")
	}
	if _, ok := readWorkspace(t, root, "a.txt"); ok {
		t.Fatal("retry did not delete")
	}
	if !strings.Contains(out, "[unconfirmed]") {
		t.Fatalf("retry erased earlier uncertainty: %s", out)
	}
}

func TestCheckpointUndoCompletedRowDoesNotSimulateTarget(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"x", "y"} {
		beginTestTurn(t, j, "chain")
		applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": content})
		mustSealTurn(t, j)
	}
	groups, _ := j.store.newestCompleted(context.Background(), 1)
	f := groups[0].files[0]
	if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
		t.Fatal(err)
	}
	if err := j.store.testCommitInverse(context.Background(), f.id); err != nil {
		t.Fatal(err)
	}
	// Recreate pending bookkeeping for the completed inverse while both selected
	// groups are completed. Live y is drift for the older x -> abc operation.
	checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET restored=0 WHERE id=?`, f.id)
	checkpointSQL(t, j.store.db, `UPDATE checkpoints SET state='completed' WHERE id=?`, groups[0].id)
	out := runUndo(t, j, 2)
	got, _ := readWorkspace(t, root, "a.txt")
	if string(got) != "y" || !strings.Contains(out, "cannot undo") {
		t.Fatalf("completed row fabricated simulated x: %q; %s", got, out)
	}
	var restored int
	if err := j.store.db.QueryRow(`SELECT restored FROM checkpoint_files WHERE id=?`, f.id).Scan(&restored); err != nil || restored != 0 {
		t.Fatal("progress changed before pending preflight")
	}
}

func TestCheckpointUndoDistinctForwardIdentities(t *testing.T) {
	t.Parallel()
	j, tools, root := newJournalFixture(t)
	for range 2 {
		beginTestTurn(t, j, "same transition")
		applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"})
		mustSealTurn(t, j)
		out := runUndo(t, j, 1)
		if _, ok := readWorkspace(t, root, "a.txt"); ok {
			t.Fatalf("distinct forward refused: %s", out)
		}
	}
	entries, err := j.store.scanReceipts(context.Background(), 0, 10)
	if err != nil || len(entries) != 4 || entries[0].mutationID == entries[2].mutationID {
		t.Fatal("distinct transitions conflated")
	}
}

func TestCheckpointUndoSigningFailureAndRetry(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"intent-signing", "applied-signing", "after-state", "prepare-drift", "nil-signer"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			j, tools, root := newJournalFixture(t)
			beginTestTurn(t, j, "inverse failure")
			applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "x"})
			mustSealTurn(t, j)
			signer := j.signer
			calls := 0
			j.signer = journalTestSigner{Signer: signer, sign: func(ctx context.Context, body agenttools.MutationReceiptBody) error {
				calls++
				if ctx.Err() != nil {
					t.Fatal("inverse used canceled signing context")
				}
				if body.Kind == "intent" && fault == "intent-signing" || body.Kind == "applied" && fault == "applied-signing" {
					return errors.New("test inverse signer failure")
				}
				if body.Kind == "intent" && fault == "prepare-drift" {
					if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("user"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if body.Kind == "applied" {
					entries, _ := j.store.scanReceipts(context.Background(), 0, 10)
					if len(entries) != 2 || entries[1].appliedJSON != nil {
						t.Fatal("applied signed without durable inverse intent")
					}
					if _, ok := readWorkspace(t, root, "a.txt"); ok {
						t.Fatal("applied signed before inverse")
					}
				}
				return nil
			}}
			if fault == "nil-signer" {
				j.signer = nil
			}
			if fault == "after-state" {
				j.crashAfterRestore = func(string) {
					if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("user"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			out := runUndo(t, j, 1)
			if !strings.Contains(out, "undo failed") && !strings.Contains(out, "cannot undo") {
				t.Fatalf("failure claimed success: %s", out)
			}
			entries, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil {
				t.Fatal(err)
			}
			want := 2
			if fault == "intent-signing" || fault == "nil-signer" {
				want = 1
			}
			if len(entries) != want || want == 2 && entries[1].appliedJSON != nil {
				t.Fatalf("failure fabricated evidence: %d", len(entries))
			}
			if fault == "prepare-drift" {
				got, _ := readWorkspace(t, root, "a.txt")
				if string(got) != "user" {
					t.Fatal("inverse ignored drift during preparation")
				}
			}
			// Restart against the original after-state after an uncertain failure.
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
			restarted := newTestCheckpointJournal(t, j.ws, j.store)
			out = runUndo(t, restarted, 1)
			after, err := j.store.scanReceipts(context.Background(), 0, 10)
			if err != nil || len(after) != want+1 || after[len(after)-1].appliedJSON == nil {
				t.Fatalf("fresh retry failed: %s", out)
			}
			if want == 2 && (after[2].mutationID == entries[1].mutationID || !bytes.Equal(entries[1].intentJSON, after[1].intentJSON) || after[1].appliedJSON != nil) {
				t.Fatal("retry rewrote failed attempt")
			}
			if _, ok := readWorkspace(t, root, "a.txt"); ok {
				t.Fatal("retry did not restore")
			}
		})
	}
}

// A full unrelated page ensures history consumers cannot stop at the first page.
func addUnreferencedReceiptPage(t *testing.T, j *checkpointJournal, body agenttools.MutationReceiptBody) {
	t.Helper()
	for i := range 100 {
		body.MutationID = fmt.Sprintf("%s%c%c", strings.Repeat("J", 24), 'A'+i/26, 'A'+i%26)
		checkpointSQL(t, j.store.db, `INSERT INTO mutation_receipts(mutation_id,intent_json)VALUES(?,?)`, body.MutationID, string(storeReceiptJSON(t, body)))
	}
}
