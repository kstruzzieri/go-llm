//go:build linux

package tools

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setLauncherBeforeLaunch(l *StdioProcessLauncher, fn func()) {
	l.starter.(*bwrapBackend).beforeLaunch = fn
}

func TestStdioLauncherLinuxTerminateTearsDownPIDNamespace(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	requireNativeStdioSandbox(t, ws)
	exe := buildStdioFixture(t)
	exeInfo, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws)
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
		t.Fatalf("Start: %v", err)
	}
	sc := bufio.NewScanner(proc.Stdout())
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "READY:") {
		t.Fatalf("expected READY line, got %q (err=%v stderr=%q)", sc.Text(), sc.Err(), string(proc.Stderr()))
	}
	_ = proc.Stdin().Close()
	if err := proc.Terminate(); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- proc.Wait() }()
	select {
	case err := <-waitDone:
		var we *StdioWaitError
		if !errors.As(err, &we) || we.ExitErr == nil {
			t.Fatalf("Wait err = %v, want *StdioWaitError with ExitErr", err)
		}
		if we.NonExitErr() != nil {
			t.Fatalf("unexpected non-exit err: %v", we.NonExitErr())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait hung after Linux Bubblewrap Terminate forced PID-namespace teardown")
	}
	_ = proc.Stdout().Close()
	assertPIDReaped(t, proc.PID())
}

func TestStdioLauncherLinuxUnmaskedErrors(t *testing.T) {
	ws := canonicalTempWorkspace(t)
	requireNativeStdioSandbox(t, ws)
	exe := buildStdioFixture(t)
	exeInfo, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	launcher, err := NewStdioProcessLauncher(SandboxConfig{Runtime: SandboxRuntimeBwrap}, ws)
	if err != nil {
		t.Fatalf("NewStdioProcessLauncher: %v", err)
	}
	bb, ok := launcher.starter.(*bwrapBackend)
	if !ok {
		t.Fatalf("expected *bwrapBackend, got %T", launcher.starter)
	}

	obsErr := errors.New("injected linux observer failure")
	sigErr := syscall.EIO

	proc, err := bb.startStdioWithHooks(context.Background(), launcher.rootIdentity, StdioProcessSpec{
		Path:          exe,
		Argv:          []string{exe, "exit-code", "7"},
		Dir:           ws,
		WorkspaceRoot: ws,
		ExeIdentity:   exeInfo,
		StderrLimit:   1024,
	}, &linuxStdioHooks{
		observe: func(int) (processExitObserver, error) {
			return failedObserver{obsErr}, nil
		},
		signal: func(int, syscall.Signal) error {
			return sigErr
		},
	})
	if err != nil {
		t.Fatalf("startStdioWithHooks: %v", err)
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
	for _, want := range []error{obsErr, sigErr} {
		if !errors.Is(we.NonExitErr(), want) {
			t.Errorf("NonExitErr missing %v", want)
		}
	}
	assertPIDReaped(t, proc.PID())
}
