//go:build unix

package consult

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func validateCommandPermissions(path string, info os.FileInfo) error {
	if info.Mode().Perm()&0o022 != 0 {
		return configError("command must not be group- or world-writable", errors.New("command must not be group- or world-writable"))
	}
	if err := validatePathTrust(path, info); err != nil {
		rule := "a folder above command could not be checked"
		switch {
		case errors.Is(err, errPathOwner):
			rule = "command and each folder above it must be owned by root or you"
		case errors.Is(err, errPathWritableDir):
			rule = "each folder above command must not be writable by group or others without the sticky bit"
		case errors.Is(err, errPathParentNotDir):
			rule = "each folder above command must be a real folder, not a link"
		}
		return configError(rule, err)
	}
	return nil
}

// validatePathTrust's refusals, one value each so validateCommandPermissions
// can name the rule that failed; their text is as before.
var (
	errPathOwner        = errors.New("path and its parents must be owned by root or the current user")
	errPathWritableDir  = errors.New("path directories must not be group- or world-writable without the sticky bit")
	errPathParentNotDir = errors.New("path parents must be non-symlink directories")
)

// Both executable paths and temp parents must resist replacement by other
// users. Sticky shared directories protect entries only when their owner and
// each child along the path are trusted too.
func validatePathTrust(path string, info os.FileInfo) error {
	for {
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (stat.Uid != 0 && uint64(stat.Uid) != uint64(os.Geteuid())) {
			return errPathOwner
		}
		if info.IsDir() && info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return errPathWritableDir
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
		var err error
		info, err = os.Lstat(path)
		if err != nil {
			return fmt.Errorf("path parent: %w", err)
		}
		if !info.IsDir() {
			return errPathParentNotDir
		}
	}
}
