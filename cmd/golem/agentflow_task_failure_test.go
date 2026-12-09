package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
)

// taskLine is the task writer's output for err.
func taskLine(err error) string {
	var b bytes.Buffer
	reportAgentflowTaskError(context.Background(), &b, err)
	return b.String()
}

// resumeLine is the resume writer's output for err.
func resumeLine(err error) string {
	var b bytes.Buffer
	reportAgentflowResumeError(context.Background(), &b, err)
	return b.String()
}

// canaryAbort is a protected step failure: a canary abort.
func canaryAbort() error {
	return &agent.BlockedError{Findings: []agent.Finding{{Interceptor: "canary", Verdict: agent.VerdictAbort}}}
}

// failLockRelease releases c's real workspace lock and puts in its place a
// lease whose release fails with cause, as a close that fails after the
// unlock would.
func failLockRelease(c *parallelCoordinator, cause error) {
	_ = c.lock.Close()
	failed := &flockLease{err: cause}
	failed.once.Do(func() {})
	c.lock = failed
}

// cohortTaskError runs a fresh task's driver with a real parallel cohort over
// a new test repository: worker runs each parallel step, aggregate answers
// each ledger aggregation (nil: success). It returns the driver's error.
func cohortTaskError(t *testing.T, worker func(c *parallelCoordinator, w parallelWorker) error, aggregate func(root string, dry bool) error) error {
	t.Helper()
	root := newParallelTestRepo(t)
	var c *parallelCoordinator
	c = newParallelCoordinator(root, parallelTestPlan("a.go", "b.go"), 2, func(_ context.Context, w parallelWorker) error {
		return worker(c, w)
	})
	c.aggregate = func(_ context.Context, _ []agentflow.AggregationInput, _, _ string, dry bool) (agentflow.AggregationResult, error) {
		if aggregate == nil {
			return agentflow.AggregationResult{Status: "ok"}, nil
		}
		return agentflow.AggregationResult{Status: "ok"}, aggregate(root, dry)
	}
	t.Cleanup(func() { _ = c.cleanup(context.Background()) })
	d := &driver{af: &fakeAF{}, plan: c.plan, out: io.Discard, parallelCohort: func(ctx context.Context) error {
		_, err := c.runCohort(ctx)
		return err
	}}
	_, err := d.run(context.Background())
	if err == nil {
		t.Fatal("the cohort task succeeded, want a failure")
	}
	return err
}

// promoteWorker writes each worker's one path, so the cohort has a promotion
// to roll back.
func promoteWorker(_ *parallelCoordinator, w parallelWorker) error {
	return os.WriteFile(filepath.Join(w.root, filepath.FromSlash(w.paths[0])), []byte("promoted\n"), 0o600)
}

// breakRollback turns the promoted a.go into a directory holding a file, so
// restoring it fails.
func breakRollback(root string) error {
	if err := os.Remove(filepath.Join(root, "a.go")); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(root, "a.go"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "a.go", "external"), []byte("keep\n"), 0o600)
}

