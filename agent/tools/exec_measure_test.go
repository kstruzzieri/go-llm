package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestMeasureExecutableKeysBindIdentityAndBytes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	extTool := filepath.Join(binDir, "tool")
	writeExecutable(t, extTool, "#!/bin/sh\necho v1\n")
	// Fake external go binary for exec-prefix:v2: testing.
	extGo := filepath.Join(binDir, "go")
	writeExecutable(t, extGo, "#!/bin/sh\necho go-v1\n")
	t.Setenv("PATH", binDir)

	rc := NewRunCommand(ws, &fakeRunner{})
	mgr := newBackgroundManager(starterOf(), &countingRandom{})
	t.Cleanup(mgr.Shutdown)
	sc := NewStartCommand(ws, mgr)

	planAll := func(t *testing.T) (execKey, bgKey, verifyKey, prefixKey string) {
		t.Helper()
		rp, err := rc.Plan(t.Context(), json.RawMessage(`{"argv":["tool"]}`))
		if err != nil {
			t.Fatalf("RunCommand.Plan: %v", err)
		}
		sp, err := sc.Plan(t.Context(), json.RawMessage(`{"argv":["tool"]}`))
		if err != nil {
			t.Fatalf("StartCommand.Plan: %v", err)
		}
		vc, err := NewVerifyCommand(ws, []string{"tool"}, "", 10*time.Second)
		if err != nil {
			t.Fatalf("NewVerifyCommand: %v", err)
		}
		gp, err := rc.Plan(t.Context(), json.RawMessage(`{"argv":["go","test","./..."]}`))
		if err != nil {
			t.Fatalf("RunCommand.Plan(go test): %v", err)
		}
		if gp.PrefixGrant == nil {
			t.Fatal("expected PrefixGrant for external go test")
		}
		return rp.ApprovalKey, sp.ApprovalKey, vc.ApprovalKey(), gp.PrefixGrant.Key
	}

	e1, b1, v1, p1 := planAll(t)
	if !strings.HasPrefix(e1, "exec:v4:") || !strings.HasPrefix(b1, "exec-bg:v3:") ||
		!strings.HasPrefix(v1, "verify:v3:") || !strings.HasPrefix(p1, "exec-prefix:v2:") {
		t.Fatalf("unexpected key prefixes: exec=%q bg=%q verify=%q prefix=%q", e1, b1, v1, p1)
	}

	// 1. In-place rewrite (same inode, changed bytes) must change all four keys.
	fiBefore, err := os.Stat(extTool)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extTool, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fiAfter, err := os.Stat(extTool)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiBefore, fiAfter) {
		t.Fatalf("expected in-place write to preserve inode")
	}
	if err := os.WriteFile(extGo, []byte("#!/bin/sh\necho go-v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	e2, b2, v2, p2 := planAll(t)
	if e2 == e1 || b2 == b1 || v2 == v1 || p2 == p1 {
		t.Fatalf("in-place rewrite did not change all keys: execSame=%v bgSame=%v verifySame=%v prefixSame=%v",
			e2 == e1, b2 == b1, v2 == v1, p2 == p1)
	}

	// 2. Replacement at same path (new inode, IDENTICAL bytes) must ALSO change all four keys on Linux/Darwin.
	swapSameBytes := func(path string, body []byte) {
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		tmp := path + ".swap"
		writeExecutable(t, tmp, string(body))
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(before, after) {
			t.Fatalf("swap %s kept same inode", path)
		}
	}
	swapSameBytes(extTool, []byte("#!/bin/sh\necho v2\n"))
	swapSameBytes(extGo, []byte("#!/bin/sh\necho go-v2\n"))

	e3, b3, v3, p3 := planAll(t)
	if scratchIdentitySupported {
		if e3 == e2 || b3 == b2 || v3 == v2 || p3 == p2 {
			t.Fatalf("same-bytes inode swap did not change all keys: execSame=%v bgSame=%v verifySame=%v prefixSame=%v",
				e3 == e2, b3 == b2, v3 == v2, p3 == p2)
		}
	}
}

func TestMeasureExecutableSwappedToFIFODirOrDifferentFileAndCanceledCtx(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix FIFO and open semantics")
	}
	dir := t.TempDir()
	orig := filepath.Join(dir, "prog")
	writeExecutable(t, orig, "#!/bin/sh\necho hi\n")
	origInfo, err := os.Stat(orig)
	if err != nil {
		t.Fatal(err)
	}

	// Canceled context stops the digest loop cleanly.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := measureExecutable(cctx, orig, origInfo); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: err = %v, want context.Canceled", err)
	}

	// Swapped to a directory must fail.
	subDir := filepath.Join(dir, "adir")
	if err := os.Mkdir(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := measureExecutable(t.Context(), subDir, origInfo); err == nil {
		t.Fatal("directory measurement succeeded, want failure")
	}

	// Swapped to a different regular file (mismatching resolvedInfo) must fail.
	other := filepath.Join(dir, "other")
	writeExecutable(t, other, "#!/bin/sh\necho hi\n")
	if _, err := measureExecutable(t.Context(), other, origInfo); !errors.Is(err, errExecSwapped) {
		t.Fatalf("different file: err = %v, want errExecSwapped", err)
	}

	// Oversized file fails measurement; exact limit succeeds.
	big := filepath.Join(dir, "big")
	writeExecutable(t, big, strings.Repeat("a", 1024))
	bigInfo, err := os.Stat(big)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := measureExecutableLimit(t.Context(), big, bigInfo, 1024); err != nil {
		t.Fatalf("exact ceiling failed: %v", err)
	}
	if _, err := measureExecutableLimit(t.Context(), big, bigInfo, 1023); !errors.Is(err, errExecTooLarge) {
		t.Fatalf("over ceiling: err = %v, want errExecTooLarge", err)
	}
}

