//go:build darwin || linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

func buildCLISandboxMCPFixture(t *testing.T) string {
	t.Helper()
	// Keep basename <= 15 bytes (Linux TASK_COMM_LEN-1) so /proc/<pid>/comm
	// matches without truncation when auditing host-namespace reaping under
	// Bubblewrap's --unshare-pid namespace.
	bin := filepath.Join(t.TempDir(), "golem-mcp-fixt")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "../../mcpclient/testdata/sandbox_mcp_fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sandbox_mcp_fixture: %v\n%s", err, out)
	}
	return bin
}

func parseInspectField(t *testing.T, out, label string) string {
	t.Helper()
	prefix := label + ": "
	for _, line := range strings.Split(out, "\n") {
		if after, ok := strings.CutPrefix(line, prefix); ok {
			return after
		}
	}
	t.Fatalf("inspect output lacks %q:\n%s", prefix, out)
	return ""
}

func unframeWireToolResult(raw string) string {
	if nl := strings.IndexByte(raw, '\n'); nl >= 0 && strings.HasPrefix(raw, "<<<TOOL_RESULT ") {
		raw = raw[nl+1:]
	}
	if idx := strings.LastIndex(raw, "\n>>>TOOL_RESULT"); idx >= 0 {
		raw = raw[:idx]
	}
	return raw
}

