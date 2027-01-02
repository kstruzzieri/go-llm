package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/consult"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/secretscan/secrettest"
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
			want: `golem: unknown command (did you mean "audit", "credentials", "destinations", "index", "models", "ops", "source", "use", "workbench", or "mcp"?)`},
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
		{id: "I1-12 sandbox-read-root needs native", args: []string{"-sandbox-read-root", "/x"}, exit: 1,
			want: "golem: -sandbox-read-root requires -sandbox seatbelt or -sandbox bwrap"},
		{id: "I1-12 sandbox-developer-dir needs seatbelt", args: []string{"-sandbox", "bwrap", "-sandbox-developer-dir"}, exit: 1,
			want: "golem: -sandbox-developer-dir requires -sandbox seatbelt"},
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
		{id: "I1-25 plan with p", args: []string{"-plan", "x", "-p", "hi"}, exit: 1,
			want: "golem: -plan (task mode) is incompatible with -p (one-shot)"},
		{id: "I1-25 goal with p", args: []string{"-goal", "g", "-p", "hi"}, exit: 1,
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
		{id: "I1-38 mcp-tools 129 names", args: []string{"-mcp-stdio", "fs=x", "-mcp-tools", "fs=" + strings.TrimSuffix(strings.Repeat("t,", 129), ",")}, exit: 1,
			want: "golem: -mcp-tools #1: more than 128 names"},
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

// TestFlagValuesCapped: a user-typed -think, -output-format or -base-url
// value is escaped and capped, the rest of the line prints whole, and Error()
// keeps the whole value as it was spelled.
func TestFlagValuesCapped(t *testing.T) {
	value := hostileMarker + hostileEscape + strings.Repeat("x", 300)
	longURL := "http://127.0.0.1:1/llm" + strings.Repeat("x", 300) + "?q=1"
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
	// Error() is unchanged: the whole value, quoted with %q, or the whole
	// display form of the URL.
	_, err := parseOutputFormat(value)
	if want := "golem: invalid -output-format " + strconv.Quote(value) + " (want text, json, or stream-json)"; err == nil || err.Error() != want {
		t.Errorf("-output-format Error() = %v\nwant %q", err, want)
	}
	_, err = parseFlags([]string{"-think", value})
	if want := "golem: invalid -think " + strconv.Quote(strings.ToLower(value)) + " (want off, on, low, medium, or high)"; err == nil || err.Error() != want {
		t.Errorf("-think Error() = %v\nwant %q", err, want)
	}
	_, err = validateBaseURLOverride(longURL, "-base-url")
	if want := `golem: -base-url: URL "http://127.0.0.1:1/llm` + strings.Repeat("x", 300) +
		`" (query and fragment not shown) must not carry a query or fragment (server root only, e.g. http://127.0.0.1:8081)`; err == nil || err.Error() != want {
		t.Errorf("-base-url Error() = %v\nwant %q", err, want)
	}
	if got, want := lineC2(t, err), `golem: -base-url: URL "http://127.0.0.1:1/llm`+strings.Repeat("x", 100-len("http://127.0.0.1:1/llm")-1)+
		`…" (query and fragment not shown) must not carry a query or fragment (server root only, e.g. http://127.0.0.1:8081)`+"\n"; got != want {
		t.Errorf("-base-url line = %q\nwant         %q", got, want)
	}
}

// TestEmptyPromptBothSites: -p "" and -p - with empty stdin print one line
// and exit 2. validateFlags' refusal is opaque golem text, as its
// fmt.Errorf was; runCLI's one usage wrapper gives exit 2 in every mode
// that reaches it (#917 I3).
func TestEmptyPromptBothSites(t *testing.T) {
	tmp := t.TempDir()
	base := []string{"-config", filepath.Join(tmp, "missing.json"), "-root", tmp}
	want := "golem: -p requires a non-empty prompt\n"
	for _, tc := range []struct {
		mode []string
		exit int
	}{
		{nil, 2},
		{[]string{"-output-format", "json"}, 2},
		{[]string{"-output-format", "stream-json"}, 2},
		{[]string{"-goal", "x"}, 1}, // #934: AgentFlow modes veto headless exit 2
	} {
		stderr, exit, recognized := fatalRun917c(t, nil, append(append(append([]string{}, base...), tc.mode...), "-p", "")...)
		if stderr != want || exit != tc.exit || !recognized {
			t.Errorf(`-p "" %q: stderr %q exit %d (want %d) recognized %v`, tc.mode, stderr, exit, tc.exit, recognized)
		}
	}
	err := validateFlags(flags{promptSet: true, prompt: ""})
	if ue := (*usageError)(nil); errors.As(err, &ue) || errors.Unwrap(err) != nil || err.Error() != "golem: -p requires a non-empty prompt" {
		t.Errorf("validateFlags = %#v, want opaque golem text", err)
	}
	var fc fatalContext
	cliErr := runCLI(&fc, append(append([]string{}, base...), "-p", ""), nil, nil, nil)
	if ue := (*usageError)(nil); !errors.As(cliErr, &ue) || errors.Unwrap(cliErr) == nil || errors.As(errors.Unwrap(cliErr), &ue) {
		t.Errorf("runCLI = %#v, want one usage wrapper over the validator's error", cliErr)
	}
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
		resolved, err := filepath.EvalSymlinks(file)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("golem: root %q is not a directory", resolved); got.err == nil || got.err.Error() != want {
			t.Errorf("Error() = %v\nwant      %q", got.err, want)
		}
	})

	t.Run("I2-02 sandbox-read-root", func(t *testing.T) {
		_, canonErr := agenttools.CanonicalToolchainRoot("/nonexistent-917c")
		want := `golem: -sandbox-read-root "/nonexistent-917c" is not usable as a toolchain root (no such file or directory); pass a toolchain directory outside the workspace and golem's data stores`
		for _, tc := range []struct {
			extra []string
			exit  int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			got := runC2(t, nil, quiet(t.TempDir(), append([]string{"-sandbox", "seatbelt", "-sandbox-read-root", "/nonexistent-917c"}, tc.extra...)...)...)
			wantC2(t, got, want, tc.exit)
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
	// roleFacts fallback branch (#934): role exists in models.json, but its
	// fallbacks cannot be resolved (e.g. cycle or missing fallback target).
	t.Run("I2-08 I2-09 roleFacts fallbacks", func(t *testing.T) {
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"}},
			Models: map[string]config.ModelConfig{
				"coding":  {Name: "m", Provider: "local", Fallbacks: []string{"missing-fb"}},
				"explore": {Name: "m", Provider: "local", Fallbacks: []string{"explore"}},
			},
		}
		for _, tc := range []struct {
			name string
			err  func() error
			want string
		}{
			{"delegate", func() error { _, err := resolveDelegateChain(cfg, "coding"); return err },
				`golem: -delegate-role "coding"'s fallbacks could not be resolved in models.json; check that role's fallbacks in models.json`},
			{"dispatch", func() error {
				_, err := resolveDispatchChain(cfg, "explore", providerbootstrap.PlannedRoute{})
				return err
			}, `golem: -dispatch-role "explore"'s fallbacks could not be resolved in models.json; check that role's fallbacks in models.json`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.err()
				if err == nil {
					t.Fatal("expected error for broken role fallback")
				}
				if got := lineC2(t, err); got != tc.want+"\n" {
					t.Errorf("line = %q, want %q", got, tc.want+"\n")
				}
				if !describeFailure(err).recognized() {
					t.Error("main's line is not golem's words")
				}
			})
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

	// I2-16 runs through main's own -allow-write wrapper and writer
	// (ledger 63): the data directory's golem folder is a file.
	t.Run("I2-16 checkpoint store", func(t *testing.T) {
		tmp, data := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		path, err := checkpointDBPath(testGetenv(data), tmp)
		if err != nil {
			t.Fatal(err)
		}
		got := runC2(t, map[string]string{"XDG_DATA_HOME": data}, append(liveArgs917c(t, tmp), "-allow-write")...)
		wantC2(t, got, "golem: the checkpoint store at "+dataPathFact(path)+" could not be opened (not a directory)", 1)
		resolvedData, err := filepath.EvalSymlinks(data)
		if err != nil {
			t.Fatal(err)
		}
		wantDir := filepath.Join(resolvedData, "golem", "checkpoints")
		if want := fmt.Sprintf("golem: checkpoint store: golem: resolve checkpoint db %q: sqlitedsn: resolve %q: lstat %s: not a directory", path, path, wantDir); got.err == nil || got.err.Error() != want || !errors.Is(got.err, syscall.ENOTDIR) {
			t.Errorf("Error() = %v\nwant      %q", got.err, want)
		}
		// Corrupt (not-a-database) checkpoint DB (#934): names SQLite's
		// not-a-database cause without suggesting a move-aside repair.
		t.Run("corrupt database", func(t *testing.T) {
			root, cdata := t.TempDir(), t.TempDir()
			dbPath, err := checkpointDBPath(testGetenv(cdata), root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dbPath, []byte("not a sqlite database "+hostileMarker), 0o600); err != nil {
				t.Fatal(err)
			}
			got := runC2(t, map[string]string{"XDG_DATA_HOME": cdata}, append(liveArgs917c(t, root), "-allow-write")...)
			wantC2(t, got, "golem: the checkpoint store at "+dataPathFact(dbPath)+" could not be opened (file is not a database)", 1)
			if strings.Contains(got.stderr, "move") || strings.Contains(got.stderr, "delete") || strings.Contains(got.stderr, "remove") {
				t.Errorf("corrupt checkpoint DB line must not prescribe a move-aside repair: %q", got.stderr)
			}
		})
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
				return "the signing key file " + dataPathFact(key) + " has insecure permissions or ownership; chmod 600 it and make sure you own it, then run golem again"
			}},
			{"insecure folder", signing.ErrInsecureKeyDirectory, func(t *testing.T, key string) {
				if err := os.MkdirAll(filepath.Dir(key), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(filepath.Dir(key), 0o755); err != nil {
					t.Fatal(err)
				}
			}, func(string) string {
				return "the signing key's folder could not be verified as a real folder only you can open; " +
					"check that the signing-key folder is a real directory you own that only you can open, then run golem again"
			}},
			// A link to an owner-only folder: a chmod would change the
			// target and leave golem refusing the link (#917 I2).
			{"folder is a link", signing.ErrInsecureKeyDirectory, func(t *testing.T, key string) {
				target := t.TempDir()
				if err := os.Chmod(target, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(filepath.Dir(key)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Dir(key)); err != nil {
					t.Fatal(err)
				}
			}, func(string) string {
				return "the signing key's folder could not be verified as a real folder only you can open; " +
					"check that the signing-key folder is a real directory you own that only you can open, then run golem again"
			}},
			{"not a regular file", signing.ErrKeyFileNotRegular, func(t *testing.T, key string) {
				if err := os.MkdirAll(key, 0o700); err != nil {
					t.Fatal(err)
				}
			}, func(key string) string {
				return "the signing key file " + dataPathFact(key) + " could not be verified as a regular file; check that it is a regular file you own, not a link, then run golem again"
			}},
			{"key file is a link", signing.ErrKeyFileNotRegular, func(t *testing.T, key string) {
				dir := t.TempDir()
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(dir, "key.pem")
				if _, _, err := signing.LoadOrCreateEd25519(target); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, key); err != nil {
					t.Fatal(err)
				}
			}, func(key string) string {
				return "the signing key file " + dataPathFact(key) + " could not be verified as a regular file; check that it is a regular file you own, not a link, then run golem again"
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
				// Signing-link rows also run end to end through startup with
				// -allow-write (#934), not just the loadMutationSigning producer.
				if tc.name == "folder is a link" || tc.name == "key file is a link" {
					if err := s.Close(); err != nil {
						t.Fatal(err)
					}
					got := runC2(t, map[string]string{"XDG_DATA_HOME": data}, append(liveArgs917c(t, root), "-allow-write")...)
					wantC2(t, got, "golem: "+tc.want(key), 1)
					if !errors.Is(got.err, tc.sentinel) || !strings.HasPrefix(got.err.Error(), "golem: signing key: ") {
						t.Errorf("startup err = %v, want %v under golem: signing key: ", got.err, tc.sentinel)
					}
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
			root, data := t.TempDir(), t.TempDir()
			s, err := openCheckpointStore(ctx, testGetenv(data), root)
			if err != nil {
				t.Fatal(err)
			}
			tools, j, err := buildWriteTools(root, s, testGetenv(data), nil)
			if err != nil {
				_ = s.Close()
				t.Fatal(err)
			}
			beginTestTurn(t, j, "crash")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); res.IsError {
				_ = s.Close()
				t.Fatal(res.Content)
			}
			checkpointSQL(t, s.db, `UPDATE checkpoint_files SET forward_mutation_id = NULL`)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			// Run through real startup with -allow-write (#934), not a hand-built wrapper.
			got := runC2(t, map[string]string{"XDG_DATA_HOME": data}, append(liveArgs917c(t, root), "-allow-write")...)
			wantC2(t, got, "golem: an unfinished checkpoint has no verifiable intent, so recovery stopped", 1)
			if got.err == nil || got.err.Error() != "golem: checkpoint recovery: golem: checkpoint has no verifiable forward intent" {
				t.Errorf("Error() = %v", got.err)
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
		missing := scratchRefusal(cause, t.TempDir(), filepath.Join(t.TempDir(), "missing"), false, runtime.GOOS)
		if got := lineC2(t, missing); got != "golem: golem could not set up -scratch temporary storage (no such file or directory)\n" || missing.Error() != cause.Error() {
			t.Errorf("missing base: line %q Error() %q", got, missing)
		}
		if other := scratchRefusal(cause, t.TempDir(), t.TempDir(), false, runtime.GOOS); other != cause {
			t.Errorf("an unrelated failure was retyped: %v", other)
		}
		for _, goos := range []string{"linux", "android", "darwin", "ios"} {
			if other := scratchRefusal(cause, t.TempDir(), t.TempDir(), true, goos); other != cause {
				t.Errorf("promotion on %s, which has it, was retyped: %v", goos, other)
			}
		}
		// On a platform without promotion, a failure from the factory's
		// earlier steps keeps its old handling (#917 NB3): the factory's
		// real workspace refusal, read as it came back even once the root
		// exists, and the sandbox root policy.
		missingRoot := filepath.Join(t.TempDir(), "root")
		_, ferr := agenttools.NewExecToolsWithBackgroundOptions(missingRoot, mgr, agenttools.ExecToolsOptions{Scratch: agenttools.ScratchConfig{Enabled: true}})
		if ferr == nil {
			t.Fatal("the factory built tools over a missing root")
		}
		if err := os.Mkdir(missingRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		workspace := fmt.Errorf("golem: build exec tools: %w", ferr)
		if other := scratchRefusal(workspace, missingRoot, t.TempDir(), true, "windows"); other != workspace {
			t.Errorf("a workspace failure was retyped as promotion: %v", other)
		}
		policy := fmt.Errorf("golem: build exec tools: %w", fmt.Errorf("tools: build exec tools: %w: %s", agenttools.ErrSandboxPolicy, hostileMarker))
		if other := scratchRefusal(policy, t.TempDir(), t.TempDir(), true, "windows"); other != policy {
			t.Errorf("a sandbox root policy failure was retyped as promotion: %v", other)
		}
		// Promotion on a platform without it (#917 I11): agent/tools' own
		// refusal, worded with what golem knows.
		unsupported := fmt.Errorf("golem: build exec tools: %w", errors.New("tools: scratch promotion is unsupported on this platform; construct without a promotion journal (S5)"))
		got := scratchRefusal(unsupported, t.TempDir(), t.TempDir(), true, "windows")
		if line := lineC2(t, got); line != "golem: -scratch with -allow-write promotes artifacts, which golem does not support on windows; "+
			"scratch capture works without -allow-write: drop it, or drop -scratch, then run golem again\n" {
			t.Errorf("unsupported promotion: line %q", line)
		}
		if got.Error() != unsupported.Error() || errors.Unwrap(got) != unsupported || exitCodeFor(got) != 1 {
			t.Errorf("unsupported promotion: Error() %q, exit %d", got, exitCodeFor(got))
		}
	})
	t.Run("I2-22 observability", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			flag   string
			env    func(t *testing.T, tmp string) map[string]string
			want   func(tmp string, env map[string]string) string
			target error
			text   func(t *testing.T, tmp string, env map[string]string) string // the whole original Error()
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
				return "the trace folder " + dataPathFact(filepath.Join(env["XDG_DATA_HOME"], "golem", "traces")) + " could not be created (not a directory)"
			}, syscall.ENOTDIR, func(_ *testing.T, _ string, env map[string]string) string {
				return "golem: observability setup: golem: create trace dir: mkdir " + filepath.Join(env["XDG_DATA_HOME"], "golem", "traces") + ": not a directory"
			}},
			{"telemetry data dir unwritable", "-telemetry", func(t *testing.T, _ string) map[string]string {
				if runtime.GOOS == "windows" || os.Geteuid() == 0 {
					t.Skip("needs POSIX modes that bind the current user")
				}
				data := t.TempDir()
				if err := os.Chmod(data, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(data, 0o700) })
				return map[string]string{"XDG_DATA_HOME": data}
			}, func(_ string, env map[string]string) string {
				return "the telemetry folder " + dataPathFact(filepath.Join(env["XDG_DATA_HOME"], "golem")) + " could not be created (permission denied)"
			}, syscall.EACCES, func(_ *testing.T, _ string, env map[string]string) string {
				return "golem: observability setup: golem: create telemetry dir: mkdir " + filepath.Join(env["XDG_DATA_HOME"], "golem") + ": permission denied"
			}},
			{"inside the workspace", "-trace", func(t *testing.T, tmp string) map[string]string {
				return map[string]string{"XDG_DATA_HOME": filepath.Join(tmp, "data")}
			}, func(_ string, env map[string]string) string {
				return dataPathFact(filepath.Join(env["XDG_DATA_HOME"], "golem", "traces")) + " resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"
			}, pathguard.ErrInsideRoot, func(t *testing.T, tmp string, _ map[string]string) string {
				resolved, err := filepath.EvalSymlinks(tmp)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("golem: observability setup: pathguard: data path %q must be outside root %q", filepath.Join(resolved, "data", "golem", "traces"), resolved)
			}},
			// -telemetry alone: the file, not the trace folder, is named.
			{"telemetry inside the workspace", "-telemetry", func(t *testing.T, tmp string) map[string]string {
				return map[string]string{"XDG_DATA_HOME": filepath.Join(tmp, "data")}
			}, func(_ string, env map[string]string) string {
				return dataPathFact(filepath.Join(env["XDG_DATA_HOME"], "golem", "telemetry.jsonl")) + " resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"
			}, pathguard.ErrInsideRoot, func(t *testing.T, tmp string, _ map[string]string) string {
				resolved, err := filepath.EvalSymlinks(tmp)
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("golem: observability setup: pathguard: data path %q must be outside root %q", filepath.Join(resolved, "data", "golem", "telemetry.jsonl"), resolved)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tmp := t.TempDir()
				env := tc.env(t, tmp)
				got := runC2(t, env, append(liveArgs917c(t, tmp), tc.flag)...)
				wantC2(t, got, "golem: observability setup: "+tc.want(tmp, env), 1)
				if got.err == nil || got.err.Error() != tc.text(t, tmp, env) || !errors.Is(got.err, tc.target) {
					t.Errorf("Error() = %v\nwant      %q matching %v", got.err, tc.text(t, tmp, env), tc.target)
				}
				if dp := (*dataPathError)(nil); errors.As(got.err, &dp) {
					t.Errorf("errors.As(*dataPathError) = true: the boundary added a node")
				}
			})
		}
		// newObserv returns its data-directory and workspace refusals bare,
		// as before #917; main's boundary words them (#917 I3).
		_, err := newObserv(func(string) string { return "" }, t.TempDir(), true, false, nil)
		if !errors.Is(err, datadir.ErrNoDataDir) {
			t.Fatalf("err = %v, want datadir.ErrNoDataDir", err)
		}
		if dp := (*dataPathError)(nil); errors.As(err, &dp) {
			t.Errorf("newObserv's error matches *dataPathError")
		}
		root := t.TempDir()
		_, inside := newObserv(testGetenv(filepath.Join(root, "data")), root, false, true, nil)
		if dp := (*dataPathError)(nil); !errors.Is(inside, pathguard.ErrInsideRoot) || errors.As(inside, &dp) {
			t.Errorf("newObserv inside the workspace = %#v, want the bare pathguard refusal", inside)
		}
		boundary := observSetupError(err, "")
		if got := lineC2(t, boundary); got != "golem: observability setup: the data directory could not be found; set HOME or XDG_DATA_HOME to an absolute path, then run golem again\n" {
			t.Errorf("line = %q", got)
		}
		if boundary.Error() != "golem: observability setup: "+err.Error() || errors.Unwrap(boundary) != err {
			t.Errorf("boundary = %q unwrapping to %v, want one wrapper over %v", boundary, errors.Unwrap(boundary), err)
		}
		// Recording the failed path at check time (#934): removing/swapping a
		// symlink between newObservChecked and observSetupError must still name
		// the path that failed the check.
		t.Run("records failed path at check time", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("symlinks")
			}
			ws := t.TempDir()
			data := t.TempDir()
			golemDir := filepath.Join(data, "golem")
			if err := os.MkdirAll(golemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			traceLink := filepath.Join(golemDir, "traces")
			if err := os.Symlink(ws, traceLink); err != nil {
				t.Fatal(err)
			}
			_, failedPath, cerr := newObservChecked(testGetenv(data), ws, true, true, nil)
			if !errors.Is(cerr, pathguard.ErrInsideRoot) || failedPath != traceLink {
				t.Fatalf("newObservChecked = (%q, %v), want (%q, ErrInsideRoot)", failedPath, cerr, traceLink)
			}
			// Remove the offending symlink before formatting: observSetupError
			// must still report traces, never re-check and switch to telemetry.jsonl.
			if err := os.Remove(traceLink); err != nil {
				t.Fatal(err)
			}
			got := lineC2(t, observSetupError(cerr, failedPath))
			want := "golem: observability setup: " + dataPathFact(traceLink) + " resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again\n"
			if got != want {
				t.Errorf("line = %q, want %q", got, want)
			}
		})
	})
}