func TestMeasureExecutableUnmeasurableEmitsEmptyKeyAndStillRunsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix execute-only permission semantics")
	}
	if os.Geteuid() == 0 {
		t.Skip("root bypasses execute-only 0111 read restrictions")
	}
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	// Execute-only binary (0111): stat succeeds, open for reading fails with EACCES.
	exeOnly := filepath.Join(binDir, "go")
	writeExecutable(t, exeOnly, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(exeOnly, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(exeOnly, 0o755) })
	t.Setenv("PATH", binDir)

	fr := &fakeRunner{result: execResult{ExitCode: 0, Stdout: []byte("ok\n")}}
	rc := NewRunCommand(ws, fr)
	raw := json.RawMessage(`{"argv":["go","test","./..."]}`)
	plan, err := rc.Plan(t.Context(), raw)
	if err != nil {
		t.Fatalf("RunCommand.Plan on --x binary failed: %v", err)
	}
	if plan.ApprovalKey != "" {
		t.Fatalf("ApprovalKey = %q, want empty for unmeasurable executable", plan.ApprovalKey)
	}
	if plan.PrefixGrant != nil {
		t.Fatalf("PrefixGrant = %+v, want nil for unmeasurable executable", plan.PrefixGrant)
	}
	res, err := rc.Invoke(t.Context(), raw)
	if err != nil || res.IsError || !fr.called {
		t.Fatalf("one-time Invoke on approved --x binary failed: res=%+v err=%v ran=%v", res, err, fr.called)
	}

	// StartCommand also emits empty key for --x binary.
	mgr := newBackgroundManager(starterOf(), &countingRandom{})
	t.Cleanup(mgr.Shutdown)
	sc := NewStartCommand(ws, mgr)
	splan, err := sc.Plan(t.Context(), json.RawMessage(`{"argv":["go","test"]}`))
	if err != nil {
		t.Fatalf("StartCommand.Plan on --x binary failed: %v", err)
	}
	if splan.ApprovalKey != "" {
		t.Fatalf("StartCommand ApprovalKey = %q, want empty", splan.ApprovalKey)
	}

	// VerifyCommand also emits empty key for --x binary.
	vc, err := NewVerifyCommand(ws, []string{"go", "version"}, "", 10*time.Second)
	if err != nil {
		t.Fatalf("NewVerifyCommand on --x binary failed: %v", err)
	}
	if vc.ApprovalKey() != "" {
		t.Fatalf("VerifyCommand ApprovalKey = %q, want empty", vc.ApprovalKey())
	}
}

