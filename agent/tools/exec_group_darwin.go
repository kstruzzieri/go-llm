//go:build darwin

package tools

import (
	"context"
	"io"
)

// runGroupContained is the Seatbelt foreground runner's lifecycle (#908): the
// one background jobs use. It starts the command through the background
// starter's code (no context reaches the spawn), routes ctx's cancellation to
// the gate's cancel, and waits through unixProcess.Wait, which observes the
// leader's exit without reaping it, seals the gate with a final group SIGKILL
// while the unreaped leader still pins the group ID, then reaps. A done ctx
// spawns nothing.
func runGroupContained(ctx context.Context, spawn spawnFunc, spec execSpec, stdout, stderr io.Writer) (exitCode int, waitErr, startErr error) {
	return containGroup(ctx, unixStarter{spawn: spawn}, spec, stdout, stderr)
}

// containGroup is runGroupContained over a given starter, so tests can inject
// an exit observer that fails.
func containGroup(ctx context.Context, s unixStarter, spec execSpec, stdout, stderr io.Writer) (exitCode int, waitErr, startErr error) {
	if err := ctx.Err(); err != nil {
		return -1, nil, err
	}
	p, err := s.start(spec, stdout, stderr)
	if err != nil {
		return -1, nil, err
	}
	stop := context.AfterFunc(ctx, p.group.cancel)
	code, _, err := p.Wait()
	stop()
	return code, err, nil
}

// cancel is a foreground run's context cancellation (#908): it kills the
// leader's PID, then its group, and leaves the gate open. While the gate is
// open the leader is unreaped, so both IDs are still ours; killing the PID
// ends a leader that moved itself out of its group at once. Wait's seal still
// sends its own group signal before the reap, which also reaches a process
// forked between this cancel and the leader's exit.
func (g *processGroupGuard) cancel() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	_ = g.send(g.pgid)
	_ = g.send(-g.pgid)
}