// TestCheckpointOpenKeepsInnerLines: the checkpoint store's open is typed
// only where nothing below it speaks: the lease (its lock file), a newer
// schema, an upgrade refused and a data path read their own lines, and an
// interrupted open reads "interrupted".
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
		if want := "golem: another golem process holds this workspace's checkpoint store (lock " + s.dbPath + ".lock)"; err.Error() != want {
			t.Errorf("Error() = %q, want %q", err.Error(), want)
		}
		if errors.Unwrap(err) != errCheckpointLeaseHeld {
			t.Errorf("err unwraps to %v, want the lease sentinel", errors.Unwrap(err))
		}
		want := "golem: another golem process holds this workspace's checkpoint store (lock " + dataPathFact(s.dbPath+".lock") + ")\n"
		if got := lineC2(t, wrap(err)); got != want || !describeFailure(wrap(err)).recognized() {
			t.Errorf("line = %q, want %q", got, want)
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
		want := fmt.Sprintf("golem: checkpoint database %s is schema v99; this golem supports up to v%d; upgrade golem to open it\n", dataPathFact(s.dbPath), checkpointSchemaVersion)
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
		if got := lineC2(t, wrap(err)); got != "golem: interrupted\n" || describeFailure(wrap(err)).recognized() {
			t.Errorf("line = %q, want golem: interrupted", got)
		}
	})
}

