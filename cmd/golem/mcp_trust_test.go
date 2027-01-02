package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/mcpclient"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const mcpDigestA = "sha256:d076c0d77d90e89d7022d158c501320cb52ff0acfb18157506f397b195feb99e"
const mcpDigestB = "sha256:5ed6cdea197afcbc274e95c7b9eb7fa76263b49fb300dd5a43409054e2ae9bf3"

type trustHTTPFixture struct {
	server  *gomcp.Server
	url     string
	calls   atomic.Int32
	deletes atomic.Int32
	// requests counts every HTTP request, so tests can prove no contact.
	requests atomic.Int32
	// down makes every request fail, so a pinned endpoint becomes unavailable.
	down atomic.Bool
}

func newTrustHTTPFixture(t *testing.T) *trustHTTPFixture {
	t.Helper()
	f := &trustHTTPFixture{server: gomcp.NewServer(&gomcp.Implementation{Name: "trust-test", Version: "1"}, nil)}
	f.set("Read\nfile", map[string]any{"type": "object"})
	handler := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server { return f.server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		if r.Method == http.MethodDelete {
			f.deletes.Add(1)
		}
		if f.down.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	f.url = httpServer.URL
	return f
}
func (f *trustHTTPFixture) set(description string, schema any) {
	f.server.AddTool(&gomcp.Tool{Name: "read", Description: description, InputSchema: schema}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		f.calls.Add(1)
		return &gomcp.CallToolResult{}, nil
	})
}
func trustCommand(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	in, out, diag := runTestFiles(t)
	err := run(append([]string{"mcp"}, args...), in, out, diag)
	return readRunTestFile(t, out), readRunTestFile(t, diag), err
}

// mcpConnection returns the candidate connection fingerprint that
// `golem mcp inspect` prints for one server specification under root.
func mcpConnection(t *testing.T, root, flag, spec string) string {
	t.Helper()
	out, _, err := trustCommand(t, "inspect", "-root", root, flag, spec)
	if err != nil {
		t.Fatal(err)
	}
	const label = "connection candidate: "
	i := strings.Index(out, label)
	if i < 0 {
		t.Fatalf("inspect output lacks %q: %q", label, out)
	}
	line := out[i+len(label):]
	return line[:strings.IndexByte(line, '\n')]
}

func TestMCPTrustOperator(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	args := []string{"-root", root, "-mcp-http", "fs=" + f.url}
	out, diag, err := trustCommand(t, append([]string{"inspect"}, args...)...)
	if err != nil || diag != "" {
		t.Fatalf("inspect: %v %s", err, diag)
	}
	pins, err := mcpclient.NewPinStore(root)
	if err != nil {
		t.Fatal(err)
	}
	inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), mcpclient.HTTPServer("fs", f.url), pins)
	if err != nil {
		t.Fatal(err)
	}
	conn := inspection.CandidateConnection.Fingerprint
	want := "server \"fs\"\npin file: " + strconv.QuoteToGraphic(inspection.PinPath) + "\npinned: \ncandidate: " + mcpDigestA + "\nadded: mcp__fs__read\nconnection pinned: \nconnection candidate: " + conn + "\nconnection kind: http\nconnection origin: " + strconv.QuoteToGraphic(f.url) + "\ncandidate mcp__fs__read\n  description: \"Read file\"\n  inputSchema: \"{\\\"type\\\":\\\"object\\\"}\"\n"
	if out != want {
		t.Fatalf("inspect output\ngot %q\nwant %q", out, want)
	}
	if _, err := os.Stat(inspection.PinPath); !os.IsNotExist(err) {
		t.Fatalf("inspection wrote pin: %v", err)
	}
	for _, digest := range []string{"", "sha256:bad", "sha256:" + strings.Repeat("A", 64), mcpDigestB} {
		_, _, err := trustCommand(t, append(append([]string{"approve"}, args...), "-digest", digest, "-connection", conn)...)
		if err == nil {
			t.Fatalf("approved wrong digest %q", digest)
		}
		if _, err := os.Stat(inspection.PinPath); !os.IsNotExist(err) {
			t.Fatal("failed approval wrote pin")
		}
	}
	out, diag, err = trustCommand(t, append(append([]string{"approve"}, args...), "-digest", mcpDigestA, "-connection", conn)...)
	if err != nil || out != "" || diag != "mcp: approved server \"fs\" "+mcpDigestA+"; added: mcp__fs__read\n" {
		t.Fatalf("approve: %v stdout=%q stderr=%q", err, out, diag)
	}
	before, err := os.ReadFile(inspection.PinPath)
	if err != nil {
		t.Fatal(err)
	}
	f.set("Read\nfiles", map[string]any{"type": "object"})
	_, _, err = trustCommand(t, append(append([]string{"approve"}, args...), "-digest", mcpDigestA, "-connection", conn)...)
	if err == nil {
		t.Fatal("approved stale digest")
	}
	after, _ := os.ReadFile(inspection.PinPath)
	if string(after) != string(before) {
		t.Fatal("stale approval replaced pin")
	}
	out, diag, err = trustCommand(t, append(append([]string{"approve"}, args...), "-digest", mcpDigestB, "-connection", conn)...)
	if err != nil || out != "" || diag != "mcp: approved server \"fs\" "+mcpDigestB+"; changed: mcp__fs__read (description)\n" {
		t.Fatalf("changed approval: %v %q %q", err, out, diag)
	}
	// other's own fingerprint passes the connection check, so the refusal
	// proves the catalog digest itself is bound to the alias.
	otherConn := mcpConnection(t, root, "-mcp-http", "other="+f.url)
	requests := f.requests.Load()
	_, _, err = trustCommand(t, "approve", "-root", root, "-mcp-http", "other="+f.url, "-digest", mcpDigestB, "-connection", otherConn)
	var refusal *mcpclient.AdmissionError
	if !errors.As(err, &refusal) || refusal.Reason != "digest_mismatch" || f.requests.Load() == requests {
		t.Fatalf("digest under wrong alias = (%v, %d requests), want digest_mismatch after fetching the catalog", err, f.requests.Load()-requests)
	}
	if f.calls.Load() != 0 {
		t.Fatal("trust command invoked a tool")
	}
	for range f.server.Sessions() {
		t.Fatal("trust command left session open")
	}
}

func TestMCPTrustApproveRequiresConnection(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	if _, _, err := trustCommand(t, "approve", "-root", root, "-mcp-http", "fs="+f.url, "-digest", mcpDigestA); err == nil {
		t.Fatal("approve without -connection succeeded")
	}
	if n := f.requests.Load(); n != 0 {
		t.Fatalf("approve without -connection sent %d requests to the server", n)
	}
}

func TestMCPTrustArguments(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	for _, args := range [][]string{
		{}, {"unknown"}, {"inspect"}, {"inspect", "-mcp-http", f.url}, {"inspect", "-mcp-stdio", "env TOKEN=credential-value command"},
		{"inspect", "-mcp-http", "fs=" + f.url, "-mcp-http", "other=" + f.url},
		{"inspect", "-mcp-http", "fs=" + f.url, "extra"},
		{"inspect", "-mcp-http", "fs=" + f.url, "-mcp-tools", "fs=read"},
		{"inspect", "-root", "", "-mcp-http", "fs=" + f.url},
		{"inspect", "-root", filepath.Join(root, "missing"), "-mcp-http", "fs=" + f.url},
		{"inspect", "-mcp-stdio", `fs=env TOKEN=credential-value "`},
		{"inspect", "-mcp-http", "fs=", "-root", root},
	} {
		out, diag, err := trustCommand(t, args...)
		if err == nil || out != "" {
			t.Fatalf("args=%v err=%v out=%q", args, err, out)
		}
		if strings.Contains(diag+err.Error(), "credential-value") {
			t.Fatal("credentials leaked")
		}
	}
	// -digest and -connection are approve-only: inspect refuses them before
	// contacting the server.
	before := f.requests.Load()
	for _, extra := range [][]string{{"-connection", "hmac-sha256:" + strings.Repeat("0", 64)}, {"-digest", mcpDigestA}} {
		out, _, err := trustCommand(t, append([]string{"inspect", "-root", root, "-mcp-http", "fs=" + f.url}, extra...)...)
		if err == nil || err.Error() != "mcp: invalid command flags" || out != "" {
			t.Fatalf("inspect %s = (%v, %q), want \"mcp: invalid command flags\" and no output", extra[0], err, out)
		}
	}
	if n := f.requests.Load() - before; n != 0 {
		t.Fatalf("inspect with an approve-only flag sent %d requests", n)
	}
	t.Chdir(root)
	if _, _, err := trustCommand(t, "inspect", "-mcp-http", "fs="+f.url); err != nil {
		t.Fatalf("default root: %v", err)
	}
	t.Setenv("XDG_DATA_HOME", root)
	if _, _, err := trustCommand(t, "inspect", "-mcp-http", "fs="+f.url); err == nil || err.Error() != "mcp: pin store unavailable; check -root and the user data directory (golem/mcp-pins, including connection-hmac.pem)" {
		t.Fatalf("in-workspace pins = %v, want the pin store refusal with its hint", err)
	}
}

