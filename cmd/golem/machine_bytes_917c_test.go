package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/mcpclient"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
	"github.com/kstruzzieri/go-llm/signing"
	"golang.org/x/term"
)

// These tests freeze the exit code of every fatal-line row #917 PR C rewords,
// so the rewording cannot move one. Every expected value is the exit code the
// unchanged tree returns, written as a literal, never derived from the code
// under test. The rows carry the inventory ids (I1 flags, I2 setup, I3 modes,
// I4 subcommands and MCP) so a failure names the row.
//
// #934 resolved the pre-existing exit-code inconsistencies that #917 froze:
// -plan or -goal with -p exits 1 (every Agentflow mode vetoes headless exit 2),
// sandbox flag/setup errors exit 2 under -p, and a failed "write Agentflow
// status" exits 3 under -agentflow-status's contract.

// exit917c runs runCLI then finishCLI as main does, in a temporary home with
// no real config or data directory, and returns the process exit code.
func exit917c(t *testing.T, stdin *os.File, env map[string]string, args ...string) int {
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
	exit := finishCLI(runErr, fc, errOut)
	tail := readRunTestFile(t, errOut)
	if len(tail) > 160 {
		tail = tail[len(tail)-160:]
	}
	t.Logf("stderr tail: %q", tail)
	return exit
}

// row917c is one argv-driven row. args gets a temporary directory (tmp) that
// is also the -root unless raw is set; pre may set env or write fixtures.
type row917c struct {
	id   string
	want int
	args func(t *testing.T, tmp string) []string
	pre  func(t *testing.T, tmp string) map[string]string
	raw  bool
}

func lit917c(args ...string) func(*testing.T, string) []string {
	return func(*testing.T, string) []string { return args }
}

func run917cRows(t *testing.T, rows []row917c) {
	for _, r := range rows {
		t.Run(r.id, func(t *testing.T) {
			tmp := t.TempDir()
			var env map[string]string
			if r.pre != nil {
				env = r.pre(t, tmp)
			}
			args := r.args(t, tmp)
			if !r.raw {
				args = append([]string{"-config", filepath.Join(tmp, "missing.json"), "-root", tmp}, args...)
			}
			if got := exit917c(t, nil, env, args...); got != r.want {
				t.Errorf("exit = %d, want %d", got, r.want)
			}
		})
	}
}

