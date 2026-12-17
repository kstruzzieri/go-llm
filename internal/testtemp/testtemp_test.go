package testtemp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelocateLeavesOtherTempAlone(t *testing.T) {
	base := t.TempDir()
	prefix := base + string(os.PathSeparator)

	// Give every negative fixture (except missing_sibling_C) a real writable
	// sibling C so removing any path guard would actually relocate and fail.
	outsideParent := t.TempDir()
	outsideT := filepath.Join(outsideParent, "T")
	outsideC := filepath.Join(outsideParent, "C")

	nonTDir := filepath.Join(base, "xx", "yy", "other")
	nonTC := filepath.Join(base, "xx", "yy", "C")

	nestedCustomT := filepath.Join(base, "xx", "zz", "T", "project", "T")
	nestedCustomC := filepath.Join(base, "xx", "zz", "T", "project", "C")

	missingCacheT := filepath.Join(base, "missing", "yy", "T")

	for _, dir := range []string{outsideT, outsideC, nonTDir, nonTC, nestedCustomT, nestedCustomC, missingCacheT} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Symlinked C pointing to a separate directory must be rejected.
	symlinkBase := filepath.Join(base, "sym", "yy")
	symlinkT := filepath.Join(symlinkBase, "T")
	symlinkTarget := t.TempDir()
	if err := os.MkdirAll(symlinkT, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, filepath.Join(symlinkBase, "C")); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		tmpdir   string
		checkDir string
	}{
		{name: "outside_prefix", tmpdir: outsideT, checkDir: outsideC},
		{name: "non_T_basename", tmpdir: nonTDir, checkDir: nonTC},
		{name: "nested_custom_T_with_sibling_C", tmpdir: nestedCustomT, checkDir: nestedCustomC},
		{name: "missing_sibling_C", tmpdir: missingCacheT},
		{name: "symlinked_C", tmpdir: symlinkT, checkDir: symlinkTarget},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TMPDIR", tc.tmpdir)
			cleanup := relocate(tc.tmpdir, prefix)
			if got := os.Getenv("TMPDIR"); got != tc.tmpdir {
				cleanup()
				t.Fatalf("TMPDIR = %q, want %q", got, tc.tmpdir)
			}
			cleanup()
			if tc.checkDir != "" {
				entries, err := os.ReadDir(tc.checkDir)
				if err != nil {
					t.Fatalf("readdir %q: %v", tc.checkDir, err)
				}
				if len(entries) != 0 {
					t.Fatalf("unexpected entries in %q: %v", tc.checkDir, entries)
				}
			}
		})
	}
	if _, err := os.Stat(outsideT); err != nil {
		t.Fatalf("explicit temp dir removed by cleanup: %v", err)
	}
}

func TestRelocateMovesPerUserTempToSiblingCache(t *testing.T) {
	base := t.TempDir()
	prefix := base + string(os.PathSeparator)
	tDir := filepath.Join(base, "xx", "yy", "T")
	cDir := filepath.Join(base, "xx", "yy", "C")
	for _, dir := range []string{tDir, cDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", tDir+string(os.PathSeparator))

	cleanup := relocate(os.Getenv("TMPDIR"), prefix)
	got := os.Getenv("TMPDIR")
	wantPrefix := filepath.Join(cDir, "go-llm-test-")
	if !strings.HasPrefix(got, wantPrefix) {
		cleanup()
		t.Fatalf("TMPDIR = %q, want prefix %q", got, wantPrefix)
	}
	info, err := os.Stat(got)
	if err != nil || !info.IsDir() {
		cleanup()
		t.Fatalf("relocated temp dir %q: info=%v err=%v", got, info, err)
	}

	// A second call after relocation must be a no-op and its cleanup must
	// leave the first allocation intact.
	noop := relocate(os.Getenv("TMPDIR"), prefix)
	if again := os.Getenv("TMPDIR"); again != got {
		noop()
		cleanup()
		t.Fatalf("second relocate changed TMPDIR from %q to %q", got, again)
	}
	noop()
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		cleanup()
		t.Fatalf("second cleanup disturbed original dir %q: info=%v err=%v", got, info, err)
	}

	cleanup()
	if _, err := os.Stat(got); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup left %q behind: err=%v", got, err)
	}
}

func TestRelocateCleanupRefusesReplacedCacheDir(t *testing.T) {
	base := t.TempDir()
	prefix := base + string(os.PathSeparator)
	tDir := filepath.Join(base, "xx", "yy", "T")
	cDir := filepath.Join(base, "xx", "yy", "C")
	for _, dir := range []string{tDir, cDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", tDir)

	cleanup := relocate(os.Getenv("TMPDIR"), prefix)
	got := os.Getenv("TMPDIR")
	subName := filepath.Base(got)

	// Replace C with a symlink pointing to an unrelated directory that
	// happens to hold a subdirectory with the same name.
	movedC := filepath.Join(base, "xx", "yy", "C.orig")
	if err := os.Rename(cDir, movedC); err != nil {
		t.Fatal(err)
	}
	unrelated := t.TempDir()
	victim := filepath.Join(unrelated, subName)
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unrelated, cDir); err != nil {
		t.Fatal(err)
	}

	cleanup()
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("cleanup followed replaced cache symlink and removed %q: %v", victim, err)
	}
}

// TestRelocateCleanupRefusesRecreatedCacheDir: a real directory at the same
// path passes the IsDir check, so only its identity tells it apart.
func TestRelocateCleanupRefusesRecreatedCacheDir(t *testing.T) {
	base := t.TempDir()
	tDir := filepath.Join(base, "xx", "yy", "T")
	cDir := filepath.Join(base, "xx", "yy", "C")
	for _, dir := range []string{tDir, cDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", tDir)

	cleanup := relocate(tDir, base+string(os.PathSeparator))
	victim := os.Getenv("TMPDIR")
	// Rename, not remove: the original keeps its inode, so the new one differs.
	if err := os.Rename(cDir, cDir+".orig"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}

	cleanup()
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("cleanup removed %q from a recreated cache dir: %v", victim, err)
	}
}
