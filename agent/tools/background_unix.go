//go:build linux || darwin

package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"syscall"
)

// unixStarter starts detached background processes as leaders of their own
// process group. Unlike unixRunner it spawns with no context
// (context.Background): the manager owns lifetime after publication, so no
// context may kill the child behind its back. A Seatbelt foreground run
// (runGroupContained, darwin) starts through it too and routes its context to
// the group gate instead.
type unixStarter struct {
	spawn   spawnFunc                                  // nil means osExecSpawn
	observe func(pid int) (processExitObserver, error) // nil means newProcessExitObserver
}

func newPlatformStarter() backgroundStarter { return unixStarter{} }

func (s unixStarter) Start(spec execSpec, stdout, stderr io.Writer) (backgroundProcess, error) {
	p, err := s.start(spec, stdout, stderr)
	if err != nil {
		return nil, err // never a typed-nil *unixProcess in the interface
	}
	if fo, ok := p.observer.(failedObserver); ok {
		_, _, _ = p.Wait()
		return nil, fmt.Errorf("observe background process exit: %w", fo.err)
	}
	return p, nil
}

// start is Start's body, returning the concrete process so a foreground
// runner can reach its group gate. It returns every spawned process for its
// caller to Wait on, even when exit observation could not be set up: Wait then
// reports the observer error with the reaped exit status.
func (s unixStarter) start(spec execSpec, stdout, stderr io.Writer) (*unixProcess, error) {
	spawn := s.spawn
	if spawn == nil {
		spawn = osExecSpawn
	}
	cmd := spawn(context.Background(), spec, stdout, stderr)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Pid()
	observe := s.observe
	if observe == nil {
		observe = newProcessExitObserver
	}
	observer, err := observe(pid)
	if err != nil {
		// Report the observer error through Wait along with any exit status.
		observer = failedObserver{err}
	}
	// Remember the PGID now (== child PID: the spawner makes it a group leader).
	return &unixProcess{
		cmd:      cmd,
		pgid:     pid,
		observer: observer,
		// If ownership was already lost, even a cancel racing the first
		// Wait must see a sealed gate.
		group: processGroupGuard{pgid: pid, sealed: errors.Is(err, syscall.ECHILD)},
	}, nil
}

type unixProcess struct {
	cmd      procCmd
	pgid     int
	observer processExitObserver
	group    processGroupGuard

	waited        sync.Once
	code          int
	managerKilled bool
	waitErr       error
}

func (p *unixProcess) PID() int { return p.pgid }

// Wait observes exit, seals the signal gate, then reaps, on the first call
// only; every later call returns the first one's result. Observing again
// would wait on, then close, an observer descriptor whose number may by
// then belong to another file. An ECHILD from the observer means the
// numeric IDs can no longer be trusted. Other observation failures require
// stopping the still-owned leader even if a manager stop already signaled
// its original group.
func (p *unixProcess) Wait() (int, bool, error) {
	p.waited.Do(func() { p.code, p.managerKilled, p.waitErr = p.wait() })
	return p.code, p.managerKilled, p.waitErr
}

// wait is Wait's body, run once.
func (p *unixProcess) wait() (int, bool, error) {
	observeErr := p.observer.Wait()
	_ = p.group.seal(observeErr)
	_ = p.observer.Close()
	waitErr := p.cmd.Wait()
	state := p.cmd.State()
	if state == nil {
		// No exit status is available after a failed reap.
		if observeErr != nil {
			return -1, false, fmt.Errorf("observe background process exit: %w", observeErr)
		}
		return -1, false, waitErr
	}
	code := state.ExitCode() // killed-by-signal leader reports -1
	managerKilled := p.group.wasManagerKill(code)
	if observeErr != nil {
		return code, managerKilled, fmt.Errorf("observe background process exit: %w", observeErr)
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			// Normal process exit (non-zero or signal): real code, nil error.
			return code, managerKilled, nil
		}
		// Preserve other wait errors, incl. exec.ErrWaitDelay — there the
		// process HAS exited and ProcessState is valid, so the real code
		// accompanies the error.
		return code, managerKilled, waitErr
	}
	return code, managerKilled, nil
}

