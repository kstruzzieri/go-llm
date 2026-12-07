//go:build !linux

package sqlitetest

import (
	"runtime"
	"testing"
)

// SkipBindMountA2 skips A2's bind-mount test where it cannot run, so a
// focused run names the requirement instead of finding no test (#891, spec
// §12): it needs a Linux user and mount namespace. Under RequireA2Env=1 it
// fails instead.
func SkipBindMountA2(t *testing.T) {
	t.Helper()
	skipA2(t, "A2 needs a Linux user and mount namespace (CLONE_NEWUSER, CLONE_NEWNS) to bind-mount a working directory; this is %s", runtime.GOOS)
}
