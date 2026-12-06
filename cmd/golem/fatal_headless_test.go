package main

import (
	"os"
	"strings"
	"testing"
)

// runFinished drives the real final line: runCLI in this process, then
// finishCLI on the same stderr, as main does. It reads no real config or data
// directory.
func runFinished(t *testing.T, args ...string) (exit int, stderr string) {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": home + "/config", "XDG_DATA_HOME": home + "/data"} {
		t.Setenv(k, v)
	}
	for _, k := range []string{"GO_LLM_BASE_URL", "GO_LLM_CONFIG"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	_, out, errOut := runTestFiles(t)
	var fc fatalContext
	runErr := runCLI(&fc, args, in, out, errOut)
	exit = finishCLI(runErr, fc, errOut)
	return exit, readRunTestFile(t, errOut)
}

// fatalPreflightCases are the two fatal chain checks: the primary preparation
// and the dispatch chain's check.
func fatalPreflightCases(t *testing.T) []struct {
	name, summary string
	cfg           string
	extra         []string
} {
	m := newMock857(t, "agent-model", "dispatch-model")
	return []struct {
		name, summary string
		cfg           string
		extra         []string
	}{
		{"primary", "the agent chain failed its tool-capability check",
			cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", weak857), `"agent":"agent"`), nil},
		{"dispatch", "the dispatch chain failed its tool-capability check",
			cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857)+","+model857("analysis", "dispatch-model", "local", weak857), `"agent":"agent","analysis":"analysis"`),
			[]string{"-dispatch", "-dispatch-role", "analysis"}},
	}
}

// TestFatalPreflightHeadlessSaysRunAgain: a headless run has no session to
// restart, so a fatal chain check's repair says to run again (#917).
func TestFatalPreflightHeadlessSaysRunAgain(t *testing.T) {
	for _, tc := range fatalPreflightCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			args := append(headless857(t, tc.cfg, "-no-cap-probe"), tc.extra...)
			exit, stderr := runFinished(t, args...)
			part := fatalFrom(t, stderr, tc.summary)
			if exit != 2 || !strings.HasSuffix(part, "\n") {
				t.Errorf("exit = %d, want 2 with a newline-ended line:\n%q", exit, part)
			}
			if !strings.Contains(flat(part), ", then run again (see docs/golem.md, Capability checks)") || strings.Contains(part, "then restart golem") {
				t.Errorf("fatal text does not say then run again:\n%s", part)
			}
		})
	}
}

// TestFatalPreflightREPLSaysRestart: the interactive REPL still says restart.
func TestFatalPreflightREPLSaysRestart(t *testing.T) {
	for _, tc := range fatalPreflightCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-config", tc.cfg, "-root", t.TempDir(), "-no-probe", "-no-rag", "-no-project-context", "-no-session", "-no-memory", "-no-cap-probe"}, tc.extra...)
			_, stderr := runFinished(t, args...)
			part := fatalFrom(t, stderr, tc.summary)
			if !strings.Contains(flat(part), ", then restart golem (see docs/golem.md, Capability checks)") || strings.Contains(part, "then run again") {
				t.Errorf("fatal text does not say then restart golem:\n%s", part)
			}
		})
	}
}
