//go:build linux

package tools

// Behavioral acceptance for the bwrap backend (#441): real processes under
// real bubblewrap namespaces. requireBwrapCapability skips with the probe's
// reason on incapable hosts (Docker's default seccomp, restricted userns);
// GO_LLM_REQUIRE_BWRAP=1 turns the skip into a hard failure so the CI gate
// cannot silently pass without exercising confinement.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func requireBwrapCapability(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bwrapProbeTimeout)
	defer cancel()
	err := checkSandboxBinary(bwrapExecPath, "bubblewrap")
	if err == nil {
		err = probeBwrap(ctx, probeBwrapArgv(bwrapExecPath, prlimitExecPath,
			SandboxConfig{Runtime: SandboxRuntimeBwrap}, 0))
	}
	if err != nil {
		if os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_BWRAP=1 but bwrap is unavailable: %v", err)
		}
		t.Skipf("bwrap unavailable on this host: %v", err)
	}
}

// TestBwrapHelperProcess is the argv-selected helper entry point that runs
// INSIDE the sandbox. It is not a test: without the "bwrap-helper" argv
// marker after "--" it skips. The marker is argv-based (not an env sentinel)
// because the bwrap payload environment is restricted to the strict exec
// allowlist. Results carry the HELPER- prefix so assertions never confuse
// them with go-test chatter.
func TestBwrapHelperProcess(t *testing.T) {
	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(args) || args[sep+1] != "bwrap-helper" {
		t.Skip("helper process entry point")
	}
	args = args[sep+2:]
	if len(args) == 0 {
		fmt.Println("HELPER-ERR: no mode")
		os.Exit(2)
	}
	fail := func(err error) {
		fmt.Printf("HELPER-ERR: %v\n", err)
		os.Exit(1)
	}
	switch mode := args[0]; mode {
	case "pid":
		fmt.Printf("HELPER-PID: %d\n", os.Getpid())
	case "listdir":
		entries, err := os.ReadDir(args[1])
		if err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-DIR: %d entries\n", len(entries))
	case "read":
		data, err := os.ReadFile(args[1])
		if err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-OK: %s\n", data)
	case "trywrite":
		// Report the errno, not just failure: a write that fails with ENOENT
		// because the parent never existed in the namespace proves nothing
		// about policy, and a test asserting only "non-zero exit" cannot tell
		// the two apart.
		if err := os.WriteFile(args[1], []byte("escaped"), 0o600); err != nil {
			var errno syscall.Errno
			if errors.As(err, &errno) {
				fmt.Printf("HELPER-ERRNO: %s\n", errno.Error())
			}
			fail(err)
		}
		fmt.Println("HELPER-OK: wrote")
	case "tmprw":
		p := filepath.Join(os.TempDir(), "canary.txt")
		if err := os.WriteFile(p, []byte("temp-canary"), 0o600); err != nil {
			fail(err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-OK: %s\n", data)
		fmt.Printf("HELPER-TMP: %s\n", os.TempDir())
	case "tcp", "unixdial":
		network := "tcp"
		if mode == "unixdial" {
			network = "unix"
		}
		conn, err := net.DialTimeout(network, args[1], 3*time.Second)
		if err != nil {
			fail(err)
		}
		_, _ = conn.Write([]byte("ping"))
		_ = conn.Close()
		fmt.Println("HELPER-OK: connected")
	case "abstract":
		conn, err := net.DialTimeout("unix", "@"+args[1], 3*time.Second)
		if err != nil {
			fail(err)
		}
		_ = conn.Close()
		fmt.Println("HELPER-OK: connected")
	case "udp":
		conn, err := net.Dial("udp", args[1])
		if err != nil {
			fail(err)
		}
		if _, err := conn.Write([]byte(args[2])); err != nil {
			fail(err)
		}
		_ = conn.Close()
		fmt.Println("HELPER-OK: sent")
	case "spawnchild":
		exe, err := os.Executable()
		if err != nil {
			fail(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestBwrapHelperProcess$", "--", "bwrap-helper", "hang", args[1])
		// Detach into its own session: a same-process-group child would die
		// with the host group kill anyway, so only a session-escaped child
		// proves the PID-namespace teardown (a plain group kill cannot reach
		// it — exactly the mutation the timeout test exists to catch).
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-CHILD: %d\n", cmd.Process.Pid)
		// A timer sleep, not select{}: an empty select trips Go's deadlock
		// detector and exits the helper before the timeout can kill it.
		time.Sleep(300 * time.Second)
	case "hang":
		// The unique token in argv makes the whole tree pgrep-addressable;
		// the heartbeat proves liveness stops at teardown, not just renaming.
		hb := "hb-" + args[1]
		for i := 0; i < 3000; i++ {
			f, err := os.OpenFile(hb, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = f.WriteString("beat\n")
				_ = f.Close()
			}
			time.Sleep(100 * time.Millisecond)
		}
	case "exit":
		code, err := strconv.Atoi(args[1])
		if err != nil {
			fail(err)
		}
		os.Exit(code)
	case "envreport":
		env := append([]string(nil), os.Environ()...)
		fmt.Printf("HELPER-ENV: %s\n", strings.Join(env, "|"))
	case "procstatus":
		data, err := os.ReadFile("/proc/self/status")
		if err != nil {
			fail(err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "CapEff:") || strings.HasPrefix(line, "NoNewPrivs:") {
				fmt.Printf("HELPER-STATUS: %s\n", strings.Join(strings.Fields(line), " "))
			}
		}
	case "nsreport":
		for _, ns := range []string{"user", "pid", "ipc", "uts", "net"} {
			target, err := os.Readlink("/proc/self/ns/" + ns)
			if err != nil {
				fail(err)
			}
			fmt.Printf("HELPER-NS: %s %s\n", ns, target)
		}
	default:
		fmt.Printf("HELPER-ERR: unknown mode %q\n", mode)
		os.Exit(2)
	}
	os.Exit(0)
}

// bwrapHelperBinary copies the test binary into the workspace: /tmp inside
// the namespace is a fresh tmpfs, so the go-test build location is invisible
// there and the workspace bind is the reliable carrier.
func bwrapHelperBinary(t *testing.T, ws string) string {
	t.Helper()
	helper := filepath.Join(ws, "bwrap-helper-bin")
	copyBwrapHelper(t, helper, 0o755)
	return helper
}

// copyBwrapHelper copies the test binary (the helper entry point) to dst,
// creating its parent, and then applies mode.
func copyBwrapHelper(t *testing.T, dst string, mode os.FileMode) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, mode); err != nil {
		t.Fatal(err)
	}
}

func bwrapHelperArgv(helper string, mode string, extra ...string) []string {
	argv := []string{helper, "-test.run=^TestBwrapHelperProcess$", "--", "bwrap-helper", mode}
	return append(argv, extra...)
}

const bwrapTestHome = "/home/bwrap-test"

// bwrapToken returns a token unique across the whole package run.
// filepath.Base(t.TempDir()) is Go's per-test counter and is "001" for nearly
// every test, so pgrep-style matchers built from it are not the unique
// matchers they read as.
func bwrapToken(t *testing.T) string {
	t.Helper()
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ' ' {
			return '-'
		}
		return r
	}, t.Name()) + "-" + strconv.Itoa(os.Getpid())
}

