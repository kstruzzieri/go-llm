//go:build unix

package main

import (
	"os"
	"syscall"
)

// checkpointOwnerAndModeOK verifies private permissions (no group/other bits)
// and ownership by the current effective user, mirroring signing.ownerAndModeOK.
func checkpointOwnerAndModeOK(fi os.FileInfo) bool {
	if fi == nil || fi.Mode().Perm()&0o077 != 0 {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Geteuid()
}
