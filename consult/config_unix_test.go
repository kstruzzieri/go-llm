//go:build unix

package consult

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLoadDoesNotBlockOnAFIFO pins the startup-liveness property: a FIFO at the
// config path has no writer, so a blocking open would hang the whole program
// before it prints anything. The deadline is the assertion; an error is the
// only acceptable outcome.
func TestLoadDoesNotBlockOnAFIFO(t *testing.T) {
	path := filepath.Join(realTempDir(t), "consultants.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := Load(path)
		done <- err
	}()
	select {
	case err := <-done:
		// Two independent properties, and a bare "some error" would conflate
		// them: the deadline proves the open did not block, and the message
		// proves the FIFO was refused for what it is rather than incidentally,
		// because a nonblocking read of a writer-less FIFO also yields EOF and
		// would fail the JSON decode on its own.
		if err == nil || !strings.Contains(err.Error(), "must be a regular file") {
			t.Fatalf("a FIFO config must be refused as non-regular, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Load blocked on a FIFO: startup would hang forever")
	}
}

// ownedFileInfo is a FileInfo whose owner is uid, for the trust rules a test
// user cannot set up on disk.
type ownedFileInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (i ownedFileInfo) Name() string       { return "cmd" }
func (i ownedFileInfo) Size() int64        { return 0 }
func (i ownedFileInfo) Mode() fs.FileMode  { return i.mode }
func (i ownedFileInfo) ModTime() time.Time { return time.Time{} }
func (i ownedFileInfo) IsDir() bool        { return i.mode.IsDir() }
func (i ownedFileInfo) Sys() any           { return &syscall.Stat_t{Uid: i.uid} }

// TestCommandTrustNamesTheRule: the Unix trust check's ConfigError names the
// rule that failed, with validatePathTrust's text as before (#917 I6).
func TestCommandTrustNamesTheRule(t *testing.T) {
	other := uint32(os.Geteuid() + 1)
	err := validateCommandPermissions("/x/cmd", ownedFileInfo{mode: 0o700, uid: other})
	ce := (*ConfigError)(nil)
	if !errors.As(err, &ce) || ce.Rule != "command and each folder above it must be owned by root or you" ||
		err.Error() != "path and its parents must be owned by root or the current user" {
		t.Errorf("owner: err = %v, rule %+v", err, ce)
	}
	if _, wraps := err.(interface{ Unwrap() error }); wraps {
		t.Errorf("owner: %T gained an Unwrap", err)
	}
	missing := filepath.Join(realTempDir(t), "missing", "cmd")
	err = validateCommandPermissions(missing, ownedFileInfo{mode: 0o700, uid: uint32(os.Geteuid())})
	pe := (*fs.PathError)(nil)
	if !errors.As(err, &ce) || ce.Rule != "a folder above command could not be checked" || !errors.As(err, &pe) ||
		err.Error() != "path parent: lstat "+filepath.Dir(missing)+": no such file or directory" {
		t.Errorf("missing parent: err = %v, rule %+v", err, ce)
	}
	dir := realTempDir(t)
	realSub := filepath.Join(dir, "real")
	if err := os.MkdirAll(realSub, 0o700); err != nil {
		t.Fatal(err)
	}
	linkParent := filepath.Join(dir, "link")
	if err := os.Symlink(realSub, linkParent); err != nil {
		t.Fatal(err)
	}
	err = validateCommandPermissions(filepath.Join(linkParent, "cmd"), ownedFileInfo{mode: 0o700, uid: uint32(os.Geteuid())})
	if !errors.As(err, &ce) || ce.Rule != "each folder above command must be a real folder, not a link" ||
		err.Error() != "path parents must be non-symlink directories" {
		t.Errorf("symlink parent: err = %v, rule %+v", err, ce)
	}
	if _, wraps := err.(interface{ Unwrap() error }); wraps {
		t.Errorf("symlink parent: %T gained an Unwrap", err)
	}
}
