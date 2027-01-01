//go:build darwin

package tools

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setLauncherBeforeLaunch(l *StdioProcessLauncher, fn func()) {
	l.starter.(*seatbeltBackend).beforeLaunch = fn
}

func TestStdioLauncherDarwinSIGTERM(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	requireNativeStdioSandbox(t, ws)
	exe := buildStdioFixture(t)
	exeInfo, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, ws)
	if err != nil {
		t.Fatalf("NewStdioProcessLauncher: %v", err)
	}
	proc, err := launcher.Start(context.Background(), StdioProcessSpec{
		Path:        exe,
		Argv:        []string{exe, "trap-sigterm"},
		Dir:         ws,
		ExeIdentity: exeInfo,
		StderrLimit: 1024,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sc := bufio.NewScanner(proc.Stdout())
	if !sc.Scan() || sc.Text() != "READY" {
		t.Fatalf("expected READY, got %q (err=%v stderr=%q)", sc.Text(), sc.Err(), string(proc.Stderr()))
	}
	if err := proc.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	err = proc.Wait()
	_ = proc.Stdin().Close()
	_ = proc.Stdout().Close()

	var we *StdioWaitError
	if !errors.As(err, &we) || we.ExitErr == nil {
		t.Fatalf("Wait err = %v, want *StdioWaitError with ExitErr", err)
	}
	var ee *exec.ExitError
	if !errors.As(we.ExitErr, &ee) || ee.ExitCode() != 42 {
		t.Fatalf("ExitErr = %v, want exit code 42 from SIGTERM handler", we.ExitErr)
	}
	if we.NonExitErr() != nil {
		t.Fatalf("unexpected non-exit err: %v", we.NonExitErr())
	}
	if !strings.Contains(string(proc.Stderr()), "CAUGHT_SIGTERM") {
		t.Fatalf("stderr = %q, want CAUGHT_SIGTERM", string(proc.Stderr()))
	}
	assertPIDReaped(t, proc.PID())
}

func TestStdioLauncherDarwinUnmaskedErrors(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	exe := buildStdioFixture(t)

	obsErr := errors.New("injected observer failure")
	sigErr := syscall.EIO
	cleanErr := errors.New("injected private temp cleanup failure")

	proc, err := startNativeStdioDarwin(
		exe,
		[]string{exe, "exit-code", "7"},
		ws,
		[]string{"PATH=/usr/bin:/bin"},
		1024,
		func() error { return cleanErr },
		&darwinStdioHooks{
			observe: func(int) (processExitObserver, error) {
				return failedObserver{obsErr}, nil
			},
			signal: func(int, syscall.Signal) error {
				return sigErr
			},
		},
	)
	if err != nil {
		t.Fatalf("startNativeStdioDarwin: %v", err)
	}
	waitErr := proc.Wait()
	_ = proc.Stdin().Close()
	_ = proc.Stdout().Close()

	var we *StdioWaitError
	if !errors.As(waitErr, &we) {
		t.Fatalf("Wait err = %v, want *StdioWaitError", waitErr)
	}
	var ee *exec.ExitError
	if !errors.As(we.ExitErr, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("ExitErr = %v, want exit code 7", we.ExitErr)
	}
	if !errors.Is(we.ObserveErr, obsErr) {
		t.Fatalf("ObserveErr = %v, want %v", we.ObserveErr, obsErr)
	}
	if !errors.Is(we.SignalErr, sigErr) {
		t.Fatalf("SignalErr = %v, want %v", we.SignalErr, sigErr)
	}
	if !errors.Is(we.CleanupErr, cleanErr) {
		t.Fatalf("CleanupErr = %v, want %v", we.CleanupErr, cleanErr)
	}
	for _, want := range []error{obsErr, sigErr, cleanErr} {
		if !errors.Is(we.NonExitErr(), want) {
			t.Errorf("NonExitErr missing %v", want)
		}
	}
	assertPIDReaped(t, proc.PID())
}

func TestStdioLauncherDarwinNoLaunchdConnection(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Verify startNativeStdioDarwin clears Mach bootstrap, exception, and
	// registered ports directly (works under -race because it runs without the
	// Seatbelt kern.* sysctl restriction that ThreadSanitizer trips on).
	proc, err := startNativeStdioDarwin(
		self,
		[]string{self, "__golem_exec_helper__", "machstate"},
		ws,
		[]string{"PATH=/usr/bin:/bin", "GORACE=atexit_sleep_ms=0"},
		4096,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("startNativeStdioDarwin machstate: %v", err)
	}
	outBytes, readErr := io.ReadAll(proc.Stdout())
	_ = proc.Stdin().Close()
	_ = proc.Stdout().Close()
	waitErr := proc.Wait()
	if readErr != nil || waitErr != nil {
		t.Fatalf("machstate readErr=%v waitErr=%v out=%q stderr=%q", readErr, waitErr, string(outBytes), string(proc.Stderr()))
	}
	st, err := machStateFromOutput(string(outBytes))
	if err != nil {
		t.Fatalf("machStateFromOutput: %v (%q)", err, string(outBytes))
	}
	if err := noLaunchdConnection(st); err != nil {
		t.Fatalf("stdio Darwin child retained launchd connection: %v", err)
	}

	// Also verify end-to-end under Seatbelt using the system /bin/launchctl
	// binary (uninstrumented, works under -race).
	requireNativeStdioSandbox(t, ws)
	domain := launchdDomain(t)
	lcInfo, err := os.Stat("/bin/launchctl")
	if err != nil {
		t.Skipf("/bin/launchctl unavailable: %v", err)
	}
	launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, ws)
	if err != nil {
		t.Fatalf("NewStdioProcessLauncher: %v", err)
	}
	lcProc, err := launcher.Start(context.Background(), StdioProcessSpec{
		Path:        "/bin/launchctl",
		Argv:        []string{"/bin/launchctl", "print", domain},
		Dir:         ws,
		ExeIdentity: lcInfo,
		StderrLimit: 4096,
	})
	if err != nil {
		t.Fatalf("Start launchctl: %v", err)
	}
	lcOut, _ := io.ReadAll(lcProc.Stdout())
	_ = lcProc.Stdin().Close()
	_ = lcProc.Stdout().Close()
	if lcErr := lcProc.Wait(); lcErr == nil {
		t.Fatalf("sandboxed launchctl print %s unexpectedly succeeded: %s", domain, string(lcOut))
	}
}