func TestMCPTrustEarlyOneShot(t *testing.T) {
	for _, kind := range []string{"absent", "mismatch", "unavailable", "store", "invalid", "unreadable"} {
		for _, format := range []string{"text", "json", "stream-json"} {
			t.Run(kind+"/"+format, func(t *testing.T) {
				config, root := writeRunLifecycleConfig(t)
				var providerCalls atomic.Int32
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					providerCalls.Add(1)
					http.Error(w, "unexpected provider bootstrap", 500)
				}))
				t.Cleanup(provider.Close)
				raw, err := os.ReadFile(config)
				if err != nil {
					t.Fatal(err)
				}
				// Replace the one base_url in the existing valid lifecycle config.
				start := strings.Index(string(raw), `"base_url": `) + len(`"base_url": `)
				end := start + strings.Index(string(raw)[start+1:], `"`) + 2
				raw = []byte(string(raw[:start]) + strconv.Quote(provider.URL) + string(raw[end:]))
				if err := os.WriteFile(config, raw, 0600); err != nil {
					t.Fatal(err)
				}
				f := newTrustHTTPFixture(t)
				pins, err := mcpclient.NewPinStore(root)
				if err != nil {
					t.Fatal(err)
				}
				endpoint := f.url
				if kind == "unavailable" {
					endpoint += "/?token=credential-value"
				}
				server := mcpclient.HTTPServer("fs", endpoint)
				inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
				if err != nil {
					t.Fatal(err)
				}
				var before []byte
				// Seed a matching pin wherever a record is in play, so
				// preflight passes and each kind reaches its own failure.
				if kind != "absent" && kind != "store" {
					if _, err := mcpclient.Approve(t.Context(), mcpClientImpl(), server, pins, mcpclient.ApprovalDigests{Catalog: mcpDigestA, Connection: inspection.CandidateConnection.Fingerprint}); err != nil {
						t.Fatal(err)
					}
					before, _ = os.ReadFile(inspection.PinPath)
				}
				if kind == "mismatch" || kind == "unreadable" {
					f.set("Read\nfiles", map[string]any{"type": "object"})
					if kind == "unreadable" {
						before = []byte("invalid pin")
						if err := os.WriteFile(inspection.PinPath, before, 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				switch kind {
				case "unavailable":
					f.down.Store(true)
				case "store":
					t.Setenv("XDG_DATA_HOME", root)
				case "invalid":
					f.server.AddTool(&gomcp.Tool{Name: "bad name", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) { return nil, nil })
				}
				in, out, diag := runTestFiles(t)
				err = run([]string{"-config", config, "-root", root, "-p", "hi", "-output-format", format, "-mcp-http", "fs=" + endpoint, "-no-project-context", "-no-git-context", "-no-rag"}, in, out, diag)
				if err == nil || exitCodeFor(err) != 1 {
					t.Fatalf("exit: %v (%d)", err, exitCodeFor(err))
				}
				want := ""
				if format != "text" {
					want = "{\"schema\":\"golem.result.v1\",\"status\":\"error\",\"answer\":null,\"stopReason\":null,\"model\":null,\"error\":{\"code\":\"mcp_untrusted\",\"message\":\"golem: MCP catalog admission failed\"},\"grounding\":null}\n"
				}
				if got := readRunTestFile(t, out); got != want {
					t.Fatalf("stdout=%q want=%q", got, want)
				}
				got := readRunTestFile(t, diag)
				if !strings.Contains(got, "mcp:") || strings.Contains(got, "credential-value") {
					t.Fatalf("diagnostics=%q", got)
				}
				reason := map[string]string{"absent": "pin_missing", "mismatch": "catalog_changed", "unavailable": "unavailable", "invalid": "invalid_catalog", "unreadable": "pin_unavailable"}[kind]
				if reason != "" && !strings.Contains(got, "warning: mcp: MCP server fs was not attached: "+mcpReasonWords[reason]+"; ") {
					t.Fatalf("diagnostics=%q, want reason %s", got, reason)
				}
				if providerCalls.Load() != 0 {
					t.Fatalf("provider requests=%d before MCP refusal", providerCalls.Load())
				}
				after, readErr := os.ReadFile(inspection.PinPath)
				if before != nil {
					if string(after) != string(before) {
						t.Fatal("changed pin")
					}
				} else if !os.IsNotExist(readErr) {
					t.Fatalf("created pin: %v", readErr)
				}
				for range f.server.Sessions() {
					t.Fatal("left MCP session open")
				}
			})
		}
	}
}

func TestMCPStartupSummary(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprint(empty), func(t *testing.T) {
			config, root := writeRunLifecycleConfig(t)
			f := newTrustHTTPFixture(t)
			if empty {
				f.server.RemoveTools("read")
			}
			in, out, diag := runTestFiles(t)
			// #857: -v, where the mcp line is now.
			args := []string{"-config", config, "-root", root, "-mcp-http", "fs=" + f.url, "-no-probe", "-no-cap-probe", "-no-git-context", "-no-project-context", "-no-rag", "-no-memory", "-no-session", "-no-auto-index", "-v"}
			if err := run(args, in, out, diag); err != nil {
				t.Fatal(err)
			}
			got := readRunTestFile(t, diag)
			count := 1
			if empty {
				count = 0
			}
			// #857 C13: the first pin is a neutral immediate line.
			if !strings.Contains(got, fmt.Sprintf("mcp: attached %d tool(s) from 1 configured server(s)\n", count)) || !strings.Contains(got, "mcp: pinned fs on first contact (") || strings.Contains(got, "blocked") {
				t.Fatalf("first pin: %q", got)
			}
			if strings.Contains(readRunTestFile(t, out), "pinned") {
				t.Fatal("notice on stdout")
			}
			f.set("changed", map[string]any{"type": "object"})
			in, out, diag = runTestFiles(t)
			if err := run(args, in, out, diag); err != nil {
				t.Fatal(err)
			}
			got = readRunTestFile(t, diag)
			if !strings.Contains(got, "mcp: attached 0 tool(s) from 1 configured server(s); blocked 1 alias(es): fs (catalog_changed)") || strings.Contains(got, "description: ") {
				t.Fatalf("blocked summary: %q", got)
			}
		})
	}
}

func TestMCPTrustStdioProcess(t *testing.T) {
	description := os.Getenv("GOLEM_MCP_TRUST_DESCRIPTION")
	if description == "" {
		return
	}
	srv := gomcp.NewServer(&gomcp.Implementation{Name: "fixture", Version: "1"}, nil)
	srv.AddTool(&gomcp.Tool{Name: "read", Description: description, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		return &gomcp.CallToolResult{}, nil
	})
	if err := srv.Run(context.Background(), &gomcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

const mcpEnvProbeMarker = "golem-mcp-envprobe"

// TestMCPEnvProbeProcess is not a test. Re-executed with mcpEnvProbeMarker,
// the test binary becomes a stdio MCP server whose one tool description
// reports the child's environment names, PROBE_TOKEN value and working
// directory, so each catalog digest and pin records what that launch saw.
func TestMCPEnvProbeProcess(t *testing.T) {
	if !slices.Contains(os.Args, mcpEnvProbeMarker) {
		return
	}
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		names = append(names, name)
	}
	slices.Sort(names)
	wd, _ := os.Getwd()
	raw, _ := json.Marshal(map[string]any{"names": names, "token": os.Getenv("PROBE_TOKEN"), "cwd": wd})
	srv := gomcp.NewServer(&gomcp.Implementation{Name: "envprobe", Version: "1"}, nil)
	srv.AddTool(&gomcp.Tool{Name: "probe", Description: string(raw), InputSchema: map[string]any{"type": "object"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		return &gomcp.CallToolResult{}, nil
	})
	if err := srv.Run(context.Background(), &gomcp.StdioTransport{}); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// TestMCPStdioRunsInRootWithNamedEnv drives the real CLI. The REPL launch pins
// the probe's catalog, then `golem mcp inspect` launches it again: matching
// pinned and candidate identities show both launches saw the same thing, and
// the candidate description shows what: the canonical -root as working
// directory and only the baseline plus the -mcp-env names.
func TestMCPStdioRunsInRootWithNamedEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the literal baseline below is the Unix one; Windows builds this test without running it")
	}
	config, root := writeRunLifecycleConfig(t)
	t.Setenv("PROBE_TOKEN", "probe-value")
	t.Setenv("GOLEM_MCP_ENV_CANARY", "canary-value")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := "probe=" + strconv.Quote(executable) + " -test.run=^TestMCPEnvProbeProcess$ -- " + mcpEnvProbeMarker
	in, out, diag := runTestFiles(t)
	// #857: -v, where the mcp line is now.
	if err := run([]string{"-config", config, "-root", root, "-mcp-stdio", spec, "-mcp-env", "probe=PROBE_TOKEN", "-no-probe", "-no-cap-probe", "-no-git-context", "-no-project-context", "-no-rag", "-no-memory", "-no-session", "-no-auto-index", "-v"}, in, out, diag); err != nil {
		t.Fatal(err)
	}
	if got := readRunTestFile(t, diag); !strings.Contains(got, "mcp: attached 1 tool(s) from 1 configured server(s)\n") {
		t.Fatalf("REPL startup: %q", got)
	}
	inspection, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-stdio", spec, "-mcp-env", "probe=PROBE_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	field := func(label string) string {
		t.Helper()
		i := strings.Index(inspection, "\n"+label)
		if i < 0 {
			t.Fatalf("inspect output lacks %q: %q", label, inspection)
		}
		line := inspection[i+1+len(label):]
		return line[:strings.IndexByte(line, '\n')]
	}
	if field("pinned: ") != field("candidate: ") || field("connection pinned: ") != field("connection candidate: ") {
		t.Fatalf("REPL and inspect launches differ: %q", inspection)
	}
	description, err := strconv.Unquote(field("candidate mcp__probe__probe\n  description: "))
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Names []string `json:"names"`
		Token string   `json:"token"`
		Cwd   string   `json:"cwd"`
	}
	if err := json.Unmarshal([]byte(description), &report); err != nil {
		t.Fatal(err)
	}
	var wantNames []string
	for _, name := range []string{"HOME", "LANG", "PATH", "PROBE_TOKEN", "TMPDIR", "USER"} {
		if _, ok := os.LookupEnv(name); ok {
			wantNames = append(wantNames, name)
		}
	}
	wantCwd, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Names, wantNames) || report.Token != "probe-value" || report.Cwd != wantCwd {
		t.Fatalf("child saw (%q, %q, %q), want (%q, probe-value, %q)", report.Names, report.Token, report.Cwd, wantNames, wantCwd)
	}
}