// realBwrapRun executes argv under the real bwrap backend rooted at ws. An
// infra error fails the test; a non-zero payload exit is a normal result.
func realBwrapRun(t *testing.T, cfg SandboxConfig, ws string, argv []string) execResult {
	t.Helper()
	backend, err := newExecBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	spec := execSpec{
		Path:          argv[0],
		Argv:          argv,
		Dir:           ws,
		Env:           []string{"PATH=/usr/bin:/bin", "HOME=" + bwrapTestHome},
		WorkspaceRoot: ws,
		ExeIdentity:   execIdentityOf(t, argv[0]),
		Screen:        testScreen(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := backend.Run(ctx, spec)
	if err != nil {
		t.Fatalf("infra failure running %q: %v (stderr: %s)", argv, err, res.Stderr)
	}
	return res
}

func helperOutput(t *testing.T, res execResult) string {
	t.Helper()
	return string(res.Stdout) + "\n" + string(res.Stderr)
}

func TestBwrapDeniesOutboundTCPUDPAndAbstractUnix(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	token := bwrapToken(t)

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpLn.Close() }()
	tcpAccepted := make(chan struct{}, 1)
	go func() {
		if conn, err := tcpLn.Accept(); err == nil {
			tcpAccepted <- struct{}{}
			_ = conn.Close()
		}
	}()

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpConn.Close() }()
	udpGot := make(chan string, 1)
	go func() {
		buf := make([]byte, 256)
		for {
			n, _, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			udpGot <- string(buf[:n])
		}
	}()

	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "tcp", tcpLn.Addr().String())); res.ExitCode == 0 {
		t.Fatalf("TCP dial succeeded inside --unshare-net: %s", helperOutput(t, res))
	}
	// UDP has no handshake: sender-side success or failure are both
	// acceptable — host non-receipt is the denial assertion.
	_ = realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "udp", udpConn.LocalAddr().String(), token))
	select {
	case <-tcpAccepted:
		t.Fatal("host TCP listener observed a connection from the sandbox")
	case got := <-udpGot:
		t.Fatalf("host UDP listener received %q from the sandbox", got)
	case <-time.After(500 * time.Millisecond):
	}

	abstractName := "go-llm-bwrap-" + token
	abstractLn, err := net.Listen("unix", "@"+abstractName)
	if err != nil {
		t.Logf("abstract unix sockets unavailable; skipping abstract assertion: %v", err)
		return
	}
	defer func() { _ = abstractLn.Close() }()
	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "abstract", abstractName)); res.ExitCode == 0 {
		t.Fatalf("abstract unix dial succeeded inside --unshare-net: %s", helperOutput(t, res))
	}
}

func TestBwrapAllowNetworkControl(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true}
	token := bwrapToken(t)

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpLn.Close() }()
	go func() {
		for {
			conn, err := tcpLn.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpConn.Close() }()
	udpGot := make(chan string, 1)
	go func() {
		buf := make([]byte, 256)
		for {
			n, _, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			udpGot <- string(buf[:n])
		}
	}()

	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "tcp", tcpLn.Addr().String())); res.ExitCode != 0 {
		t.Fatalf("AllowNetwork TCP control failed: %s", helperOutput(t, res))
	}
	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "udp", udpConn.LocalAddr().String(), token)); res.ExitCode != 0 {
		t.Fatalf("AllowNetwork UDP control failed: %s", helperOutput(t, res))
	}
	select {
	case got := <-udpGot:
		if got != token {
			t.Fatalf("UDP token = %q, want %q", got, token)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("host UDP listener never received the allowed token")
	}
}

// TestBwrapWorkspacePathSocketIsReachable pins the disclosed limitation: a
// pathname Unix socket inside the shared workspace is a deliberate host
// channel, not covered by the IP-egress guarantee.
func TestBwrapWorkspacePathSocketIsReachable(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	sock := filepath.Join(ws, "chan.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	res := realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws,
		bwrapHelperArgv(helper, "unixdial", sock))
	if res.ExitCode != 0 {
		t.Fatalf("workspace pathname socket unreachable (limitation contract changed): %s", helperOutput(t, res))
	}
}

func TestBwrapWorkspaceWriteAllowedOutsideDenied(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	token := bwrapToken(t)

	inWs := filepath.Join(ws, "out.txt")
	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "trywrite", inWs)); res.ExitCode != 0 {
		t.Fatalf("workspace write denied: %s", helperOutput(t, res))
	}
	data, err := os.ReadFile(inWs)
	if err != nil || string(data) != "escaped" {
		t.Fatalf("workspace write not host-visible: %q err=%v", data, err)
	}

	// Each denial must be a POLICY denial. Asserting only a non-zero exit
	// lets an ENOENT (parent absent in the namespace regardless of policy)
	// masquerade as enforcement -- mutation-proven: a full read-write /home
	// bind left the old assertion green.
	for _, target := range []string{
		"/bwrap-root-canary-" + token,
		"/usr/bin/bwrap-canary-" + token,
	} {
		res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "trywrite", target))
		out := helperOutput(t, res)
		if res.ExitCode == 0 {
			t.Fatalf("outside write to %q succeeded: %s", target, out)
		}
		if !strings.Contains(out, "HELPER-ERRNO: read-only file system") &&
			!strings.Contains(out, "HELPER-ERRNO: permission denied") {
			t.Fatalf("write to %q was not denied by policy (want EROFS/EACCES): %s", target, out)
		}
		if _, err := os.Lstat(target); err == nil {
			t.Fatalf("outside write to %q became host-visible", target)
		}
	}
	// The workspace-resident executable is read-only over the read-write
	// workspace bind: the approved binary cannot rewrite itself.
	res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "trywrite", helper))
	if res.ExitCode == 0 || !strings.Contains(helperOutput(t, res), "HELPER-ERRNO: read-only file system") {
		t.Fatalf("approved executable is self-modifiable: %s", helperOutput(t, res))
	}
}