// TestTaskFailureBlockOutcome (#917): the task line names the step's cause,
// then the block outcome golem knows, then whole-tree lifecycle facts; a
// protected run prints its fixed text alone; the block command is never the
// main cause. The block types keep blockAttempt's Error() and unwrap shapes.
func TestTaskFailureBlockOutcome(t *testing.T) {
	gateFail := &agentflow.CommandError{Cmd: "run", Exit: 1, Stderr: hostileText}
	blockFail := &agentflow.CommandError{Cmd: "block-step", Exit: 2, Stderr: hostileText}
	for _, tt := range []struct {
		name     string
		stepErr  error // the model run's error; nil runs the gate
		blockErr error
		want     string
	}{
		{name: "block recorded", want: "agentflow task failed: agentflow run exited 1; the attempt was recorded as blocked\n"},
		{name: "opaque step failure, block recorded", stepErr: errors.New(hostileText),
			want: "agentflow task failed: the task did not finish; the attempt was recorded as blocked\n"},
		{name: "block failed after an ordinary step failure", blockErr: blockFail,
			want: "agentflow task failed: agentflow run exited 1; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
		{name: "block failed after a cancelled step", stepErr: fmt.Errorf("chat: %w", context.Canceled), blockErr: blockFail,
			want: "agentflow task failed: interrupted; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
		// The block's command is never the main cause, even when the step's
		// own failure names nothing golem can say (Review Focus 2).
		{name: "block failed after an opaque step failure", stepErr: errors.New(hostileText), blockErr: blockFail,
			want: "agentflow task failed: the task did not finish; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
		{name: "block failed without a typed cause", blockErr: errors.New(hostileText),
			want: "agentflow task failed: agentflow run exited 1; golem could not confirm the attempt was recorded as blocked\n"},
		{name: "block failed after a protected step", stepErr: canaryAbort(), blockErr: blockFail,
			want: "agentflow task failed: run aborted: canary detected outside system instructions\n"},
		{name: "block recorded after a protected step", stepErr: canaryAbort(),
			want: "agentflow task failed: run aborted: canary detected outside system instructions\n"},
		{name: "step cap", stepErr: &runStoppedError{reason: agent.StepCapReached},
			want: "agentflow task failed: the agent run stopped: step_cap_reached; the attempt was recorded as blocked\n"},
		{name: "unreceipted edit whose receipt command exited", stepErr: &unreceiptedEditError{err: &agentflow.CommandError{Cmd: "record-file-change", Exit: 2, Stderr: hostileText}},
			want: "agentflow task failed: golem could not confirm an edit the model made was recorded, so the run stopped; the attempt was recorded as blocked\n"},
		{name: "unreceipted edit whose receipt command was cancelled", stepErr: &unreceiptedEditError{err: fmt.Errorf("record: %w", context.Canceled)}, blockErr: blockFail,
			want: "agentflow task failed: golem could not confirm an edit the model made was recorded, so the run stopped; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			af := &fakeAF{failAt: map[string]error{}}
			if tt.stepErr == nil {
				af.failAt["gate"] = gateFail
			}
			if tt.blockErr != nil {
				af.failAt["block-step"] = tt.blockErr
			}
			d := &driver{af: af, plan: stopTestPlan(), runStep: func(context.Context, agentflow.Step, string, string) error { return tt.stepErr }}
			err := d.runOneStep(context.Background(), "P1")
			line := taskLine(err)
			assertNoHostile(t, line)
			if line != tt.want {
				t.Errorf("task line = %q\nwant        %q", line, tt.want)
			}

			cause := tt.stepErr
			inner := "step P1 attempt A-P1: " + func() string {
				if cause == nil {
					return `gate "go test" failed: ` + gateFail.Error()
				}
				return cause.Error()
			}()
			if cause == nil {
				cause = gateFail
			}
			if tt.blockErr == nil {
				var blocked *attemptBlockedError
				if want := inner + "; attempt recorded as blocked"; err.Error() != want || !errors.As(err, &blocked) {
					t.Fatalf("Error() = %q (%T), want %q from *attemptBlockedError", err, err, want)
				}
				if got := errors.Unwrap(err); got == nil || got.Error() != inner {
					t.Fatalf("errors.Unwrap = %v, want the step error %q", got, inner)
				}
				if !errors.Is(err, cause) {
					t.Fatalf("errors.Is(err, step cause) = false")
				}
				return
			}
			var failed *attemptBlockFailedError
			if want := inner + "; record blocked attempt: " + tt.blockErr.Error(); err.Error() != want || !errors.As(err, &failed) {
				t.Fatalf("Error() = %q (%T), want %q from *attemptBlockFailedError", err, err, want)
			}
			if got := errors.Unwrap(err); got != nil {
				t.Fatalf("errors.Unwrap = %v, want nil for two children", got)
			}
			kids := err.(interface{ Unwrap() []error }).Unwrap()
			if len(kids) != 2 || kids[0].Error() != inner || kids[1].Error() != "record blocked attempt: "+tt.blockErr.Error() {
				t.Fatalf("children = %q, want the step error then the block error", kids)
			}
			if !errors.Is(err, cause) || !errors.Is(err, tt.blockErr) {
				t.Fatalf("errors.Is reaches step cause %t, block cause %t; want both", errors.Is(err, cause), errors.Is(err, tt.blockErr))
			}
			// errors.As walks the step's child first: the gate's command error
			// wins, and the block's is reached when the step has none.
			wantFirst := gateFail
			if tt.stepErr != nil {
				wantFirst, _ = tt.blockErr.(*agentflow.CommandError)
			}
			if ce := (*agentflow.CommandError)(nil); errors.As(err, &ce) != (wantFirst != nil) || ce != wantFirst {
				t.Fatalf("errors.As found %v first, want %v", ce, wantFirst)
			}
		})
	}

	releaseCause := fmt.Errorf("golem: close index writer lease: %w", &fs.PathError{Op: "close", Path: hostileMarker, Err: syscall.EACCES})
	t.Run("parallel protected worker whose block fails, beside a failed lock release", func(t *testing.T) {
		err := cohortTaskError(t, func(c *parallelCoordinator, w parallelWorker) error {
			if w.sourceID != "w1" {
				return nil
			}
			failLockRelease(c, releaseCause)
			af := &fakeAF{failAt: map[string]error{"block-step": blockFail}}
			d := &driver{af: af, plan: stopTestPlan(), runStep: func(context.Context, agentflow.Step, string, string) error { return canaryAbort() }}
			return d.runOneStep(context.Background(), "P1")
		}, nil)
		if !errors.As(err, new(*parallelLockReleaseError)) || !errors.As(err, new(*attemptBlockFailedError)) {
			t.Fatalf("err = %v, want the worker's unconfirmed block joined with the lock release", err)
		}
		if line, want := taskLine(err), "agentflow task failed: run aborted: canary detected outside system instructions\n"; line != want {
			t.Errorf("task line = %q, want %q", line, want)
		}
	})
	t.Run("parallel opaque worker beside a failed lock release", func(t *testing.T) {
		err := cohortTaskError(t, func(c *parallelCoordinator, w parallelWorker) error {
			if w.sourceID != "w1" {
				return nil
			}
			failLockRelease(c, releaseCause)
			return errors.New(hostileText)
		}, nil)
		if !errors.Is(err, syscall.EACCES) || !strings.Contains(err.Error(), "release parallel workspace lock: "+releaseCause.Error()) {
			t.Fatalf("err = %v, want the release's EACCES in the tree", err)
		}
		line := taskLine(err)
		assertNoHostile(t, line)
		if want := "agentflow task failed: the task did not finish; cleanup of the parallel workspace lock failed\n"; line != want {
			t.Errorf("task line = %q, want %q", line, want)
		}
		if n := strings.Count(line, "cleanup of the parallel workspace lock failed"); n != 1 {
			t.Errorf("lock sentence printed %d times, want once", n)
		}
	})
	for _, tt := range []struct {
		name      string
		aggregate func(root string, dry bool) error
		prefix    string
		want      string
		collision bool
	}{
		{name: "dry run fails and so does its rollback", aggregate: func(root string, dry bool) error {
			if !dry {
				return nil
			}
			if err := breakRollback(root); err != nil {
				return err
			}
			return errors.New(hostileText)
		}, prefix: "run parallel cohort: dry-run aggregate ledgers: " + hostileText + "\nrollback promoted source: ",
			want: "agentflow task failed: the dry run of ledger aggregation failed; golem could not roll back the promoted source, so the workspace may be partly changed\n"},
		{name: "ledgers collide and the rollback fails", collision: true, aggregate: func(root string, dry bool) error {
			if dry {
				return nil
			}
			if err := breakRollback(root); err != nil {
				return err
			}
			return &agentflow.AggregationCollisionError{Result: agentflow.AggregationResult{Status: "collision"}}
		}, prefix: "run parallel cohort: aggregate ledgers collision: ",
			want: "agentflow task failed: the worker ledgers collided; golem could not roll back the promoted source, so the workspace may be partly changed\n"},
		{name: "dry run fails and its rollback works", aggregate: func(_ string, dry bool) error {
			if dry {
				return errors.New(hostileText)
			}
			return nil
		}, prefix: "run parallel cohort: dry-run aggregate ledgers: " + hostileText,
			want: "agentflow task failed: the dry run of ledger aggregation failed\n"},
		{name: "real write ambiguity never rolls back", aggregate: func(root string, dry bool) error {
			if dry {
				return nil
			}
			if err := breakRollback(root); err != nil {
				return err
			}
			return errors.New(hostileText)
		}, prefix: "run parallel cohort: aggregate ledgers real-write outcome is ambiguous; promoted source preserved: " + hostileText,
			want: "agentflow task failed: the outcome of the ledger aggregation write is uncertain; the promoted source was preserved\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := cohortTaskError(t, promoteWorker, tt.aggregate)
			if !strings.HasPrefix(err.Error(), tt.prefix) {
				t.Fatalf("Error() = %q, want prefix %q", err, tt.prefix)
			}
			if tt.collision != errors.As(err, new(*agentflow.AggregationCollisionError)) {
				t.Fatalf("errors.As(collision) = %t, want %t", !tt.collision, tt.collision)
			}
			line := taskLine(err)
			assertNoHostile(t, line)
			if line != tt.want {
				t.Errorf("task line = %q\nwant        %q", line, tt.want)
			}
		})
	}
}

// TestParallelLifecycleErrorsKeepText: the lock-release and rollback types
// keep the text and the one child the fmt.Errorf they replaced had.
func TestParallelLifecycleErrorsKeepText(t *testing.T) {
	cause := errors.New("cause")
	held := &flockLease{err: cause}
	held.once.Do(func() {})
	err := (&parallelCoordinator{lock: held}).releaseWorkspaceLock()
	if !errors.As(err, new(*parallelLockReleaseError)) || err.Error() != "release parallel workspace lock: cause" || errors.Unwrap(err) != cause {
		t.Errorf("lock release = %v (%T), want *parallelLockReleaseError %q unwrapping to its cause", err, err, "release parallel workspace lock: cause")
	}
	primary := errors.New("primary")
	err = parallelRollbackError(primary, func() error { return cause })
	var rollback *promotionRollbackError
	if !errors.As(err, &rollback) || err.Error() != "primary\nrollback promoted source: cause" || errors.Unwrap(rollback) != cause || !errors.Is(err, primary) {
		t.Errorf("rollback = %v, want primary joined with *promotionRollbackError unwrapping to its cause", err)
	}
	if got := parallelRollbackError(primary, func() error { return nil }); got != primary {
		t.Errorf("rollback that works = %v, want the primary error itself", got)
	}
}

// TestResumeDirectBlocks: resume's own blocks of a timed-out or already
// failed gate that AgentFlow does not confirm name the gate outcome, then the
// block outcome; Error() and the one %w child are today's.
func TestResumeDirectBlocks(t *testing.T) {
	blockErr := &agentflow.CommandError{Cmd: "block-step", Exit: 2, Stderr: hostileText}
	for _, tt := range []struct {
		name  string
		state func(*testing.T, *resumeFixture) agentflow.NextActionState
		error string
		want  string
	}{
		{"timed-out gate", timedOutState, "step P1 attempt A1: gate timed out; record blocked attempt: " + blockErr.Error(),
			"agentflow resume failed: the attempt's command gate timed out; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
		{"already failed gate", failedGateState, `step P1 attempt A1: gate "lint" already failed; record blocked attempt: ` + blockErr.Error(),
			"agentflow resume failed: the attempt's command gate had already failed; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newResumeFixture(t)
			fixture.useAdvisoryLease()
			af := &fakeAF{nextSteps: []string{"P1"}, nextActions: []agentflow.NextActionState{tt.state(t, &fixture)}, failAt: map[string]error{"block-step": blockErr}}
			d := &driver{af: af, plan: recoveryPlan(), runStep: func(context.Context, agentflow.Step, string, string) error {
				t.Fatal("resume ran the model")
				return nil
			}}
			_, err := d.resume(context.Background(), fixture.root, fixture.planJSON, nil)
			if err == nil || err.Error() != tt.error {
				t.Fatalf("Error() = %v\nwant %s", err, tt.error)
			}
			if child := errors.Unwrap(err); child == nil || child.Error() != "record blocked attempt: "+blockErr.Error() || !errors.Is(err, blockErr) {
				t.Fatalf("errors.Unwrap = %v, want the one block error", child)
			}
			if _, joined := err.(interface{ Unwrap() []error }); joined {
				t.Fatalf("err %T unwraps to several children, want one", err)
			}
			line := resumeLine(err)
			assertNoHostile(t, line)
			if line != tt.want {
				t.Errorf("resume line = %q\nwant          %q", line, tt.want)
			}
		})
	}
	// The resume writer's twin of the task row: a resumed step's opaque
	// failure whose block also fails never names the block as the cause.
	t.Run("resumed step whose block fails after an opaque failure", func(t *testing.T) {
		fixture := newResumeFixture(t)
		fixture.useAdvisoryLease()
		inFlight := fixture.attemptState(t, "validation_missing", []agentflow.ResumabilityGate{{Kind: "command", Label: "go test ./...", Status: "missing"}})
		inFlight.Resumability.Attempt.ID = "A-P1"
		af := &fakeAF{nextSteps: []string{"P1"}, nextActions: []agentflow.NextActionState{fixture.noAttemptState(t, "step_unclaimed", true), inFlight},
			failAt: map[string]error{"block-step": blockErr}}
		d := &driver{af: af, plan: recoveryPlan(), runStep: func(context.Context, agentflow.Step, string, string) error { return errors.New(hostileText) }}
		_, err := d.resume(context.Background(), fixture.root, fixture.planJSON, nil)
		if want := "step P1 attempt A-P1: " + hostileText + "; record blocked attempt: " + blockErr.Error(); err == nil || err.Error() != want || !errors.As(err, new(*attemptBlockFailedError)) {
			t.Fatalf("Error() = %v (%T)\nwant %s from *attemptBlockFailedError", err, err, want)
		}
		line := resumeLine(err)
		assertNoHostile(t, line)
		if want := "agentflow resume failed: the resume did not finish; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2\n"; line != want {
			t.Errorf("resume line = %q\nwant          %q", line, want)
		}
	})
}

// TestTaskFailureInterrupted: an interrupted task says so on its one line
// and exits 1 through main, whether the interrupt lands on AgentFlow or on a
// step's model run.
func TestTaskFailureInterrupted(t *testing.T) {
	t.Run("task", func(t *testing.T) {
		fakeAgentflowOnPath(t, "1.3.0")
		planBytes, err := json.Marshal(agentflow.Compile(validTraceableIR()))
		if err != nil {
			t.Fatal(err)
		}
		planPath := filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
		var stdout, stderr bytes.Buffer
		err = runAgentflowTask(ctx, &stdout, &stderr, nil, sess, flags{planPath: planPath, approveEdits: true, approveGates: true}, t.TempDir())
		if !errors.Is(err, errAgentflowTaskFailed) {
			t.Fatalf("err = %v, want errAgentflowTaskFailed", err)
		}
		if want := "agentflow task failed: interrupted\n"; stderr.String() != want {
			t.Errorf("stderr = %q, want %q", stderr.String(), want)
		}
		var final bytes.Buffer
		if code := finishCLI(err, fatalContext{}, &final); code != 1 || final.Len() != 0 {
			t.Errorf("finishCLI = %d, %q; want 1 and no second line", code, final.String())
		}
	})
	t.Run("step", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		d := &driver{af: &fakeAF{}, plan: stopTestPlan(), runStep: func(ctx context.Context, _ agentflow.Step, _, _ string) error {
			cancel() // an interrupt during the model run
			return fmt.Errorf("chat: %w", ctx.Err())
		}}
		err := d.runOneStep(ctx, "P1")
		if want := "agentflow task failed: interrupted; the attempt was recorded as blocked\n"; taskLine(err) != want {
			t.Errorf("task line = %q, want %q", taskLine(err), want)
		}
	})
}