func TestMCPTrustDerivedAliases(t *testing.T) {
	if _, err := exec.LookPath("env"); err != nil {
		t.Skip("requires env command")
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The stdio allowlist strips TestMain's GORACE setting. Restore it
	// in these fixtures so each server shutdown avoids the exit sleep.
	const server = "env GORACE=atexit_sleep_ms=0 GOLEM_MCP_TRUST_DESCRIPTION="
	first := server + "first " + strconv.Quote(executable) + " -test.run=^TestMCPTrustStdioProcess$"
	second := server + "second " + strconv.Quote(executable) + " -test.run=^TestMCPTrustStdioProcess$"
	servers, err := parseMCPServers([]string{first, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if servers, err = withMCPPolicy(root, servers, 2, nil); err != nil {
		t.Fatal(err)
	}
	if servers[0].Alias != "env" || servers[1].Alias != "env2" {
		t.Fatalf("aliases=%v", servers)
	}
	mgr, warnings, err := connectMCP(t.Context(), root, servers, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(mgr.Tools()) != 2 || len(warnings) != 2 || len(mcpBlockedAliases(warnings)) != 0 {
		t.Fatalf("startup=%v %v", mgr.Tools(), warnings)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	for _, warning := range warnings {
		if !strings.Contains(warning.Error(), "use explicit alias= values for stable pins") {
			t.Fatalf("notice=%v", warning)
		}
	}
	pins, err := mcpclient.NewPinStore(root)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), servers[0], pins)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(prior.PinPath)
	if err != nil {
		t.Fatal(err)
	}
	// Configuration order changes ownership of derived names; there is no
	// transport fingerprint to silently reset the operator's alias decision.
	reordered, err := parseMCPServers([]string{second, first}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reordered, err = withMCPPolicy(root, reordered, 2, nil); err != nil {
		t.Fatal(err)
	}
	mgr, warnings, err = connectMCP(t.Context(), root, reordered, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(mgr.Tools()) != 0 || len(mcpBlockedAliases(warnings)) != 2 {
		t.Fatalf("reordered startup=%v %v", mgr.Tools(), warnings)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	candidate, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), reordered[1], pins)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-stdio", first); err == nil {
		t.Fatal("derived alias accepted for inspection")
	}
	out, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-stdio", "env2="+first)
	if err != nil || !strings.Contains(out, "server \"env2\"") || !strings.Contains(out, candidate.CandidateDigest) {
		t.Fatalf("env2 inspection=%q %v", out, err)
	}
	_, diag, err := trustCommand(t, "approve", "-root", root, "-mcp-stdio", "env2="+first, "-digest", candidate.CandidateDigest, "-connection", candidate.CandidateConnection.Fingerprint)
	if err != nil || !strings.Contains(diag, "changed: mcp__env2__read (description)") {
		t.Fatalf("env2 approval=%q %v", diag, err)
	}
	after, err := os.ReadFile(prior.PinPath)
	if err != nil || string(after) != string(before) {
		t.Fatal("env2 approval changed env pin")
	}
}

func TestMCPTrustInspectionQuoting(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	if _, _, err := trustCommand(t, "approve", "-root", root, "-mcp-http", "fs="+f.url, "-digest", mcpDigestA, "-connection", mcpConnection(t, root, "-mcp-http", "fs="+f.url)); err != nil {
		t.Fatal(err)
	}
	f.set("line\n\x00\x1b\u0081\u202e\xff", map[string]any{"type": "object", "description": "schema\n\x00\x1b\u0081\u202e"})
	out, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-http", "fs="+f.url)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"changed: mcp__fs__read (description, inputSchema)\n",
		`  description: "Read file"`,
		`  description: "line \x00\x1b\u0081\u202e�"`,
		`  inputSchema: "{\"description\":\"schema\\n\\u0000\\u001b\u0081\u202e\",\"type\":\"object\"}"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing literal %q in %q", want, out)
		}
	}
	for _, unsafe := range []string{"\x00", "\x1b", "\u0081", "\u202e"} {
		if strings.Contains(out, unsafe) {
			t.Fatalf("raw control %q in inspection", unsafe)
		}
	}
}

func TestMCPTrustDisjointDiffAndHint(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	f.server.RemoveTools("read")
	names := make([]string, 128)
	add := func(prefix string) {
		for i := range 128 {
			name := fmt.Sprintf("%s%03d", prefix, i)
			names[i] = name
			f.server.AddTool(&gomcp.Tool{Name: name, Description: "private remote prose", InputSchema: map[string]any{"type": "object", "description": "private schema body"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) { return nil, nil })
		}
	}
	add("a")
	servers := []mcpclient.Server{mcpclient.HTTPServer("fs", f.url+"/?token=credential-value")}
	mgr, _, err := connectMCP(t.Context(), root, servers, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	f.server.RemoveTools(names...)
	add("b")
	mgr, warnings, err := connectMCP(t.Context(), root, servers, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	if len(warnings) != 1 || len(mgr.Tools()) != 0 {
		t.Fatalf("disjoint catalog admitted: %v", warnings)
	}
	pins, err := mcpclient.NewPinStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), servers[0], pins); err != nil {
		t.Fatal(err)
	}
	message := warnings[0].Error()
	if strings.Count(message, "mcp__fs__") != 256 {
		t.Fatalf("diff omitted names: %s", message)
	}
	if strings.Index(message, "added:") > strings.Index(message, "removed:") {
		t.Fatal("diff order")
	}
	for _, secret := range []string{"credential-value", f.url, "private remote prose", "private schema body"} {
		if strings.Contains(message, secret) {
			t.Fatalf("diagnostic leaked %q", secret)
		}
	}
	wantHint := "review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=fs, then golem mcp approve with the -digest and -connection it prints"
	if !strings.HasSuffix(message, wantHint) {
		t.Fatalf("hint not bound: %s", message)
	}
}

func TestMCPTrustCleanupOnLaterFailure(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprint(mixed), func(t *testing.T) {
			config, root := writeRunLifecycleConfig(t)
			f := newTrustHTTPFixture(t)
			_, _, err := trustCommand(t, "approve", "-root", root, "-mcp-http", "fs="+f.url, "-digest", mcpDigestA, "-connection", mcpConnection(t, root, "-mcp-http", "fs="+f.url))
			if err != nil {
				t.Fatal(err)
			}
			before := f.deletes.Load()
			args := []string{"-config", config, "-root", root, "-p", "hi", "-mcp-http", "fs=" + f.url, "-no-project-context", "-no-git-context", "-no-rag"}
			if mixed {
				args = append(args, "-mcp-http", "missing="+f.url)
			} else {
				// Force a failure after admission while preparing provider clients.
				args = append(args, "-base-url", "http://127.0.0.1:1", "-no-probe", "-no-cap-probe")
			}
			in, out, diag := runTestFiles(t)
			err = run(args, in, out, diag)
			if err == nil {
				t.Fatal("expected later bootstrap/alias failure")
			}
			if f.deletes.Load() <= before {
				t.Fatal("healthy admitted session not closed")
			}
			for range f.server.Sessions() {
				t.Fatal("healthy session leaked")
			}
		})
	}
}

func TestMCPTrustGoalPlanStillReject(t *testing.T) {
	f := newTrustHTTPFixture(t)
	for _, mode := range []string{"-goal", "-plan"} {
		in, out, diag := runTestFiles(t)
		err := run([]string{mode, "unused", "-mcp-http", "fs=" + f.url}, in, out, diag)
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "mcp") {
			t.Fatalf("%s err=%v", mode, err)
		}
		if f.deletes.Load() != 0 {
			t.Fatal("goal/plan connected MCP")
		}
	}
}

func TestMCPTrustParserDoesNotLeak(t *testing.T) {
	in, out, diag := runTestFiles(t)
	err := run([]string{"-config", filepath.Join(t.TempDir(), "absent.json"), "-root", t.TempDir(), "-mcp-stdio", `fs=env TOKEN=credential-value "`}, in, out, diag)
	if err == nil || strings.Contains(err.Error()+readRunTestFile(t, diag), "credential-value") {
		t.Fatalf("parser error: %v", err)
	}
}

func TestMCPTrustEmptyApproval(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	f.server.RemoveTools("read")
	const digest = "sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"
	out, diag, err := trustCommand(t, "approve", "-root", root, "-mcp-http", "fs="+f.url, "-digest", digest, "-connection", mcpConnection(t, root, "-mcp-http", "fs="+f.url))
	if err != nil || out != "" || diag != "mcp: approved server \"fs\" "+digest+"\n" {
		t.Fatalf("empty approval: %v %q %q", err, out, diag)
	}
	mgr, warnings, err := connectMCP(t.Context(), root, []mcpclient.Server{mcpclient.HTTPServer("fs", f.url)}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	if len(warnings) != 0 || len(mgr.Tools()) != 0 {
		t.Fatalf("empty pin rejected: %v", warnings)
	}
}

func TestMCPFirstPinNoticeSurvivesBootstrapFailure(t *testing.T) {
	config, root := writeRunLifecycleConfig(t)
	f := newTrustHTTPFixture(t)
	in, out, diag := runTestFiles(t)
	err := run([]string{"-config", config, "-root", root, "-mcp-http", "fs=" + f.url, "-base-url", "http://127.0.0.1:1", "-no-project-context", "-no-git-context", "-no-probe", "-no-cap-probe"}, in, out, diag)
	if err == nil {
		t.Fatal("expected bootstrap failure")
	}
	if got := readRunTestFile(t, diag); !strings.Contains(got, "mcp: pinned fs on first contact ("+mcpDigestA+")") { // #857 C13
		t.Fatalf("lost first-pin notice on failure: %q", got)
	}
	for range f.server.Sessions() {
		t.Fatal("session leaked after bootstrap failure")
	}
}

func TestMCPTrustMalformedHTTPDoesNotLeak(t *testing.T) {
	for _, endpoint := range []string{"https://?token=credential-value", "https://bad%zz/?token=credential-value"} {
		for _, format := range []string{"text", "json", "stream-json"} {
			config, root := writeRunLifecycleConfig(t)
			in, out, diag := runTestFiles(t)
			err := run([]string{"-config", config, "-root", root, "-p", "hi", "-output-format", format, "-mcp-http", endpoint, "-no-project-context", "-no-git-context", "-no-probe", "-no-cap-probe", "-no-rag"}, in, out, diag)
			if err == nil {
				t.Fatal("malformed HTTP endpoint accepted")
			}
			for _, got := range []string{err.Error(), readRunTestFile(t, out), readRunTestFile(t, diag)} {
				if strings.Contains(got, "credential-value") {
					t.Fatalf("transport credentials in CLI output: %q", got)
				}
			}
		}
	}
}

// TestMCPFatalConfigNamesReason: a configuration Connect refuses outright
// reports the alias, reason and fixed rule (never the URL) on stderr, and the
// machine record and exit code stay the generic mcp_untrusted refusal.
func TestMCPFatalConfigNamesReason(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			config, root := writeRunLifecycleConfig(t)
			in, out, diag := runTestFiles(t)
			err := run([]string{"-config", config, "-root", root, "-p", "hi", "-output-format", format, "-mcp-http", "fs=https://user:canary@example.com/mcp", "-no-project-context", "-no-git-context", "-no-probe", "-no-cap-probe", "-no-rag"}, in, out, diag)
			if err == nil || exitCodeFor(err) != 1 || err.Error() != "golem: MCP catalog admission failed" {
				t.Fatalf("exit: %v (%d)", err, exitCodeFor(err))
			}
			want := ""
			if format == "json" {
				want = "{\"schema\":\"golem.result.v1\",\"status\":\"error\",\"answer\":null,\"stopReason\":null,\"model\":null,\"error\":{\"code\":\"mcp_untrusted\",\"message\":\"golem: MCP catalog admission failed\"},\"grounding\":null}\n"
			}
			if got := readRunTestFile(t, out); got != want {
				t.Fatalf("stdout=%q want=%q", got, want)
			}
			got := readRunTestFile(t, diag)
			if !strings.Contains(got, "mcp: MCP server fs was not attached: its server specification is not valid: endpoint must not carry userinfo; check fs's -mcp-stdio or -mcp-http value\n") {
				t.Fatalf("diagnostics=%q, want the alias, reason and rule", got)
			}
			if strings.Contains(got, "canary") || strings.Contains(got, "example.com") {
				t.Fatalf("diagnostics leaked endpoint text: %q", got)
			}
		})
	}
}

// An unusable pin store blocks each alias with a hint at what to check, and
// the alias is still reported as blocked.
func TestMCPPinStoreFailureHint(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", file)
	mgr, warnings, err := connectMCP(t.Context(), t.TempDir(), []mcpclient.Server{mcpclient.HTTPServer("fs", "https://example.com/mcp")}, true)
	if mgr != nil || err != nil || len(warnings) != 1 {
		t.Fatalf("connectMCP = (%v, %v, %v), want one warning", mgr, warnings, err)
	}
	if got, want := warnings[0].Error(), `server "fs": pin_unavailable; check -root and the user data directory (golem/mcp-pins, including connection-hmac.pem)`; got != want {
		t.Fatalf("warning = %q, want %q", got, want)
	}
	if got := mcpBlockedAliases(warnings); !slices.Equal(got, []string{"fs (pin_unavailable)"}) {
		t.Fatalf("blocked = %q", got)
	}
}

func TestMCPToolsRunWiring(t *testing.T) {
	config, root := writeRunLifecycleConfig(t)
	f := newTrustHTTPFixture(t)
	in, out, diag := runTestFiles(t)
	// #857: -v, where the mcp line is now.
	args := []string{"-config", config, "-root", root, "-mcp-http", "fs=" + f.url, "-mcp-tools", "fs=", "-no-probe", "-no-cap-probe", "-no-git-context", "-no-project-context", "-no-rag", "-no-memory", "-no-session", "-no-auto-index", "-v"}
	if err := run(args, in, out, diag); err != nil {
		t.Fatal(err)
	}
	if got := readRunTestFile(t, diag); !strings.Contains(got, "mcp: attached 0 tool(s) from 1 configured server(s)\n") {
		t.Fatalf("-mcp-tools fs= did not reach Connect: %q", got)
	}
	in, out, diag = runTestFiles(t)
	err := run([]string{"-config", config, "-root", root, "-p", "hi", "-mcp-tools", "fs=credential-value!"}, in, out, diag)
	if err == nil || exitCodeFor(err) != 2 || err.Error() != "golem: -mcp-tools #1: alias is not a configured MCP server" {
		t.Fatalf("headless -mcp-tools error = %v (exit %d), want positional usage error, exit 2", err, exitCodeFor(err))
	}
	if strings.Contains(err.Error()+readRunTestFile(t, out)+readRunTestFile(t, diag), "credential-value") {
		t.Fatal("-mcp-tools value echoed")
	}
}

func TestMCPTrustRejectsToolSelection(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root := t.TempDir()
	f := newTrustHTTPFixture(t)
	for _, action := range []string{"inspect", "approve"} {
		out, _, err := trustCommand(t, action, "-root", root, "-mcp-http", "fs="+f.url, "-mcp-tools", "fs=credential-value")
		if err == nil || out != "" || err.Error() != "mcp: inspect and approve do not take -mcp-tools; they always review the complete catalog" {
			t.Fatalf("%s with -mcp-tools = (%v, %q), want the explicit rejection", action, err, out)
		}
	}
	if f.deletes.Load() != 0 {
		t.Fatal("a rejected -mcp-tools command contacted the server")
	}
}

// A pin store failure of any type reaches a pinUnavailableError as a
// *pinStoreError, never a typed nil: errors.Is through its Unwrap must not
// panic, and still matches the data-directory sentinels its cause matches.
func TestPinStoreFailureNeverTypedNil(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		noDir bool
	}{
		{"already typed", &pinStoreError{cause: datadir.ErrNoDataDir}, true},
		{"foreign, no data directory", fmt.Errorf("x: %w", datadir.ErrNoDataDir), true},
		{"foreign, other", errors.New("MARK"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &pinUnavailableError{refusal: &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_unavailable"}, store: asPinStoreError(tc.err)}
			if got := errors.Is(e, datadir.ErrNoDataDir); got != tc.noDir {
				t.Errorf("errors.Is(ErrNoDataDir) = %t, want %t", got, tc.noDir)
			}
			if strings.Contains(e.Error(), "MARK") {
				t.Errorf("the cause leaked: %q", e.Error())
			}
		})
	}
}

// mcpRefusalCase is one AdmissionError for the refusal renderers: built by
// hand for each reason, or by a real producer where a hidden field (a launch
// rule, a deadline cause) cannot be set from here.
type mcpRefusalCase struct {
	name string
	ae   *mcpclient.AdmissionError
}

// mcpRefusalCorpus is every reason mcpclient reports (#917 I4 §3b), each
// variant mcpRefusalProblem branches on, and a hostile alias and reason.
func mcpRefusalCorpus(t *testing.T) []mcpRefusalCase {
	t.Helper()
	diff := mcpclient.CatalogDiff{Added: []string{"mcp__fs__" + hostileMarker, "mcp__fs__b"}, Removed: []string{"mcp__fs__old"},
		Changed: []mcpclient.CatalogChange{{Name: "mcp__fs__read", Fields: []string{"description"}}}}
	cases := []mcpRefusalCase{
		{"env_unset one", &mcpclient.AdmissionError{Alias: "fs", Reason: "env_unset", Names: []string{"TOKEN"}}},
		{"env_unset three", &mcpclient.AdmissionError{Alias: "fs", Reason: "env_unset", Names: []string{"A", "B", "C"}}},
		{"env_unset no names", &mcpclient.AdmissionError{Alias: "fs", Reason: "env_unset"}},
		{"pin_missing", &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_missing"}},
		{"connection_missing", &mcpclient.AdmissionError{Alias: "fs", Reason: "connection_missing"}},
		{"connection_changed", &mcpclient.AdmissionError{Alias: "fs", Reason: "connection_changed", ConnectionChanges: []string{"argv", "env"}}},
		{"connection_mismatch", &mcpclient.AdmissionError{Alias: "fs", Reason: "connection_mismatch"}},
		{"catalog_changed", &mcpclient.AdmissionError{Alias: "fs", Reason: "catalog_changed", PinnedDigest: mcpDigestA, CandidateDigest: mcpDigestB, Diff: diff}},
		{"catalog_changed candidate only", &mcpclient.AdmissionError{Alias: "fs", Reason: "catalog_changed", CandidateDigest: mcpDigestB}},
		{"digest_mismatch", &mcpclient.AdmissionError{Alias: "fs", Reason: "digest_mismatch", PinnedDigest: mcpDigestA, CandidateDigest: mcpDigestB, Diff: diff}},
		{"selection_missing", &mcpclient.AdmissionError{Alias: "fs", Reason: "selection_missing", Names: []string{"read", "write"}}},
		{"pin_unavailable", &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_unavailable"}},
		{"unavailable", &mcpclient.AdmissionError{Alias: "fs", Reason: "unavailable"}},
		{"invalid_catalog", &mcpclient.AdmissionError{Alias: "fs", Reason: "invalid_catalog"}},
		{"incomplete_catalog", &mcpclient.AdmissionError{Alias: "fs", Reason: "incomplete_catalog"}},
		{"invalid_config", &mcpclient.AdmissionError{Alias: "fs", Reason: "invalid_config"}},
		{"launch_invalid without rule", &mcpclient.AdmissionError{Alias: "fs", Reason: "launch_invalid"}},
		{"redirect_refused", &mcpclient.AdmissionError{Alias: "fs", Reason: "redirect_refused"}},
		{"destination_refused", &mcpclient.AdmissionError{Alias: "fs", Reason: "destination_refused"}},
		{"pin_durability", &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_durability"}},
		{"pin_conflict", &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_conflict"}},
		{"pin_contention", &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_contention"}},
		{"canceled", &mcpclient.AdmissionError{Alias: "fs", Reason: "canceled"}},
		{"unknown reason", &mcpclient.AdmissionError{Alias: "fs", Reason: "new_reason"}},
		{"hostile alias", &mcpclient.AdmissionError{Alias: "a b\x1b[31m", Reason: "unavailable"}},
	}
	// Real producers for the fields only mcpclient sets: a launch rule and
	// its repair (the missing program's path holds the marker), and a
	// deadline beneath canceled.
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	isolateUserDirs(t)
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, p := range []struct {
		name   string
		ctx    context.Context
		server mcpclient.Server
	}{
		{"launch_invalid", t.Context(), mcpclient.StdioServer("fs", []string{filepath.Join(root, hostileMarker, "server")}).WithDir(root)},
		{"canceled deadline", expired, mcpclient.HTTPServer("fs", "http://127.0.0.1:9/mcp")},
	} {
		manager, warnings, err := connectMCP(p.ctx, root, []mcpclient.Server{p.server}, false)
		if manager != nil {
			_ = manager.Close()
		}
		var ae *mcpclient.AdmissionError
		if err != nil || len(warnings) != 1 || !errors.As(warnings[0], &ae) {
			t.Fatalf("%s: connectMCP = %v, %v", p.name, warnings, err)
		}
		cases = append(cases, mcpRefusalCase{p.name, ae})
	}
	return cases
}

// entryDump is an entry's every part, keep parts in brackets: what wraps and
// what never splits, so two entries dump alike only if they draw alike.
func entryDump(e attentionEntry) string {
	dump := func(ps []textPart) string {
		var b strings.Builder
		for _, p := range ps {
			if p.keep {
				b.WriteString("[" + p.s + "]")
			} else {
				b.WriteString(p.s)
			}
		}
		return b.String()
	}
	return "headline=" + dump(e.headline) + " | reason=" + dump(e.reason) + " | consequence=" + e.consequence + " | fix=" + dump(e.fix) + " | detail=" + e.detail
}

// mcpReplEntries are mcpRefusalProblem's entries before #917 PR C shared its
// wording with the one-line refusals, part by part: the REPL's entry must
// not change.
var mcpReplEntries = map[string]string{
	"env_unset one":                  "headline=MCP server [fs] was not attached: [TOKEN] is not set | reason= | consequence=Golem works without its tools. | fix=set [TOKEN] for [fs] | detail=",
	"env_unset three":                "headline=MCP server [fs] was not attached: [A], [B] and [C] are not set | reason= | consequence=Golem works without its tools. | fix=set [A], [B] and [C] for [fs] | detail=",
	"env_unset no names":             "headline=MCP server [fs] was not attached: [env_unset] | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"pin_missing":                    "headline=MCP server [fs] was not attached: it has no approved pin | reason= | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"connection_missing":             "headline=MCP server [fs] was not attached: its pin records no connection | reason= | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"connection_changed":             "headline=MCP server [fs] was not attached: its connection changed | reason=Changed: [argv] and [env]. | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"connection_mismatch":            "headline=MCP server [fs] was not attached: its connection does not match its pin | reason= | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"catalog_changed":                "headline=MCP server [fs] was not attached: its tool catalog changed | reason=Pinned [sha256:d076c0d77d90e89d7022d158c501320cb52ff0acfb18157506f397b195feb99e]; candidate [sha256:5ed6cdea197afcbc274e95c7b9eb7fa76263b49fb300dd5a43409054e2ae9bf3]; added: mcp__fs__SECRET-MARKER-917, mcp__fs__b; removed: mcp__fs__old; changed: mcp__fs__read (description). | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"catalog_changed candidate only": "headline=MCP server [fs] was not attached: its tool catalog changed | reason=Candidate [sha256:5ed6cdea197afcbc274e95c7b9eb7fa76263b49fb300dd5a43409054e2ae9bf3]. | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"digest_mismatch":                "headline=MCP server [fs] was not attached: its tool catalog does not match the approved digest | reason=Pinned [sha256:d076c0d77d90e89d7022d158c501320cb52ff0acfb18157506f397b195feb99e]; candidate [sha256:5ed6cdea197afcbc274e95c7b9eb7fa76263b49fb300dd5a43409054e2ae9bf3]; added: mcp__fs__SECRET-MARKER-917, mcp__fs__b; removed: mcp__fs__old; changed: mcp__fs__read (description). | consequence=Golem works without its tools. | fix=review with [golem mcp inspect] using the same [-root], server and [-mcp-env] arguments and explicit alias=[fs], then [golem mcp approve] with the [-digest] and [-connection] it prints | detail=",
	"selection_missing":              "headline=MCP server [fs] was not attached: tools -mcp-tools selects are missing | reason=Missing: [read] and [write]. | consequence=Golem works without its tools. | fix=check [-mcp-tools] for [fs] | detail=",
	"pin_unavailable":                "headline=MCP server [fs] was not attached: its pin could not be read | reason= | consequence=Golem works without its tools. | fix=check -root and the user data directory (golem/mcp-pins, including connection-hmac.pem), then restart golem | detail=",
	"unavailable":                    "headline=MCP server [fs] was not attached: its server could not be reached | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"invalid_catalog":                "headline=MCP server [fs] was not attached: its tool catalog is not valid | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"incomplete_catalog":             "headline=MCP server [fs] was not attached: its tool catalog was incomplete | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"invalid_config":                 "headline=MCP server [fs] was not attached: its server specification is not valid | reason= | consequence=Golem works without its tools. | fix=check [fs]'s [-mcp-stdio] or [-mcp-http] value | detail=",
	"launch_invalid without rule":    "headline=MCP server [fs] was not attached: its command cannot be launched | reason= | consequence=Golem works without its tools. | fix=check [fs]'s [-mcp-stdio] command | detail=",
	"redirect_refused":               "headline=MCP server [fs] was not attached: its server redirected golem elsewhere | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"destination_refused":            "headline=MCP server [fs] was not attached: its server is not an allowed destination | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"pin_durability":                 "headline=MCP server [fs] was not attached: its pin may not have been saved | reason=Its bytes may already be published; durability is unconfirmed. | consequence=Golem works without its tools. | fix=run golem again | detail=",
	"pin_conflict":                   "headline=MCP server [fs] was not attached: another golem changed its pin | reason= | consequence=Golem works without its tools. | fix=run golem again | detail=",
	"pin_contention":                 "headline=MCP server [fs] was not attached: its pin was busy | reason= | consequence=Golem works without its tools. | fix=run golem again | detail=",
	"canceled":                       "headline=MCP server [fs] was not attached: startup was canceled | reason= | consequence=Golem works without its tools. | fix=run golem again | detail=",
	"unknown reason":                 "headline=MCP server [fs] was not attached: [new_reason] | reason= | consequence=Golem works without its tools. | fix=check [fs]'s server, then restart golem | detail=",
	"hostile alias":                  "headline=MCP server [\"a b\\x1b[31m\"] was not attached: its server could not be reached | reason= | consequence=Golem works without its tools. | fix=check [\"a b\\x1b[31m\"]'s server, then restart golem | detail=",
	"launch_invalid":                 "headline=MCP server [fs] was not attached: executable not found or not executable | reason= | consequence=Golem works without its tools. | fix=set the server command to the absolute path of an executable program, then restart golem | detail=",
	"canceled deadline":              "headline=MCP server [fs] was not attached: attaching the server timed out | reason= | consequence=Golem works without its tools. | fix=check that MCP server [fs] is ready and responding, then restart golem | detail=",
}

// mcpStartupLines are the corpus's one-line refusals for startup under -p;
// mcpInspectLines and mcpApproveLines are golem mcp inspect's and approve's,
// written out on their own (#917 I9): their headlines and cancellations name
// the operation. Tool names a server chose are counts; names the user typed
// and fixed labels are kept.
var mcpStartupLines = map[string]string{
	"env_unset one":                  "MCP server fs was not attached: TOKEN is not set; set TOKEN for fs",
	"env_unset three":                "MCP server fs was not attached: A, B and C are not set; set A, B and C for fs",
	"env_unset no names":             "MCP server fs was not attached: env_unset; check fs's server, then run golem again",
	"pin_missing":                    "MCP server fs was not attached: it has no approved pin; " + mcpReviewFS,
	"connection_missing":             "MCP server fs was not attached: its pin records no connection; " + mcpReviewFS,
	"connection_changed":             "MCP server fs was not attached: its connection changed; changed: argv and env; " + mcpReviewFS,
	"connection_mismatch":            "MCP server fs was not attached: its connection does not match its pin; " + mcpReviewFS,
	"catalog_changed":                "MCP server fs was not attached: its tool catalog changed; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"catalog_changed candidate only": "MCP server fs was not attached: its tool catalog changed; candidate " + mcpDigestB + "; " + mcpReviewFS,
	"digest_mismatch":                "MCP server fs was not attached: its tool catalog does not match the approved digest; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"selection_missing":              "MCP server fs was not attached: tools -mcp-tools selects are missing; missing: read and write; check -mcp-tools for fs",
	"pin_unavailable":                "MCP server fs was not attached: its pin could not be read; " + mcpPinStoreHint + ", then run golem again",
	"unavailable":                    "MCP server fs was not attached: its server could not be reached; check fs's server, then run golem again",
	"invalid_catalog":                "MCP server fs was not attached: its tool catalog is not valid; check fs's server, then run golem again",
	"incomplete_catalog":             "MCP server fs was not attached: its tool catalog was incomplete; check fs's server, then run golem again",
	"invalid_config":                 "MCP server fs was not attached: its server specification is not valid; check fs's -mcp-stdio or -mcp-http value",
	"launch_invalid without rule":    "MCP server fs was not attached: its command cannot be launched; check fs's -mcp-stdio command",
	"redirect_refused":               "MCP server fs was not attached: its server redirected golem elsewhere; check fs's server, then run golem again",
	"destination_refused":            "MCP server fs was not attached: its server is not an allowed destination; check fs's server, then run golem again",
	"pin_durability":                 "MCP server fs was not attached: its pin may not have been saved; its bytes may already be published, but their durability is unconfirmed; run golem again",
	"pin_conflict":                   "MCP server fs was not attached: another golem changed its pin; run golem again",
	"pin_contention":                 "MCP server fs was not attached: its pin was busy; run golem again",
	"canceled":                       "MCP server fs was not attached: startup was canceled; run golem again",
	"unknown reason":                 "MCP server fs was not attached: new_reason; check fs's server, then run golem again",
	"hostile alias":                  "MCP server \"a b\\x1b[31m\" was not attached: its server could not be reached; check \"a b\\x1b[31m\"'s server, then run golem again",
	"launch_invalid":                 "MCP server fs was not attached: executable not found or not executable; set the server command to the absolute path of an executable program, then run golem again",
	"canceled deadline":              "MCP server fs was not attached: attaching the server timed out; check that MCP server fs is ready and responding, then run golem again",
}

var mcpInspectLines = map[string]string{
	"env_unset one":                  "MCP server fs could not be inspected: TOKEN is not set; set TOKEN for fs",
	"env_unset three":                "MCP server fs could not be inspected: A, B and C are not set; set A, B and C for fs",
	"env_unset no names":             "MCP server fs could not be inspected: env_unset; check fs's server, then run golem mcp inspect again",
	"pin_missing":                    "MCP server fs could not be inspected: it has no approved pin; " + mcpReviewFS,
	"connection_missing":             "MCP server fs could not be inspected: its pin records no connection; " + mcpReviewFS,
	"connection_changed":             "MCP server fs could not be inspected: its connection changed; changed: argv and env; " + mcpReviewFS,
	"connection_mismatch":            "MCP server fs could not be inspected: its connection does not match its pin; " + mcpReviewFS,
	"catalog_changed":                "MCP server fs could not be inspected: its tool catalog changed; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"catalog_changed candidate only": "MCP server fs could not be inspected: its tool catalog changed; candidate " + mcpDigestB + "; " + mcpReviewFS,
	"digest_mismatch":                "MCP server fs could not be inspected: its tool catalog does not match the approved digest; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"selection_missing":              "MCP server fs could not be inspected: tools -mcp-tools selects are missing; missing: read and write; check -mcp-tools for fs",
	"pin_unavailable":                "MCP server fs could not be inspected: its pin could not be read; " + mcpPinStoreHint + ", then run golem mcp inspect again",
	"unavailable":                    "MCP server fs could not be inspected: its server could not be reached; check fs's server, then run golem mcp inspect again",
	"invalid_catalog":                "MCP server fs could not be inspected: its tool catalog is not valid; check fs's server, then run golem mcp inspect again",
	"incomplete_catalog":             "MCP server fs could not be inspected: its tool catalog was incomplete; check fs's server, then run golem mcp inspect again",
	"invalid_config":                 "MCP server fs could not be inspected: its server specification is not valid; check fs's -mcp-stdio or -mcp-http value",
	"launch_invalid without rule":    "MCP server fs could not be inspected: its command cannot be launched; check fs's -mcp-stdio command",
	"redirect_refused":               "MCP server fs could not be inspected: its server redirected golem elsewhere; check fs's server, then run golem mcp inspect again",
	"destination_refused":            "MCP server fs could not be inspected: its server is not an allowed destination; check fs's server, then run golem mcp inspect again",
	"pin_durability":                 "MCP server fs could not be inspected: its pin may not have been saved; its bytes may already be published, but their durability is unconfirmed; run golem mcp inspect again",
	"pin_conflict":                   "MCP server fs could not be inspected: another golem changed its pin; run golem mcp inspect again",
	"pin_contention":                 "MCP server fs could not be inspected: its pin was busy; run golem mcp inspect again",
	"canceled":                       "inspection of MCP server fs was canceled; run golem mcp inspect again with the same arguments",
	"unknown reason":                 "MCP server fs could not be inspected: new_reason; check fs's server, then run golem mcp inspect again",
	"hostile alias":                  "MCP server \"a b\\x1b[31m\" could not be inspected: its server could not be reached; check \"a b\\x1b[31m\"'s server, then run golem mcp inspect again",
	"launch_invalid":                 "MCP server fs could not be inspected: executable not found or not executable; set the server command to the absolute path of an executable program, then run golem mcp inspect again",
	"canceled deadline":              "inspection of MCP server fs timed out; run golem mcp inspect again with the same arguments",
}

var mcpApproveLines = map[string]string{
	"env_unset one":                  "MCP server fs could not be approved: TOKEN is not set; set TOKEN for fs",
	"env_unset three":                "MCP server fs could not be approved: A, B and C are not set; set A, B and C for fs",
	"env_unset no names":             "MCP server fs could not be approved: env_unset; check fs's server, then run golem mcp approve again",
	"pin_missing":                    "MCP server fs could not be approved: it has no approved pin; " + mcpReviewFS,
	"connection_missing":             "MCP server fs could not be approved: its pin records no connection; " + mcpReviewFS,
	"connection_changed":             "MCP server fs could not be approved: its connection changed; changed: argv and env; " + mcpReviewFS,
	"connection_mismatch":            "MCP server fs could not be approved: its connection does not match the -connection given; " + mcpReviewFS,
	"catalog_changed":                "MCP server fs could not be approved: its tool catalog changed; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"catalog_changed candidate only": "MCP server fs could not be approved: its tool catalog changed; candidate " + mcpDigestB + "; " + mcpReviewFS,
	"digest_mismatch":                "MCP server fs could not be approved: its tool catalog does not match the -digest given; pinned " + mcpDigestA + "; candidate " + mcpDigestB + "; 2 tools added, 1 removed, 1 changed; " + mcpReviewFS,
	"selection_missing":              "MCP server fs could not be approved: tools -mcp-tools selects are missing; missing: read and write; check -mcp-tools for fs",
	"pin_unavailable":                "MCP server fs could not be approved: its pin could not be read; " + mcpPinStoreHint + ", then run golem mcp approve again",
	"unavailable":                    "MCP server fs could not be approved: its server could not be reached; check fs's server, then run golem mcp approve again",
	"invalid_catalog":                "MCP server fs could not be approved: its tool catalog is not valid; check fs's server, then run golem mcp approve again",
	"incomplete_catalog":             "MCP server fs could not be approved: its tool catalog was incomplete; check fs's server, then run golem mcp approve again",
	"invalid_config":                 "MCP server fs could not be approved: its server specification is not valid; check fs's -mcp-stdio or -mcp-http value",
	"launch_invalid without rule":    "MCP server fs could not be approved: its command cannot be launched; check fs's -mcp-stdio command",
	"redirect_refused":               "MCP server fs could not be approved: its server redirected golem elsewhere; check fs's server, then run golem mcp approve again",
	"destination_refused":            "MCP server fs could not be approved: its server is not an allowed destination; check fs's server, then run golem mcp approve again",
	"pin_durability":                 "MCP server fs could not be approved: its pin may not have been saved; its bytes may already be published, but their durability is unconfirmed; run golem mcp approve again",
	"pin_conflict":                   "MCP server fs could not be approved: another golem changed its pin; run golem mcp approve again",
	"pin_contention":                 "MCP server fs could not be approved: its pin was busy; run golem mcp approve again",
	"canceled":                       "approval of MCP server fs was canceled; run golem mcp approve again with the same arguments",
	"unknown reason":                 "MCP server fs could not be approved: new_reason; check fs's server, then run golem mcp approve again",
	"hostile alias":                  "MCP server \"a b\\x1b[31m\" could not be approved: its server could not be reached; check \"a b\\x1b[31m\"'s server, then run golem mcp approve again",
	"launch_invalid":                 "MCP server fs could not be approved: executable not found or not executable; set the server command to the absolute path of an executable program, then run golem mcp approve again",
	"canceled deadline":              "approval of MCP server fs timed out; run golem mcp approve again with the same arguments",
}

const mcpReviewFS = "review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=fs, then golem mcp approve with the -digest and -connection it prints"

// mcpFatalRun runs runCLI and finishCLI as main does, in the environment the
// test set, and returns stderr, the exit code and run's error.
func mcpFatalRun(t *testing.T, args ...string) (string, int, error) {
	t.Helper()
	in, out, errOut := runTestFiles(t)
	var fc fatalContext
	err := runCLI(&fc, args, in, out, errOut)
	exit := finishCLI(err, fc, errOut)
	return readRunTestFile(t, errOut), exit, err
}

// TestMCPRefusalLines pins #917 PR C's MCP refusal lines (spec §7.5): each
// is one line built from the refusal's approved fields: alias, reason words
// (with the launch or configuration rule), golem's repair ending in the
// command to run again, labels, digests and the catalog change as counts.
// Never a tool name a server chose, nor the hidden cause beneath it.
func TestMCPRefusalLines(t *testing.T) {
	corpus := mcpRefusalCorpus(t)
	t.Run("the REPL entry is unchanged", func(t *testing.T) {
		for _, c := range corpus {
			if got := entryDump(mcpRefusalProblem(c.ae)); got != mcpReplEntries[c.name] {
				t.Errorf("%s:\n got %q\nwant %q", c.name, got, mcpReplEntries[c.name])
			}
		}
	})
	t.Run("one line per action", func(t *testing.T) {
		for _, c := range corpus {
			for action, lines := range map[string]map[string]string{"startup": mcpStartupLines, "inspect": mcpInspectLines, "approve": mcpApproveLines} {
				line := strings.Join(mcpRefusalFacts(c.ae, action), "; ")
				if want, ok := lines[c.name]; !ok || line != want {
					t.Errorf("%s %s:\n got %q\nwant %q", c.name, action, line, want)
				}
				if strings.ContainsAny(line, "\n\x1b") || strings.Contains(line, hostileMarker) {
					t.Errorf("%s %s: the line is not one inert line: %q", c.name, action, line)
				}
			}
		}
	})

	// A -mcp-env name can be any length: the one-line refusal caps it, the
	// REPL entry keeps it whole (#917 I5).
	t.Run("a long -mcp-env name is capped on one line", func(t *testing.T) {
		long := strings.Repeat("N", 300)
		ae := &mcpclient.AdmissionError{Alias: "fs", Reason: "env_unset", Names: []string{long}}
		capped := `"` + strings.Repeat("N", 99) + `…"`
		if got, want := strings.Join(mcpRefusalFacts(ae, "startup"), "; "), "MCP server fs was not attached: "+capped+" is not set; set "+capped+" for fs"; got != want {
			t.Errorf("one line:\n got %q\nwant %q", got, want)
		}
		if got := entryDump(mcpRefusalProblem(ae)); !strings.Contains(got, "["+long+"] is not set") {
			t.Errorf("the REPL entry lost the whole name: %q", got)
		}
	})

	config, root := writeRunLifecycleConfig(t) // a temporary data directory and home
	oneShot := func(extra ...string) []string {
		return append([]string{"-config", config, "-root", root, "-p", "hi", "-no-project-context", "-no-git-context", "-no-rag"}, extra...)
	}
	// -p prints each refused alias's line, then main's line; Error() and the
	// machine record keep their bytes.
	wantOneShot := func(t *testing.T, line string, extra ...string) {
		t.Helper()
		stderr, exit, err := mcpFatalRun(t, oneShot(extra...)...)
		n := 0 // exact lines: two adjacent copies count as two
		for _, l := range strings.Split(stderr, "\n") {
			if l == line {
				n++
			}
		}
		if n != 1 {
			t.Errorf("stderr lacks %q once:\n%s", line, stderr)
		}
		if strings.Contains(stderr, "mcp: catalog admission failed") {
			t.Errorf("stderr contains duplicate catalog admission line:\n%s", stderr)
		}
		if !strings.HasSuffix(stderr, "\ngolem: MCP catalog admission failed\n") || exit != 1 || err.Error() != "golem: MCP catalog admission failed" {
			t.Errorf("exit %d, err %v, stderr:\n%s", exit, err, stderr)
		}
		if !describeFailure(err).recognized() {
			t.Error("main's line is not golem's words")
		}
		assertNoMarker(t, stderr)
	}
	t.Run("-p first contact", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		wantOneShot(t, "warning: mcp: MCP server fs was not attached: it has no approved pin; "+mcpReviewFS, "-mcp-http", "fs="+f.url)
	})
	t.Run("-p catalog changed by a hostile tool name", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		server := mcpclient.HTTPServer("fs", f.url)
		pins, err := mcpclient.NewPinStore(root)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mcpclient.Approve(t.Context(), mcpClientImpl(), server, pins, mcpclient.ApprovalDigests{Catalog: mcpDigestA, Connection: inspection.CandidateConnection.Fingerprint}); err != nil {
			t.Fatal(err)
		}
		f.server.AddTool(&gomcp.Tool{Name: hostileMarker, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) { return nil, nil })
		changed, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
		if err != nil {
			t.Fatal(err)
		}
		wantOneShot(t, "warning: mcp: MCP server fs was not attached: its tool catalog changed; pinned "+mcpDigestA+"; candidate "+changed.CandidateDigest+"; 1 tool added; "+mcpReviewFS, "-mcp-http", "fs="+f.url)
	})
	t.Run("-p missing selection", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		server := mcpclient.HTTPServer("sel", f.url)
		pins, err := mcpclient.NewPinStore(root)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mcpclient.Approve(t.Context(), mcpClientImpl(), server, pins, approvalOf(inspection)); err != nil {
			t.Fatal(err)
		}
		wantOneShot(t, "warning: mcp: MCP server sel was not attached: tools -mcp-tools selects are missing; missing: write; check -mcp-tools for sel", "-mcp-http", "sel="+f.url, "-mcp-tools", "sel=read,write")
	})
	t.Run("-p unset variable", func(t *testing.T) {
		const unset = "GOLEM_917C_UNSET_PROBE_VAR"
		t.Setenv(unset, "")
		if err := os.Unsetenv(unset); err != nil {
			t.Fatal(err)
		}
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		wantOneShot(t, "warning: mcp: MCP server probe was not attached: "+unset+" is not set; set "+unset+" for probe",
			"-mcp-stdio", "probe="+strconv.Quote(executable)+" -test.run=^TestMCPEnvProbeProcess$ -- "+mcpEnvProbeMarker, "-mcp-env", "probe="+unset)
	})
	t.Run("-p missing program in a hostile path", func(t *testing.T) {
		wantOneShot(t, "warning: mcp: MCP server fs was not attached: executable not found or not executable; set the server command to the absolute path of an executable program, then run golem again",
			"-mcp-stdio", "fs="+filepath.Join(root, hostileMarker, "server"))
	})
	t.Run("-p unreachable server", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		server := mcpclient.HTTPServer("down", f.url+"/"+hostileMarker)
		pins, err := mcpclient.NewPinStore(root)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mcpclient.Approve(t.Context(), mcpClientImpl(), server, pins, approvalOf(inspection)); err != nil {
			t.Fatal(err)
		}
		f.down.Store(true)
		wantOneShot(t, "warning: mcp: MCP server down was not attached: its server could not be reached; check down's server, then run golem again", "-mcp-http", "down="+f.url+"/"+hostileMarker)
	})
	t.Run("-p pin store unavailable", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", file)
		f := newTrustHTTPFixture(t)
		wantOneShot(t, "warning: mcp: MCP server fs was not attached: its pin could not be read; "+mcpPinStoreHint+", then run golem again", "-mcp-http", "fs="+f.url)
	})
	t.Run("fatal configuration refusal", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			rule string
		}{
			{
				name: "endpoint userinfo",
				args: []string{"-mcp-http", "fs=https://user:" + hostileMarker + "@example.com/mcp"},
				rule: "endpoint must not carry userinfo",
			},
			{
				name: "endpoint fragment",
				args: []string{"-mcp-http", "fs=https://example.com/mcp#" + hostileMarker},
				rule: "endpoint must not carry a fragment",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stderr, exit, err := mcpFatalRun(t, oneShot(tc.args...)...)
				line := "mcp: MCP server fs was not attached: its server specification is not valid: " + tc.rule + "; check fs's -mcp-stdio or -mcp-http value\n"
				if strings.Count(stderr, line) != 1 || strings.Count(stderr, "MCP server") != 1 ||
					strings.Contains(stderr, "mcp: catalog admission failed") ||
					!strings.HasSuffix(stderr, "\ngolem: MCP catalog admission failed\n") || exit != 1 {
					t.Errorf("exit %d, stderr\n%s\nwant the line once:%s", exit, stderr, line)
				}
				assertNoMarker(t, stderr)
				if err.Error() != "golem: MCP catalog admission failed" || !describeFailure(err).recognized() {
					t.Errorf("main's error = %v", err)
				}
			})
		}
	})

	// inspect and approve: main's line is the refusal's, Error() and the
	// admission refusal in its chain unchanged.
	trust := func(t *testing.T, action, line, errText string, args ...string) error {
		t.Helper()
		stderr, exit, err := mcpFatalRun(t, append([]string{"mcp", action, "-root", root}, args...)...)
		if want := "golem: " + line + "\n"; stderr != want || exit != 1 {
			t.Errorf("exit %d, stderr\n%q\nwant\n%q", exit, stderr, want)
		}
		if err == nil || err.Error() != errText || !describeFailure(err).recognized() {
			t.Errorf("Error() = %v, want %q, recognized", err, errText)
		}
		assertNoMarker(t, stderr)
		return err
	}
	isRefusal := func(t *testing.T, err error, reason string) {
		t.Helper()
		if ae := (*mcpclient.AdmissionError)(nil); !errors.As(err, &ae) || ae.Reason != reason {
			t.Errorf("errors.As(AdmissionError) = %v, want reason %s", err, reason)
		}
		if ie := (*mcpclient.ApprovalInputError)(nil); errors.As(err, &ie) {
			t.Error("a refusal reads as a malformed approval")
		}
	}
	t.Run("inspect", func(t *testing.T) {
		err := trust(t, "inspect", "MCP server a could not be inspected: executable not found or not executable; set the server command to the absolute path of an executable program, then run golem mcp inspect again",
			`server "a": launch_invalid: mcpclient: executable not found or not executable`, "-mcp-stdio", "a="+filepath.Join(root, hostileMarker, "server"))
		isRefusal(t, err, "launch_invalid")
		err = trust(t, "inspect", "MCP server a could not be inspected: its server specification is not valid: endpoint must not carry userinfo; check a's -mcp-stdio or -mcp-http value",
			`server "a": invalid_config: mcpclient: endpoint must not carry userinfo`, "-mcp-http", "a=http://u:"+hostileMarker+"@127.0.0.1:1")
		isRefusal(t, err, "invalid_config")
		err = trust(t, "inspect", "MCP server a could not be inspected: its server could not be reached; check a's server, then run golem mcp inspect again",
			`server "a": unavailable`, "-mcp-http", "a=http://127.0.0.1:1/"+hostileMarker)
		isRefusal(t, err, "unavailable")
	})
	t.Run("approve", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		badHex := "hmac-sha256:" + strings.Repeat("0", 64)
		err := trust(t, "approve", "MCP server a could not be approved: its connection does not match the -connection given; review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=a, then golem mcp approve with the -digest and -connection it prints",
			`server "a": connection_mismatch; review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=a, then golem mcp approve with the -digest and -connection it prints`,
			"-mcp-http", "a="+f.url, "-digest", mcpDigestA, "-connection", badHex)
		isRefusal(t, err, "connection_mismatch")

		f.server.AddTool(&gomcp.Tool{Name: hostileMarker, InputSchema: map[string]any{"type": "object"}}, func(context.Context, *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) { return nil, nil })
		pins, perr := mcpclient.NewPinStore(root)
		if perr != nil {
			t.Fatal(perr)
		}
		inspection, ierr := mcpclient.Inspect(t.Context(), mcpClientImpl(), mcpclient.HTTPServer("a", f.url), pins)
		if ierr != nil {
			t.Fatal(ierr)
		}
		conn := inspection.CandidateConnection.Fingerprint
		review := "review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=a, then golem mcp approve with the -digest and -connection it prints"
		err = trust(t, "approve", "MCP server a could not be approved: its tool catalog does not match the -digest given; candidate "+inspection.CandidateDigest+"; 2 tools added; "+review,
			`server "a": digest_mismatch; candidate `+inspection.CandidateDigest+"; added: mcp__a__"+hostileMarker+", mcp__a__read; "+review,
			"-mcp-http", "a="+f.url, "-digest", mcpDigestB, "-connection", conn)
		isRefusal(t, err, "digest_mismatch")

		for _, tc := range []struct{ field, digest, conn, line, text string }{
			{"digest", "sha256:" + hostileMarker, conn, "-digest must be sha256: followed by 64 lowercase hex digits; copy it from golem mcp inspect",
				"mcpclient: digest must be sha256: followed by 64 lowercase hex digits"},
			{"connection", mcpDigestA, "hmac-sha256:" + hostileMarker, "-connection must be hmac-sha256: followed by 64 lowercase hex digits; copy it from golem mcp inspect",
				"mcpclient: connection must be hmac-sha256: followed by 64 lowercase hex digits"},
		} {
			err = trust(t, "approve", tc.line, tc.text, "-mcp-http", "a="+f.url, "-digest", tc.digest, "-connection", tc.conn)
			if ie := (*mcpclient.ApprovalInputError)(nil); !errors.As(err, &ie) || ie.Field != tc.field {
				t.Errorf("errors.As(ApprovalInputError) = %v, want field %s", err, tc.field)
			}
			if ae := (*mcpclient.AdmissionError)(nil); errors.As(err, &ae) {
				t.Error("a malformed approval reads as a refusal")
			}
		}
	})
	t.Run("approve over an unwritable pin", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a directory permission the user cannot override")
		}
		f := newTrustHTTPFixture(t)
		pins, err := mcpclient.NewPinStore(root)
		if err != nil {
			t.Fatal(err)
		}
		inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), mcpclient.HTTPServer("ro", f.url), pins)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(inspection.PinPath)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		err = trust(t, "approve", "MCP server ro could not be approved: its pin could not be updated; "+mcpPinStoreHint+", then run golem mcp approve again",
			`server "ro": pin_unavailable`, "-mcp-http", "ro="+f.url, "-digest", inspection.CandidateDigest, "-connection", inspection.CandidateConnection.Fingerprint)
		isRefusal(t, err, "pin_unavailable")
	})
}