// TestMachineBytes917CExitCodes1Flags pins I1: argv and flag refusals.
func TestMachineBytes917CExitCodes1Flags(t *testing.T) {
	run917cRows(t, []row917c{
		{id: "I1-01 unknown command", want: 1, args: lit917c("notacommand"), raw: true},
		{id: "I1-02 flag parse", want: 1, args: lit917c("-nope")},
		{id: "I1-02 flag parse -p", want: 2, args: lit917c("-p", "hi", "-nope")},
		{id: "I1-03 positional", want: 1, args: lit917c("stray")},
		{id: "I1-03 positional -p", want: 2, args: lit917c("-p", "hi", "stray")},
		{id: "I1-04 think", want: 1, args: lit917c("-think", "bogus")},
		{id: "I1-04 think -p", want: 2, args: lit917c("-p", "hi", "-think", "bogus")},
		{id: "I1-05 version -p", want: 2, args: lit917c("-version", "-p", "hi")},
		{id: "I1-05 version output-format", want: 1, args: lit917c("-version", "-output-format", "json")},
		{id: "I1-06 profile bad", want: 1, args: lit917c("-profile", "bogus")},
		{id: "I1-07 profile agentflow", want: 1, args: lit917c("-profile", "inspect", "-goal", "g")},
		{id: "I1-08 profile preview", want: 1, args: lit917c("-profile", "preview")},
		{id: "I1-09 profile inspect conflict", want: 1, args: lit917c("-profile", "inspect", "-allow-write")},
		{id: "I1-10 sandbox bad", want: 1, args: lit917c("-sandbox", "bogus")},
		{id: "I1-10 sandbox-network bad", want: 1, args: lit917c("-sandbox-network", "x")},
		{id: "I1-11 sandbox agentflow", want: 1, args: lit917c("-sandbox", "seatbelt", "-goal", "g")},
		{id: "I1-11 sandbox-network agentflow", want: 1, args: lit917c("-sandbox-network", "allowed", "-goal", "g")},
		{id: "I1-12 sandbox-network needs native", want: 1, args: lit917c("-sandbox-network", "allowed")},
		{id: "I1-12 sandbox-read-root needs seatbelt", want: 1, args: lit917c("-sandbox-read-root", "/x")},
		{id: "I1-12 sandbox-env form", want: 1, args: lit917c("-sandbox", "seatbelt", "-sandbox-env", "GOPROXY")},
		{id: "I1-13 sandbox empty value", want: 1, args: lit917c("-sandbox", "seatbelt", "-sandbox-read-root", "")},
		{id: "I1-14 sandbox admit", want: 1, args: lit917c("-sandbox", "seatbelt", "-rag-db", "x")},
		{id: "I1-15 screen budget", want: 1, args: lit917c("-credential-screen-budget", "1s")},
		{id: "I1-16 agentflow-env name", want: 1, args: lit917c("-agentflow-env", "NAME=x")},
		{id: "I1-16 agentflow-env runner-owned", want: 1, args: lit917c("-agentflow-env", "PWD")},
		{id: "I1-16 agentflow-env control", want: 1, args: lit917c("-agentflow-env", "AGENTFLOW_X")},
		{id: "I1-16 agentflow-env -p", want: 2, args: lit917c("-p", "hi", "-agentflow-env", "NAME=x")},
		{id: "I1-17 trust conflict", want: 1, args: lit917c("-trust-project-context", "x", "-no-project-context")},
		{id: "I1-18 trust digest", want: 1, args: lit917c("-trust-project-context", "sha256:zz")},
		{id: "I1-18 trust digest -p", want: 2, args: lit917c("-p", "hi", "-trust-project-context", "sha256:zz")},
		{id: "I1-19 scratch", want: 1, args: lit917c("-scratch")},
		{id: "I1-19 json", want: 1, args: lit917c("-json")},
		{id: "I1-19 dispatch-role", want: 1, args: lit917c("-dispatch-role", "r")},
		{id: "I1-19 feedback-db", want: 1, args: lit917c("-feedback-db", "x")},
		{id: "I1-20 status and resume", want: 1, args: lit917c("-agentflow-status", "-agentflow-resume")},
		{id: "I1-20 status task flags", want: 1, args: lit917c("-agentflow-status", "-plan", "x")},
		{id: "I1-20 status combined", want: 1, args: lit917c("-agentflow-status", "-p", "hi")},
		{id: "I1-21 resume needs plan", want: 1, args: lit917c("-agentflow-resume")},
		{id: "I1-21 resume workers", want: 1, args: lit917c("-agentflow-resume", "-plan", "x", "-plan-workers", "2")},
		{id: "I1-22 empty prompt", want: 2, args: lit917c("-p", "  ")},
		{id: "I1-23 output-format needs p", want: 1, args: lit917c("-output-format", "json")},
		{id: "I1-23 allow-tool needs p", want: 1, args: lit917c("-allow-tool", "run_command")},
		{id: "I1-24 output-format bad", want: 2, args: lit917c("-p", "hi", "-output-format", "yaml")},
		{id: "I1-25 p with session", want: 2, args: lit917c("-p", "hi", "-session", "s")},
		{id: "I1-25 plan with p", want: 1, args: lit917c("-plan", "x", "-p", "hi")},
		{id: "I1-25 goal with p", want: 1, args: lit917c("-goal", "g", "-p", "hi")},
		{id: "I1-26 fresh and session", want: 1, args: lit917c("-fresh", "-session", "s")},
		{id: "I1-26 no-rag and rag-db", want: 1, args: lit917c("-no-rag", "-rag-db", "x")},
		{id: "I1-27 pressure-warn", want: 1, args: lit917c("-pressure-warn", "101")},
		{id: "I1-27 plan-workers zero", want: 1, args: lit917c("-plan", "x", "-plan-workers", "0")},
		{id: "I1-28 plan-workers without plan", want: 1, args: lit917c("-plan-workers", "2")},
		{id: "I1-28 review-manifest without plan", want: 1, args: lit917c("-review-manifest", "x")},
		{id: "I1-28 task-brief empty", want: 1, args: lit917c("-plan", "x", "-task-brief", "")},
		{id: "I1-28 task-brief without plan", want: 1, args: lit917c("-task-brief", "x")},
		{id: "I1-28 workflow-handoff empty", want: 1, args: lit917c("-plan", "x", "-workflow-handoff", "")},
		{id: "I1-28 workflow-handoff without plan", want: 1, args: lit917c("-workflow-handoff", "x")},
		{id: "I1-29 workflow-profile alone", want: 1, args: lit917c("-workflow-profile", "p")},
		{id: "I1-29 workflow-handoff with profile", want: 1, args: lit917c("-plan", "x", "-workflow-handoff", "h", "-workflow-profile", "p", "-workflow-reason", "r")},
		{id: "I1-30 workflow-profile modes", want: 1, args: lit917c("-workflow-profile", "p", "-workflow-reason", "r")},
		{id: "I1-31 plan with allow-write", want: 1, args: lit917c("-plan", "x", "-allow-write")},
		{id: "I1-31 plan with rag-db", want: 1, args: lit917c("-plan", "x", "-rag-db", "r")},
		{id: "I1-31 plan without approvals", want: 1, args: lit917c("-plan", "x")},
		{id: "I1-32 plan with delegate", want: 1, args: lit917c("-plan", "x", "-delegate")},
		{id: "I1-32 plan with dispatch", want: 1, args: lit917c("-plan", "x", "-dispatch")},
		{id: "I1-32 plan with mcp", want: 1, args: lit917c("-plan", "x", "-mcp-http", "https://h")},
		{id: "I1-33 goal empty", want: 1, args: lit917c("-goal", "  ")},
		{id: "I1-33 goal with allow-write", want: 1, args: lit917c("-goal", "g", "-allow-write")},
		{id: "I1-33 goal with rag-db", want: 1, args: lit917c("-goal", "g", "-rag-db", "r")},
		{id: "I1-33 goal with evidence", want: 1, args: lit917c("-goal", "g", "-evidence", "e")},
		{id: "I1-33 goal with approve", want: 1, args: lit917c("-goal", "g", "-approve-plan-edits")},
		{id: "I1-34 goal with plan", want: 1, args: lit917c("-goal", "g", "-plan", "x", "-approve-plan-edits", "-approve-plan-gates")},
		{id: "I1-34 goal with delegate", want: 1, args: lit917c("-goal", "g", "-delegate")},
		{id: "I1-34 goal with dispatch", want: 1, args: lit917c("-goal", "g", "-dispatch")},
		{id: "I1-34 goal with mcp", want: 1, args: lit917c("-goal", "g", "-mcp-http", "https://h")},
		{id: "I1-34 approve-plan-lock alone", want: 1, args: lit917c("-approve-plan-lock")},
		{id: "I1-36 mcp spec", want: 1, args: lit917c("-mcp-http=")},
		{id: "I1-36 mcp spec -p", want: 2, args: lit917c("-p", "hi", "-mcp-http=")},
		{id: "I1-37 mcp-tools form", want: 1, args: lit917c("-mcp-stdio", "fs=x", "-mcp-tools", "fs")},
		{id: "I1-38 mcp-tools alias", want: 1, args: lit917c("-mcp-stdio", "fs=x", "-mcp-tools", "nope=a")},
		{id: "I1-38 mcp-tools alias -p", want: 2, args: lit917c("-p", "hi", "-mcp-stdio", "fs=x", "-mcp-tools", "nope=a")},
	})
}