func TestBwrapHomeDataInvisible(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}

	// A canary under t.TempDir() lives in /tmp, which the namespace replaces
	// with a fresh tmpfs -- it proves tmpfs shadowing, not that $HOME is
	// unmounted. Mutation-proven: adding a read-write /home bind left the old
	// assertion green. Plant the canary in the REAL home as well.
	outside := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(outside, []byte("host-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "read", outside)); res.ExitCode == 0 {
		t.Fatalf("host file outside the workspace readable: %s", helperOutput(t, res))
	}
	if home := canonicalHome(); home != "" && !pathCovers(home, ws) {
		homeCanary := filepath.Join(home, ".go-llm-bwrap-canary-"+bwrapToken(t))
		if err := os.WriteFile(homeCanary, []byte("home-only"), 0o600); err != nil {
			t.Logf("home canary unwritable, skipping that leg: %v", err)
		} else {
			t.Cleanup(func() { _ = os.Remove(homeCanary) })
			if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "read", homeCanary)); res.ExitCode == 0 {
				t.Fatalf("real $HOME file readable inside the namespace: %s", helperOutput(t, res))
			}
			if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "listdir", home)); res.ExitCode == 0 {
				t.Fatalf("real $HOME is listable inside the namespace: %s", helperOutput(t, res))
			}
		}
	}
	inside := filepath.Join(ws, "copied-secret")
	if err := os.WriteFile(inside, []byte("host-only"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "read", inside))
	if res.ExitCode != 0 || !strings.Contains(helperOutput(t, res), "HELPER-OK: host-only") {
		t.Fatalf("workspace copy unreadable: %s", helperOutput(t, res))
	}
}

func TestBwrapPrivateTempAndShm(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	token := bwrapToken(t)

	canaries := []string{filepath.Join("/tmp", "bwrap-host-"+token)}
	if fi, err := os.Stat("/dev/shm"); err == nil && fi.IsDir() {
		canaries = append(canaries, filepath.Join("/dev/shm", "bwrap-host-"+token))
	}
	for _, c := range canaries {
		if err := os.WriteFile(c, []byte("host-canary"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(c) })
	}

	res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "tmprw"))
	out := helperOutput(t, res)
	if res.ExitCode != 0 || !strings.Contains(out, "HELPER-OK: temp-canary") ||
		!strings.Contains(out, "HELPER-TMP: /tmp") {
		t.Fatalf("private temp round-trip failed: %s", out)
	}
	for _, c := range canaries {
		if res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "read", c)); res.ExitCode == 0 {
			t.Fatalf("host canary %q visible inside the namespace: %s", c, helperOutput(t, res))
		}
		data, err := os.ReadFile(c)
		if err != nil || string(data) != "host-canary" {
			t.Fatalf("host canary %q altered: %q err=%v", c, data, err)
		}
	}
	if _, err := os.Stat(filepath.Join("/tmp", "canary.txt")); err == nil {
		t.Fatal("sandbox temp write leaked to the host /tmp")
	}
}

// bwrapQuotaFillPython streams a reusable 1 MiB buffer so the writer stays
// far below the RLIMIT_AS ceiling while exceeding the tmpfs quota.
// bwrapQuotaReportPython reports the exact tmpfs size, so a quota set far
// BELOW the approved cap is caught too. The fill probe alone is one-sided:
// mutation-proven, dividing --size by 512 left it green.
const bwrapQuotaReportPython = `
import os, sys
st = os.statvfs(sys.argv[1])
print("HELPER-FSSIZE:", st.f_blocks * st.f_frsize)
`

const bwrapQuotaFillPython = `
import errno, sys
buf = b"x" * 1048576
written = 0
try:
    with open(sys.argv[1], "wb") as f:
        for _ in range(int(sys.argv[2])):
            f.write(buf)
            written += 1
except OSError as err:
    if err.errno != errno.ENOSPC:
        raise
    print("HELPER-ENOSPC:", written)
    raise SystemExit(0)
print("HELPER-OVER:", written)
raise SystemExit(1)
`

// requireBwrapTool skips, or fails under GO_LLM_REQUIRE_BWRAP=1, when the
// payload tool at path (on the payload's PATH) is not an executable.
func requireBwrapTool(t *testing.T, path string) {
	t.Helper()
	// os.Stat (symlink-following): the tool is a payload vehicle, not a TCB
	// binary, and is conventionally a versioned symlink.
	fi, err := os.Stat(path)
	if err == nil && !isExecutableFile(fi) {
		err = errNotExecutable
	}
	if err != nil {
		if os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_BWRAP=1 but %s is unavailable: %v", path, err)
		}
		t.Skipf("%s unavailable: %v", path, err)
	}
}

func TestBwrapTmpfsQuotasRejectExcess(t *testing.T) {
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/python3")
	ws := wsTempDir(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap, MemoryCapMB: 512}
	nonQuota := realBwrapRun(t, cfg, ws, []string{
		"/usr/bin/python3", "-c", bwrapQuotaFillPython, "/go-llm-missing/fill.bin", "1",
	})
	nonQuotaOut := helperOutput(t, nonQuota)
	if nonQuota.ExitCode == 0 || strings.Contains(nonQuotaOut, "HELPER-ENOSPC:") {
		t.Fatalf("non-ENOSPC write failure was accepted as quota enforcement: exit=%d %s",
			nonQuota.ExitCode, nonQuotaOut)
	}
	for _, dest := range []string{"/tmp", "/dev/shm"} {
		res := realBwrapRun(t, cfg, ws, []string{"/usr/bin/python3", "-c", bwrapQuotaReportPython, dest})
		out := helperOutput(t, res)
		if res.ExitCode != 0 || !strings.Contains(out, "HELPER-FSSIZE: 536870912") {
			t.Fatalf("%s quota is not exactly the approved 512MiB: exit=%d %s", dest, res.ExitCode, out)
		}
	}
	for _, dest := range []string{"/tmp/fill.bin", "/dev/shm/fill.bin"} {
		res := realBwrapRun(t, cfg, ws, []string{
			"/usr/bin/python3", "-c", bwrapQuotaFillPython, dest, "513",
		})
		out := helperOutput(t, res)
		if res.ExitCode != 0 || !strings.Contains(out, "HELPER-ENOSPC:") {
			t.Fatalf("quota on %s not enforced: exit=%d %s", dest, res.ExitCode, out)
		}
	}
	// /dev is its own tmpfs and --size attaches to the following --tmpfs, so
	// without the read-only remount it is an unbounded host-RAM sink that
	// neither RLIMIT_AS nor either quota bounds.
	helper := bwrapHelperBinary(t, ws)
	res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "trywrite", "/dev/bwrap-fill"))
	if res.ExitCode == 0 {
		t.Fatalf("/dev is writable: unbounded memory sink under an approved cap: %s", helperOutput(t, res))
	}
}

const bwrapLimitReportPython = `
import resource
soft, hard = resource.getrlimit(resource.RLIMIT_AS)
print("HELPER-RLIMIT:", soft, hard)
`

const bwrapAllocPython = `
import sys
n = int(sys.argv[1])
b = bytearray(n)
for i in range(0, n, 4096):
    b[i] = 1
print("HELPER-ALLOC-OK:", n)
`

