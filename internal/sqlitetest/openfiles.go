package sqlitetest

import (
	"os"
	"runtime"
	"testing"
)

// OpenFiles returns the number of files this process has open, counted from
// /dev/fd. A test that compares two counts, to show an opener released a
// handle on a failed open, must not run in parallel: another test's files
// would change the count. On Windows it skips the test.
func OpenFiles(t testing.TB) int {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no /dev/fd to count open files on Windows")
	}
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("count open files: %v", err)
	}
	return len(entries)
}