// TestConfigLoadFacts: a models.json that cannot load names the file and
// errno words or its diagnostic, never a value from it, through main and
// every subcommand that loads it; -ollama-url is named when it is the input
// that failed.
func TestConfigLoadFacts(t *testing.T) {
	t.Run("diagnostic subjects and JSON decoding", func(t *testing.T) {
		const providers = `"providers":{"local":{"base_url":"http://127.0.0.1:1"}}`
		for _, tc := range []struct {
			name, body, want, code string
		}{
			{"unknown explicit provider", `{` + providers + `,"models":{"writer":{"name":"m","type":"dense","provider":"` + hostileMarker + `"}}}`,
				"role writer refers to an unknown provider", "provider_not_found writer"},
			{"missing implicit provider", `{` + providers + `,"models":{"writer":{"name":"m","type":"dense"}}}`,
				"role writer refers to an unknown provider", "provider_not_found writer"},
			{"unknown default role", `{` + providers + `,"golem":{"dispatch_role":"writer"}}`,
				"defaults refer to unknown role writer", "defaults_invalid writer"},
			{"wrong type", `{"providers":[]}`, "a configuration value has the wrong type", "parse_error"},
			{"invalid duration", `{"providers":{"local":{"timeout":"` + hostileMarker + `"}}}`,
				"a configuration value could not be decoded", "parse_error"},
			{"invalid syntax", `{"providers":`, "invalid JSON", "parse_error"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "models.json")
				if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
				got := runC2(t, nil, "ops", "-config", path)
				const lead = "golem ops: models.json not loaded: "
				wantC2(t, got, "golem: "+lead+tc.want, 1)
				if got.stdout != "" || got.err == nil || got.err.Error() != lead+tc.code {
					t.Errorf("stdout = %q, error = %v, want empty stdout and %q", got.stdout, got.err, lead+tc.code)
				}
			})
		}
		d := config.Diagnostic{Code: config.CodeProviderNotFound, SubjectKind: config.SubjectProvider, Subject: "local"}
		if got := configDiagnosticSentence(d, nil); got != "unknown provider local" {
			t.Errorf("provider subject = %q", got)
		}
	})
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
		// No file was named, so the line names the variable and its repair.
		const repair = "unset it, or set it to a models.json path"
		wantC2(t, got, "golem: GO_LLM_CONFIG is set but empty; "+repair, 1)
		if got.err == nil || got.err.Error() != "golem: discover config: config: GO_LLM_CONFIG is set but empty" {
			t.Errorf("Error() = %v", got.err)
		}
		// golem ops reads the same diagnostic: its line says the same, and
		// its Error() keeps the code.
		ops := opsLoadError("golem ops", got.err)
		if line := lineC2(t, ops); line != "golem: golem ops: models.json not loaded: GO_LLM_CONFIG is set but empty; "+repair+"\n" {
			t.Errorf("ops line = %q", line)
		}
		if ops.Error() != "golem ops: models.json not loaded: config_discovery_invalid" {
			t.Errorf("ops Error() = %q", ops)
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
		fact := "models.json " + cappedQuotedField(cfg) + ": provider local has an invalid base_url"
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
			{"ops", []string{"ops", "-config", cfg}, "", "golem: golem ops: models.json not loaded: provider local has an invalid base_url"},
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
				if tc.name == "ops" {
					if want := "golem ops: models.json not loaded: provider_endpoint_invalid local"; got.err == nil || got.err.Error() != want {
						t.Errorf("Error() = %v, want %q", got.err, want)
					}
					return
				}
				if d, ok := config.DiagnosticOf(got.err); !ok || d.Code != config.CodeProviderEndpointInvalid {
					t.Errorf("DiagnosticOf = %+v %v", d, ok)
				}
			})
		}
	})
	// A models.json that is not UTF-8 (#899) is refused as parse_error. golem
	// shows no parser text, so every command's line names the first bad
	// byte's offset and the repair, and never the bytes or the value around
	// them. Another parse_error gets no such remedy.
	t.Run("invalid UTF-8", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := filepath.Join(tmp, "models.json")
		body := `{"providers":{"local":{"base_url":"http://127.0.0.1:1","api_format":"openai-compat"}},` +
			`"models":{"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":["chat"],` +
			`"description":"caf` + "\xe9 " + hostileMarker + `"}},"defaults":{"agent":"agent"}}`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		doc := filepath.Join(tmp, "note.txt")
		if err := os.WriteFile(doc, []byte("note"), 0o600); err != nil {
			t.Fatal(err)
		}
		remedy := "not valid UTF-8 at byte offset " + strconv.Itoa(strings.Index(body, "\xe9")) + "; fix that byte or save the file as UTF-8"
		fact := "models.json " + cappedQuotedField(cfg) + ": invalid JSON; " + remedy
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
			{"ops", []string{"ops", "-config", cfg}, "", "golem: golem ops: models.json not loaded: invalid JSON; " + remedy},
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
				if tc.name == "ops" { // ops keeps only golem's words: no config chain
					if want := "golem ops: models.json not loaded: parse_error; " + remedy; got.err == nil || got.err.Error() != want {
						t.Errorf("Error() = %v, want %q", got.err, want)
					}
					return
				}
				if d, ok := config.DiagnosticOf(got.err); !ok || d.Code != config.CodeParseError || !strings.Contains(got.err.Error(), "invalid UTF-8 at byte offset") {
					t.Errorf("DiagnosticOf = %+v %v, err = %v", d, ok, got.err)
				}
			})
		}
		t.Run("syntax error gets no UTF-8 remedy", func(t *testing.T) {
			if err := os.WriteFile(cfg, []byte(`{"providers":`), 0o600); err != nil {
				t.Fatal(err)
			}
			got := runC2(t, nil, append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg)...)
			wantC2(t, got, "golem: models.json "+cappedQuotedField(cfg)+": invalid JSON", 1)
		})
	})
	// A provider name config lets through: no control or format runes, but
	// a line separator. One human projection cleans it for every writer;
	// Error() and the diagnostic keep it (#917 I5, ledger 58).
	t.Run("provider name with a line separator", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := filepath.Join(tmp, "models.json")
		// The subject fits config's 64-byte limit, but rendering every separator
		// as six ASCII characters takes the field past the 100-rune console cap.
		name := "a" + strings.Repeat("\u2028", 21)
		shown := "a" + strings.Repeat(`\u2028`, 16) + "…"
		body := `{"providers":{"` + name + `":{"base_url":"http://[bad","api_format":"openai-compat"}},` +
			`"models":{"agent":{"name":"agent-model","provider":"` + name + `","type":"dense","context_window":32768,"capabilities":["chat"]}},"defaults":{"agent":"agent"}}`
		if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name, line, text string
			args             []string
		}{
			{"main", "golem: models.json " + cappedQuotedField(cfg) + ": provider " + shown + " has an invalid base_url", "",
				append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg)},
			{"ops", "golem: golem ops: models.json not loaded: provider " + shown + " has an invalid base_url",
				"golem ops: models.json not loaded: provider_endpoint_invalid " + name, []string{"ops", "-config", cfg}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runC2(t, nil, tc.args...)
				wantC2(t, got, tc.line, 1)
				if strings.Contains(got.stderr, "\u2028") {
					t.Errorf("stderr holds a raw line separator: %q", got.stderr)
				}
				if d, ok := config.DiagnosticOf(got.err); tc.text == "" && (!ok || d.Subject != name) {
					t.Errorf("DiagnosticOf = %+v %v, want the subject unchanged", d, ok)
				}
				if tc.text != "" && got.err.Error() != tc.text {
					t.Errorf("Error() = %q, want %q", got.err, tc.text)
				}
			})
		}
	})
	t.Run("ollama-url", func(t *testing.T) {
		want := "golem: -ollama-url is not a valid server URL; pass the server root, e.g. http://127.0.0.1:11434"
		for _, tc := range []struct {
			name string
			args func(tmp string) []string
			exit int
		}{
			{"main scheme", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "ftp://x")
			}, 1},
			{"main scheme -p", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "ftp://x", "-p", "hi")
			}, 2},
			{"main userinfo", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "http://u:"+hostileMarker+"@127.0.0.1:1")
			}, 1},
			{"main userinfo -p", func(tmp string) []string {
				return append(append([]string{}, quiet917c...), "-root", tmp, "-ollama-url", "http://u:"+hostileMarker+"@127.0.0.1:1", "-p", "hi")
			}, 2},
			{"models", func(tmp string) []string { return []string{"models", "-root", tmp, "-ollama-url", "ftp://x"} }, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := runC2(t, nil, tc.args(t.TempDir())...)
				wantC2(t, got, want, tc.exit)
				if !errors.Is(got.err, provider.ErrDestinationInvalid) || !strings.HasPrefix(got.err.Error(), "providerbootstrap: ") {
					t.Errorf("Error() = %v", got.err)
				}
			})
		}
		// A configured provider's own invalid base_url is not -ollama-url's:
		// the provider is named instead (#917 LC1).
		cfg := &config.Config{Providers: map[string]config.ProviderConfig{"other": {BaseURL: "http://u:p@127.0.0.1:1", APIFormat: "openai-compat"}}}
		_, err := providerbootstrap.Materialize(cfg, "ftp://x", "", "")
		if got := lineC2(t, destinationURLRefusal(err, cfg, "ftp://x", compatURLOverride{})); err == nil ||
			got != `golem: provider "other": its base_url must not carry a user name or password; fix its base_url in models.json`+"\n" {
			t.Errorf("a provider's own invalid base_url: err %v line %q", err, got)
		}
		// Materialize reports the effective URL, so an override that passes
		// validation succeeds even when the configured URL was invalid.
		if _, validErr := providerbootstrap.Materialize(cfg, "", "other", "http://127.0.0.1:1"); validErr != nil {
			t.Fatal(validErr)
		}
		override := compatURLOverride{"other", "http://u:p@127.0.0.1:1", sourceFlagBaseURL}
		_, err = providerbootstrap.Materialize(cfg, "", override.provider, override.url)
		got := destinationURLRefusal(err, cfg, "", override)
		if lineC2(t, got) != "golem: -base-url: base URL must not carry userinfo\n" ||
			got.Error() != err.Error() || errors.Unwrap(got) != errors.Unwrap(err) {
			t.Errorf("override refusal: %v; line %q", got, lineC2(t, got))
		}
		// Materialize's other refusal, which config validation reaches first.
		empty := &config.Config{}
		_, err = providerbootstrap.Materialize(empty, "", "", "")
		if got := lineC2(t, destinationURLRefusal(err, empty, "", compatURLOverride{})); err == nil || got != "golem: models.json configures no providers\n" {
			t.Errorf("no providers: err %v line %q", err, got)
		}
	})
	// A base_url golem refuses as a destination names its provider, the rule
	// golem's own parse finds and the repair, never the URL (#917 LC1): main,
	// -p, -p's JSON and golem models -json share the line.
	t.Run("provider base_url", func(t *testing.T) {
		tmp := t.TempDir()
		// write is a models.json whose agent model is on the first provider.
		write := func(t *testing.T, providers ...[2]string) string {
			cfg := filepath.Join(t.TempDir(), "models.json")
			var entries []string
			for _, p := range providers {
				entries = append(entries, strconv.Quote(p[0])+`:{"base_url":"`+p[1]+`","api_format":"openai-compat"}`)
			}
			body := `{"providers":{` + strings.Join(entries, ",") + `},` +
				`"models":{"agent":{"name":"agent-model","provider":` + strconv.Quote(providers[0][0]) + `,"type":"dense","context_window":32768,"capabilities":["chat"]}},"defaults":{"agent":"agent"}}`
			if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return cfg
		}
		userinfo := "http://user:" + hostileMarker + "@127.0.0.1:1"
		for _, tc := range []struct {
			name      string
			providers [][2]string
			line      string
			errPrefix string
			extra     []string // flags after the mode's own
		}{
			{"userinfo", [][2]string{{"local", userinfo}},
				`golem: provider "local": its base_url must not carry a user name or password; fix its base_url in models.json`,
				`providerbootstrap: provider: invalid destination: provider "local": `, nil},
			{"another rule", [][2]string{{"local", "http://127.0.0.1:1/a/../" + hostileMarker}},
				`golem: provider "local": its base_url is not a valid destination; fix its base_url in models.json`,
				`providerbootstrap: provider: invalid destination: provider "local": `, nil},
			// A key config accepts and NewDestination refuses, with a valid
			// URL: the URL is not blamed (#917 NB2).
			{"name with a line separator", [][2]string{{"lo\u2028cal", "http://127.0.0.1:1"}},
				`golem: provider "lo\u2028cal": its name or base_url is not a valid destination; fix this provider's entry in models.json`,
				`providerbootstrap: provider: invalid destination: `, nil},
			// Two refused providers: Materialize's map order picked one golem
			// cannot see, so neither is named.
			{"two invalid providers", [][2]string{{"local", userinfo}, {"other", userinfo}},
				`golem: a provider in models.json: its name or base_url is not a valid destination; fix this provider's entry in models.json`,
				`providerbootstrap: provider: invalid destination: provider "`, nil},
			// -base-url replaces only the URL: the agent's provider is still
			// refused by its name, so with another refused provider neither is
			// named (#917 round 3), and alone it is named for its entry.
			{"refused name under -base-url, and another", [][2]string{{"lo\u2028cal", "http://127.0.0.1:1"}, {"other", userinfo}},
				`golem: a provider in models.json: its name or base_url is not a valid destination; fix this provider's entry in models.json`,
				`providerbootstrap: provider: invalid destination: `, []string{"-base-url", "http://127.0.0.1:2"}},
			{"refused name under -base-url", [][2]string{{"lo\u2028cal", "http://127.0.0.1:1"}},
				`golem: provider "lo\u2028cal": its name or base_url is not a valid destination; fix this provider's entry in models.json`,
				`providerbootstrap: provider: invalid destination: `, []string{"-base-url", "http://127.0.0.1:2"}},
		} {
			cfg := write(t, tc.providers...)
			for _, mode := range []struct {
				name string
				args []string
				exit int
			}{
				{"main", append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg), 1},
				{"-p", append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg, "-p", "hi"), 2},
				{"-p json", append(append([]string{}, quiet917c...), "-root", tmp, "-config", cfg, "-p", "hi", "-output-format", "json"), 2},
				{"models -json", []string{"models", "-json", "-root", tmp, "-config", cfg}, 1},
			} {
				t.Run(tc.name+" "+mode.name, func(t *testing.T) {
					got := runC2(t, nil, append(mode.args, tc.extra...)...)
					wantC2(t, got, tc.line, mode.exit)
					if !errors.Is(got.err, provider.ErrDestinationInvalid) || !strings.HasPrefix(got.err.Error(), tc.errPrefix) {
						t.Errorf("Error() = %v", got.err)
					}
				})
			}
		}
	})
}