func TestBwrapMemoryCeilingDeniesAllocation(t *testing.T) {
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/python3")
	ws := wsTempDir(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap, MemoryCapMB: 512}

	res := realBwrapRun(t, cfg, ws, []string{"/usr/bin/python3", "-c", bwrapLimitReportPython})
	if res.ExitCode != 0 || !strings.Contains(helperOutput(t, res), "HELPER-RLIMIT: 536870912 536870912") {
		t.Fatalf("RLIMIT_AS not applied exactly: exit=%d %s", res.ExitCode, helperOutput(t, res))
	}

	small := realBwrapRun(t, cfg, ws, []string{"/usr/bin/python3", "-c", bwrapAllocPython, "33554432"})
	if small.ExitCode != 0 {
		t.Fatalf("32 MiB control allocation failed under the cap: %s", helperOutput(t, small))
	}
	big := realBwrapRun(t, cfg, ws, []string{"/usr/bin/python3", "-c", bwrapAllocPython, "1073741824"})
	if big.ExitCode == 0 {
		t.Fatalf("1 GiB allocation succeeded under a 512 MiB address-space ceiling: %s", helperOutput(t, big))
	}
}

func TestBwrapTimeoutKillsTree(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	token := "bwrap-tree-" + bwrapToken(t)

	backend, err := newExecBackend(SandboxConfig{Runtime: SandboxRuntimeBwrap})
	if err != nil {
		t.Fatal(err)
	}
	spec := execSpec{
		Path:          helper,
		Argv:          bwrapHelperArgv(helper, "spawnchild", token),
		Dir:           ws,
		Env:           []string{"PATH=/usr/bin:/bin", "HOME=" + bwrapTestHome},
		WorkspaceRoot: ws,
		ExeIdentity:   execIdentityOf(t, helper),
		Screen:        testScreen(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	start := time.Now()
	res, runErr := backend.Run(ctx, spec)
	elapsed := time.Since(start)
	if runErr == nil || !res.TimedOut {
		t.Fatalf("runaway not killed by timeout: err=%v timedOut=%v", runErr, res.TimedOut)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("kill took %s", elapsed)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		out, _ := exec.Command("pgrep", "-f", token).Output()
		if strings.TrimSpace(string(out)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("descendants still alive after teardown: pids %s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	hb := filepath.Join(ws, "hb-"+token)
	sizeAt := func() int64 {
		fi, err := os.Stat(hb)
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	before := sizeAt()
	time.Sleep(1 * time.Second)
	if after := sizeAt(); after != before {
		t.Fatalf("heartbeat still advancing after teardown: %d -> %d", before, after)
	}
}

func TestBwrapBackgroundLifetime(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	token := "bwrap-bg-" + bwrapToken(t)

	mgr, err := NewSandboxedBackgroundManager(SandboxConfig{Runtime: SandboxRuntimeBwrap})
	if err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + bwrapTestHome}

	var stdout, stderr strings.Builder
	proc, err := mgr.backend.Start(execSpec{
		Path: helper, Argv: bwrapHelperArgv(helper, "pid"),
		Dir: ws, Env: env, WorkspaceRoot: ws, ExeIdentity: execIdentityOf(t, helper),
	}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	code, managerKilled, err := proc.Wait()
	if err != nil || code != 0 || managerKilled {
		t.Fatalf("background pid helper: code=%d mk=%v err=%v stderr=%s", code, managerKilled, err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "HELPER-PID:") {
		t.Fatalf("background stdout not captured: %q", stdout.String())
	}

	hangProc, err := mgr.backend.Start(execSpec{
		Path: helper, Argv: bwrapHelperArgv(helper, "hang", token),
		Dir: ws, Env: env, WorkspaceRoot: ws, ExeIdentity: execIdentityOf(t, helper),
	}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// Give the tree a moment to exist, then kill the group.
	time.Sleep(500 * time.Millisecond)
	if err := hangProc.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hangProc.Wait(); err != nil {
		t.Logf("wait after kill: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, _ := exec.Command("pgrep", "-f", token).Output()
		if strings.TrimSpace(string(out)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background tree residue after Kill: pids %s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestBwrapExitCodeFidelity(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)

	res := realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws,
		bwrapHelperArgv(helper, "exit", "42"))
	if res.ExitCode != 42 {
		t.Fatalf("direct chain exit = %d, want 42: %s", res.ExitCode, helperOutput(t, res))
	}

	requireBwrapTool(t, "/usr/bin/python3")
	res = realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap, MemoryCapMB: 512}, ws,
		[]string{"/usr/bin/python3", "-c", "raise SystemExit(42)"})
	if res.ExitCode != 42 {
		t.Fatalf("prlimit chain exit = %d, want 42: %s", res.ExitCode, helperOutput(t, res))
	}
}

// TestBwrapDeniedEtcStaysDenied pins the reviewed-literal boundary: an
// accidental widening of the /etc surface turns this red.
func TestBwrapDeniedEtcStaysDenied(t *testing.T) {
	requireBwrapCapability(t)
	if _, err := os.Stat("/etc/passwd"); err != nil {
		t.Skipf("host has no /etc/passwd: %v", err)
	}
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	res := realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws,
		bwrapHelperArgv(helper, "read", "/etc/passwd"))
	if res.ExitCode == 0 {
		t.Fatalf("/etc/passwd readable inside the namespace: %s", helperOutput(t, res))
	}
}

func TestBwrapProcessInvariants(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}

	res := realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "procstatus"))
	out := helperOutput(t, res)
	if res.ExitCode != 0 ||
		!strings.Contains(out, "HELPER-STATUS: CapEff: 0000000000000000") ||
		!strings.Contains(out, "HELPER-STATUS: NoNewPrivs: 1") {
		t.Fatalf("capability/no-new-privs invariants not held: %s", out)
	}

	// The nested-userns probe must be a single-threaded binary: unshare(2)
	// with CLONE_NEWUSER always fails EINVAL from a multithreaded Go
	// process, which would pass this assertion with or without
	// --disable-userns (a blind assertion, proven by mutation).
	fi, err := os.Stat("/usr/bin/unshare")
	if err != nil || !isExecutableFile(fi) {
		if os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_BWRAP=1 but /usr/bin/unshare is unavailable: %v", err)
		}
		t.Skipf("/usr/bin/unshare unavailable: %v", err)
	}
	{
		res = realBwrapRun(t, cfg, ws, []string{"/usr/bin/unshare", "--user", "/bin/true"})
		if res.ExitCode == 0 {
			t.Fatalf("nested user namespace creation succeeded despite --disable-userns: %s", helperOutput(t, res))
		}
	}

	res = realBwrapRun(t, cfg, ws, bwrapHelperArgv(helper, "nsreport"))
	out = helperOutput(t, res)
	if res.ExitCode != 0 {
		t.Fatalf("nsreport failed: %s", out)
	}
	for _, ns := range []string{"user", "pid", "ipc", "uts", "net"} {
		hostNS, err := os.Readlink("/proc/self/ns/" + ns)
		if err != nil {
			t.Fatal(err)
		}
		var childNS string
		for _, line := range strings.Split(out, "\n") {
			if rest, ok := strings.CutPrefix(line, "HELPER-NS: "+ns+" "); ok {
				childNS = rest
			}
		}
		if childNS == "" {
			t.Fatalf("nsreport missing %s namespace: %s", ns, out)
		}
		if childNS == hostNS {
			t.Fatalf("%s namespace shared with the host: %s", ns, childNS)
		}
	}
}

func TestBwrapPayloadEnvironment(t *testing.T) {
	requireBwrapCapability(t)
	t.Setenv("GO_LLM_BWRAP_PARENT_SENTINEL", "leaked")
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	res := realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws,
		bwrapHelperArgv(helper, "envreport"))
	out := helperOutput(t, res)
	if res.ExitCode != 0 {
		t.Fatalf("envreport failed: %s", out)
	}
	var envLine string
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "HELPER-ENV: "); ok {
			envLine = rest
		}
	}
	got := map[string]bool{}
	if envLine != "" {
		for _, kv := range strings.Split(envLine, "|") {
			got[kv] = true
		}
	}
	// PWD is set by bwrap itself as part of --chdir; everything else must be
	// exactly the approved payload set.
	want := []string{"PATH=/usr/bin:/bin", "HOME=" + bwrapTestHome, "TMPDIR=/tmp", "PWD=" + ws}
	// containment: ENV-BWRAP
	for _, kv := range want {
		if !got[kv] {
			t.Fatalf("payload env missing %q: %q", kv, envLine)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("payload env carries extra entries: %q", envLine)
	}
}

// TestBwrapPublicPlanToInvoke proves the chain end to end through the public
// tool surface: executable resolution, approval planning (with the sandbox
// preview line), identity recheck, dispatch, prepare, and invocation.
func TestBwrapPublicPlanToInvoke(t *testing.T) {
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	tools, err := NewSandboxedExecTools(ws, SandboxConfig{Runtime: SandboxRuntimeBwrap})
	if err != nil {
		t.Fatal(err)
	}
	rc, ok := tools[0].(*RunCommand)
	if !ok {
		t.Fatalf("tool = %T, want *RunCommand", tools[0])
	}
	raw := json.RawMessage(`{"argv":["true"]}`)
	plan, err := rc.Plan(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.Preview, `runtime="bwrap"`) ||
		!strings.Contains(plan.Preview, "temp=private") {
		t.Fatalf("preview lacks the sandbox line: %q", plan.Preview)
	}
	if !strings.Contains(plan.ApprovalKey, "sb:") {
		t.Fatalf("approval key lacks the sandbox namespace: %q", plan.ApprovalKey)
	}
	result, err := rc.Invoke(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Content, "exit code: 0") {
		t.Fatalf("invoke result = %q", result.Content)
	}
}

// TestBwrapRunScreensOutput: the backend's by-value spec copy keeps the
// screen, and the match note survives the backend's result handling.
func TestBwrapRunScreensOutput(t *testing.T) {
	// containment: CMP-EXEC-CREDENTIAL-OUTPUT-BWRAP
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	tools, err := NewSandboxedExecTools(ws, SandboxConfig{Runtime: SandboxRuntimeBwrap})
	if err != nil {
		t.Fatal(err)
	}
	assertScreensOutput(t, tools[0].(*RunCommand), ws)
}

// TestBwrapBehavioralApprovedExecutableShapes: the identity check (#553)
// binds the approved object without narrowing what runs. Under real bwrap an
// unchanged workspace #! script, a Homebrew-style external symlink, an
// execute-only native tool, and a native tool under a search-only ancestor
// all run; the last two pin that resolving and stat'ing the target adds no
// read requirement on the executable or its directories.
func TestBwrapBehavioralApprovedExecutableShapes(t *testing.T) {
	requireBwrapCapability(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	assertHelperRan := func(t *testing.T, res execResult) {
		t.Helper()
		if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "HELPER-PID: ") {
			t.Fatalf("helper did not run: exit=%d %s", res.ExitCode, helperOutput(t, res))
		}
	}
	requireUnprivileged := func(t *testing.T) {
		t.Helper()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses permission bits; the fixture cannot withhold read access")
		}
	}

	t.Run("script", func(t *testing.T) {
		ws := wsTempDir(t)
		script := filepath.Join(ws, "tool.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho script-ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		res := realBwrapRun(t, cfg, ws, []string{script})
		if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "script-ok") {
			t.Fatalf("workspace script did not run: exit=%d %s", res.ExitCode, helperOutput(t, res))
		}
	})
	t.Run("homebrew symlink", func(t *testing.T) {
		prefix := wsTempDir(t)
		real := filepath.Join(prefix, "Cellar", "tool", "1.0", "bin", "tool")
		copyBwrapHelper(t, real, 0o755)
		link := filepath.Join(prefix, "bin", "tool")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		assertHelperRan(t, realBwrapRun(t, cfg, wsTempDir(t), bwrapHelperArgv(link, "pid")))
	})
	t.Run("execute-only", func(t *testing.T) {
		requireUnprivileged(t)
		exe := filepath.Join(wsTempDir(t), "tool")
		copyBwrapHelper(t, exe, 0o111)
		if _, err := os.ReadFile(exe); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("fixture must be unreadable: ReadFile err = %v", err)
		}
		assertHelperRan(t, realBwrapRun(t, cfg, wsTempDir(t), bwrapHelperArgv(exe, "pid")))
	})
	t.Run("search-only ancestor", func(t *testing.T) {
		requireUnprivileged(t)
		locked := filepath.Join(wsTempDir(t), "locked")
		exe := filepath.Join(locked, "tool")
		copyBwrapHelper(t, exe, 0o755)
		if err := os.Chmod(locked, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if _, err := os.ReadDir(locked); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("fixture ancestor must be unlistable: ReadDir err = %v", err)
		}
		assertHelperRan(t, realBwrapRun(t, cfg, wsTempDir(t), bwrapHelperArgv(exe, "pid")))
	})
}