// stalledAgentflowOnPath puts a fake agentflow on PATH whose --version exits
// code, or, when code is 0, creates ready and waits to be killed, as a
// long-running AgentFlow command does.
func stalledAgentflowOnPath(t *testing.T, ready string, code int) {
	t.Helper()
	bin := t.TempDir()
	body := "  : > " + shellQuote(ready) + "\n  sleep 30\n"
	if code != 0 {
		body = fmt.Sprintf("  exit %d\n", code)
	}
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then\n" + body + "fi\nprintf '{}\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "agentflow"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// cancelWhenReady cancels once ready exists: AgentFlow is running. The
// watcher stops with t, which waits for it, and only t's own goroutine
// reports a watcher that gave up waiting (#917 R7).
func cancelWhenReady(t *testing.T, ready string, cancel context.CancelFunc) {
	t.Helper()
	stop, timedOut := make(chan struct{}), make(chan bool, 1)
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		deadline := time.After(20 * time.Second)
		for {
			if _, err := os.Stat(ready); err == nil {
				cancel()
				timedOut <- false
				return
			}
			select {
			case <-stop:
				timedOut <- false
				return
			case <-deadline:
				cancel()
				timedOut <- true
				return
			case <-tick.C:
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		if <-timedOut {
			t.Error("agentflow never started")
		}
	})
}

// TestCancelWhenReadyStopsWithItsTest: the readiness watcher stops when its
// test ends, so a ready file made afterwards cancels nothing (#917 R7).
func TestCancelWhenReadyStopsWithItsTest(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	var calls atomic.Int32
	t.Run("ends before ready", func(t *testing.T) {
		cancelWhenReady(t, ready, func() { calls.Add(1) })
	})
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("the watcher outlived its test: cancel ran %d times", n)
	}
}