// TestExplicitURLRefusal checks the source of the effective override and
// preserves Materialize's error and the machine-output contract.
func TestExplicitURLRefusal(t *testing.T) {
	cfg := embeddingCfgC2(t)
	root := t.TempDir()
	bad := "ftp://127.0.0.1/" + hostileMarker
	for _, tc := range []struct {
		name, source string
		args         []string
		env          map[string]string
		exit         int
	}{
		{"headless flag wins", "-base-url", []string{"-p", "hi", "-output-format", "json", "-base-url", bad}, map[string]string{"GO_LLM_BASE_URL": "http://127.0.0.1:1"}, 2},
		{"headless environment", "GO_LLM_BASE_URL", []string{"-p", "hi", "-output-format", "json"}, map[string]string{"GO_LLM_BASE_URL": bad}, 2},
		{"models flag", "-base-url", []string{"models", "-json", "-base-url", bad}, nil, 1},
		{"models environment", "GO_LLM_BASE_URL", []string{"models", "-json"}, map[string]string{"GO_LLM_BASE_URL": bad}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(tc.args, "-root", root, "-config", cfg)
			got := runC2(t, tc.env, args...)
			wantC2(t, got, "golem: "+tc.source+": base URL scheme must be http or https", tc.exit)
			if got.stdout != "" || !errors.Is(got.err, provider.ErrDestinationInvalid) {
				t.Errorf("stdout = %q, error = %v", got.stdout, got.err)
			}
		})
	}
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
	t.Run("valid syntax with invalid destination", func(t *testing.T) {
		for _, tc := range []struct{ grant, rule string }{
			{"local/ftp://127.0.0.1/" + hostileMarker, "base URL scheme must be http or https"},
			{"local/http://u:" + hostileMarker + "@localhost", "base URL must not carry userinfo"},
			{hostileMarker + "\n/http://localhost", "provider name is invalid"},
		} {
			got := runC2(t, nil, "models", "-root", t.TempDir(), "-allow-destination", "local/http://localhost", "-allow-destination", tc.grant)
			wantC2(t, got, "golem: -allow-destination value 2: "+tc.rule+"; pass the provider's name and canonical base URL, e.g. local/http://127.0.0.1:8081", 1)
			_, parseErr := provider.ParseDestinationFlag(tc.grant)
			if got.err.Error() != "golem: -allow-destination: "+parseErr.Error() || !errors.Is(got.err, provider.ErrDestinationInvalid) {
				t.Errorf("error = %v", got.err)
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
	const (
		repair         = "; fix consultants.json, or remove it to turn /consult off"
		explicitRepair = "; fix it, or pass -consultants-config a valid version-1 file with an empty consultants list to turn /consult off"
	)
	invalid := `{"version":1,"consultants":[{"name":"c","adapter":"` + hostileMarker + `"}]}`
	t.Run("relative", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			exit int
		}{{nil, 1}, {[]string{"-p", "hi"}, 2}} {
			tmp := t.TempDir()
			got := runC2(t, nil, append(append(liveArgs917c(t, tmp), "-consultants-config", "rel.json"), tc.args...)...)
			wantC2(t, got, `golem: consultants.json "rel.json": config path must be absolute`+explicitRepair, tc.exit)
			if got.err == nil || got.err.Error() != "consult: config path must be absolute" {
				t.Errorf("Error() = %v", got.err)
			}
		}
	})
	t.Run("missing", func(t *testing.T) {
		tmp := t.TempDir()
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-consultants-config", "/nonexistent-917c/consultants.json")...)
		wantC2(t, got, `golem: consultants.json "/nonexistent-917c/consultants.json" could not be read (no such file or directory)`+explicitRepair, 1)
	})
	t.Run("invalid entry", func(t *testing.T) {
		tmp := t.TempDir()
		p := filepath.Join(tmp, "consultants.json")
		if err := os.WriteFile(p, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-consultants-config", p)...)
		wantC2(t, got, "golem: consultants.json "+cappedQuotedField(p)+" entry 1: unsupported adapter (want claude or codex)"+explicitRepair, 1)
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

// readFailSource is a line source whose every read fails with err.
type readFailSource struct{ err error }

func (s readFailSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (s readFailSource) ReadAnswer(context.Context, string) (string, bool, error) {
	return "", false, s.err
}
func (readFailSource) RecordGoal(string)  {}
func (readFailSource) IdleDisplay(string) {}
func (readFailSource) Close() error       { return nil }

// replErrC3 runs the REPL over src as main does, inside withLineSource, and
// returns its error.
func replErrC3(t *testing.T, src lineSource) error {
	t.Helper()
	sess := newTestSession(t, &scriptCaller{}, t.TempDir())
	err := withLineSource(src, func(src lineSource) error { return runREPL(context.Background(), src, io.Discard, nil, sess) })
	if err == nil {
		t.Fatal("the REPL returned no error")
	}
	return err
}

const (
	terminalC3 = "the terminal may not have been restored"
	historyC3  = "the goal history could not be saved"
	framingC3  = "the line editor lost track of where a line ended, so golem stopped reading"
)

// TestReplReadFailures: a REPL read that fails names what golem knows (an
// over-long line, an oversized paste, a terminal read) and errno words, never
// the stream's path; a read that failed only to restore the terminal reads
// that lifecycle fact alone (#917 I3-A2, A3, A5, A6). Error() is unchanged.
func TestReplReadFailures(t *testing.T) {
	eio := &fs.PathError{Op: "read", Path: "/dev/stdin", Err: syscall.EIO}
	for _, tc := range []struct {
		name, line, text string
		src              func(t *testing.T) lineSource
		is               []error
	}{
		{name: "line too long", line: "golem: an input line is longer than golem's 1 MiB limit\n", text: bufio.ErrTooLong.Error(),
			src: func(*testing.T) lineSource {
				return newScannerSource(strings.NewReader(strings.Repeat("a", maxGoalBytes+1)), io.Discard)
			}, is: []error{bufio.ErrTooLong}},
		{name: "stdin errno", line: "golem: golem could not read terminal input (input/output error)\n", text: eio.Error(),
			src: func(*testing.T) lineSource { return newScannerSource(&erroringReader{err: eio}, io.Discard) },
			is:  []error{eio, syscall.EIO}},
		{name: "oversized paste and a stream error", line: "golem: a pasted block is larger than golem's 1 MiB limit (input/output error)\n",
			text: "bracketed paste exceeds 1 MiB\n" + eio.Error(),
			src: func(t *testing.T) lineSource {
				r := &chunkReader{chunks: [][]byte{[]byte(pasteOn + strings.Repeat("a", maxGoalBytes+2))}, err: eio}
				return newEditorFixture(t, editorOpts{in: r}).src
			}, is: []error{errPasteTooLarge, syscall.EIO}},
		{name: "read and restore both fail", line: "golem: golem could not read terminal input (input/output error); " + terminalC3 + "\n",
			text: eio.Error() + "\noperation not permitted\noperation not permitted",
			src: func(t *testing.T) lineSource {
				return newEditorFixture(t, editorOpts{in: &erroringReader{err: eio}, ops: &fakeTermOps{restoreErr: syscall.EPERM}}).src
			}, is: []error{syscall.EIO, syscall.EPERM}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := replErrC3(t, tc.src(t))
			if got := lineC2(t, err); got != tc.line {
				t.Errorf("line = %q\nwant   %q", got, tc.line)
			}
			if err.Error() != tc.text {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.text)
			}
			for _, target := range tc.is {
				if !errors.Is(err, target) {
					t.Errorf("errors.Is(err, %v) = false", target)
				}
			}
			if exitCodeFor(err) != 1 {
				t.Errorf("exit = %d, want 1", exitCodeFor(err))
			}
		})
	}
	t.Run("restore alone", func(t *testing.T) {
		err := replErrC3(t, newEditorFixture(t, editorOpts{in: strings.NewReader("hello\r"), ops: &fakeTermOps{restoreErr: syscall.EIO}}).src)
		if got := describeFailure(err).line("golem stopped"); got != "golem stopped; "+terminalC3 {
			t.Errorf("line = %q", got)
		}
		if !errors.Is(err, syscall.EIO) || err.Error() != "input/output error\ninput/output error" {
			t.Errorf("err = %q", err)
		}
	})
}

// TestFramingSentinelEverywhere: the line editor's framing defects read one
// sentence wherever a read ends on them: the REPL's goal read and the -goal
// approval's answer read (#917 I3-A4).
func TestFramingSentinelEverywhere(t *testing.T) {
	t.Run("REPL, segment flag missing", func(t *testing.T) {
		err := replErrC3(t, readFailSource{errSegmentFlagMissing})
		if got := describeFailure(err).line("golem stopped"); got != framingC3 {
			t.Errorf("line = %q", got)
		}
		if !errors.Is(err, errSegmentFlagMissing) || err.Error() != errSegmentFlagMissing.Error() {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("REPL editor, terminator swallowed", func(t *testing.T) {
		f := newEditorFixture(t, editorOpts{in: strings.NewReader("x\rmore\r")})
		if _, err := f.src.filter.Read(make([]byte, 64)); err != nil {
			t.Fatalf("priming read: %v", err)
		}
		err := replErrC3(t, f.src)
		if got := describeFailure(err).line("golem stopped"); got != framingC3 {
			t.Errorf("line = %q", got)
		}
		if !errors.Is(err, errTerminatorSwallowed) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("-goal approval", func(t *testing.T) {
		root := t.TempDir()
		sess := newTestSession(t, &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}, root)
		approver := newReplApprover(&stubAnswerSource{err: errSegmentFlagMissing}, io.Discard, false)
		err := runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, nil, sess, flags{goal: "x", goalSet: true}, root, &stubLocker{}, approver)
		if !errors.Is(err, errSegmentFlagMissing) {
			t.Fatalf("err = %v", err)
		}
		if got, want := lineC2(t, err), "golem: the planner's model run failed: "+framingC3+"\n"; got != want {
			t.Errorf("line = %q\nwant   %q", got, want)
		}
	})
}

// TestHistoryCloseIsItsOwnFact: a goal history that fails to close reads its
// own sentence, never the terminal's; beside a terminal that was not
// restored, both read (#917 I3-A1).
func TestHistoryCloseIsItsOwnFact(t *testing.T) {
	historyEditor := func(t *testing.T, opts editorOpts) *editorFixture {
		xdg := t.TempDir()
		opts.useHistory, opts.root = true, t.TempDir()
		opts.getenv = func(k string) string {
			if k == "XDG_DATA_HOME" {
				return xdg
			}
			return ""
		}
		f := newEditorFixture(t, opts)
		if f.src.hist == nil || f.src.hist.file == nil {
			t.Fatal("the goal history did not open")
		}
		if err := f.src.hist.file.Close(); err != nil { // its own Close now fails
			t.Fatal(err)
		}
		return f
	}
	t.Run("history alone", func(t *testing.T) {
		f := historyEditor(t, editorOpts{})
		err := withLineSource(f.src, func(lineSource) error { return nil })
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("err = %v, want the history close", err)
		}
		if got := describeFailure(err).line("golem stopped"); got != "golem stopped; "+historyC3 {
			t.Errorf("line = %q", got)
		}
	})
	t.Run("restore and history", func(t *testing.T) {
		f := historyEditor(t, editorOpts{in: strings.NewReader("hello\r"), ops: &fakeTermOps{restoreErr: syscall.EIO}})
		err := replErrC3(t, f.src)
		if !errors.Is(err, os.ErrClosed) || !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v, want the restore and the history close", err)
		}
		if got := describeFailure(err).line("golem stopped"); got != "golem stopped; "+terminalC3+"; "+historyC3 {
			t.Errorf("line = %q", got)
		}
	})
}

// approvingHook approves every call after running its hook.
type approvingHook func()

func (a approvingHook) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	a()
	return true, nil
}

// plannerSentinels are -goal's sentinels: each refusal matches its own and
// none of the others (ledger 75).
var plannerSentinels = []error{errPlannerRejected, errPlannerNoSubmission, errPlannerInterrupted, errPlannerApprovalDenied, errAgentflowAuthoringUnsupported}

// TestGoalRefusals pins -goal's refusals (#917 I3-B1..B10, B14, B16): main's
// line is golem's words, a typed root never prints, each sentinel keeps its
// identity and every Error() its text.
func TestGoalRefusals(t *testing.T) {
	submit := func(t *testing.T) []agent.ModelResult { return []agent.ModelResult{submitPlanCall(validIRJSON(t))} }
	check := func(t *testing.T, err error, line, text string, is ...error) {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		got := lineC2(t, err)
		if got != line {
			t.Errorf("line = %q\nwant   %q", got, line)
		}
		assertNoMarker(t, got)
		if text != "" && err.Error() != text {
			t.Errorf("Error() = %q\nwant      %q", err.Error(), text)
		}
		for _, target := range is {
			if !errors.Is(err, target) {
				t.Errorf("errors.Is(err, %v) = false", target)
			}
		}
		for _, other := range plannerSentinels {
			if !slices.Contains(is, other) && errors.Is(err, other) {
				t.Errorf("errors.Is(err, %v) = true", other)
			}
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit = %d, want 1", exitCodeFor(err))
		}
	}
	t.Run("B1 interrupted", func(t *testing.T) {
		goalAuthorLock(t)
		root := t.TempDir()
		interrupts := make(chan struct{}, 1)
		err := runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, interrupts, newTestSession(t, &scriptCaller{}, root),
			flags{goal: "x", goalSet: true}, root, agentflow.NewClient(goalProbeRunner{interrupt: "--version", interrupts: interrupts}, root), nil)
		check(t, err, "golem: planning interrupted before a plan was locked\n", "planning interrupted before a plan was locked", errPlannerInterrupted)
	})
	t.Run("B2 unsupported", func(t *testing.T) {
		check(t, errAgentflowAuthoringUnsupported, "golem: Agentflow plan authoring is unsupported on this platform\n",
			"golem: Agentflow plan authoring is unsupported on this platform", errAgentflowAuthoringUnsupported)
	})
	t.Run("B3 planner lock", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the planner lock exists only on Unix")
		}
		t.Setenv("TMPDIR", filepath.Join(t.TempDir(), hostileMarker, "missing"))
		err := authorErr917c(t, &scriptCaller{}, &stubLocker{}, nil, nil)
		check(t, err, "golem: golem could not take the -goal planning lock in the temporary directory (no such file or directory)\n", "", fs.ErrNotExist)
		if !strings.HasPrefix(err.Error(), "acquire planner lock: open temp directory: ") {
			t.Errorf("Error() = %q", err)
		}
	})
	guard := func(t *testing.T, body string, dir bool) (string, error) {
		root := filepath.Join(t.TempDir(), hostileMarker)
		path := filepath.Join(root, ".agent", "plan.lock.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if dir {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path, guardExistingPlan(root)
	}
	t.Run("B4 unreadable", func(t *testing.T) {
		path, err := guard(t, "", true)
		check(t, err, "golem: refusing to plan: golem could not read .agent/plan.lock.json (is a directory)\n", "", syscall.EISDIR)
		if !strings.HasPrefix(err.Error(), "refusing to plan: cannot read existing "+path+": ") {
			t.Errorf("Error() = %q", err)
		}
	})
	t.Run("B5 not JSON", func(t *testing.T) {
		path, err := guard(t, `{"objective":"`+hostileMarker, false)
		check(t, err, "golem: refusing to plan: .agent/plan.lock.json is not valid plan JSON; resolve it via agentflow before planning\n", "")
		if !strings.HasPrefix(err.Error(), "refusing to plan: "+path+" exists but is not valid plan JSON: ") ||
			!strings.HasSuffix(err.Error(), "; resolve it via agentflow before planning") {
			t.Errorf("Error() = %q", err)
		}
		if se := (*json.SyntaxError)(nil); !errors.As(err, &se) {
			t.Errorf("the JSON error left the chain: %v", err)
		}
	})
	for _, tc := range []struct{ name, body, fact, repair, text string }{
		{"B6 not scaffold", "{}", "is not the recognized AgentFlow scaffold", "resolve it before planning", "is not the recognized AgentFlow scaffold; resolve it before planning"},
		{"B7 locked", `{"schema_version":"1","objective":"","steps":[],"locked":true}`, "is already locked",
			"use agentflow to reset the run before re-planning", "is already locked; use agentflow to reset the run before re-planning"},
		{"B8 draft", `{"schema_version":"1","objective":"o","steps":[],"locked":false}`, "holds an unlocked draft",
			"resolve it via agentflow before planning", "holds an unlocked draft; resolve it via agentflow before planning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, err := guard(t, tc.body, false)
			check(t, err, "golem: refusing to plan: .agent/plan.lock.json "+tc.fact+"; "+tc.repair+"\n", "refusing to plan: "+path+" "+tc.text)
		})
	}
	t.Run("B9 planner workspace", func(t *testing.T) {
		goalAuthorLock(t)
		err := authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{}, fixedApprover(true), func(root string) (string, flags) {
			return filepath.Join(root, hostileMarker, "missing"), flags{goal: "x", goalSet: true}
		})
		check(t, err, "golem: golem could not open the workspace for planning (no such file or directory)\n", "", fs.ErrNotExist)
		if !strings.HasPrefix(err.Error(), "planner workspace: ") {
			t.Errorf("Error() = %q", err)
		}
	})
	// denied saves the plan into a TMPDIR folder named dir and returns the
	// saved path and the error.
	denied := func(t *testing.T, dir string) (string, error) {
		t.Helper()
		if runtime.GOOS == "windows" {
			t.Skip("the fixture moves the save through TMPDIR, which os.TempDir reads only on Unix")
		}
		base, err := os.MkdirTemp("/tmp", "golem-c3-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		tmp := filepath.Join(base, dir)
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmp)
		err = authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{}, fixedApprover(false), nil)
		const head = "plan approval denied; plan was not locked; denied plan saved for reference: "
		path := strings.TrimPrefix(err.Error(), head)
		if path == err.Error() || filepath.Dir(path) != tmp || err.Error() != head+path {
			t.Fatalf("Error() = %q", err)
		}
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("the denied plan was not saved: %v", statErr)
		}
		return path, err
	}
	t.Run("B10 denied plan saved", func(t *testing.T) {
		// A quote and a backslash print escaped inside the quotes.
		path, err := denied(t, `q"b\s`)
		escaped := strings.ReplaceAll(strings.ReplaceAll(path, `\`, `\\`), `"`, `\"`)
		check(t, err, `golem: plan approval denied; plan was not locked; the denied plan was saved for reference at "`+escaped+`"`+"\n", "", errPlannerApprovalDenied)
	})
	t.Run("B10 denied plan saved under a sensitive folder", func(t *testing.T) {
		// A redacted folder would name a path that does not exist.
		_, err := denied(t, secretTestValue())
		check(t, err, "golem: plan approval denied; plan was not locked; the denied plan was saved for reference in the temporary directory as golem-denied-plan-*.json\n", "", errPlannerApprovalDenied)
	})
	t.Run("B10 denied plan saved under a quoted assignment", func(t *testing.T) {
		// A JSON-style "token":"<value>" folder: the scanner finds the
		// quoted key on the path itself, not once its quotes are escaped
		// (#917 round 2).
		assign, genErr := secrettest.Generate("assignment", map[string]string{"key": "token", "sep": `":`, "quote": `"`, "len": "20", "seed": "917-i10"})
		if genErr != nil {
			t.Fatal(genErr)
		}
		dir := `"` + assign
		if screenedField(dir) == displayField(dir) || screenedField(quoteEscaper.Replace(dir)) != displayField(quoteEscaper.Replace(dir)) {
			t.Fatalf("fixture %q: want a credential the screen finds unquoted and misses escaped", dir)
		}
		path, err := denied(t, dir)
		if !quotedFieldFits(path) {
			t.Fatalf("path %q passes the cap: the fixture must fit it to test the screen", path)
		}
		line := lineC2(t, err)
		check(t, err, "golem: plan approval denied; plan was not locked; the denied plan was saved for reference in the temporary directory as golem-denied-plan-*.json\n", "", errPlannerApprovalDenied)
		if value := strings.TrimSuffix(strings.SplitN(assign, `":"`, 2)[1], `"`); strings.Contains(line, value) {
			t.Errorf("the line holds the value: %q", line)
		}
	})
	t.Run("B10 denied plan saved past the cap", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the fixture moves the save through TMPDIR, which os.TempDir reads only on Unix")
		}
		tmp := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
		if err := os.Mkdir(tmp, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TMPDIR", tmp)
		err := authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{}, fixedApprover(false), nil)
		check(t, err, "golem: plan approval denied; plan was not locked; the denied plan was saved for reference in the temporary directory as golem-denied-plan-*.json\n", "", errPlannerApprovalDenied)
	})
	t.Run("B14 rejected", func(t *testing.T) {
		goalAuthorLock(t)
		verr := &agentflow.CommandError{Cmd: "lock-plan", Exit: 1, Errors: []agentflow.StructuredError{{Code: "validation_error", Message: hostileMarker}}}
		err := authorErr917c(t, &scriptCaller{responses: append(submit(t), submit(t)...)}, &stubLocker{lockErrs: []error{verr, verr}}, fixedApprover(true), nil)
		check(t, err, "golem: planner could not produce a lockable plan within the submission budget\n",
			"planner could not produce a lockable plan within the submission budget", errPlannerRejected)
	})
	t.Run("B16 no submission", func(t *testing.T) {
		goalAuthorLock(t)
		err := authorErr917c(t, &scriptCaller{responses: []agent.ModelResult{answerStep("no plan today")}}, &stubLocker{}, nil, nil)
		check(t, err, "golem: the planner did not submit a plan\n", "the planner did not submit a plan", errPlannerNoSubmission)
		if errors.Unwrap(err) != nil {
			t.Errorf("the bare sentinel unwraps to %v", errors.Unwrap(err))
		}
	})
	t.Run("B16 no submission at a cap", func(t *testing.T) {
		goalAuthorLock(t)
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "seed.txt"), []byte("seed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sess := newTestSession(t, &scriptCaller{responses: []agent.ModelResult{toolStep("r1", "read_file", `{"path":"seed.txt"}`)}}, root)
		sess.maxSteps = 1
		err := runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, nil, sess, flags{goal: "x", goalSet: true}, root, &stubLocker{}, nil)
		check(t, err, "golem: the planner did not submit a plan; the agent run stopped: step_cap_reached\n",
			"the planner did not submit a plan: agent run stopped: step_cap_reached", errPlannerNoSubmission)
		if stopped := (*runStoppedError)(nil); !errors.As(err, &stopped) || stopped.reason != agent.StepCapReached {
			t.Errorf("errors.As(*runStoppedError) = %v", stopped)
		} else if !errors.Is(err, stopped) {
			t.Errorf("errors.Is(err, the stop errors.As found) = false: the tree changed between walks")
		}
		if _, joined := err.(interface{ Unwrap() []error }); !joined {
			t.Errorf("err %T no longer unwraps to both", err)
		}
	})
}