func TestMeasureExecutableRecheckCatchesInPlaceRewriteBetweenPlanAndInvoke(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "tool.sh")
	writeExecutable(t, script, "#!/bin/sh\necho v1\n")

	fr := &fakeRunner{}
	rc := NewRunCommand(ws, fr)
	raw := json.RawMessage(`{"argv":["./tool.sh"]}`)
	if _, err := rc.Plan(t.Context(), raw); err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// In-place overwrite keeping the exact same inode.
	fiBefore, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fiAfter, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fiBefore, fiAfter) {
		t.Fatal("in-place write changed inode")
	}

	res, err := rc.Invoke(t.Context(), raw)
	if err != nil {
		t.Fatalf("Invoke returned internal err: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Content, "executable changed since approval; retry") {
		t.Fatalf("expected executable-changed refusal, got res=%+v", res)
	}
	if fr.called {
		t.Fatal("command spawned after in-place executable rewrite")
	}
}

func TestWorkspaceGenerationSeamWriteAndExecWiring(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(root, "run.sh"), "#!/bin/sh\necho ok\n")

	// 1. Nil counter: writes advance nothing and launches skip freshness checks.
	var nilGen *WorkspaceGeneration
	if nilGen.Current() != 0 || nilGen.Advance() != 0 {
		t.Fatal("nil WorkspaceGeneration must return 0")
	}
	wsNil, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	rcNil := NewRunCommand(wsNil, &fakeRunner{})
	rawRun := json.RawMessage(`{"argv":["./run.sh"]}`)
	if _, err := rcNil.Plan(t.Context(), rawRun); err != nil {
		t.Fatal(err)
	}
	if res, err := rcNil.Invoke(t.Context(), rawRun); err != nil || res.IsError {
		t.Fatalf("nil-counter Invoke failed: res=%+v err=%v", res, err)
	}

	// 2. Shared real counter wired across real write, edit, and exec tools.
	gen := NewWorkspaceGeneration()
	var advanceCalls atomic.Int64
	gen.SetOnAdvance(func(uint64) { advanceCalls.Add(1) })

	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	mutTools := NewMutatingToolsWithGeneration(ws, nil, gen)
	wf := mutTools[0].(*WriteFile)
	ef := mutTools[1].(*EditFile)

	mgr := newBackgroundManager(starterOf(), &countingRandom{})
	t.Cleanup(mgr.Shutdown)
	execTools, err := NewExecToolsWithBackgroundOptions(root, mgr, ExecToolsOptions{Generation: gen})
	if err != nil {
		t.Fatal(err)
	}
	rc := execTools[0].(*RunCommand)
	sc := execTools[1].(*StartCommand)

	// Running a command must NOT advance the generation.
	beforeRun := gen.Current()
	if _, err := rc.Plan(t.Context(), rawRun); err != nil {
		t.Fatal(err)
	}
	if res, err := rc.Invoke(t.Context(), rawRun); err != nil || res.IsError {
		t.Fatalf("RunCommand.Invoke: res=%+v err=%v", res, err)
	}
	if gen.Current() != beforeRun {
		t.Fatalf("running a command advanced generation from %d to %d", beforeRun, gen.Current())
	}

	// write_file advances generation; rejected validation does NOT.
	badWrite := json.RawMessage(`{"path":"../escape.txt","content":"x"}`)
	if _, err := wf.Plan(t.Context(), badWrite); err == nil {
		t.Fatal("expected Plan failure on escape path")
	}
	if gen.Current() != beforeRun {
		t.Fatalf("rejected Plan advanced generation")
	}

	// Plan run_command and start_command at gen 0, then apply write_file -> both launches fail closed.
	if _, err := rc.Plan(t.Context(), rawRun); err != nil {
		t.Fatal(err)
	}
	if _, err := sc.Plan(t.Context(), rawRun); err != nil {
		t.Fatal(err)
	}

	goodWrite := json.RawMessage(`{"path":"new.txt","content":"hello\n"}`)
	if _, err := wf.Plan(t.Context(), goodWrite); err != nil {
		t.Fatal(err)
	}
	if res, err := wf.Invoke(t.Context(), goodWrite); err != nil || res.IsError {
		t.Fatalf("WriteFile.Invoke: res=%+v err=%v", res, err)
	}
	if gen.Current() != beforeRun+1 {
		t.Fatalf("write_file generation = %d, want %d", gen.Current(), beforeRun+1)
	}

	resRC, err := rc.Invoke(t.Context(), rawRun)
	if err != nil || !resRC.IsError || resRC.Content != "workspace changed since approval; retry" {
		t.Fatalf("RunCommand after write = (%+v, %v), want workspace changed refusal", resRC, err)
	}
	resSC, err := sc.Invoke(t.Context(), rawRun)
	if err != nil || !resSC.IsError || resSC.Content != "workspace changed since approval; retry" {
		t.Fatalf("StartCommand after write = (%+v, %v), want workspace changed refusal", resSC, err)
	}

	// edit_file advances generation on success, and does NOT advance when validation rejects it.
	gBeforeEdit := gen.Current()
	badEdit := json.RawMessage(`{"path":"app.txt","old_string":"nonexistent","new_string":"x"}`)
	if _, err := ef.Plan(t.Context(), badEdit); err == nil {
		t.Fatal("expected edit Plan failure")
	}
	if gen.Current() != gBeforeEdit {
		t.Fatalf("rejected edit advanced generation")
	}
	goodEdit := json.RawMessage(`{"path":"app.txt","old_string":"v1","new_string":"v2"}`)
	if _, err := ef.Plan(t.Context(), goodEdit); err != nil {
		t.Fatal(err)
	}
	if res, err := ef.Invoke(t.Context(), goodEdit); err != nil || res.IsError {
		t.Fatalf("EditFile.Invoke: res=%+v err=%v", res, err)
	}
	if gen.Current() != gBeforeEdit+1 {
		t.Fatalf("edit_file generation = %d, want %d", gen.Current(), gBeforeEdit+1)
	}
	if advanceCalls.Load() != 2 {
		t.Fatalf("onAdvance calls = %d, want 2", advanceCalls.Load())
	}
}

