package sqlitetest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// symlinkHelperEnv makes TestSymlinkRefusalFails, run again as a child
// process, make a symlink the OS refuses.
const symlinkHelperEnv = "GO_LLM_SQLITETEST_SYMLINK_HELPER"

// TestSymlinkRefusalFails pins Symlink's rule (#891, spec §12): a refused
// symlink fails the test on every OS. The child makes a link in a folder
// that does not exist. Only on Windows may the child skip instead, and only
// when its own reason carries ERROR_PRIVILEGE_NOT_HELD's errno, 1314: a
// process without the privilege can be refused for that first.
// Named mutations: skip on every OS (the Unix child skips); skip on every
// Windows error (the Windows child skips with the missing folder's errno,
// not 1314).
func TestSymlinkRefusalFails(t *testing.T) {
	if os.Getenv(symlinkHelperEnv) != "" {
		Symlink(t, "target", filepath.Join(t.TempDir(), "missing", "link"))
		t.Fatal("Symlink returned after a refusal")
	}
	out, err := runSelf(t, t.Name(), nil, symlinkHelperEnv+"=1")
	if o, jerr := JudgeRun([]byte(out), err, t.Name()); runtime.GOOS == "windows" && jerr == nil && o.Verdict == "SKIP" {
		wantOutcome(t, out, err, t.Name(), "SKIP", "symlinks unavailable: ", "(errno 1314)")
		return
	}
	wantOutcome(t, out, err, t.Name(), "FAIL", "fixture: symlink ")
}