// TestDeniedPlanFactCap: the denied plan's path prints quoted while its
// printed form, escapes included, is within the cap, and by its pattern past
// it (#917 I10).
func TestDeniedPlanFactCap(t *testing.T) {
	const pattern = "the denied plan was saved for reference in the temporary directory as golem-denied-plan-*.json"
	for _, tc := range []struct{ name, path, want string }{
		{"at the cap", "/" + strings.Repeat("a", 99), `the denied plan was saved for reference at "/` + strings.Repeat("a", 99) + `"`},
		{"one past", "/" + strings.Repeat("a", 100), pattern},
		{"invalid UTF-8 in temp directory", "/tmp/\xff/golem-denied-plan-1.json", pattern},
		{"escapes at the cap", "/" + strings.Repeat("a", 97) + `"`, `the denied plan was saved for reference at "/` + strings.Repeat("a", 97) + `\""`},
		{"escapes one past", "/" + strings.Repeat("a", 98) + `"`, pattern},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deniedPlanSavedFact(tc.path); got != tc.want {
				t.Errorf("fact = %q\nwant   %q", got, tc.want)
			}
		})
	}
}

// goalLockRunner answers -goal's probes as goalProbeRunner does, recommends
// trustWorkflowRecommendation and answers every other subcommand "{}", except
// the replies keyed by subcommand, whose stderr holds the marker. hook sees
// each subcommand before it runs. The subcommand named by interrupt sends on
// interrupts, waits for the loop's cancel and reports exit -1, as the Unix
// runner reports an AgentFlow it killed.
type goalLockRunner struct {
	replies    map[string]goalProbeReply
	hook       func(sub string)
	interrupt  string
	interrupts chan<- struct{}
}

func (r goalLockRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, int, error) {
	sub := args[0]
	if sub == "--version" || sub == "--help" || len(args) > 1 && args[1] == "--help" {
		return goalProbeRunner{}.Run(ctx, args, stdin)
	}
	if r.hook != nil {
		r.hook(sub)
	}
	if sub == r.interrupt {
		r.interrupts <- struct{}{}
		<-ctx.Done()
		return nil, nil, -1, nil
	}
	if reply, ok := r.replies[sub]; ok {
		return []byte(reply.stdout), []byte(hostileText), reply.exit, reply.err
	}
	if sub == "recommend-workflow" {
		return []byte(trustWorkflowRecommendation), nil, 0, nil
	}
	return []byte("{}"), nil, 0, nil
}

// goalAuthorLock skips a -goal test on a platform without the author lock,
// after checking that the -goal flow refuses there with
// errAgentflowAuthoringUnsupported (#917 I12).
func goalAuthorLock(t *testing.T) {
	t.Helper()
	release, err := acquireAuthorLock(context.Background(), t.TempDir())
	if err == nil {
		release()
		return
	}
	if !errors.Is(err, errAgentflowAuthoringUnsupported) {
		t.Fatalf("acquireAuthorLock: %v", err)
	}
	if err := authorErr917c(t, &scriptCaller{}, &stubLocker{}, nil, nil); err != errAgentflowAuthoringUnsupported {
		t.Fatalf("-goal without the author lock = %v, want errAgentflowAuthoringUnsupported", err)
	}
	t.Skip("the -goal author lock exists only on Unix")
}

