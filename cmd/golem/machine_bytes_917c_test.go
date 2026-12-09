package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/mcpclient"
)

// These tests freeze the exit code of every fatal-line row #917 PR C rewords,
// so the rewording cannot move one. Every expected value is the exit code the
// unchanged tree returns, written as a literal, never derived from the code
// under test. The rows carry the inventory ids (I1 flags, I2 setup, I3 modes,
// I4 subcommands and MCP) so a failure names the row.
//
// Today's oddities are kept on purpose: -plan or -goal with -p exits 2 (only
// -agentflow-status and -agentflow-resume veto the headless exit), sandbox
// flag errors exit 1 under -p, and "write Agentflow status" exits 1.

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
		{id: "I1-25 plan with p", want: 2, args: lit917c("-plan", "x", "-p", "hi")},
		{id: "I1-25 goal with p", want: 2, args: lit917c("-goal", "g", "-p", "hi")},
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
		setup917c("I2-02 sandbox-read-root -p", 1, "-sandbox", "seatbelt", "-sandbox-read-root", "/nonexistent-917c", "-p", "hi"),
		setup917c("I2-04 sandbox unavailable", 1, "-sandbox", foreignSandbox917c()),
		setup917c("I2-04 sandbox unavailable -p", 1, "-sandbox", foreignSandbox917c(), "-p", "hi"),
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

