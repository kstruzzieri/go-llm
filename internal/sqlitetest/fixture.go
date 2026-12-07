package sqlitetest

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// Symlink makes name a symbolic link to target for a fixture (#891). A
// refusal fails t: spec §12 runs every case a symlink can reproduce on every
// Unix, so a refused symlink is a broken fixture, never a skip. The one
// exception is Windows refusing for lack of the privilege to make a symlink
// (ERROR_PRIVILEGE_NOT_HELD): that skips t, with the OS's errno in the
// reason. Any other Windows error, a missing folder included, fails t.
func Symlink(t testing.TB, target, name string) {
	t.Helper()
	err := os.Symlink(target, name)
	if err == nil {
		return
	}
	if symlinkPrivilegeRefused(err) {
		var errno syscall.Errno
		_ = errors.As(err, &errno)
		t.Skipf("symlinks unavailable: this process lacks the privilege to make one (errno %d): %v", uintptr(errno), err)
	}
	t.Fatalf("fixture: symlink %s -> %s: %v", name, target, err)
}

// Tree is everything below dir, symlinks not followed: each entry's path,
// slash-separated and relative to dir, with its kind, "dir", "file" or
// "symlink" ("other" for anything else).
func Tree(t testing.TB, dir string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		kind := "other"
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			kind = "symlink"
		case d.IsDir():
			kind = "dir"
		case d.Type().IsRegular():
			kind = "file"
		}
		tree[filepath.ToSlash(rel)] = kind
		return nil
	})
	if err != nil {
		t.Fatalf("read the tree below %s: %v", dir, err)
	}
	return tree
}

// AssertTree fails t unless dir holds exactly want (Tree): every entry, at
// every depth, with its kind.
func AssertTree(t testing.TB, dir string, want map[string]string) {
	t.Helper()
	if got := Tree(t, dir); !maps.Equal(got, want) {
		t.Errorf("%s holds %v, want exactly %v", dir, sorted(got), sorted(want))
	}
}

func sorted(m map[string]string) []string {
	var s []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		s = append(s, k+" ("+m[k]+")")
	}
	return s
}