// TestAgentflowKilledByInterrupt: an interrupt that kills a running AgentFlow
// command reads "interrupted" on the task, resume and status lines, never the
// exit the kill left (on Unix the runner reports -1 with no context.Canceled
// in the chain); a command that exits by itself keeps its exit code (#917
// F3).
func TestAgentflowKilledByInterrupt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake AgentFlow is a shell script, and process-group cancellation is Unix-only")
	}
	planBytes, err := json.Marshal(agentflow.Compile(validTraceableIR()))
	if err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	task := func(ctx context.Context, resume bool) string {
		sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
		var stderr bytes.Buffer
		err := runAgentflowTask(ctx, io.Discard, &stderr, nil, sess, flags{planPath: planPath, approveEdits: true, approveGates: true, agentflowResume: resume}, t.TempDir())
		if !errors.Is(err, errAgentflowTaskFailed) {
			t.Fatalf("err = %v, want errAgentflowTaskFailed", err)
		}
		return stderr.String()
	}
	status := func(ctx context.Context) string {
		var out bytes.Buffer
		err := runAgentflowStatus(ctx, &out, t.TempDir(), "", nil, false)
		if exit := (*agentflowStatusExit)(nil); !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Fatalf("err = %v, want status exit 3", err)
		}
		return out.String()
	}
	for _, tt := range []struct {
		name string
		run  func(ctx context.Context) string
		lead string
	}{
		{"task", func(ctx context.Context) string { return task(ctx, false) }, "agentflow task failed: "},
		{"resume", func(ctx context.Context) string { return task(ctx, true) }, "agentflow resume failed: "},
		{"status", status, "agentflow status unavailable: "},
	} {
		t.Run(tt.name+"/interrupted", func(t *testing.T) {
			ready := filepath.Join(t.TempDir(), "ready")
			stalledAgentflowOnPath(t, ready, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cancelWhenReady(t, ready, cancel)
			if got, want := tt.run(ctx), tt.lead+"interrupted\n"; got != want {
				t.Errorf("line = %q, want %q", got, want)
			}
		})
		t.Run(tt.name+"/exit", func(t *testing.T) {
			stalledAgentflowOnPath(t, filepath.Join(t.TempDir(), "ready"), 7)
			if got, want := tt.run(context.Background()), tt.lead+"agentflow --version exited 7\n"; got != want {
				t.Errorf("line = %q, want %q", got, want)
			}
		})
	}
}

