//go:build darwin || linux

package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func nativeStdioRuntime(t *testing.T) SandboxRuntime {
	t.Helper()
	switch runtime.GOOS {
	case "darwin":
		return SandboxRuntimeSeatbelt
	case "linux":
		return SandboxRuntimeBwrap
	default:
		t.Skipf("no native sandbox on %s", runtime.GOOS)
		return ""
	}
}

func requireNativeStdioSandbox(t *testing.T, ws string) SandboxRuntime {
	t.Helper()
	rt := nativeStdioRuntime(t)
	if err := ValidateSandbox(SandboxConfig{Runtime: rt}, ws); err != nil {
		if (rt == SandboxRuntimeSeatbelt && os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1") ||
			(rt == SandboxRuntimeBwrap && os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1") {
			t.Fatalf("native sandbox %s required but unavailable: %v", rt, err)
		}
		t.Skipf("native sandbox %s unavailable on this host: %v", rt, err)
	}
	return rt
}

func buildStdioFixture(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "stdio-fixture")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "./testdata/stdio_fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build stdio fixture: %v\n%s", err, out)
	}
	return bin
}

func canonicalTempWorkspace(t *testing.T) string {
	t.Helper()
	canon, err := CanonicalWorkspaceRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return canon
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
		t.Fatalf("read %s: %v", dir, err)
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

func assertPIDReaped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still alive/unreaped (kill 0 = %v)", pid, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func assertChildOpenFDAllowlist(t *testing.T, envResp map[string]any) {
	t.Helper()
	rawFDs, _ := envResp["open_fds"].([]any)
	details, _ := envResp["fd_details"].(map[string]any)
	var inherited []int
	for _, v := range rawFDs {
		fd := int(v.(float64))
		info, _ := details[strconv.Itoa(fd)].(string)
		if fd <= 2 {
			inherited = append(inherited, fd)
			continue
		}
		// On Linux, the Go runtime inside the fixture itself opens internal
		// O_CLOEXEC epoll/eventfd descriptors after execve. Every other fd
		// above 2 — including bwrap's --args fd 3 or any inherited descriptor
		// (cloexec=false) — is strictly forbidden.
		if runtime.GOOS == "linux" &&
			(info == "cloexec=true target=anon_inode:[eventpoll]" || info == "cloexec=true target=anon_inode:[eventfd]") {
			continue
		}
		t.Fatalf("unexpected child open fd %d (%s); full details=%v", fd, info, details)
	}
	if !slices.Equal(inherited, []int{0, 1, 2}) {
		t.Fatalf("child stdio fds = %v (details=%v), want [0 1 2]", inherited, details)
	}
}
func stdioRoundTrip(t *testing.T, proc *StdioProcess, sc *bufio.Scanner, req map[string]any) map[string]any {
	t.Helper()
	payload, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc.Stdin().Write(append(payload, '\n')); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	if !sc.Scan() {
		t.Fatalf("stdout scan failed: err=%v stderr=%q", sc.Err(), string(proc.Stderr()))
	}
	var resp map[string]any
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", sc.Text(), err)
	}
	return resp
}