// Kill SIGKILLs the whole managed group. Idempotent; never waits.
//
// ESRCH (group gone) is success. EPERM is treated as success too: children
// normally run with our real uid, so EPERM on the remembered pgid usually
// means a zombie-only group (darwin returns EPERM, not ESRCH, when the sole
// member is exited-but-unreaped — the routine stop-vs-reap window) or a
// recycled pgid now owned by another uid, both correctly "nothing left for
// us to kill" under the managed-process-group containment policy. Known
// limitation of that policy: a group member whose real uid changed (which
// requires the user to have approved a sudo-style command) is live but
// unsignalable, so EPERM then masks it and the process lingers until it
// exits on its own.
func (p *unixProcess) Kill() error {
	return p.group.kill()
}

// processGroupGuard gates every signal to a process group, and to its leader,
// while the unreaped leader pins both IDs. A sealed gate sends nothing.
type processGroupGuard struct {
	mu              sync.Mutex
	pgid            int
	sealed          bool
	managerSignaled bool
	// signal is kill(2); nil means syscall.Kill. Set only by tests.
	signal func(pid int, sig syscall.Signal) error
}

// sendSignal delivers sig to pid (negative for the group) and returns the raw
// error. Callers hold mu.
func (g *processGroupGuard) sendSignal(pid int, sig syscall.Signal) error {
	if g.signal != nil {
		return g.signal(pid, sig)
	}
	return syscall.Kill(pid, sig)
}

// send delivers SIGKILL to pid (negative for the group) and returns the raw
// error. Callers hold mu.
func (g *processGroupGuard) send(pid int) error {
	return g.sendSignal(pid, syscall.SIGKILL)
}

// terminate sends SIGTERM to the managed process group while the gate is open.
// Unlike kill, it does not latch managerSignaled so a later kill or seal still
// escalates to SIGKILL.
func (g *processGroupGuard) terminate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed {
		return nil
	}
	return groupGone(g.sendSignal(-g.pgid, syscall.SIGTERM))
}

// kill records a successful manager stop so repeated stops are idempotent.
// Wait still owns the final seal and any observer-error recovery.
func (g *processGroupGuard) kill() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed || g.managerSignaled {
		return nil
	}
	err := groupGone(g.send(-g.pgid))
	if err == nil {
		g.managerSignaled = true
	}
	return err
}

// seal permanently closes the gate. With ECHILD the process may already
// have been reaped elsewhere, so neither numeric ID is safe to signal.
func (g *processGroupGuard) seal(observeErr error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sealed {
		return nil
	}
	g.sealed = true
	if errors.Is(observeErr, syscall.ECHILD) {
		return nil
	}
	var leaderErr error
	if observeErr != nil {
		// A prior manager stop targeted only the group. Its leader may
		// still be alive outside that group and would block the reap.
		leaderErr = groupGone(g.send(g.pgid))
	} else if g.managerSignaled {
		return nil
	}
	return errors.Join(leaderErr, groupGone(g.send(-g.pgid)))
}

func (g *processGroupGuard) wasManagerKill(exitCode int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.managerSignaled && exitCode == -1
}

// groupGone maps a group signal's ESRCH (group gone) and EPERM (on darwin, a
// zombie-only group; see Kill) to success.
func groupGone(err error) error {
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

type processExitObserver interface {
	Wait() error
	Close() error
}

// failedObserver stands in for an exit observer that could not be set up.
// Its Wait immediately returns the setup error to the normal cleanup path.
type failedObserver struct{ err error }

func (o failedObserver) Wait() error { return o.err }
func (failedObserver) Close() error  { return nil }
