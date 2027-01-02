//go:build darwin || linux

package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

func nativeSandboxRuntimeForHost(t *testing.T) agenttools.SandboxRuntime {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		return agenttools.SandboxRuntimeSeatbelt
	case "linux":
		return agenttools.SandboxRuntimeBwrap
	default:
		t.Skipf("no native sandbox on %s", runtime.GOOS)
		return ""
	}
}

func requireNativeSandbox(t *testing.T, ws string) agenttools.SandboxRuntime {
	t.Helper()
	rt := nativeSandboxRuntimeForHost(t)
	if err := agenttools.ValidateSandbox(agenttools.SandboxConfig{Runtime: rt}, ws); err != nil {
		if (rt == agenttools.SandboxRuntimeSeatbelt && os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1") ||
			(rt == agenttools.SandboxRuntimeBwrap && os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1") {
			t.Fatalf("native sandbox %s required but unavailable: %v", rt, err)
		}
		t.Skipf("native sandbox %s unavailable on this host: %v", rt, err)
	}
	return rt
}

func sandboxWorkspaceAndPins(t *testing.T) (string, *PinStore) {
	t.Helper()
	canon, err := agenttools.CanonicalWorkspaceRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pins, err := newPinStore(canon, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return canon, pins
}

// buildSandboxMCPFixture builds the uninstrumented (CGO_ENABLED=0, no -race)
// real local MCP stdio server binary so both non-race and -race host runs
// execute the full behavioral suite under real Seatbelt and Bubblewrap.
func buildSandboxMCPFixture(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sandbox-mcp-fixture")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./testdata/sandbox_mcp_fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sandbox_mcp_fixture: %v\n%s", err, out)
	}
	return bin
}

func sandboxFixtureServer(exe, ws, mode string, cfg agenttools.SandboxConfig, onStart func(int)) Server {
	s := StdioServer("sb", []string{exe, mode}).
		WithDir(ws).
		WithSandbox(cfg)
	s.terminateDuration = 350 * time.Millisecond
	s.onNativeStart = onStart
	return s
}

func findMCPTool(t *testing.T, m *Manager, suffix string) agent.Tool {
	t.Helper()
	for _, tl := range m.Tools() {
		if strings.HasSuffix(tl.Spec().Name, "__"+suffix) {
			return tl
		}
	}
	t.Fatalf("tool %q not found in %d tools", suffix, len(m.Tools()))
	return nil
}

func listSelfOpenFDs(t *testing.T) []int {
	t.Helper()
	dir := "/proc/self/fd"
	if runtime.GOOS == "darwin" {
		dir = "/dev/fd"
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatalf("open %s: %v", dir, err)
	}
	selfFD := int(f.Fd())
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var out []int
	for _, n := range names {
		fd, err := strconv.Atoi(n)
		if err != nil || fd == selfFD {
			continue
		}
		out = append(out, fd)
	}
	slices.Sort(out)
	return out
}

