// Package testtemp gives a test binary its own temp folder on macOS.
package testtemp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Use moves TMPDIR out of macOS's per-user temp folder and returns a cleanup
// to call after m.Run. Every app shares that folder and it can hold tens of
// thousands of entries; opening a workspace lists each parent folder, so
// fixtures there run several times slower, and a fresh folder inside it does
// not help. The per-user cache folder beside it is as private and stays
// small. /tmp will not do: it is the Seatbelt sandbox's own temp base. Any
// other TMPDIR, and every other platform, is left alone.
//
// macOS deletes old files from the temp folder but not from the cache folder,
// so the go-llm-test-* folder of a killed test binary stays until removed by
// hand.
func Use() (cleanup func()) {
	if runtime.GOOS != "darwin" {
		return func() {}
	}
	return relocate(os.TempDir(), "/var/folders/")
}

func relocate(shared, prefix string) (cleanup func()) {
	clean := filepath.Clean(shared)
	if !strings.HasPrefix(clean, prefix) {
		return func() {}
	}
	// macOS per-user temp directories have the exact layout
	// /var/folders/<bucket>/<user>/T. Any deeper path (such as a custom
	// subdir named T) is left alone.
	parts := strings.Split(strings.TrimPrefix(clean, prefix), string(os.PathSeparator))
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] != "T" {
		return func() {}
	}
	cacheDir := filepath.Join(filepath.Dir(clean), "C")
	cacheInfo, err := os.Lstat(cacheDir)
	if err != nil || !cacheInfo.IsDir() {
		return func() {} // missing or symlinked cache dir: fall back safely
	}
	root, err := os.MkdirTemp(cacheDir, "go-llm-test-*")
	if err != nil {
		return func() {} // slower, still correct
	}
	if err := os.Setenv("TMPDIR", root); err != nil {
		_ = os.RemoveAll(root)
		panic(err)
	}
	return func() {
		curCache, err := os.Lstat(cacheDir)
		if err != nil || !curCache.IsDir() || !os.SameFile(cacheInfo, curCache) {
			return
		}
		curRoot, err := os.Lstat(root)
		if err != nil || !curRoot.IsDir() {
			return
		}
		_ = os.RemoveAll(root)
	}
}