// TestProbeSentenceInterrupted: a check that builds its facts where the
// failure happens reads "interrupted" when its context was cancelled, not
// the killed command's exit, and a killed gate keeps its block outcome;
// Error() keeps the exit (#917 F3).
func TestProbeSentenceInterrupted(t *testing.T) {
	killed := func(cmd string) error { return &agentflow.CommandError{Cmd: cmd, Exit: -1} }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t.Run("killed gate keeps the block outcome", func(t *testing.T) {
		// The interrupt had landed when the gate returned (#917 R1).
		err := blockAttempt(ctx, &fakeAF{}, "P1", "A1", "gate failed", killed("run"))
		if want := "step P1 attempt A1: agentflow run: exit -1; attempt recorded as blocked"; err.Error() != want {
			t.Fatalf("Error() = %q, want %q", err.Error(), want)
		}
		var b bytes.Buffer
		reportAgentflowTaskError(ctx, &b, err)
		if want := "agentflow task failed: interrupted; the attempt was recorded as blocked\n"; b.String() != want {
			t.Errorf("task line = %q, want %q", b.String(), want)
		}
	})
	t.Run("before finish-run", func(t *testing.T) {
		d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{{State: "run_unverified"}}, failAt: map[string]error{"next-action": killed("next-action")}}, plan: reviewPlan()}
		err := d.requireNoStepWork(ctx)
		if want := "check step work before finish-run: agentflow next-action: exit -1"; err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line, want := taskLine(err), "agentflow task failed: golem could not check for step work before finish-run: interrupted\n"; line != want {
			t.Errorf("task line = %q\nwant %q", line, want)
		}
	})
	t.Run("proof verify", func(t *testing.T) {
		root := t.TempDir()
		writeAgentFile(t, root, "proof-pack.json", `{"checks":[]}`)
		_, err := newResumeProofGuard(ctx, &fakeAF{failAt: map[string]error{"verify-proof": killed("verify-proof")}}, root)
		if err == nil || !strings.HasPrefix(err.Error(), "verify existing proof before resume: agentflow verify-proof: exit -1;") {
			t.Fatalf("err = %v, want the killed verify-proof", err)
		}
		const want = "agentflow resume failed: the existing proof .agent/proof-pack.json did not verify before resume: interrupted; no recovery work was performed; inspect .agent/proof-pack.json and move it out of the workspace before retrying -agentflow-resume\n"
		if line := resumeLine(err); line != want {
			t.Errorf("resume line = %q\nwant %q", line, want)
		}
	})
}

// cancelOnBlock is an AgentFlow whose block-step lands an interrupt, as a
// Ctrl-C during golem's detached block recording does.
type cancelOnBlock struct {
	*fakeAF
	cancel context.CancelFunc
}

func (c cancelOnBlock) BlockStep(ctx context.Context, id, attempt, reason string) error {
	c.cancel()
	return c.fakeAF.BlockStep(ctx, id, attempt, reason)
}

