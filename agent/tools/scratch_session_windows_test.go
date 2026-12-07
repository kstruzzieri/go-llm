//go:build windows

package tools

import (
	"fmt"
	"syscall"
	"testing"
)

func TestIsDirNotEmptyErrWindows(t *testing.T) {
	if !isDirNotEmptyErr(fmt.Errorf("removeat: %w", syscall.ERROR_DIR_NOT_EMPTY)) {
		t.Fatal("ERROR_DIR_NOT_EMPTY must be recognized as non-empty directory error")
	}
	if !isDirNotEmptyErr(syscall.ENOTEMPTY) {
		t.Fatal("ENOTEMPTY must be recognized as non-empty directory error")
	}
	if isDirNotEmptyErr(syscall.ERROR_ACCESS_DENIED) {
		t.Fatal("ERROR_ACCESS_DENIED must not be treated as non-empty directory error")
	}
}