func TestStdioLauncherBehavioral(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	rt := requireNativeStdioSandbox(t, ws)
	exe := buildStdioFixture(t)
	exeInfo, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}

	// Copy fixture inside workspace to verify workspace-resident binary under
	// read-only workspace mounts (especially bwrap --ro-bind).
	wsExe := filepath.Join(ws, "ws-stdio-fixture")
	rawBin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wsExe, rawBin, 0o755); err != nil {
		t.Fatal(err)
	}
	wsExeInfo, err := os.Stat(wsExe)
	if err != nil {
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
	if err := os.WriteFile(outsideSecret, []byte("host-secret"), 0o600); err != nil {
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

	t.Setenv("GO_LLM_AMBIENT_SECRET_CANARY", "ambient-must-never-leak")

	t.Run("read_only_workspace_fs_net_env_fds_and_cleanup", func(t *testing.T) {
		fdsBefore := len(listSelfOpenFDs(t))
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		if launcher.WorkspaceRoot() != ws {
			t.Fatalf("WorkspaceRoot() = %q, want %q", launcher.WorkspaceRoot(), ws)
		}
		if !SandboxPolicyEqual(launcher.Config(), SandboxConfig{Runtime: rt}) {
			t.Fatalf("Config() = %+v, want runtime %s", launcher.Config(), rt)
		}

		const explicitSecret = "explicit-stdio-secret-value-999"
		bigVal := strings.Repeat("Z", 96*1024) // > 64 KiB pipe buffer to exercise streaming --args FD on Linux
		proc, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "serve"},
			Dir:         ws,
			Env:         []string{"PATH=.:/usr/bin::relative:/bin", "EXPLICIT_SECRET=" + explicitSecret, "LARGE_ENV=" + bigVal, "EMPTY_VAL=", "FLAG_VAL=--bind"},
			ExeIdentity: exeInfo,
			StderrLimit: 4096,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		sc := bufio.NewScanner(proc.Stdout())
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

		// 1. Env, PATH filtering, ambient canary absence, TMPDIR, open-FD allowlist.
		envResp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "env"})
		envMap, _ := envResp["env"].(map[string]any)
		if _, leaked := envMap["GO_LLM_AMBIENT_SECRET_CANARY"]; leaked {
			t.Fatal("ambient credential canary leaked into sandboxed stdio process")
		}
		if got, _ := envMap["EXPLICIT_SECRET"].(string); got != explicitSecret {
			t.Fatalf("EXPLICIT_SECRET = %q, want %q", got, explicitSecret)
		}
		if got, _ := envMap["LARGE_ENV"].(string); len(got) != len(bigVal) {
			t.Fatalf("LARGE_ENV len = %d, want %d", len(got), len(bigVal))
		}
		if got, ok := envMap["EMPTY_VAL"]; !ok || got != "" {
			t.Fatalf("EMPTY_VAL = (%v, %t), want (\"\", true)", got, ok)
		}
		if got, _ := envMap["FLAG_VAL"].(string); got != "--bind" {
			t.Fatalf("FLAG_VAL = %q, want --bind", got)
		}
		if got, _ := envMap["PATH"].(string); got != "/usr/bin:/bin" {
			t.Fatalf("PATH = %q, want /usr/bin:/bin", got)
		}
		tmpdir, _ := envResp["tmpdir"].(string)
		if runtime.GOOS == "darwin" {
			if !strings.HasPrefix(tmpdir, "/private/tmp/go-llm-seatbelt-") {
				t.Fatalf("darwin TMPDIR = %q, want /private/tmp/go-llm-seatbelt-*", tmpdir)
			}
		} else {
			if tmpdir != "/tmp" {
				t.Fatalf("linux TMPDIR = %q, want /tmp", tmpdir)
			}
		}

		// Assert strict child open-FD allowlist: only {0, 1, 2} inherited
		// (no leaked host FDs and no leaked bwrap --args fd 3).
		assertChildOpenFDAllowlist(t, envResp)

		// On Linux, verify /proc/<pid>/cmdline is readable while live, uses
		// --args, and never exposes --setenv or env secret values.
		if runtime.GOOS == "linux" {
			cmdline, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(proc.PID()), "cmdline"))
			if err != nil {
				t.Fatalf("read /proc/%d/cmdline: %v", proc.PID(), err)
			}
			if len(cmdline) == 0 {
				t.Fatalf("empty /proc/%d/cmdline for live bwrap process", proc.PID())
			}
			cmdStr := string(cmdline)
			if !strings.Contains(cmdStr, "--args\x003\x00") {
				t.Fatalf("bwrap /proc/%d/cmdline missing --args 3: %q", proc.PID(), cmdStr)
			}
			if strings.Contains(cmdStr, "--setenv") || strings.Contains(cmdStr, explicitSecret) || strings.Contains(cmdStr, bigVal) {
				t.Fatalf("bwrap /proc/%d/cmdline exposed env arguments or secret value", proc.PID())
			}
		}

		// 2. Filesystem confinement: workspace RO, private temp RW, outside denied.
		fsResp := stdioRoundTrip(t, proc, sc, map[string]any{
			"op":              "fs",
			"workspace_read":  wsFile,
			"workspace_write": filepath.Join(ws, "ro-denied.txt"),
			"git_hook_write":  filepath.Join(gitHooks, "pre-commit"),
			"outside_read":    outsideSecret,
			"outside_write":   filepath.Join(outsideDir, "escaped.txt"),
		})
		if fsResp["workspace_read"] != "ok:workspace-ok" {
			t.Fatalf("workspace_read = %v, want ok:workspace-ok", fsResp["workspace_read"])
		}
		if fsResp["tmp_write"] != "ok" {
			t.Fatalf("tmp_write = %v, want ok", fsResp["tmp_write"])
		}
		for _, denied := range []string{"workspace_write", "git_hook_write", "outside_read", "outside_write"} {
			got, _ := fsResp[denied].(string)
			if !strings.HasPrefix(got, "err:") {
				t.Fatalf("read-only sandbox allowed %s: %q", denied, got)
			}
		}

		// 3. Network denied by default.
		netResp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "net", "addr": ln.Addr().String()})
		if got, _ := netResp["net"].(string); !strings.HasPrefix(got, "err:") {
			t.Fatalf("AllowNetwork=false allowed TCP connect: %q", got)
		}

		// 4. Graceful stdin EOF shutdown, idempotent Wait, host PID reaped, temp cleaned.
		pid := proc.PID()
		if err := proc.Stdin().Close(); err != nil {
			t.Fatalf("close stdin: %v", err)
		}
		if err := proc.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		if err := proc.Wait(); err != nil {
			t.Fatalf("second Wait: %v", err)
		}
		if err := proc.Stdout().Close(); err != nil {
			t.Fatalf("close stdout: %v", err)
		}
		assertPIDReaped(t, pid)
		if runtime.GOOS == "darwin" {
			if _, err := os.Stat(tmpdir); !os.IsNotExist(err) {
				t.Fatalf("Seatbelt temp %s leaked after Wait (stat err=%v)", tmpdir, err)
			}
		}
		if fdsAfter := len(listSelfOpenFDs(t)); fdsAfter > fdsBefore {
			t.Fatalf("parent open FDs leaked: before=%d after=%d", fdsBefore, fdsAfter)
		}
	})

	t.Run("workspace_resident_binary_under_ro_workspace", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		proc, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        wsExe,
			Argv:        []string{wsExe, "serve"},
			Dir:         ws,
			ExeIdentity: wsExeInfo,
		})
		if err != nil {
			t.Fatalf("Start workspace binary: %v", err)
		}
		sc := bufio.NewScanner(proc.Stdout())
		resp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "echo", "msg": "ws-bin-ok"})
		if resp["echo"] != "ws-bin-ok" {
			t.Fatalf("echo = %v, want ws-bin-ok", resp["echo"])
		}
		_ = proc.Stdin().Close()
		if err := proc.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		_ = proc.Stdout().Close()
		assertPIDReaped(t, proc.PID())
	})

	t.Run("allow_network_opt_in", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt, AllowNetwork: true}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		proc, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "serve"},
			Dir:         ws,
			ExeIdentity: exeInfo,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		sc := bufio.NewScanner(proc.Stdout())
		netResp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "net", "addr": ln.Addr().String()})
		if netResp["net"] != "ok" {
			t.Fatalf("AllowNetwork=true net = %v, want ok", netResp["net"])
		}
		_ = proc.Stdin().Close()
		if err := proc.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		_ = proc.Stdout().Close()
	})

	t.Run("bounded_stderr_capture_and_discard_never_deadlock", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		for _, tc := range []struct {
			name      string
			limit     int
			wantLen   int
			wantTrunc bool
		}{
			{"discard_zero_limit", 0, 0, false},
			{"bounded_4096_captures_prefix_and_truncates", 4096, 4096, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				proc, err := launcher.Start(context.Background(), StdioProcessSpec{
					Path:        exe,
					Argv:        []string{exe, "spam-stderr"},
					Dir:         ws,
					ExeIdentity: exeInfo,
					StderrLimit: tc.limit,
				})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				sc := bufio.NewScanner(proc.Stdout())
				resp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "echo", "msg": "after-spam", "spam_stderr": 128 * 1024})
				if resp["echo"] != "after-spam" {
					t.Fatalf("echo = %v, want after-spam", resp["echo"])
				}
				_ = proc.Stdin().Close()
				if err := proc.Wait(); err != nil {
					t.Fatalf("Wait: %v", err)
				}
				_ = proc.Stdout().Close()
				if len(proc.Stderr()) != tc.wantLen {
					t.Fatalf("len(Stderr) = %d, want %d", len(proc.Stderr()), tc.wantLen)
				}
				if proc.StderrTruncated() != tc.wantTrunc {
					t.Fatalf("StderrTruncated = %v, want %v", proc.StderrTruncated(), tc.wantTrunc)
				}
			})
		}
	})

	t.Run("env_conflicts_and_loader_control_rejected_before_launch", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{
			Runtime: rt,
			Env:     []SandboxEnv{{Name: "GOPROXY", Value: "off"}},
			TempEnv: []string{"GOCACHE"},
		}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		const canary = "SECRET_SHOULD_NOT_ECHO"
		for _, envEntry := range []string{
			"TMPDIR=" + canary,
			"GOCACHE=" + canary,
			"GOPROXY=" + canary,
			"LD_PRELOAD=" + canary,
			"DYLD_INSERT_LIBRARIES=" + canary,
		} {
			_, err := launcher.Start(context.Background(), StdioProcessSpec{
				Path:        exe,
				Argv:        []string{exe, "serve"},
				Dir:         ws,
				Env:         []string{envEntry},
				ExeIdentity: exeInfo,
			})
			if err == nil {
				t.Fatalf("expected error for env %q", envEntry)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		}
	})

	if runtime.GOOS == "linux" {
		t.Run("linux_bwrap_prlimit_memory_cap_and_fds", func(t *testing.T) {
			launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt, MemoryCapMB: 1024}, ws)
			if err != nil {
				t.Fatalf("NewStdioProcessLauncher prlimit: %v", err)
			}
			proc, err := launcher.Start(context.Background(), StdioProcessSpec{
				Path:        exe,
				Argv:        []string{exe, "serve"},
				Dir:         ws,
				ExeIdentity: exeInfo,
			})
			if err != nil {
				t.Fatalf("Start prlimit: %v", err)
			}
			sc := bufio.NewScanner(proc.Stdout())
			envResp := stdioRoundTrip(t, proc, sc, map[string]any{"op": "env"})
			assertChildOpenFDAllowlist(t, envResp)
			_ = proc.Stdin().Close()
			if err := proc.Wait(); err != nil {
				t.Fatalf("Wait prlimit: %v", err)
			}
			_ = proc.Stdout().Close()
			assertPIDReaped(t, proc.PID())
		})
	}

	t.Run("lock_os_thread_caller_and_setup_ctx_cancel_survival", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		type startRes struct {
			proc *StdioProcess
			err  error
		}
		ch := make(chan startRes, 1)
		setupCtx, cancelSetup := context.WithCancel(context.Background())
		go func() {
			runtime.LockOSThread() // intentionally never unlocked so OS thread terminates on return
			p, err := launcher.Start(setupCtx, StdioProcessSpec{
				Path:        exe,
				Argv:        []string{exe, "serve"},
				Dir:         ws,
				ExeIdentity: exeInfo,
			})
			ch <- startRes{p, err}
		}()
		res := <-ch
		if res.err != nil {
			t.Fatalf("Start from locked OS thread: %v", res.err)
		}
		cancelSetup()
		runtime.GC()
		time.Sleep(150 * time.Millisecond)

		sc := bufio.NewScanner(res.proc.Stdout())
		echoResp := stdioRoundTrip(t, res.proc, sc, map[string]any{"op": "echo", "msg": "survived-thread-exit"})
		if echoResp["echo"] != "survived-thread-exit" {
			t.Fatalf("echo after LockOSThread exit = %v, want survived-thread-exit", echoResp["echo"])
		}
		_ = res.proc.Stdin().Close()
		if err := res.proc.Wait(); err != nil {
			t.Fatalf("Wait: %v", err)
		}
		_ = res.proc.Stdout().Close()
		assertPIDReaped(t, res.proc.PID())
	})

	t.Run("unresponsive_descendant_holding_pipes_forced_teardown_and_zero_leaks", func(t *testing.T) {
		fdsBefore := len(listSelfOpenFDs(t))
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		proc, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "ignore-eof-and-sigterm"},
			Dir:         ws,
			ExeIdentity: exeInfo,
			StderrLimit: 4096,
		})
		if err != nil {
			t.Fatalf("Start ignore-eof-and-sigterm: %v", err)
		}
		sc := bufio.NewScanner(proc.Stdout())
		if !sc.Scan() {
			t.Fatalf("expected READY line, err=%v stderr=%q", sc.Err(), string(proc.Stderr()))
		}
		// Format: READY:<child-pid>:<descendant-pid>:<tmpdir>
		parts := strings.SplitN(sc.Text(), ":", 4)
		if len(parts) != 4 || parts[0] != "READY" {
			t.Fatalf("unexpected READY line: %q", sc.Text())
		}
		descPID, _ := strconv.Atoi(parts[2])
		childTmp := parts[3]

		// Close stdin, attempt Terminate, then force Kill and Wait (bounded).
		_ = proc.Stdin().Close()
		if err := proc.Terminate(); err != nil {
			t.Fatalf("Terminate: %v", err)
		}
		if err := proc.Kill(); err != nil {
			t.Fatalf("Kill: %v", err)
		}
		waitDone := make(chan error, 1)
		go func() { waitDone <- proc.Wait() }()
		select {
		case err := <-waitDone:
			var we *StdioWaitError
			if !errors.As(err, &we) || we.ExitErr == nil {
				t.Fatalf("expected *StdioWaitError with ExitErr after kill, got %v", err)
			}
			if nonExit := we.NonExitErr(); nonExit != nil {
				t.Fatalf("unexpected non-exit error on forced teardown: %v", nonExit)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("Wait hung on unresponsive child + descendant holding pipes")
		}
		_ = proc.Stdout().Close()

		assertPIDReaped(t, proc.PID())
		if runtime.GOOS == "darwin" {
			if descPID > 0 {
				assertPIDReaped(t, descPID)
			}
			if _, err := os.Stat(childTmp); !os.IsNotExist(err) {
				t.Fatalf("Seatbelt temp %s leaked after forced kill (err=%v)", childTmp, err)
			}
		}
		if fdsAfter := len(listSelfOpenFDs(t)); fdsAfter > fdsBefore {
			t.Fatalf("parent open FDs leaked: before=%d after=%d", fdsBefore, fdsAfter)
		}
	})

	t.Run("executable_identity_change_and_symlink_dir_refused", func(t *testing.T) {
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		// Copy executable, stat it, then replace with new inode.
		swappedExe := filepath.Join(t.TempDir(), "swapped-bin")
		if err := os.WriteFile(swappedExe, rawBin, 0o755); err != nil {
			t.Fatal(err)
		}
		oldInfo, err := os.Stat(swappedExe)
		if err != nil {
			t.Fatal(err)
		}
		// Create replacement file first so the kernel assigns a distinct inode
		// even on tmpfs, then atomically rename it over swappedExe.
		replacementExe := swappedExe + ".new"
		if err := os.WriteFile(replacementExe, rawBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacementExe, swappedExe); err != nil {
			t.Fatal(err)
		}
		if _, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        swappedExe,
			Argv:        []string{swappedExe, "serve"},
			Dir:         ws,
			ExeIdentity: oldInfo,
		}); err == nil || !strings.Contains(err.Error(), "executable changed") {
			t.Fatalf("Start with replaced exe = %v, want executable changed error", err)
		}

		// Symlinked Dir inside workspace pointing outside must be refused.
		symDir := filepath.Join(ws, "escape-link")
		if err := os.Symlink(outsideDir, symDir); err != nil {
			t.Fatal(err)
		}
		if _, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "serve"},
			Dir:         symDir,
			ExeIdentity: exeInfo,
		}); err == nil {
			t.Fatal("expected symlinked working directory to be refused")
		}
	})

	t.Run("pre_spawn_workspace_swap_refused", func(t *testing.T) {
		parent := canonicalTempWorkspace(t)
		swapWS := filepath.Join(parent, "ws")
		replacement := filepath.Join(parent, "replacement")
		if err := os.Mkdir(swapWS, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(replacement, 0o700); err != nil {
			t.Fatal(err)
		}
		launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, swapWS)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher: %v", err)
		}
		// Swap workspace between NewStdioProcessLauncher and Start.
		movedAway := filepath.Join(parent, "moved")
		if err := os.Rename(swapWS, movedAway); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, swapWS); err != nil {
			t.Fatal(err)
		}
		if _, err := launcher.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "serve"},
			Dir:         swapWS,
			ExeIdentity: exeInfo,
		}); err == nil || !strings.Contains(err.Error(), "moved or replaced") {
			t.Fatalf("Start after workspace swap = %v, want moved or replaced error", err)
		}

		// Also verify mid-Start swap right before spawn via beforeLaunch seam.
		ws2 := filepath.Join(parent, "ws2")
		ws2Alt := filepath.Join(parent, "ws2-alt")
		ws2Moved := filepath.Join(parent, "ws2-moved")
		if err := os.Mkdir(ws2, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(ws2Alt, 0o700); err != nil {
			t.Fatal(err)
		}
		launcher2, err := NewStdioProcessLauncher(SandboxConfig{Runtime: rt}, ws2)
		if err != nil {
			t.Fatalf("NewStdioProcessLauncher ws2: %v", err)
		}
		setLauncherBeforeLaunch(launcher2, func() {
			_ = os.Rename(ws2, ws2Moved)
			_ = os.Rename(ws2Alt, ws2)
		})
		if _, err := launcher2.Start(context.Background(), StdioProcessSpec{
			Path:        exe,
			Argv:        []string{exe, "serve"},
			Dir:         ws2,
			ExeIdentity: exeInfo,
		}); err == nil || !strings.Contains(err.Error(), "moved or replaced") {
			t.Fatalf("Start after mid-launch workspace swap = %v, want moved or replaced error", err)
		}
	})
}

// Keep io import referenced cleanly across platforms.
var _ = io.Discard