// TestMachineBytes917CExitCodes1Stdin pins I1-35: a -p - prompt whose stdin
// cannot be read.
func TestMachineBytes917CExitCodes1Stdin(t *testing.T) {
	tmp := t.TempDir()
	dir, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	got := exit917c(t, dir, nil, "-config", filepath.Join(tmp, "missing.json"), "-root", tmp, "-p", "-")
	if got != 2 {
		t.Errorf("I1-35 stdin read failure: exit = %d, want 2", got)
	}
}

// quiet917c are the flags that skip every optional subsystem, so a setup
// row reaches its failure without touching a model server.
var quiet917c = []string{"-no-probe", "-no-rag", "-no-project-context", "-no-session", "-no-memory", "-no-cap-probe"}

// setup917c is an argv-driven I2 row: the quiet flags, -root tmp, then args.
func setup917c(id string, want int, args ...string) row917c {
	return row917c{id: id, want: want, raw: true, args: func(t *testing.T, tmp string) []string {
		return append(append(append([]string{}, quiet917c...), "-root", tmp), args...)
	}}
}

// foreignSandbox917c is a native sandbox runtime this host cannot run, so
// ValidateSandbox refuses it on every OS.
func foreignSandbox917c() string {
	if runtime.GOOS == "darwin" {
		return "bwrap"
	}
	return "seatbelt"
}

// liveArgs917c is the argv of a run whose provider answers, so setup reaches
// the steps after provider bootstrap: a mock model server, a models.json for
// it, the quiet flags and -root tmp.
func liveArgs917c(t *testing.T, tmp string) []string {
	t.Helper()
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	return append(append([]string{}, quiet917c...), "-no-cap-probe", "-config", cfg, "-root", tmp)
}

// live917c is a row that runs against liveArgs917c plus args.
func live917c(id string, want int, pre func(*testing.T, string) map[string]string, args ...string) row917c {
	return row917c{id: id, want: want, raw: true, pre: pre, args: func(t *testing.T, tmp string) []string {
		return append(liveArgs917c(t, tmp), args...)
	}}
}

