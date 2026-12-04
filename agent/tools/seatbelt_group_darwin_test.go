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
	if err := g.seal(nil); err != nil {
		t.Fatalf("seal: %v", err)
	}
	wantSends(t, rec, 4242, -4242, -4242)
	g.cancel()
	_ = g.kill()
	_ = g.seal(syscall.EIO)
	wantSends(t, rec, 4242, -4242, -4242)
}

// TestSeatbeltGroupGateSealedSendsNothing: once sealed, a late cancel, Kill or
// second seal reaches neither ID.
func TestSeatbeltGroupGateSealedSendsNothing(t *testing.T) {
	g, rec := newRecordedGuard(t)
	if err := g.seal(nil); err != nil {
		t.Fatalf("seal: %v", err)
	}
	g.cancel()
	_ = g.kill()
	_ = g.seal(syscall.EIO)
	wantSends(t, rec, -4242)
}

// TestSeatbeltGroupGateFailedSealStillCloses: a final send that fails still
// seals the gate, since the reap follows it either way.
func TestSeatbeltGroupGateFailedSealStillCloses(t *testing.T) {
	g, rec := newRecordedGuard(t, syscall.EINVAL)
	if err := g.seal(nil); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("seal = %v, want EINVAL", err)
	}
	g.cancel()
	_ = g.kill()
	wantSends(t, rec, -4242)
}

// TestSeatbeltGroupGateSealKillsLeaderWhenAsked: after a failed observation the
// seal kills the unreaped leader by PID before the group.
func TestSeatbeltGroupGateSealKillsLeaderWhenAsked(t *testing.T) {
	g, rec := newRecordedGuard(t)
	if err := g.seal(syscall.EIO); err != nil {
		t.Fatalf("seal: %v", err)
	}
	wantSends(t, rec, 4242, -4242)
}

// TestSeatbeltGroupGateFailedKillRetries pins the background Kill's retry: a
// failed group signal can be retried before the reap.
func TestSeatbeltGroupGateFailedKillRetries(t *testing.T) {
	g, rec := newRecordedGuard(t, syscall.EINVAL)
	if err := g.kill(); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("first close = %v, want EINVAL", err)
	}
	if err := g.kill(); err != nil {
		t.Fatalf("second close = %v, want nil", err)
	}
	wantSends(t, rec, -4242, -4242)
}

// injectedFailure is an observer factory that fails, as kqueue setup can.
func injectedFailure(int) (processExitObserver, error) {
	return nil, errors.New("injected")
}

// TestSeatbeltContainedRunObserverSetupFailureReportsLeaderStatus: when exit
// observation cannot be set up for a launched foreground command, the result
// comes through the wait path (the reaped leader's status, the observer error),
// as the verifier's contract requires of a launched command.
func TestSeatbeltContainedRunObserverSetupFailureReportsLeaderStatus(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			runner := unixRunner{spawn: sc.spawn, contain: func(ctx context.Context, spawn spawnFunc, spec execSpec, o, e io.Writer) (int, error, error) {
				return containGroup(ctx, unixStarter{spawn: spawn, observe: injectedFailure}, spec, o, e)
			}}
			spec := helperSpec(t, "sleep")
			res, err := awaitRun(t, goRun(context.Background(), runner, spec))
			if err == nil || !strings.Contains(err.Error(), "observe background process exit") {
				t.Errorf("Run err = %v, want the observer error", err)
			}
			if res.ExitCode != -1 {
				t.Errorf("ExitCode = %d, want -1 for the reaped leader", res.ExitCode)
			}
			if res.TimedOut {
				t.Error("TimedOut set on observer setup failure")
			}
		})
	}
}

