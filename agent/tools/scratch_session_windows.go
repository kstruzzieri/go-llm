//go:build windows

package tools

import (
	"errors"
	"syscall"
)

// isDirNotEmptyErr reports whether err is a non-empty-directory removal error.
// On Windows os.Root.Remove returns ERROR_DIR_NOT_EMPTY (145), which does not
// match syscall.ENOTEMPTY via errors.Is.
func isDirNotEmptyErr(err error) bool {
	return errors.Is(err, syscall.ERROR_DIR_NOT_EMPTY) || errors.Is(err, syscall.ENOTEMPTY)
}