// TestGoalTerminalErrors pins -goal's terminal lock failures (#917 I3-B11..B13,
// R16, I1, I7): each names the step and one safe cause. A Ctrl-C is an
// interrupt wherever the lock got, with errPlannerInterrupted's Error() and
// chain as before #917; only its line says what golem knows about the lock.
// Error() and the chain of every other failure are unchanged.
func TestGoalTerminalErrors(t *testing.T) {
	goalAuthorLock(t)
	const statusRepair = "; run golem -agentflow-status from this workspace or with the same -root, reusing any -agentflow-src and -agentflow-env options to see the locked run\n"
	run := func(t *testing.T, root string, runner goalLockRunner, approver agent.Approver) (*scriptCaller, error) {
		t.Helper()
		caller := &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}
		interrupts := make(chan struct{}, 1)
		runner.interrupts = interrupts
		if approver == nil {
			approver = fixedApprover(true)
		}
		err := runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, interrupts, newTestSession(t, caller, root),
			flags{goal: "x", goalSet: true}, root, agentflow.NewClient(runner, root), approver)
		if err == nil {
			t.Fatal("no error")
		}
		return caller, err
	}
	commandError := func(t *testing.T, err error, cmd string, exit int) *agentflow.CommandError {
		t.Helper()
		ce := (*agentflow.CommandError)(nil)
		if !errors.As(err, &ce) || ce.Cmd != cmd || ce.Exit != exit {
			t.Fatalf("errors.As(*CommandError) = %+v, want %s exit %d", ce, cmd, exit)
		}
		return ce
	}
	// interrupted checks an interrupt's error against the base's: the bare
	// sentinel's text and identity, no lock failure and no cancellation below.
	interrupted := func(t *testing.T, err error) {
		t.Helper()
		if err.Error() != "planning interrupted before a plan was locked" || !errors.Is(err, errPlannerInterrupted) {
			t.Fatalf("err = %q, want errPlannerInterrupted", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Errorf("errors.Is(err, context.Canceled) = true")
		}
		for _, other := range plannerSentinels {
			if other != errPlannerInterrupted && errors.Is(err, other) {
				t.Errorf("errors.Is(err, %v) = true", other)
			}
		}
		if te := (*terminalError)(nil); errors.As(err, &te) {
			t.Errorf("errors.As(*terminalError) = true")
		}
		if ce := (*agentflow.CommandError)(nil); errors.As(err, &ce) {
			t.Errorf("errors.As(*CommandError) = true")
		}
	}
	line := func(t *testing.T, err error, want string) {
		t.Helper()
		got := lineC2(t, err)
		if got != want {
			t.Errorf("line = %q\nwant   %q", got, want)
		}
		assertNoMarker(t, got)
		if exitCodeFor(err) != 1 {
			t.Errorf("exit = %d, want 1", exitCodeFor(err))
		}
	}
	t.Run("init exits 2", func(t *testing.T) {
		_, err := run(t, t.TempDir(), goalLockRunner{replies: map[string]goalProbeReply{"init": {exit: 2}}}, nil)
		ce := commandError(t, err, "init", 2)
		if err.Error() != "agentflow init: "+ce.Error() || !strings.Contains(err.Error(), hostileMarker) {
			t.Errorf("Error() = %q", err)
		}
		if te := (*terminalError)(nil); !errors.As(err, &te) {
			t.Errorf("errors.As(*terminalError) = false")
		}
		line(t, err, "golem: agentflow init exited 2 after approval; no plan was locked\n")
	})
	t.Run("Ctrl-C during init", func(t *testing.T) {
		_, err := run(t, t.TempDir(), goalLockRunner{interrupt: "init"}, nil)
		interrupted(t, err)
		if err != errPlannerInterrupted {
			t.Errorf("err = %#v, want the bare sentinel", err)
		}
		line(t, err, "golem: planning interrupted before a plan was locked\n")
	})
	t.Run("Ctrl-C during lock-plan", func(t *testing.T) {
		_, err := run(t, t.TempDir(), goalLockRunner{interrupt: "lock-plan"}, nil)
		interrupted(t, err)
		line(t, err, "golem: planning was interrupted while AgentFlow was locking the plan, so golem cannot tell whether it was locked; "+
			"run golem -agentflow-status from this workspace or with the same -root, reusing any -agentflow-src and -agentflow-env options to check\n")
	})
	t.Run("Ctrl-C during workflow-contract", func(t *testing.T) {
		_, err := run(t, t.TempDir(), goalLockRunner{interrupt: "workflow-contract"}, nil)
		interrupted(t, err)
		line(t, err, "golem: planning was interrupted after the plan was locked"+statusRepair)
	})
	t.Run("lock-plan terminal", func(t *testing.T) {
		reply := goalProbeReply{exit: 1, stdout: `{"errors":[{"code":"invalid_arguments","message":"` + hostileMarker + `"}]}`}
		_, err := run(t, t.TempDir(), goalLockRunner{replies: map[string]goalProbeReply{"lock-plan": reply}}, nil)
		ce := commandError(t, err, "lock-plan", 1)
		if err.Error() != ce.Error() || !strings.Contains(err.Error(), hostileMarker) {
			t.Errorf("Error() = %q", err)
		}
		if te := (*terminalError)(nil); errors.As(err, &te) {
			t.Errorf("a raw lock-plan error became a *terminalError")
		}
		line(t, err, "golem: golem could not lock the approved plan: agentflow lock-plan exited 1\n")
	})
	t.Run("lock-plan repairable", func(t *testing.T) {
		reply := goalProbeReply{exit: 1, stdout: `{"errors":[{"code":"validation_error","message":"steps[0].files must be non-empty"}]}`}
		caller, err := run(t, t.TempDir(), goalLockRunner{replies: map[string]goalProbeReply{"lock-plan": reply}}, nil)
		if te := (*terminalError)(nil); errors.As(err, &te) || !errors.Is(err, errPlannerNoSubmission) {
			t.Fatalf("err = %v, want the planner to have been asked to repair", err)
		}
		found := false
		for _, m := range caller.lastRequest.Messages {
			if m.Role == "tool" && strings.Contains(m.Content, "- [validation_error] steps[0].files must be non-empty") {
				found = true
			}
		}
		if !found {
			t.Errorf("the planner never saw the rejection: %+v", caller.lastRequest.Messages)
		}
	})
	t.Run("staging fails", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the fixture moves the stage through TMPDIR, which os.TempDir reads only on Unix")
		}
		missing := filepath.Join(t.TempDir(), hostileMarker, "missing")
		t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
		_, err := run(t, t.TempDir(), goalLockRunner{}, approvingHook(func() { _ = os.Setenv("TMPDIR", missing) }))
		if !strings.HasPrefix(err.Error(), "create staged plan: open "+missing) || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Error() = %q", err)
		}
		line(t, err, "golem: golem could not stage the approved plan: no such file or directory\n")
	})
	t.Run("saving the handoff fails after the lock", func(t *testing.T) {
		orig := saveWorkflowHandoff
		t.Cleanup(func() { saveWorkflowHandoff = orig })
		saveWorkflowHandoff = func(string, agentflow.Plan, agentflow.TaskBrief, agentflow.WorkflowRecommendation) (string, error) {
			return "", &fs.PathError{Op: "open", Path: hostileMarker, Err: syscall.ENOSPC}
		}
		root := t.TempDir()
		_, err := run(t, root, goalLockRunner{}, nil)
		if want := "save approved Agentflow workflow handoff after plan lock: open " + hostileMarker + ": no space left on device"; err.Error() != want || !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("Error() = %q\nwant      %q", err, want)
		}
		if te := (*terminalError)(nil); !errors.As(err, &te) || errors.Is(err, errPlannerInterrupted) {
			t.Errorf("err = %#v, want a terminal error, not an interrupt", err)
		}
		if briefs, _ := filepath.Glob(filepath.Join(root, ".agent", "golem-task-brief-*.json")); len(briefs) != 0 {
			t.Errorf("the saved brief was left behind: %v", briefs)
		}
		line(t, err, "golem: the plan was locked, but golem could not save the workflow handoff: no space left on device"+statusRepair)
	})
	t.Run("saving the brief fails after the lock", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs Unix permissions that bind the current user")
		}
		root := t.TempDir()
		agentDir := filepath.Join(root, ".agent")
		t.Cleanup(func() { _ = os.Chmod(agentDir, 0o700) })
		hook := func(sub string) {
			if sub == "workflow-contract" {
				if err := os.MkdirAll(agentDir, 0o700); err != nil {
					t.Error(err)
				}
				if err := os.Chmod(agentDir, 0o500); err != nil {
					t.Error(err)
				}
			}
		}
		_, err := run(t, root, goalLockRunner{hook: hook}, nil)
		if !strings.HasPrefix(err.Error(), "save approved Agentflow task brief after plan lock: ") || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("Error() = %q", err)
		}
		line(t, err, "golem: the plan was locked, but golem could not save the approved task brief: permission denied"+statusRepair)
	})
}

// TestGoalInterruptKeepsBaseResult pins Invoke's model-facing result for an
// interrupt at each lock stage against the base (#917 I1): an empty
// ToolResult and context.Canceled, with no terminal error recorded. Only the
// stage is kept, for the run's human line.
func TestGoalInterruptKeepsBaseResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client *stubLocker
		stage  lockStage
	}{
		{"init", &stubLocker{initErr: context.Canceled}, lockNotAttempted},
		{"lock-plan", &stubLocker{lockStarted: make(chan struct{})}, lockInFlight},
		{"workflow-contract", &stubLocker{materializeErr: context.Canceled}, lockConfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canceled := false
			as := &authorSession{client: tc.client, root: t.TempDir(), cancel: func() { canceled = true }}
			tool := newSubmitPlanTool(as)
			if _, err := tool.Plan(context.Background(), validIRJSON(t)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			res, err := tool.Invoke(ctx, validIRJSON(t))
			if !reflect.DeepEqual(res, agent.ToolResult{}) || err != context.Canceled {
				t.Fatalf("Invoke = %+v, %v; want an empty result and context.Canceled", res, err)
			}
			if !canceled || as.terminalErr != nil || as.lockStage != tc.stage {
				t.Errorf("canceled=%v terminalErr=%v stage=%d, want true, nil, %d", canceled, as.terminalErr, as.lockStage, tc.stage)
			}
		})
	}
}

// TestInitFailureWords pins the init line's three forms (#917 ledger 72):
// AgentFlow's exit rides on the command, another safe cause follows it, and
// with none the line says only that init failed; each says nothing was locked.
func TestInitFailureWords(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		line  string
	}{
		{"exit", &agentflow.CommandError{Cmd: "init", Exit: 3, Stderr: hostileText}, "golem: agentflow init exited 3 after approval; no plan was locked\n"},
		{"errno", &os.PathError{Op: "fork/exec", Path: hostileMarker, Err: syscall.ENOENT},
			"golem: agentflow init failed after approval: no such file or directory; no plan was locked\n"},
		{"none", errors.New(hostileText), "golem: agentflow init failed after approval; no plan was locked\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := &terminalError{err: fmt.Errorf("agentflow init: %w", tc.cause), step: initFailedText}
			err := newIndexRefusal(lockFailureFacts(term), "%w", term)
			if got := lineC2(t, err); got != tc.line {
				t.Errorf("line = %q\nwant   %q", got, tc.line)
			}
			if err.Error() != "agentflow init: "+tc.cause.Error() {
				t.Errorf("Error() = %q", err)
			}
		})
	}
}

// TestTaskStepAndAnswerLines pins two writer rows through main's line
// (ledger 75): the task step's workspace (agentflow_driver.go's runner) and
// a one-shot run whose model gave no final answer.
func TestTaskStepAndAnswerLines(t *testing.T) {
	t.Run("task step workspace", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), hostileMarker, "missing")
		_, err := newTaskStepRunner(missing, &agentflow.Plan{}, &fakeAF{}, agent.New(&scriptCaller{}, agent.ContextManager{}), &replSession{maxSteps: 1}, true, io.Discard, nil, func() {})
		_, wsErr := agenttools.NewWorkspace(missing)
		if err == nil || wsErr == nil || err.Error() != wsErr.Error() || !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("err = %v, want the workspace error %v", err, wsErr)
		}
		var errno syscall.Errno
		if !errors.As(wsErr, &errno) {
			t.Fatalf("wsErr = %v, want a platform syscall.Errno", wsErr)
		}
		got := lineC2(t, err)
		want := "golem: golem could not open the workspace for the task (" + errno.Error() + ")\n"
		if got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
		assertNoMarker(t, got)
	})
	t.Run("one-shot empty answer", func(t *testing.T) {
		caller := &scriptCaller{responses: []agent.ModelResult{{Response: provider.ChatResponse{Content: "  \n"}}}}
		var stdout, stderr strings.Builder
		err := runOneShot(context.Background(), &stdout, &stderr, nil, newTestSession(t, caller, t.TempDir()), "anything")
		if err == nil || err.Error() != "one-shot: model produced no final answer" || errors.Unwrap(err) != nil {
			t.Fatalf("err = %#v", err)
		}
		if got := lineC2(t, err); got != "golem: one-shot: model produced no final answer\n" || exitCodeFor(err) != 1 {
			t.Errorf("line = %q, exit %d", got, exitCodeFor(err))
		}
	})
}

// c3StatusErr is a model server's failure: an HTTP status and a body the
// server chose.
type c3StatusErr struct{}

func (c3StatusErr) Error() string       { return "chat: 500: " + hostileText }
func (c3StatusErr) HTTPStatusCode() int { return 500 }

