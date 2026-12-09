package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/consult"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/signing"
)

// These tests pin the words of #917 PR C's flag and validation refusals as
// typed facts: each row's view is recognized (so main's line survives the
// switch of the untyped fallback to "golem stopped") and its stderr line is a
// literal written from the source sentence, never derived from err.Error() or
// golemText, so a typo on either side fails.

// fatalRun917c runs runCLI and finishCLI as main does, in a temporary home with
// no real config or data directory, and returns the stderr bytes, the exit
// code and whether the failure view vouches for its words.
func fatalRun917c(t *testing.T, stdin *os.File, args ...string) (stderr string, exit int, recognized bool) {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": home + "/config", "XDG_DATA_HOME": home + "/data"} {
		t.Setenv(k, v)
	}
	for _, k := range []string{"GO_LLM_BASE_URL", "GO_LLM_CONFIG"} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	if stdin == nil {
		in, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = in.Close() })
		stdin = in
	}
	_, out, errOut := runTestFiles(t)
	var fc fatalContext
	runErr := runCLI(&fc, args, stdin, out, errOut)
	recognized = describeFailure(runErr).recognized()
	exit = finishCLI(runErr, fc, errOut)
	return readRunTestFile(t, errOut), exit, recognized
}

type fatalRow917c struct {
	id   string
	args []string
	raw  bool // no -config/-root prefix: the argv is exactly args
	want string
	exit int
}

func runFatalRows917c(t *testing.T, rows []fatalRow917c) {
	for _, r := range rows {
		t.Run(r.id, func(t *testing.T) {
			tmp := t.TempDir()
			args := r.args
			if !r.raw {
				args = append([]string{"-config", filepath.Join(tmp, "missing.json"), "-root", tmp}, args...)
			}
			stderr, exit, recognized := fatalRun917c(t, nil, args...)
			if !recognized {
				t.Errorf("the failure view does not vouch for its words")
			}
			if stderr != r.want+"\n" {
				t.Errorf("stderr =\n%q\nwant\n%q", stderr, r.want+"\n")
			}
			if exit != r.exit {
				t.Errorf("exit = %d, want %d", exit, r.exit)
			}
		})
	}
}

