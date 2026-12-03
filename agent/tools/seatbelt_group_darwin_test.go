//go:build darwin

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
)

// signalRecorder stands in for kill(2) in the gate seam: it records each
// target (negative for a group), rejects any signal but SIGKILL, and returns
// the scripted error for that call's index (nil past the script).
type signalRecorder struct {
	t      *testing.T
	pids   []int
	script []error
}

func (r *signalRecorder) signal(pid int, sig syscall.Signal) error {
	if sig != syscall.SIGKILL {
		r.t.Errorf("signal(%d, %v), want SIGKILL", pid, sig)
	}
	i := len(r.pids)
	r.pids = append(r.pids, pid)
	if i < len(r.script) {
		return r.script[i]
	}
	return nil
}

func newRecordedGuard(t *testing.T, script ...error) (*processGroupGuard, *signalRecorder) {
	rec := &signalRecorder{t: t, script: script}
	return &processGroupGuard{pgid: 4242, signal: rec.signal}, rec
}

func wantSends(t *testing.T, rec *signalRecorder, want ...int) {
	t.Helper()
	if !slices.Equal(rec.pids, want) {
		t.Fatalf("sends = %v, want %v", rec.pids, want)
	}
}

// TestSeatbeltGroupGateCancelThenSeal: a cancel kills the leader and its group
// and leaves the gate open, so the seal still sends its own group signal
// before the reap; after the seal nothing goes through the gate.
func TestSeatbeltGroupGateCancelThenSeal(t *testing.T) {
	g, rec := newRecordedGuard(t)
	g.cancel()
	wantSends(t, rec, 4242, -4242)
	if err := g.seal(false); err != nil {
		t.Fatalf("seal: %v", err)
	}
	wantSends(t, rec, 4242, -4242, -4242)
	g.cancel()
	_ = g.close()
	_ = g.seal(true)
	wantSends(t, rec, 4242, -4242, -4242)
}

// TestSeatbeltGroupGateSealedSendsNothing: once sealed, a late cancel, Kill or
// second seal reaches neither ID.
func TestSeatbeltGroupGateSealedSendsNothing(t *testing.T) {
	g, rec := newRecordedGuard(t)
	if err := g.seal(false); err != nil {
		t.Fatalf("seal: %v", err)
	}
	g.cancel()
	_ = g.close()
	_ = g.seal(true)
	wantSends(t, rec, -4242)
}

// TestSeatbeltGroupGateFailedSealStillCloses: a final send that fails still
// seals the gate, since the reap follows it either way.
func TestSeatbeltGroupGateFailedSealStillCloses(t *testing.T) {
	g, rec := newRecordedGuard(t, syscall.EINVAL)
	if err := g.seal(false); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("seal = %v, want EINVAL", err)
	}
	g.cancel()
	_ = g.close()
	wantSends(t, rec, -4242)
}

// TestSeatbeltGroupGateSealKillsLeaderWhenAsked: after a failed observation the
// seal kills the unreaped leader by PID before the group.
func TestSeatbeltGroupGateSealKillsLeaderWhenAsked(t *testing.T) {
	g, rec := newRecordedGuard(t)
	if err := g.seal(true); err != nil {
		t.Fatalf("seal: %v", err)
	}
	wantSends(t, rec, 4242, -4242)
}

// TestSeatbeltGroupGateFailedKillRetries pins the background Kill's retry: a
// failed close leaves the gate open for the next attempt.
func TestSeatbeltGroupGateFailedKillRetries(t *testing.T) {
	g, rec := newRecordedGuard(t, syscall.EINVAL)
	if err := g.close(); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("first close = %v, want EINVAL", err)
	}
	if err := g.close(); err != nil {
		t.Fatalf("second close = %v, want nil", err)
	}
	wantSends(t, rec, -4242, -4242)
}

// failingObserver is an exit observer whose Wait fails at once, standing in
// for a kqueue that errors after registration.
type failingObserver struct{ err error }

func (o failingObserver) Wait() error  { return o.err }
func (o failingObserver) Close() error { return nil }