func TestStdioLauncherDarwinLowFDGuard(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	requireNativeStdioSandbox(t, ws)
	exe := buildStdioFixture(t)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	resultFile := filepath.Join(t.TempDir(), "lowfd-result.txt")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestStdioLauncherDarwinLowFDGuardHelper$")
	cmd.Env = append(os.Environ(),
		"GO_LLM_STDIO_LOWFD_HELPER=1",
		"GO_LLM_STDIO_LOWFD_WS="+ws,
		"GO_LLM_STDIO_LOWFD_EXE="+exe,
		"GO_LLM_STDIO_LOWFD_OUT="+resultFile,
	)
	out, err := cmd.CombinedOutput()
	res, readErr := os.ReadFile(resultFile)
	if err != nil {
		t.Fatalf("low-FD helper failed: %v\nresult=%q\nout=%s", err, string(res), string(out))
	}
	if readErr != nil {
		t.Fatalf("read helper result: %v", readErr)
	}
	if strings.TrimSpace(string(res)) != "LOWFD-OK" {
		t.Fatalf("low-FD helper result = %q, want LOWFD-OK", string(res))
	}
}

func TestStdioLauncherDarwinLowFDGuardHelper(t *testing.T) {
	if os.Getenv("GO_LLM_STDIO_LOWFD_HELPER") != "1" {
		return
	}
	ws := os.Getenv("GO_LLM_STDIO_LOWFD_WS")
	exe := os.Getenv("GO_LLM_STDIO_LOWFD_EXE")
	outPath := os.Getenv("GO_LLM_STDIO_LOWFD_OUT")
	writeErr := func(msg string) {
		_ = os.WriteFile(outPath, []byte(msg+"\n"), 0o600)
		os.Exit(1)
	}
	exeInfo, err := os.Stat(exe)
	if err != nil {
		writeErr("stat exe: " + err.Error())
	}
	launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, ws)
	if err != nil {
		writeErr("NewStdioProcessLauncher: " + err.Error())
	}

	// Close host fds 0, 1, and 2 so os.Pipe returns descriptors 0..2, directly
	// exercising dupChildFDAboveStdio before posix_spawn_file_actions_adddup2.
	_ = syscall.Close(0)
	_ = syscall.Close(1)
	_ = syscall.Close(2)

	proc, err := launcher.Start(context.Background(), StdioProcessSpec{
		Path:        exe,
		Argv:        []string{exe, "serve"},
		Dir:         ws,
		ExeIdentity: exeInfo,
		StderrLimit: 4096,
	})
	if err != nil {
		writeErr("Start with closed 0/1/2: " + err.Error())
	}
	if _, err := proc.Stdin().Write([]byte("{\"op\":\"echo\",\"msg\":\"lowfd-echo\",\"spam_stderr\":64}\n")); err != nil {
		writeErr("write stdin: " + err.Error())
	}
	sc := bufio.NewScanner(proc.Stdout())
	if !sc.Scan() || !strings.Contains(sc.Text(), "lowfd-echo") {
		writeErr("unexpected stdout: " + sc.Text())
	}
	if _, err := proc.Stdin().Write([]byte("{\"op\":\"env\"}\n")); err != nil {
		writeErr("write env op: " + err.Error())
	}
	if !sc.Scan() || !strings.Contains(sc.Text(), `"open_fds":[0,1,2]`) {
		writeErr("unexpected open_fds: " + sc.Text())
	}
	_ = proc.Stdin().Close()
	if err := proc.Wait(); err != nil {
		writeErr("Wait: " + err.Error())
	}
	_ = proc.Stdout().Close()
	if len(proc.Stderr()) != 64 {
		writeErr("unexpected stderr len")
	}
	_ = os.WriteFile(outPath, []byte("LOWFD-OK\n"), 0o600)
	os.Exit(0)
}

