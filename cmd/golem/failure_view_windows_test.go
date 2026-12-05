//go:build windows

package main

import (
	"io/fs"
	"syscall"
	"testing"
)

// TestErrnoCauseWindowsShape: a Windows path error reads its errno words
// only, never its operation or path.
func TestErrnoCauseWindowsShape(t *testing.T) {
	err := &fs.PathError{Op: hostileText, Path: hostileText, Err: syscall.ERROR_FILE_NOT_FOUND}
	want := syscall.ERROR_FILE_NOT_FOUND.Error()
	if got := errnoCause(err); got != want {
		t.Errorf("errnoCause = %q, want %q", got, want)
	}
	if got := describeFailure(err).line("x"); got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
}
