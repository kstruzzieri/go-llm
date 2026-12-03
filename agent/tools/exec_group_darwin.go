//go:build darwin

package tools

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