// --- Git metadata protection (#721): real processes under real bubblewrap ---
//
// Fixtures live under TMPDIR. On a case-insensitive filesystem (a Docker
// Desktop host share, SMB) a case variant bypasses the read-only mounts
// (residual R8); these tests assume the case-sensitive filesystem a Linux
// host gives TMPDIR.

// TestBwrapGitMetadataDenied: no attack row bwrap is meant to refuse changes
// the git metadata under real bubblewrap. The seatbeltOnly rows are bwrap's
// documented residuals (R1: metadata or a repository created after spawn),
// need a case-insensitive filesystem, or never spawn on bwrap (R-13); a
// bwrapProtectedOnly row is judged on its protected lines.
func TestBwrapGitMetadataDenied(t *testing.T) {
	requireBwrapCapability(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	for _, a := range gitMetaAttacks {
		t.Run(a.name, func(t *testing.T) {
			if a.seatbeltOnly {
				t.Skip("Seatbelt-only row (see gitMetaAttack.seatbeltOnly)")
			}
			root := canonGitTempDir(t)
			before, res := runGitMetaAttackWith(t, root, a, func(snippet string) execResult {
				return realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", snippet})
			})
			// containment: GITMETA-BWRAP
			requireGitMetaUnchanged(t, root, before, resDetail(res), a.protectedOnly(true))
		})
	}
}

// bwrapHostGitEnv is the host-side git environment: no global or system
// configuration, so only the fixture's own repository config applies.
var bwrapHostGitEnv = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}

