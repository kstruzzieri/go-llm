//go:build unix

package tools

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestMeasureExecutableSwappedToFIFODoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "prog")
	writeExecutable(t, orig, "#!/bin/sh\necho hi\n")
	origInfo, err := os.Stat(orig)
	if err != nil {
		t.Fatal(err)
	}

	fifoPath := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := measureExecutable(t.Context(), fifoPath, origInfo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO measurement succeeded, want failure")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("measureExecutable blocked on FIFO")
	}
}