func TestFlagRefusalsKeepWords(t *testing.T) {
	runFatalRows917c(t, []fatalRow917c{
		{id: "I1-01 unknown command", raw: true, args: []string{"notacommand"}, exit: 1,
			want: `golem: unknown command (did you mean "audit", "index", "models", "ops", "source", "workbench", or "mcp"?)`},
		{id: "I1-02 flag parse", raw: true, args: []string{"-nope"}, exit: 1,
			want: "golem: invalid command-line flags in 1 argument(s); run with -help for usage"},
		{id: "I1-02 flag parse -p", raw: true, args: []string{"-p", "hi", "-nope"}, exit: 2,
			want: "golem: invalid command-line flags in 3 argument(s); run with -help for usage"},
		{id: "I1-03 positional", raw: true, args: []string{"-no-color", "stray"}, exit: 1,
			want: "golem: 1 unexpected positional argument(s); every option must be a -flag"},
		{id: "I1-03 positional -p", raw: true, args: []string{"-p", "hi", "stray", "more"}, exit: 2,
			want: "golem: 2 unexpected positional argument(s); every option must be a -flag"},
		{id: "I1-04 think", args: []string{"-think", "bogus"}, exit: 1,
			want: `golem: invalid -think "bogus" (want off, on, low, medium, or high)`},
		{id: "I1-04 think -p", args: []string{"-p", "hi", "-think", "bogus"}, exit: 2,
			want: `golem: invalid -think "bogus" (want off, on, low, medium, or high)`},
		{id: "I1-05 version -p", args: []string{"-version", "-p", "hi"}, exit: 2,
			want: "golem: -version cannot be combined with one-shot flags"},
		{id: "I1-05 version output-format", args: []string{"-version", "-output-format", "json"}, exit: 1,
			want: "golem: -version cannot be combined with one-shot flags"},
		{id: "I1-06 profile bad", args: []string{"-profile", "bogus"}, exit: 1,
			want: "golem: -profile must be inspect, preview, or trusted"},
		{id: "I1-07 profile agentflow", args: []string{"-profile", "inspect", "-goal", "g"}, exit: 1,
			want: "golem: -profile does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{id: "I1-08 profile preview", args: []string{"-profile", "preview"}, exit: 1,
			want: "golem: Preview unavailable: staged-workspace runtime requires #388/#389"},
		{id: "I1-09 profile inspect conflict", args: []string{"-profile", "inspect", "-allow-write"}, exit: 1,
			want: "golem: -profile inspect conflicts with -allow-write"},
		{id: "I1-10 sandbox bad", args: []string{"-sandbox", "bogus"}, exit: 1,
			want: "golem: -sandbox must be host, seatbelt, or bwrap"},
		{id: "I1-10 sandbox-network bad", args: []string{"-sandbox-network", "x"}, exit: 1,
			want: "golem: -sandbox-network must be denied or allowed"},
		{id: "I1-11 sandbox agentflow", args: []string{"-sandbox", "seatbelt", "-goal", "g"}, exit: 1,
			want: "golem: -sandbox does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{id: "I1-11 sandbox-network agentflow", args: []string{"-sandbox-network", "allowed", "-goal", "g"}, exit: 1,
			want: "golem: -sandbox-network does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{id: "I1-12 sandbox-network needs native", args: []string{"-sandbox-network", "allowed"}, exit: 1,
			want: "golem: -sandbox-network requires -sandbox seatbelt or -sandbox bwrap"},
		{id: "I1-12 sandbox-read-root needs seatbelt", args: []string{"-sandbox-read-root", "/x"}, exit: 1,
			want: "golem: -sandbox-read-root requires -sandbox seatbelt"},
		{id: "I1-12 sandbox-env form", args: []string{"-sandbox", "seatbelt", "-sandbox-env", "GOPROXY"}, exit: 1,
			want: "golem: -sandbox-env must be NAME=VALUE"},
		{id: "I1-13 sandbox empty value", args: []string{"-sandbox", "seatbelt", "-sandbox-read-root", ""}, exit: 1,
			want: "golem: -sandbox-read-root must not be empty"},
		{id: "I1-14 sandbox admit", args: []string{"-sandbox", "seatbelt", "-rag-db", "x"}, exit: 1,
			want: "golem: -sandbox seatbelt does not admit -rag-db"},
		{id: "I1-15 screen budget", args: []string{"-credential-screen-budget", "1s"}, exit: 1,
			want: "golem: -credential-screen-budget 1s is outside 5s to 5m0s"},
		{id: "I1-17 trust conflict", args: []string{"-trust-project-context", "x", "-no-project-context"}, exit: 1,
			want: "golem: -trust-project-context conflicts with -no-project-context"},
		{id: "I1-18 trust digest", args: []string{"-trust-project-context", "sha256:zz"}, exit: 1,
			want: "golem: project context digest must be sha256: followed by 64 lowercase hexadecimal digits"},
		{id: "I1-18 trust digest -p", args: []string{"-p", "hi", "-trust-project-context", "sha256:zz"}, exit: 2,
			want: "golem: project context digest must be sha256: followed by 64 lowercase hexadecimal digits"},
		{id: "I1-19 scratch", args: []string{"-scratch"}, exit: 1, want: "golem: -scratch requires -allow-exec"},
		{id: "I1-19 json", args: []string{"-json"}, exit: 1, want: "golem: -json is valid only with -agentflow-status"},
		{id: "I1-19 dispatch-role", args: []string{"-dispatch-role", "r"}, exit: 1, want: "golem: -dispatch-role requires -dispatch"},
		{id: "I1-19 feedback-db", args: []string{"-feedback-db", "x"}, exit: 1, want: "golem: -feedback-db requires -feedback"},
		{id: "I1-20 status and resume", args: []string{"-agentflow-status", "-agentflow-resume"}, exit: 1,
			want: "golem: -agentflow-status and -agentflow-resume are mutually exclusive"},
		{id: "I1-20 status task flags", args: []string{"-agentflow-status", "-plan", "x"}, exit: 1,
			want: "golem: -agentflow-status is read-only and does not accept task execution flags"},
		{id: "I1-20 status combined", args: []string{"-agentflow-status", "-p", "hi"}, exit: 1,
			want: "golem: -agentflow-status cannot be combined with planning, setup, review, or ambient tool flags"},
		{id: "I1-21 resume needs plan", args: []string{"-agentflow-resume"}, exit: 1,
			want: "golem: -agentflow-resume requires -plan"},
		{id: "I1-21 resume workers", args: []string{"-agentflow-resume", "-plan", "x", "-plan-workers", "2"}, exit: 1,
			want: "golem: -agentflow-resume requires -plan-workers=1"},
		{id: "I1-23 output-format needs p", args: []string{"-output-format", "json"}, exit: 1,
			want: "golem: -output-format requires -p (one-shot mode)"},
		{id: "I1-23 allow-tool needs p", args: []string{"-allow-tool", "run_command"}, exit: 1,
			want: "golem: -allow-tool requires -p (one-shot mode); the REPL approves interactively"},
		{id: "I1-24 output-format bad", args: []string{"-p", "hi", "-output-format", "yaml"}, exit: 2,
			want: `golem: invalid -output-format "yaml" (want text, json, or stream-json)`},
		{id: "I1-25 p with session", args: []string{"-p", "hi", "-session", "s"}, exit: 2,
			want: "golem: -p (one-shot) is incompatible with -session and -fresh"},
		{id: "I1-25 plan with p", args: []string{"-plan", "x", "-p", "hi"}, exit: 2,
			want: "golem: -plan (task mode) is incompatible with -p (one-shot)"},
		{id: "I1-25 goal with p", args: []string{"-goal", "g", "-p", "hi"}, exit: 2,
			want: "golem: -goal (planning mode) is incompatible with -p (one-shot)"},
		{id: "I1-26 fresh and session", args: []string{"-fresh", "-session", "s"}, exit: 1,
			want: "golem: -fresh and -session are mutually exclusive"},
		{id: "I1-26 no-rag and rag-db", args: []string{"-no-rag", "-rag-db", "x"}, exit: 1,
			want: "golem: -no-rag and -rag-db are mutually exclusive"},
		{id: "I1-27 pressure-warn", args: []string{"-pressure-warn", "101"}, exit: 1,
			want: "golem: -pressure-warn must be between 0 and 100"},
		{id: "I1-27 plan-workers zero", args: []string{"-plan", "x", "-plan-workers", "0"}, exit: 1,
			want: "golem: -plan-workers must be positive"},
		{id: "I1-28 plan-workers without plan", args: []string{"-plan-workers", "2"}, exit: 1,
			want: "golem: -plan-workers is valid only with -plan (task mode)"},
		{id: "I1-28 review-manifest without plan", args: []string{"-review-manifest", "x"}, exit: 1,
			want: "golem: -review-manifest is valid only with -plan (task mode)"},
		{id: "I1-28 task-brief empty", args: []string{"-plan", "x", "-task-brief", ""}, exit: 1,
			want: "golem: -task-brief requires a non-empty path"},
		{id: "I1-28 task-brief without plan", args: []string{"-task-brief", "x"}, exit: 1,
			want: "golem: -task-brief is valid only with -plan (task mode)"},
		{id: "I1-28 workflow-handoff empty", args: []string{"-plan", "x", "-workflow-handoff", ""}, exit: 1,
			want: "golem: -workflow-handoff requires a non-empty path"},
		{id: "I1-28 workflow-handoff without plan", args: []string{"-workflow-handoff", "x"}, exit: 1,
			want: "golem: -workflow-handoff is valid only with -plan (task mode)"},
		{id: "I1-29 workflow-profile alone", args: []string{"-workflow-profile", "p"}, exit: 1,
			want: "golem: -workflow-profile and a non-empty -workflow-reason must be supplied together"},
		{id: "I1-29 workflow-handoff with profile", args: []string{"-plan", "x", "-workflow-handoff", "h", "-workflow-profile", "p", "-workflow-reason", "r"}, exit: 1,
			want: "golem: -workflow-handoff already binds the approved route; do not pass -workflow-profile/-workflow-reason"},
		{id: "I1-30 workflow-profile modes", args: []string{"-workflow-profile", "p", "-workflow-reason", "r"}, exit: 1,
			want: "golem: -workflow-profile/-workflow-reason apply only to -goal or -plan Agentflow modes"},
		{id: "I1-31 plan with allow-write", args: []string{"-plan", "x", "-allow-write"}, exit: 1,
			want: "golem: -plan (task mode) uses -approve-plan-edits/-approve-plan-gates; do not pass -allow-write/-allow-exec"},
		{id: "I1-31 plan with rag-db", args: []string{"-plan", "x", "-rag-db", "r"}, exit: 1,
			want: "golem: -plan (task mode) does not use RAG; do not pass -rag-db"},
		{id: "I1-31 plan without approvals", args: []string{"-plan", "x"}, exit: 1,
			want: "golem: -plan (task mode) requires both -approve-plan-edits and -approve-plan-gates"},
		{id: "I1-32 plan with delegate", args: []string{"-plan", "x", "-delegate"}, exit: 1,
			want: "golem: -plan (task mode) does not attach delegate_code; proof-mode tools are built from the locked plan"},
		{id: "I1-32 plan with dispatch", args: []string{"-plan", "x", "-dispatch"}, exit: 1,
			want: "golem: -plan (task mode) does not attach dispatch; proof-mode tools are built from the locked plan"},
		{id: "I1-32 plan with mcp", args: []string{"-plan", "x", "-mcp-http", "https://h"}, exit: 1,
			want: "golem: -plan (task mode) does not attach MCP tools; proof-mode tools are built from the locked plan"},
		{id: "I1-33 goal empty", args: []string{"-goal", "  "}, exit: 1, want: "golem: -goal requires a non-empty goal"},
		{id: "I1-33 goal with allow-write", args: []string{"-goal", "g", "-allow-write"}, exit: 1,
			want: "golem: -goal (planning mode) is read-only; do not pass -allow-write/-allow-exec"},
		{id: "I1-33 goal with rag-db", args: []string{"-goal", "g", "-rag-db", "r"}, exit: 1,
			want: "golem: -goal (planning mode) does not use RAG; do not pass -rag-db"},
		{id: "I1-33 goal with evidence", args: []string{"-goal", "g", "-evidence", "e"}, exit: 1,
			want: "golem: -goal (planning mode) authors no evidence; do not pass -evidence"},
		{id: "I1-33 goal with approve", args: []string{"-goal", "g", "-approve-plan-edits"}, exit: 1,
			want: "golem: -goal (planning mode) does not execute; -approve-plan-edits/-approve-plan-gates apply to -plan"},
		{id: "I1-34 goal with plan", args: []string{"-goal", "g", "-plan", "x", "-approve-plan-edits", "-approve-plan-gates"}, exit: 1,
			want: "golem: -goal (planning mode) is incompatible with -plan (task execution)"},
		{id: "I1-34 goal with delegate", args: []string{"-goal", "g", "-delegate"}, exit: 1,
			want: "golem: -goal (planning mode) does not attach delegate_code"},
		{id: "I1-34 goal with dispatch", args: []string{"-goal", "g", "-dispatch"}, exit: 1,
			want: "golem: -goal (planning mode) does not attach dispatch"},
		{id: "I1-34 goal with mcp", args: []string{"-goal", "g", "-mcp-http", "https://h"}, exit: 1,
			want: "golem: -goal (planning mode) does not attach MCP tools"},
		{id: "I1-34 approve-plan-lock alone", args: []string{"-approve-plan-lock"}, exit: 1,
			want: "golem: -approve-plan-lock applies to -goal (planning mode) only"},
		{id: "I1-36 mcp spec", args: []string{"-mcp-http="}, exit: 1, want: "golem: invalid MCP server specification"},
		{id: "I1-36 mcp spec -p", args: []string{"-p", "hi", "-mcp-http="}, exit: 2, want: "golem: invalid MCP server specification"},
		{id: "I1-37 mcp-tools form", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "fs"}, exit: 1,
			want: "golem: -mcp-tools #1: expected alias=name[,name...]"},
		{id: "I1-38 mcp-tools alias", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "nope=a"}, exit: 1,
			want: "golem: -mcp-tools #1: alias is not a configured MCP server"},
		{id: "I1-38 mcp-tools alias -p", args: []string{"-p", "hi", "-mcp-stdio", "fs=x", "-mcp-tools", "nope=a"}, exit: 2,
			want: "golem: -mcp-tools #1: alias is not a configured MCP server"},
		{id: "I1-38 mcp-tools repeated alias", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "fs=a", "-mcp-tools", "fs=b"}, exit: 1,
			want: "golem: -mcp-tools #2: alias is already selected"},
		{id: "I1-38 mcp-tools bad entry", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "fs=a,b c"}, exit: 1,
			want: "golem: -mcp-tools #1: entry 2 is not a tool name for this alias"},
		{id: "I1-38 mcp-tools repeated entry", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "fs=a,a"}, exit: 1,
			want: "golem: -mcp-tools #1: entry 2 repeats a name"},
		{id: "I2-06 mcp-env form", args: []string{"-mcp-stdio", "fs=x", "-mcp-env", "bad"}, exit: 1,
			want: "golem: -mcp-env #1: expected alias=NAME[,NAME...]"},
		{id: "I2-06 mcp-env alias", args: []string{"-mcp-stdio", "fs=x", "-mcp-env", "nope=A"}, exit: 1,
			want: "golem: -mcp-env #1: alias is not a configured MCP server"},
		{id: "I2-06 mcp-env not stdio", args: []string{"-mcp-http", "fs=https://h", "-mcp-env", "fs=A"}, exit: 1,
			want: "golem: -mcp-env #1: alias is not a stdio MCP server"},
		{id: "I2-06 mcp-env configured twice", args: []string{"-mcp-stdio", "fs=x", "-mcp-env", "fs=A", "-mcp-env", "fs=B"}, exit: 1,
			want: "golem: -mcp-env #2: alias is already configured"},
		{id: "I2-06 mcp-env entry", args: []string{"-mcp-stdio", "fs=x", "-mcp-env", "fs=A,b-c"}, exit: 1,
			want: "golem: -mcp-env #1: entry 2 is not a variable name"},
		{id: "I2-06 mcp-env repeat", args: []string{"-mcp-stdio", "fs=x", "-mcp-env", "fs=A,A"}, exit: 1,
			want: "golem: -mcp-env #1: entry 2 repeats a name"},
		{id: "I2-06 mcp-env -p", args: []string{"-p", "hi", "-mcp-stdio", "fs=x", "-mcp-env", "bad"}, exit: 2,
			want: "golem: -mcp-env #1: expected alias=NAME[,NAME...]"},
	})
}