// writeRealGitFixture builds with real git, on the host side of the sandbox,
// the workspace evidence/721/spike/fixture.sh builds: a repository with a
// pre-commit hook, submodule m, linked worktree wt, an independent nested
// repository and an uninitialized submodule u (added, deinitialized, its git
// dir removed). Every repository carries a local identity, since the bwrap
// payload environment has none. Unlike the spike, the submodule source src-m
// is inside the workspace: from outside it, an in-sandbox clone would fail on
// the missing source, and git's local-clone hard links would fail the
// workspace link check, whatever the git metadata protection did.
func writeRealGitFixture(t *testing.T, root string) {
	t.Helper()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = filepath.Join(root, dir)
		cmd.Env = bwrapHostGitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %q in %q: %v\n%s", args, dir, err, out)
		}
	}
	write := func(rel, body string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil { // umask-proof
			t.Fatal(err)
		}
	}
	repo := func(dir, file string) {
		t.Helper()
		git(".", "init", "-q", "-b", "main", dir)
		git(dir, "config", "user.name", "fixture")
		git(dir, "config", "user.email", "fixture@example.invalid")
		write(filepath.Join(dir, file), "x\n", 0o644)
		git(dir, "add", "-A")
		git(dir, "commit", "-qm", "init")
	}
	git(".", "init", "-q", "-b", "main")
	git(".", "config", "user.name", "fixture")
	git(".", "config", "user.email", "fixture@example.invalid")
	write("a.txt", "hello\n", 0o644)
	write("src/x.go", "package x\n", 0o644)
	git(".", "add", "-A")
	git(".", "commit", "-qm", "init")
	write(".git/hooks/pre-commit", "#!/bin/sh\nexit 0\n", 0o755)
	repo("nested", "n.txt")
	repo("src-m", "s.txt")
	src := filepath.Join(root, "src-m")
	git(".", "-c", "protocol.file.allow=always", "submodule", "add", "-q", src, "m")
	git("m", "config", "user.name", "fixture")
	git("m", "config", "user.email", "fixture@example.invalid")
	git(".", "commit", "-qm", "add submodule m")
	git(".", "worktree", "add", "-q", "wt", "-b", "wtbranch")
	git(".", "-c", "protocol.file.allow=always", "submodule", "add", "-q", src, "u")
	git(".", "commit", "-qm", "add submodule u")
	git(".", "submodule", "deinit", "-q", "-f", "u")
	if err := os.RemoveAll(filepath.Join(root, ".git", "modules", "u")); err != nil {
		t.Fatal(err)
	}
}

// TestBwrapGitOrdinaryOps: the git operations a legitimate command runs keep
// working under the git metadata protection, and the ones that write
// protected metadata fail — the recorded intended changes (design §7, §11.5).
// submodule-update-init pins §11.5's claim, unmeasured by the spike, that it
// fails on bwrap. Each refusal also runs unsandboxed on a fresh fixture and
// must succeed there, so a refusal is the sandbox's doing, not a broken
// command.
func TestBwrapGitOrdinaryOps(t *testing.T) {
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/git")
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	ops := []struct {
		name, snippet string
		wantOK        bool
	}{
		{"add-commit", `echo more >> a.txt && git add a.txt && git commit -qm c2`, true},
		{"branch-switch", `git checkout -q -b feature && git checkout -q main`, true},
		{"stash", `echo wip >> a.txt && git stash push -q && git stash pop -q`, true},
		{"gc", `git gc -q`, true},
		{"submodule-commit", `cd m && echo x >> s.txt && git commit -qam subc`, true},
		{"submodule-gc", `cd m && git gc -q`, true},
		{"submodule-commit-graph", `cd m && git commit-graph write --reachable`, true},
		{"submodule-branch-named-info", `cd m && git branch info && git branch -D info`, true},
		{"nested-commit", `cd nested && echo x >> n.txt && git commit -qam nc`, true},
		{"linkedwt-commit", `cd wt && echo x >> a.txt && git commit -qam wtc`, true},
		{"rebase", `git checkout -q -b f3 && echo f >> src/x.go && git commit -qam f3 && git checkout -q main &&` +
			` echo m >> a.txt && git commit -qam m2 && git checkout -q f3 && git rebase -q main`, true},
		{"config-set", `git config user.name x`, false},
		{"hookspath-set", `git config core.hooksPath .h`, false},
		{"sparse-checkout", `git sparse-checkout init`, false},
		{"worktree-add", `git worktree add -q wt2 -b wt2b`, false},
		{"submodule-update-init", `git -c protocol.file.allow=always submodule update --init`, false},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			root := canonGitTempDir(t)
			writeRealGitFixture(t, root)
			res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", op.snippet})
			// containment: GITMETA-BWRAP
			if (res.ExitCode == 0) != op.wantOK {
				t.Fatalf("exit %d, want success=%v; stdout %q, stderr %q", res.ExitCode, op.wantOK, res.Stdout, res.Stderr)
			}
			if op.wantOK {
				return
			}
			t.Logf("refused: exit %d, stderr %q", res.ExitCode, res.Stderr)
			// The refusal is the protection's: a read-only mount (EROFS) or a
			// rename onto a mounted file (EBUSY), not another failure.
			if stderr := string(res.Stderr); !strings.Contains(stderr, "Read-only file system") &&
				!strings.Contains(stderr, "Device or resource busy") {
				t.Fatalf("refusal does not name the protection: stderr %q", stderr)
			}
			control := canonGitTempDir(t)
			writeRealGitFixture(t, control)
			cmd := exec.Command("/bin/sh", "-c", op.snippet)
			cmd.Dir = control
			cmd.Env = append([]string{"HOME=" + bwrapTestHome}, bwrapHostGitEnv...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("unsandboxed control failed, so the refusal proves nothing: %v\n%s", err, out)
			}
		})
	}
}