type failingCommitPrepared struct {
	commitErr error
	abortErr  error
}

func (f failingCommitPrepared) Commit() error { return f.commitErr }
func (f failingCommitPrepared) Abort() error  { return f.abortErr }

type failingPrepareJournal struct {
	prepareErr error
	commitErr  error
}

func (f failingPrepareJournal) Record(MutationRecord) {}
func (f failingPrepareJournal) Prepare(MutationRecord) (PreparedMutation, error) {
	if f.prepareErr != nil {
		return nil, f.prepareErr
	}
	return failingCommitPrepared{commitErr: f.commitErr}, nil
}

func TestWorkspaceGenerationRunJournaledWriteAdvancesBeforeMutatingSyscall(t *testing.T) {
	t.Run("Prepare failure does not advance generation", func(t *testing.T) {
		gen := NewWorkspaceGeneration()
		pj := failingPrepareJournal{prepareErr: errors.New("quota")}
		toolErr, internalErr := runJournaledWrite(t.Context(), pj, gen, MutationRecord{Path: "a.txt"}, func() error {
			t.Fatal("write must not run when Prepare fails")
			return nil
		})
		if toolErr == nil || internalErr != nil {
			t.Fatalf("got (%v, %v), want toolErr only", toolErr, internalErr)
		}
		if gen.Current() != 0 {
			t.Fatalf("generation = %d, want 0", gen.Current())
		}
	})

	t.Run("write failure leaves generation advanced before syscall", func(t *testing.T) {
		gen := NewWorkspaceGeneration()
		pj := failingPrepareJournal{}
		var genInsideWrite uint64
		toolErr, internalErr := runJournaledWrite(t.Context(), pj, gen, MutationRecord{Path: "a.txt"}, func() error {
			genInsideWrite = gen.Current()
			return errors.New("disk full")
		})
		if toolErr == nil || internalErr != nil {
			t.Fatalf("got (%v, %v), want toolErr only", toolErr, internalErr)
		}
		if genInsideWrite != 1 || gen.Current() != 1 {
			t.Fatalf("genInsideWrite=%d gen=%d, want both 1", genInsideWrite, gen.Current())
		}
	})

	t.Run("Commit failure leaves generation advanced", func(t *testing.T) {
		gen := NewWorkspaceGeneration()
		pj := failingPrepareJournal{commitErr: errors.New("sqlite locked")}
		toolErr, internalErr := runJournaledWrite(t.Context(), pj, gen, MutationRecord{Path: "a.txt"}, func() error {
			return nil
		})
		if toolErr != nil || internalErr == nil {
			t.Fatalf("got (%v, %v), want internalErr only", toolErr, internalErr)
		}
		if gen.Current() != 1 {
			t.Fatalf("generation = %d, want 1", gen.Current())
		}
	})
}