// TestFlagRefusalsKeepWordsHeadless pins the rows only a quiet setup reaches:
// the -agentflow-env position and the -p refusals.
func TestFlagRefusalsKeepWordsHeadless(t *testing.T) {
	runFatalRows917c(t, []fatalRow917c{
		{id: "I1-16 agentflow-env name", args: []string{"-agentflow-env", "NAME=x"}, exit: 1,
			want: "golem: -agentflow-env entry 1 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names"},
		{id: "I1-16 agentflow-env runner-owned", args: []string{"-agentflow-env", "OK_NAME", "-agentflow-env", "PWD"}, exit: 1,
			want: "golem: -agentflow-env entry 2 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names"},
		{id: "I1-16 agentflow-env control -p", args: []string{"-p", "hi", "-agentflow-env", "AGENTFLOW_X"}, exit: 2,
			want: "golem: -agentflow-env entry 1 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names"},
		{id: "I1-22 empty prompt", args: []string{"-p", "  "}, exit: 2, want: "golem: -p requires a non-empty prompt"},
	})
}

// TestAgentflowEnvRefusalNamesEntry: the refused entry's position is named,
// never its value, and Error() keeps the text it had.
func TestAgentflowEnvRefusalNamesEntry(t *testing.T) {
	err := validateFlags(flags{agentflowEnv: []string{"OK", "BAD-NAME"}, outputFormat: "text", planWorkers: 1, screenBudget: 5e9})
	if err == nil {
		t.Fatal("validateFlags accepted BAD-NAME")
	}
	want := "golem: -agentflow-env: agentflow: environment name #2 is not a variable name (names only; values are read from the environment)"
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	v := describeFailure(err)
	line := v.line("golem stopped")
	if wantLine := "-agentflow-env entry 2 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names"; line != wantLine || !v.recognized() {
		t.Errorf("line = %q (recognized %v), want %q", line, v.recognized(), wantLine)
	}
	// On argv the flag does not split on commas: one entry, the first.
	stderr, exit, _ := fatalRun917c(t, nil, "-agentflow-env", "OK,BAD-NAME")
	wantStderr := "golem: -agentflow-env entry 1 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names\n"
	if stderr != wantStderr || exit != 1 {
		t.Errorf("argv: stderr %q exit %d, want %q exit 1", stderr, exit, wantStderr)
	}
	if strings.Contains(stderr, "BAD-NAME") {
		t.Errorf("stderr echoes the refused value: %q", stderr)
	}
}

// TestFlagValuesCapped: a user-typed -think or -output-format value is
// escaped and capped, the valid-values list prints whole, and Error() keeps
// the whole %q text.
func TestFlagValuesCapped(t *testing.T) {
	value := hostileMarker + hostileEscape + strings.Repeat("x", 300)
	for _, tc := range []struct {
		name string
		args []string
		list string
	}{
		{"think", []string{"-think", value}, " (want off, on, low, medium, or high)"},
		{"output-format", []string{"-p", "hi", "-output-format", value}, " (want text, json, or stream-json)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			stderr, exit, recognized := fatalRun917c(t, nil, append([]string{"-config", filepath.Join(tmp, "missing.json"), "-root", tmp}, tc.args...)...)
			if !recognized {
				t.Error("not recognized")
			}
			if strings.Contains(stderr, hostileEscape) || strings.Contains(stderr, "\x1b") {
				t.Errorf("stderr holds a control byte: %q", stderr)
			}
			if !strings.HasSuffix(stderr, tc.list+"\n") {
				t.Errorf("the valid-values list is not whole: %q", stderr)
			}
			if !strings.Contains(stderr, "…") || strings.Contains(stderr, strings.Repeat("x", 150)) {
				t.Errorf("the value is not capped: %q", stderr)
			}
			if exit == 0 {
				t.Error("exit 0")
			}
		})
	}
	// Error() is unchanged: the whole value, quoted with %q.
	_, err := parseOutputFormat(value)
	if err == nil || !strings.Contains(err.Error(), strings.Repeat("x", 300)) || !strings.HasPrefix(err.Error(), `golem: invalid -output-format "SECRET-MARKER-917\x1b[31m`) {
		t.Errorf("Error() changed: %v", err)
	}
}

// TestEmptyPromptBothSites: -p "" and -p - with empty stdin print one line
// and exit 2.
func TestEmptyPromptBothSites(t *testing.T) {
	tmp := t.TempDir()
	base := []string{"-config", filepath.Join(tmp, "missing.json"), "-root", tmp}
	want := "golem: -p requires a non-empty prompt\n"
	stderr, exit, recognized := fatalRun917c(t, nil, append(append([]string{}, base...), "-p", "")...)
	if stderr != want || exit != 2 || !recognized {
		t.Errorf(`-p "": stderr %q exit %d recognized %v`, stderr, exit, recognized)
	}
	stderr, exit, recognized = fatalRun917c(t, nil, append(append([]string{}, base...), "-p", "-")...)
	if stderr != want || exit != 2 || !recognized {
		t.Errorf("-p - on empty stdin: stderr %q exit %d recognized %v", stderr, exit, recognized)
	}
}

// TestStdinPromptReadFailure: a stdin that cannot be read names the input and
// the errno, never the path, and keeps exit 2.
func TestStdinPromptReadFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("reading a directory fails differently on Windows")
	}
	tmp := t.TempDir()
	dir, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	stderr, exit, recognized := fatalRun917c(t, dir, "-config", filepath.Join(tmp, "missing.json"), "-root", tmp, "-p", "-")
	if want := "golem: read prompt from stdin (is a directory)\n"; stderr != want || exit != 2 || !recognized {
		t.Errorf("stderr %q exit %d recognized %v, want %q exit 2", stderr, exit, recognized, want)
	}
}