// TestGoalRunErrorLead: -goal's planner run failure leads with golem's
// words and keeps one safe cause, never the server's text; a fact golem
// already vouches for inside it survives, and consent keeps its own line
// (#917 I3-B15).
func TestGoalRunErrorLead(t *testing.T) {
	goalAuthorLock(t)
	runErr := func(t *testing.T, cause error) error {
		t.Helper()
		err := authorErr917c(t, errCaller{err: cause}, &stubLocker{}, nil, nil)
		if !errors.Is(err, cause) {
			t.Fatalf("err = %v, want it to wrap %v", err, cause)
		}
		return err
	}
	for _, tc := range []struct {
		name  string
		cause error
		line  string
	}{
		{"server status", c3StatusErr{}, "golem: the planner's model run failed: HTTP 500 Internal Server Error\n"},
		{"sentinel", agent.ErrContextExhausted, "golem: the planner's model run failed: the conversation no longer fits the model's context; use /compact or /new\n"},
		{"golem's facts", golemText("golem: the inner refusal"), "golem: the planner's model run failed: the inner refusal\n"},
		{"no safe words", errors.New(hostileText), "golem: the planner's model run failed\n"},
		{"consent", errConsentNotShown, "golem: " + consentNotShownText + "\n"},
		// main's earlier branches still read a denial inside the run error
		// (ledger 75).
		{"denial", &provider.DestinationDeniedError{Provider: "cloud", Purpose: "planning"}, "golem: destination provider cloud not admitted for planning\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runErr(t, tc.cause)
			got := lineC2(t, err)
			if got != tc.line {
				t.Errorf("line = %q\nwant   %q", got, tc.line)
			}
			assertNoMarker(t, got)
			if exitCodeFor(err) != 1 {
				t.Errorf("exit = %d, want 1", exitCodeFor(err))
			}
		})
	}
	t.Run("preflight", func(t *testing.T) {
		cause := &preflightOutcomeError{err: errors.New(hostileText)}
		err := runErr(t, cause)
		if got, want := lineC2(t, err), lineC2(t, cause); got != want || strings.Contains(got, "the planner's model run failed") {
			t.Errorf("line = %q, want the preflight writer's %q", got, want)
		}
	})
	t.Run("Error() unchanged", func(t *testing.T) {
		err := runErr(t, c3StatusErr{})
		if want := "chat: 500: " + hostileText; err.Error() != want {
			t.Errorf("Error() = %q\nwant      %q", err, want)
		}
	})
}

// TestPlanEntryNamesInput: a -plan run input golem could not read or parse
// names its flag, the path as typed (capped) and errno words, never the path
// golem resolved or a parser's text (#917 I3-C1..C6).
func TestPlanEntryNamesInput(t *testing.T) {
	write := func(t *testing.T, name, body string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("C2 -plan missing", func(t *testing.T) {
		tmp := t.TempDir()
		t.Chdir(tmp)
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-plan", "missing-plan.json", "-approve-plan-edits", "-approve-plan-gates")...)
		wantC2(t, got, `golem: -plan "missing-plan.json" could not be read (no such file or directory)`, 1)
		if got.err == nil || !strings.HasPrefix(got.err.Error(), "read plan: open ") || !errors.Is(got.err, fs.ErrNotExist) {
			t.Errorf("err = %v", got.err)
		}
	})
	t.Run("C3 -plan not JSON", func(t *testing.T) {
		tmp := t.TempDir()
		t.Chdir(tmp)
		write(t, "plan.json", `{"objective":"`+hostileMarker+`" 5}`)
		got := runC2(t, nil, append(liveArgs917c(t, tmp), "-plan", "plan.json", "-approve-plan-edits", "-approve-plan-gates")...)
		wantC2(t, got, `golem: -plan "plan.json" is not valid plan JSON`, 1)
		if got.err == nil || !strings.HasPrefix(got.err.Error(), "parse plan: ") {
			t.Errorf("err = %v", got.err)
		}
	})
	check := func(t *testing.T, err error, line, text string) {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		if got := lineC2(t, err); got != line+"\n" {
			t.Errorf("line = %q\nwant   %q", got, line+"\n")
		}
		assertNoMarker(t, lineC2(t, err))
		if text != "" && err.Error() != text {
			t.Errorf("Error() = %q\nwant      %q", err.Error(), text)
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit = %d, want 1", exitCodeFor(err))
		}
	}
	t.Run("C2 C4 C5 -evidence", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := readEvidenceSidecar("ev.json")
		check(t, err, `golem: -evidence "ev.json" could not be read (no such file or directory)`, "read evidence sidecar: open ev.json: no such file or directory")
		write(t, "ev.json", `{"id":`+hostileMarker)
		_, err = readEvidenceSidecar("ev.json")
		check(t, err, `golem: -evidence "ev.json" is not valid JSON`, "")
		write(t, "ev.json", `[{"id":"a","claim":"c","source":"s"},{"id":"`+hostileMarker+`"}]`)
		_, err = readEvidenceSidecar("ev.json")
		// The second entry: the human line counts from one, Error() from zero.
		check(t, err, `golem: -evidence "ev.json" entry 2 requires id, claim, and source`, "evidence sidecar entry 1 requires id, claim, and source")
	})
	t.Run("C2 C4 C6 -task-brief", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := readExternalTaskBrief("tb.json", agentflow.Plan{})
		check(t, err, `golem: -task-brief "tb.json" could not be read (no such file or directory)`, "")
		if !strings.HasPrefix(err.Error(), "read task brief: open ") {
			t.Errorf("Error() = %q", err)
		}
		write(t, "tb.json", `{"`+hostileMarker+`":1}`)
		_, err = readExternalTaskBrief("tb.json", agentflow.Plan{})
		if err == nil || !strings.Contains(err.Error(), hostileMarker) {
			t.Fatalf("err = %v, want the decoder's text to quote the unknown key", err)
		}
		check(t, err, `golem: -task-brief "tb.json" is not valid JSON`, "")
		write(t, "tb.json", "{} {}")
		_, err = readExternalTaskBrief("tb.json", agentflow.Plan{})
		check(t, err, `golem: -task-brief "tb.json" has trailing JSON`, "parse task brief: trailing JSON")
	})
	t.Run("C2 C4 -workflow-handoff", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := readApprovedWorkflowHandoff("wh.json", t.TempDir(), []byte("{}"), agentflow.TaskBrief{})
		check(t, err, `golem: -workflow-handoff "wh.json" could not be read (no such file or directory)`, "")
		write(t, "wh.json", `{"`+hostileMarker+`":1}`)
		_, err = readApprovedWorkflowHandoff("wh.json", t.TempDir(), []byte("{}"), agentflow.TaskBrief{})
		check(t, err, `golem: -workflow-handoff "wh.json" is not valid JSON`, "")
		if !strings.Contains(err.Error(), hostileMarker) {
			t.Errorf("Error() = %q", err)
		}
	})
	t.Run("C2 -review-manifest", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := resolveReviewManifest("rm.json")
		check(t, err, `golem: -review-manifest "rm.json" could not be read (no such file or directory)`, "")
		if !strings.HasPrefix(err.Error(), "review manifest: stat ") || !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Error() = %q", err)
		}
	})
	t.Run("C1 the working directory cannot be resolved", func(t *testing.T) {
		gone := filepath.Join(t.TempDir(), "gone")
		if err := os.Mkdir(gone, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(gone)
		if err := os.Remove(gone); err != nil {
			t.Skipf("this host cannot remove the working directory: %v", err)
		}
		t.Setenv("PWD", "")
		if _, err := filepath.Abs("x"); err == nil {
			t.Skip("this host still resolves a removed working directory (darwin's getcwd)")
		}
		err := runAgentflowTask(context.Background(), io.Discard, io.Discard, nil, nil, flags{planPath: "p.json"}, t.TempDir())
		check(t, err, `golem: -plan "p.json" could not be resolved (no such file or directory)`, "")
		_, err = readExternalTaskBrief("tb.json", agentflow.Plan{})
		check(t, err, `golem: -task-brief "tb.json" could not be resolved (no such file or directory)`, "")
		_, err = readApprovedWorkflowHandoff("wh.json", t.TempDir(), nil, agentflow.TaskBrief{})
		check(t, err, `golem: -workflow-handoff "wh.json" could not be resolved (no such file or directory)`, "")
		_, err = resolveReviewManifest("rm.json")
		check(t, err, `golem: -review-manifest "rm.json" could not be resolved (no such file or directory)`, "")
	})
}

// errnoWriter fails every write with err.
type errnoWriter struct{ err error }

func (w errnoWriter) Write([]byte) (int, error) { return 0, w.err }

// A real pipe on fd 1 can terminate the process before Write returns EPIPE.
func TestStatusClosedStdoutPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix SIGPIPE and shell fixture")
	}
	t.Setenv("PATH", writeFakeAgentflow(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, payload := range []string{`{"state":"uninitialized"}`, "not json"} {
		t.Run(payload, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = w.Close() }()
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			in, _, stderr := runTestFiles(t)
			exit := runGolemMainFiles(t, in, w, stderr, []string{"GOLEM_AGENTFLOW_STATUS_PAYLOAD=" + payload},
				"-agentflow-status", "-json", "-root", t.TempDir(), "-agentflow-env", "GOLEM_AGENTFLOW_STATUS_PAYLOAD")
			want := "golem: golem could not write the AgentFlow status (" + syscall.EPIPE.Error() + ")\n"
			if got := readRunTestFile(t, stderr); exit != 3 || got != want {
				t.Fatalf("exit = %d, stderr = %q, want 3 and %q", exit, got, want)
			}
		})
	}
}

// TestStatusWriteFailure: -agentflow-status -json that cannot write its
// payload says so with errno words and exits 3 under the status contract (#934).
func TestStatusWriteFailure(t *testing.T) {
	epipe := &fs.PathError{Op: "write", Path: "/dev/stdout", Err: syscall.EPIPE}
	for _, payload := range []string{`{"state":"complete"}`, "not json"} {
		t.Run(payload, func(t *testing.T) {
			err := runAgentflowStatusWithRunner(context.Background(), errnoWriter{epipe}, t.TempDir(), true, &recoveryRunner{payload: []byte(payload)})
			if err == nil || err.Error() != "write Agentflow status: "+epipe.Error() || !errors.Is(err, syscall.EPIPE) {
				t.Fatalf("err = %v", err)
			}
			var buf strings.Builder
			exit := finishCLI(err, fatalContext{}, &buf)
			if want := "golem: golem could not write the AgentFlow status (broken pipe)\n"; buf.String() != want {
				t.Errorf("line = %q, want %q", buf.String(), want)
			}
			if exit != 3 {
				t.Errorf("exit = %d, want 3", exit)
			}
		})
	}
}

// TestPromotionRefusalReported: a refused parallel promotion's task line says
// golem refused it and kept the worker worktrees, never the covered path or
// the import a repository file chose; Error() is unchanged (#917 decision b).
func TestPromotionRefusalReported(t *testing.T) {
	root := newParallelTestRepo(t)
	imported := "docs/" + hostileMarker + ".md"
	writeTestFile(t, filepath.Join(root, "CLAUDE.md"), "@"+imported+"\n", 0o600)
	if err := os.Mkdir(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, filepath.FromSlash(imported)), "a\n", 0o600)
	runTestGit(t, root, "add", "-A")
	runTestGit(t, root, "commit", "-q", "-m", "import a marked doc")

	_, err := runHarnessCohort(t, root, imported, "src/q.go")
	if err == nil || !strings.HasPrefix(err.Error(), "refuse parallel promotion: "+imported+": CLAUDE.md imports "+imported) {
		t.Fatalf("Error() = %v", err)
	}
	var buf strings.Builder
	reportAgentflowTaskError(context.Background(), &buf, fmt.Errorf("run parallel cohort: %w", err))
	const want = "agentflow task failed: golem refused to promote the parallel workers' changes: a changed file is, or is referenced by, an agent instruction or harness file, or could not be verified; the worker worktrees were preserved\n"
	if buf.String() != want {
		t.Errorf("task line = %q\nwant        %q", buf.String(), want)
	}
	assertNoMarker(t, buf.String())
}

// TestPromotionCheckInterrupted: a Ctrl-C during the promotion check reads
// as an interrupt, not as the harness refusal, with the worktrees preserved;
// Error() and the chain are the refusal's (#917 I8).
func TestPromotionCheckInterrupted(t *testing.T) {
	root, worker := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(root, "CLAUDE.md"), "@docs/a.md\n", 0o600)
	writeTestFile(t, filepath.Join(root, "q.go"), "original\n", 0o600)
	c := &parallelCoordinator{root: root, workers: []parallelWorker{{root: worker, paths: []string{"q.go"}, changedPaths: []string{"q.go"}}}}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := parallelSnapshot(rootFS, "q.go")
	if closeErr := rootFS.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	c.baseSnapshots = map[string]parallelFileSnapshot{"q.go": snap}
	writeTestFile(t, filepath.Join(worker, "q.go"), "worker\n", 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.promoteWorkers(ctx)
	if err == nil || !strings.HasPrefix(err.Error(), "refuse parallel promotion: ") {
		t.Fatalf("promoteWorkers() = %v, want the refusal", err)
	}
	if got := readTestFile(t, filepath.Join(root, "q.go")); got != "original\n" {
		t.Fatalf("promoted after an interrupt: %q", got)
	}
	var buf strings.Builder
	reportAgentflowTaskError(ctx, &buf, fmt.Errorf("run parallel cohort: %w", err))
	const want = "agentflow task failed: golem was interrupted while checking the parallel workers' changes, so nothing was promoted; the worker worktrees were preserved\n"
	if buf.String() != want {
		t.Errorf("task line = %q\nwant        %q", buf.String(), want)
	}
}