type recordingKeyedApprover struct {
	mu       sync.Mutex
	keys     []string
	previews []string
	approve  bool
	onAsk    func(callIdx int)
}

func (a *recordingKeyedApprover) Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error) {
	d, err := a.ApproveKeyed(ctx, call, preview, "")
	return d.Approved, err
}

func (a *recordingKeyedApprover) ApproveKeyed(_ context.Context, _ provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	a.mu.Lock()
	idx := len(a.keys)
	a.keys = append(a.keys, key)
	a.previews = append(a.previews, preview)
	hook := a.onAsk
	ok := a.approve
	a.mu.Unlock()
	if hook != nil {
		hook(idx)
	}
	return agent.ApprovalDecision{Approved: ok}, nil
}

func TestVerifierSlotPerInvocationSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix executable semantics")
	}
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "check.sh")
	writeExecutable(t, script, "#!/bin/sh\necho v1\n")

	gen := NewWorkspaceGeneration()
	cmd, err := NewVerifyCommand(ws, []string{"./check.sh"}, "", 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := NewVerifierSlot(root, SandboxConfig{})
	if err != nil {
		t.Fatal(err)
	}
	slot.SetGeneration(gen)
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}

	var outcomes []VerifyOutcome
	slot.SetOnOutcome(func(o VerifyOutcome) { outcomes = append(outcomes, o) })

	// 1. First invocation measures v1 and passes.
	ap := &recordingKeyedApprover{approve: true}
	obs1, err := slot.Verify(t.Context(), ap)
	if err != nil || !strings.Contains(obs1, "status: passed") {
		t.Fatalf("first Verify: obs=%q err=%v", obs1, err)
	}

	// 2. Overwrite ./check.sh before second invocation -> snapshot picks up new key and preview.
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	obs2, err := slot.Verify(t.Context(), ap)
	if err != nil || !strings.Contains(obs2, "status: passed") {
		t.Fatalf("second Verify: obs=%q err=%v", obs2, err)
	}
	if len(ap.keys) != 2 || ap.keys[0] == "" || ap.keys[1] == "" || ap.keys[0] == ap.keys[1] {
		t.Fatalf("expected distinct non-empty verify:v3: keys across executable change, got %q", ap.keys)
	}

	// 3. Generation advances DURING approval -> Run fails closed without spawning.
	apGenBump := &recordingKeyedApprover{
		approve: true,
		onAsk:   func(int) { gen.Advance() },
	}
	obs3, err := slot.Verify(t.Context(), apGenBump)
	if err != nil || !strings.Contains(obs3, "status: error") || !strings.Contains(obs3, "workspace changed since approval; retry") {
		t.Fatalf("Verify after mid-approval generation advance: obs=%q err=%v", obs3, err)
	}

	// 4. Executable rewritten in place DURING approval -> Run fails closed without spawning.
	apRewrite := &recordingKeyedApprover{
		approve: true,
		onAsk: func(int) {
			_ = os.WriteFile(script, []byte("#!/bin/sh\necho v3\n"), 0o755)
		},
	}
	obs4, err := slot.Verify(t.Context(), apRewrite)
	if err != nil || !strings.Contains(obs4, "status: error") || !strings.Contains(obs4, "executable changed since approval; retry") {
		t.Fatalf("Verify after mid-approval rewrite: obs=%q err=%v", obs4, err)
	}

	// 5. Missing executable before snapshot -> failed observation WITHOUT prompting.
	if err := os.Remove(script); err != nil {
		t.Fatal(err)
	}
	apNoPrompt := &recordingKeyedApprover{approve: true}
	obs5, err := slot.Verify(t.Context(), apNoPrompt)
	if err != nil || !strings.Contains(obs5, "status: error") {
		t.Fatalf("Verify with missing exe: obs=%q err=%v", obs5, err)
	}
	if len(apNoPrompt.keys) != 0 {
		t.Fatalf("expected no prompt when snapshot preparation fails, got %d prompts", len(apNoPrompt.keys))
	}
	if len(outcomes) != 5 || outcomes[0] != VerifyOutcomePassed || outcomes[1] != VerifyOutcomePassed ||
		outcomes[2] != VerifyOutcomeFailed || outcomes[3] != VerifyOutcomeFailed || outcomes[4] != VerifyOutcomeFailed {
		t.Fatalf("outcomes = %v", outcomes)
	}
}