// TestSeatbeltObserverWaitFailureKillsMovedLeader proves a failed exit
// observation cannot leave Wait blocked in the reap on a leader that moved
// itself out of the group it was spawned leading: the final pre-reap signal
// also kills the unreaped leader by PID. The helper joins this test binary's
// own process group, so cleanup signals its positive PID only, never a group.
func TestSeatbeltObserverWaitFailureKillsMovedLeader(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			spawn := sc.spawn
			if spawn == nil {
				spawn = osExecSpawn
			}
			pidfile := t.TempDir() + "/leader.pid"
			cmd := spawn(context.Background(), helperSpec(t, "leavegroup", pidfile), io.Discard, io.Discard)
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			pid := cmd.Pid()
			var waitStarted atomic.Bool
			t.Cleanup(func() {
				if !processGone(pid) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
				if !waitStarted.Load() {
					_ = cmd.Wait()
				}
			})
			if got := waitForPidfile(t, pidfile); got != pid {
				t.Fatalf("pidfile = %d, want leader pid %d", got, pid)
			}

			p := &unixProcess{
				cmd:      cmd,
				pgid:     pid,
				observer: failingObserver{errors.New("injected")},
				group:    processGroupGuard{pgid: pid},
			}
			done := make(chan error, 1)
			waitStarted.Store(true)
			go func() {
				_, _, err := p.Wait()
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "observe background process exit") {
					t.Errorf("Wait err = %v, want the observe background process exit error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Wait still blocked 5s after a failed observation; the moved leader was not killed")
			}
			if !waitProcessGone(pid) {
				t.Errorf("leader pid %d still alive after Wait", pid)
			}
		})
	}
}

// childFixtureArgv starts a background child that writes its own PID to
// child.pid in the working directory and then sleeps 30s with its output on
// /dev/null; the leader runs tail only once child.pid is non-empty. The
// published PID is the oracle: a child that never started fails the test.
func childFixtureArgv(tail string) []string {
	return []string{"/bin/sh", "-c",
		"/bin/sh -c 'echo $$ > child.pid; exec /bin/sleep 30' </dev/null >/dev/null 2>&1 & " +
			"while [ ! -s child.pid ]; do /bin/sleep 0.05; done; " + tail}
}

