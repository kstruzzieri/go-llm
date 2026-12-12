package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestPendingPlanCache_UnitIsolationExpiryAndBound(t *testing.T) {
	t.Run("scope and args isolation, single-use consume", func(t *testing.T) {
		var c pendingPlanCache[string]
		c.storeScoped("scope-a", "hash-1", "plan-a1")
		c.storeScoped("scope-b", "hash-1", "plan-b1")
		c.storeScoped("scope-a", "hash-2", "plan-a2")

		// Wrong scope or wrong hash fails closed without disturbing valid entries.
		if _, ok := c.consumeScoped("scope-c", "hash-1"); ok {
			t.Fatal("consume with unknown scope must fail")
		}
		if _, ok := c.consumeScoped("", "hash-1"); ok {
			t.Fatal("unscoped consume must not steal scoped plan")
		}
		if _, ok := c.consumeScoped("scope-a", "hash-wrong"); ok {
			t.Fatal("consume with wrong argsHash must fail")
		}

		// Each valid entry consumes once with its exact value.
		for _, tc := range []struct {
			scope, hash, want string
		}{
			{"scope-a", "hash-1", "plan-a1"},
			{"scope-b", "hash-1", "plan-b1"},
			{"scope-a", "hash-2", "plan-a2"},
		} {
			got, ok := c.consumeScoped(tc.scope, tc.hash)
			if !ok || got != tc.want {
				t.Fatalf("consume(%q, %q) = (%q, %v), want (%q, true)", tc.scope, tc.hash, got, ok, tc.want)
			}
			if _, ok := c.consumeScoped(tc.scope, tc.hash); ok {
				t.Fatalf("second consume(%q, %q) must fail", tc.scope, tc.hash)
			}
		}
	})

	t.Run("ttl expiry fails closed", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		c := pendingPlanCache[string]{
			ttl: 5 * time.Minute,
			now: func() time.Time { return now },
		}
		c.storeScoped("s1", "h1", "live")
		c.storeScoped("s2", "h2", "will-expire")

		now = now.Add(5 * time.Minute) // exactly at TTL boundary: still live
		if got, ok := c.consumeScoped("s1", "h1"); !ok || got != "live" {
			t.Fatalf("at TTL boundary: got (%q, %v), want (live, true)", got, ok)
		}

		now = now.Add(time.Nanosecond) // past TTL: expired
		if _, ok := c.consumeScoped("s2", "h2"); ok {
			t.Fatal("expired entry must fail closed")
		}
	})

	t.Run("capacity bound evicts oldest", func(t *testing.T) {
		c := pendingPlanCache[string]{maxEntries: 2}
		c.storeScoped("s1", "h1", "p1")
		c.storeScoped("s2", "h2", "p2")
		c.storeScoped("s3", "h3", "p3")

		if _, ok := c.consumeScoped("s1", "h1"); ok {
			t.Fatal("oldest entry s1 should have been evicted")
		}
		if got, ok := c.consumeScoped("s2", "h2"); !ok || got != "p2" {
			t.Fatalf("s2 = (%q, %v), want (p2, true)", got, ok)
		}
		if got, ok := c.consumeScoped("s3", "h3"); !ok || got != "p3" {
			t.Fatalf("s3 = (%q, %v), want (p3, true)", got, ok)
		}
	})
}

// barrierApprover holds every approval until N runs have entered Approve (i.e.
// after all N runs have completed Plan) and then approves all of them.
type barrierApprover struct {
	mu      sync.Mutex
	target  int
	arrived int
	release chan struct{}
	once    sync.Once
}

func newBarrierApprover(n int) *barrierApprover {
	return &barrierApprover{target: n, release: make(chan struct{})}
}