// exitRunner reports every AgentFlow call as exiting with its code and no
// error: -1 is what the runner reports for a command its context killed.
type exitRunner int

func (r exitRunner) Run(context.Context, []string, []byte) ([]byte, []byte, int, error) {
	return nil, nil, int(r), nil
}

// cancelOnPreserved is stderr that lands an interrupt on its first
// preserved-worktree line, as a Ctrl-C while golem prints them does.
type cancelOnPreserved struct {
	bytes.Buffer
	cancel context.CancelFunc
}

func (w *cancelOnPreserved) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("parallel worktree preserved: ")) {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

// TestLateInterruptKeepsExit: an AgentFlow command error that carries its
// own exit keeps that exit on every writer when an interrupt lands
// afterwards, during the block recording, the parallel siblings' wait or the
// preserved-worktree lines; a failure with no such exit reads "interrupted"
// then; a deadline is never an interrupt (#917 R1, ruling R16). Error() is
// unchanged. A command the interrupt killed reads "interrupted"
// (TestProbeSentenceInterrupted, TestAgentflowKilledByInterrupt).
func TestLateInterruptKeepsExit(t *testing.T) {
	t.Run("gate failure then interrupt during the block", func(t *testing.T) {
		for _, settle := range []struct {
			name, errHead string
			run           func(t *testing.T, ctx context.Context, af afClient) error
		}{
			{"task attempt", `step P1 attempt A-P1: gate "go test" failed: `, func(_ *testing.T, ctx context.Context, af afClient) error {
				d := &driver{af: af, plan: stopTestPlan(), runStep: func(context.Context, agentflow.Step, string, string) error { return nil }}
				return d.runOneStep(ctx, "P1")
			}},
			{"resume settlement", `step P1 attempt A1: gate "unit-tests" failed: `, func(t *testing.T, ctx context.Context, af afClient) error {
				state := recoveryAttemptState("validation_missing", []agentflow.ResumabilityGate{
					{Kind: "command", Label: "go test ./...", Status: "missing"},
					{Kind: "command", Label: "go vet ./...", Status: "missing"},
				})
				mutated, err := settleAgentflowAttempt(ctx, af, recoveryPlan(), state)
				if !mutated {
					t.Fatal("fixture: settlement did not mutate")
				}
				return err
			}},
		} {
			for _, cause := range []struct {
				name           string
				err            error
				errText, words string
			}{
				// An exit the gate reached by itself is kept (R1).
				{"exit 7", &agentflow.CommandError{Cmd: "run", Exit: 7}, "agentflow run: exit 7", "agentflow run exited 7"},
				// A failure that carries no exit of its own reads
				// "interrupted" (R16): one that is not a command, and a
				// child a deadline killed (-1).
				{"non-command failure", errors.New("gate runner broke"), "gate runner broke", "interrupted"},
				{"killed child", &agentflow.CommandError{Cmd: "run", Exit: -1}, "agentflow run: exit -1", "interrupted"},
			} {
				for _, block := range []struct {
					name           string
					err            error
					errText, words string
				}{
					{"recorded", nil, "attempt recorded as blocked", "the attempt was recorded as blocked"},
					{"unconfirmed", &agentflow.CommandError{Cmd: "block-step", Exit: 2},
						"record blocked attempt: agentflow block-step: exit 2", "golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2"},
				} {
					t.Run(settle.name+"/"+cause.name+"/"+block.name, func(t *testing.T) {
						ctx, cancel := context.WithCancel(context.Background())
						defer cancel()
						fails := map[string]error{"gate": cause.err}
						if block.err != nil {
							fails["block-step"] = block.err
						}
						af := cancelOnBlock{&fakeAF{failAt: fails}, cancel}
						err := settle.run(t, ctx, af)
						if !errors.Is(ctx.Err(), context.Canceled) || len(af.blocks) != 1 {
							t.Fatalf("fixture: ctx = %v, blocks = %d; want the interrupt during the one block", ctx.Err(), len(af.blocks))
						}
						if want := settle.errHead + cause.errText + "; " + block.errText; err == nil || err.Error() != want {
							t.Fatalf("Error() = %v\nwant %s", err, want)
						}
						var task, resume bytes.Buffer
						reportAgentflowTaskError(ctx, &task, err)
						reportAgentflowResumeError(ctx, &resume, err)
						words := cause.words + "; " + block.words + "\n"
						if task.String() != "agentflow task failed: "+words || resume.String() != "agentflow resume failed: "+words {
							t.Errorf("lines = %q, %q\nwant the main fact %q", task.String(), resume.String(), cause.words)
						}
					})
				}
			}
		}
	})

	// A worker's finish-step exits 7; the interrupt lands on the first
	// preserved-worktree line, after the siblings' wait.
	t.Run("parallel finish-step exit then interrupt on the preserved lines", func(t *testing.T) {
		c := newParallelCoordinator(newParallelTestRepo(t), parallelTestPlan("a.go", "b.go"), 2, func(_ context.Context, w parallelWorker) error {
			if w.sourceID == "w1" {
				return &agentflow.CommandError{Cmd: "finish-step", Exit: 7}
			}
			return nil
		})
		t.Cleanup(func() {
			if err := c.cleanup(context.Background()); err != nil {
				t.Error(err)
			}
		})
		d := &driver{af: &fakeAF{}, plan: stopTestPlan(), out: io.Discard, parallelCohort: func(ctx context.Context) error {
			_, err := c.runCohort(ctx)
			return err
		}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stderr := &cancelOnPreserved{cancel: cancel}
		client := agentflow.NewClient(&followUpRunner{nextExit: 2, statusExit: 2}, t.TempDir())
		if err := finishAgentflowTask(ctx, ctx, d, c, client, io.Discard, stderr); !errors.Is(err, errAgentflowTaskFailed) {
			t.Fatalf("task = %v, want errAgentflowTaskFailed", err)
		}
		lines := strings.SplitAfter(stderr.String(), "\n")
		if !errors.Is(ctx.Err(), context.Canceled) || len(lines) < 3 || !strings.HasPrefix(lines[1], "parallel worktree preserved: ") {
			t.Fatalf("fixture: ctx = %v, stderr = %q; want two preserved lines, then the interrupt", ctx.Err(), stderr.String())
		}
		if want := "agentflow task failed: agentflow finish-step exited 7\n"; lines[2] != want {
			t.Errorf("task line = %q, want %q", lines[2], want)
		}
	})

	// A probe and the status writer whose AgentFlow command exited by
	// itself before the interrupt keep the exit.
	t.Run("probe and status exit then interrupt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{{State: "run_unverified"}}, failAt: map[string]error{"next-action": &agentflow.CommandError{Cmd: "next-action", Exit: 7}}}, plan: reviewPlan()}
		if line := taskLine(d.requireNoStepWork(ctx)); line != "agentflow task failed: golem could not check for step work before finish-run: agentflow next-action exited 7\n" {
			t.Errorf("probe line = %q", line)
		}
		var status bytes.Buffer
		if err := runAgentflowStatusWithRunner(ctx, &status, t.TempDir(), false, exitRunner(7)); !errors.As(err, new(*agentflowStatusExit)) {
			t.Fatalf("status err = %v, want a status exit", err)
		}
		if want := "agentflow status unavailable: agentflow --version exited 7\n"; status.String() != want {
			t.Errorf("status line = %q, want %q", status.String(), want)
		}
	})

	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		killed := &agentflow.CommandError{Cmd: "finish-run", Exit: -1}
		if line := func() string { var b bytes.Buffer; reportAgentflowTaskError(ctx, &b, killed); return b.String() }(); line != "agentflow task failed: agentflow finish-run exited -1\n" {
			t.Errorf("task line = %q", line)
		}
		if line := func() string { var b bytes.Buffer; reportAgentflowResumeError(ctx, &b, killed); return b.String() }(); line != "agentflow resume failed: agentflow finish-run exited -1\n" {
			t.Errorf("resume line = %q", line)
		}
		d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{{State: "run_unverified"}}, failAt: map[string]error{"next-action": &agentflow.CommandError{Cmd: "next-action", Exit: -1}}}, plan: reviewPlan()}
		if line := taskLine(d.requireNoStepWork(ctx)); line != "agentflow task failed: golem could not check for step work before finish-run: agentflow next-action exited -1\n" {
			t.Errorf("probe line = %q", line)
		}
		var status bytes.Buffer
		err := runAgentflowStatusWithRunner(ctx, &status, t.TempDir(), false, exitRunner(-1))
		if exit := (*agentflowStatusExit)(nil); !errors.As(err, &exit) || exit.ExitCode() != 3 {
			t.Fatalf("status err = %v, want exit 3", err)
		}
		if want := "agentflow status unavailable: agentflow --version exited -1\n"; status.String() != want {
			t.Errorf("status line = %q, want %q", status.String(), want)
		}
	})
}

