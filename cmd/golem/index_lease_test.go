package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestIndexWriterLeaseHelper(t *testing.T) {
	if os.Getenv("GO_LLM_INDEX_LEASE_HELPER") != "1" {
		return
	}
	lease, err := acquireIndexWriterLease(os.Args[len(os.Args)-1])
	if errors.Is(err, errIndexWriterLeaseHeld) {
		os.Exit(3)
	}
	if err != nil {
		os.Exit(4)
	}
	if err := lease.Close(); err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}

func runLeaseHelper(t *testing.T, dbPath string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestIndexWriterLeaseHelper$", "--", dbPath)
	cmd.Env = append(os.Environ(), "GO_LLM_INDEX_LEASE_HELPER=1")
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

func TestIndexWriterLease_ContendsAcrossProcessesAndReleases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "k.db")
	lease, err := acquireIndexWriterLease(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := runLeaseHelper(t, dbPath); got != 3 {
		t.Fatalf("contending process exit = %d, want 3", got)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	if got := runLeaseHelper(t, dbPath); got != 0 {
		t.Fatalf("process after release exit = %d, want 0", got)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("double close: %v", err)
	}
}

func TestAcquireSharedFlockIfExists(t *testing.T) {
	t.Run("missing lock file returns nil without creating", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "missing.db.lock")
		lease, err := acquireSharedFlockIfExists(lockPath)
		if err != nil || lease != nil {
			t.Fatalf("acquireSharedFlockIfExists(missing) = (%v, %v), want (nil, nil)", lease, err)
		}
		if _, statErr := os.Lstat(lockPath); !os.IsNotExist(statErr) {
			t.Fatalf("missing lock path created or mutated: %v", statErr)
		}
	})

	t.Run("concurrent shared locks succeed and exclusive contention fails", func(t *testing.T) {
		lockPath := filepath.Join(t.TempDir(), "active.db.lock")
		if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		s1, err := acquireSharedFlockIfExists(lockPath)
		if err != nil || s1 == nil {
			t.Fatalf("first shared lock = (%v, %v), want non-nil lease", s1, err)
		}
		defer func() { _ = s1.Close() }()
		s2, err := acquireSharedFlockIfExists(lockPath)
		if err != nil || s2 == nil {
			t.Fatalf("second shared lock = (%v, %v), want non-nil lease", s2, err)
		}
		if err := s2.Close(); err != nil {
			t.Fatal(err)
		}
		if err := s1.Close(); err != nil {
			t.Fatal(err)
		}

		excl, err := acquireFlockLease(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = excl.Close() }()
		if got, err := acquireSharedFlockIfExists(lockPath); !errors.Is(err, errIndexWriterLeaseHeld) || got != nil {
			t.Fatalf("shared lock under exclusive holder = (%v, %v), want errIndexWriterLeaseHeld", got, err)
		}
	})

	t.Run("unix refuses symlink and loose permissions without chmod", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix mode/symlink semantics")
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(dir, "sym.lock")
		if err := os.Symlink(target, sym); err != nil {
			t.Fatal(err)
		}
		if lease, err := acquireSharedFlockIfExists(sym); err == nil || lease != nil {
			if lease != nil {
				_ = lease.Close()
			}
			t.Fatalf("symlink lock accepted: (%v, %v)", lease, err)
		}

		loose := filepath.Join(dir, "loose.lock")
		if err := os.WriteFile(loose, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(loose, 0o644); err != nil {
			t.Fatal(err)
		}
		if lease, err := acquireSharedFlockIfExists(loose); err == nil || lease != nil {
			if lease != nil {
				_ = lease.Close()
			}
			t.Fatalf("loose-mode lock accepted: (%v, %v)", lease, err)
		}
		info, err := os.Lstat(loose)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("loose lock was chmodded to %04o; peek must be side-effect-free", info.Mode().Perm())
		}
	})
}
