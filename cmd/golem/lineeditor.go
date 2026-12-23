package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"golang.org/x/term"
)

// discardHistory is the History bound for an approval read. Approval answers
// are structurally incapable of reaching goal history: a different method, a
// binding that stores nothing, and RecordGoal never called on that path. An
// up arrow at an approval prompt therefore has nothing to offer.
type discardHistory struct{}

func (discardHistory) Add(string) {}
func (discardHistory) Len() int   { return 0 }

// At panics as term.History requires for an out-of-range index. Len is always
// zero, so x/term's bounds check (terminal.go historyAt) never calls it.
func (discardHistory) At(int) string { panic("golem: discard history has no entries") }

// Compile-time assertion: the discard binding must satisfy x/term's contract.
var _ term.History = discardHistory{}

// continuationPrompt replaces the goal prompt once an odd trailing-backslash
// run has opened an explicit continuation (spec 8.2).
const continuationPrompt = "...> "

// errInterrupted is the editor-local Ctrl-C event for an approval read. It
// never crosses the approver boundary: replApprover maps it to
// context.Canceled so the REPL and the Agentflow author classify one shared
// error instead of an editor-specific sentinel.
var errInterrupted = errors.New("interrupted")

// errSegmentFlagMissing reports that the Terminal returned a line the key
// filter never framed. It is an internal protocol failure, not a user-input
// problem: the provenance of this line -- and so of every later one -- is
// unknown, and an approval read may depend on exactly that bit. Fail closed
// rather than reading on.
var errSegmentFlagMissing = errors.New("golem: terminal returned a line with no segment flag; terminator provenance is unknown")

// termIO is the single io.ReadWriter term.NewTerminal takes. Input comes from
// the key filter and output goes to stdout, so they have to be joined into one
// object; nothing else needs the pair.
type termIO struct {
	r io.Reader
	w io.Writer
	// writeErr, when set, keeps the first write error since editorSource.read
	// last cleared it. x/term ignores its own write errors (the prompt
	// included), so this is the only way an answer read learns that its
	// question was never drawn. Shared by every copy, as each Terminal holds
	// its own.
	writeErr *atomic.Pointer[error]
	// answer marks an answer read's window. read sets it on e.rw before the
	// window binds a Terminal, and each Terminal holds its own copy.
	answer bool
	// onInput notifies listeners whenever raw input bytes arrive (#946).
	onInput func()
}

// Read refuses, in an answer window whose writes have failed, before reading
// anything: x/term draws the prompt, drops the write error and then reads, so
// without this the editor would wait on a keystroke for a question nobody saw.
// A paste already begun is the exception. It is read through its end marker,
// so its tail is not left in the terminal's input queue for the shell to run
// after golem exits.
func (t termIO) Read(p []byte) (int, error) {
	if t.answer && t.writeErr != nil {
		if werr := t.writeErr.Load(); werr != nil {
			if f, ok := t.r.(*keyFilter); !ok || !f.inPaste {
				return 0, questionNotShown(*werr)
			}
		}
	}
	n, err := t.r.Read(p)
	if n > 0 && t.onInput != nil {
		t.onInput()
	}
	return n, err
}

// Write forwards to the output and records the first write error of the current
// read window in writeErr, which x/term would otherwise drop.
func (t termIO) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil && t.writeErr != nil {
		t.writeErr.CompareAndSwap(nil, &err)
	}
	return n, err
}

// terminalBinding owns the answer to "where does terminal output go right
// now": the current Terminal, or the scanner the editor permanently fell back
// to after MakeRaw failed.
//
// Its mutex is held through pointer lookup and every nonblocking operation, so
// a notice, a resize, or a paste escape can never target a Terminal that has
// already been discarded. The sole reader is the one exception: it snapshots
// under the mutex, releases it, and then calls the blocking ReadLine. Only that
// same goroutine may replace the snapshot, and only after ReadLine returns.
type terminalBinding struct {
	mu     sync.Mutex
	tm     *term.Terminal
	fallen lineSource

	// out is where an idle message goes before the first read has built a
	// Terminal. The auto-index goroutine can emit a notice in exactly that
	// window -- the display is bound before the job starts -- and without this
	// the message would be dropped on the floor. The terminal is still cooked
	// there, so a plain line is the correct rendering.
	out io.Writer
}