func assertHostPIDReaped(t *testing.T, pid int) {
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
			t.Fatalf("host pid %d still alive/unreaped (kill 0 = %v)", pid, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func assertChildOpenFDAllowlist(t *testing.T, openFDs []int, details map[string]string) {
	t.Helper()
	var inherited []int
	for _, fd := range openFDs {
		info := details[strconv.Itoa(fd)]
		if fd <= 2 {
			inherited = append(inherited, fd)
			continue
		}
		// On Linux, the Go runtime inside the fixture opens its own O_CLOEXEC
		// epoll/eventfd descriptors after execve. Every other fd > 2 (including
		// any leaked parent FD or bwrap --args fd 3) is forbidden.
		if runtime.GOOS == "linux" &&
			(info == "cloexec=true target=anon_inode:[eventpoll]" || info == "cloexec=true target=anon_inode:[eventfd]") {
			continue
		}
		t.Fatalf("unexpected open fd %d (%s) in sandboxed MCP child; details=%v", fd, info, details)
	}
	if !slices.Equal(inherited, []int{0, 1, 2}) {
		t.Fatalf("sandboxed MCP child stdio fds = %v (details=%v), want [0 1 2]", inherited, details)
	}
}

func listSeatbeltTempDirs() map[string]bool {
	if runtime.GOOS != "darwin" {
		return nil
	}
	matches, _ := filepath.Glob("/private/tmp/go-llm-seatbelt-*")
	out := make(map[string]bool, len(matches))
	for _, m := range matches {
		out[m] = true
	}
	return out
}

func assertNoNewSeatbeltTempDirs(t *testing.T, before map[string]bool) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var leaked []string
		for dir := range listSeatbeltTempDirs() {
			if !before[dir] {
				leaked = append(leaked, dir)
			}
		}
		if len(leaked) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leaked Seatbelt private temp directories: %v", leaked)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestNativeSandboxMCPBehavioral(t *testing.T) {
	ws, _ := sandboxWorkspaceAndPins(t)
	rt := requireNativeSandbox(t, ws)
	exe := buildSandboxMCPFixture(t)

	// Copy fixture binary inside workspace to prove workspace-resident binaries
	// execute under read-only workspace mounts (including bwrap --ro-bind).
	wsExe := filepath.Join(ws, "ws-sandbox-mcp-fixture")
	rawBin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsExe, rawBin, 0o755); err != nil {
		t.Fatal(err)
	}

	wsFile := filepath.Join(ws, "hello.txt")
	if err := os.WriteFile(wsFile, []byte("workspace-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitHooks := filepath.Join(ws, ".git", "hooks")
	if err := os.MkdirAll(gitHooks, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("outside-secret-canary"), 0o600); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	// Ambient credential canary must never reach the sandboxed server.
	t.Setenv("GO_LLM_MCP_AMBIENT_SECRET_CANARY", "ambient-secret-never-leak")

	t.Run("protocol_stdio_stderr_separation_workspace_bin_and_pin_v3", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			bin  string
			mode string
			cfg  agenttools.SandboxConfig
		}{
			{"external_binary_serve", exe, "serve", agenttools.SandboxConfig{Runtime: rt}},
			{"workspace_binary_ro_mount", wsExe, "serve", agenttools.SandboxConfig{Runtime: rt}},
			{"startup_and_call_stderr_spam", exe, "spam-stderr", agenttools.SandboxConfig{Runtime: rt}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tempBefore := listSeatbeltTempDirs()
				pins, err := newPinStore(ws, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var hostPID atomic.Int64
				s := sandboxFixtureServer(tc.bin, ws, tc.mode, tc.cfg, func(pid int) {
					hostPID.Store(int64(pid))
				})

				// Inspect -> Approve -> RequirePinned Connect end-to-end under real sandbox.
				insp, err := Inspect(context.Background(), Implementation{Name: "test", Version: "1"}, s, pins)
				if err != nil {
					t.Fatalf("Inspect: %v", err)
				}
				assertHostPIDReaped(t, int(hostPID.Load()))
				if !strings.Contains(insp.CandidateConnection.Sandbox, "workspace=ro") {
					t.Fatalf("CandidateConnection.Sandbox = %q, want workspace=ro", insp.CandidateConnection.Sandbox)
				}

				if _, err := Approve(context.Background(), Implementation{Name: "test", Version: "1"}, s, pins, approvalFor(insp)); err != nil {
					t.Fatalf("Approve: %v", err)
				}
				assertHostPIDReaped(t, int(hostPID.Load()))
				if !bytes.Contains(pinBytes(t, pins, "sb"), []byte(`"version":3`)) {
					t.Fatalf("Approve did not write v3 pin: %s", pinBytes(t, pins, "sb"))
				}

				m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins, RequirePinned: true})
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
				livePID := int(hostPID.Load())
				if len(m.Tools()) != 6 || len(warns) != 0 {
					_ = m.Close()
					t.Fatalf("tools=%d warns=%v, want 6 tools and 0 warnings", len(m.Tools()), warns)
				}
				for _, tl := range m.Tools() {
					if !IsSandboxedTool(tl, tc.cfg, ws) {
						_ = m.Close()
						t.Fatalf("IsSandboxedTool(%s) = false, want true", tl.Spec().Name)
					}
					if IsSandboxedTool(tl, agenttools.SandboxConfig{}, ws) {
						_ = m.Close()
						t.Fatalf("IsSandboxedTool(%s, host) = true, want false", tl.Spec().Name)
					}
				}

				echo := findMCPTool(t, m, "echo")
				res, err := echo.Invoke(context.Background(), json.RawMessage(`{"msg":"hello-sandbox","spam_stderr":262144}`))
				if err != nil || res.IsError || res.Content != "echo:hello-sandbox" {
					_ = m.Close()
					t.Fatalf("echo = (%+v, %v)", res, err)
				}
				if err := m.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				assertHostPIDReaped(t, livePID)
				assertNoNewSeatbeltTempDirs(t, tempBefore)
			})
		}

		if runtime.GOOS == "linux" {
			t.Run("linux_bwrap_prlimit_memory_cap", func(t *testing.T) {
				pins, err := newPinStore(ws, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var hostPID atomic.Int64
				cfg := agenttools.SandboxConfig{Runtime: rt, MemoryCapMB: 1024}
				s := sandboxFixtureServer(exe, ws, "serve", cfg, func(pid int) {
					hostPID.Store(int64(pid))
				})
				m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				if err != nil || len(m.Tools()) != 6 {
					t.Fatalf("Connect prlimit = (tools=%d, warns=%v, err=%v)", len(m.Tools()), warns, err)
				}
				if !IsSandboxedTool(m.Tools()[0], cfg, ws) {
					_ = m.Close()
					t.Fatal("IsSandboxedTool false for prlimit sandboxed tool")
				}
				res, err := findMCPTool(t, m, "echo").Invoke(context.Background(), json.RawMessage(`{"msg":"prlimit-ok"}`))
				if err != nil || res.IsError || res.Content != "echo:prlimit-ok" {
					_ = m.Close()
					t.Fatalf("prlimit echo = (%+v, %v)", res, err)
				}
				if err := m.Close(); err != nil {
					t.Fatalf("Close prlimit: %v", err)
				}
				assertHostPIDReaped(t, int(hostPID.Load()))
			})
		}
	})

	t.Run("confinement_ro_workspace_private_temp_network_env_fds_and_cmdline", func(t *testing.T) {
		fdsBefore := len(listSelfOpenFDs(t))
		tempBefore := listSeatbeltTempDirs()

		// Open an extra file in the parent process to verify no parent FDs leak into the child.
		extraParentFile, err := os.Open(wsFile)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = extraParentFile.Close() }()

		const explicitSecret = "explicit-mcp-secret-value-580"
		bigVal := strings.Repeat("Q", 96*1024) // >64 KiB pipe buffer for bwrap --args FD streaming
		t.Setenv("GO_LLM_MCP_ALLOWED_INHERIT", explicitSecret)

		le := hostLaunchEnv()
		baseLookup := le.lookup
		le.lookup = func(name string) (string, bool) {
			if name == "PATH" {
				v, _ := baseLookup("PATH")
				return ".:relative/bin::" + v, true
			}
			if name == "TMPDIR" {
				return "/var/folders/host-ambient-tmpdir-never-use", true
			}
			return baseLookup(name)
		}

		pins, err := newPinStore(ws, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var hostPID atomic.Int64
		s := sandboxFixtureServer(exe, ws, "serve", agenttools.SandboxConfig{Runtime: rt}, func(pid int) {
			hostPID.Store(int64(pid))
		}).WithEnv(
			InheritEnv("GO_LLM_MCP_ALLOWED_INHERIT"),
			SetEnv("GO_LLM_MCP_LARGE", bigVal),
			SetEnv("GO_LLM_MCP_EMPTY", ""),
			SetEnv("GO_LLM_MCP_FLAG", "--bind"),
		)

		m, warns, err := connectWithHooks(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins}, &connectHooks{launch: &le})
		if err != nil || len(m.Tools()) != 6 {
			t.Fatalf("Connect = (tools=%d, warns=%v, err=%v)", len(m.Tools()), warns, err)
		}

		// 1. Environment narrowing (#578), private TMPDIR, PATH filtering, open-FD allowlist.
		envRes, err := findMCPTool(t, m, "probe_env").Invoke(context.Background(), json.RawMessage(`{}`))
		if err != nil || envRes.IsError {
			_ = m.Close()
			t.Fatalf("probe_env = (%+v, %v)", envRes, err)
		}
		var envData struct {
			PID       int               `json:"pid"`
			WD        string            `json:"wd"`
			TMPDIR    string            `json:"tmpdir"`
			Env       map[string]string `json:"env"`
			OpenFDs   []int             `json:"open_fds"`
			FDDetails map[string]string `json:"fd_details"`
		}
		if err := json.Unmarshal([]byte(envRes.Content), &envData); err != nil {
			_ = m.Close()
			t.Fatalf("unmarshal probe_env: %v (%s)", err, envRes.Content)
		}
		if _, leaked := envData.Env["GO_LLM_MCP_AMBIENT_SECRET_CANARY"]; leaked {
			_ = m.Close()
			t.Fatal("ambient credential canary leaked into sandboxed MCP server")
		}
		if envData.Env["GO_LLM_MCP_ALLOWED_INHERIT"] != explicitSecret {
			_ = m.Close()
			t.Fatalf("GO_LLM_MCP_ALLOWED_INHERIT = %q, want %q", envData.Env["GO_LLM_MCP_ALLOWED_INHERIT"], explicitSecret)
		}
		if len(envData.Env["GO_LLM_MCP_LARGE"]) != len(bigVal) {
			_ = m.Close()
			t.Fatalf("GO_LLM_MCP_LARGE len = %d, want %d", len(envData.Env["GO_LLM_MCP_LARGE"]), len(bigVal))
		}
		if v, ok := envData.Env["GO_LLM_MCP_EMPTY"]; !ok || v != "" {
			_ = m.Close()
			t.Fatalf("GO_LLM_MCP_EMPTY = (%q, %t), want (\"\", true)", v, ok)
		}
		if envData.Env["GO_LLM_MCP_FLAG"] != "--bind" {
			_ = m.Close()
			t.Fatalf("GO_LLM_MCP_FLAG = %q, want --bind", envData.Env["GO_LLM_MCP_FLAG"])
		}
		for _, entry := range strings.Split(envData.Env["PATH"], ":") {
			if entry == "" || !strings.HasPrefix(entry, "/") {
				_ = m.Close()
				t.Fatalf("child PATH retained empty or relative entry: %q", envData.Env["PATH"])
			}
		}
		if envData.TMPDIR == "/var/folders/host-ambient-tmpdir-never-use" {
			_ = m.Close()
			t.Fatal("child inherited ambient host TMPDIR instead of sandbox private temp")
		}
		if runtime.GOOS == "darwin" {
			if !strings.HasPrefix(envData.TMPDIR, "/private/tmp/go-llm-seatbelt-") {
				_ = m.Close()
				t.Fatalf("darwin TMPDIR = %q, want /private/tmp/go-llm-seatbelt-*", envData.TMPDIR)
			}
		} else if envData.TMPDIR != "/tmp" {
			_ = m.Close()
			t.Fatalf("linux TMPDIR = %q, want /tmp", envData.TMPDIR)
		}
		assertChildOpenFDAllowlist(t, envData.OpenFDs, envData.FDDetails)

		// On Linux, fail closed if /proc/<hostPID>/cmdline is unreadable/empty,
		// require --args 3, and verify --setenv and forwarded secrets never appear.
		liveHostPID := int(hostPID.Load())
		if runtime.GOOS == "linux" {
			cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(liveHostPID), "cmdline"))
			if err != nil || len(cmdline) == 0 {
				_ = m.Close()
				t.Fatalf("read /proc/%d/cmdline = (%d bytes, %v)", liveHostPID, len(cmdline), err)
			}
			cmdStr := string(cmdline)
			if !strings.Contains(cmdStr, "--args\x003\x00") {
				_ = m.Close()
				t.Fatalf("bwrap /proc/%d/cmdline missing --args 3: %q", liveHostPID, cmdStr)
			}
			if strings.Contains(cmdStr, "--setenv") || strings.Contains(cmdStr, explicitSecret) || strings.Contains(cmdStr, bigVal) {
				_ = m.Close()
				t.Fatalf("bwrap /proc/%d/cmdline exposed env arguments or secret value", liveHostPID)
			}
		}

		// 2. Read-only workspace, private temp RW, outside read/write denial.
		fsArgs, _ := json.Marshal(map[string]string{
			"workspace_read":      wsFile,
			"workspace_write":     filepath.Join(ws, "ro-created.txt"),
			"workspace_overwrite": wsFile,
			"git_hook_write":      filepath.Join(gitHooks, "pre-commit"),
			"outside_read":        outsideSecret,
			"outside_write":       filepath.Join(outsideDir, "escaped.txt"),
		})
		fsRes, err := findMCPTool(t, m, "probe_fs").Invoke(context.Background(), fsArgs)
		if err != nil || fsRes.IsError {
			_ = m.Close()
			t.Fatalf("probe_fs = (%+v, %v)", fsRes, err)
		}
		var fsData map[string]string
		if err := json.Unmarshal([]byte(fsRes.Content), &fsData); err != nil {
			_ = m.Close()
			t.Fatal(err)
		}
		if fsData["workspace_read"] != "ok:workspace-ok" {
			_ = m.Close()
			t.Fatalf("workspace_read = %q, want ok:workspace-ok", fsData["workspace_read"])
		}
		if fsData["tmp_write"] != "ok" {
			_ = m.Close()
			t.Fatalf("tmp_write = %q, want ok", fsData["tmp_write"])
		}
		for _, denied := range []string{"workspace_write", "workspace_overwrite", "git_hook_write", "outside_read", "outside_write"} {
			if !strings.HasPrefix(fsData[denied], "err:") {
				_ = m.Close()
				t.Fatalf("read-only sandbox allowed %s: %q", denied, fsData[denied])
			}
		}

		// 3. Network denied by default.
		netArgs, _ := json.Marshal(map[string]string{"addr": ln.Addr().String()})
		netRes, err := findMCPTool(t, m, "probe_net").Invoke(context.Background(), netArgs)
		if err != nil || netRes.IsError || !strings.HasPrefix(netRes.Content, "err:") {
			_ = m.Close()
			t.Fatalf("AllowNetwork=false probe_net = (%+v, %v), want err:*", netRes, err)
		}

		childTmp := envData.TMPDIR
		if err := m.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		assertHostPIDReaped(t, liveHostPID)
		if runtime.GOOS == "darwin" {
			if _, err := os.Stat(childTmp); !os.IsNotExist(err) {
				t.Fatalf("Seatbelt temp %s was not removed on Close (err=%v)", childTmp, err)
			}
		}
		assertNoNewSeatbeltTempDirs(t, tempBefore)

		// 4. Opt-in AllowNetwork=true permits TCP while keeping workspace RO and outside denied.
		pinsNet, err := newPinStore(ws, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var netPID atomic.Int64
		sNet := sandboxFixtureServer(exe, ws, "serve", agenttools.SandboxConfig{Runtime: rt, AllowNetwork: true}, func(pid int) {
			netPID.Store(int64(pid))
		})
		mNet, warnsNet, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{sNet}, ConnectOptions{Pins: pinsNet})
		if err != nil || len(mNet.Tools()) != 6 {
			t.Fatalf("Connect AllowNetwork=true = (tools=%d, warns=%v, err=%v)", len(mNet.Tools()), warnsNet, err)
		}
		netAllowRes, err := findMCPTool(t, mNet, "probe_net").Invoke(context.Background(), netArgs)
		if err != nil || netAllowRes.IsError || netAllowRes.Content != "ok" {
			_ = mNet.Close()
			t.Fatalf("AllowNetwork=true probe_net = (%+v, %v), want ok", netAllowRes, err)
		}
		fsNetRes, err := findMCPTool(t, mNet, "probe_fs").Invoke(context.Background(), fsArgs)
		if err != nil || fsNetRes.IsError {
			_ = mNet.Close()
			t.Fatalf("AllowNetwork=true probe_fs = (%+v, %v)", fsNetRes, err)
		}
		var fsNetData map[string]string
		_ = json.Unmarshal([]byte(fsNetRes.Content), &fsNetData)
		for _, denied := range []string{"workspace_write", "workspace_overwrite", "git_hook_write", "outside_read", "outside_write"} {
			if !strings.HasPrefix(fsNetData[denied], "err:") {
				_ = mNet.Close()
				t.Fatalf("AllowNetwork=true allowed %s: %q", denied, fsNetData[denied])
			}
		}
		if err := mNet.Close(); err != nil {
			t.Fatalf("Close AllowNetwork=true: %v", err)
		}
		assertHostPIDReaped(t, int(netPID.Load()))

		if fdsAfter := len(listSelfOpenFDs(t)); fdsAfter > fdsBefore+2 {
			t.Fatalf("FD leak detected: before=%d after=%d", fdsBefore, fdsAfter)
		}
	})

	t.Run("lifecycle_406_cancel_blocked_io_inflight_close_descendants_and_lockosthread", func(t *testing.T) {
		fdsBefore := len(listSelfOpenFDs(t))
		tempBefore := listSeatbeltTempDirs()

		// 1. Failed initialization (#406 unsupported protocol) and early exit.
		for _, mode := range []string{"unsupported", "exit-early"} {
			t.Run(mode, func(t *testing.T) {
				pins, err := newPinStore(ws, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var pid atomic.Int64
				s := sandboxFixtureServer(exe, ws, mode, agenttools.SandboxConfig{Runtime: rt}, func(p int) {
					pid.Store(int64(p))
				})
				m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				if err != nil {
					t.Fatalf("%s Connect err: %v", mode, err)
				}
				wantAdmission(t, m, warns, "unavailable")
				_ = m.Close()
				assertHostPIDReaped(t, int(pid.Load()))
			})
		}

		// 2. Canceled startup during initialize (including unread stdin) and during tools/list.
		// Start the cancellation timer inside onNativeStart so slow runner
		// preflight/probe work never expires ctx before the child actually spawns.
		for _, mode := range []string{"hang-init", "hang-init-unread", "hang-list"} {
			t.Run(mode, func(t *testing.T) {
				pins, err := newPinStore(ws, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				delay := 120 * time.Millisecond
				if mode == "hang-list" {
					delay = 250 * time.Millisecond
				}
				var pid atomic.Int64
				s := sandboxFixtureServer(exe, ws, mode, agenttools.SandboxConfig{Runtime: rt}, func(p int) {
					pid.Store(int64(p))
					time.AfterFunc(delay, cancel)
				})
				m, warns, err := Connect(ctx, Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				if err != nil {
					t.Fatalf("%s Connect err: %v", mode, err)
				}
				wantAdmission(t, m, warns, "canceled")
				_ = m.Close()
				assertHostPIDReaped(t, int(pid.Load()))
			})
		}

		// 3. Setup-context expiry survival, LockOSThread caller thread-exit survival,
		// per-call cancel survival, Manager.Close with active in-flight calls, and repeated Close.
		t.Run("setup_lockosthread_percall_cancel_and_inflight_close", func(t *testing.T) {
			pins, err := newPinStore(ws, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var pid atomic.Int64
			s := sandboxFixtureServer(exe, ws, "serve", agenttools.SandboxConfig{Runtime: rt}, func(p int) {
				pid.Store(int64(p))
			})

			type connectRes struct {
				m     *Manager
				warns []error
				err   error
			}
			ch := make(chan connectRes, 1)
			setupCtx, cancelSetup := context.WithCancel(context.Background())
			go func() {
				runtime.LockOSThread() // intentionally never unlocked so OS thread terminates on return
				m, warns, err := Connect(setupCtx, Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				ch <- connectRes{m, warns, err}
			}()
			cr := <-ch
			if cr.err != nil || len(cr.m.Tools()) != 6 {
				t.Fatalf("Connect from locked OS thread = (tools=%d, warns=%v, err=%v)", len(cr.m.Tools()), cr.warns, cr.err)
			}
			m := cr.m
			cancelSetup()
			runtime.GC()
			time.Sleep(100 * time.Millisecond)

			echo := findMCPTool(t, m, "echo")
			res, err := echo.Invoke(context.Background(), json.RawMessage(`{"msg":"survived-setup-and-thread-exit"}`))
			if err != nil || res.IsError || res.Content != "echo:survived-setup-and-thread-exit" {
				_ = m.Close()
				t.Fatalf("echo after setup cancel & thread exit = (%+v, %v)", res, err)
			}

			// Per-call cancel leaves shared server healthy.
			blockTool := findMCPTool(t, m, "block")
			awaitTool := findMCPTool(t, m, "await_blocked")
			callCtx, cancelCall := context.WithCancel(context.Background())
			callDone := make(chan agent.ToolResult, 1)
			go func() {
				r, _ := blockTool.Invoke(callCtx, json.RawMessage(`{}`))
				callDone <- r
			}()
			awaitRes, err := awaitTool.Invoke(context.Background(), json.RawMessage(`{"count":1}`))
			if err != nil || awaitRes.IsError || awaitRes.Content != "blocked:1" {
				cancelCall()
				_ = m.Close()
				t.Fatalf("await_blocked #1 = (%+v, %v)", awaitRes, err)
			}
			cancelCall()
			select {
			case r := <-callDone:
				if !r.IsError {
					_ = m.Close()
					t.Fatalf("canceled block returned non-error: %+v", r)
				}
			case <-time.After(10 * time.Second):
				_ = m.Close()
				t.Fatal("canceled block Invoke hung")
			}

			res2, err := echo.Invoke(context.Background(), json.RawMessage(`{"msg":"survived-call-cancel"}`))
			if err != nil || res2.IsError || res2.Content != "echo:survived-call-cancel" {
				_ = m.Close()
				t.Fatalf("echo after per-call cancel = (%+v, %v)", res2, err)
			}

			// Start an uncanceled in-flight block call, confirm it is actively
			// running on the server, then call Manager.Close() concurrently and
			// repeatedly!
			inflightDone := make(chan agent.ToolResult, 1)
			go func() {
				r, _ := blockTool.Invoke(context.Background(), json.RawMessage(`{}`))
				inflightDone <- r
			}()
			awaitRes2, err := awaitTool.Invoke(context.Background(), json.RawMessage(`{"count":2}`))
			if err != nil || awaitRes2.IsError || awaitRes2.Content != "blocked:2" {
				_ = m.Close()
				t.Fatalf("await_blocked #2 = (%+v, %v)", awaitRes2, err)
			}

			var closeWG sync.WaitGroup
			closeErrs := make([]error, 3)
			for i := range closeErrs {
				closeWG.Add(1)
				go func(idx int) {
					defer closeWG.Done()
					closeErrs[idx] = m.Close()
				}(i)
			}
			closeFinished := make(chan struct{})
			go func() {
				closeWG.Wait()
				close(closeFinished)
			}()
			select {
			case <-closeFinished:
			case <-time.After(10 * time.Second):
				t.Fatal("Manager.Close() hung while tools/call was actively in flight")
			}
			for i, cerr := range closeErrs {
				if cerr != nil {
					t.Fatalf("concurrent Manager.Close #%d = %v, want nil", i+1, cerr)
				}
			}
			select {
			case r := <-inflightDone:
				if !r.IsError {
					t.Fatalf("in-flight block after Manager.Close returned success: %+v", r)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight Invoke did not unblock after Manager.Close")
			}
			if err := m.Close(); err != nil {
				t.Fatalf("sequential repeated Manager.Close: %v", err)
			}
			assertHostPIDReaped(t, int(pid.Load()))
		})

		// 4. Manager.Close() under blocked stdin pipe writes (server stops reading stdin after tools/list).
		t.Run("manager_close_under_blocked_stdin_pipe_io", func(t *testing.T) {
			pins, err := newPinStore(ws, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var pid atomic.Int64
			s := sandboxFixtureServer(exe, ws, "hang-after-list-unread", agenttools.SandboxConfig{Runtime: rt}, func(p int) {
				pid.Store(int64(p))
			})
			m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
			if err != nil || len(m.Tools()) != 1 {
				t.Fatalf("Connect hang-after-list-unread = (tools=%d, warns=%v, err=%v)", len(m.Tools()), warns, err)
			}
			sink := findMCPTool(t, m, "sink")
			bigArg, _ := json.Marshal(map[string]string{"payload": strings.Repeat("W", 256*1024)})
			var callWG sync.WaitGroup
			for range 8 {
				callWG.Add(1)
				go func() {
					defer callWG.Done()
					_, _ = sink.Invoke(context.Background(), bigArg)
				}()
			}
			// Allow writers to saturate the kernel stdin pipe buffer.
			time.Sleep(100 * time.Millisecond)

			closeDone := make(chan error, 1)
			go func() { closeDone <- m.Close() }()
			select {
			case cerr := <-closeDone:
				if cerr != nil {
					t.Fatalf("Close under blocked stdin I/O: %v", cerr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Manager.Close() hung under blocked stdin pipe I/O")
			}

			callsFinished := make(chan struct{})
			go func() {
				callWG.Wait()
				close(callsFinished)
			}()
			select {
			case <-callsFinished:
			case <-time.After(5 * time.Second):
				t.Fatal("blocked Invoke writers did not unblock after Manager.Close()")
			}
			assertHostPIDReaped(t, int(pid.Load()))
		})

		// 5. Unresponsive shutdown with verified live descendant holding stdout/stderr pipes open.
		t.Run("unresponsive_server_with_live_descendant_holding_pipes", func(t *testing.T) {
			pins, err := newPinStore(ws, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var pid atomic.Int64
			s := sandboxFixtureServer(exe, ws, "ignore-eof", agenttools.SandboxConfig{Runtime: rt}, func(p int) {
				pid.Store(int64(p))
			})
			m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
			if err != nil || len(m.Tools()) != 6 {
				t.Fatalf("Connect ignore-eof = (tools=%d, warns=%v, err=%v)", len(m.Tools()), warns, err)
			}
			envRes, err := findMCPTool(t, m, "probe_env").Invoke(context.Background(), json.RawMessage(`{}`))
			if err != nil || envRes.IsError {
				_ = m.Close()
				t.Fatalf("ignore-eof probe_env = (%+v, %v)", envRes, err)
			}
			var info struct {
				PID           int    `json:"pid"`
				DescendantPID int    `json:"descendant_pid"`
				TMPDIR        string `json:"tmpdir"`
			}
			if err := json.Unmarshal([]byte(envRes.Content), &info); err != nil {
				_ = m.Close()
				t.Fatal(err)
			}
			if info.DescendantPID <= 0 {
				_ = m.Close()
				t.Fatalf("expected positive descendant_pid, got %d", info.DescendantPID)
			}
			if runtime.GOOS == "darwin" {
				// On macOS Seatbelt child PIDs are host PIDs; verify descendant is genuinely alive before Close.
				if err := syscall.Kill(info.DescendantPID, 0); err != nil {
					_ = m.Close()
					t.Fatalf("descendant pid %d not alive before Close: %v", info.DescendantPID, err)
				}
			}

			closeDone := make(chan error, 1)
			go func() { closeDone <- m.Close() }()
			select {
			case cerr := <-closeDone:
				if cerr != nil {
					t.Fatalf("ignore-eof Close: %v", cerr)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("ignore-eof Close hung on unresponsive server + descendant holding pipes")
			}

			assertHostPIDReaped(t, int(pid.Load()))
			if runtime.GOOS == "darwin" {
				assertHostPIDReaped(t, info.DescendantPID)
				if _, err := os.Stat(info.TMPDIR); !os.IsNotExist(err) {
					t.Fatalf("Seatbelt temp %s leaked after forced kill", info.TMPDIR)
				}
			}
		})

		if runtime.GOOS == "darwin" {
			// Verify macOS Seatbelt graceful process-group SIGTERM exit before SIGKILL escalation.
			t.Run("darwin_seatbelt_sigterm_graceful_before_sigkill", func(t *testing.T) {
				pins, err := newPinStore(ws, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var pid atomic.Int64
				s := StdioServer("sb", []string{exe, "trap-sigterm"}).
					WithDir(ws).
					WithSandbox(agenttools.SandboxConfig{Runtime: rt})
				s.terminateDuration = 300 * time.Millisecond
				s.onNativeStart = func(p int) { pid.Store(int64(p)) }

				m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				if err != nil || len(m.Tools()) != 6 {
					t.Fatalf("Connect trap-sigterm = (tools=%d, warns=%v, err=%v)", len(m.Tools()), warns, err)
				}
				envRes, err := findMCPTool(t, m, "probe_env").Invoke(context.Background(), json.RawMessage(`{}`))
				if err != nil || envRes.IsError {
					_ = m.Close()
					t.Fatalf("trap-sigterm probe_env = (%+v, %v)", envRes, err)
				}
				var info struct {
					TMPDIR string `json:"tmpdir"`
				}
				_ = json.Unmarshal([]byte(envRes.Content), &info)

				if err := m.Close(); err != nil {
					t.Fatalf("trap-sigterm Close: %v", err)
				}
				assertHostPIDReaped(t, int(pid.Load()))
				if _, err := os.Stat(info.TMPDIR); !os.IsNotExist(err) {
					t.Fatalf("Seatbelt temp %s leaked after SIGTERM shutdown", info.TMPDIR)
				}
			})
		}

		assertNoNewSeatbeltTempDirs(t, tempBefore)
		if fdsAfter := len(listSelfOpenFDs(t)); fdsAfter > fdsBefore+2 {
			t.Fatalf("FD leak detected across lifecycle suite: before=%d after=%d", fdsBefore, fdsAfter)
		}
	})

	t.Run("sandboxed_dir_outside_workspace_and_non_regular_target_refused_before_launch", func(t *testing.T) {
		pins, err := newPinStore(ws, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		escapeLink := filepath.Join(ws, "escape-dir-link")
		if err := os.Symlink(outsideDir, escapeLink); err != nil {
			t.Fatal(err)
		}

		for name, badSrv := range map[string]Server{
			"outside_dir": StdioServer("sb", []string{exe, "serve"}).
				WithDir(outsideDir).
				WithSandbox(agenttools.SandboxConfig{Runtime: rt}),
			"symlink_outside_dir": StdioServer("sb", []string{exe, "serve"}).
				WithDir(escapeLink).
				WithSandbox(agenttools.SandboxConfig{Runtime: rt}),
			"directory_as_executable": StdioServer("sb", []string{ws, "serve"}).
				WithDir(ws).
				WithSandbox(agenttools.SandboxConfig{Runtime: rt}),
		} {
			t.Run(name, func(t *testing.T) {
				var started atomic.Bool
				s := badSrv
				s.onNativeStart = func(int) { started.Store(true) }
				m, warns, err := Connect(context.Background(), Implementation{Name: "test", Version: "1"}, []Server{s}, ConnectOptions{Pins: pins})
				if err != nil {
					t.Fatalf("Connect(%s) err = %v", name, err)
				}
				_ = m.Close()
				wantAdmission(t, m, warns, "launch_invalid")
				if started.Load() {
					t.Fatalf("%s spawned a child despite launch_invalid refusal", name)
				}
			})
		}
	})
}
