//go:build !windows

package tools

import (
	"errors"
	"syscall"
)

// isDirNotEmptyErr reports whether err is a non-empty-directory removal error.
func isDirNotEmptyErr(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY)
}
