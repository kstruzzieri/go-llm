//go:build darwin || linux

package tools

// The post-run git check (#802) both sandbox backends share (#885): the
// workspace pin and its rebound check, the lock its checks and before-walks
// take, the independent time budget, the capped notes and the wrapper that
// runs the check when a background job exits.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// postRunChecker is the post-run check's state, embedded by value in each
// sandbox backend.
type postRunChecker struct {
	// held serializes the post-run checks (holdNewGit) and the before-walks
	// (lockHeld, unlockHeld). Two checks at once could each open up one locked
	// directory, and the second would record the first's temporary mode as
	// the one to put back. It is a one-slot channel, made on first use
	// (heldOnce), so a start waiting behind a check can give up when its
	// admission context ends.
	held          chan struct{}
	heldOnce      sync.Once
	heldContended func() // test observer called when the lock is already occupied
}

// lockHeld takes the post-run check's lock, or returns ctx's error if ctx
// ends first.
func (c *postRunChecker) lockHeld(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.heldOnce.Do(func() { c.held = make(chan struct{}, 1) })
	select {
	case c.held <- struct{}{}:
		return nil
	default:
		if c.heldContended != nil {
			c.heldContended()
		}
	}
	select {
	case c.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unlockHeld releases the lock lockHeld took.
func (c *postRunChecker) unlockHeld() { <-c.held }

// pinWorkspace opens the approved workspace without following a final link.
func pinWorkspace(root string) (*os.File, error) {
	fd, err := unix.Open(root, workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), root), nil
}

// sameWorkspaceRoot reports whether the approved path still resolves to its pin.
func sameWorkspaceRoot(l sandboxGitLayout) bool {
	var pinned, now unix.Stat_t
	return l.pin != nil && unix.Fstat(int(l.pin.Fd()), &pinned) == nil && unix.Lstat(l.root, &now) == nil &&
		pinned.Dev == now.Dev && pinned.Ino == now.Ino
}

// workspaceRebound reports a changed workspace path using the command's screen.
func workspaceRebound(l sandboxGitLayout, screen *outputScreen) string {
	if sameWorkspaceRoot(l) {
		return ""
	}
	name, ok := screenedName(screen, l.root)
	if !ok {
		return "WARNING: skipped the post-run git check at " + withheldPath
	}
	return "WARNING: the workspace was moved or replaced during the run; the post-run git check was skipped (" + name + ")"
}

// closePin releases l's pinned root, if any.
func closePin(l sandboxGitLayout) {
	if l.pin != nil {
		_ = l.pin.Close()
	}
}

// holdNewGit is the post-run check (#802): it walks the workspace again,
// sets aside the git machinery that is new since before (prepare's walk) and
// returns the notes, warnings included, capped (heldNotes). One backend's
// checks, and its before-walks, run one at a time (held). When the
// workspace path no longer names the directory prepare pinned, before the
// after-walk or after it, the check holds nothing and says so: the baseline
// is another directory's. The hold reaches the workspace through the pin.
// Every path a note shows passes through screen, the command's credential
// screen, first (screenedName): one it flags, or cannot screen, is withheld.
func (c *postRunChecker) holdNewGit(before sandboxGitLayout, screen *outputScreen) []string {
	// Cleanup still runs when the command itself was canceled. The separate
	// budget includes waiting behind checks and examining the new workspace.
	ctx, cancel := context.WithTimeout(context.Background(), heldCleanupTimeout)
	defer cancel()
	return c.holdNewGitContext(ctx, before, screen)
}

const heldCleanupTimeout = 30 * time.Second
const incompleteGitCheck = "WARNING: the post-run git check was incomplete (time budget ended); check the workspace before using git"

// stoppedGitCheck is the workspace warning for a hold that stopped early
// (reportGitHolds): it covers every hold the pass did not attempt. It takes
// the first slot, which a later end of the budget then leaves alone.
const stoppedGitCheck = "WARNING: the post-run git check stopped early (a temporary permission check failed); check the workspace before using git"

func (c *postRunChecker) holdNewGitContext(ctx context.Context, before sandboxGitLayout, screen *outputScreen) []string {
	if err := c.lockHeld(ctx); err != nil {
		return []string{incompleteGitCheck}
	}
	defer c.unlockHeld()
	if w := workspaceRebound(before, screen); w != "" {
		return []string{w}
	}
	runID := newHeldRunID()
	after := inspectSandboxWorkspaceAfterPinned(ctx, before.baseline.view, before.pin, screen)
	if w := workspaceRebound(before, screen); w != "" {
		var notes heldNotes
		notes.add(w, false)
		for _, msg := range after.warnings {
			notes.add(msg, false)
		}
		return notes.lines(runID)
	}
	after.pin = before.pin
	var notes heldNotes
	items := compareGitMachinery(ctx, before, after, func(p, why string) {
		rel, _ := filepath.Rel(after.root, p)
		name, ok := screenedName(screen, rel)
		if !ok {
			notes.add("WARNING: could not check for new git metadata at "+withheldPath, false)
			return
		}
		notes.add("WARNING: could not compare "+name+" with its state before the run ("+why+
			"); do not run git there until you have checked it", false)
	})
	if reportGitHolds(ctx, after, items, runID, notes.add) {
		notes.first = stoppedGitCheck
	}
	if ctx.Err() != nil && notes.first == "" {
		notes.first = incompleteGitCheck
	}
	return notes.lines(runID)
}

// heldNotesMax is the most note lines one post-run check reports; the
// command decides how many items it plants.
const heldNotesMax = 50

// heldNotes retains a bounded sample for each priority and counts every detail.
type heldNotes struct {
	first                            string // workspace-wide warning, shown even if the detail samples are full
	warnings, details                []heldNoteSample
	total, warningCount, renameCount int
}

type heldNoteSample struct {
	line    string
	renamed bool
}

// add counts the note even when its priority already has a full sample.
func (n *heldNotes) add(line string, renamed bool) {
	n.total++
	if renamed {
		n.renameCount++
	}
	sample := &n.details
	if strings.HasPrefix(line, "WARNING:") {
		n.warningCount++
		sample = &n.warnings
	}
	if len(*sample) < heldNotesMax {
		*sample = append(*sample, heldNoteSample{line: line, renamed: renamed})
	}
}

// lines reserves the final line for counts on overflow.
func (n *heldNotes) lines(runID string) []string {
	total, warnings := n.total, n.warningCount
	var out []string
	if n.first != "" {
		out = append(out, n.first)
		total++
		warnings++
	}
	keep := heldNotesMax
	if total > keep {
		keep--
	}
	renames := n.renameCount
	for _, sample := range [][]heldNoteSample{n.warnings, n.details} {
		for _, note := range sample {
			if len(out) == keep {
				break
			}
			out = append(out, note.line)
			if note.renamed {
				renames--
			}
		}
	}
	if total <= keep {
		return out
	}
	summary := fmt.Sprintf("… and %d more notes (%d reporting renames, %d with warnings, run %s)", total-keep, renames, max(0, warnings-keep), runID)
	if renames > 0 {
		summary += "; look for *.golem-held-" + runID + "* to find renamed entries"
	}
	return append(out, summary)
}

// newHeldRunID is a fresh run id for held names: eight random hex digits.
func newHeldRunID() string {
	var id [4]byte
	_, _ = rand.Read(id[:]) // crypto/rand.Read never fails
	return hex.EncodeToString(id[:])
}

// heldGitProcess runs the post-run check once the background process's Wait
// returns. PID and Kill delegate unchanged, and the check never changes what
// Wait returns; its notes are the cleanupNote the manager reads at reap. The
// inner process (on Linux a *unixProcess) reports no note of its own.
type heldGitProcess struct {
	backgroundProcess
	check   func() []string
	checked sync.Once
	note    string // set by the first Wait; read only after Wait returns
}

// Wait waits for the process, then runs the check, only on the first call,
// so a second Wait keeps the first check's notes.
func (p *heldGitProcess) Wait() (int, bool, error) {
	code, managerKilled, err := p.backgroundProcess.Wait()
	p.checked.Do(func() {
		p.note = strings.Join(p.check(), "\n")
		p.check = nil // drops the before-walk's snapshot, which the job no longer needs
	})
	return code, managerKilled, err
}

// cleanupNote implements cleanupReporter: the check's notes, one per line,
// or "".
func (p *heldGitProcess) cleanupNote() string { return p.note }