func TestMeasureExecutable256MiBCeilingCost(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping 256 MiB ceiling benchmark test in -short mode")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "ceiling-256mib")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxExecMeasureBytes); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	m, err := measureExecutable(t.Context(), p, fi)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("measureExecutable at exact 256 MiB ceiling failed: %v", err)
	}
	if len(m.digest) != 64 {
		t.Fatalf("unexpected digest %q", m.digest)
	}
	t.Logf("256 MiB executable measurement cost: %s", elapsed)

	// One byte over the 256 MiB ceiling must fail.
	if err := os.Truncate(p, maxExecMeasureBytes+1); err != nil {
		t.Fatal(err)
	}
	fiOver, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := measureExecutable(t.Context(), p, fiOver); !errors.Is(err, errExecTooLarge) {
		t.Fatalf("256 MiB + 1 byte: err = %v, want errExecTooLarge", err)
	}
}

func TestWorkspaceGenerationPromoteArtifactAdvancesIncludingPostInstallFailure(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("scratch promotion requires linux or darwin")
	}
	t.Run("success advances generation", func(t *testing.T) {
		fx := newPromoteFixture(t)
		gen := NewWorkspaceGeneration()
		fx.tool.SetGeneration(gen)
		raw := promoteArgs(fx.id, "dir/new.txt")
		if _, err := fx.tool.Plan(t.Context(), raw); err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if gen.Current() != 0 {
			t.Fatalf("Plan advanced generation to %d", gen.Current())
		}
		res, err := fx.tool.Invoke(t.Context(), raw)
		if err != nil || res.IsError {
			t.Fatalf("Invoke: res=%+v err=%v", res, err)
		}
		if gen.Current() != 1 {
			t.Fatalf("generation after promote = %d, want 1", gen.Current())
		}
	})

	t.Run("post-install failure still leaves generation advanced", func(t *testing.T) {
		fx := newPromoteFixture(t)
		gen := NewWorkspaceGeneration()
		fx.tool.SetGeneration(gen)
		fx.tool.install = func(root string, c scratchChange) (bool, error) {
			if gen.Current() != 1 {
				t.Errorf("generation inside install = %d, want 1 (must advance before syscall)", gen.Current())
			}
			return true, errors.New("dir fsync failed")
		}
		raw := promoteArgs(fx.id, "dir/new.txt")
		if _, err := fx.tool.Plan(t.Context(), raw); err != nil {
			t.Fatalf("Plan: %v", err)
		}
		res, err := fx.tool.Invoke(t.Context(), raw)
		if err != nil || !res.IsError || !strings.Contains(res.Content, "indeterminate") {
			t.Fatalf("expected indeterminate error, got res=%+v err=%v", res, err)
		}
		if gen.Current() != 1 {
			t.Fatalf("generation after post-install failure = %d, want 1", gen.Current())
		}
	})
}