// TestCommandPrefixKept: a subcommand's flag failure keeps its command prefix
// in the view's line, as it had in Error().
func TestCommandPrefixKept(t *testing.T) {
	tmp := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"models", []string{"models", "-bogus"}, "golem: golem models: invalid command-line flags in 1 argument(s); run with -help for usage\n"},
		{"ops", []string{"ops", "-bogus"}, "golem: golem ops: invalid command-line flags in 1 argument(s); run with -help for usage\n"},
		{"ops positional", []string{"ops", "x"}, "golem: golem ops: unexpected argument (run with -help for usage)\n"},
		{"workbench", []string{"workbench", "-bogus"}, "golem: golem workbench: invalid command-line flags in 1 argument(s); run with -help for usage\n"},
		{"workbench positional", []string{"workbench", "x"}, "golem: golem workbench: unexpected argument (run with -help for usage)\n"},
		{"mcp inspect -mcp-env", []string{"mcp", "inspect", "-root", tmp, "-mcp-stdio", "fs=x", "-mcp-env", "x"}, "golem: mcp: -mcp-env #1: expected alias=NAME[,NAME...]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr, _, recognized := fatalRun917c(t, nil, tc.args...)
			if stderr != tc.want || !recognized {
				t.Errorf("stderr %q recognized %v, want %q", stderr, recognized, tc.want)
			}
		})
	}
}

// c2Run is what runC2 saw: run's error, the two streams and the exit code.
type c2Run struct {
	err            error
	stdout, stderr string
	exit           int
}