// TestMachineBytes917CExitCodesProducers pins the rows an argv cannot reach
// without a production seam: a real producer (named in the comment) or, where
// the producer needs a whole AgentFlow, terminal or checkpoint fixture, an
// error shaped as the producer's return site builds it, goes through main's
// finishCLI. Each expected value is today's exit code.
func TestMachineBytes917CExitCodesProducers(t *testing.T) {
	ctx := context.Background()
	pathErr := &fs.PathError{Op: "read", Path: "/dev/stdin", Err: syscall.EIO}
	cause := errors.New("cause")

	// Real producers.
	_, promptErr := startupPromptYN(strings.NewReader(""), io.Discard)(ctx, "q ")
	data := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, storeErr := openCheckpointStore(ctx, func(k string) string {
		if k == "XDG_DATA_HOME" {
			return data
		}
		return ""
	}, t.TempDir())
	guard := func(body string) error {
		root := t.TempDir()
		if body != "" {
			if err := os.MkdirAll(filepath.Join(root, ".agent"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".agent", "plan.lock.json"), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return guardExistingPlan(root)
	}
	var plan agentflow.Plan
	parseErr := decodeAgentflowPlanJSON([]byte("[]"), &plan)
	closed, err := os.Create(filepath.Join(t.TempDir(), "closed"))
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	statusErr := runAgentflowStatusWithRunner(ctx, closed, t.TempDir(), true, &recoveryRunner{payload: []byte(`{"state":"complete"}`)})
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	f := newTrustHTTPFixture(t)
	trustErr := runMCPTrust(ctx, []string{"inspect", "-root", t.TempDir(), "-mcp-http", "a=" + f.url}, closed, io.Discard)

	rows := []struct {
		id   string
		err  error
		want int
	}{
		{"I2-03 sandbox-developer-dir", fmt.Errorf("golem: -sandbox-developer-dir: %w", cause), 1},
		{"I2-05 strict-approval network-denied", fmt.Errorf("golem: sandbox: network-denied variant for -strict-approval: %w", cause), 1},
		{"I2-13 startup question EOF", maybeUsageError(promptErr, false), 1},
		{"I2-16 checkpoint store", fmt.Errorf("golem: checkpoint store: %w", storeErr), 1},
		{"I2-17 signing key", &signingKeyError{keyPath: "/k", mutationID: "m", kid: "a", fileKid: "b"}, 1},
		{"I2-18 mutation history", &mutationHistoryError{cause: cause}, 1},
		{"I2-19 checkpoint recovery", fmt.Errorf("golem: checkpoint recovery: %w", cause), 1},
		{"I2-20 checkpoint state", fmt.Errorf("golem: checkpoint state: %w", cause), 1},
		{"I2-21 scratch exec tools", fmt.Errorf("golem: build exec tools: %w", cause), 1},

		{"I3-A1 line source close", &lineSourceCloseError{cause: cause}, 1},
		{"I3-A2 line too long", bufio.ErrTooLong, 1},
		{"I3-A3 stdin read", pathErr, 1},
		{"I3-A4 segment flag", errSegmentFlagMissing, 1},
		{"I3-A4 terminator swallowed", errTerminatorSwallowed, 1},
		{"I3-A5 paste too large", errors.Join(errPasteTooLarge, pathErr), 1},
		{"I3-A6 terminal restore", errors.Join(pathErr, syscall.ENOTTY), 1},
		{"I3-A7 model restore", errors.Join(errModelRestoreFailed, &modelRestoreError{cause: cause}), 1},
		{"I3-A8 no final answer -p", errors.New("one-shot: model produced no final answer"), 1},
		{"I3-B1 planner interrupted", errPlannerInterrupted, 1},
		{"I3-B2 authoring unsupported", errAgentflowAuthoringUnsupported, 1},
		{"I3-B3 planner lock", fmt.Errorf("acquire planner lock: %w", pathErr), 1},
		{"I3-B4 existing plan unreadable", fmt.Errorf("refusing to plan: cannot read existing %s: %w", "/p", pathErr), 1},
		{"I3-B5 plan not JSON", guard("{"), 1},
		{"I3-B6 plan not scaffold", guard("{}"), 1},
		{"I3-B7 plan locked", guard(`{"schema_version":"1","objective":"","steps":[],"locked":true}`), 1},
		{"I3-B8 plan draft", guard(`{"schema_version":"1","objective":"o","steps":[],"locked":false}`), 1},
		{"I3-B9 planner workspace", fmt.Errorf("planner workspace: %w", pathErr), 1},
		{"I3-B10 approval denied", errors.New("plan approval denied; plan was not locked; denied plan saved for reference: /tmp/p.json"), 1},
		{"I3-B11 agentflow init", fmt.Errorf("agentflow init: %w", cause), 1},
		{"I3-B12 lock-plan", fmt.Errorf("agentflow lock-plan: %w", cause), 1},
		{"I3-B13 after plan lock", fmt.Errorf("materialize Agentflow workflow contract after plan lock: %w", cause), 1},
		{"I3-B14 planner rejected", errPlannerRejected, 1},
		{"I3-B15 planner run", fmt.Errorf("provider: %w", cause), 1},
		{"I3-B16 no submission", fmt.Errorf("%w: %w", errPlannerNoSubmission, &runStoppedError{}), 1},
		{"I3-C1 resolve plan", fmt.Errorf("resolve plan: %w", pathErr), 1},
		{"I3-C3 parse plan", fmt.Errorf("parse plan: %w", parseErr), 1},
		{"I3-C4 parse evidence", fmt.Errorf("parse evidence sidecar: %w", cause), 1},
		{"I3-C5 evidence entry", errors.New("evidence sidecar entry 1 requires id, claim, and source"), 1},
		{"I3-C6 task brief trailing", errors.New("parse task brief: trailing JSON"), 1},
		{"I3-D1 write Agentflow status", statusErr, 1},

		{"I4-M8 resolve workspace", errors.New("mcp: -root: cannot resolve the workspace directory"), 1},
		{"I4-M14 pin unavailable", &mcpclient.AdmissionError{Alias: "a", Reason: "pin_unavailable"}, 1},
		{"I4-M18 canceled", &mcpclient.AdmissionError{Alias: "a", Reason: "canceled"}, 1},
		{"I4-M19 write inspection", trustErr, 1},
		{"I4-D5 agent chain", fmt.Errorf("providerbootstrap: resolve agent chain: %w", cause), 1},
		{"I4-O4 watch on Windows", errors.New("golem ops: -watch is not supported on Windows"), 1},
		{"I4-O6 watch dumb terminal", errors.New("golem ops: -watch needs an ANSI terminal (TERM=dumb)"), 1},
		{"I4-W4 workbench models.json", errors.New("golem workbench: models.json not loaded"), 1},
		{"I4-W5 workbench listen", fmt.Errorf("golem workbench: workbenchhttp: listen loopback: %w", &net.OpError{Op: "listen", Err: cause}), 1},
	}
	for _, r := range rows {
		t.Run(r.id, func(t *testing.T) {
			if r.err == nil {
				t.Fatal("the producer returned no error")
			}
			if got := finishCLI(r.err, fatalContext{}, io.Discard); got != r.want {
				t.Errorf("exit = %d, want %d (%v)", got, r.want, r.err)
			}
		})
	}
}