// TestSeatbeltStartObserverSetupFailureFailsClosed pins the background Start
// across the refactor: it still kills and reaps the child and fails with the
// observer error, never returning a process.
func TestSeatbeltStartObserverSetupFailureFailsClosed(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			s := unixStarter{spawn: sc.spawn, observe: injectedFailure}
			spec := helperSpec(t, "sleep")
			type outcome struct {
				proc backgroundProcess
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				p, err := s.Start(spec, io.Discard, io.Discard)
				done <- outcome{p, err}
			}()
			select {
			case o := <-done:
				if o.proc != nil {
					t.Errorf("Start returned a %T, want nil", o.proc)
				}
				if o.err == nil || !strings.Contains(o.err.Error(), "observe background process exit: injected") {
					t.Errorf("Start err = %v, want the injected observer error", o.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Start did not return within 10s")
			}
		})
	}
}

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
			waitStarted := false
			// Register the fallback reap first so cleanup kills before waiting.
			t.Cleanup(func() {
				if !waitStarted {
					_ = cmd.Wait()
				}
			})
			leader := killPIDOnCleanup(t, pid)
			if got := waitForPidfile(t, pidfile); got != pid {
				t.Fatalf("pidfile = %d, want leader pid %d", got, pid)
			}

			p := &unixProcess{
				cmd:      cmd,
				pgid:     pid,
				observer: failedObserver{errors.New("injected")},
				group:    processGroupGuard{pgid: pid},
			}
			// A manager Stop may have already signaled the original group.
			if err := p.Kill(); err != nil {
				t.Fatalf("Kill before observer failure: %v", err)
			}
			done := make(chan error, 1)
			waitStarted = true
			go func() {
				_, _, err := p.Wait()
				done <- err
			}()
			select {
			case err := <-done:
				leader.markReaped()
				if err == nil || !strings.Contains(err.Error(), "observe background process exit") {
					t.Errorf("Wait err = %v, want the observe background process exit error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Wait still blocked 5s after a failed observation; the moved leader was not killed")
			}
			if !leader.waitGone() {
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

// readChildPID tracks the child PID a fixture published in dir for cleanup.
func readChildPID(t *testing.T, dir string) *trackedPID {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "child.pid"))
	if err != nil {
		t.Fatalf("child.pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		t.Fatalf("child.pid = %q, want a positive PID", data)
	}
	return killPIDOnCleanup(t, pid)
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
			child := readChildPID(t, root)
			if !strings.Contains(res.Content, tc.wantContent) {
				t.Errorf("content = %q, want %q", res.Content, tc.wantContent)
			}
			if !child.waitGone() {
				t.Errorf("group child pid %d still alive after run_command returned", child.pid)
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
	child := readChildPID(t, root)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !strings.Contains(out, "status: passed") {
		t.Errorf("verify output = %q, want status: passed", out)
	}
	if !child.waitGone() {
		t.Errorf("group child pid %d still alive after the verifier returned", child.pid)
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
	holder := readChildPID(t, root)
	if r.err != nil {
		t.Fatalf("invoke: %v", r.err)
	}
	if !strings.Contains(r.res.Content, "exit code: 0") || strings.Contains(r.res.Content, "command failed to run") {
		t.Errorf("content = %q, want exit code: 0 and no command failed to run", r.res.Content)
	}
	if !holder.waitGone() {
		t.Errorf("pipe holder pid %d still alive after run_command returned", holder.pid)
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
	child := readChildPID(t, root)
	if !strings.Contains(res.Content, "exit code: 0") {
		t.Errorf("content = %q, want exit code: 0", res.Content)
	}
	if processGone(child.pid) {
		child.markReaped()
		t.Errorf("host child pid %d gone after the command returned; want it still running", child.pid)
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

// trackedPID is a fixture PID that cleanup may kill. Test goroutine only.
type trackedPID struct {
	pid  int
	gone bool
}

func (p *trackedPID) markReaped() { p.gone = true }

func (p *trackedPID) waitGone() bool {
	if waitProcessGone(p.pid) {
		p.gone = true
		return true
	}
	return false
}

// killPIDOnCleanup tracks pid and kills it, never a group, at cleanup unless
// the test saw it gone or reaped first: by then its number may belong to an
// unrelated process.
func killPIDOnCleanup(t *testing.T, pid int) *trackedPID {
	p := &trackedPID{pid: pid}
	t.Cleanup(func() {
		if !p.gone && !processGone(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return p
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
			holder := killPIDOnCleanup(t, waitForPidfile(t, pidfile))
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("Run = (exit %d, %v), want (0, nil): the group was not ended before the reap", res.ExitCode, err)
			}
			if !holder.waitGone() {
				t.Errorf("pipe holder pid %d still alive after Run", holder.pid)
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
			child := killPIDOnCleanup(t, waitForPidfile(t, pidfile))
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("Run = (exit %d, %v), want (0, nil)", res.ExitCode, err)
			}
			if !child.waitGone() {
				t.Errorf("group child pid %d still alive after Run", child.pid)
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
			leader := killPIDOnCleanup(t, waitForPidfile(t, pidfile))
			cancel()
			res, err := awaitRun(t, done)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run err = %v, want context.Canceled", err)
			}
			if res.TimedOut {
				t.Error("TimedOut set on a cancel")
			}
			if !leader.waitGone() {
				t.Errorf("leader pid %d that left its group still alive after cancel", leader.pid)
			}
		})
	}
}

func TestSeatbeltContainedRunTimeoutEndsGroup(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/grandchild.pid"
			spec := helperSpec(t, "groupkill", pidfile)
			ctx, expire := fixtureDeadline(t)
			done := goRun(ctx, containedRunner(sc), spec)
			grandchild := killPIDOnCleanup(t, waitForPidfile(t, pidfile))
			expire()
			res, err := awaitRun(t, done)
			if !errors.Is(err, context.DeadlineExceeded) || !res.TimedOut {
				t.Errorf("Run = (TimedOut %v, %v), want (true, DeadlineExceeded)", res.TimedOut, err)
			}
			if !grandchild.waitGone() {
				t.Errorf("grandchild pid %d still alive after timeout", grandchild.pid)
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
