package sqlitetest

import (
	"os"
	"runtime"
	"testing"
)

// OpenFiles returns the number of files this process has open, counted from
// /dev/fd, and whether counting is available: ok is false on Windows, where
// the caller keeps its other assertions and skips only the count comparison. A
// test that compares two counts, to show an opener released a handle on a
// failed open, must not run in parallel: another test's files would change the
// count.
func OpenFiles(t testing.TB) (n int, ok bool) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return 0, false
	}
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("count open files: %v", err)
	}
	return len(entries), true
}