func (b *barrierApprover) Approve(ctx context.Context, _ provider.ToolCall, _ string) (bool, error) {
	b.mu.Lock()
	b.arrived++
	if b.arrived >= b.target {
		b.once.Do(func() { close(b.release) })
	}
	b.mu.Unlock()
	select {
	case <-b.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// singleCallModel emits one tool call on step 1 and returns "done" on step 2.
type singleCallModel struct {
	call provider.ToolCall
	step int
}

func (m *singleCallModel) Chat(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	m.step++
	if m.step == 1 {
		return agent.ModelResult{Response: provider.ChatResponse{
			ToolCalls: []provider.ToolCall{m.call},
			Done:      true,
		}}, nil
	}
	return agent.ModelResult{Response: provider.ChatResponse{
		Content: "done",
		Done:    true,
	}}, nil
}

// recordingRunner records every executed argv under a mutex for concurrent tests.
type recordingRunner struct {
	mu    sync.Mutex
	argvs [][]string
}

func (r *recordingRunner) Run(_ context.Context, spec execSpec) (execResult, error) {
	r.mu.Lock()
	r.argvs = append(r.argvs, slices.Clone(spec.Argv))
	r.mu.Unlock()
	return execResult{ExitCode: 0, Stdout: []byte(strings.Join(spec.Argv, " "))}, nil
}

// invokeOnlyTool wraps a real PlanningTool as a plain agent.Tool (without
// implementing PlanningTool) so an orchestrator run invokes it directly without
// calling Plan, proving one run cannot steal another run's pending plan.
type invokeOnlyTool struct {
	inner agent.Tool
}

func (t invokeOnlyTool) Spec() agent.ToolSpec { return t.inner.Spec() }
func (t invokeOnlyTool) Effect() agent.Effect { return t.inner.Effect() }
func (t invokeOnlyTool) Invoke(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	return t.inner.Invoke(ctx, args)
}

func TestConcurrentRuns_SharedRunCommandDifferentArgs(t *testing.T) {
	root := t.TempDir()
	ws := mustWorkspace(t, root)
	pathDir := t.TempDir()
	writeExecutable(t, filepath.Join(pathDir, "mycmd"), "#!/bin/sh\n")
	t.Setenv("PATH", pathDir)

	runner := &recordingRunner{}
	rc := NewRunCommand(ws, runner)
	approver := newBarrierApprover(2)

	argsList := []string{`{"argv":["mycmd","alpha"]}`, `{"argv":["mycmd","beta"]}`}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	results := make([]agent.Result, 2)

	for i, raw := range argsList {
		wg.Add(1)
		go func(idx int, args string) {
			defer wg.Done()
			mc := &singleCallModel{call: provider.ToolCall{
				ID:       "call-" + string(rune('a'+idx)),
				Type:     "function",
				Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(args)},
			}}
			o := agent.New(mc, agent.ContextManager{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[idx], errs[idx] = o.Run(ctx, agent.Request{
				Goal:     "run cmd",
				Tools:    []agent.Tool{rc},
				Approver: approver,
			}, nil)
		}(i, raw)
	}
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("run %d failed: %v", i, errs[i])
		}
		if results[i].StopReason != agent.Completed {
			t.Fatalf("run %d StopReason = %v, want Completed", i, results[i].StopReason)
		}
		if len(results[i].ToolCalls) != 1 || results[i].ToolCalls[0].IsError {
			t.Fatalf("run %d tool call failed: %+v", i, results[i].ToolCalls)
		}
	}
	if len(runner.argvs) != 2 {
		t.Fatalf("runner saw %d calls, want 2: %v", len(runner.argvs), runner.argvs)
	}
	seen := map[string]bool{}
	for _, argv := range runner.argvs {
		seen[strings.Join(argv, " ")] = true
	}
	if !seen["mycmd alpha"] || !seen["mycmd beta"] {
		t.Fatalf("runner argvs = %v, want both alpha and beta", runner.argvs)
	}
}

func TestConcurrentRuns_SharedWriteAndEditToolsDifferentArgs(t *testing.T) {
	root := t.TempDir()
	ws := mustWorkspace(t, root)
	wf := NewWriteFile(ws, nil)
	ef := NewEditFile(ws, nil)

	// Phase 1: two concurrent runs share one WriteFile with different files.
	writeBarrier := newBarrierApprover(2)
	writeArgs := []string{
		`{"path":"a.txt","content":"hello alpha\n"}`,
		`{"path":"b.txt","content":"hello beta\n"}`,
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	results := make([]agent.Result, 2)
	for i, raw := range writeArgs {
		wg.Add(1)
		go func(idx int, args string) {
			defer wg.Done()
			mc := &singleCallModel{call: provider.ToolCall{
				ID:       "w-" + string(rune('a'+idx)),
				Type:     "function",
				Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(args)},
			}}
			o := agent.New(mc, agent.ContextManager{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[idx], errs[idx] = o.Run(ctx, agent.Request{
				Goal:     "write file",
				Tools:    []agent.Tool{wf},
				Approver: writeBarrier,
			}, nil)
		}(i, raw)
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("write run %d: %v", i, errs[i])
		}
		if len(results[i].ToolCalls) != 1 || results[i].ToolCalls[0].IsError {
			t.Fatalf("write run %d tool call failed: %+v", i, results[i].ToolCalls)
		}
	}
	for name, want := range map[string]string{"a.txt": "hello alpha\n", "b.txt": "hello beta\n"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			t.Fatalf("after concurrent write %s = (%q, %v), want %q", name, got, err, want)
		}
	}

	// Phase 2: two concurrent runs share one EditFile on those two files.
	editBarrier := newBarrierApprover(2)
	editArgs := []string{
		`{"path":"a.txt","old_string":"alpha","new_string":"ALPHA"}`,
		`{"path":"b.txt","old_string":"beta","new_string":"BETA"}`,
	}
	for i, raw := range editArgs {
		wg.Add(1)
		go func(idx int, args string) {
			defer wg.Done()
			mc := &singleCallModel{call: provider.ToolCall{
				ID:       "e-" + string(rune('a'+idx)),
				Type:     "function",
				Function: provider.ToolCallFunction{Name: "edit_file", Arguments: json.RawMessage(args)},
			}}
			o := agent.New(mc, agent.ContextManager{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			results[idx], errs[idx] = o.Run(ctx, agent.Request{
				Goal:     "edit file",
				Tools:    []agent.Tool{ef},
				Approver: editBarrier,
			}, nil)
		}(i, raw)
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("edit run %d: %v", i, errs[i])
		}
		if len(results[i].ToolCalls) != 1 || results[i].ToolCalls[0].IsError {
			t.Fatalf("edit run %d tool call failed: %+v", i, results[i].ToolCalls)
		}
	}
	for name, want := range map[string]string{"a.txt": "hello ALPHA\n", "b.txt": "hello BETA\n"} {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || string(got) != want {
			t.Fatalf("after concurrent edit %s = (%q, %v), want %q", name, got, err, want)
		}
	}
}

type pauseApprover struct {
	entered chan struct{}
	release chan struct{}
}

func (p *pauseApprover) Approve(ctx context.Context, _ provider.ToolCall, _ string) (bool, error) {
	close(p.entered)
	select {
	case <-p.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

type approveAll struct{}

func (approveAll) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return true, nil
}

func TestPlanCannotBeConsumedByDifferentRunOrDifferentArgs(t *testing.T) {
	root := t.TempDir()
	ws := mustWorkspace(t, root)
	pathDir := t.TempDir()
	writeExecutable(t, filepath.Join(pathDir, "mycmd"), "#!/bin/sh\n")
	t.Setenv("PATH", pathDir)

	t.Run("run_command", func(t *testing.T) {
		runner := &recordingRunner{}
		rc := NewRunCommand(ws, runner)
		sameArgs := json.RawMessage(`{"argv":["mycmd","shared"]}`)

		pa := &pauseApprover{entered: make(chan struct{}), release: make(chan struct{})}
		runADone := make(chan agent.Result, 1)
		runAErr := make(chan error, 1)
		go func() {
			mc := &singleCallModel{call: provider.ToolCall{
				ID:       "run-a",
				Type:     "function",
				Function: provider.ToolCallFunction{Name: "run_command", Arguments: sameArgs},
			}}
			res, err := agent.New(mc, agent.ContextManager{}).Run(context.Background(), agent.Request{
				Goal:     "run A",
				Tools:    []agent.Tool{rc},
				Approver: pa,
			}, nil)
			runADone <- res
			runAErr <- err
		}()

		<-pa.entered // Run A has planned and is waiting for approval.

		// 1. Direct unscoped Invoke with identical args cannot steal Run A's plan.
		directRes, err := rc.Invoke(context.Background(), sameArgs)
		if err != nil || !directRes.IsError || !strings.Contains(directRes.Content, "exec preview missing") {
			t.Fatalf("unscoped Invoke = (%+v, %v), want exec preview missing", directRes, err)
		}

		// 2. A second orchestrator run (Run B) with identical args cannot consume Run A's plan.
		mcB := &singleCallModel{call: provider.ToolCall{
			ID:       "run-b",
			Type:     "function",
			Function: provider.ToolCallFunction{Name: "run_command", Arguments: sameArgs},
		}}
		resB, err := agent.New(mcB, agent.ContextManager{}).Run(context.Background(), agent.Request{
			Goal:     "run B",
			Tools:    []agent.Tool{invokeOnlyTool{inner: rc}},
			Approver: approveAll{},
		}, nil)
		if err != nil {
			t.Fatalf("run B error: %v", err)
		}
		if len(resB.ToolCalls) != 1 || !resB.ToolCalls[0].IsError {
			t.Fatalf("run B should have failed closed without its own plan: %+v", resB.ToolCalls)
		}
		if len(runner.argvs) != 0 {
			t.Fatalf("runner executed before Run A was approved: %v", runner.argvs)
		}

		// 3. Releasing Run A succeeds cleanly — its plan was untouched.
		close(pa.release)
		if err := <-runAErr; err != nil {
			t.Fatalf("run A error: %v", err)
		}
		resA := <-runADone
		if len(resA.ToolCalls) != 1 || resA.ToolCalls[0].IsError {
			t.Fatalf("run A failed: %+v", resA.ToolCalls)
		}
		if len(runner.argvs) != 1 {
			t.Fatalf("runner executed %d times, want 1", len(runner.argvs))
		}
	})

	t.Run("write_file", func(t *testing.T) {
		wf := NewWriteFile(ws, nil)
		sameArgs := json.RawMessage(`{"path":"isolated.txt","content":"from-run-a\n"}`)

		pa := &pauseApprover{entered: make(chan struct{}), release: make(chan struct{})}
		runADone := make(chan agent.Result, 1)
		runAErr := make(chan error, 1)
		go func() {
			mc := &singleCallModel{call: provider.ToolCall{
				ID:       "wf-a",
				Type:     "function",
				Function: provider.ToolCallFunction{Name: "write_file", Arguments: sameArgs},
			}}
			res, err := agent.New(mc, agent.ContextManager{}).Run(context.Background(), agent.Request{
				Goal:     "write A",
				Tools:    []agent.Tool{wf},
				Approver: pa,
			}, nil)
			runADone <- res
			runAErr <- err
		}()

		<-pa.entered

		// Unscoped Invoke with identical args cannot steal Run A's plan.
		directRes, err := wf.Invoke(context.Background(), sameArgs)
		if err != nil || !directRes.IsError || !strings.Contains(directRes.Content, "mutation preview missing") {
			t.Fatalf("unscoped write Invoke = (%+v, %v), want mutation preview missing", directRes, err)
		}

		// Run B with identical args cannot consume Run A's plan.
		mcB := &singleCallModel{call: provider.ToolCall{
			ID:       "wf-b",
			Type:     "function",
			Function: provider.ToolCallFunction{Name: "write_file", Arguments: sameArgs},
		}}
		resB, err := agent.New(mcB, agent.ContextManager{}).Run(context.Background(), agent.Request{
			Goal:     "write B",
			Tools:    []agent.Tool{invokeOnlyTool{inner: wf}},
			Approver: approveAll{},
		}, nil)
		if err != nil {
			t.Fatalf("write run B error: %v", err)
		}
		if len(resB.ToolCalls) != 1 || !resB.ToolCalls[0].IsError {
			t.Fatalf("write run B should have failed closed: %+v", resB.ToolCalls)
		}

		// Releasing Run A writes the file cleanly.
		close(pa.release)
		if err := <-runAErr; err != nil {
			t.Fatalf("write run A error: %v", err)
		}
		resA := <-runADone
		if len(resA.ToolCalls) != 1 || resA.ToolCalls[0].IsError {
			t.Fatalf("write run A failed: %+v", resA.ToolCalls)
		}
		got, err := os.ReadFile(filepath.Join(root, "isolated.txt"))
		if err != nil || string(got) != "from-run-a\n" {
			t.Fatalf("isolated.txt = (%q, %v), want from-run-a", got, err)
		}
	})
}
