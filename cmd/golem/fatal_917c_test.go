package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
