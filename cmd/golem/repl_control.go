package main

import (
	"fmt"
	"io"
	"sync"
)

// promptText is the interactive REPL prompt. Centralized so the loop and the
// async-notice reprint stay in sync.
const promptText = "golem> "

// ctrlCHint is shown on the first Ctrl-C at an idle prompt. The second Ctrl-C
// (with no intervening input) quits — matching the Node/Claude-Code convention
// where a single Ctrl-C at an idle prompt never exits outright.
const ctrlCHint = "(press Ctrl-C again or type /exit to quit)"

// replControl coordinates three concurrent writers to the terminal — the REPL
// loop, asynchronous notices (e.g. startup auto-index warnings on their own
// goroutine), and the Ctrl-C signal handler — behind one mutex.
//
// It fixes two UX problems:
//   - Async notices printed after the "golem> " prompt used to leave no visible
//     prompt, so the REPL looked hung. notice() reprints the prompt when idle.
//   - Ctrl-C used to only ever cancel the in-flight turn, with no way to quit
//     short of Ctrl-D or /exit. interrupt() now quits on a second idle Ctrl-C.
type replControl struct {
	mu         sync.Mutex
	out        io.Writer       // stdout: the prompt and the idle-time notice reprint
	errOut     io.Writer       // stderr: mid-turn notices, kept off the renderer's stream
	interrupts chan<- struct{} // buffered(1): request cancellation of the in-flight turn
	quit       func()          // cancels the REPL context so runREPL returns (clean exit)
	atPrompt   bool            // true while idle at the prompt, waiting for input
	armed      bool            // a prior idle Ctrl-C armed the next one to quit

	// idleDisplay renders an idle-time message. The line source owns it,
	// because only the source knows whether a prompt is on screen and how to
	// restore it. Never nil: modes that build a control but no source (-plan,
	// Agentflow task) never call setIdleDisplay, and today that is safe only
	// because enterPrompt is unreachable there. Defaulting removes a nil
	// dereference one future caller away.
	idleDisplay func(string)

	// suspended holds notices back while another process owns the terminal;
	// queued collects them in arrival order for the flush on resume.
	suspended bool
	queued    []string

	// defaultDisplay is the source-free rendering, kept so a source can be
	// unbound when it closes. Callers leave prompt mode (leavePrompt) before
	// unbinding on REPL exit so shutdown notices print without promptText.
	defaultDisplay func(string)
}

func newReplControl(out, errOut io.Writer, interrupts chan<- struct{}, quit func()) *replControl {
	c := &replControl{out: out, errOut: errOut, interrupts: interrupts, quit: quit}
	c.defaultDisplay = func(msg string) {
		_, _ = fmt.Fprintf(out, "\n%s\n%s", msg, promptText)
	}
	c.idleDisplay = c.defaultDisplay
	return c
}

// setIdleDisplay hands idle rendering to the line source, before any goroutine
// that can emit a notice starts. A nil fn restores the source-free default and
// is how a closing source unbinds itself.
func (c *replControl) setIdleDisplay(fn func(string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if fn == nil {
		fn = c.defaultDisplay
	}
	c.idleDisplay = fn
}

// enterPrompt marks the REPL idle. It prints nothing: the line source owns the
// prompt, because the editor arriving in task 5 prints and repaints its own and
// a second printer would double every one. Resets the quit-arm, since reaching
// a fresh prompt is intervening activity.
func (c *replControl) enterPrompt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.atPrompt = true
	c.armed = false
}

// enterTurn marks the REPL busy: a line was read and is being dispatched or
// run. A Ctrl-C from here on cancels the turn rather than quitting.
func (c *replControl) enterTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.atPrompt = false
	c.armed = false
}

// leavePrompt marks the REPL loop no longer waiting at a prompt (on EOF,
// /exit, double Ctrl-C quit, or read error) and flushes any suspended notices
// to errOut, so notices emitted during shutdown print cleanly without
// reprinting promptText.
func (c *replControl) leavePrompt() {
	c.mu.Lock()
	queued := c.queued
	c.queued, c.suspended = nil, false
	c.atPrompt = false
	c.armed = false
	c.mu.Unlock()

	for _, line := range queued {
		_, _ = fmt.Fprintln(c.errOut, line)
	}
}

// notice prints an asynchronous message. When idle at the prompt it reprints
// the prompt underneath so the prompt is never buried by the message.
// suspendNotices holds asynchronous messages back while something else owns the
// terminal -- today, the external editor /edit spawns. A notice painted over a
// full-screen editor corrupts its display with nothing to repaint it, since the
// editor, not golem, owns the screen.
func (c *replControl) suspendNotices() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.suspended = true
}

// resumeNotices releases the terminal and flushes whatever arrived meanwhile,
// in order. Messages are delivered rather than dropped: they are warnings the
// user still needs, just not during the edit.
func (c *replControl) resumeNotices() {
	c.mu.Lock()
	queued := c.queued
	c.queued, c.suspended = nil, false
	c.mu.Unlock()

	for _, line := range queued {
		c.notice(line)
	}
}

func (c *replControl) notice(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.suspended {
		// Bounded: a stuck editor must not let a chatty producer grow this
		// without limit. The oldest are dropped, since the newest describe the
		// state the user is returning to.
		const maxQueuedNotices = 64
		c.queued = append(c.queued, line)
		if len(c.queued) > maxQueuedNotices {
			c.queued = c.queued[len(c.queued)-maxQueuedNotices:]
		}
		return
	}
	if c.atPrompt {
		// The mutex is held across the call so the atPrompt decision and the
		// display action stay one policy operation. The source must therefore
		// not call back into replControl from IdleDisplay.
		c.idleDisplay(line)
		return
	}
	// Mid-turn: write to stderr so the notice never splices into the renderer's
	// stdout stream (the renderer writes stdout unsynchronized during a turn).
	_, _ = fmt.Fprintln(c.errOut, line)
}

// interrupt handles one Ctrl-C. Mid-turn: request turn cancellation. Idle at
// the prompt: the first Ctrl-C arms and hints; the second quits.
func (c *replControl) interrupt() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.atPrompt {
		// Non-blocking: the turn watcher drains at most one; extras are no-ops.
		select {
		case c.interrupts <- struct{}{}:
		default:
		}
		return
	}
	if c.armed {
		c.atPrompt = false
		c.armed = false
		c.quit()
		return
	}
	c.armed = true
	c.idleDisplay(ctrlCHint)
}
