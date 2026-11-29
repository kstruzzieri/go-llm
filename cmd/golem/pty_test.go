//go:build linux || darwin

package main

import (
	"os"
	"testing"
)

// PTY helpers shared by the Linux and Darwin real-terminal tests; openPTY is
// per platform.

// ptyPair is a master/slave PTY pair. The slave stands in for the process's
// real stdin and stdout, so the editor's descriptors are genuine terminals.
type ptyPair struct {
	master *os.File
	slave  *os.File
}

// close is idempotent: subtests close early to unblock a hung read, and the
// cleanup runs again at test end.
func (p *ptyPair) close() {
	_ = p.master.Close()
	_ = p.slave.Close()
}

// drainMaster consumes everything the editor writes to the terminal and makes
// it available to the test. Without a reader the PTY buffer fills and the
// editor blocks on its own prompt repaint, so this is required for progress,
// not just for assertions.
func drainMaster(p *ptyPair) *lockedBuffer {
	seen := &lockedBuffer{}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := p.master.Read(buf)
			if n > 0 {
				_, _ = seen.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	return seen
}

// replArgs runs the REPL with nothing outside the test's control.
func replArgs(configPath, root string) []string {
	return []string{"-config", configPath, "-root", root,
		"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag", "-no-project-context",
		"-no-git-context", "-no-auto-index", "-no-session"}
}

func writeMaster(t *testing.T, p *ptyPair, s string) {
	t.Helper()
	if _, err := p.master.WriteString(s); err != nil {
		t.Fatalf("write %q to the pty master: %v", s, err)
	}
}