// snapshot hands the reader the current Terminal so it can block on ReadLine
// without holding the mutex, which would deadlock every asynchronous notice for
// as long as the user is thinking.
func (b *terminalBinding) snapshot() *term.Terminal {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tm
}

// retire closes one raw window atomically with respect to notices and resize.
// Nothing can reach the old Terminal after Restore makes the descriptor
// cooked, and anything waiting on the lock observes tm=nil afterward.
func (b *terminalBinding) retire(restore func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	defer func() { b.tm = nil }()
	if b.tm != nil {
		b.tm.SetBracketedPasteMode(false)
	}
	return restore()
}

func (b *terminalBinding) fallenSource() lineSource {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fallen
}

// fallBack makes the swap to the scanner atomic with respect to reads, notices,
// resize, and paste escapes: after it returns, none of them can reach a
// Terminal whose descriptor was never put into raw mode.
func (b *terminalBinding) fallBack(src lineSource) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fallen = src
	b.tm = nil
}

// write sends bytes through the bound Terminal under the binding mutex, so it
// serializes with notices and resize. On a freshly recreated Terminal
// (cursorX/cursorY zero) Terminal.Write passes the bytes straight through,
// which is what lets the interrupt cycle emit a literal CRLF.
func (b *terminalBinding) write(s string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tm != nil {
		_, _ = b.tm.Write([]byte(s))
	}
}

// setPrompt switches the prompt shown by the bound Terminal. It must go
// through the binding: an asynchronous notice repaints the prompt from
// Terminal.Write, so an unsynchronized SetPrompt would race that read.
func (b *terminalBinding) setPrompt(prompt string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tm != nil {
		b.tm.SetPrompt(prompt)
	}
}