// TestMachineBytes917CExitCodes2Setup pins I2: the failures before a turn
// starts that argv and the environment can reach.
func TestMachineBytes917CExitCodes2Setup(t *testing.T) {
	missing := func(tmp string) string { return filepath.Join(tmp, "missing") }
	oneModel := func(t *testing.T, tmp string) string {
		return cfg857(t, prov857("local", "http://127.0.0.1:1"), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	}
	rows := []row917c{
		{id: "I2-01 root missing", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", missing(tmp))
		}},
		{id: "I2-01 root missing -p", want: 2, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", missing(tmp), "-p", "hi")
		}},
		setup917c("I2-02 sandbox-read-root", 1, "-sandbox", "seatbelt", "-sandbox-read-root", "/nonexistent-917c"),
		setup917c("I2-02 sandbox-read-root -p", 2, "-sandbox", "seatbelt", "-sandbox-read-root", "/nonexistent-917c", "-p", "hi"),
		setup917c("I2-04 sandbox unavailable", 1, "-sandbox", foreignSandbox917c()),
		setup917c("I2-04 sandbox unavailable -p", 2, "-sandbox", foreignSandbox917c(), "-p", "hi"),
		setup917c("I2-06 mcp-env form", 1, "-mcp-stdio", "fs=x", "-mcp-env", "bad"),
		setup917c("I2-06 mcp-env form -p", 2, "-mcp-stdio", "fs=x", "-mcp-env", "bad", "-p", "hi"),
		setup917c("I2-06 mcp-env alias", 1, "-mcp-stdio", "fs=x", "-mcp-env", "nope=A"),
		setup917c("I2-06 mcp-env not stdio", 1, "-mcp-http", "h=https://example.test", "-mcp-env", "h=A"),
		{id: "I2-07 config missing", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", tmp, "-config", missing(tmp))
		}},
		{id: "I2-07 config missing -p", want: 2, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", tmp, "-config", missing(tmp), "-p", "hi")
		}},
		{id: "I2-07 config empty env", want: 1, raw: true,
			pre:  func(t *testing.T, tmp string) map[string]string { return map[string]string{"GO_LLM_CONFIG": ""} },
			args: func(t *testing.T, tmp string) []string { return append(append([]string{}, quiet917c...), "-root", tmp) }},
		{id: "I2-08 dispatch-role unknown", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", tmp, "-config", oneModel(t, tmp), "-dispatch", "-dispatch-role", "nope")
		}},
		{id: "I2-09 delegate without coding role", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append([]string{}, quiet917c...), "-root", tmp, "-config", oneModel(t, tmp), "-delegate")
		}},
		setup917c("I2-10 base-url no scheme", 1, "-base-url", "bogus"),
		setup917c("I2-10 base-url no scheme -p", 2, "-base-url", "bogus", "-p", "hi"),
		{id: "I2-10 base-url env empty", want: 1, raw: true,
			pre:  func(t *testing.T, tmp string) map[string]string { return map[string]string{"GO_LLM_BASE_URL": " "} },
			args: func(t *testing.T, tmp string) []string { return append(append([]string{}, quiet917c...), "-root", tmp) }},
		setup917c("I2-11 ollama-url scheme", 1, "-ollama-url", "ftp://x"),
		setup917c("I2-11 ollama-url scheme -p", 2, "-ollama-url", "ftp://x", "-p", "hi"),
		setup917c("I2-12 allow-destination form", 1, "-allow-destination", "bogus"),
		setup917c("I2-12 allow-destination form -p", 2, "-allow-destination", "bogus", "-p", "hi"),
		live917c("I2-15 consultants relative", 1, nil, "-consultants-config", "rel.json"),
		live917c("I2-15 consultants relative -p", 2, nil, "-consultants-config", "rel.json", "-p", "hi"),
		live917c("I2-15 consultants missing", 1, nil, "-consultants-config", "/nonexistent-917c/consultants.json"),
		{id: "I2-15 consultants invalid", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			p := filepath.Join(tmp, "consultants.json")
			if err := os.WriteFile(p, []byte(`{"version":1,"consultants":[{"name":"c","adapter":"gpt"}]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			return append(liveArgs917c(t, tmp), "-consultants-config", p)
		}},
		{id: "I2-22 trace dir inside workspace", want: 1, raw: true,
			pre: func(t *testing.T, tmp string) map[string]string {
				return map[string]string{"XDG_DATA_HOME": filepath.Join(tmp, "data")}
			},
			args: func(t *testing.T, tmp string) []string { return append(liveArgs917c(t, tmp), "-trace") }},
		{id: "I2-23 root is a file", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			f := filepath.Join(tmp, "file")
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			args := liveArgs917c(t, tmp)
			for i, a := range args {
				if a == tmp {
					args[i] = f
				}
			}
			return args
		}},
	}
	run917cRows(t, rows)
}

// TestMachineBytes917CExitCodes3Modes pins the I3 rows an argv and a mock
// model server reach.
func TestMachineBytes917CExitCodes3Modes(t *testing.T) {
	task := []string{"-approve-plan-edits", "-approve-plan-gates"}
	run917cRows(t, []row917c{
		{id: "I3-C2 read plan", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(append(liveArgs917c(t, tmp), "-plan", filepath.Join(tmp, "missing-plan.json")), task...)
		}},
	})
}

// TestMachineBytes917CExitCodes4Subcommands pins the I4 rows the subcommands
// reach through argv. Every one exits 1: none is a usage error.
func TestMachineBytes917CExitCodes4Subcommands(t *testing.T) {
	f := newTrustHTTPFixture(t)
	badHex := "hmac-sha256:" + strings.Repeat("0", 64)
	exe := func(t *testing.T, tmp string) string {
		p := filepath.Join(tmp, "server")
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sub := func(id string, want int, env map[string]string, args ...string) row917c {
		return row917c{id: id, want: want, raw: true,
			pre:  func(*testing.T, string) map[string]string { return env },
			args: lit917c(args...)}
	}
	rows := []row917c{
		sub("I4-M1 mcp usage", 1, nil, "mcp"),
		sub("I4-M2 mcp flags", 1, nil, "mcp", "inspect", "-nope"),
		sub("I4-M3 mcp-tools", 1, nil, "mcp", "inspect", "-mcp-tools", "a=x"),
		sub("I4-M4 empty root", 1, nil, "mcp", "inspect", "-root", " ", "-mcp-http", "a=https://h"),
		sub("I4-M5 no server", 1, nil, "mcp", "inspect"),
		sub("I4-M6 no alias", 1, nil, "mcp", "inspect", "-mcp-stdio", "x"),
		sub("I4-M7 bad specification", 1, nil, "mcp", "inspect", "-mcp-stdio", "a="),
		sub("I4-M8 mcp-env form", 1, nil, "mcp", "inspect", "-mcp-stdio", "a=x", "-mcp-env", "bad"),
		sub("I4-M9 pin store unavailable", 1, nil, "mcp", "inspect", "-root", "/nonexistent-917c", "-mcp-stdio", "a=x"),
		sub("I4-M10 digest format", 1, nil, "mcp", "approve", "-mcp-http", "a="+f.url, "-digest", "bad", "-connection", badHex),
		sub("I4-M11 endpoint userinfo", 1, nil, "mcp", "inspect", "-mcp-http", "a=http://u:p@127.0.0.1:1"),
		sub("I4-M12 launch invalid", 1, nil, "mcp", "inspect", "-mcp-stdio", "a=/nonexistent-917c/server"),
		{id: "I4-M13 env unset", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return []string{"mcp", "inspect", "-root", tmp, "-mcp-stdio", "a=" + exe(t, tmp), "-mcp-env", "a=GOLEM_UNSET_917C"}
		}},
		sub("I4-M15 connection mismatch", 1, nil, "mcp", "approve", "-mcp-http", "a="+f.url, "-digest", mcpDigestA, "-connection", badHex),
		{id: "I4-M16 digest mismatch", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			root := t.TempDir()
			conn := mcpConnection(t, root, "-mcp-http", "a="+f.url)
			return []string{"mcp", "approve", "-root", root, "-mcp-http", "a=" + f.url, "-digest", mcpDigestB, "-connection", conn}
		}},
		sub("I4-M17 server unavailable", 1, nil, "mcp", "inspect", "-mcp-http", "a=http://127.0.0.1:1"),
		sub("I4-M20 unknown command", 1, nil, "nonesuch"),
		// The refusal is fatal only under -p; the REPL reports it as a problem
		// and starts. It exits 1 under -p, not 2: it is not a usage error.
		{id: "I4-M21 mcp catalog admission -p", want: 1, raw: true, args: func(t *testing.T, tmp string) []string {
			return append(liveArgs917c(t, tmp), "-p", "hi", "-mcp-http", "a="+f.url)
		}},
		sub("I4-D1 models flags", 1, nil, "models", "-nope"),
		sub("I4-D2 models json with probe-all", 1, nil, "models", "-json", "-probe-all"),
		sub("I4-D3 models config missing", 1, nil, "models", "-config", "/nonexistent-917c/models.json"),
		sub("I4-D4 models root missing", 1, nil, "models", "-root", "/nonexistent-917c"),
		sub("I4-D6 models base-url", 1, nil, "models", "-base-url", "bogus"),
		sub("I4-D7 models allow-destination", 1, nil, "models", "-allow-destination", "bogus"),
		sub("I4-D7 models ollama-url", 1, nil, "models", "-ollama-url", "ftp://x"),
		sub("I4-O1 ops flags", 1, nil, "ops", "-nope"),
		sub("I4-O2 ops argument", 1, nil, "ops", "extra"),
		sub("I4-O3 ops json watch", 1, nil, "ops", "-json", "-watch"),
		sub("I4-O5 ops watch without terminal", 1, nil, "ops", "-watch"),
		sub("I4-O7 ops config missing", 1, nil, "ops", "-config", "/nonexistent-917c/models.json"),
		sub("I4-W1 workbench flags", 1, nil, "workbench", "-nope"),
		sub("I4-W2 workbench argument", 1, nil, "workbench", "extra"),
		sub("I4-W3 workbench without terminal", 1, nil, "workbench"),
	}
	run917cRows(t, rows)
}

// authorErr917c runs the -goal flow (runAgentflowAuthorWithClient) over a
// temp root with a scripted planner and a stub AgentFlow client, and returns
// its error.
func authorErr917c(t *testing.T, caller agent.ModelCaller, client afLocker, approver agent.Approver, mutate func(root string) (string, flags)) error {
	t.Helper()
	root := t.TempDir()
	sess := newTestSession(t, caller, root)
	f := flags{goal: "x", goalSet: true}
	runRoot := root
	if mutate != nil {
		runRoot, f = mutate(root)
	}
	return runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, nil, sess, f, runRoot, client, approver)
}

// TestMachineBytes917CExitCodesProducers pins the rows an argv cannot reach
// by calling the real producer and passing its error through main's
// finishCLI. Every row exits 1 (none is a usage error) except where noted.
//
// Not pinned here (no production seam reaches them on every host):
//
//	I2-03  -sandbox-developer-dir: outcome depends on the host's selected Xcode
//	I2-05  -strict-approval network-denied variant: the first validation fails first
//	I2-21  -scratch: neither TMPDIR inside the workspace nor a missing TMPDIR refuses at startup (exit 0)
//	I3-A4  segment flag missing: the editor never produces it with a fake terminal
//	I3-B2  authoring unsupported: exists only on non-unix builds
//	I3-C1  resolve plan/brief/handoff: filepath.Abs fails only when Getwd fails
//	I4-M8  mcp -root resolve: the same Getwd failure
//	I4-M18 admission canceled: only the 30 s connect timeout produces it
//	I4-O4  ops -watch on Windows: build-tagged
//	I4-O6  ops -watch with TERM=dumb: needs a terminal on stdout
//	I4-W4  workbench models.json: the terminal check fires first
//	I4-W5  workbench listen failure: needs file-descriptor exhaustion
//	I4-D5  agent chain: config validation rejects an unknown role first
//
// Defensive I2 §C guard rows kept in main.go (not deleted, #934):
//
//	parseOutputFormat, newAllowToolSet, planActiveRoute, PlanOptionalUseCaseRoute,
//	BuildNetworkPlan, buildWorkspaceTools, newCanaryBinding, NewConfiguredSecrets,
//	newDispatchTool, buildDelegateToolWithObserver, NewVerifierSlot, slot.Set.
//	Earlier validation prevents normal arrival, but Go error returns are never
//	silently discarded, and #917's "golem stopped" fallback bounds any unexpected
//	or TOCTOU failure safely.
func TestMachineBytes917CExitCodesProducers(t *testing.T) {
	ctx := context.Background()
	cause := errors.New("cause")
	submit := func(t *testing.T) []agent.ModelResult { return []agent.ModelResult{submitPlanCall(validIRJSON(t))} }
	badJSON := func(t *testing.T) string {
		p := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	signingFixture := func(t *testing.T) (root, data string, s *checkpointStore) {
		root, data = t.TempDir(), t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return root, data, s
	}
	guard := func(body string) func(t *testing.T) error {
		return func(t *testing.T) error {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, ".agent"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".agent", "plan.lock.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			return guardExistingPlan(root)
		}
	}

	rows := []struct {
		id   string
		want int
		err  func(t *testing.T) error
	}{
		{"I2-13 startup question EOF", 1, func(t *testing.T) error {
			_, err := startupPromptYN(strings.NewReader(""), io.Discard)(ctx, "q ")
			return maybeUsageError(err, false)
		}},
		{"I2-16 checkpoint store", 1, func(t *testing.T) error {
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := openCheckpointStore(ctx, testGetenv(file), t.TempDir())
			if err == nil {
				t.Fatal("the producer returned no error")
			}
			return fmt.Errorf("golem: checkpoint store: %w", err)
		}},
		{"I2-17 signing key permissions", 1, func(t *testing.T) error {
			root, data, s := signingFixture(t)
			key := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
			if _, _, err := signing.LoadOrCreateEd25519(key); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(key, 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := loadMutationSigning(ctx, testGetenv(data), root, s, nil)
			return err
		}},
		{"I2-17 signing key not regular", 1, func(t *testing.T) error {
			root, data, s := signingFixture(t)
			key := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
			if err := os.MkdirAll(key, 0o700); err != nil {
				t.Fatal(err)
			}
			_, _, err := loadMutationSigning(ctx, testGetenv(data), root, s, nil)
			return err
		}},
		{"I2-18 mutation history", 1, func(t *testing.T) error {
			root, data, s := signingFixture(t)
			checkpointSQL(t, s.db, `INSERT INTO mutation_receipts (mutation_id,intent_json) VALUES (?, '{}')`, "unchecked")
			_, _, err := loadMutationSigning(ctx, testGetenv(data), root, s, nil)
			return err
		}},
		{"I2-19 checkpoint recovery", 1, func(t *testing.T) error {
			root, data, s := signingFixture(t)
			_, j, err := buildWriteTools(root, s, func(k string) string {
				if k == "XDG_DATA_HOME" {
					return data
				}
				return ""
			}, func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			err = j.recoverStartup(ctx, func(string) {})
			if err == nil {
				t.Fatal("the producer returned no error")
			}
			return fmt.Errorf("golem: checkpoint recovery: %w", err)
		}},
		{"I2-20 checkpoint state", 1, func(t *testing.T) error {
			_, _, s := signingFixture(t)
			_ = s.Close()
			_, err := s.countState(ctx, checkpointUndoing)
			if err == nil {
				t.Fatal("the producer returned no error")
			}
			return fmt.Errorf("golem: checkpoint state: %w", err)
		}},

		{"I3-A1 line source close", 1, func(t *testing.T) error {
			return withLineSource(&countingSource{closeIn: cause}, func(lineSource) error { return nil })
		}},
		{"I3-A2 line too long", 1, func(t *testing.T) error {
			sess := newTestSession(t, &scriptCaller{}, t.TempDir())
			src := newScannerSource(strings.NewReader(strings.Repeat("a", maxGoalBytes+1)), io.Discard)
			return runREPL(ctx, src, io.Discard, nil, sess)
		}},
		{"I3-A3 stdin read", 1, func(t *testing.T) error {
			sess := newTestSession(t, &scriptCaller{}, t.TempDir())
			in, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			_ = in.Close()
			return runREPL(ctx, newScannerSource(in, io.Discard), io.Discard, nil, sess)
		}},
		{"I3-A4 terminator swallowed", 1, func(t *testing.T) error {
			f := newKeyFilter(strings.NewReader("a\nb\n"), maxGoalBytes)
			tm := term.NewTerminal(termHarness{f}, "> ")
			tm.SetBracketedPasteMode(true)
			if _, err := tm.ReadLine(); err != nil {
				t.Fatal(err)
			}
			_, err := tm.ReadLine()
			return err
		}},
		{"I3-A5 paste too large", 1, func(t *testing.T) error {
			f := newKeyFilter(strings.NewReader(pasteOn+"abcdefghijkl"+pasteOff+"tail\r"), 8)
			_, err := drain(t, f)
			return err
		}},
		{"I3-A6 terminal restore", 1, func(t *testing.T) error {
			ops := &fakeTermOps{restoreErr: cause}
			f := newEditorFixture(t, editorOpts{in: strings.NewReader("hello\r"), ops: ops})
			_, _, err := f.readGoal(t)
			return err
		}},
		{"I3-A7 model restore", 1, func(t *testing.T) error {
			fx := newModelSwitchFixture(t, "")
			var err error
			fx.withSession(t, []string{"-interceptors"}, func(t *testing.T, sess *replSession) {
				installModelRecipe(sess, &recipe.ModelHint{Role: "swap"})
				out := &recipeAfterRunWriter{match: "done", after: func() { _ = sess.runtime.Close() }}
				err = runREPL(t.Context(), newCountingSource(sess, "/review-change project\nnext goal\n"), out, nil, sess)
			})
			return err
		}},

		{"I3-A8 no final answer", 1, func(t *testing.T) error {
			caller := &scriptCaller{responses: []agent.ModelResult{{Response: provider.ChatResponse{Content: ""}}}}
			return runOneShot(ctx, io.Discard, io.Discard, nil, newTestSession(t, caller, t.TempDir()), "anything")
		}},
		{"I3-B1 planner interrupted", 1, func(t *testing.T) error {
			root := t.TempDir()
			interrupts := make(chan struct{}, 1)
			runner := goalProbeRunner{interrupt: "--version", interrupts: interrupts}
			return runAgentflowAuthorWithClient(ctx, io.Discard, io.Discard, interrupts, newTestSession(t, &scriptCaller{}, root),
				flags{goal: "x", goalSet: true}, root, agentflow.NewClient(runner, root), nil)
		}},
		{"I3-B3 planner lock", 1, func(t *testing.T) error {
			t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
			return authorErr917c(t, &scriptCaller{}, &stubLocker{}, nil, nil)
		}},
		{"I3-B4 existing plan unreadable", 1, func(t *testing.T) error {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, ".agent", "plan.lock.json"), 0o700); err != nil {
				t.Fatal(err)
			}
			return guardExistingPlan(root)
		}},
		{"I3-B5 plan not JSON", 1, guard("{")},
		{"I3-B6 plan not scaffold", 1, guard("{}")},
		{"I3-B7 plan locked", 1, guard(`{"schema_version":"1","objective":"","steps":[],"locked":true}`)},
		{"I3-B8 plan draft", 1, guard(`{"schema_version":"1","objective":"o","steps":[],"locked":false}`)},
		{"I3-B9 planner workspace", 1, func(t *testing.T) error {
			return authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{}, fixedApprover(true), func(root string) (string, flags) {
				return filepath.Join(root, "missing"), flags{goal: "x", goalSet: true}
			})
		}},
		{"I3-B10 approval denied", 1, func(t *testing.T) error {
			return authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{}, fixedApprover(false), nil)
		}},
		{"I3-B11 agentflow init", 1, func(t *testing.T) error {
			return authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{initErr: &agentflow.CommandError{Cmd: "init", Exit: 1}}, fixedApprover(true), nil)
		}},
		{"I3-B12 lock-plan", 1, func(t *testing.T) error {
			term := &agentflow.CommandError{Cmd: "lock-plan", Exit: 1, Errors: []agentflow.StructuredError{{Code: "invalid_arguments", Message: "boom"}}}
			return authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{lockErrs: []error{term}}, fixedApprover(true), nil)
		}},
		{"I3-B13 after plan lock", 1, func(t *testing.T) error {
			return authorErr917c(t, &scriptCaller{responses: submit(t)}, &stubLocker{materializeErr: &agentflow.CommandError{Cmd: "workflow-contract", Exit: 1}}, fixedApprover(true), nil)
		}},
		{"I3-B14 planner rejected", 1, func(t *testing.T) error {
			verr := &agentflow.CommandError{Cmd: "lock-plan", Exit: 1, Errors: []agentflow.StructuredError{{Code: "validation_error", Message: "m"}}}
			return authorErr917c(t, &scriptCaller{responses: append(submit(t), submit(t)...)}, &stubLocker{lockErrs: []error{verr, verr}}, fixedApprover(true), nil)
		}},
		{"I3-B15 planner run", 1, func(t *testing.T) error {
			return authorErr917c(t, &repairFailureCaller{first: submitPlanCall(validIRJSON(t)), err: cause}, &stubLocker{lockErrs: []error{&agentflow.CommandError{Cmd: "lock-plan", Exit: 1, Errors: []agentflow.StructuredError{{Code: "validation_error", Message: "m"}}}}}, fixedApprover(true), nil)
		}},
		{"I3-B16 no submission", 1, func(t *testing.T) error {
			return authorErr917c(t, &captureCaller{answer: "no submission"}, &stubLocker{}, nil, nil)
		}},
		{"I3-C4 evidence sidecar not JSON", 1, func(t *testing.T) error {
			_, err := readEvidenceSidecar(badJSON(t))
			return err
		}},
		{"I3-C4 task brief not JSON", 1, func(t *testing.T) error {
			_, err := readExternalTaskBrief(badJSON(t), agentflow.Plan{})
			return err
		}},
		{"I3-C5 evidence entry", 1, func(t *testing.T) error {
			p := filepath.Join(t.TempDir(), "e.json")
			if err := os.WriteFile(p, []byte(`{"id":"x"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readEvidenceSidecar(p)
			return err
		}},
		{"I3-C6 task brief trailing JSON", 1, func(t *testing.T) error {
			p := filepath.Join(t.TempDir(), "b.json")
			if err := os.WriteFile(p, []byte("{} {}"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readExternalTaskBrief(p, agentflow.Plan{})
			return err
		}},
		{"I3-D1 write Agentflow status", 3, func(t *testing.T) error {
			closed, err := os.Create(filepath.Join(t.TempDir(), "closed"))
			if err != nil {
				t.Fatal(err)
			}
			_ = closed.Close()
			return runAgentflowStatusWithRunner(ctx, closed, t.TempDir(), true, &recoveryRunner{payload: []byte(`{"state":"complete"}`)})
		}},

		{"I4-M14 pin unavailable", 1, func(t *testing.T) error {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			f := newTrustHTTPFixture(t)
			root := t.TempDir()
			conn := mcpConnection(t, root, "-mcp-http", "a="+f.url)
			pins, err := mcpclient.NewPinStore(root)
			if err != nil {
				t.Fatal(err)
			}
			inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), mcpclient.HTTPServer("a", f.url), pins)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(inspection.PinPath)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			out, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-http", "a="+f.url)
			if err != nil {
				t.Fatal(err)
			}
			digest := out[strings.Index(out, "candidate: ")+len("candidate: "):]
			digest = digest[:strings.IndexByte(digest, '\n')]
			_, _, err = trustCommand(t, "approve", "-root", root, "-mcp-http", "a="+f.url, "-digest", digest, "-connection", conn)
			return err
		}},
		{"I4-M19 write inspection", 1, func(t *testing.T) error {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			f := newTrustHTTPFixture(t)
			closed, err := os.Create(filepath.Join(t.TempDir(), "closed"))
			if err != nil {
				t.Fatal(err)
			}
			_ = closed.Close()
			return runMCPTrust(ctx, []string{"inspect", "-root", t.TempDir(), "-mcp-http", "a=" + f.url}, closed, io.Discard)
		}},
	}
	for _, r := range rows {
		t.Run(r.id, func(t *testing.T) {
			err := r.err(t)
			if err == nil {
				t.Fatal("the producer returned no error")
			}
			t.Logf("producer error: %.200v", err)
			if got := finishCLI(err, fatalContext{}, io.Discard); got != r.want {
				t.Errorf("exit = %d, want %d (%v)", got, r.want, err)
			}
		})
	}
}