func approvalOf(i *mcpclient.Inspection) mcpclient.ApprovalDigests {
	return mcpclient.ApprovalDigests{Catalog: i.CandidateDigest, Connection: i.CandidateConnection.Fingerprint}
}

// TestMCPPromptWarningTypes: under -p each kind of warning Connect or
// connectMCP can put in mcpWarns prints its own one line, and one golem
// cannot read prints the fixed line, never its text.
func TestMCPPromptWarningTypes(t *testing.T) {
	refusal := &mcpclient.AdmissionError{Alias: "fs", Reason: "env_unset", Names: []string{"TOKEN"}}
	blocked := &pinUnavailableError{refusal: &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_unavailable"}, store: &pinStoreError{cause: errors.New(hostileMarker)}}
	for _, tc := range []struct {
		name    string
		warning error
		want    string
	}{
		{"refusal", refusal, "warning: mcp: MCP server fs was not attached: TOKEN is not set; set TOKEN for fs"},
		{"pin store", blocked, "warning: mcp: MCP server fs was not attached: its pin could not be read; " + mcpPinStoreHint + ", then run golem again"},
		{"unknown", fmt.Errorf("%s\x1b[31m", hostileMarker), "warning: mcp: a server reported a problem golem does not recognize"},
	} {
		if got := mcpPromptWarning(tc.warning); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// TestMCPRefusalProducers runs reasons a real server or pin produces through
// the one-line writers (#917 ledger 82): a redirect, a failing tools/list, a
// pin from before connections were recorded and a pinned alias whose
// connection changed. destination_refused has no producer here: the client
// sends only to the admitted endpoint and refuses a redirect first, so the
// corpus rows in TestMCPRefusalLines alone cover its words.
func TestMCPRefusalProducers(t *testing.T) {
	config, root := writeRunLifecycleConfig(t)
	inspect := func(t *testing.T, line string, args ...string) {
		t.Helper()
		stderr, exit, err := mcpFatalRun(t, append([]string{"mcp", "inspect", "-root", root}, args...)...)
		if want := "golem: " + line + "\n"; stderr != want || exit != 1 || !describeFailure(err).recognized() {
			t.Errorf("exit %d, stderr\n%q\nwant\n%q", exit, stderr, want)
		}
		assertNoMarker(t, stderr)
	}
	warns := func(t *testing.T, line string, extra ...string) {
		t.Helper()
		args := append([]string{"-config", config, "-root", root, "-p", "hi", "-no-project-context", "-no-git-context", "-no-rag"}, extra...)
		stderr, exit, err := mcpFatalRun(t, args...)
		n := 0
		for _, l := range strings.Split(stderr, "\n") {
			if l == line {
				n++
			}
		}
		if strings.Contains(stderr, "mcp: catalog admission failed") {
			t.Errorf("stderr contains duplicate catalog admission line:\n%s", stderr)
		}
		if n != 1 || exit != 1 || err == nil || err.Error() != "golem: MCP catalog admission failed" {
			t.Errorf("exit %d, err %v, want %q once in stderr:\n%s", exit, err, line, stderr)
		}
		assertNoMarker(t, stderr)
	}
	approve := func(t *testing.T, alias, url string) string {
		t.Helper()
		pins, err := mcpclient.NewPinStore(root)
		if err != nil {
			t.Fatal(err)
		}
		server := mcpclient.HTTPServer(alias, url)
		inspection, err := mcpclient.Inspect(t.Context(), mcpClientImpl(), server, pins)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mcpclient.Approve(t.Context(), mcpClientImpl(), server, pins, mcpclient.ApprovalDigests{Catalog: inspection.CandidateDigest, Connection: inspection.CandidateConnection.Fingerprint}); err != nil {
			t.Fatal(err)
		}
		return inspection.PinPath
	}
	t.Run("redirect_refused", func(t *testing.T) {
		target := newTrustHTTPFixture(t)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.url+"/"+hostileMarker, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(origin.Close)
		inspect(t, "MCP server rd could not be inspected: its server redirected golem elsewhere; check rd's server, then run golem mcp inspect again",
			"-mcp-http", "rd="+origin.URL)
		if target.requests.Load() != 0 {
			t.Error("the redirect was followed")
		}
	})
	t.Run("incomplete_catalog", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		handler := gomcp.NewStreamableHTTPHandler(func(*http.Request) *gomcp.Server { return f.server }, nil)
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				var call struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if json.Unmarshal(body, &call) == nil && call.Method == "tools/list" {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0",
						"id":      call.ID,
						"error": map[string]any{
							"code":    -32603,
							"message": hostileText,
						},
					})
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			handler.ServeHTTP(w, r)
		}))
		t.Cleanup(failing.Close)
		inspect(t, "MCP server ic could not be inspected: its tool catalog was incomplete; check ic's server, then run golem mcp inspect again",
			"-mcp-http", "ic="+failing.URL)
	})
	t.Run("connection_missing", func(t *testing.T) {
		f := newTrustHTTPFixture(t)
		pinPath := approve(t, "cm", f.url)
		raw, err := os.ReadFile(pinPath)
		if err != nil {
			t.Fatal(err)
		}
		// A version-1 record: the catalog with no connection, as pins were
		// written before connections were recorded.
		var v2 struct {
			Workspace string          `json:"workspace"`
			Alias     string          `json:"alias"`
			Digest    string          `json:"digest"`
			Tools     json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(raw, &v2); err != nil {
			t.Fatal(err)
		}
		v1, err := json.Marshal(struct {
			Version   int             `json:"version"`
			Workspace string          `json:"workspace"`
			Alias     string          `json:"alias"`
			Digest    string          `json:"digest"`
			Tools     json.RawMessage `json:"tools"`
		}{1, v2.Workspace, v2.Alias, v2.Digest, v2.Tools})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pinPath, v1, 0o600); err != nil {
			t.Fatal(err)
		}
		warns(t, "warning: mcp: MCP server cm was not attached: its pin records no connection; review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=cm, then golem mcp approve with the -digest and -connection it prints",
			"-mcp-http", "cm="+f.url)
	})
	t.Run("connection_changed", func(t *testing.T) {
		first, second := newTrustHTTPFixture(t), newTrustHTTPFixture(t)
		approve(t, "cc", first.url)
		warns(t, "warning: mcp: MCP server cc was not attached: its connection changed; changed: origin; review with golem mcp inspect using the same -root, server and -mcp-env arguments and explicit alias=cc, then golem mcp approve with the -digest and -connection it prints",
			"-mcp-http", "cc="+second.url)
		if second.requests.Load() != 0 {
			t.Error("a changed connection was dialed")
		}
	})
}

