package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/mcpclient"
)

// These cover the MCP startup notices (#857 PR 3, rows C13-C15).

// mcpRun runs golem in process with the lifecycle config and extra args, and
// returns stdout, stderr and the error.
func mcpRun(t *testing.T, config, root string, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	in, out, diag := runTestFiles(t)
	args := append([]string{"-config", config, "-root", root, "-no-probe", "-no-cap-probe", "-no-git-context", "-no-project-context",
		"-no-rag", "-no-memory", "-no-session", "-no-auto-index"}, extra...)
	err = run(args, in, out, diag)
	return readRunTestFile(t, out), readRunTestFile(t, diag), err
}

// mcpUntrustedRecord is the frozen -p JSON record for a refused MCP alias.
const mcpUntrustedRecord = "{\"schema\":\"golem.result.v1\",\"status\":\"error\",\"answer\":null,\"stopReason\":null,\"model\":null,\"error\":{\"code\":\"mcp_untrusted\",\"message\":\"golem: MCP catalog admission failed\"},\"grounding\":null}\n"

// C13: a first pin is one neutral immediate line, also when a later step
// fails.
func TestMCPFirstPinNeutral(t *testing.T) {
	want := "mcp: pinned fs on first contact (" + mcpDigestA + "); tools: mcp__fs__read. Use alias= values for stable pins.\n"
	for _, later := range []bool{false, true} {
		config, root := writeRunLifecycleConfig(t)
		f := newTrustHTTPFixture(t)
		extra := []string{"-mcp-http", "fs=" + f.url}
		if later {
			extra = append(extra, "-base-url", "http://127.0.0.1:1")
		}
		_, stderr, err := mcpRun(t, config, root, extra...)
		if (err != nil) != later {
			t.Fatalf("later=%v: run = %v\n%s", later, err, stderr)
		}
		if strings.Count(stderr, want) != 1 || strings.Contains(stderr, "warning: mcp") || strings.Contains(stderr, "first pin") {
			t.Errorf("later=%v: want %q once and no warning:\n%s", later, want, stderr)
		}
	}
}

// Every untrusted MCP field is cleaned where the line or entry is built.
func TestMCPRendererCleansFields(t *testing.T) {
	const hostile = "a\x1b]0;owned\x07\nb"
	texts := []string{
		mcpFirstPinLine(&mcpclient.FirstPinNotice{Alias: hostile, Digest: "sha256:" + hostile, Tools: []string{hostile, "ok"}}),
		mcpFirstPinLine(&mcpclient.FirstPinNotice{Alias: "fs", Digest: mcpDigestA}),
		mcpTruncationDetail(&mcpclient.TruncationNotice{Alias: hostile, Tool: hostile, Bytes: 7}),
	}
	for _, ae := range []*mcpclient.AdmissionError{
		{Alias: hostile, Reason: "env_unset", Names: []string{hostile}},
		{Alias: hostile, Reason: "catalog_changed", PinnedDigest: hostile, CandidateDigest: hostile,
			Diff: mcpclient.CatalogDiff{Added: []string{hostile}, Changed: []mcpclient.CatalogChange{{Name: hostile, Fields: []string{hostile}}}}},
		{Alias: hostile, Reason: "connection_changed", ConnectionChanges: []string{hostile}},
		{Alias: hostile, Reason: "selection_missing", Names: []string{hostile}},
		{Alias: hostile, Reason: hostile},
	} {
		texts = append(texts, renderNeedsAttention(consoleStyle{false, 200}, []attentionEntry{mcpRefusalProblem(ae)}, true, ""))
	}
	for i, text := range texts {
		if strings.ContainsAny(text, "\x1b\x07") || (i < 3 && strings.Contains(text, "\n")) || strings.Contains(text, "\nb") {
			t.Errorf("text %d is not inert: %q", i, text)
		}
	}
	if got := texts[1]; got != "mcp: pinned fs on first contact ("+mcpDigestA+"); no tools. Use alias= values for stable pins." {
		t.Errorf("empty catalog line = %q", got)
	}
	if got := texts[2]; !strings.HasSuffix(got, " description truncated to 7 bytes") || !strings.HasPrefix(got, "mcp: ") {
		t.Errorf("truncation detail = %q", got)
	}
}