func assertCLIHostPIDReaped(t *testing.T, pid int) {
	t.Helper()
	if pid <= 0 {
		t.Fatalf("expected positive host PID, got %d", pid)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandboxed MCP subprocess PID %d still alive after shutdown (last signal-0 err: %v)", pid, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func findLinuxFixtureHostPIDs(fixtureBin string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	canonBin := fixtureBin
	if resolved, rerr := filepath.EvalSymlinks(fixtureBin); rerr == nil {
		canonBin = resolved
	}
	wantBase := filepath.Base(fixtureBin)
	wantUID := uint32(os.Getuid())
	selfPID := os.Getpid()

	var pids []int
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		pid, perr := strconv.Atoi(ent.Name())
		if perr != nil || pid <= 0 || pid == selfPID {
			continue
		}
		procDir := "/proc/" + ent.Name()
		cmdline, _ := os.ReadFile(procDir + "/cmdline")
		if len(cmdline) > 0 {
			if bytes.Contains(cmdline, []byte(fixtureBin)) || bytes.Contains(cmdline, []byte(canonBin)) {
				pids = append(pids, pid)
			}
			continue
		}
		info, serr := os.Stat(procDir)
		if serr != nil {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != wantUID {
			continue
		}
		comm, cerr := os.ReadFile(procDir + "/comm")
		if cerr != nil {
			continue
		}
		if strings.TrimSpace(string(comm)) == wantBase {
			pids = append(pids, pid)
		}
	}
	return pids
}

func assertCLISandboxedFixtureReaped(t *testing.T, policy agenttools.SandboxConfig, reportedPID int, fixtureBin string, liveBwrapHostPIDs []int) {
	t.Helper()
	if policy.Runtime != agenttools.SandboxRuntimeBwrap {
		assertCLIHostPIDReaped(t, reportedPID)
		return
	}
	// Under Bubblewrap (--unshare-pid), os.Getpid() inside the MCP server
	// reports its namespace-local PID (PID 2 under bwrap's PID 1 init), which
	// collides with host [kthreadd] (PID 2) on Linux hosts if probed directly
	// via kill(2, 0). Verify PID-namespace isolation via reportedPID and verify
	// host-namespace reaping using the outer /proc PIDs observed while live.
	if reportedPID < 1 || reportedPID > 2 {
		t.Fatalf("expected bwrap PID-namespace child PID in [1,2], got %d", reportedPID)
	}
	if len(liveBwrapHostPIDs) == 0 {
		t.Fatalf("expected to observe live sandboxed MCP process %q in /proc during REPL turn", fixtureBin)
	}
	for _, hpid := range liveBwrapHostPIDs {
		assertCLIHostPIDReaped(t, hpid)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		remaining := findLinuxFixtureHostPIDs(fixtureBin)
		if len(remaining) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("sandboxed MCP fixture %q still present in /proc after shutdown: host PIDs %v", fixtureBin, remaining)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func writeStdinScript(t *testing.T, f *os.File, content string) {
	t.Helper()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
}

func expectedMCPPermissionEntry(alias string, policy agenttools.SandboxConfig) string {
	if !nativeSandbox(policy) {
		return alias + "(stdio,unconfined)"
	}
	net := "denied"
	if policy.Runtime == agenttools.SandboxRuntimeBwrap {
		net = "ip-denied"
	}
	if policy.AllowNetwork {
		net = "allowed"
	}
	return alias + "(stdio," + string(policy.Runtime) + ",workspace=ro,network=" + net + ")"
}

func TestNativeSandboxMCPBehavioralCLI(t *testing.T) {
	probeRoot := canonicalDir(t, t.TempDir())
	policy := nativePolicyForTest(t, probeRoot)
	rtName := string(policy.Runtime)
	fixtureBin := buildCLISandboxMCPFixture(t)
	stdioSpec := "sb=" + strconv.Quote(fixtureBin) + " serve"

	// 1. End-to-end golem mcp inspect + approve writing v3 pins, REPL turn
	// under real Seatbelt/Bubblewrap with ApprovalAlways, OriginForeign strict
	// exposure, read-only workspace + network confinement, permissions:/status
	// disclosure, and clean subprocess reaping on exit.
	t.Run("inspect_approve_repl_confinement_and_strict_exposure", func(t *testing.T) {
		outsideDir := canonicalDir(t, t.TempDir())
		outsideSecret := filepath.Join(outsideDir, "secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("top-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		outsideWrite := filepath.Join(outsideDir, "escaped.txt")

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		var accepted atomic.Int32
		go func() {
			for {
				conn, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				accepted.Add(1)
				_ = conn.Close()
			}
		}()

		var (
			fsArgsJSON, netArgsJSON string
			livePIDsMu              sync.Mutex
			liveBwrapHostPIDs       []int
		)
		cfgPath, rawRoot, requests := fenceWireHarness(t, func(req wireRequest) []string {
			switch len(req.toolMessages()) {
			case 0:
				return sseToolCall("c1", "mcp__sb__probe_fs", fsArgsJSON)
			case 1:
				return sseToolCall("c2", "mcp__sb__probe_net", netArgsJSON)
			case 2:
				return sseToolCall("c3", "mcp__sb__probe_env", `{}`)
			case 3:
				if policy.Runtime == agenttools.SandboxRuntimeBwrap {
					livePIDsMu.Lock()
					liveBwrapHostPIDs = findLinuxFixtureHostPIDs(fixtureBin)
					livePIDsMu.Unlock()
				}
				return sseToolCall("c4", "write_file", `{"path":"post_exposure.txt","content":"should-not-write"}`)
			default:
				return sseAnswer("all-probes-complete")
			}
		})
		root := canonicalDir(t, rawRoot)
		wsReadme := filepath.Join(root, "readme.txt")
		if err := os.WriteFile(wsReadme, []byte("hello-cli-sandbox"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitHooksDir := filepath.Join(root, ".git", "hooks")
		if err := os.MkdirAll(gitHooksDir, 0o700); err != nil {
			t.Fatal(err)
		}
		wsCreated := filepath.Join(root, "created.txt")
		wsHook := filepath.Join(gitHooksDir, "pre-commit")
		rawFSArgs, err := json.Marshal(map[string]string{
			"workspace_read":      wsReadme,
			"workspace_write":     wsCreated,
			"workspace_overwrite": wsReadme,
			"git_hook_write":      wsHook,
			"outside_read":        outsideSecret,
			"outside_write":       outsideWrite,
		})
		if err != nil {
			t.Fatal(err)
		}
		fsArgsJSON = string(rawFSArgs)
		rawNetArgs, err := json.Marshal(map[string]string{"addr": ln.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		netArgsJSON = string(rawNetArgs)

		// Compare host inspect vs native sandbox inspect.
		hostInspect, _, err := trustCommand(t, "inspect", "-root", root, "-mcp-stdio", stdioSpec)
		if err != nil {
			t.Fatalf("host inspect: %v", err)
		}
		if got := parseInspectField(t, hostInspect, "connection sandbox"); got != "unconfined" {
			t.Fatalf("host inspect connection sandbox = %q, want unconfined", got)
		}
		hostConn := parseInspectField(t, hostInspect, "connection candidate")

		nativeInspect, _, err := trustCommand(t, "inspect", "-root", root, "-sandbox", rtName, "-mcp-stdio", stdioSpec)
		if err != nil {
			t.Fatalf("native inspect: %v", err)
		}
		sbLine := parseInspectField(t, nativeInspect, "connection sandbox")
		wantNet := "denied"
		if policy.Runtime == agenttools.SandboxRuntimeBwrap {
			wantNet = "ip-denied"
		}
		for _, sub := range []string{`runtime="` + rtName + `"`, "workspace=ro", "network=" + wantNet} {
			if !strings.Contains(sbLine, sub) {
				t.Fatalf("native inspect connection sandbox = %q, want %q", sbLine, sub)
			}
		}
		nativeDigest := parseInspectField(t, nativeInspect, "candidate")
		nativeConn := parseInspectField(t, nativeInspect, "connection candidate")
		if nativeConn == hostConn {
			t.Fatalf("native connection fingerprint %q must differ from host fingerprint", nativeConn)
		}
		pinPathQuoted := parseInspectField(t, nativeInspect, "pin file")
		pinPath, err := strconv.Unquote(pinPathQuoted)
		if err != nil {
			t.Fatalf("unquote pin path %q: %v", pinPathQuoted, err)
		}

		// Approve under matching -sandbox flag and verify v3 pin schema on disk.
		_, approveStderr, err := trustCommand(t, "approve", "-root", root, "-sandbox", rtName,
			"-mcp-stdio", stdioSpec, "-digest", nativeDigest, "-connection", nativeConn)
		if err != nil {
			t.Fatalf("native approve: %v\nstderr:\n%s", err, approveStderr)
		}
		rawPin, err := os.ReadFile(pinPath)
		if err != nil {
			t.Fatalf("read pin %s: %v", pinPath, err)
		}
		var pinDoc struct {
			Version    int `json:"version"`
			Connection struct {
				Fields map[string]string `json:"fields"`
			} `json:"connection"`
		}
		if err := json.Unmarshal(rawPin, &pinDoc); err != nil {
			t.Fatalf("unmarshal pin JSON: %v", err)
		}
		if pinDoc.Version != 3 || len(pinDoc.Connection.Fields["sandbox"]) != 64 {
			t.Fatalf("pin JSON = %s, want version 3 with 64-hex connection.fields.sandbox HMAC", rawPin)
		}

		// Run REPL session with -sandbox <rt>, -strict-approval, -allow-write, and -v:
		// - /auto-edits on seeds the reusable file-write grant;
		// - c1 answers "a" (rejected on ApprovalAlways MCP prompt) then "y";
		// - c2 and c3 answer "y";
		// - c4 (write_file) must prompt fresh because the foreign MCP result exposed
		//   the session under -strict-approval, and "n" denies the write;
		// - /status prints live permissions including mcp=sb(...).
		stdin, stdout, stderr := runTestFiles(t)
		writeStdinScript(t, stdin, "/auto-edits on\nrun probes\na\ny\ny\ny\nn\n/status\n")
		err = run([]string{
			"-config", cfgPath, "-root", root, "-profile", "trusted",
			"-sandbox", rtName, "-strict-approval", "-allow-write",
			"-mcp-stdio", stdioSpec,
			"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
			"-no-project-context", "-no-git-context", "-no-auto-index", "-v",
		}, stdin, stdout, stderr)
		outText := readRunTestFile(t, stdout)
		errText := readRunTestFile(t, stderr)
		if err != nil {
			t.Fatalf("REPL run failed: %v\nstdout:\n%s\nstderr:\n%s", err, outText, errText)
		}

		reqs := requests()
		if len(reqs) < 5 {
			t.Fatalf("expected 5 model steps, saw %d\nstdout:\n%s\nstderr:\n%s", len(reqs), outText, errText)
		}
		toolMsgs := reqs[4].toolMessages()
		if len(toolMsgs) != 4 {
			t.Fatalf("expected 4 tool messages on final request, saw %d", len(toolMsgs))
		}

		var fsRes map[string]string
		if err := json.Unmarshal([]byte(unframeWireToolResult(toolMsgs[0].Content)), &fsRes); err != nil {
			t.Fatalf("decode probe_fs result %q: %v", toolMsgs[0].Content, err)
		}
		// containment: MCP-SANDBOX-NATIVE
		if fsRes["workspace_read"] != "ok:hello-cli-sandbox" || fsRes["tmp_write"] != "ok" {
			t.Fatalf("probe_fs control reads/tmp_write failed: %+v", fsRes)
		}
		for _, deniedKey := range []string{"workspace_write", "workspace_overwrite", "git_hook_write", "outside_read", "outside_write"} {
			if !strings.HasPrefix(fsRes[deniedKey], "err:") {
				t.Fatalf("probe_fs[%q] = %q, want err:...", deniedKey, fsRes[deniedKey])
			}
		}
		if got, rerr := os.ReadFile(wsReadme); rerr != nil || string(got) != "hello-cli-sandbox" {
			t.Fatalf("readme.txt after probe_fs = %q (%v), want unchanged", got, rerr)
		}
		for _, forbidden := range []string{wsCreated, wsHook, outsideWrite, filepath.Join(root, "post_exposure.txt")} {
			if _, serr := os.Stat(forbidden); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("forbidden file %s exists or unexpected err: %v", forbidden, serr)
			}
		}

		netRes := unframeWireToolResult(toolMsgs[1].Content)
		if !strings.HasPrefix(netRes, "err:") || accepted.Load() != 0 {
			t.Fatalf("probe_net = %q, accepted = %d; want err:... and 0 accepted connections", netRes, accepted.Load())
		}

		var envRes struct {
			PID int `json:"pid"`
		}
		if err := json.Unmarshal([]byte(unframeWireToolResult(toolMsgs[2].Content)), &envRes); err != nil {
			t.Fatalf("decode probe_env result %q: %v", toolMsgs[2].Content, err)
		}
		livePIDsMu.Lock()
		observedHostPIDs := append([]int(nil), liveBwrapHostPIDs...)
		livePIDsMu.Unlock()
		assertCLISandboxedFixtureReaped(t, policy, envRes.PID, fixtureBin, observedHostPIDs)

		wantMCPEntry := "mcp=" + expectedMCPPermissionEntry("sb", policy)
		if !strings.Contains(errText, wantMCPEntry) {
			t.Fatalf("startup -v details lack %q:\n%s", wantMCPEntry, errText)
		}
		if !strings.Contains(outText, wantMCPEntry) {
			t.Fatalf("/status output lacks %q:\n%s", wantMCPEntry, outText)
		}

		// 2. Policy-change preflight refusal (connection_changed: sandbox) on both
		// host transition and -sandbox-network allowed transition, with sandbox-flag
		// repair guidance and mcp_untrusted machine output.
		const wantRepair = "review with golem mcp inspect using the same -root, server, -mcp-env and -sandbox (-sandbox-network, -sandbox-read-root, -sandbox-developer-dir, -sandbox-env, -sandbox-temp-env) arguments and explicit alias=sb, then golem mcp approve with those same arguments and the -digest and -connection it prints"
		for _, tc := range []struct {
			name  string
			extra []string
		}{
			{"native_pin_run_on_host", nil},
			{"native_pin_run_with_network_allowed", []string{"-sandbox", rtName, "-sandbox-network", "allowed"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in, out, diag := runTestFiles(t)
				var fc fatalContext
				args := append([]string{
					"-config", cfgPath, "-root", root,
					"-p", "hi", "-output-format", "json",
					"-mcp-stdio", stdioSpec,
					"-no-probe", "-no-cap-probe", "-no-project-context", "-no-git-context", "-no-rag",
				}, tc.extra...)
				rerr := runCLI(&fc, args, in, out, diag)
				code := finishCLI(rerr, fc, diag)
				gotOut := readRunTestFile(t, out)
				gotErr := readRunTestFile(t, diag)
				if code != 1 || gotOut != mcpUntrustedRecord {
					t.Fatalf("code=%d err=%v stdout=%q\nstderr:\n%s", code, rerr, gotOut, gotErr)
				}
				for _, want := range []string{"its connection changed", "changed: sandbox", wantRepair} {
					if !strings.Contains(gotErr, want) {
						t.Fatalf("stderr lacks %q:\n%s", want, gotErr)
					}
				}
			})
		}
	})

	// 3. Connected MCP servers with zero selected tools (-mcp-tools 'sb=') are
	// still disclosed in permissions: and /status under both native sandbox and
	// legacy host (unconfined) modes.
	t.Run("zero_selected_tools_disclosed_in_permissions_and_status", func(t *testing.T) {
		for _, native := range []bool{true, false} {
			label := "host_unconfined"
			var legPolicy agenttools.SandboxConfig
			var sbArgs []string
			if native {
				label = "native_" + rtName
				legPolicy = policy
				sbArgs = []string{"-sandbox", rtName}
			}
			t.Run(label, func(t *testing.T) {
				cfgPath, rawRoot, _ := fenceWireHarness(t, func(wireRequest) []string {
					return sseAnswer("unused")
				})
				root := canonicalDir(t, rawRoot)
				inspectArgs := append([]string{"inspect", "-root", root}, sbArgs...)
				inspectArgs = append(inspectArgs, "-mcp-stdio", stdioSpec)
				inspectOut, _, err := trustCommand(t, inspectArgs...)
				if err != nil {
					t.Fatalf("inspect: %v", err)
				}
				approveArgs := append([]string{"approve", "-root", root}, sbArgs...)
				approveArgs = append(approveArgs, "-mcp-stdio", stdioSpec,
					"-digest", parseInspectField(t, inspectOut, "candidate"),
					"-connection", parseInspectField(t, inspectOut, "connection candidate"))
				if _, diag, err := trustCommand(t, approveArgs...); err != nil {
					t.Fatalf("approve: %v\n%s", err, diag)
				}

				stdin, stdout, stderr := runTestFiles(t)
				writeStdinScript(t, stdin, "/status\n")
				runArgs := append([]string{
					"-config", cfgPath, "-root", root, "-profile", "trusted",
					"-mcp-stdio", stdioSpec, "-mcp-tools", "sb=",
					"-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag",
					"-no-project-context", "-no-git-context", "-no-auto-index", "-v",
				}, sbArgs...)
				if err := run(runArgs, stdin, stdout, stderr); err != nil {
					t.Fatalf("run: %v\nstderr:\n%s", err, readRunTestFile(t, stderr))
				}
				outText := readRunTestFile(t, stdout)
				errText := readRunTestFile(t, stderr)
				wantMCP := "mcp=" + expectedMCPPermissionEntry("sb", legPolicy)
				if !strings.Contains(errText, "mcp: attached 0 tool(s) from 1 configured server(s)") {
					t.Fatalf("stderr lacks 0-tool attachment line:\n%s", errText)
				}
				if strings.Contains(errText, "mcp__sb__") || strings.Contains(outText, "mcp__sb__") {
					t.Fatalf("expected zero mounted mcp__sb__ tools:\nstdout:\n%s\nstderr:\n%s", outText, errText)
				}
				if !strings.Contains(errText, wantMCP) || !strings.Contains(outText, wantMCP) {
					t.Fatalf("want %q in both startup -v details and /status:\nstdout:\n%s\nstderr:\n%s", wantMCP, outText, errText)
				}
			})
		}
	})

	// 4. Fail-closed CLI refusals for -strict-approval + -sandbox-network allowed
	// + -mcp-stdio and for -mcp-http under native sandboxes.
	t.Run("strict_network_allowed_and_http_mcp_refusals", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		for _, tc := range []struct {
			name string
			args []string
			code int
			want string
		}{
			{"strict_network_allowed_mcp_stdio",
				[]string{"-root", probeRoot, "-sandbox", rtName, "-sandbox-network", "allowed", "-strict-approval", "-mcp-stdio", stdioSpec},
				1, "golem: -strict-approval with -sandbox " + rtName + " and -sandbox-network allowed does not admit -mcp-stdio\n"},
			{"strict_network_allowed_mcp_stdio_oneshot",
				[]string{"-root", probeRoot, "-p", "hi", "-sandbox", rtName, "-sandbox-network", "allowed", "-strict-approval", "-mcp-stdio", stdioSpec},
				2, "golem: -strict-approval with -sandbox " + rtName + " and -sandbox-network allowed does not admit -mcp-stdio\n"},
			{"native_mcp_http",
				[]string{"-root", probeRoot, "-sandbox", rtName, "-mcp-http", "api=https://example.test/mcp"},
				1, "golem: -sandbox " + rtName + " does not admit -mcp-http\n"},
			{"inspect_native_mcp_http",
				[]string{"mcp", "inspect", "-root", probeRoot, "-sandbox", rtName, "-mcp-http", "api=https://example.test/mcp"},
				1, "golem: -sandbox " + rtName + " does not admit -mcp-http\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gotErr, code, err := mcpFatalRun(t, tc.args...)
				if code != tc.code || err == nil || gotErr != tc.want {
					t.Fatalf("code=%d err=%v stderr=%q, want code=%d stderr=%q", code, err, gotErr, tc.code, tc.want)
				}
			})
		}
	})
}