// TestUnknownStepReason: a step reason code this golem does not know reads
// golem's update-Golem sentence, from the client's refusal and from the
// driver's own defensive branch; neither Error() changes.
func TestUnknownStepReason(t *testing.T) {
	const want = "agentflow task failed: agentflow reported a step reason golem does not know; update Golem\n"
	t.Run("client", func(t *testing.T) {
		payload := `{"step":null,"reason_code":"` + hostileMarker + `\u001b[31m","diagnostics":[]}`
		d := &driver{af: agentflow.NewClient(&recoveryRunner{payload: []byte(payload)}, t.TempDir()), plan: stopTestPlan(), out: io.Discard}
		err := d.runSerialSteps(context.Background())
		if !errors.As(err, new(*agentflow.IncompatibleError)) || err.Error() != fmt.Sprintf("agentflow next-step reported unknown reason_code %q; update Golem", hostileText) {
			t.Fatalf("err = %v, want the client's unknown-reason refusal", err)
		}
		if line := taskLine(err); line != want {
			t.Errorf("task line = %q, want %q", line, want)
		}
	})
	t.Run("driver", func(t *testing.T) {
		af := &fakeAF{explanations: []agentflow.NextStepExplanation{{ReasonCode: hostileText}}}
		d := &driver{af: af, plan: stopTestPlan(), out: io.Discard}
		err := d.runSerialSteps(context.Background())
		if err == nil || err.Error() != fmt.Sprintf("agentflow next-step reported unknown reason_code %q; update Golem", hostileText) || errors.Unwrap(err) != nil {
			t.Fatalf("err = %v, want today's opaque refusal", err)
		}
		if line := taskLine(err); line != want {
			t.Errorf("task line = %q, want %q", line, want)
		}
	})
}

