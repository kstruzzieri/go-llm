//go:build darwin

package tools

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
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