// C14: a truncated tool description is a -v detail, never a warning line.
func TestMCPTruncationIsDetail(t *testing.T) {
	re := regexp.MustCompile(`^mcp: fs: tool read description truncated to \d+ bytes$`)
	for _, verbose := range []bool{false, true} {
		config, root := writeRunLifecycleConfig(t)
		f := newTrustHTTPFixture(t)
		f.set(strings.Repeat("long ", 20000), map[string]any{"type": "object"})
		extra := []string{"-mcp-http", "fs=" + f.url}
		if verbose {
			extra = append(extra, "-v")
		}
		_, stderr, err := mcpRun(t, config, root, extra...)
		if err != nil {
			t.Fatalf("v=%v: run: %v\n%s", verbose, err, stderr)
		}
		want := map[bool][]string{false: nil, true: {"details"}}[verbose]
		if got := placements(stderr, re); !slices.Equal(got, want) || strings.Contains(stderr, "warning: mcp") {
			t.Errorf("v=%v: the detail is in %v, want %v:\n%s", verbose, got, want, stderr)
		}
		// -p too: once the REPL run above pinned the server, a one-shot run
		// prints the truncation only as a -v detail. The fixture has no chat
		// endpoint, so the run ends at its first model request, past MCP,
		// with the fixture's 404.
		_, stderr, _ = mcpRun(t, config, root, append(extra, "-p", "hi")...)
		if !strings.Contains(stderr, "\nerror: HTTP 404 Not Found\n") {
			t.Fatalf("v=%v: -p did not reach its model request:\n%s", verbose, stderr)
		}
		if got := len(placements(stderr, re)); got != len(want) || strings.Contains(stderr, "warning: mcp") || strings.Contains(stderr, "truncated") != verbose {
			t.Errorf("v=%v -p: %d truncation lines, want %d:\n%s", verbose, got, len(want), stderr)
		}
	}
}

