package sqlitetest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// symlinkHelperEnv makes TestSymlinkRefusalFailsOnUnix, run again as a
// child process, make a symlink the OS refuses.
const symlinkHelperEnv = "GO_LLM_SQLITETEST_SYMLINK_HELPER"

// TestSymlinkRefusalFailsOnUnix pins Symlink's rule (#891, spec §12): a
// refused symlink fails the test on Unix, where every case a symlink can
// reproduce runs, and skips it only on Windows. The child makes a link in a
// folder that does not exist. Named mutation: skip on every OS (the child
// skips).
func TestSymlinkRefusalFailsOnUnix(t *testing.T) {
	if os.Getenv(symlinkHelperEnv) != "" {
		Symlink(t, "target", filepath.Join(t.TempDir(), "missing", "link"))
		t.Fatal("Symlink returned after a refusal")
	}
	out, err := runSelf(t, t.Name(), nil, symlinkHelperEnv+"=1")
	if runtime.GOOS == "windows" {
		wantOutcome(t, out, err, t.Name(), "SKIP", "symlinks unavailable")
		return
	}
	wantOutcome(t, out, err, t.Name(), "FAIL", "fixture: symlink ")
}
