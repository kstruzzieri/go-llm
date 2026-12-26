//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

var errIndexWriterLeaseHeld = errors.New("golem: workspace index writer lease is held")

// flockLease is an exclusive OS-level file lock. The kernel releases it when
// the owning process exits, so a crash never leaves the path stuck locked.
type flockLease struct {
	file *os.File
	once sync.Once
	err  error
}

func acquireIndexWriterLease(dbPath string) (*flockLease, error) {
	path := writerLeasePath(dbPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("golem: create index lease directory: %w", err)
	}
	return acquireFlockLease(path)
}

// acquireFlockLease takes an exclusive non-blocking lock on path, creating the
// file if needed. Contention is reported as errIndexWriterLeaseHeld. The lock
// file deliberately persists after Close: unlinking a path another process may
// already hold open would let two owners lock different inodes at once.
func acquireFlockLease(path string) (*flockLease, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("golem: open lease %s: %w", path, err)
	}
	if err := f.Chmod(0o600); err != nil {
		closeErr := f.Close()
		return nil, errors.Join(fmt.Errorf("golem: chmod lease %s: %w", path, err), wrapLeaseCloseError(closeErr))
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		closeErr := wrapLeaseCloseError(f.Close())
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(errIndexWriterLeaseHeld, closeErr)
		}
		return nil, errors.Join(fmt.Errorf("golem: lock lease %s: %w", path, err), closeErr)
	}
	return &flockLease{file: f}, nil
}

// acquireSharedFlockIfExists takes a non-blocking shared lock on an existing
// lock file without creating or chmodding it. A missing file returns (nil, nil);
// active exclusive contention returns errIndexWriterLeaseHeld; symlinks,
// non-regular files, and insecure permissions or ownership are refused.
func acquireSharedFlockIfExists(path string) (*flockLease, error) {
	linfo, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("golem: stat lease %s: %w", path, err)
	}
	if !linfo.Mode().IsRegular() || !checkpointOwnerAndModeOK(linfo) {
		return nil, fmt.Errorf("golem: unsafe lease %s", path)
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("golem: open lease %s: %w", path, err)
	}
	finfo, err := f.Stat()
	if err != nil {
		closeErr := wrapLeaseCloseError(f.Close())
		return nil, errors.Join(fmt.Errorf("golem: stat open lease %s: %w", path, err), closeErr)
	}
	if !os.SameFile(linfo, finfo) || !finfo.Mode().IsRegular() || !checkpointOwnerAndModeOK(finfo) {
		closeErr := wrapLeaseCloseError(f.Close())
		return nil, errors.Join(fmt.Errorf("golem: unsafe lease %s", path), closeErr)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		closeErr := wrapLeaseCloseError(f.Close())
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(errIndexWriterLeaseHeld, closeErr)
		}
		return nil, errors.Join(fmt.Errorf("golem: lock lease %s: %w", path, err), closeErr)
	}
	return &flockLease{file: f}, nil
}

func wrapLeaseCloseError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("golem: close index writer lease after acquire failure: %w", err)
}

func (l *flockLease) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		if err := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN); err != nil {
			l.err = fmt.Errorf("golem: unlock index writer lease: %w", err)
		}
		if err := l.file.Close(); err != nil {
			l.err = errors.Join(l.err, fmt.Errorf("golem: close index writer lease: %w", err))
		}
	})
	return l.err
}
