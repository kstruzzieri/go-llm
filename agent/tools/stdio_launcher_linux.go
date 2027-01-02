//go:build linux

package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
)

type linuxSpawnReq struct {
	fn   func() error
	done chan error
}

var (
	linuxSpawnOnce sync.Once
	linuxSpawnCh   chan linuxSpawnReq
)

// runOnLinuxSpawnThread executes fn on a single dedicated, long-lived OS
// thread pinned via runtime.LockOSThread. Because Linux bwrap --die-with-parent
// uses PR_SET_PDEATHSIG (scoped to the parent OS thread, not the thread group),
// spawning on this permanent thread guarantees that a caller goroutine calling
// runtime.LockOSThread and exiting — or any other goroutine tainting a pooled
// Go OS thread — can never prematurely kill the sandboxed child, while process
// exit still tears it down.
func runOnLinuxSpawnThread(fn func() error) error {
	linuxSpawnOnce.Do(func() {
		ch := make(chan linuxSpawnReq)
		linuxSpawnCh = ch
		go func() {
			runtime.LockOSThread()
			for req := range ch {
				req.done <- req.fn()
			}
		}()
	})
	done := make(chan error, 1)
	linuxSpawnCh <- linuxSpawnReq{fn: fn, done: done}
	return <-done
}

type linuxStdioHooks struct {
	observe   func(pid int) (processExitObserver, error)
	signal    func(pid int, sig syscall.Signal) error
	waitDelay time.Duration
}

func (b *bwrapBackend) startStdio(ctx context.Context, rootIdentity os.FileInfo, spec StdioProcessSpec) (*StdioProcess, error) {
	return b.startStdioWithHooks(ctx, rootIdentity, spec, nil)
}

