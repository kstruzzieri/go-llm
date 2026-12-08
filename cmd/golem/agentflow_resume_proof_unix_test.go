//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadResumeProof_RejectsSymlinks(t *testing.T) {
	for _, name := range []string{"regular target", "dangling"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			target := filepath.Join(root, "target.json")
			if name == "regular target" {
				if err := os.WriteFile(target, []byte("retained proof"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(root, "proof-pack.json")
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			if _, err := readResumeProof(path); err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Errorf("readResumeProof(%s symlink) = %v, want regular-file refusal", name, err)
			}
		})
	}
}

// A subprocess bounds regressions that block while opening a FIFO.
func TestReadResumeProof_RejectsFIFOWithoutBlocking(t *testing.T) {
	const childEnv = "GOLEM_RESUME_PROOF_FIFO_CHILD"
	const rootEnv = "GOLEM_RESUME_PROOF_FIFO_ROOT"
	if os.Getenv(childEnv) != "1" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestReadResumeProof_RejectsFIFOWithoutBlocking$")
		cmd.Env = append(os.Environ(), childEnv+"=1", rootEnv+"="+t.TempDir())
		output, err := cmd.CombinedOutput()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("readResumeProof(FIFO) blocked, want immediate regular-file refusal")
		}
		if err != nil {
			t.Fatalf("readResumeProof(FIFO) subprocess = %v, want success\n%s", err, output)
		}
		return
	}
	path := filepath.Join(os.Getenv(rootEnv), "proof-pack.json")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readResumeProof(path); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Errorf("readResumeProof(FIFO) = %v, want regular-file refusal", err)
	}
}

// TestReadResumeProofErrnoWords: readResumeProof's Lstat and open failures
// print golem's own path and the OS's errno words, never the root, and keep
// the stdlib error in Error() (#917 M59). The read failure after a successful
// open has a Windows row (TestReadResumeProofLockedRead); the fstat failure
// has no deterministic fixture on a regular file.
func TestReadResumeProofErrnoWords(t *testing.T) {
	for _, tt := range []struct {
		name   string
		setup  func(t *testing.T, path string)
		native func(path string) error // the stdlib call the branch makes
		errno  syscall.Errno           // the fixture's expected errno
		head   string                  // Error()'s prefix before the stdlib error
		words  string                  // the line's golem words before the errno
	}{
		{name: "lstat", setup: func(t *testing.T, path string) {
			if err := os.WriteFile(filepath.Dir(path), []byte("not a folder"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, native: func(path string) error { _, err := os.Lstat(path); return err },
			errno: syscall.ENOTDIR, head: "read existing proof before resume: ",
			words: "golem could not read the existing proof .agent/proof-pack.json"},
		{name: "open", setup: func(t *testing.T, path string) {
			if os.Geteuid() == 0 {
				t.Skip("root opens a mode-000 file")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("retained proof"), 0o000); err != nil {
				t.Fatal(err)
			}
		}, native: func(path string) error { _, err := os.Open(path); return err },
			errno: syscall.EACCES, head: "open existing proof before resume: ",
			words: "golem could not open the existing proof .agent/proof-pack.json"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), hostileMarker)
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, ".agent", "proof-pack.json")
			tt.setup(t, path)
			native := tt.native(path)
			if !errors.Is(native, tt.errno) {
				t.Fatalf("fixture: native error = %v, want %v", native, tt.errno)
			}
			_, err := readResumeProof(path)
			if want := tt.head + native.Error(); err == nil || err.Error() != want {
				t.Fatalf("err = %v\nwant %s", err, want)
			}
			if !errors.Is(err, tt.errno) {
				t.Fatalf("err = %v does not unwrap to %v", err, tt.errno)
			}
			line := resumeLine(err)
			if want := "agentflow resume failed: " + tt.words + " (" + tt.errno.Error() + ")\n"; line != want {
				t.Fatalf("resume line = %q\nwant %q", line, want)
			}
			assertNoHostile(t, line)
		})
	}
}