// readChildPID reads the PID a fixture published in dir and registers a
// cleanup that kills that positive PID if it is still alive.
func readChildPID(t *testing.T, dir string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatalf("child.pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("child.pid = %q, want a positive PID", data)
	}
	t.Cleanup(func() {
		if !processGone(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid
}

// runCommandJSON is a run_command request; timeout_seconds is sent only when
// positive, since planning refuses a zero.
func runCommandJSON(t *testing.T, argv []string, timeoutSeconds int) string {
	t.Helper()
	req := map[string]any{"argv": argv}
	if timeoutSeconds > 0 {
		req["timeout_seconds"] = timeoutSeconds
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func seatbeltRunCommand(t *testing.T, root string) *RunCommand {
	t.Helper()
	toolsList, err := NewSandboxedExecTools(root, seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	return toolsList[0].(*RunCommand)
}

// TestSeatbeltForegroundEndsGroup: when a Seatbelt run_command's leader ends,
// by exiting or by timeout, a child left in its process group is gone.
func TestSeatbeltForegroundEndsGroup(t *testing.T) {
	requireSeatbeltCapability(t)
	cases := []struct {
		name           string
		tail           string
		timeoutSeconds int
		wantContent    string
	}{
		{"exit 0", "exit 0", 0, "exit code: 0"},
		{"exit 3", "exit 3", 0, "exit code: 3"},
		{"timeout", "/bin/sleep 30", 3, "command timed out after 3s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := canonTempDirT(t)
			res := planAndInvoke(t, seatbeltRunCommand(t, root), runCommandJSON(t, childFixtureArgv(tc.tail), tc.timeoutSeconds))
			pid := readChildPID(t, root)
			if !strings.Contains(res.Content, tc.wantContent) {
				t.Errorf("content = %q, want %q", res.Content, tc.wantContent)
			}
			if !waitProcessGone(pid) {
				t.Errorf("group child pid %d still alive after run_command returned", pid)
			}
		})
	}
}

// TestSeatbeltVerifierEndsGroup: a post-write verifier run under Seatbelt ends
// its leftover group members too.
func TestSeatbeltVerifierEndsGroup(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), seatbeltTestCfg(), childFixtureArgv("exit 0"), "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	slot := newTestSlot(t, root, seatbeltTestCfg())
	if err := slot.Set(cmd); err != nil {
		t.Fatalf("Set: %v", err)
	}
	out, err := slot.Verify(context.Background(), approved())
	pid := readChildPID(t, root)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !strings.Contains(out, "status: passed") {
		t.Errorf("verify output = %q, want status: passed", out)
	}
	if !waitProcessGone(pid) {
		t.Errorf("group child pid %d still alive after the verifier returned", pid)
	}
}

// TestSeatbeltForegroundHeldPipeReturnsLeaderStatus: a leftover in the group
// that holds the output pipe no longer turns the result into a 2s wait and
// "command failed to run"; the leader's own status comes back.
func TestSeatbeltForegroundHeldPipeReturnsLeaderStatus(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	rc := seatbeltRunCommand(t, root)
	raw := runCommandJSON(t, []string{"/bin/sh", "-c", "/bin/sleep 30 & echo $! > child.pid; exit 0"}, 0)
	if _, err := rc.Plan(context.Background(), json.RawMessage(raw)); err != nil {
		t.Fatalf("plan: %v", err)
	}
	type invokeResult struct {
		res agent.ToolResult
		err error
	}
	done := make(chan invokeResult, 1)
	go func() {
		res, err := rc.Invoke(context.Background(), json.RawMessage(raw))
		done <- invokeResult{res, err}
	}()
	var r invokeResult
	select {
	case r = <-done:
	case <-time.After(20 * time.Second):
		readChildPID(t, root)
		t.Fatal("run_command did not return within 20s")
	}
	pid := readChildPID(t, root)
	if r.err != nil {
		t.Fatalf("invoke: %v", r.err)
	}
	if !strings.Contains(r.res.Content, "exit code: 0") || strings.Contains(r.res.Content, "command failed to run") {
		t.Errorf("content = %q, want exit code: 0 and no command failed to run", r.res.Content)
	}
	if !waitProcessGone(pid) {
		t.Errorf("pipe holder pid %d still alive after run_command returned", pid)
	}
}

// TestSeatbeltHostBackendLeavesGroupRunning is the oracle's positive control:
// the host backend is unchanged, so the same fixture's child outlives the
// command. Named for darwin-smoke's selector; it needs no Seatbelt.
func TestSeatbeltHostBackendLeavesGroupRunning(t *testing.T) {
	root := canonTempDirT(t)
	toolsList, err := NewExecTools(root)
	if err != nil {
		t.Fatal(err)
	}
	res := planAndInvoke(t, toolsList[0].(*RunCommand), runCommandJSON(t, childFixtureArgv("exit 0"), 0))
	pid := readChildPID(t, root)
	if !strings.Contains(res.Content, "exit code: 0") {
		t.Errorf("content = %q, want exit code: 0", res.Content)
	}
	if processGone(pid) {
		t.Errorf("host child pid %d gone after the command returned; want it still running", pid)
	}
}

// containedRunner is the Seatbelt foreground runner's shape over sc's spawner.
func containedRunner(sc spawnerCase) unixRunner {
	return unixRunner{spawn: sc.spawn, contain: runGroupContained}
}

type runOutcome struct {
	res execResult
	err error
}

// goRun runs r in a goroutine that touches no testing.T; the caller builds
// spec first and receives the outcome through awaitRun.
func goRun(ctx context.Context, r unixRunner, spec execSpec) <-chan runOutcome {
	done := make(chan runOutcome, 1)
	go func() {
		res, err := r.Run(ctx, spec)
		done <- runOutcome{res, err}
	}()
	return done
}

// awaitRun fails the test instead of hanging when Run does not return in 10s.
func awaitRun(t *testing.T, done <-chan runOutcome) (execResult, error) {
	t.Helper()
	select {
	case o := <-done:
		return o.res, o.err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s")
		return execResult{}, nil
	}
}

// killPIDOnCleanup kills pid, never a group, at cleanup if it still runs.
func killPIDOnCleanup(t *testing.T, pid int) {
	t.Cleanup(func() {
		if !processGone(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
}

func TestSeatbeltContainedRunHeldPipeReturnsLeaderStatus(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/holder.pid"
			spec := execSpec{
				Path:   "/bin/sh",
				Argv:   []string{"/bin/sh", "-c", `sleep 30 & printf '%s' "$!" > "$1"`, "holdpipe", pidfile},
				Dir:    t.TempDir(),
				Env:    []string{"PATH=/usr/bin:/bin"},
				Screen: testScreen(),
			}
			res, err := awaitRun(t, goRun(context.Background(), containedRunner(sc), spec))
			holder := waitForPidfile(t, pidfile)
			killPIDOnCleanup(t, holder)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("Run = (exit %d, %v), want (0, nil): the group was not ended before the reap", res.ExitCode, err)
			}
			if !waitProcessGone(holder) {
				t.Errorf("pipe holder pid %d still alive after Run", holder)
			}
		})
	}
}

func TestSeatbeltContainedRunNaturalExitEndsGroup(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/child.pid"
			spec := helperSpec(t, "orphanleave", pidfile)
			res, err := awaitRun(t, goRun(context.Background(), containedRunner(sc), spec))
			child := waitForPidfile(t, pidfile)
			killPIDOnCleanup(t, child)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("Run = (exit %d, %v), want (0, nil)", res.ExitCode, err)
			}
			if !waitProcessGone(child) {
				t.Errorf("group child pid %d still alive after Run", child)
			}
		})
	}
}