// TestMachineBytes917CExitCodesProducersHeadless runs the C0 producer rows
// reachable under -p through runCLI + finishCLI (not just finishCLI alone) to
// prove they stay at exit 1 and are never misclassified as exit-2 usage errors (#934).
func TestMachineBytes917CExitCodesProducersHeadless(t *testing.T) {
	ctx := context.Background()
	writeHeadless := func(t *testing.T, tmp string) []string {
		return append(liveArgs917c(t, tmp), "-p", "hi", "-allow-tool", "write_file")
	}
	t.Run("I2-20 checkpoint state -p", func(t *testing.T) {
		root, data := t.TempDir(), t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(data), root)
		if err != nil {
			t.Fatal(err)
		}
		// Recovery visits only open rows. An unknown state reaches the
		// countSummary check after recovery on the next startup.
		checkpointSQL(t, s.db, `PRAGMA ignore_check_constraints=ON`)
		checkpointSQL(t, s.db, `INSERT INTO checkpoints (created_at, goal, state) VALUES ('2026-01-01T00:00:00Z', 'test', 'invalid')`)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		got := runC2(t, map[string]string{"XDG_DATA_HOME": data}, writeHeadless(t, root)...)
		wantC2(t, got, "golem: the checkpoint store could not be read", 1)
	})
	run917cRows(t, []row917c{
		{
			id: "I2-16 checkpoint store -p", want: 1, raw: true,
			pre: func(t *testing.T, _ string) map[string]string {
				data := t.TempDir()
				if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			},
			args: writeHeadless,
		},
		{
			id: "I2-17 signing key permissions -p", want: 1, raw: true,
			pre: func(t *testing.T, _ string) map[string]string {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX modes")
				}
				data := t.TempDir()
				key := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
				if err := os.MkdirAll(filepath.Dir(filepath.Dir(key)), 0o700); err != nil {
					t.Fatal(err)
				}
				if _, _, err := signing.LoadOrCreateEd25519(key); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(key, 0o644); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			},
			args: writeHeadless,
		},
		{
			id: "I2-17 signing key not regular -p", want: 1, raw: true,
			pre: func(t *testing.T, _ string) map[string]string {
				if runtime.GOOS == "windows" {
					t.Skip("POSIX modes")
				}
				data := t.TempDir()
				key := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
				if err := os.MkdirAll(key, 0o700); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			},
			args: writeHeadless,
		},
		{
			id: "I2-18 mutation history -p", want: 1, raw: true,
			pre: func(t *testing.T, tmp string) map[string]string {
				data := t.TempDir()
				s, err := openCheckpointStore(ctx, testGetenv(data), tmp)
				if err != nil {
					t.Fatal(err)
				}
				checkpointSQL(t, s.db, `INSERT INTO mutation_receipts (mutation_id,intent_json) VALUES (?, '{}')`, "unchecked")
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			},
			args: writeHeadless,
		},
		{
			id: "I2-19 checkpoint recovery -p", want: 1, raw: true,
			pre: func(t *testing.T, tmp string) map[string]string {
				data := t.TempDir()
				s, err := openCheckpointStore(ctx, testGetenv(data), tmp)
				if err != nil {
					t.Fatal(err)
				}
				tools, j, err := buildWriteTools(tmp, s, testGetenv(data), nil)
				if err != nil {
					t.Fatal(err)
				}
				beginTestTurn(t, j, "crash")
				if res := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); res.IsError {
					t.Fatal(res.Content)
				}
				checkpointSQL(t, s.db, `UPDATE checkpoint_files SET forward_mutation_id = NULL`)
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				return map[string]string{"XDG_DATA_HOME": data}
			},
			args: writeHeadless,
		},
		{
			id: "I2-22 trace dir inside workspace -p", want: 1, raw: true,
			pre: func(_ *testing.T, tmp string) map[string]string {
				return map[string]string{"XDG_DATA_HOME": filepath.Join(tmp, "data")}
			},
			args: func(t *testing.T, tmp string) []string {
				return append(liveArgs917c(t, tmp), "-trace", "-p", "hi")
			},
		},
		{
			id: "I2-23 root is a file -p", want: 1, raw: true,
			args: func(t *testing.T, tmp string) []string {
				f := filepath.Join(tmp, "file")
				if err := os.WriteFile(f, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				args := append(liveArgs917c(t, tmp), "-p", "hi")
				for i, a := range args {
					if a == tmp {
						args[i] = f
					}
				}
				return args
			},
		},
		{
			id: "I3-A8 no final answer -p", want: 1, raw: true,
			args: func(t *testing.T, tmp string) []string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/models":
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
					case "/v1/chat/completions":
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":0,\"total_tokens\":1}}\n\ndata: [DONE]\n\n")
					default:
						http.NotFound(w, r)
					}
				}))
				t.Cleanup(srv.Close)
				cfg := cfg857(t, prov857("local", srv.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
				return append(append([]string{}, quiet917c...), "-config", cfg, "-root", tmp, "-p", "hi")
			},
		},
	})
}
