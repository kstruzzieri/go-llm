//go:build unix

package main

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// C10-5, C11-3: the transition is best-effort. A stderr that refuses the
// view's writes without a signal (a file opened read-only, so EBADF) changes
// neither the record nor the exit code. The refusing file is put under the
// run's stderr descriptor after setup and taken away by the auto-index hook,
// which beginWork calls right after the view: the turn's own progress also
// writes to stderr, and a refused progress write fails the turn today, so a
// stderr that refused every write could not isolate the view.
func TestViewWriteFailureKeepsResult(t *testing.T) {
	spacingEnv(t)
	configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
	args := append(admissionArgs(configPath, root), "-v", "-output-format", "json", "-allow-destination", "opencode/https://opencode.invalid/zen/go")
	readOnly, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readOnly.Close() }()
	runOnce := func(refuse bool) (exit int, stdout, stderr string) {
		in, out, errf := runTestFiles(t)
		fd := int(errf.Fd())
		saved, err := unix.Dup(fd)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(saved) }()
		hooks := runHooks{startAutoIndex: func() func() {
			if refuse {
				if err := unix.Dup2(saved, fd); err != nil {
					t.Error(err)
				}
			}
			return func() {}
		}}
		if refuse {
			hooks.afterSessionReady = func(*replSession) error { return unix.Dup2(int(readOnly.Fd()), fd) }
		}
		if err := run(args, in, out, errf, hooks); err != nil {
			exit = exitCodeFor(err)
		}
		return exit, runIDField857.ReplaceAllString(readRunTestFile(t, out), `"runId":"<RUN>"`), readRunTestFile(t, errf)
	}
	controlExit, controlOut, controlErr := runOnce(false)
	if !strings.Contains(controlErr, "── details") || controlExit != 0 {
		t.Fatalf("control run: exit %d, no details block:\n%s", controlExit, controlErr)
	}
	testExit, testOut, testErr := runOnce(true)
	if strings.Contains(testErr, "── details") || strings.Contains(testErr, "workspace: ") {
		t.Fatalf("the refusing stderr still received the view:\n%s", testErr)
	}
	if testExit != controlExit || testOut != controlOut {
		t.Errorf("exit %d stdout %q, want exit %d stdout %q", testExit, testOut, controlExit, controlOut)
	}
}
