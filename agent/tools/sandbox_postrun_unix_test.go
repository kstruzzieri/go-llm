//go:build darwin || linux

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// TestPostRunCheckerWaitCancellation checks that a start queued behind a
// post-run check gives up with its own context's error while the lock is
// held, and that the lock is taken again once it is free.
func TestPostRunCheckerWaitCancellation(t *testing.T) {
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
}

// renameRefusingView is a path view whose exclusive rename fails with err
// and counts its attempts.
type renameRefusingView struct {
	sandboxRootView
	fd       gitFDOps
	attempts int
}

// FD is the path view's operations with the refusing rename.
func (v *renameRefusingView) FD() *gitFDOps { return &v.fd }

func newRenameRefusingView(root string, err error) *renameRefusingView {
	base := newPathRootView(root, filepath.WalkDir)
	v := &renameRefusingView{sandboxRootView: base, fd: *base.FD()}
	v.fd.rename = func(int, string, int, string) error {
		v.attempts++
		return err
	}
	return v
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
		view := newRenameRefusingView(root, unix.ENOTSUP)
		after.view = view
		notes, stopped := hold(after, entry, id)
		want := []string{"WARNING: could not set aside new git metadata at .git (" + unix.ENOTSUP.Error() +
			"); do not run git in that directory until you have checked it"}
		if !slices.Equal(notes, want) || stopped {
			t.Fatalf("notes %q stopped %v, want %q", notes, stopped, want)
		}
		if view.attempts != 1 {
			t.Errorf("rename attempts %d, want 1", view.attempts)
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