// TestSubcommandRefusalFacts pins #917 PR C's I4 subcommand rows: through
// runCLI and finishCLI each line is golem's words, vouched for, with exit 1;
// the producer-only rows (a terminal, a failed write) pass their real
// producer's error through main's line.
func TestSubcommandRefusalFacts(t *testing.T) {
	runFatalRows917c(t, []fatalRow917c{
		{id: "I4-M1 usage", raw: true, args: []string{"mcp"}, exit: 1,
			want: "golem: usage: golem mcp inspect|approve [-root .] [-sandbox host|seatbelt|bwrap [-sandbox-network denied|allowed] [-sandbox-read-root dir] [-sandbox-env NAME=VALUE] [-sandbox-temp-env NAME] [-sandbox-developer-dir]] -mcp-stdio 'alias=command args'|-mcp-http 'alias=https://endpoint' [-mcp-env 'alias=NAME,...'] [-digest sha256:… -connection hmac-sha256:…]"},
		{id: "I4-M2 flags", raw: true, args: []string{"mcp", "inspect", "-nope"}, exit: 1, want: "golem: mcp: invalid command flags"},
		{id: "I4-M3 -mcp-tools", raw: true, args: []string{"mcp", "inspect", "-mcp-tools", "a=x"}, exit: 1,
			want: "golem: mcp: inspect and approve do not take -mcp-tools; they always review the complete catalog"},
		{id: "I4-M4 empty -root", raw: true, args: []string{"mcp", "inspect", "-root", " ", "-mcp-http", "a=https://h"}, exit: 1, want: "golem: mcp: -root must not be empty"},
		{id: "I4-M5 no server", raw: true, args: []string{"mcp", "inspect"}, exit: 1, want: "golem: mcp: exactly one -mcp-stdio or -mcp-http server is required"},
		{id: "I4-M6 no alias", raw: true, args: []string{"mcp", "inspect", "-mcp-stdio", "x"}, exit: 1,
			want: "golem: mcp: explicit alias= is required; use the alias from the startup notice"},
		{id: "I4-M7 specification", raw: true, args: []string{"mcp", "inspect", "-mcp-stdio", "a="}, exit: 1, want: "golem: mcp: invalid server specification"},
		{id: "I4-D2 -json", raw: true, args: []string{"models", "-json", "-probe-all"}, exit: 1, want: "golem: golem models: -json cannot be combined with -probe-all or -reprobe"},
		{id: "I4-D4 -root", raw: true, args: []string{"models", "-root", "/nonexistent-917c"}, exit: 1,
			want: `golem: -root "/nonexistent-917c" could not be resolved (no such file or directory); ` + rootRepairC2},
		{id: "I4-O3 -json -watch", raw: true, args: []string{"ops", "-json", "-watch"}, exit: 1, want: "golem: golem ops: -json cannot be combined with -watch"},
		{id: "I4-O5 no terminal", raw: true, args: []string{"ops", "-watch"}, exit: 1, want: "golem: golem ops: -watch needs a terminal on stdout"},
		{id: "I4-O7 models.json", raw: true, args: []string{"ops", "-config", "/nonexistent-917c/models.json"}, exit: 1, want: "golem: golem ops: models.json not loaded: file could not be read (" + syscall.ENOENT.Error() + ")"},
		{id: "I4-W3 no terminal", raw: true, args: []string{"workbench"}, exit: 1,
			want: "golem: golem workbench: needs a terminal on stdout so the capability link is never logged"},
	})
	t.Run("I4-O4 Windows", func(t *testing.T) {
		saved := opsGOOS
		opsGOOS = "windows"
		t.Cleanup(func() { opsGOOS = saved })
		runFatalRows917c(t, []fatalRow917c{{id: "-watch", raw: true, args: []string{"ops", "-watch"}, exit: 1, want: "golem: golem ops: -watch is not supported on Windows"}})
	})
	t.Run("I4-M9 pin store", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("XDG_DATA_HOME", root) // inside the workspace: the store refuses
		stderr, exit, err := mcpFatalRun(t, "mcp", "inspect", "-root", root, "-mcp-stdio", "a=x")
		want := "mcp: pin store unavailable; " + mcpPinStoreHint
		if stderr != "golem: "+want+"\n" || exit != 1 || err.Error() != want || !describeFailure(err).recognized() {
			t.Errorf("exit %d, err %v, stderr %q", exit, err, stderr)
		}
		if !errors.Is(err, pathguard.ErrInsideRoot) || errors.Is(err, datadir.ErrNoDataDir) {
			t.Errorf("the store refusal's sentinels changed: %v", err)
		}
	})
	// The producer-only ops rows print their own text either way; what the
	// row changes is that main vouches for it.
	for _, tc := range []struct {
		id   string
		term opsTerm
		want string
	}{
		{"I4-O5 runOpsWatch without a terminal", opsTerm{}, "golem ops: -watch needs a terminal on stdout"},
		{"I4-O6 TERM=dumb", opsTerm{terminal: true}, "golem ops: -watch needs an ANSI terminal (TERM=dumb)"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			err := runOpsWatch(t.Context(), nil, io.Discard, 1, tc.term, func(string) string { return "dumb" }, opsJob{})
			if err == nil || err.Error() != tc.want {
				t.Fatalf("err = %v", err)
			}
			if got := lineC2(t, err); got != "golem: "+tc.want+"\n" {
				t.Errorf("line = %q", got)
			}
			if !describeFailure(err).recognized() {
				t.Error("main's line is not golem's words")
			}
		})
	}
	t.Run("I4-D11 check plan write", func(t *testing.T) {
		c := modelsCheck{cfg: &config.Config{
			Providers: map[string]config.ProviderConfig{"p": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"}},
			Models:    map[string]config.ModelConfig{"role": {Name: "m", Provider: "p", Type: "dense"}},
		}}
		_, err := c.checkProvider(t.Context(), "p", []string{"m"}, &limitedPlanWriter{err: syscall.EPIPE})
		if err == nil || err.Error() != `write check plan for provider "p": broken pipe` || !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("err = %v", err)
		}
		if got := lineC2(t, err); got != "golem: the check plan for provider \"p\" could not be written (broken pipe)\n" {
			t.Errorf("line = %q", got)
		}
		if !describeFailure(err).recognized() {
			t.Error("main's line is not golem's words")
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit = %d", exitCodeFor(err))
		}
	})
}

// TestListenErrorNotRemote: a listener's own failure (listen, accept,
// close) is local, so it reads its errno words, never a remote "no
// response"; a dial is still a remote outcome.
func TestListenErrorNotRemote(t *testing.T) {
	opErr := func(op string) error {
		return fmt.Errorf("golem workbench: %w", &net.OpError{Op: op, Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, Err: os.NewSyscallError("socket", syscall.EMFILE)})
	}
	for _, op := range []string{"listen", "accept", "close"} {
		if kind, _ := classifyLookup(opErr(op)); kind != lookupOther {
			t.Errorf("%s: classifyLookup = %v, want not a remote outcome", op, kind)
		}
		if got := describeFailure(opErr(op)).line("golem stopped"); got != "too many open files" {
			t.Errorf("%s: line = %q, want the errno words", op, got)
		}
	}
	if got := describeFailure(opErr("dial")).line("golem stopped"); got != "no response" {
		t.Errorf("dial: line = %q, want no response", got)
	}
}

// TestModelsKeepsInnerCause: golem models' agent-chain and provider-start
// failures name their phase, then whatever the cause's view names (a config
// diagnostic, an HTTP status, a timeout), with Error() and the chain
// unchanged. Config validation rejects both failures before they can happen
// through golem models today, so the wrapper is driven with each cause.
func TestModelsKeepsInnerCause(t *testing.T) {
	_, chainErr := providerbootstrap.PlanAgentRoute(&config.Config{Defaults: map[string]string{"agent": hostileMarker}})
	if chainErr == nil {
		t.Fatal("an unknown agent role resolved")
	}
	bad := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(bad, []byte(`{"providers":{"x":{"base_url":"http://[::1/`+hostileMarker+`","api_format":"openai-compat"}},"models":{},"defaults":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, diagErr := config.Load(bad)
	if _, ok := config.DiagnosticOf(diagErr); !ok {
		t.Fatalf("no config diagnostic: %v", diagErr)
	}
	status := &provider.HTTPStatusError{StatusCode: 500, Status: "500 " + hostileMarker}
	timeout := fmt.Errorf("refresh: %w", context.DeadlineExceeded)
	interrupted := fmt.Errorf("refresh %s: %w", hostileMarker, context.Canceled)
	for _, tc := range []struct {
		name, phase, format string
		cause               error
		line                string
	}{
		{"agent chain", "the agent model chain could not be resolved", "%w", chainErr, "golem: the agent model chain could not be resolved\n"},
		{"agent chain config", "the agent model chain could not be resolved", "%w", diagErr, "golem: the agent model chain could not be resolved: models.json: provider x has an invalid base_url\n"},
		{"providers HTTP", "the providers could not be started", "bootstrap providers: %w", status, "golem: the providers could not be started: HTTP 500 Internal Server Error\n"},
		{"providers timeout", "the providers could not be started", "bootstrap providers: %w", timeout, "golem: the providers could not be started: timed out\n"},
		{"providers interrupted", "the providers could not be started", "bootstrap providers: %w", interrupted, "golem: the providers could not be started: interrupted\n"},
		{"providers config", "the providers could not be started", "bootstrap providers: %w", diagErr, "golem: the providers could not be started: models.json: provider x has an invalid base_url\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := modelsPhaseError(tc.phase, tc.format, tc.cause)
			if want := fmt.Errorf(tc.format, tc.cause).Error(); err.Error() != want || errors.Unwrap(err) != tc.cause {
				t.Errorf("Error() = %q (unwraps to %v), want %q over the cause", err, errors.Unwrap(err), want)
			}
			if got := lineC2(t, err); got != tc.line {
				t.Errorf("line = %q, want %q", got, tc.line)
			}
			if !describeFailure(err).recognized() {
				t.Error("main's line is not golem's words")
			}
			if exitCodeFor(err) != 1 {
				t.Errorf("exit = %d", exitCodeFor(err))
			}
		})
	}
}

// TestFatalTextCorpus: main's last line for each failure of the presenter
// corpus is "golem: " and the failure view's line, "golem stopped" where golem
// can name nothing, never the error's own text; lifecycle failures alone read
// "golem stopped" and their sentences (#917 §6.7). Exit codes are as before.
func TestFatalTextCorpus(t *testing.T) {
	hostile := errors.New(hostileText)
	cases := hostileCorpus()
	for i := range cases { // the corpus names its fallback "x"
		if rest, ok := strings.CutPrefix(cases[i].want, "x"); ok && (rest == "" || strings.HasPrefix(rest, "; ")) {
			cases[i].want = "golem stopped" + rest
		}
	}
	// The lifecycle shapes their producers build: run's deferred checkpoint
	// close (main.go), withLineSource's close (input.go) over the editor's
	// restore retry and history close (lineeditor.go), and a read's restore.
	restore := &terminalRestoreError{cause: hostile}
	history := &historyCloseError{cause: hostile}
	cases = append(cases,
		corpusCase{"checkpoint close alone after success", errors.Join(nil, checkpointClosed(hostile)),
			"golem stopped; the checkpoint store did not close cleanly", 1},
		corpusCase{"untyped setup error and a checkpoint close", errors.Join(hostile, checkpointClosed(hostile)),
			"golem stopped; the checkpoint store did not close cleanly", 1},
		corpusCase{"goal history close alone", errors.Join(nil, &lineSourceCloseError{cause: errors.Join(history)}),
			"golem stopped; the goal history could not be saved", 1},
		corpusCase{"terminal restore alone", errors.Join(errors.Join(nil, restore), &lineSourceCloseError{cause: errors.Join(restore)}),
			"golem stopped; the terminal may not have been restored", 1},
		corpusCase{"terminal restore and goal history", errors.Join(errors.Join(nil, restore), &lineSourceCloseError{cause: errors.Join(restore, history)}),
			"golem stopped; the terminal may not have been restored; the goal history could not be saved", 1},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf strings.Builder
			exit := finishCLI(c.err, fatalContext{}, &buf)
			assertNoHostile(t, buf.String())
			if want := "golem: " + c.want + "\n"; buf.String() != want {
				t.Errorf("stderr = %q, want %q", buf.String(), want)
			}
			if exit != c.exit {
				t.Errorf("exit = %d, want %d", exit, c.exit)
			}
		})
	}
}

// TestFatalTextUntypedFallback: a failure golem has no type or safe cause for
// reads "golem: golem stopped" at main; a raw file error reads its errno words
// only; a database's own text never prints (#917 §6.7).
func TestFatalTextUntypedFallback(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var version int
	// The shape checkpoint_store.go's migrate returns for a failed query.
	sqlErr := db.QueryRowContext(t.Context(), `SELECT x FROM "`+hostileMarker+`"`).Scan(&version)
	if sqlErr == nil || !strings.Contains(sqlErr.Error(), hostileMarker) {
		t.Fatalf("SQLite error = %v, want one naming the marker", sqlErr)
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"plain error", errors.New("golem: " + hostileText), "golem: golem stopped\n"},
		{"raw path error", &fs.PathError{Op: "open", Path: filepath.Join(t.TempDir(), hostileText), Err: syscall.ENOENT},
			"golem: " + syscall.ENOENT.Error() + "\n"},
		{"SQLite text", fmt.Errorf("golem: checkpoint schema version: %w", sqlErr), "golem: golem stopped\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			exit := finishCLI(tc.err, fatalContext{}, &buf)
			assertNoHostile(t, buf.String())
			if buf.String() != tc.want {
				t.Errorf("stderr = %q, want %q", buf.String(), tc.want)
			}
			if exit != 1 {
				t.Errorf("exit = %d, want 1", exit)
			}
		})
	}
}