// resize applies the terminal's current size to whatever is bound. The query
// runs INSIDE the lock, and installTerminal queries the same way, so the two
// cannot interleave into a stale result: whichever holds the lock last also
// asked last. Querying outside would let a SIGWINCH that arrives mid-install be
// overwritten by the size read before it, leaving the wrong width for the whole
// read. The query is an ioctl, and the lock is never held across ReadLine.
func (b *terminalBinding) resize(size func() (int, int, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tm == nil {
		return
	}
	if width, height, ok := size(); ok {
		_ = b.tm.SetSize(width, height)
	}
}

// installTerminal binds a Terminal and brings it fully up -- size, then
// bracketed paste -- as one operation. A half-installed Terminal must never be
// observable: a notice or resize landing between the bind and the size would
// paint at the wrong width, and between the size and the paste enable would
// leave markers off for part of the read.
func (b *terminalBinding) installTerminal(tm *term.Terminal, size func() (int, int, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fallen != nil {
		return
	}
	b.tm = tm
	if width, height, ok := size(); ok {
		_ = tm.SetSize(width, height)
	}
	tm.SetBracketedPasteMode(true)
}

// idleDisplay writes an asynchronous message. Terminal.Write repaints the
// prompt and any partially typed input itself, so unlike the scanner the editor
// adds nothing of its own.
func (b *terminalBinding) idleDisplay(msg string) {
	b.mu.Lock()
	if s := b.fallen; s != nil {
		// Released before delegating: the scanner takes its own display lock,
		// and holding two display locks at once is how the notice path and the
		// interrupt path form a cycle.
		b.mu.Unlock()
		s.IdleDisplay(msg)
		return
	}
	// Deferred from here on: the write below is upstream code over a writer this
	// package does not own, and a panic in it would otherwise leave the binding
	// locked forever -- wedging Close and every later notice.
	defer b.mu.Unlock()
	if b.tm != nil {
		_, _ = b.tm.Write([]byte(msg + "\n"))
		return
	}
	if b.out != nil {
		_, _ = fmt.Fprintf(b.out, "%s\n", msg)
	}
}

// editorSource is the TTY line source: an x/term.Terminal over the key filter,
// with raw mode scoped to one logical read.
//
// Reads are synchronous and there is no owner goroutine. Cancelling a blocked
// read(2) on a tty needs a per-platform poll loop and a self-pipe wakeup;
// wrapping the read in a goroutine does not provide it, because it abandons the
// caller while the read stays live and the terminal stays raw.
type editorSource struct {
	stdinFD  int
	stdoutFD int
	stderr   io.Writer
	ops      termOps

	// rw and filter are built once. A per-read key filter would drop the bytes
	// it retains across chunk boundaries and the typeahead already buffered.
	rw     termIO
	filter *keyFilter

	hist   *goalHistory // nil when history is disabled
	recall term.History // hist, or discardHistory when it is nil

	binding terminalBinding

	resizeDone chan struct{}
	resizeWG   sync.WaitGroup
	stopResize func()
	stopOnce   sync.Once

	fallback     func() lineSource
	fallbackOnce sync.Once

	// onInterrupt delivers an out-of-paste Ctrl-C to the policy owner
	// (replControl.interrupt in production). Called by the sole reader with no
	// editor lock held -- the interrupt owner renders its hint back through
	// IdleDisplay, and holding the binding mutex here would deadlock that
	// cycle. Never nil (withDefaults installs a no-op).
	onInterrupt func()

	// rawState is the termios saved by the current or last raw window. It is
	// cleared only once Restore succeeds, so a failed restore leaves exactly one
	// retry for Close. Owned by the sole reader and by Close, which the mode
	// boundary keeps from overlapping.
	rawState *term.State

	closeOnce sync.Once
	closeErr  error
}

// Compile-time assertion: editorSource must satisfy lineSource.
var _ lineSource = (*editorSource)(nil)

// newEditorSource builds the editor. resize may be nil (platforms without a
// watcher); fallback is invoked at most once, and only if MakeRaw fails.
func newEditorSource(cfg inputConfig, resize <-chan struct{}, stopResize func(),
	fallback func() lineSource) *editorSource {

	cfg = cfg.withDefaults()
	if stopResize == nil {
		stopResize = func() {}
	}
	e := &editorSource{
		stdinFD:     int(cfg.Stdin.Fd()),
		stdoutFD:    int(cfg.Stdout.Fd()),
		stderr:      cfg.Stderr,
		ops:         cfg.Ops,
		filter:      newKeyFilter(cfg.In, maxGoalBytes),
		recall:      discardHistory{},
		stopResize:  stopResize,
		resizeDone:  make(chan struct{}),
		fallback:    fallback,
		onInterrupt: cfg.OnInterrupt,
	}
	e.rw = termIO{r: e.filter, w: cfg.Out, writeErr: new(atomic.Pointer[error]), onInput: cfg.OnInput}
	e.binding.out = cfg.Out
	if cfg.UseHistory {
		e.hist = openGoalHistory(cfg.Getenv, cfg.Root, func(msg string) {
			_, _ = fmt.Fprintln(cfg.Stderr, msg)
		}, cfg.HistoryIssue)
		e.recall = e.hist
	}
	if resize != nil {
		e.resizeWG.Add(1)
		go e.watchSize(resize)
	}
	return e
}

// watchSize applies terminal resizes to whichever Terminal is bound. The size
// always comes from stdout: x/term's Windows GetSize calls
// GetConsoleScreenBufferInfo, an output-handle API, while Unix TIOCGWINSZ
// answers on either descriptor, so a mix-up is invisible on Unix and wrong on
// Windows.
func (e *editorSource) watchSize(resize <-chan struct{}) {
	defer e.resizeWG.Done()
	for {
		select {
		case <-e.resizeDone:
			return
		case <-resize:
			// The query happens under the binding lock, so it cannot be
			// overtaken by an install that measured the terminal earlier. A
			// transient failure is not worth interrupting the prompt for; the
			// terminal keeps its previous dimensions.
			e.binding.resize(e.currentSize)
		}
	}
}

// stopResizeDelivery stops the signal watcher and joins this source's consumer.
// Idempotent: both the permanent MakeRaw fallback and Close call it.
func (e *editorSource) stopResizeDelivery() {
	e.stopOnce.Do(func() {
		e.stopResize()
		close(e.resizeDone)
		e.resizeWG.Wait()
	})
}

func (e *editorSource) ReadGoal(ctx context.Context, prompt string) (string, bool, error) {
	return e.read(ctx, prompt, e.recall, true, func(s lineSource) (string, bool, error) {
		return s.ReadGoal(ctx, prompt)
	})
}

func (e *editorSource) ReadAnswer(ctx context.Context, prompt string) (string, bool, error) {
	// The discard binding covers the whole answer read, so no arrow key can
	// surface a goal at an approval prompt. Answers never compose: an approval
	// read takes exactly one segment (spec 8.3).
	return e.read(ctx, prompt, discardHistory{}, false, func(s lineSource) (string, bool, error) {
		return s.ReadAnswer(ctx, prompt)
	})
}

// read is one logical call: one raw window, one bracketed-paste window, and one
// reverse-order teardown, regardless of how many segments the Terminal returns
// inside it. Opening and closing per segment would flap termios in the middle
// of a paste.
//
// ctx cannot interrupt a read already blocked in read(2) on a tty: doing that
// needs a per-platform poll loop and a self-pipe wakeup, and wrapping the read
// in a goroutine does not provide it -- it abandons the caller while the read
// stays live and the terminal stays raw. Section 4 of the spec establishes that
// no cancellation source fires in that window, and the supported cancellation
// path is the in-band Ctrl-C byte routed to the policy owner.
//
// An already-cancelled ctx is a different question, and honoring it is free.
// Opening a raw window on a dead context would prompt a user who has already
// been told the session is over. delegate carries the caller's ctx for the
// scanner fallback, which can honor it throughout.
func (e *editorSource) read(ctx context.Context, prompt string, hist term.History,
	compose bool, delegate func(lineSource) (string, bool, error)) (line string, ok bool, err error) {

	if s := e.binding.fallenSource(); s != nil {
		return delegate(s)
	}
	if cerr := ctx.Err(); cerr != nil {
		return "", false, cerr
	}

	state, rawErr := e.ops.MakeRaw(e.stdinFD)
	if rawErr != nil {
		return delegate(e.fallBack(rawErr))
	}
	// Keep the oldest un-restored state, never the newest. If a previous
	// window's Restore failed, termios never returned to its original settings,
	// so what MakeRaw just handed back as "previous" is the raw state itself.
	// Restoring that at the end of this window would pin the terminal in raw
	// mode and clear the pending state, leaving Close nothing to retry.
	if e.rawState == nil {
		e.rawState = state
	}
	restoreState := e.rawState
	defer func() {
		// term.Restore does not emit ESC[?2004l, so retire disables paste first,
		// restores termios, and unbinds before releasing the display lock. A
		// notice or resize can therefore reach neither a half-retired Terminal
		// nor a cooked descriptor through Terminal.Write.
		if rerr := e.binding.retire(func() error {
			return e.ops.Restore(e.stdinFD, restoreState)
		}); rerr != nil {
			// Refuse to let a turn render on a terminal still in raw mode, where
			// every unsynchronized renderer newline staircases. rawState is kept
			// so Close can retry the restore exactly once. The restore's own
			// type names it, so a read error beside it is not blamed (#917).
			err = errors.Join(err, &terminalRestoreError{cause: rerr})
			line, ok = "", false
			return
		}
		e.rawState = nil
	}()

	refused := false
	// A new window: only its own writes can have hidden its prompt. Nothing
	// is bound yet, so no notice can write through termIO concurrently.
	e.rw.writeErr.Store(nil)
	e.rw.answer = !compose
	if !compose {
		// A question this window failed to draw is never answered, whatever
		// ends the window: a line (already read, so discarded), EOF, Ctrl-C,
		// a rejection, or termIO.Read refusing. A paste has been drained by
		// then. Registered after the teardown defer, so it runs first and
		// teardown's own writes do not count.
		defer func() {
			if werr := e.rw.writeErr.Load(); werr != nil && !errors.Is(err, errConsentNotShown) {
				line, ok, err = "", false, questionNotShown(*werr)
			}
		}()
	}
	e.bindTerminal(prompt, hist, &refused)

	// Composition state (spec 8.2), used only when compose is true. joined
	// tracks the byte length of strings.Join(parts, "\n") so every append can
	// be bounds-checked without re-summing.
	var parts []string
	joined := 0
	for {
		// The sole-reader exception: snapshot under the binding mutex, release
		// it, then block.
		current := e.binding.snapshot()
		seg, readErr := current.ReadLine()
		if refused {
			// x/term silently dropped the keystroke that would have pushed the
			// line past 4096 runes; surfacing that after the read is the whole
			// point of the watcher.
			//
			// Only on a read that produced a line. Accepting a line resets
			// x/term's cursor model, so the warning goes out through
			// Terminal.Write's cursor-zero fast path. After Ctrl-C the cursor
			// is still mid-line and Write would repaint the prompt plus the
			// entire cancelled input (terminal.go:751-753) before the
			// interrupt cycle can retire that Terminal -- and the warning is
			// moot there anyway, since the line it describes was discarded.
			refused = false
			if readErr == nil || errors.Is(readErr, term.ErrPasteIndicator) {
				e.binding.idleDisplay(lineLimitWarning)
			}
		}
		switch {
		case readErr == nil, errors.Is(readErr, term.ErrPasteIndicator):
			// ErrPasteIndicator only reports that the line happened to arrive
			// entirely inside a paste. It says nothing about whether more of
			// that paste is pending, so it is advisory here and the line is
			// real.
			//
			// Claiming the flag is mandatory, not bookkeeping: the filter
			// delivers at most one line terminator at a time and answers the
			// next Read with errTerminatorSwallowed while a flag is unclaimed,
			// so a reader that skipped this would fail on its second call.
			inPaste, flagOK := e.filter.PopSegmentFlag()
			if !flagOK {
				// Unlike an input rejection, buffered bytes here are of
				// unknown provenance and must not be reused.
				e.filter.Discard()
				return "", false, errSegmentFlagMissing
			}
			if !compose {
				if inPaste {
					// Spec 8.3: an approval answer whose terminator arrived
					// inside a paste is invalid. Drain the remaining paste
					// inside this same raw window -- otherwise lines 2..n
					// become later REPL goals -- and deny.
					derr := e.drainPasteSegments(current, &refused)
					switch {
					case derr == nil:
						return "", true, nil
					case derr == errPasteTooLarge:
						// The tail of the pasted answer overran the paste
						// budget mid-drain; the filter already consumed it.
						e.binding.idleDisplay(goalLimitWarning)
						e.bindTerminal(prompt, hist, &refused)
						return "", true, nil
					case errors.Is(derr, io.EOF):
						if e.filter.TakeTerminator() == termCtrlC {
							e.interruptCycle(prompt, hist, &refused, false)
							return "", false, errInterrupted
						}
						return "", false, nil
					default:
						return "", false, derr
					}
				}
				// The window's deferred check discards seg if the question
				// failed to draw.
				return seg, true, nil
			}
			if inPaste {
				if joinedLen(joined, len(parts), seg) > maxGoalBytes {
					// Rejecting mid-paste: the rest of this paste must be
					// drained and discarded, or its lines become later goals.
					derr := e.drainPasteSegments(current, &refused)
					parts, joined = nil, 0
					e.retireAndWarn(prompt, hist, &refused, goalLimitWarning)
					switch {
					case derr == nil, derr == errPasteTooLarge:
						// A bare errPasteTooLarge means the filter finished
						// the drain itself; either way the paste is gone and
						// the fresh Terminal reads on.
						continue
					case errors.Is(derr, io.EOF):
						if e.filter.TakeTerminator() == termCtrlC {
							e.interruptCycle(prompt, hist, &refused, true)
							if cerr := ctx.Err(); cerr != nil {
								return "", false, cerr
							}
							continue
						}
						return "", false, nil
					default:
						return "", false, derr
					}
				}
				joined = joinedLen(joined, len(parts), seg)
				parts = append(parts, seg)
				continue
			}
			trimmed, cont := splitBackslashTail(seg)
			// An empty final segment is dropped below, so it contributes
			// nothing -- not even a separator -- and must not be charged one.
			// Charging it rejects a goal of exactly maxGoalBytes whose paste
			// ended in a newline.
			dropped := trimmed == "" && len(parts) > 0
			if !dropped && joinedLen(joined, len(parts), trimmed) > maxGoalBytes {
				parts, joined = nil, 0
				e.retireAndWarn(prompt, hist, &refused, goalLimitWarning)
				continue
			}
			if cont {
				joined = joinedLen(joined, len(parts), trimmed)
				parts = append(parts, trimmed)
				e.binding.setPrompt(continuationPrompt)
				continue
			}
			if dropped {
				// A paste ending in a newline leaves an empty final segment
				// when the user presses Enter; the goal must not grow a
				// trailing blank line from it. Uniform for typed
				// continuations too: Enter alone at the continuation prompt
				// ends the goal without adding an empty line.
				return strings.Join(parts, "\n"), true, nil
			}
			parts = append(parts, trimmed)
			return strings.Join(parts, "\n"), true, nil
		case errors.Is(readErr, errPasteTooLarge):
			// The filter stopped an oversized paste and drained it (or the
			// stream ended trying). x/term may hold a partial line and stale
			// paste state, so the Terminal is retired, not reused.
			parts, joined = nil, 0
			e.retireAndWarn(prompt, hist, &refused, goalLimitWarning)
			if readErr == errPasteTooLarge {
				// The bare sentinel: the drain completed and typeahead after
				// the paste is intact. An answer read denies with no approval
				// error rather than re-prompting; a goal read keeps reading.
				if !compose {
					return "", true, nil
				}
				continue
			}
			// Joined with a stream error: EOF is a clean exit, anything else
			// propagates.
			if errors.Is(readErr, io.EOF) {
				return "", false, nil
			}
			return "", false, readErr
		case errors.Is(readErr, io.EOF):
			if e.filter.TakeTerminator() == termCtrlC {
				// Out-of-paste Ctrl-C (spec 7.2-7.5). x/term collapsed it to
				// io.EOF; the filter's tag recovers it. The cycle discards
				// composition and filter-retained bytes -- cooked-mode SIGINT
				// would have flushed the input queue, so that is fidelity --
				// and recreates the Terminal, whose line and cursor state are
				// unreachable and now stale.
				parts, joined = nil, 0
				if !compose {
					// An approval read never continues its prompt: deliver
					// the event once and report the interruption.
					e.interruptCycle(prompt, hist, &refused, false)
					return "", false, errInterrupted
				}
				e.interruptCycle(prompt, hist, &refused, true)
				if cerr := ctx.Err(); cerr != nil {
					// The second press: the policy owner canceled the REPL
					// context inside onInterrupt.
					return "", false, cerr
				}
				continue
			}
			// x/term collapses a closed stdin and Ctrl-D on an empty line to
			// io.EOF; both are a clean exit.
			return "", false, nil
		case errors.Is(readErr, errInvalidUTF8), errors.Is(readErr, errLiteralReplacement):
			// Spec 13b, input rejection. The filter has already dropped the
			// offending line and drained it, deliberately preserving the
			// typeahead that arrived after it, so Discard must NOT be called
			// here: that is the Ctrl-C path and would throw that typeahead away.
			// A rejection needs only a fresh Terminal.
			//
			// This is user input golem cannot represent, not a failure: the goal
			// prompt says so and reads on. No goal is returned, so runREPL never
			// reaches RecordGoal and no turn starts.
			parts, joined = nil, 0
			e.retireAndWarn(prompt, hist, &refused, rejectionWarning(readErr))
			if !compose {
				// An unrecognized approval answer denies. This is one, so the
				// turn takes its ordinary denial path rather than aborting with
				// a message about encoding.
				return "", true, nil
			}
			continue
		case errors.Is(readErr, errTerminatorSwallowed):
			// Spec 13b, internal protocol failure -- deliberately NOT reported
			// as an input problem. x/term consumed a line terminator without
			// producing a line, so segment provenance is already unknown and
			// some later line would silently inherit another segment's paste
			// state. Clearing the event and reading on is specifically wrong:
			// the lost flag may be the one an approval depends on.
			//
			// Fail closed. Unlike a rejection, buffered input here is of unknown
			// provenance too, so it is discarded rather than preserved. Both
			// paths below return, so composition state dies with the call.
			e.filter.Discard()
			e.retireAndWarn(prompt, hist, &refused, framingDefectWarning)
			if !compose {
				return "", true, nil // deny, as every uncertain outcome does
			}
			return "", false, readErr
		default:
			return "", false, readErr
		}
	}
}

// bindTerminal builds a fresh Terminal and installs it for the current logical
// read. x/term keeps cursor and line state that is unreachable from outside
// the package, so both a new read and a post-rejection recreation need a new
// instance rather than a reused one.
func (e *editorSource) bindTerminal(prompt string, hist term.History, refused *bool) {
	tm := term.NewTerminal(e.rw, prompt)
	tm.History = hist
	// The watcher for x/term's silent 4096-rune refusal. AutoCompleteCallback
	// runs before the length check, so it is the only place the refused
	// insertion is observable; ok=false declines the completion and lets the
	// upstream limit drop the key as it always has.
	tm.AutoCompleteCallback = func(line string, pos int, key rune) (string, int, bool) {
		if utf8.RuneCountInString(line) == maxEditorRunes && isPrintableKey(key) {
			*refused = true
		}
		return line, pos, false
	}
	e.binding.installTerminal(tm, e.currentSize)
}

// currentSize reports the terminal's dimensions from STDOUT's descriptor.
// x/term's Windows GetSize calls GetConsoleScreenBufferInfo, an output-handle
// API, while Unix TIOCGWINSZ answers on either, so a mix-up is invisible here
// and wrong there. ok=false means the query failed and the caller should leave
// the size alone.
func (e *editorSource) currentSize() (width, height int, ok bool) {
	width, height, err := e.ops.GetSize(e.stdoutFD)
	return width, height, err == nil
}

// interruptCycle is the shared out-of-paste Ctrl-C teardown: discard every
// filter-retained byte and flag (the kernel queue is untouchable and stays),
// recreate and rebind the Terminal, then deliver the event to the policy
// owner. crlf additionally emits a literal CRLF through the binding first --
// the replacement Terminal has cursor zero and cannot know where the discarded
// line left the physical cursor, so without it the owner's hint renders
// mid-line. onInterrupt runs with no editor lock held; the owner's hint comes
// back through IdleDisplay and would deadlock otherwise.
func (e *editorSource) interruptCycle(prompt string, hist term.History, refused *bool, crlf bool) {
	e.filter.Discard()
	e.bindTerminal(prompt, hist, refused)
	if crlf {
		e.binding.write("\r\n")
	}
	e.onInterrupt()
}

// retireAndWarn replaces the Terminal that is being discarded and only then
// prints msg, on a fresh physical line.
//
// The order is the whole point. A rejected read leaves x/term mid-line: its
// cursor model is non-zero and t.line still holds every rune it accepted, so
// Terminal.Write clears back to the prompt and repaints prompt plus line
// (terminal.go:733-753). Warning through that Terminal therefore re-prints the
// input being rejected -- for an oversized paste, a megabyte of it -- before
// the replacement exists. The replacement starts at cursor zero, where Write
// passes bytes straight through, and the explicit CRLF keeps the warning off
// whatever the retired Terminal left on screen. Same sequence interruptCycle
// uses for the Ctrl-C hint.
func (e *editorSource) retireAndWarn(prompt string, hist term.History, refused *bool, msg string) {
	e.bindTerminal(prompt, hist, refused)
	e.binding.write("\r\n")
	e.binding.idleDisplay(msg)
}

// drainPasteSegments reads and discards segments until one arrives outside the
// paste, so a mid-paste rejection cannot leak the paste's remaining lines as
// later goals. Allocation stays bounded: each discarded segment is dropped
// before the next is read.
func (e *editorSource) drainPasteSegments(tm *term.Terminal, refused *bool) error {
	// Every segment read here is discarded, so a 4096-refusal observed inside
	// the drain describes input that no longer exists. Leaving the flag set
	// would attribute the warning to whatever line is read next, or -- if that
	// line ends the read -- print it for a line that was never truncated.
	defer func() { *refused = false }()
	for {
		_, err := tm.ReadLine()
		if err != nil && !errors.Is(err, term.ErrPasteIndicator) {
			return err
		}
		inPaste, ok := e.filter.PopSegmentFlag()
		if !ok {
			e.filter.Discard()
			return errSegmentFlagMissing
		}
		if !inPaste {
			return nil
		}
	}
}

// isPrintableKey accepts exactly the set x/term's unexported isPrintable does:
// key >= 32 excluding the surrogate band x/term uses for its synthetic key
// runes (keyUnknown and friends). unicode.IsPrint accepts a different set and
// must not be substituted.
func isPrintableKey(key rune) bool {
	const surrogateMin, surrogateMax rune = 0xd800, 0xdbff
	return key >= 32 && (key < surrogateMin || key > surrogateMax)
}

// splitBackslashTail applies spec 8.2 backslash parity: a trailing run of n
// backslashes emits n/2 literal backslashes, and odd n additionally continues
// the goal. Interior backslashes are untouched.
func splitBackslashTail(seg string) (string, bool) {
	n := 0
	for n < len(seg) && seg[len(seg)-1-n] == '\\' {
		n++
	}
	if n == 0 {
		return seg, false
	}
	return seg[:len(seg)-n] + strings.Repeat(`\`, n/2), n%2 == 1
}

// joinedLen is the byte length of the goal after appending seg to parts many
// buffered segments whose join currently measures joined bytes.
func joinedLen(joined, parts int, seg string) int {
	if parts == 0 {
		return len(seg)
	}
	return joined + 1 + len(seg)
}

// fallBack permanently swaps this source for the scanner after MakeRaw failed,
// warns once, and stops resize delivery. Everything it turns off is a no-op for
// the later Close.
//
// Known limitation: if MakeRaw fails on a later window rather than the first,
// any bytes the key filter had already buffered are dropped, because there is
// no way to hand a partially consumed stream to the scanner. That costs at most
// the typeahead sitting in the filter at the moment the descriptor stopped
// being a terminal, which is a strictly better outcome than reading on with
// termios in an unknown state.
func (e *editorSource) fallBack(cause error) lineSource {
	e.fallbackOnce.Do(func() {
		src := e.fallback()
		_, _ = fmt.Fprintf(e.stderr, "golem: line editing unavailable (%s); using basic input\n", causeOr(cause, "terminal setup failed"))
		e.stopResizeDelivery()
		e.binding.fallBack(src)
	})
	return e.binding.fallenSource()
}

// RecordGoal appends an accepted goal. Called by runREPL between reads, on the
// same goroutine as the reader, which is what makes the unsynchronized history
// safe.
func (e *editorSource) RecordGoal(goal string) {
	if s := e.binding.fallenSource(); s != nil {
		s.RecordGoal(goal)
		return
	}
	if e.hist != nil {
		e.hist.Record(goal)
	}
}

func (e *editorSource) IdleDisplay(msg string) { e.binding.idleDisplay(msg) }

// Close is state-aware and idempotent. A completed read has already disabled
// paste and restored termios, so Close must not issue an unmatched second pair;
// it only finishes what is still outstanding.
func (e *editorSource) Close() error {
	e.closeOnce.Do(func() {
		// A read whose Restore failed left its termios saved. Retry exactly once,
		// before anything else, so the user's shell is not left raw.
		if st := e.rawState; st != nil {
			e.rawState = nil
			if err := e.ops.Restore(e.stdinFD, st); err != nil {
				e.closeErr = errors.Join(e.closeErr, &terminalRestoreError{cause: err})
			}
		}
		e.stopResizeDelivery()
		// This source built the fallback, so it owns closing it. Today the
		// scanner's Close is a no-op; leaving it out would make that an
		// invariant of a type this file does not own.
		if s := e.binding.fallenSource(); s != nil {
			if err := s.Close(); err != nil {
				e.closeErr = errors.Join(e.closeErr, err)
			}
		}
		if e.hist != nil {
			if err := e.hist.Close(); err != nil {
				e.closeErr = errors.Join(e.closeErr, &historyCloseError{cause: err})
			}
		}
	})
	return e.closeErr
}
