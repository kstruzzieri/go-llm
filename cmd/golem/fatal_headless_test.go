package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runFinished drives the real final line: runCLI in this process, then
// finishCLI on the same stderr, as main does. It reads no real config or data
// directory.
func runFinished(t *testing.T, args ...string) (exit int, stderr string) {
	t.Helper()
	exit, _, stderr = runFinishedEnv(t, nil, args...)
	return exit, stderr
}

// runFinishedEnv is runFinished with env set over its temporary home, and
// stdout returned too.
func runFinishedEnv(t *testing.T, env map[string]string, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": home + "/config", "XDG_DATA_HOME": home + "/data"} {
		t.Setenv(k, v)
	}
	for k, v := range env {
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
	return exit, readRunTestFile(t, out), readRunTestFile(t, errOut)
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
			exit, stderr := runFinished(t, args...)
			part := fatalFrom(t, stderr, tc.summary)
			if exit != 1 || !strings.HasSuffix(part, "\n") {
				t.Errorf("exit = %d, want 1 with a newline-ended line:\n%q", exit, part)
			}
			if !strings.Contains(flat(part), ", then restart golem (see docs/golem.md, Capability checks)") || strings.Contains(part, "then run again") {
				t.Errorf("fatal text does not say then restart golem:\n%s", part)
			}
		})
	}
}

// TestDataFactsSayRunGolemAgain: golem's data and config folder facts print
// in the REPL, in -p's preflight before golem knows its mode, at -p's final
// line and in subcommands alike, so their repair says "then run golem again"
// (#917 B6), after one "golem: " at main.
func TestDataFactsSayRunGolemAgain(t *testing.T) {
	const noConfig = "the config folder could not be found (HOME is relative); set HOME or XDG_CONFIG_HOME to an absolute path, then run golem again"
	zeros64 := strings.Repeat("0", 64)
	untrusted := "project context untrusted: expected sha256:" + zeros64 + "; actual unavailable: " + noConfig
	t.Run("-p preflight and final line", func(t *testing.T) {
		args := []string{"-root", t.TempDir(), "-no-probe", "-no-rag", "-no-session", "-no-memory",
			"-trust-project-context", "sha256:" + zeros64, "-p", "say done"}
		exit, stdout, stderr := runFinishedEnv(t, map[string]string{"HOME": "relative", "XDG_CONFIG_HOME": ""}, args...)
		want := "project context unavailable: " + noConfig + "\n" + untrusted + "\n\ngolem: " + untrusted + "\n"
		if exit != 1 || stdout != "" || stderr != want {
			t.Errorf("exit %d stdout %q stderr\n%q\nwant exit 1, no stdout, stderr\n%q", exit, stdout, stderr, want)
		}
	})
	t.Run("golem index line", func(t *testing.T) {
		root := canonicalDir(t, t.TempDir())
		data := filepath.Join(root, "data")
		configPath, _ := subcommandHarness(t, "local")
		exit, stdout, stderr := runFinishedEnv(t, map[string]string{"XDG_DATA_HOME": data}, "index", "-config", configPath, "-root", root)
		dbPath, _, err := indexDBPath(testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		// dataPathFact bounds a long temporary path to its file name (#917 I5).
		want := "golem index: setup failed: " + dataPathFact(dbPath) +
			" resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again\n"
		if exit != 1 || !strings.HasPrefix(stderr, "── model servers ") || strings.Contains(stderr, "restart") || stdout != want {
			t.Errorf("exit %d stdout %q stderr %q, want exit 1 and one index line", exit, stdout, stderr)
		}
	})
}