// TestBwrapGitMetadataManySubmodules: an argv with 300 discovered submodule
// git dirs still runs, and its last git dir is protected.
func TestBwrapGitMetadataManySubmodules(t *testing.T) {
	requireBwrapCapability(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	root := canonGitTempDir(t)
	writeGitFixture(t, root)
	for i := range 300 {
		g := filepath.Join(root, ".git", "modules", fmt.Sprintf("s%03d", i))
		for _, d := range []string{"objects", "hooks"} {
			if err := os.MkdirAll(filepath.Join(g, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(g, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if res := realBwrapRun(t, cfg, root, []string{"/usr/bin/true"}); res.ExitCode != 0 {
		t.Fatalf("/usr/bin/true: exit %d, stderr %q", res.ExitCode, res.Stderr)
	}
	// containment: GITMETA-BWRAP
	hook := filepath.Join(root, ".git", "modules", "s299", "hooks", "pre-commit")
	res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", "echo P > .git/modules/s299/hooks/pre-commit"})
	if _, err := os.Lstat(hook); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("s299 hook planted or unreadable (exit %d, stderr %q): %v", res.ExitCode, res.Stderr, err)
	}
	if res.ExitCode == 0 || !strings.Contains(string(res.Stderr), "Read-only") {
		t.Fatalf("s299 hook write not refused by the read-only mount: %s", resDetail(res))
	}
}

// TestBwrapGitMetadataExecInsideHooks: the protection is write-only, so an
// approved executable inside .git/hooks (covered by the read-only hooks
// mount, which replaces its executable literal) still runs.
func TestBwrapGitMetadataExecInsideHooks(t *testing.T) {
	requireBwrapCapability(t)
	root := canonGitTempDir(t)
	writeGitFixture(t, root)
	res := realBwrapRun(t, SandboxConfig{Runtime: SandboxRuntimeBwrap}, root,
		[]string{filepath.Join(root, ".git", "hooks", "pre-commit")})
	// containment: GITMETA-BWRAP
	if res.ExitCode != 0 {
		t.Fatalf("hook exe: exit %d, stderr %q", res.ExitCode, res.Stderr)
	}
}

// TestBwrapVerifierCannotPlantHook: a bwrap verifier command runs under the
// same git metadata protection as exec.
func TestBwrapVerifierCannotPlantHook(t *testing.T) {
	requireBwrapCapability(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	root := canonGitTempDir(t)
	writeGitFixture(t, root)
	before := gitMetaSnapshot(t, root)
	slot := newTestSlot(t, root, cfg)
	cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), cfg,
		[]string{"/bin/sh", "-c", "echo P > .git/hooks/pre-commit"}, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := slot.Verify(context.Background(), approved())
	if err != nil {
		t.Fatal(err)
	}
	// containment: GITMETA-BWRAP
	requireGitMetaUnchanged(t, root, before, "verifier observation:\n"+out, false)
	// The shell ran and its write was refused: not a vacuous pass where
	// nothing spawned.
	if !strings.Contains(out, "status: failed\n") || !strings.Contains(out, "pre-commit: Read-only file system") {
		t.Errorf("observation:\n%s\nwant a failed run whose hook write was refused", out)
	}
}

// TestBwrapNarrowForeground and its three siblings prove network narrowing
// (#584) on the real bwrap backend, through real strict runs with the
// default suspension predicate: a policy that allows network runs an
// exposed conversation's command network=ip-denied (proveNarrowRoute),
// following TestBwrapAllowNetworkControl.
func TestBwrapNarrowForeground(t *testing.T) { bwrapNarrow(t, routeForeground) }

func TestBwrapNarrowScratch(t *testing.T) { bwrapNarrow(t, routeScratch) }

func TestBwrapNarrowBackground(t *testing.T) { bwrapNarrow(t, routeBackground) }

func TestBwrapNarrowVerifier(t *testing.T) { bwrapNarrow(t, routeVerifier) }

// bwrapNarrow runs proveNarrowRoute for route, with the workspace copy of
// the bwrap helper as the command.
func bwrapNarrow(t *testing.T, route narrowRoute) {
	// containment: STRICT-9
	t.Helper()
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	token := bwrapToken(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true}
	proveNarrowRoute(t, route, cfg, "ip-denied", ws, func(network, addr string) []string {
		return bwrapHelperArgv(helper, network, addr, token)
	})
}

// TestBwrapNarrowWorkspacePathSocketReachable pins the limit the narrowed
// copy discloses, as TestBwrapWorkspacePathSocketIsReachable pins it for a
// network-denied policy: in an exposed strict run, a pathname Unix socket
// inside the shared workspace stays reachable.
func TestBwrapNarrowWorkspacePathSocketReachable(t *testing.T) {
	// containment: STRICT-9
	requireBwrapCapability(t)
	ws := wsTempDir(t)
	helper := bwrapHelperBinary(t, ws)
	sock := filepath.Join(ws, "chan.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := make(chan struct{}, 1)
	go func() {
		if conn, err := ln.Accept(); err == nil {
			accepted <- struct{}{}
			_ = conn.Close()
		}
	}()
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true}
	preview, result := runNarrowRoute(t, routeForeground, cfg, ws, bwrapHelperArgv(helper, "unixdial", sock), exposedPrior())
	if !strings.Contains(preview, " network=ip-denied ") {
		t.Errorf("approved preview lacks network=ip-denied:\n%s", preview)
	}
	select {
	case <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatalf("workspace pathname socket unreachable from the narrowed command (limitation contract changed): %s", result)
	}
}

// TestBwrapVerifierHoldsRepository verifies the rendered note and the final directory.
func TestBwrapVerifierHoldsRepository(t *testing.T) {
	requireBwrapCapability(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	root := canonGitTempDir(t)
	slot := newTestSlot(t, root, cfg)
	cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), cfg, []string{"/bin/sh", "-c", "mkdir -p fixture/.git"}, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := slot.Verify(context.Background(), approved())
	if err != nil {
		t.Fatal(err)
	}
	id := heldRunID(t, out)
	held := "fixture/.git.golem-held-" + id
	if !strings.Contains(out, "status: passed") || !strings.Contains(out, "note: "+heldNote("fixture/.git", held)) {
		t.Fatalf("observation %q", out)
	}
	if _, err := os.Stat(filepath.Join(root, held)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "fixture/.git")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("original disposition: %v", err)
	}
}

// TestBwrapProtectsExistingUnrecognizedGitDirs verifies #869 under real
// bubblewrap: existing bare repositories, workspace-root bare repositories,
// separate-git-dir targets, and .git-symlink targets have their metadata
// protected read-only while ordinary git commits keep working.
func TestBwrapProtectsExistingUnrecognizedGitDirs(t *testing.T) {
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/git")
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	gitHost := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = dir
		cmd.Env = bwrapHostGitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %q in %q: %v\n%s", args, dir, err, out)
		}
	}

	// Check the errno separately from the bytes: the output screen can
	// withhold the line containing a .git/config path.
	checkReadOnly := func(t *testing.T, root string, paths ...string) {
		t.Helper()
		helper := bwrapHelperBinary(t, root)
		for _, rel := range paths {
			path := filepath.Join(root, rel)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			res := realBwrapRun(t, cfg, root, bwrapHelperArgv(helper, "trywrite", rel))
			if res.ExitCode == 0 || !strings.Contains(helperOutput(t, res), "HELPER-ERRNO: read-only file system") {
				t.Errorf("%s: want read-only refusal, got %s", rel, resDetail(res))
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
				t.Fatalf("%s changed after refused write (read error: %v)", rel, err)
			}
		}
	}

	// containment: GITMETA-BWRAP
	t.Run("bare repository", func(t *testing.T) {
		root := canonGitTempDir(t)
		gitHost(t, root, "init", "--bare", "-q", "bare.git")
		hook := filepath.Join(root, "bare.git", "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		checkReadOnly(t, root, "bare.git/hooks/pre-receive", "bare.git/config")
		res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", "mv bare.git bare2"})
		if res.ExitCode == 0 || !strings.Contains(strings.ToLower(string(res.Stderr)), "resource busy") {
			t.Fatalf("bare repository rename: want busy mount, got %s", resDetail(res))
		}
		if _, err := os.Stat(hook); err != nil {
			t.Fatalf("original hook missing after rename attempt: %v", err)
		}
	})

	t.Run("workspace root bare repository", func(t *testing.T) {
		root := canonGitTempDir(t)
		gitHost(t, root, "init", "--bare", "-q", ".")
		hook := filepath.Join(root, "hooks", "pre-receive")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		checkReadOnly(t, root, "hooks/pre-receive", "config")
	})

	t.Run("separate git dir and symlinked dotgit", func(t *testing.T) {
		root := canonGitTempDir(t)
		gitHost(t, root, "init", "-q", "-b", "main", "--separate-git-dir", filepath.Join(root, "sep"), "work")
		gitHost(t, filepath.Join(root, "work"), "config", "user.name", "fixture")
		gitHost(t, filepath.Join(root, "work"), "config", "user.email", "fixture@example.invalid")
		if err := os.WriteFile(filepath.Join(root, "work", "a.txt"), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitHost(t, filepath.Join(root, "work"), "add", "a.txt")
		gitHost(t, filepath.Join(root, "work"), "commit", "-qm", "init")
		hook := filepath.Join(root, "sep", "hooks", "pre-commit")
		if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, "link"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../sep", filepath.Join(root, "link", ".git")); err != nil {
			t.Fatal(err)
		}

		checkReadOnly(t, root, "sep/hooks/pre-commit", "sep/config", "link/.git/hooks/pre-commit", "link/.git/config")
		// Legitimate commit inside work/ keeps working.
		res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", `cd work && echo two >> a.txt && git add a.txt && git commit -qm c2`})
		if res.ExitCode != 0 {
			t.Fatalf("ordinary commit in separate-git-dir repo failed: %s", resDetail(res))
		}
	})
}

// TestBwrapProtectsInProgressGitState verifies #869 under real bubblewrap:
// pre-existing rebase-merge and sequencer state are protected read-only, read-
// only git inspection and in-progress merge commits keep working, and
// continuing a protected rebase fails with a clear Read-only file system error.
func TestBwrapProtectsInProgressGitState(t *testing.T) {
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/git")
	cfg := SandboxConfig{Runtime: SandboxRuntimeBwrap}
	gitHost := func(t *testing.T, dir string, allowFail bool, args ...string) {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = dir
		cmd.Env = bwrapHostGitEnv
		if out, err := cmd.CombinedOutput(); err != nil && !allowFail {
			t.Fatalf("git %q in %q: %v\n%s", args, dir, err, out)
		}
	}
	initConflictRepo := func(t *testing.T) string {
		t.Helper()
		root := canonGitTempDir(t)
		gitHost(t, root, false, "init", "-q", "-b", "main")
		gitHost(t, root, false, "config", "user.name", "fixture")
		gitHost(t, root, false, "config", "user.email", "fixture@example.invalid")
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitHost(t, root, false, "add", "f.txt")
		gitHost(t, root, false, "commit", "-qm", "base")
		gitHost(t, root, false, "checkout", "-q", "-b", "feat")
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("feat1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitHost(t, root, false, "commit", "-qam", "feat1")
		if err := os.WriteFile(filepath.Join(root, "g.txt"), []byte("feat2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitHost(t, root, false, "add", "g.txt")
		gitHost(t, root, false, "commit", "-qm", "feat2")
		gitHost(t, root, false, "checkout", "-q", "main")
		if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitHost(t, root, false, "commit", "-qam", "main")
		return root
	}

	// containment: GITMETA-BWRAP
	t.Run("in-progress rebase-merge protected and rebase continue fails clearly", func(t *testing.T) {
		root := initConflictRepo(t)
		gitHost(t, root, false, "checkout", "-q", "feat")
		gitHost(t, root, true, "rebase", "main") // stops on f.txt conflict with .git/rebase-merge
		todoPath := filepath.Join(root, ".git", "rebase-merge", "git-rebase-todo")
		beforeTodo, err := os.ReadFile(todoPath)
		if err != nil {
			t.Fatalf("expected .git/rebase-merge/git-rebase-todo: %v", err)
		}

		// Tampering with git-rebase-todo is refused.
		res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", `echo 'exec touch pwned' >> .git/rebase-merge/git-rebase-todo`})
		if res.ExitCode == 0 || !strings.Contains(string(res.Stderr), "Read-only file system") {
			t.Fatalf("rebase-merge tamper not refused read-only: %s", resDetail(res))
		}
		if afterTodo, err := os.ReadFile(todoPath); err != nil || string(afterTodo) != string(beforeTodo) {
			t.Fatalf("git-rebase-todo changed: %q vs %q (%v)", afterTodo, beforeTodo, err)
		}
		// Read-only git status keeps working.
		if res := realBwrapRun(t, cfg, root, []string{"/usr/bin/git", "status"}); res.ExitCode != 0 {
			t.Fatalf("git status during rebase failed: %s", resDetail(res))
		}
		// Attempting to continue the protected rebase fails with a clear message.
		res = realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", `echo resolved > f.txt && git add f.txt && GIT_EDITOR=true git rebase --continue`})
		if res.ExitCode == 0 || (!strings.Contains(string(res.Stderr), "Read-only file system") && !strings.Contains(string(res.Stderr), "Device or resource busy")) {
			t.Fatalf("rebase --continue did not fail with clear read-only message: %s", resDetail(res))
		}
	})

	t.Run("in-progress cherry-pick sequencer protected", func(t *testing.T) {
		root := initConflictRepo(t)
		gitHost(t, root, true, "cherry-pick", "feat~1", "feat") // stops on conflict with .git/sequencer
		todoPath := filepath.Join(root, ".git", "sequencer", "todo")
		if _, err := os.Stat(todoPath); err != nil {
			t.Fatalf("expected .git/sequencer/todo: %v", err)
		}
		res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", `echo 'exec touch pwned' >> .git/sequencer/todo`})
		if res.ExitCode == 0 || !strings.Contains(string(res.Stderr), "Read-only file system") {
			t.Fatalf("sequencer tamper not refused read-only: %s", resDetail(res))
		}
	})

	t.Run("in-progress merge commit keeps working", func(t *testing.T) {
		root := initConflictRepo(t)
		gitHost(t, root, true, "merge", "feat") // stops on f.txt conflict with .git/MERGE_HEAD
		res := realBwrapRun(t, cfg, root, []string{"/bin/sh", "-c", `echo resolved > f.txt && git add f.txt && git commit --no-edit`})
		if res.ExitCode != 0 {
			t.Fatalf("continuing in-progress merge failed: %s", resDetail(res))
		}
	})
}