// C15: a refused alias in the REPL is a problem whose repair fits its
// reason; in -p the per-alias line and the mcp_untrusted record stay.
func TestMCPRefusedAliasRepairs(t *testing.T) {
	const review = "review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=fs, then golem mcp approve with the -digest and -connection it prints"
	t.Run("approval reason", func(t *testing.T) {
		config, root := writeRunLifecycleConfig(t)
		f := newTrustHTTPFixture(t)
		if _, stderr, err := mcpRun(t, config, root, "-mcp-http", "fs="+f.url); err != nil {
			t.Fatalf("first contact: %v\n%s", err, stderr)
		}
		f.set("changed", map[string]any{"type": "object"})
		_, stderr, err := mcpRun(t, config, root, "-mcp-http", "fs="+f.url)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		a := flat(attentionOf(stderr))
		for _, want := range []string{
			"1 MCP server fs was not attached: its tool catalog changed",
			"Pinned " + mcpDigestA + "; candidate sha256:",
			"changed: mcp__fs__read (description).",
			"Golem works without its tools.",
			"Fix: " + review,
		} {
			if !strings.Contains(a, want) {
				t.Errorf("attention lacks %q:\n%s", want, stderr)
			}
		}
		if strings.Contains(stderr, "warning: mcp") || strings.Contains(stderr, "catalog_changed;") {
			t.Errorf("a legacy line:\n%s", stderr)
		}
	})
	const unset = "GOLEM_T4_UNSET_PROBE_VAR"
	envArgs := func(t *testing.T) []string {
		t.Setenv(unset, "")
		if err := os.Unsetenv(unset); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		spec := "probe=" + strconv.Quote(executable) + " -test.run=^TestMCPEnvProbeProcess$ -- " + mcpEnvProbeMarker
		return []string{"-mcp-stdio", spec, "-mcp-env", "probe=" + unset}
	}
	t.Run("missing environment", func(t *testing.T) {
		config, root := writeRunLifecycleConfig(t)
		_, stderr, err := mcpRun(t, config, root, envArgs(t)...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		want := "1 MCP server probe was not attached: " + unset + " is not set Golem works without its tools. Fix: set " + unset + " for probe"
		if a := flat(attentionOf(stderr)); !strings.Contains(a, want) || strings.Contains(a, "golem mcp inspect") {
			t.Errorf("attention lacks %q:\n%s", want, stderr)
		}
		if strings.Contains(stderr, "warning: mcp") {
			t.Errorf("a legacy line:\n%s", stderr)
		}
	})
	t.Run("-p keeps the line and the record", func(t *testing.T) {
		config, root := writeRunLifecycleConfig(t)
		stdout, stderr, err := mcpRun(t, config, root, append(envArgs(t), "-p", "hi", "-output-format", "json")...)
		if err == nil || exitCodeFor(err) != 1 || stdout != mcpUntrustedRecord {
			t.Fatalf("exit %v (%d), stdout %q", err, exitCodeFor(err), stdout)
		}
		line := "warning: mcp: " + (&mcpclient.AdmissionError{Alias: "probe", Reason: "env_unset", Names: []string{unset}}).Error() + "\n"
		if strings.Count(stderr, line) != 1 || strings.Contains(stderr, "was not attached") {
			t.Errorf("want %q once and no entry:\n%s", line, stderr)
		}
	})
}

func TestMCPLaunchAndCancellationRepairs(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	isolateUserDirs(t)
	missing := mcpclient.StdioServer("fs", []string{filepath.Join(root, "private-fixture-executable")}).WithDir(root)
	server := mcpclient.HTTPServer("fs", "http://127.0.0.1:9/mcp")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		server   mcpclient.Server
		headline string
		fix      string
		headless string
	}{
		{"missing executable", t.Context(), missing, "executable not found or not executable",
			"set the server command to the absolute path of an executable program, then restart golem",
			`server "fs": launch_invalid: mcpclient: executable not found or not executable`},
		{"deadline", expired, server, "attaching the server timed out",
			"check that MCP server fs is ready and responding, then restart golem", `server "fs": canceled`},
		{"cancellation", canceled, server, "startup was canceled", "run golem again", `server "fs": canceled`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, warnings, err := connectMCP(tc.ctx, root, []mcpclient.Server{tc.server}, false)
			if manager != nil {
				defer func() { _ = manager.Close() }()
			}
			var refused *mcpclient.AdmissionError
			if err != nil || len(warnings) != 1 || !errors.As(warnings[0], &refused) {
				t.Fatalf("connectMCP: warnings=%v, err=%v", warnings, err)
			}
			if got := refused.Error(); got != tc.headless {
				t.Errorf("headless refusal = %q, want %q", got, tc.headless)
			}
			entry := mcpRefusalProblem(refused)
			if got := partsText(entry.headline); got != "MCP server fs was not attached: "+tc.headline {
				t.Errorf("headline = %q", got)
			}
			if got := partsText(entry.fix); got != tc.fix {
				t.Errorf("fix = %q, want %q", got, tc.fix)
			}
		})
	}
}

// Ruling 4: a pin store that cannot open is said once in the REPL, by its
// store entry; the alias it blocks adds no line or entry of its own.
func TestMCPPinStoreShownOnce(t *testing.T) {
	config, root := writeRunLifecycleConfig(t)
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", file)
	f := newTrustHTTPFixture(t)
	_, stderr, err := mcpRun(t, config, root, "-mcp-http", "fs="+f.url)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	a := attentionOf(stderr)
	if strings.Count(stderr, "MCP server pins are off: the pin store could not be opened") != 1 || !strings.Contains(a, "MCP server pins are off") {
		t.Errorf("the pin store is not one entry:\n%s", stderr)
	}
	if strings.Contains(stderr, "pin_unavailable") || strings.Contains(stderr, "was not attached") || strings.Contains(stderr, "warning: mcp") {
		t.Errorf("the alias is reported besides the store:\n%s", stderr)
	}
}
