//go:build darwin || linux

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"testing/synctest"

	"golang.org/x/sys/unix"
)

// TestPostRunCheckerWaitCancellation checks that a start queued behind a
// post-run check gives up with its own context's error while the lock is
// held, and that the lock is taken again once it is free.
func TestPostRunCheckerWaitCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c postRunChecker
		if err := c.lockHeld(context.Background()); err != nil {
			t.Fatal(err)
		}
		waiting := make(chan struct{})
		c.heldContended = func() { close(waiting) }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.lockHeld(ctx) }()
		<-waiting
		synctest.Wait() // the waiter is now blocked for good, or has returned
		select {
		case err := <-done:
			t.Fatalf("the waiter returned %v before its context ended", err)
		default:
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("queued wait: %v, want %v", err, context.Canceled)
		}
		c.unlockHeld()
		c.heldContended = func() { t.Error("the free lock was contended") }
		if err := c.lockHeld(context.Background()); err != nil {
			t.Fatalf("reacquire: %v", err)
		}
		c.unlockHeld()
	})
}

// fdOpsView is a path view whose descriptor operations a test replaces.
type fdOpsView struct {
	sandboxRootView
	fd gitFDOps
}

// FD is the path view's operations with the test's replacements.
func (v *fdOpsView) FD() *gitFDOps { return &v.fd }

// newFDOpsView is the path view of root, ready for replacements.
func newFDOpsView(root string) *fdOpsView {
	base := newPathRootView(root, filepath.WalkDir)
	return &fdOpsView{sandboxRootView: base, fd: *base.FD()}
}

// TestPostRunExclusiveCollision checks the shared holder's exclusive rename
// through the after-walk's view: a taken first name moves the entry to the
// next suffixed name and leaves the taken one's bytes alone, and a rename the
// file system does not support warns once and leaves the entry where it was,
// with no fallback.
func TestPostRunExclusiveCollision(t *testing.T) {
	const source, kept = "source bytes", "kept bytes"
	setup := func(t *testing.T, taken bool) (root, entry string, id gitEntryID, after sandboxGitLayout) {
		root = canonGitTempDir(t)
		entry = filepath.Join(root, ".git")
		if err := os.WriteFile(entry, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
		if taken {
			if err := os.WriteFile(entry+".golem-held-r", []byte(kept), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pin.Close() })
		after = sandboxGitLayout{root: root, pin: pin, view: newPathRootView(root, filepath.WalkDir), screen: testScreen()}
		return root, entry, entryIDOf(t, entry), after
	}
	hold := func(after sandboxGitLayout, entry string, id gitEntryID) (notes []string, stopped bool) {
		items := []heldItem{{Path: entry, ID: id, Kind: heldDotGitFile}}
		stopped = reportGitHolds(context.Background(), after, items, "r", func(line string, _ bool) { notes = append(notes, line) })
		return notes, stopped
	}
	readIs := func(t *testing.T, p, want string) {
		t.Helper()
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Errorf("%s holds %q (error %v), want %q", filepath.Base(p), b, err, want)
		}
	}

	t.Run("taken first name", func(t *testing.T) {
		_, entry, id, after := setup(t, true)
		notes, stopped := hold(after, entry, id)
		want := []string{"held back new git metadata: .git → .git.golem-held-r-2 (rename it back to restore)"}
		if !slices.Equal(notes, want) || stopped {
			t.Fatalf("notes %q stopped %v, want %q", notes, stopped, want)
		}
		readIs(t, entry+".golem-held-r", kept)
		if got := entryIDOf(t, entry+".golem-held-r-2"); got != id {
			t.Errorf("the -2 name is %v, want the source %v", got, id)
		}
		readIs(t, entry+".golem-held-r-2", source)
		if _, err := os.Lstat(entry); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("source still present: %v", err)
		}
	})

	t.Run("unsupported rename", func(t *testing.T) {
		root, entry, id, after := setup(t, false)
		view, attempts := newFDOpsView(root), 0
		view.fd.rename = func(int, string, int, string) error {
			attempts++
			return unix.ENOTSUP
		}
		after.view = view
		notes, stopped := hold(after, entry, id)
		want := []string{"WARNING: could not set aside new git metadata at .git (" + unix.ENOTSUP.Error() +
			"); do not run git in that directory until you have checked it"}
		if !slices.Equal(notes, want) || stopped {
			t.Fatalf("notes %q stopped %v, want %q", notes, stopped, want)
		}
		if attempts != 1 {
			t.Errorf("rename attempts %d, want 1", attempts)
		}
		if got := entryIDOf(t, entry); got != id {
			t.Errorf("source is %v, want %v", got, id)
		}
		readIs(t, entry, source)
		names, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != 1 || names[0].Name() != ".git" {
			t.Errorf("workspace holds %v, want only .git (no fallback)", names)
		}
	})
}

// heldNote spells holdGitMachinery's note for a rename from one
// root-relative path to another.
func heldNote(from, to string) string {
	return "held back new git metadata: " + from + " → " + to + " (rename it back to restore)"
}

// heldRunIDPattern finds the run id in a hold note's new name.
var heldRunIDPattern = regexp.MustCompile(`\.golem-held-([^ ]*) \(`)

// heldRunID returns the run id note names, failing the test unless it is
// eight lowercase hex digits.
func heldRunID(t *testing.T, note string) string {
	t.Helper()
	m := heldRunIDPattern.FindStringSubmatch(note)
	if m == nil || !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(m[1]) {
		t.Fatalf("no hex run id in %q", note)
	}
	return m[1]
}
