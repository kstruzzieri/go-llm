//go:build linux

package main

import (
	"strings"
	"testing"
	"time"
)

// An asking startup on a terminal: the manifest's own blank line stays the
// only one before the question, and the answer is followed by exactly one
// blank line before the next block.
func TestStartupAskingPromptNoDoubleBlank(t *testing.T) {
	t.Setenv("TERM", "xterm")
	t.Setenv("NO_COLOR", "1")
	spacingEnv(t)
	configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
	writeTrustDocument(t, root, "guidance")
	p := openPTY(t)
	seen := drainMaster(p)
	done := make(chan error, 1)
	go func() { done <- run(remoteDeniedArgs(configPath, root), p.slave, p.slave, p.slave) }()

	const question = "Send data to opencode (remote) during this session? [y/N] "
	deadline := time.Now().Add(20 * time.Second)
	wait := func(what string, cond func() bool) {
		t.Helper()
		for !cond() {
			select {
			case err := <-done:
				t.Fatalf("golem exited before %s: %v\nterminal: %q", what, err, seen.String())
			default:
			}
			if time.Now().After(deadline) {
				p.close()
				t.Fatalf("timed out waiting for %s\nterminal: %q", what, seen.String())
			}
			time.Sleep(time.Millisecond)
		}
	}
	norm := func() string { return strings.ReplaceAll(seen.String(), "\r\n", "\n") }
	wait("the consent question", func() bool { return strings.Contains(norm(), question) })
	writeMaster(t, p, "y\r")
	// #857: the batch is empty here, so the next block is the golem section.
	wait("the golem section after the answer", func() bool { return strings.Contains(norm(), "── golem") })
	// Input goes only to a prompt the terminal has shown: one written earlier
	// can reach the REPL and end it before the reader sees the prompt.
	wait("the prompt", func() bool { return strings.Contains(norm(), promptText) })
	writeMaster(t, p, "/exit\r")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		p.close()
		t.Fatal("golem did not exit")
	}

	out := norm()
	q := strings.Index(out, question)
	if got := out[q-2 : q]; got != "\n\n" || out[q-3] == '\n' {
		t.Errorf("bytes before the question = %q after %q, want the manifest's one blank line", got, out[q-3:q-2])
	}
	w := strings.Index(out, "── golem")
	after := out[q+len(question) : w]
	if strings.Count(after, "\n") != 2 || !strings.HasSuffix(after, "\n\n") {
		t.Errorf("between the answer and the next block = %q, want the echoed newline then exactly one blank line", after)
	}
}