func (b *bwrapBackend) startStdioWithHooks(ctx context.Context, rootIdentity os.FileInfo, spec StdioProcessSpec, hooks *linuxStdioHooks) (*StdioProcess, error) {
	if spec.WorkspaceRoot == "" || !posixCleanAbs(spec.WorkspaceRoot) || bwrapBroadRoot(spec.WorkspaceRoot) {
		return nil, fmt.Errorf("tools: bwrap workspace root %q must be a canonical non-root path", spec.WorkspaceRoot)
	}

	// Pin the workspace first (O_NOFOLLOW | O_CLOEXEC) and verify identity
	// against the launcher's frozen root. The read-only stdio launcher runs no
	// post-run git check, so the pin closes when Start returns.
	pin, err := pinWorkspace(spec.WorkspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("tools: pin sandbox workspace: %w", err)
	}
	layout := sandboxGitLayout{pin: pin, root: spec.WorkspaceRoot}
	defer closePin(layout)

	pinInfo, err := pin.Stat()
	if err != nil {
		return nil, fmt.Errorf("tools: inspect pinned sandbox workspace: %w", err)
	}
	if rootIdentity != nil && !os.SameFile(pinInfo, rootIdentity) {
		return nil, errors.New("tools: sandbox workspace moved or replaced before spawn")
	}
	if err := verifyStdioWorkingDir(spec.Dir, spec.WorkspaceRoot); err != nil {
		return nil, err
	}

	prep, err := b.prepareCommon(spec.Path, spec.WorkspaceRoot, spec.ExeIdentity)
	if err != nil {
		return nil, err
	}
	if !isExecutableFile(prep.exeInfo) {
		return nil, fmt.Errorf("tools: bwrap executable %q: %w", spec.Path, errNotExecutable)
	}

	mergedEnv, err := mergeStdioEnv(spec.Env, b.cfg, "/tmp")
	if err != nil {
		return nil, err
	}
	argsPayload, err := encodeBwrapEnvArgs(mergedEnv)
	if err != nil {
		return nil, err
	}

	args, err := buildBwrapArgs(bwrapPolicy{
		workspaceRoot:     spec.WorkspaceRoot,
		exePath:           prep.canonExe,
		chdir:             spec.Dir,
		systemReadRoots:   prep.roots,
		systemRootAliases: prep.aliases,
		declaredReadRoots: b.roots,
		topLevelDirs:      prep.layoutDirs,
		topLevelLinks:     prep.links,
		etcLiterals:       prep.etc,
		allowNetwork:      b.cfg.AllowNetwork,
		tmpfsSizeBytes:    b.capBytes,
		workspaceReadOnly: true,
		envFromArgsFD:     3,
	})
	if err != nil {
		return nil, err
	}
	execPath, execArgv := b.wrapCommand(args, spec.Path, prep.canonExe, spec.Argv[1:])

	if err := bwrapRejectInheritableFDs(); err != nil {
		return nil, err
	}
	if b.beforeLaunch != nil {
		b.beforeLaunch()
	}
	if !sameWorkspaceRoot(layout) {
		return nil, errors.New("tools: sandbox workspace moved or replaced before spawn")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Explicit parent-owned pipes so Wait never races with Stdin/Stdout callers.
	// Never call .Fd() on parent ends so they remain non-blocking in the netpoller.
	childStdinR, parentStdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	parentStdoutR, childStdoutW, err := os.Pipe()
	if err != nil {
		_ = childStdinR.Close()
		_ = parentStdinW.Close()
		return nil, err
	}
	argsPipeR, argsPipeW, err := os.Pipe()
	if err != nil {
		_ = childStdinR.Close()
		_ = parentStdinW.Close()
		_ = parentStdoutR.Close()
		_ = childStdoutW.Close()
		return nil, err
	}
	var parentStderrR, childStderrW *os.File
	var stderrBuf *stdioStderrBuffer
	if spec.StderrLimit > 0 {
		parentStderrR, childStderrW, err = os.Pipe()
		if err != nil {
			_ = childStdinR.Close()
			_ = parentStdinW.Close()
			_ = parentStdoutR.Close()
			_ = childStdoutW.Close()
			_ = argsPipeR.Close()
			_ = argsPipeW.Close()
			return nil, err
		}
		stderrBuf = &stdioStderrBuffer{cap: spec.StderrLimit}
	}

	started := false
	childClosed := false
	closeChildEnds := func() {
		if childClosed {
			return
		}
		childClosed = true
		_ = childStdinR.Close()
		_ = childStdoutW.Close()
		_ = argsPipeR.Close()
		if childStderrW != nil {
			_ = childStderrW.Close()
		}
	}
	var stderrCloseOnce sync.Once
	closeStderr := func() {
		if parentStderrR != nil {
			stderrCloseOnce.Do(func() { _ = parentStderrR.Close() })
		}
	}
	defer func() {
		closeChildEnds()
		if !started {
			_ = parentStdinW.Close()
			_ = parentStdoutR.Close()
			_ = argsPipeW.Close()
			closeStderr()
		}
	}()

	cmd := exec.Command(execPath, execArgv[1:]...)
	cmd.Dir = spec.Dir
	cmd.Env = []string{} // Outer TCB (prlimit/bwrap) receives zero ambient env; payload env travels via --args 3.
	cmd.Stdin = childStdinR
	cmd.Stdout = childStdoutW
	if childStderrW != nil {
		cmd.Stderr = childStderrW
	}
	cmd.ExtraFiles = []*os.File{argsPipeR}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := runOnLinuxSpawnThread(cmd.Start); err != nil {
		return nil, err
	}
	closeChildEnds()

	pid := cmd.Process.Pid
	var stderrDone chan struct{}
	if parentStderrR != nil {
		stderrDone = make(chan struct{})
		go func() {
			defer close(stderrDone)
			defer closeStderr()
			_, _ = io.Copy(stderrBuf, parentStderrR)
		}()
	}

	killAndReap := func() (error, error) {
		sigErr := errors.Join(
			groupGone(syscall.Kill(-pid, syscall.SIGKILL)),
			groupGone(syscall.Kill(pid, syscall.SIGKILL)),
		)
		reapErr := cmd.Wait()
		closeStderr()
		if stderrDone != nil {
			<-stderrDone
		}
		return sigErr, reapErr
	}

	// Stream payload env over --args 3 with full write/close error accounting
	// before Start returns so no secret env bytes appear in /proc/<pid>/cmdline
	// and write errors are never silently dropped.
	if err := writeBwrapArgsFD(ctx, argsPipeW, argsPayload, func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}); err != nil {
		sigErr, reapErr := killAndReap()
		_, reapObsErr := classifyStdioReapErr(reapErr)
		return nil, errors.Join(err, sigErr, reapObsErr)
	}

	observeFn := newProcessExitObserver
	waitDelay := execWaitDelay
	var sigFn func(pid int, sig syscall.Signal) error
	if hooks != nil {
		if hooks.observe != nil {
			observeFn = hooks.observe
		}
		if hooks.waitDelay > 0 {
			waitDelay = hooks.waitDelay
		}
		sigFn = hooks.signal
	}

	observer, obsErr := observeFn(pid)
	if obsErr != nil {
		var sigErr, reapErr error
		if !errors.Is(obsErr, syscall.ECHILD) {
			sigErr, reapErr = killAndReap()
		} else {
			reapErr = cmd.Wait()
			closeStderr()
			if stderrDone != nil {
				<-stderrDone
			}
		}
		_, reapObsErr := classifyStdioReapErr(reapErr)
		return nil, errors.Join(fmt.Errorf("tools: observe stdio process exit: %w", obsErr), sigErr, reapObsErr)
	}

	started = true
	group := &processGroupGuard{pgid: pid, signal: sigFn}

	var waitOnce sync.Once
	var waitErr error
	waitFn := func() error {
		waitOnce.Do(func() {
			observeErr := observer.Wait()
			signalErr := group.seal(observeErr)
			if closeObsErr := observer.Close(); closeObsErr != nil {
				observeErr = errors.Join(observeErr, fmt.Errorf("close exit observer: %w", closeObsErr))
			}
			exitErr, reapObsErr := classifyStdioReapErr(cmd.Wait())
			observeErr = errors.Join(observeErr, reapObsErr)
			var stderrErr error
			if stderrDone != nil {
				t := time.NewTimer(waitDelay)
				select {
				case <-stderrDone:
					t.Stop()
				case <-t.C:
					closeStderr()
					<-stderrDone
					stderrErr = fmt.Errorf("tools: stdio stderr drain: %w", exec.ErrWaitDelay)
				}
			}
			waitErr = buildStdioWaitError(exitErr, observeErr, signalErr, stderrErr)
		})
		return waitErr
	}

	// On Linux Bubblewrap (--new-session --unshare-pid --die-with-parent),
	// graceful shutdown is Stdin EOF; Terminate triggers forced PID-namespace
	// teardown via group.kill(), matching the documented platform contract.
	return &StdioProcess{
		pid:       pid,
		stdin:     parentStdinW,
		stdout:    parentStdoutR,
		stderr:    stderrBuf,
		terminate: group.kill,
		kill:      group.kill,
		wait:      waitFn,
	}, nil
}