func TestSeatbeltContainedRunEscapedPipeHonorsWaitDelay(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/escaped.pid"
			spec := helperSpec(t, "holdpipeescape", pidfile)
			res, err := awaitRun(t, goRun(context.Background(), containedRunner(sc), spec))
			killPIDOnCleanup(t, waitForPidfile(t, pidfile))
			if !errors.Is(err, exec.ErrWaitDelay) {
				t.Errorf("Run err = %v, want exec.ErrWaitDelay for a holder that left the group", err)
			}
			if res.ExitCode != 0 {
				t.Errorf("ExitCode = %d, want 0 (leader exited cleanly)", res.ExitCode)
			}
		})
	}
}

// TestSeatbeltContainedRunCancelKillsLeaderThatLeftGroup: cancellation kills
// the leader's PID too, so a leader that moved itself out of its group does
// not hold Run. The helper joins this test binary's group: cleanup is by
// positive PID only.
func TestSeatbeltContainedRunCancelKillsLeaderThatLeftGroup(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/leader.pid"
			spec := helperSpec(t, "leavegroup", pidfile)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := goRun(ctx, containedRunner(sc), spec)
			leader := waitForPidfile(t, pidfile)
			killPIDOnCleanup(t, leader)
			cancel()
			res, err := awaitRun(t, done)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run err = %v, want context.Canceled", err)
			}
			if res.TimedOut {
				t.Error("TimedOut set on a cancel")
			}
			if !waitProcessGone(leader) {
				t.Errorf("leader pid %d that left its group still alive after cancel", leader)
			}
		})
	}
}

func TestSeatbeltContainedRunTimeoutEndsGroup(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/grandchild.pid"
			spec := helperSpec(t, "groupkill", pidfile)
			// Two nested -race helper starts must fit before the deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := goRun(ctx, containedRunner(sc), spec)
			grandchild := waitForPidfile(t, pidfile)
			killPIDOnCleanup(t, grandchild)
			res, err := awaitRun(t, done)
			if !errors.Is(err, context.DeadlineExceeded) || !res.TimedOut {
				t.Errorf("Run = (TimedOut %v, %v), want (true, DeadlineExceeded)", res.TimedOut, err)
			}
			if !waitProcessGone(grandchild) {
				t.Errorf("grandchild pid %d still alive after timeout", grandchild)
			}
		})
	}
}

func TestSeatbeltContainedRunExitCodes(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			failSpec := helperSpec(t, "fail")
			res, err := awaitRun(t, goRun(context.Background(), containedRunner(sc), failSpec))
			if err != nil || res.ExitCode != 3 {
				t.Errorf("fail: Run = (exit %d, %v), want (3, nil)", res.ExitCode, err)
			}
			echoSpec := helperSpec(t, "echo", "hi")
			res, err = awaitRun(t, goRun(context.Background(), containedRunner(sc), echoSpec))
			if err != nil || res.ExitCode != 0 || string(res.Stdout) != "hi\n" {
				t.Errorf("echo: Run = (exit %d, stdout %q, %v), want (0, \"hi\\n\", nil)", res.ExitCode, res.Stdout, err)
			}
		})
	}
}

func TestSeatbeltContainedRunDoneContextDoesNotSpawn(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			spawn := sc.spawn
			if spawn == nil {
				spawn = osExecSpawn
			}
			var calls atomic.Int32
			counting := func(ctx context.Context, spec execSpec, stdout, stderr io.Writer) procCmd {
				calls.Add(1)
				return spawn(ctx, spec, stdout, stderr)
			}
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			spec := helperSpec(t, "echo", "never")
			res, err := awaitRun(t, goRun(ctx, unixRunner{spawn: counting, contain: runGroupContained}, spec))
			if !errors.Is(err, context.DeadlineExceeded) || !res.TimedOut {
				t.Errorf("Run = (TimedOut %v, %v), want (true, DeadlineExceeded)", res.TimedOut, err)
			}
			if n := calls.Load(); n != 0 {
				t.Errorf("spawn called %d times with a done context, want 0", n)
			}
		})
	}
}