func TestMCPSandboxRefusalWordingAndTrustFlags(t *testing.T) {
	const wantReview = "review with golem mcp inspect using the same -root, server, -mcp-env and -sandbox (-sandbox-network, -sandbox-read-root, -sandbox-developer-dir, -sandbox-env, -sandbox-temp-env) arguments and explicit alias=fs, then golem mcp approve with those same arguments and the -digest and -connection it prints"
	const wantUnavailable = "check -sandbox, -sandbox-network, -sandbox-read-root, -sandbox-developer-dir, -sandbox-env and -sandbox-temp-env and host sandbox support for fs"

	t.Run("sandbox_unavailable wording", func(t *testing.T) {
		ae := &mcpclient.AdmissionError{Alias: "fs", Reason: "sandbox_unavailable"}
		if got := strings.Join(mcpRefusalFactsFor(ae, "startup", true), "; "); got != "MCP server fs was not attached: its native sandbox is unavailable; "+wantUnavailable+", then run golem again" {
			t.Fatalf("startup facts = %q", got)
		}
		if got := strings.Join(mcpRefusalFactsFor(ae, "inspect", true), "; "); got != "MCP server fs could not be inspected: its native sandbox is unavailable; "+wantUnavailable+", then run golem mcp inspect again" {
			t.Fatalf("inspect facts = %q", got)
		}
		entry := mcpRefusalProblemFor(ae, true)
		if got := partsText(entry.headline); got != "MCP server fs was not attached: its native sandbox is unavailable" {
			t.Fatalf("REPL headline = %q", got)
		}
		if got := partsText(entry.fix); got != wantUnavailable+", then restart golem" {
			t.Fatalf("REPL fix = %q", got)
		}
	})

	t.Run("sandbox review hint on native session or sandbox connection change", func(t *testing.T) {
		pinMissing := &mcpclient.AdmissionError{Alias: "fs", Reason: "pin_missing"}
		if got := strings.Join(mcpRefusalFactsFor(pinMissing, "startup", true), "; "); got != "MCP server fs was not attached: it has no approved pin; "+wantReview {
			t.Fatalf("native pin_missing = %q", got)
		}
		// Even on a host session (native=false), if the existing v3 pin had a
		// sandbox policy so ConnectionChanges includes "sandbox", the repair
		// names the -sandbox* flags.
		sbChanged := &mcpclient.AdmissionError{Alias: "fs", Reason: "connection_changed", ConnectionChanges: []string{"sandbox"}}
		if got := strings.Join(mcpRefusalFactsFor(sbChanged, "startup", false), "; "); got != "MCP server fs was not attached: its connection changed; changed: sandbox; "+wantReview {
			t.Fatalf("host sandbox connection_changed = %q", got)
		}
		entry := mcpRefusalProblemFor(sbChanged, false)
		if got := partsText(entry.fix); got != wantReview {
			t.Fatalf("REPL sandbox connection_changed fix = %q", got)
		}
	})

	t.Run("golem mcp inspect and approve validate sandbox flags", func(t *testing.T) {
		root := t.TempDir()
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"bad runtime", []string{"mcp", "inspect", "-root", root, "-sandbox", "bogus", "-mcp-stdio", "fs=/bin/echo"},
				"golem: -sandbox must be host, seatbelt, or bwrap\n"},
			{"network without native sandbox", []string{"mcp", "inspect", "-root", root, "-sandbox-network", "allowed", "-mcp-stdio", "fs=/bin/echo"},
				"golem: -sandbox-network requires -sandbox seatbelt or -sandbox bwrap\n"},
			{"http rejected under seatbelt", []string{"mcp", "inspect", "-root", root, "-sandbox", "seatbelt", "-mcp-http", "api=https://example.test/mcp"},
				"golem: -sandbox seatbelt does not admit -mcp-http\n"},
			{"http rejected under bwrap", []string{"mcp", "approve", "-root", root, "-sandbox", "bwrap", "-mcp-http", "api=https://example.test/mcp",
				"-digest", mcpDigestA, "-connection", "hmac-sha256:" + strings.Repeat("0", 64)},
				"golem: -sandbox bwrap does not admit -mcp-http\n"},
			{"developer-dir rejected under bwrap", []string{"mcp", "inspect", "-root", root, "-sandbox", "bwrap", "-sandbox-developer-dir", "-mcp-stdio", "fs=/bin/echo"},
				"golem: -sandbox-developer-dir requires -sandbox seatbelt\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stderr, exit, err := mcpFatalRun(t, tc.args...)
				if exit != 1 || err == nil || stderr != tc.want {
					t.Fatalf("exit=%d err=%v stderr=%q, want %q", exit, err, stderr, tc.want)
				}
			})
		}
	})
}