func TestStdioLauncherDarwinLinkedLibraryChangeRefused(t *testing.T) {
	p := newLibPrep(t)
	fx := p.changeFix()
	exeInfo, err := os.Stat(fx.exe)
	if err != nil {
		t.Fatal(err)
	}
	wsInfo, err := os.Lstat(p.ws)
	if err != nil {
		t.Fatal(err)
	}
	changed := false
	p.b.beforeLaunch = func() {
		// Mutate the linked library right before spawn, exercising #923
		// library admission recheck inside startStdio.
		if err := os.WriteFile(fx.x, append([]byte("mutated"), make([]byte, 64)...), 0o600); err != nil {
			t.Errorf("mutate linked library: %v", err)
		}
		changed = true
	}
	proc, err := p.b.startStdio(context.Background(), wsInfo, StdioProcessSpec{
		Path:          fx.exe,
		Argv:          []string{fx.exe},
		Dir:           p.ws,
		WorkspaceRoot: p.ws,
		ExeIdentity:   exeInfo,
	})
	if !changed {
		t.Fatal("startStdio never reached beforeLaunch admission check")
	}
	if proc != nil {
		_ = proc.Kill()
		_ = proc.Wait()
		t.Fatalf("expected nil process after linked-library change, got pid %d", proc.PID())
	}
	if !errors.Is(err, errSeatbeltLibraryChanged) {
		t.Fatalf("err = %v, want errSeatbeltLibraryChanged", err)
	}
	assertEmptyDir(t, p.tempBase)
}
