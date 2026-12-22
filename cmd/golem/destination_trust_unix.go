//go:build unix

package main

import (
	"errors"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const destTrustNonblock = syscall.O_NONBLOCK

func destTrustOwnerModeOK(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0o077 == 0
}

// userConfigOriginOwnerModeOK verifies a user-owned models.json (or its parent
// directory) is owned by the current effective user and is not group- or
// world-writable. Ordinary 0644/0755 user config files remain eligible while
// group/world-writable or foreign-owned paths fail closed.
func userConfigOriginOwnerModeOK(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0o022 == 0
}

func chmodDestTrustFile(f *os.File) error { return f.Chmod(0o600) }

func syncDestTrustDirectory(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

type destTrustLease struct {
	file *os.File
	once sync.Once
	err  error
}

func lockDestTrustFile(f *os.File) (*destTrustLease, error) {
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errDestTrustContention
		}
		return nil, err
	}
	return &destTrustLease{file: f}, nil
}

func (l *destTrustLease) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		l.err = errors.Join(unix.Flock(int(l.file.Fd()), unix.LOCK_UN), l.file.Close())
	})
	return l.err
}