// TestParallelPathErrnoOnly: a parallel git-root consumer that fails on a
// missing path prints the errno words only, never the path that holds the
// marker (regression: PR A's view already does this).
func TestParallelPathErrnoOnly(t *testing.T) {
	missing := filepath.Join(t.TempDir(), hostileMarker)
	for _, tt := range []struct {
		name string
		err  func(t *testing.T) error
	}{
		{"worker git state", func(t *testing.T) error {
			c := &parallelCoordinator{root: t.TempDir()}
			return c.validateWorkerGitState(context.Background(), parallelWorker{root: missing, sourceID: "w1"})
		}},
		{"record base", func(t *testing.T) error {
			_, err := newParallelCoordinator(missing, parallelTestPlan("a.go", "b.go"), 2, nil).runCohort(context.Background())
			return fmt.Errorf("run parallel cohort: %w", err)
		}},
		{"recheck root", func(t *testing.T) error {
			c := &parallelCoordinator{root: missing, topLevel: missing}
			return c.recheckRoot(context.Background())
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.err(t)
			if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), hostileMarker) {
				t.Fatalf("err = %v, want a real ENOENT naming the marked path", err)
			}
			if line, want := taskLine(err), "agentflow task failed: "+missingPathWords(t)+"\n"; line != want {
				t.Errorf("task line = %q, want %q", line, want)
			}
		})
	}
}

// followUpRunner answers next-action and status with fixed replies and logs
// every call.
type followUpRunner struct {
	nextAction string
	nextExit   int
	status     string
	statusExit int
	calls      []string
}

func (r *followUpRunner) Run(_ context.Context, args []string, _ []byte) ([]byte, []byte, int, error) {
	r.calls = append(r.calls, args[0])
	switch args[0] {
	case "next-action":
		return []byte(r.nextAction), []byte(hostileText), r.nextExit, nil
	case "status":
		return []byte(r.status), []byte(hostileText), r.statusExit, nil
	}
	return nil, nil, 1, nil
}

// TestRecoveryFollowUp (#917): after a failed task the follow-up prints only
// closed lines, each under today's condition: the next-action state golem
// knows, one fixed advisory line, one fixed line per diagnostic and a status
// pointer; an unavailable AgentFlow is not asked at all.
func TestRecoveryFollowUp(t *testing.T) {
	const (
		pointer  = "agentflow status is available with golem -agentflow-status\n"
		advisory = "agentflow advisory (display only): the command is in golem -agentflow-status -json, "
	)
	state := func(s agentflow.NextActionState) string {
		b, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	known := agentflow.NextActionState{State: "validation_missing", Reason: hostileText}
	for _, tt := range []struct {
		name   string
		runner followUpRunner
		cause  error
		want   string
	}{
		{name: "unavailable agentflow", cause: &agentflowUnavailableError{errors.New(hostileText)},
			runner: followUpRunner{nextAction: state(known), status: hostileText}},
		{name: "known state, status", runner: followUpRunner{nextAction: state(known), status: hostileText + "\n"},
			want: "agentflow next-action: validation_missing\n" + pointer},
		{name: "unrecognized state", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: hostileText}), status: hostileText},
			want: "agentflow next-action: an unrecognized state\n" + pointer},
		// The advisory line names only the fields AgentFlow set (#917 R2).
		{name: "advisory command", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: "validation_missing", Command: hostileText, Args: []string{hostileText}}), statusExit: 1},
			want: "agentflow next-action: validation_missing\n" + advisory + "fields command and args\n"},
		{name: "advisory args only", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: "validation_missing", Args: []string{hostileText}}), statusExit: 1},
			want: "agentflow next-action: validation_missing\n" + advisory + "field args\n"},
		{name: "advisory command only", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: "validation_missing", Command: hostileText}), statusExit: 1},
			want: "agentflow next-action: validation_missing\n" + advisory + "field command\n"},
		{name: "one diagnostic", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: "drift_failing", Diagnostics: []string{hostileText}}), statusExit: 1},
			want: "agentflow next-action: drift_failing\n  agentflow reported a diagnostic (1 of 1)\n"},
		{name: "two diagnostics", runner: followUpRunner{nextAction: state(agentflow.NextActionState{State: "drift_failing", Diagnostics: []string{hostileText, "\n" + hostileText}}), statusExit: 1},
			want: "agentflow next-action: drift_failing\n  agentflow reported a diagnostic (1 of 2)\n  agentflow reported a diagnostic (2 of 2)\n"},
		{name: "next-action fails, status shown", runner: followUpRunner{nextExit: 1, status: hostileText}, want: pointer},
		{name: "blank status", runner: followUpRunner{nextAction: state(known), status: " \n\t"}, want: "agentflow next-action: validation_missing\n"},
		{name: "status fails", runner: followUpRunner{nextAction: state(known), status: hostileText, statusExit: 1}, want: "agentflow next-action: validation_missing\n"},
		{name: "both fail", runner: followUpRunner{nextExit: 1, statusExit: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cause := tt.cause
			if cause == nil {
				cause = errors.New(hostileText)
			}
			runner := tt.runner
			var out bytes.Buffer
			reportAgentflowRecovery(context.Background(), &out, agentflow.NewOwnedClient(&runner, t.TempDir(), "golem"), cause)
			assertNoHostile(t, out.String())
			if out.String() != tt.want {
				t.Errorf("follow-up = %q\nwant        %q", out.String(), tt.want)
			}
			wantCalls := []string{"next-action", "status"}
			if tt.cause != nil {
				wantCalls = nil
			}
			if !equalSeq(runner.calls, wantCalls) {
				t.Errorf("agentflow calls = %v, want %v", runner.calls, wantCalls)
			}
		})
	}
}
