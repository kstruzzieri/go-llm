//go:build unix

package tools

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// A separate process must query the lock because F_GETLK ignores locks owned
// by the querying process. The child opens only the synthetic test file.
func TestInheritedFDAuditLockObserver(t *testing.T) {
	path := os.Getenv("GO_LLM_FD_LOCK_TEST_PATH")
	if path == "" {
		t.Skip("lock observer entry point")
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: unix.SEEK_SET}
	if err := unix.FcntlFlock(uintptr(fd), unix.F_GETLK, &lock); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("FD-AUDIT-LOCKED:%t\n", lock.Type == unix.F_WRLCK)
}

func TestInheritedFDAuditRefusalPreservesRecordLock(t *testing.T) {
	for _, tc := range []struct {
		name string
		skip func(int) bool
	}{
		{"bwrap", nil},
		{"seatbelt", func(int) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "locked")
			fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fd) }()
			lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: unix.SEEK_SET}
			if err := unix.FcntlFlock(uintptr(fd), unix.F_SETLK, &lock); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			checkLock := func(when string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestInheritedFDAuditLockObserver$")
				cmd.Env = []string{"GO_LLM_FD_LOCK_TEST_PATH=" + path}
				out, err := cmd.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "FD-AUDIT-LOCKED:true") {
					t.Fatalf("record lock %s audit = %q, %v; want the host's write lock", when, out, err)
				}
			}
			checkLock("before")
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(fd)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err = rejectInheritableFDs(tc.name, dir, tc.skip)
			if err == nil || !strings.Contains(err.Error(), "refuses to spawn with inheritable host fd") {
				t.Fatalf("rejectInheritableFDs(%s) = %v, want descriptor refusal", tc.name, err)
			}
			checkLock("after")
			flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if err != nil || flags != 0 {
				t.Fatalf("F_GETFD(%d) after refusal = %d, %v; want unchanged flags", fd, flags, err)
			}
		})
	}
}

func TestInheritedFDAuditPreservesReopenedDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "same-file")
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	replacement, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(replacement) }()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(fd)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The same inode and F_GETFL flags still represent different opens.
	// Exemption is safe only with unconditional child-side exclusion.
	err = rejectInheritableFDs("test", dir, func(int) bool {
		if err := unix.Dup2(replacement, fd); err != nil {
			t.Fatal(err)
		}
		return true
	})
	if err != nil {
		t.Fatalf("audit after reopening the same file = %v, want child-side exclusion", err)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil || flags != 0 {
		t.Fatalf("F_GETFD(%d) after same-file replacement = %d, %v; want unchanged flags", fd, flags, err)
	}
}