// runC2 runs runCLI and finishCLI as main does, in a temporary home with no
// real config or data directory, with env set over it (GO_LLM_* stay unset
// unless env names them).
func runC2(t *testing.T, env map[string]string, args ...string) c2Run {
	t.Helper()
	home := t.TempDir()
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": home + "/config", "XDG_DATA_HOME": home + "/data"} {
		t.Setenv(k, v)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	for _, k := range []string{"GO_LLM_BASE_URL", "GO_LLM_CONFIG"} {
		if _, set := env[k]; !set {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	_, out, errOut := runTestFiles(t)
	var fc fatalContext
	runErr := runCLI(&fc, args, in, out, errOut)
	exit := finishCLI(runErr, fc, errOut)
	return c2Run{err: runErr, stdout: readRunTestFile(t, out), stderr: readRunTestFile(t, errOut), exit: exit}
}

// wantC2 checks one run's last stderr line (a live run prints its startup
// report first), exit code and that the view vouches for it, and that no
// hostile marker or escape reached either stream.
func wantC2(t *testing.T, got c2Run, want string, exit int) {
	t.Helper()
	if got.stderr != want+"\n" && !strings.HasSuffix(got.stderr, "\n"+want+"\n") {
		t.Errorf("stderr =\n%q\nwant it to end with\n%q", got.stderr, want+"\n")
	}
	if got.exit != exit {
		t.Errorf("exit = %d, want %d", got.exit, exit)
	}
	if !describeFailure(got.err).recognized() {
		t.Error("the failure view does not vouch for its words")
	}
	assertNoMarker(t, got.stdout+got.stderr)
}

// assertNoMarker fails when s holds the hostile marker or an escape byte.
func assertNoMarker(t *testing.T, s string) {
	t.Helper()
	if strings.Contains(s, hostileMarker) || strings.Contains(s, "\x1b") {
		t.Errorf("output holds hostile text: %q", s)
	}
}

// lineC2 is main's last line for err, as finishCLI prints it.
func lineC2(t *testing.T, err error) string {
	t.Helper()
	var buf strings.Builder
	finishCLI(err, fatalContext{}, &buf)
	return buf.String()
}

const rootRepairC2 = "pass an existing directory to -root, or run golem from it"

// TestSetupRefusalFacts pins #917 PR C's I2 rows: each startup failure names
// its input, golem's repair and at most errno words, its Error() and exit
// code unchanged, and every errors.Is target a consumer reads still true.
func TestSetupRefusalFacts(t *testing.T) {
	ctx := context.Background()
	quiet := func(tmp string, args ...string) []string {
		return append(append(append([]string{}, quiet917c...), "-root", tmp), args...)
	}

	t.Run("I2-01 root missing", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		_, evalErr := filepath.EvalSymlinks(missing)
		want := "golem: -root " + cappedQuotedField(missing) + " could not be resolved (no such file or directory); " + rootRepairC2
		for _, tc := range []struct {
			args []string
			exit int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			got := runC2(t, nil, append(quiet(missing), tc.args...)...)
			wantC2(t, got, want, tc.exit)
			if got.err == nil || got.err.Error() != "resolve root: "+evalErr.Error() {
				t.Errorf("Error() = %v, want %q", got.err, "resolve root: "+evalErr.Error())
			}
		}
	})
	t.Run("I2-01 working directory gone", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a working directory cannot be removed on Windows")
		}
		dir := t.TempDir()
		gone := filepath.Join(dir, "gone")
		if err := os.Mkdir(gone, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(gone)
		if err := os.Remove(gone); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, nil, quiet917c...)
		if !strings.HasPrefix(got.stderr, "golem: the working directory could not be resolved") || !strings.HasSuffix(got.stderr, "; "+rootRepairC2+"\n") || got.exit != 1 {
			t.Errorf("stderr %q exit %d", got.stderr, got.exit)
		}
	})
	t.Run("I2-23 root is a file", func(t *testing.T) {
		tmp := t.TempDir()
		file := filepath.Join(tmp, "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		args := liveArgs917c(t, tmp)
		for i, a := range args {
			if a == tmp {
				args[i] = file
			}
		}
		got := runC2(t, nil, args...)
		wantC2(t, got, "golem: -root "+cappedQuotedField(file)+" is not a directory; "+rootRepairC2, 1)
		if got.err == nil || strings.Contains(got.err.Error(), rootRepairC2) {
			t.Errorf("Error() took the facts: %v", got.err)
		}
	})

	t.Run("I2-02 sandbox-read-root", func(t *testing.T) {
		_, canonErr := agenttools.CanonicalToolchainRoot("/nonexistent-917c")
		want := `golem: -sandbox-read-root "/nonexistent-917c" is not usable as a toolchain root (no such file or directory); pass a toolchain directory outside the workspace and golem's data stores`
		for _, extra := range [][]string{nil, {"-p", "hi"}} {
			got := runC2(t, nil, quiet(t.TempDir(), append([]string{"-sandbox", "seatbelt", "-sandbox-read-root", "/nonexistent-917c"}, extra...)...)...)
			wantC2(t, got, want, 1)
			if got.err == nil || got.err.Error() != "golem: -sandbox-read-root: "+canonErr.Error() || errors.Is(got.err, agenttools.ErrSandboxPolicy) != errors.Is(canonErr, agenttools.ErrSandboxPolicy) {
				t.Errorf("Error() = %v, want %q", got.err, "golem: -sandbox-read-root: "+canonErr.Error())
			}
		}
	})
	t.Run("I2-03 developer dir", func(t *testing.T) {
		orig := activeDeveloperDirectory
		t.Cleanup(func() { activeDeveloperDirectory = orig })
		for _, tc := range []struct {
			name  string
			cause error
			want  string
		}{
			{"Xcode selected", fmt.Errorf("tools: active developer directory: %w: %w: select the standalone Command Line Tools at /Library/Developer/CommandLineTools", agenttools.ErrSandboxPolicy, errors.ErrUnsupported),
				`-sandbox-developer-dir needs the standalone Command Line Tools as the active developer directory; run "sudo xcode-select --switch /Library/Developer/CommandLineTools", then run golem again`},
			{"xcode-select failed", fmt.Errorf("tools: active developer directory: %w: xcode-select -p: %w: %q", agenttools.ErrSandboxPolicy, errors.New("exit status 2"), hostileMarker+hostileEscape),
				"-sandbox-developer-dir: the active developer directory could not be read"},
			{"errno", fmt.Errorf("tools: active developer directory: %w: %w", agenttools.ErrSandboxPolicy, &fs.PathError{Op: "lstat", Path: hostileMarker, Err: syscall.ENOENT}),
				"-sandbox-developer-dir: the active developer directory could not be read (no such file or directory)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				activeDeveloperDirectory = func(context.Context) (string, error) { return "", tc.cause }
				want := "golem: " + tc.want
				if runtime.GOOS != "darwin" {
					want = "golem: -sandbox seatbelt needs macOS"
				}
				got := runC2(t, nil, quiet(t.TempDir(), "-sandbox", "seatbelt", "-sandbox-developer-dir")...)
				wantC2(t, got, want, 1)
				if got.err == nil || got.err.Error() != "golem: -sandbox-developer-dir: "+tc.cause.Error() || !errors.Is(got.err, agenttools.ErrSandboxPolicy) {
					t.Errorf("Error() = %v", got.err)
				}
			})
		}
	})
	t.Run("I2-04 sandbox wrong OS", func(t *testing.T) {
		want := "golem: -sandbox bwrap needs Linux"
		if runtime.GOOS != "darwin" {
			want = "golem: -sandbox seatbelt needs macOS"
		}
		got := runC2(t, nil, quiet(t.TempDir(), "-sandbox", foreignSandbox917c())...)
		wantC2(t, got, want, 1)
		if got.err == nil || !strings.HasPrefix(got.err.Error(), "golem: sandbox: tools: validate sandbox: ") || !errors.Is(got.err, agenttools.ErrSandboxPolicy) {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("I2-04 sandbox-env refused", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("-sandbox-env needs -sandbox seatbelt, which runs only on macOS")
		}
		got := runC2(t, nil, quiet(t.TempDir(), "-sandbox", "seatbelt", "-sandbox-env", "NOPE_917C="+hostileMarker)...)
		wantC2(t, got, "golem: -sandbox seatbelt could not be set up for this workspace; check the -sandbox-read-root, -sandbox-env and -sandbox-temp-env values; check that sandbox-exec runs on this Mac, or run without -sandbox", 1)
		if got.err == nil || !strings.HasPrefix(got.err.Error(), "golem: sandbox: ") || !errors.Is(got.err, agenttools.ErrSandboxPolicy) {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("I2-05 strict variant", func(t *testing.T) {
		native := agenttools.SandboxRuntimeSeatbelt
		repair := "check that sandbox-exec runs on this Mac, or run without -sandbox"
		if runtime.GOOS == "linux" {
			native, repair = agenttools.SandboxRuntimeBwrap, "check that bubblewrap is installed at /usr/bin/bwrap and user namespaces are allowed, or run without -sandbox"
		} else if runtime.GOOS != "darwin" {
			t.Skip("no native sandbox runs here")
		}
		cause := fmt.Errorf("tools: validate sandbox: %w: %w", agenttools.ErrSandboxPolicy, &fs.PathError{Op: "open", Path: hostileMarker, Err: syscall.EACCES})
		err := sandboxRefusal(agenttools.SandboxConfig{Runtime: native}, true, cause)
		if got, want := lineC2(t, err), "golem: with -strict-approval, -sandbox "+string(native)+" could not be set up for this workspace (permission denied); "+repair+"\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
		if want := "golem: sandbox: network-denied variant for -strict-approval: " + cause.Error(); err.Error() != want || !errors.Is(err, agenttools.ErrSandboxPolicy) {
			t.Errorf("Error() = %q, want %q", err, want)
		}
		if got, want := lineC2(t, sandboxRefusal(agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntime(foreignSandbox917c())}, true, cause)), "golem: with -strict-approval, -sandbox "+foreignSandbox917c()+" needs "; !strings.HasPrefix(got, want) {
			t.Errorf("wrong-OS line = %q, want it to start %q", got, want)
		}
	})

	t.Run("I2-08 dispatch-role unknown", func(t *testing.T) {
		cfg := cfg857(t, prov857("local", "http://127.0.0.1:1"), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
		got := runC2(t, nil, quiet(t.TempDir(), "-config", cfg, "-dispatch", "-dispatch-role", "nope")...)
		wantC2(t, got, `golem: -dispatch-role "nope" is not a role in models.json; pass a role models.json defines under models, or add it there`, 1)
		if got.err == nil || got.err.Error() != `golem: -dispatch-role "nope": config: unknown role "nope"` {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("I2-09 delegate role missing", func(t *testing.T) {
		cfg := cfg857(t, prov857("local", "http://127.0.0.1:1"), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
		got := runC2(t, nil, quiet(t.TempDir(), "-config", cfg, "-delegate")...)
		wantC2(t, got, `golem: -delegate-role "coding" is not a role in models.json; pass a role models.json defines under models, or add it there`, 1)
		if got.err == nil || got.err.Error() != `golem: -delegate-role "coding": config: unknown role "coding"` {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("I2-08 I2-09 no models.json", func(t *testing.T) {
		for _, tc := range []struct {
			err  func() error
			want string
		}{
			{func() error { _, err := resolveDelegateChain(nil, "coding"); return err },
				`golem: -delegate needs a models.json that defines the role "coding"`},
			{func() error {
				_, err := resolveDispatchChain(nil, "nope", providerbootstrap.PlannedRoute{})
				return err
			}, `golem: -dispatch-role needs a models.json that defines the role "nope"`},
		} {
			if got := lineC2(t, tc.err()); got != tc.want+"\n" {
				t.Errorf("line = %q, want %q", got, tc.want+"\n")
			}
		}
	})
	t.Run("I2-10 base-url", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  map[string]string
			args []string
			want string
			exit int
		}{
			{"no scheme", nil, []string{"-base-url", "bogus"}, "golem: -base-url: URL <invalid base_url> must include scheme and host (server root, e.g. http://127.0.0.1:8081)", 1},
			{"no scheme -p", nil, []string{"-base-url", "bogus", "-p", "hi"}, "golem: -base-url: URL <invalid base_url> must include scheme and host (server root, e.g. http://127.0.0.1:8081)", 2},
			{"env empty", map[string]string{"GO_LLM_BASE_URL": " "}, nil, "golem: GO_LLM_BASE_URL: value is empty; pass the openai-compat server root, e.g. http://127.0.0.1:8081", 1},
			{"query", nil, []string{"-base-url", "http://127.0.0.1:8081/?k=" + hostileMarker}, `golem: -base-url: URL "http://127.0.0.1:8081" (query and fragment not shown) must not carry a query or fragment (server root only, e.g. http://127.0.0.1:8081)`, 1},
			{"v1 suffix", nil, []string{"-base-url", "http://127.0.0.1:8081/v1"}, `golem: -base-url: pass the server root without the /v1 suffix (the client appends API paths): got "http://127.0.0.1:8081/v1"`, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runC2(t, tc.env, quiet(t.TempDir(), tc.args...)...)
				wantC2(t, got, tc.want, tc.exit)
				if got.err == nil || got.err.Error() != tc.want {
					t.Errorf("Error() = %v, want %q", got.err, tc.want)
				}
			})
		}
	})
	t.Run("I2-13 startup question EOF", func(t *testing.T) {
		_, err := startupPromptYN(strings.NewReader("y"), io.Discard)(ctx, "q ")
		if !errors.Is(err, io.EOF) || err.Error() != "EOF" {
			t.Fatalf("err = %v, want io.EOF reading EOF", err)
		}
		var buf strings.Builder
		if exit := finishCLI(maybeUsageError(err, false), fatalContext{}, &buf); exit != 1 || buf.String() != "golem: the startup question got no answer before input ended\n" {
			t.Errorf("exit %d line %q", exit, buf.String())
		}
	})

	t.Run("I2-16 checkpoint store", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		path, err := checkpointDBPath(testGetenv(file), root)
		if err != nil {
			t.Fatal(err)
		}
		_, inner := openCheckpointStoreAt(ctx, path, root)
		_, err = openCheckpointStore(ctx, testGetenv(file), root)
		if err == nil || inner == nil {
			t.Fatal("the store opened under a file")
		}
		if err.Error() != inner.Error() || !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("Error() = %q, want %q", err, inner)
		}
		if got, want := lineC2(t, fmt.Errorf("golem: checkpoint store: %w", err)), "golem: the checkpoint store at "+dataPathField(path)+" could not be opened (not a directory)\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("I2-17 signing key", func(t *testing.T) {
		open := func(t *testing.T) (root, data, key string, s *checkpointStore) {
			root, data = t.TempDir(), t.TempDir()
			s, err := openCheckpointStore(ctx, testGetenv(data), root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return root, data, filepath.Join(data, "golem", "signing", "agent-ed25519.pem"), s
		}
		for _, tc := range []struct {
			name     string
			sentinel error
			prepare  func(t *testing.T, key string)
			want     func(key string) string
		}{
			{"insecure file", signing.ErrInsecureKeyFile, func(t *testing.T, key string) {
				if _, _, err := signing.LoadOrCreateEd25519(key); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(key, 0o644); err != nil {
					t.Fatal(err)
				}
			}, func(key string) string {
				return "the signing key file " + dataPathField(key) + " has insecure permissions or ownership; chmod 600 it and make sure you own it, then run golem again"
			}},
			{"insecure folder", signing.ErrInsecureKeyDirectory, func(t *testing.T, key string) {
				if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Dir(key), 0o755); err != nil {
					t.Fatal(err)
				}
			}, func(string) string {
				return "the signing key's folder is not a real folder only you can open; chmod 700 it and make sure you own it, then run golem again"
			}},
			{"not a regular file", signing.ErrKeyFileNotRegular, func(t *testing.T, key string) {
				if err := os.MkdirAll(key, 0o700); err != nil {
					t.Fatal(err)
				}
			}, func(key string) string {
				return "the signing key file " + dataPathField(key) + " is not a regular file"
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX modes")
				}
				root, data, key, s := open(t)
				tc.prepare(t, key)
				_, _, err := loadMutationSigning(ctx, testGetenv(data), root, s, nil)
				if !errors.Is(err, tc.sentinel) || !strings.HasPrefix(err.Error(), "golem: signing key: ") {
					t.Fatalf("err = %v, want %v under golem: signing key: ", err, tc.sentinel)
				}
				if got, want := lineC2(t, err), "golem: "+tc.want(key)+"\n"; got != want {
					t.Errorf("line = %q, want %q", got, want)
				}
			})
		}
		orig := loadOrCreateSigningKey
		t.Cleanup(func() { loadOrCreateSigningKey = orig })
		for _, tc := range []struct {
			name  string
			cause error
			want  string
		}{
			{"durability", fmt.Errorf("%w: %w", signing.ErrKeyFileDurability, &fs.PathError{Op: "fsync", Path: hostileMarker, Err: syscall.EIO}),
				"golem could not confirm the signing key was saved durably (input/output error)"},
			{"other", errors.New(hostileMarker + hostileEscape), "the signing key could not be loaded"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root, data, _, s := open(t)
				loadOrCreateSigningKey = func(string) (*signing.Ed25519Signer, bool, error) { return nil, false, tc.cause }
				_, _, err := loadMutationSigning(ctx, testGetenv(data), root, s, nil)
				if !errors.Is(err, tc.cause) || err.Error() != "golem: signing key: "+checkpointDisplayText(tc.cause.Error()) {
					t.Fatalf("err = %v", err)
				}
				line := lineC2(t, err)
				if line != "golem: "+tc.want+"\n" {
					t.Errorf("line = %q, want %q", line, "golem: "+tc.want+"\n")
				}
				assertNoMarker(t, line)
			})
		}
	})
	t.Run("I2-18 mutation history", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		checkpointSQL(t, s.db, `INSERT INTO mutation_receipts (mutation_id,intent_json) VALUES (?, ?)`, "unchecked", `{"x":"`+hostileMarker+`"}`)
		_, _, err = loadMutationSigning(ctx, testGetenv(data), root, s, nil)
		if err == nil || err.Error() != "golem: mutation receipt history invalid or unavailable; writes disabled" {
			t.Fatalf("err = %v", err)
		}
		if got := lineC2(t, err); got != "golem: the checkpoint receipt history could not be verified, so writes are disabled\n" {
			t.Errorf("line = %q", got)
		}
	})
	t.Run("I2-19 recovery", func(t *testing.T) {
		classify := func(t *testing.T, path string) error {
			j, _, _ := newJournalFixture(t)
			beginTestTurn(t, j, "crash")
			if _, err := j.Prepare(testRec(path, "", false)); err != nil {
				t.Fatal(err)
			}
			j.ws.SetScopeGuard(func(string, bool) error {
				return &fs.PathError{Op: "lstat", Path: hostileMarker, Err: syscall.ELOOP}
			})
			err := j.recoverStartup(ctx, func(string) {})
			if err == nil || !errors.Is(err, syscall.ELOOP) || !strings.HasPrefix(err.Error(), "golem: checkpoint recovery cannot classify ") {
				t.Fatalf("err = %v", err)
			}
			return checkpointStepError("checkpoint recovery could not finish", "golem: checkpoint recovery: %w", err)
		}
		for _, tc := range []struct{ name, path, shown string }{
			{"plain", "a\x1b[31m.txt", `a\x1b[31m.txt`},
			{"credential", secretTestValue() + ".txt", withheldPathText},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got, want := lineC2(t, classify(t, tc.path)), "golem: checkpoint recovery could not classify "+tc.shown+" (too many levels of symbolic links)\n"; got != want {
					t.Errorf("line = %q, want %q", got, want)
				}
			})
		}
		t.Run("no intent", func(t *testing.T) {
			j, tools, _ := newJournalFixture(t)
			beginTestTurn(t, j, "crash")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); res.IsError {
				t.Fatal(res.Content)
			}
			checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id = NULL`)
			err := j.recoverStartup(ctx, nil)
			if err == nil || err.Error() != "golem: checkpoint has no verifiable forward intent" {
				t.Fatalf("err = %v", err)
			}
			wrapped := checkpointStepError("checkpoint recovery could not finish", "golem: checkpoint recovery: %w", err)
			if wrapped.Error() != "golem: checkpoint recovery: golem: checkpoint has no verifiable forward intent" {
				t.Errorf("Error() = %q", wrapped)
			}
			if got := lineC2(t, wrapped); got != "golem: an unfinished checkpoint has no verifiable intent, so recovery stopped\n" {
				t.Errorf("line = %q", got)
			}
		})
		t.Run("untyped", func(t *testing.T) {
			wrapped := checkpointStepError("checkpoint recovery could not finish", "golem: checkpoint recovery: %w", fmt.Errorf("%s: %w", hostileMarker, syscall.EIO))
			if got := lineC2(t, wrapped); got != "golem: checkpoint recovery could not finish (input/output error)\n" {
				t.Errorf("line = %q", got)
			}
		})
	})
	t.Run("I2-20 checkpoint state", func(t *testing.T) {
		s, err := openCheckpointStore(ctx, testGetenv(t.TempDir()), t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		_, err = s.countState(ctx, checkpointUndoing)
		if err == nil {
			t.Fatal("a closed store counted")
		}
		wrapped := checkpointStepError("the checkpoint store could not be read", "golem: checkpoint state: %w", err)
		if wrapped.Error() != "golem: checkpoint state: "+err.Error() {
			t.Errorf("Error() = %q", wrapped)
		}
		if got := lineC2(t, wrapped); got != "golem: the checkpoint store could not be read\n" {
			t.Errorf("line = %q", got)
		}
	})
	t.Run("I2-21 scratch", func(t *testing.T) {
		base := map[string]string{"darwin": "/private/tmp", "linux": "/tmp"}[runtime.GOOS]
		if base == "" {
			t.Skip("the scratch base is fixed only on darwin and linux")
		}
		mgr := agenttools.NewBackgroundManager()
		t.Cleanup(mgr.Shutdown)
		_, err := buildExecTools(base, mgr, agenttools.ExecToolsOptions{Scratch: agenttools.ScratchConfig{Enabled: true}})
		if err == nil || !strings.HasPrefix(err.Error(), "golem: build exec tools: tools: scratch temp base ") {
			t.Fatalf("err = %v", err)
		}
		if got, want := lineC2(t, err), "golem: -scratch needs a temporary folder outside the workspace, but "+base+" is inside it; pass a -root that does not contain it, then run golem again\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
		cause := fmt.Errorf("golem: build exec tools: %s", hostileMarker)
		missing := scratchRefusal(cause, t.TempDir(), filepath.Join(t.TempDir(), "missing"))
		if got := lineC2(t, missing); got != "golem: golem could not set up -scratch temporary storage (no such file or directory)\n" || missing.Error() != cause.Error() {
			t.Errorf("missing base: line %q Error() %q", got, missing)
		}
		if other := scratchRefusal(cause, t.TempDir(), t.TempDir()); other != cause {
			t.Errorf("an unrelated failure was retyped: %v", other)
		}
	})
	t.Run("I2-22 observability", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			flag   string
			env    func(t *testing.T, tmp string) map[string]string
			want   func(tmp string, env map[string]string) string
			target error
		}{
			{"trace folder is a file", "-trace", func(t *testing.T, _ string) map[string]string {
				data := t.TempDir()
				if err := os.MkdirAll(filepath.Join(data, "golem"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(data, "golem", "traces"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			}, func(_ string, env map[string]string) string {
				return "the trace folder " + dataPathField(filepath.Join(env["XDG_DATA_HOME"], "golem", "traces")) + " could not be created (not a directory)"
			}, syscall.ENOTDIR},
			{"telemetry data dir unwritable", "-telemetry", func(t *testing.T, _ string) map[string]string {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX modes")
				}
				data := t.TempDir()
				if err := os.Chmod(data, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
				return map[string]string{"XDG_DATA_HOME": data}
			}, func(_ string, env map[string]string) string {
				return "the telemetry folder " + dataPathField(filepath.Join(env["XDG_DATA_HOME"], "golem")) + " could not be created (permission denied)"
			}, syscall.EACCES},
			{"inside the workspace", "-trace", func(t *testing.T, tmp string) map[string]string {
				return map[string]string{"XDG_DATA_HOME": filepath.Join(tmp, "data")}
			}, func(_ string, env map[string]string) string {
				return dataPathField(filepath.Join(env["XDG_DATA_HOME"], "golem", "traces")) + " resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"
			}, pathguard.ErrInsideRoot},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				env := tc.env(t, tmp)
				got := runC2(t, env, append(liveArgs917c(t, tmp), tc.flag)...)
				wantC2(t, got, "golem: observability setup: "+tc.want(tmp, env), 1)
				if got.err == nil || !strings.HasPrefix(got.err.Error(), "golem: observability setup: ") || !errors.Is(got.err, tc.target) {
					t.Errorf("Error() = %v, want it to match %v", got.err, tc.target)
				}
			})
		}
		// newObserv's own data-dir leg, typed as every other store's.
		_, err := newObserv(func(string) string { return "" }, t.TempDir(), true, false, nil)
		if !errors.Is(err, datadir.ErrNoDataDir) {
			t.Fatalf("err = %v, want datadir.ErrNoDataDir", err)
		}
		if got := lineC2(t, withLead("golem: observability setup: ", err)); got != "golem: observability setup: the data directory could not be found; set HOME or XDG_DATA_HOME to an absolute path, then run golem again\n" {
			t.Errorf("line = %q", got)
		}
	})
}

// TestCheckpointOpenKeepsInnerLines: the checkpoint store's open is typed
// only where nothing below it speaks: the lease, a newer schema, an upgrade
// refused, a data path and an interrupted open keep today's lines.
func TestCheckpointOpenKeepsInnerLines(t *testing.T) {
	ctx := context.Background()
	wrap := func(err error) error { return fmt.Errorf("golem: checkpoint store: %w", err) }
	t.Run("lease held", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		_, err = openCheckpointStore(ctx, testGetenv(data), root)
		if !errors.Is(err, errCheckpointLeaseHeld) {
			t.Fatalf("err = %v", err)
		}
		want := "golem: checkpoint store: golem: another golem process holds this workspace's checkpoint store (lock " + s.dbPath + ".lock)"
		if got := lineC2(t, wrap(err)); got != want+"\n" || describeFailure(wrap(err)).recognized() {
			t.Errorf("line = %q, want today's %q", got, want+"\n")
		}
	})
	t.Run("schema too new", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, s.db, "PRAGMA user_version = 99")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = openCheckpointStore(ctx, testGetenv(data), root)
		want := fmt.Sprintf("golem: checkpoint database %s is schema v99; this golem supports up to v%d; upgrade golem to open it\n", displayField(s.dbPath), checkpointSchemaVersion)
		if got := lineC2(t, wrap(err)); got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("upgrade refused", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		getenv := testGetenv(data)
		path := buildV1CheckpointDB(t, getenv, root)
		db, err := memory.OpenHardenedDB(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, db, `UPDATE checkpoints SET state = 'open'`)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = openCheckpointStore(ctx, getenv, root)
		if got, want := lineC2(t, wrap(err)), "golem: the checkpoint database holds unfinished checkpoints from an older golem; finish their recovery or undo with that golem before upgrading\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("no data directory", func(t *testing.T) {
		_, err := openCheckpointStore(ctx, func(string) string { return "" }, t.TempDir())
		if !errors.Is(err, datadir.ErrNoDataDir) {
			t.Fatalf("err = %v", err)
		}
		if got, want := lineC2(t, wrap(err)), "golem: the data directory could not be found; set HOME or XDG_DATA_HOME to an absolute path, then run golem again\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := openCheckpointStore(cancelled, testGetenv(t.TempDir()), t.TempDir())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if got, want := lineC2(t, wrap(err)), "golem: "+strings.TrimPrefix(wrap(err).Error(), "golem: ")+"\n"; got != want || describeFailure(wrap(err)).recognized() {
			t.Errorf("line = %q, want today's %q", got, want)
		}
	})
}

// TestConfigLoadFacts: a models.json that cannot load names the file and
// errno words or its diagnostic, never a value from it, through main and
// every subcommand that loads it; -ollama-url is named when it is the input
// that failed.
func TestConfigLoadFacts(t *testing.T) {
	t.Run("missing -config", func(t *testing.T) {
		tmp := t.TempDir()
		missing := filepath.Join(tmp, "missing.json")
		_, loadErr := config.Load(missing)
		want := "golem: models.json " + cappedQuotedField(missing) + " could not be read (no such file or directory)"
		for _, tc := range []struct {
			args []string
			exit int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			got := runC2(t, nil, append(append(append([]string{}, quiet917c...), "-root", tmp, "-config", missing), tc.args...)...)
			wantC2(t, got, want, tc.exit)
			if got.err == nil || got.err.Error() != "golem: load config "+strconv.Quote(missing)+": "+loadErr.Error() {
				t.Errorf("Error() = %v", got.err)
			}
			if d, ok := config.DiagnosticOf(got.err); !ok || d.Code != config.CodeIO || !errors.Is(got.err, os.ErrNotExist) {
				t.Errorf("DiagnosticOf = %+v %v", d, ok)
			}
		}
	})
	t.Run("GO_LLM_CONFIG empty", func(t *testing.T) {
		tmp := t.TempDir()
		got := runC2(t, map[string]string{"GO_LLM_CONFIG": ""}, append(append([]string{}, quiet917c...), "-root", tmp)...)
		wantC2(t, got, `golem: models.json "": config_discovery_invalid`, 1)
		if got.err == nil || got.err.Error() != "golem: discover config: config: GO_LLM_CONFIG is set but empty" {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("GO_LLM_CONFIG missing", func(t *testing.T) {
		tmp := t.TempDir()
		missing := filepath.Join(tmp, "env.json")
		got := runC2(t, map[string]string{"GO_LLM_CONFIG": missing}, append(append([]string{}, quiet917c...), "-root", tmp)...)
		wantC2(t, got, "golem: models.json "+cappedQuotedField(missing)+" could not be read (no such file or directory)", 1)
	})
	t.Run("malformed base_url", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := filepath.Join(tmp, "models.json")
		body := `{"providers":{"local":{"base_url":"http://user:` + hostileMarker + `@[bad","api_format":"openai-compat"}},` +
			`"models":{"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":["chat"]}},"defaults":{"agent":"agent"}}`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		doc := filepath.Join(tmp, "note.txt")
		if err := os.WriteFile(doc, []byte("note"), 0o600); err != nil {
			t.Fatal(err)
		}
		fact := "models.json " + cappedQuotedField(cfg) + ": provider_endpoint_invalid local"
		for _, tc := range []struct {
			name           string
			args           []string
			stdout, stderr string
		}{
			{"main", append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg), "", "golem: " + fact},
			{"models", []string{"models", "-root", tmp, "-config", cfg}, "", "golem: " + fact},
			{"models -json", []string{"models", "-json", "-root", tmp, "-config", cfg}, "", "golem: " + fact},
			{"index", []string{"index", "-root", tmp, "-config", cfg}, "golem index: setup failed: " + fact, ""},
			{"source add", []string{"source", "add", "-root", tmp, "-config", cfg, doc}, "", "golem: source add failed: " + fact},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runC2(t, nil, tc.args...)
				line := func(s string) string {
					if s == "" {
						return ""
					}
					return s + "\n"
				}
				if got.stdout != line(tc.stdout) || got.stderr != line(tc.stderr) || got.exit != 1 {
					t.Errorf("stdout %q stderr %q exit %d, want %q %q 1", got.stdout, got.stderr, got.exit, line(tc.stdout), line(tc.stderr))
				}
				assertNoMarker(t, got.stdout+got.stderr)
				if d, ok := config.DiagnosticOf(got.err); !ok || d.Code != config.CodeProviderEndpointInvalid {
					t.Errorf("DiagnosticOf = %+v %v", d, ok)
				}
			})
		}
	})
	t.Run("ollama-url", func(t *testing.T) {
		want := "golem: -ollama-url is not a valid server URL; pass the server root, e.g. http://127.0.0.1:11434"
		for _, tc := range []struct {
			name string
			args func(tmp string) []string
		}{
			{"main scheme", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "ftp://x")
			}},
			{"main userinfo", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "http://u:"+hostileMarker+"@127.0.0.1:1")
			}},
			{"models", func(tmp string) []string { return []string{"models", "-root", tmp, "-ollama-url", "ftp://x"} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runC2(t, nil, tc.args(t.TempDir())...)
				wantC2(t, got, want, 1)
				if !errors.Is(got.err, provider.ErrDestinationInvalid) || !strings.HasPrefix(got.err.Error(), "providerbootstrap: ") {
					t.Errorf("Error() = %v", got.err)
				}
			})
		}
		// A configured provider's own invalid base_url is not -ollama-url's.
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"other": {BaseURL: "http://u:p@127.0.0.1:1", APIFormat: "openai-compat"}}}
		_, err := providerbootstrap.Materialize(cfg, "ftp://x", "", "")
		if err == nil || ollamaURLRefusal(err, cfg, "ftp://x") != err {
			t.Errorf("a provider's own invalid base_url was blamed on -ollama-url: %v", err)
		}
		// Materialize's other refusal, which config validation reaches first.
		empty := &config.Config{}
		_, err = providerbootstrap.Materialize(empty, "", "", "")
		if got := lineC2(t, ollamaURLRefusal(err, empty, "")); err == nil || got != "golem: models.json configures no providers\n" {
			t.Errorf("no providers: err %v line %q", err, got)
		}
	})
}

// embeddingCfgC2 is a models.json with an agent and an embedding model on a
// server nothing dials: admission refuses first.
func embeddingCfgC2(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "models.json")
	body := `{"providers":{"local":{"base_url":"http://127.0.0.1:1","api_format":"openai-compat"}},"models":{` +
		`"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":["chat","stream","tool_call"]},` +
		`"embedding":{"name":"qwen3-embedding:8b","provider":"local","type":"embedding","dimensions":768,"capabilities":["embed"]}},` +
		`"defaults":{"agent":"agent","embedding":"embedding"}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAllowDestinationNamesFlag: a malformed -allow-destination names the
// flag and the value's position, never the value, wherever it is parsed.
func TestAllowDestinationNamesFlag(t *testing.T) {
	bad := hostileMarker + "://h"
	form := `-allow-destination value %d is not "<provider>/<base URL>"; pass the provider's name and canonical base URL, e.g. local/http://127.0.0.1:8081`
	_, parseErr := provider.ParseDestinationFlag(bad)
	t.Run("main", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			exit int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			tmp := t.TempDir()
			args := append(append(append([]string{}, quiet917c...), "-root", tmp, "-allow-destination", "local/http://127.0.0.1:8081", "-allow-destination", bad), tc.args...)
			got := runC2(t, nil, args...)
			wantC2(t, got, "golem: "+fmt.Sprintf(form, 2), tc.exit)
			if got.err == nil || got.err.Error() != "golem: -allow-destination: "+parseErr.Error() || !errors.Is(got.err, provider.ErrDestinationInvalid) {
				t.Errorf("Error() = %v", got.err)
			}
		}
	})
	t.Run("models", func(t *testing.T) {
		got := runC2(t, nil, "models", "-root", t.TempDir(), "-allow-destination", bad)
		wantC2(t, got, "golem: "+fmt.Sprintf(form, 1), 1)
	})
	t.Run("index", func(t *testing.T) {
		got := runC2(t, nil, "index", "-root", t.TempDir(), "-config", embeddingCfgC2(t), "-allow-destination", bad)
		if want := "golem index: setup failed: " + fmt.Sprintf(form, 1) + "\n"; got.stdout != want || got.stderr != "" || got.exit != 1 {
			t.Errorf("stdout %q stderr %q exit %d, want %q", got.stdout, got.stderr, got.exit, want)
		}
		assertNoMarker(t, got.stdout+got.stderr)
	})
	t.Run("source add", func(t *testing.T) {
		tmp := t.TempDir()
		doc := filepath.Join(tmp, "note.txt")
		if err := os.WriteFile(doc, []byte("note"), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, nil, "source", "add", "-root", tmp, "-config", embeddingCfgC2(t), "-allow-destination", bad, doc)
		if want := "golem: source add failed: " + fmt.Sprintf(form, 1) + "\n"; got.stderr != want || got.exit != 1 {
			t.Errorf("stderr %q exit %d, want %q", got.stderr, got.exit, want)
		}
		assertNoMarker(t, got.stdout+got.stderr)
	})
}

// TestDeferredCloseIsLifecycle: a checkpoint store that fails to close is a
// lifecycle fact after whatever else failed, and the whole line when nothing
// else did; Error() and the chain are the join's, as before.
func TestDeferredCloseIsLifecycle(t *testing.T) {
	const closed = "the checkpoint store did not close cleanly"
	if checkpointClosed(nil) != nil || errors.Join(nil, checkpointClosed(nil)) != nil {
		t.Fatal("a clean close was typed")
	}
	runClose := func(t *testing.T, stop error) error {
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		return run([]string{"-config", configPath, "-root", root, "-allow-write", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index"}, stdin, stdout, stderr, runHooks{
			afterCheckpointOpen: func(store *checkpointStore) error {
				if err := store.lease.file.Close(); err != nil {
					t.Fatalf("close checkpoint lease early: %v", err)
				}
				return stop
			},
		})
	}
	t.Run("untyped setup error", func(t *testing.T) {
		stop := errors.New(hostileMarker)
		err := runClose(t, stop)
		if !errors.Is(err, stop) || !errors.Is(err, os.ErrClosed) || !strings.HasPrefix(err.Error(), stop.Error()+"\n") {
			t.Fatalf("err = %v", err)
		}
		if ce := (*checkpointCloseError)(nil); !errors.As(err, &ce) {
			t.Errorf("the close is not typed: %v", err)
		}
		v := describeFailure(err)
		if got := v.line("golem stopped"); got != "golem stopped; "+closed || v.recognized() {
			t.Errorf("line = %q (recognized %v)", got, v.recognized())
		}
	})
	t.Run("typed setup error", func(t *testing.T) {
		err := runClose(t, golemText("golem: the setup step refused"))
		if got, want := lineC2(t, err), "golem: the setup step refused; "+closed+"\n"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("close alone", func(t *testing.T) {
		err := runClose(t, nil)
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("err = %v, want the close failure alone", err)
		}
		if got := describeFailure(err).line("golem stopped"); got != "golem stopped; "+closed {
			t.Errorf("line = %q", got)
		}
	})
}

// TestConsultantsConfigLine: a consultants.json that does not load names the
// file (its path when -consultants-config typed it), the entry and the rule
// consult names, or errno words, then the repair; never a value from it.
func TestConsultantsConfigLine(t *testing.T) {
	const repair = "; fix consultants.json, or remove it to turn /consult off"
	invalid := `{"version":1,"consultants":[{"name":"c","adapter":"` + hostileMarker + `"}]}`
	t.Run("relative", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			exit int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			tmp := t.TempDir()
			got := runC2(t, nil, append(append(liveArgs917c(t, tmp), "-consultants-config", "rel.json"), tc.args...)...)
			wantC2(t, got, `golem: consultants.json "rel.json": config path must be absolute`+repair, tc.exit)
			if got.err == nil || got.err.Error() != "consult: config path must be absolute" {
				t.Errorf("Error() = %v", got.err)
			}
		}
	})
	t.Run("missing", func(t *testing.T) {
		tmp := t.TempDir()
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-consultants-config", "/nonexistent-917c/consultants.json")...)
		wantC2(t, got, `golem: consultants.json "/nonexistent-917c/consultants.json" could not be read (no such file or directory)`+repair, 1)
	})
	t.Run("invalid entry", func(t *testing.T) {
		tmp := t.TempDir()
		p := filepath.Join(tmp, "consultants.json")
		if err := os.WriteFile(p, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-consultants-config", p)...)
		wantC2(t, got, "golem: consultants.json "+cappedQuotedField(p)+" entry 1: unsupported adapter (want claude or codex)"+repair, 1)
		if got.err == nil || got.err.Error() != `consult: consultant 0: unsupported adapter "`+hostileMarker+`"` {
			t.Errorf("Error() = %v", got.err)
		}
	})
	t.Run("default file", func(t *testing.T) {
		tmp := t.TempDir()
		home := t.TempDir()
		env := map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "config")}
		for k, v := range env {
			t.Setenv(k, v)
		}
		p, err := consult.DefaultPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, env, liveArgs917c(t, tmp)...)
		wantC2(t, got, "golem: consultants.json entry 1: unsupported adapter (want claude or codex)"+repair, 1)
	})
}
