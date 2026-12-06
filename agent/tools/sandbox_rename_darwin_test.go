//go:build darwin

package tools

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// TestDarwinHoldOpenRefusedDuplicate checks that a hold whose descriptor
// duplicate is refused warns for the item and never closes a descriptor it
// does not own, whatever number the refused call returned.
func TestDarwinHoldOpenRefusedDuplicate(t *testing.T) {
	root := canonGitTempDir(t)
	entry := filepath.Join(root, "sub", ".git")
	if err := os.Mkdir(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := entryIDOf(t, entry)
	pin, err := pinWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	view := newFDOpsView(root)
	pathDup, pathClose := view.fd.dup, view.fd.closeFD
	dups := 0
	view.fd.dup = func(fd int) (int, error) {
		if dups++; dups == 1 {
			return pathDup(fd) // the pin's duplicate
		}
		return 0, unix.EMFILE
	}
	foreign := 0
	view.fd.closeFD = func(fd int) error {
		if fd == 0 { // never close the test's standard input
			foreign++
			return nil
		}
		return pathClose(fd)
	}
	after := sandboxGitLayout{root: root, pin: pin, view: view, screen: testScreen()}
	var notes []string
	reportGitHolds(context.Background(), after, []heldItem{{Path: entry, ID: id, Kind: heldDotGitFile}}, "r",
		func(line string, _ bool) { notes = append(notes, line) })
	want := "WARNING: could not set aside new git metadata at sub/.git (open the folder holding it: " + unix.EMFILE.Error() +
		"); do not run git in that directory until you have checked it"
	if !slices.Equal(notes, []string{want}) {
		t.Errorf("notes %q, want %q", notes, want)
	}
	if foreign != 0 {
		t.Errorf("closed descriptor 0, which the hold does not own, %d times", foreign)
	}
	if got := entryIDOf(t, entry); got != id {
		t.Errorf("entry is %v, want %v", got, id)
	}
}
