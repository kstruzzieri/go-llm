//go:build windows

package main

import (
	"errors"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

const destTrustNonblock = 0

// Windows follows the project convention of relying on user-profile ACLs.
func destTrustOwnerModeOK(info os.FileInfo) bool        { return info != nil }
func userConfigOriginOwnerModeOK(info os.FileInfo) bool { return info != nil }
func chmodDestTrustFile(*os.File) error                 { return nil }

func syncDestTrustDirectory(root *os.Root) error {
	path, err := windows.UTF16PtrFromString(root.Name())
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(path, windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), root.Name())
	before, err := root.Stat(".")
	if err != nil {
		return errors.Join(err, f.Close())
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) {
		return errors.Join(errors.New("golem: destination trust sync directory changed"), err, f.Close())
	}
	return errors.Join(windows.FlushFileBuffers(h), f.Close())
}

type destTrustLease struct {
	file       *os.File
	overlapped windows.Overlapped
	once       sync.Once
	err        error
}

func lockDestTrustFile(f *os.File) (*destTrustLease, error) {
	lease := &destTrustLease{file: f}
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 0xffffffff, 0xffffffff, &lease.overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return nil, errDestTrustContention
	}
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (l *destTrustLease) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		l.err = errors.Join(windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 0xffffffff, 0xffffffff, &l.overlapped), l.file.Close())
	})
	return l.err
}
