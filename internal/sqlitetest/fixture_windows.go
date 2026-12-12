//go:build windows

package sqlitetest

import (
	"errors"
	"syscall"
)

// symlinkPrivilegeRefused reports whether Windows refused a symlink because
// the process lacks the privilege to make one (ERROR_PRIVILEGE_NOT_HELD,
// errno 1314): the one refusal Symlink skips (#891).
func symlinkPrivilegeRefused(err error) bool {
	return errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD)
}
