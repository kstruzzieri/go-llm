//go:build darwin

package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func (b *seatbeltBackend) startStdio(ctx context.Context, rootIdentity os.FileInfo, spec StdioProcessSpec) (*StdioProcess, error) {
	if spec.WorkspaceRoot == "" || !posixCleanAbs(spec.WorkspaceRoot) || seatbeltBroadRoot(spec.WorkspaceRoot) {
		return nil, fmt.Errorf("tools: seatbelt workspace root %q must be a canonical non-root path", spec.WorkspaceRoot)
	}
	for _, root := range b.roots {
		if pathCovers(root, spec.WorkspaceRoot) || pathCovers(spec.WorkspaceRoot, root) {
			return nil, fmt.Errorf("tools: seatbelt declared root %q overlaps the workspace root %q", root, spec.WorkspaceRoot)
		}
	}

	// Pin the workspace first (O_NOFOLLOW | O_CLOEXEC) and verify identity
	// against the launcher's frozen root before touching anything under it.
	// The read-only stdio launcher runs no post-run git check, so the pin is
	// released when Start returns (never held open for the child's lifetime).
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
		return nil, errSeatbeltWorkspaceMoved
	}
	if err := verifyStdioWorkingDir(spec.Dir, spec.WorkspaceRoot); err != nil {
		return nil, err
	}

	canonBase, canonTemp, cleanup, err := createSeatbeltPrivateTemp(b.tempBase)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*StdioProcess, error) {
		return nil, withCleanupNote(err, cleanupNote(cleanup()))
	}

	canonExe, exeInfo, err := resolveSeatbeltExe(spec.Path, spec.ExeIdentity)
	if err != nil {
		return fail(err)
	}
	if !exeInfo.Mode().IsRegular() {
		return fail(fmt.Errorf("tools: seatbelt executable %q resolves to a non-regular file", spec.Path))
	}
	if !isExecutableFile(exeInfo) {
		return fail(fmt.Errorf("tools: seatbelt executable %q: %w", spec.Path, errNotExecutable))
	}

	env, err := mergeStdioEnv(spec.Env, b.toolchain, canonTemp)
	if err != nil {
		return fail(err)
	}

	readRoots, ancestors, libs, err := b.seatbeltReadSurface(
		ctx, spec.Path, canonExe, spec.ExeIdentity, spec.WorkspaceRoot, pinInfo, canonBase, canonTemp,
	)
	if err != nil {
		return fail(err)
	}
	policy := seatbeltPolicy{
		workspaceRoot:     spec.WorkspaceRoot,
		tempRoot:          canonTemp,
		exePath:           canonExe,
		systemReadRoots:   readRoots,
		metadataAncestors: ancestors,
		allowNetwork:      b.allowNetwork,
		workspaceReadOnly: true,
	}
	profile, err := buildSeatbeltProfile(policy)
	if err != nil {
		return fail(err)
	}
	launchArgv := func(prof string) []string {
		return append([]string{b.execPath, "-p", prof, spec.Path}, spec.Argv[1:]...)
	}
	profile, layout.admitted = seatbeltApplyLibraries(policy, profile, ancestors, libs, launchArgv, env)

	if err := seatbeltRejectInheritableFDs(); err != nil {
		return fail(err)
	}
	if b.beforeLaunch != nil {
		b.beforeLaunch()
	}
	if err := admissionCheck(ctx, layout); err != nil {
		return fail(err)
	}
	layout.admitted = nil

	proc, err := startNativeStdioDarwin(b.execPath, launchArgv(profile), spec.Dir, env, spec.StderrLimit, cleanup, nil)
	if err != nil {
		return fail(err)
	}
	return proc, nil
}

// dupChildFDAboveStdio moves a child pipe descriptor above fd 2 when the host
// process had stdin/stdout/stderr closed, preventing posix_spawn_file_actions
// dup2(childFD, 0/1/2) from clobbering another child descriptor before it is
// duplicated. Calling f.Fd() puts the pipe end in blocking mode for the child.
func dupChildFDAboveStdio(f *os.File) (*os.File, int32, error) {
	fd := int(f.Fd())
	if fd > 2 {
		return f, int32(fd), nil
	}
	syscall.ForkLock.RLock()
	high, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 3)
	syscall.ForkLock.RUnlock()
	if err != nil {
		return f, -1, fmt.Errorf("tools: dup child stdio fd above 2: %w", err)
	}
	_ = f.Close()
	nf := os.NewFile(uintptr(high), f.Name())
	return nf, int32(nf.Fd()), nil
}

type darwinStdioHooks struct {
	observe   func(pid int) (processExitObserver, error)
	signal    func(pid int, sig syscall.Signal) error
	waitDelay time.Duration
}

// startNativeStdioDarwin spawns an interactive stdio process via posix_spawn
// with bidirectional stdin/stdout pipes, optional launcher-owned bounded
// stderr pipe, null Mach bootstrap/exception ports, empty registered-port
// table, POSIX_SPAWN_CLOEXEC_DEFAULT, low-FD guards, and process-group
// isolation. All pipes and file actions are created BEFORE taking
// syscall.ForkLock.
func startNativeStdioDarwin(
	path string,
	argv []string,
	dir string,
	env []string,
	stderrLimit int,
	onReap func() error,
	hooks *darwinStdioHooks,
) (*StdioProcess, error) {
	p, argvp, envp, dirp, err := spawnStrings(path, argv, env, dir)
	if err != nil {
		return nil, &os.PathError{Op: "fork/exec", Path: path, Err: err}
	}
	devNull, err := syscall.BytePtrFromString(os.DevNull)
	if err != nil {
		return nil, err
	}

	var attr, fa uintptr
	if rc := posixSpawnattrInit(&attr); rc != 0 {
		return nil, spawnErr("posix_spawnattr_init", rc)
	}
	defer posixSpawnattrDestroy(&attr)
	if rc := posixSpawnFileActionsInit(&fa); rc != 0 {
		return nil, spawnErr("posix_spawn_file_actions_init", rc)
	}
	defer posixSpawnFileActionsDestroy(&fa)

	// Create all pipes BEFORE syscall.ForkLock.Lock() because os.Pipe takes
	// ForkLock.RLock. Never call .Fd() on parent ends so they stay non-blocking
	// in Go's netpoller.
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
	var parentStderrR, childStderrW *os.File
	var stderrBuf *stdioStderrBuffer
	if stderrLimit > 0 {
		parentStderrR, childStderrW, err = os.Pipe()
		if err != nil {
			_ = childStdinR.Close()
			_ = parentStdinW.Close()
			_ = parentStdoutR.Close()
			_ = childStdoutW.Close()
			return nil, err
		}
		stderrBuf = &stdioStderrBuffer{cap: stderrLimit}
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
		if childStderrW != nil {
			_ = childStderrW.Close()
		}
	}
	defer func() {
		closeChildEnds()
		if !started {
			_ = parentStdinW.Close()
			_ = parentStdoutR.Close()
			if parentStderrR != nil {
				_ = parentStderrR.Close()
			}
		}
	}()

	// Move any child pipe end at fd 0..2 to >=3 before adding dup2 file actions
	// so dup2(childFD, 0/1/2) can never overwrite another child pipe end.
	var stdinFD, stdoutFD, stderrFD int32
	childStdinR, stdinFD, err = dupChildFDAboveStdio(childStdinR)
	if err != nil {
		return nil, err
	}
	childStdoutW, stdoutFD, err = dupChildFDAboveStdio(childStdoutW)
	if err != nil {
		return nil, err
	}
	if childStderrW != nil {
		childStderrW, stderrFD, err = dupChildFDAboveStdio(childStderrW)
		if err != nil {
			return nil, err
		}
	}

	err = errors.Join(
		initSeatbeltSpawnAttr(&attr),
		spawnErr("posix_spawn_file_actions_adddup2", posixSpawnFileActionsAdddup2(&fa, stdinFD, 0)),
		spawnErr("posix_spawn_file_actions_adddup2", posixSpawnFileActionsAdddup2(&fa, stdoutFD, 1)),
	)
	if err != nil {
		return nil, err
	}
	if childStderrW != nil {
		if err := spawnErr("posix_spawn_file_actions_adddup2", posixSpawnFileActionsAdddup2(&fa, stderrFD, 2)); err != nil {
			return nil, err
		}
	} else {
		if err := spawnErr("posix_spawn_file_actions_addopen", posixSpawnFileActionsAddopen(&fa, 2, devNull, syscall.O_WRONLY, 0)); err != nil {
			return nil, err
		}
	}
	if dirp != nil {
		if err := spawnErr("posix_spawn_file_actions_addchdir_np", posixSpawnFileActionsAddchdirNp(&fa, dirp)); err != nil {
			return nil, err
		}
	}

	var pid, rc int32
	err = func() error {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()
		if err := registeredPortsGuard(); err != nil {
			return err
		}
		rc = posixSpawn(&pid, p, &fa, &attr, &argvp[0], &envp[0])
		return nil
	}()
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		return nil, &os.PathError{Op: "fork/exec", Path: path, Err: syscall.Errno(rc)}
	}
	closeChildEnds()

	osProc, _ := os.FindProcess(int(pid))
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

	var stderrCloseOnce sync.Once
	closeStderr := func() {
		if parentStderrR != nil {
			stderrCloseOnce.Do(func() { _ = parentStderrR.Close() })
		}
	}
	var stderrDone chan struct{}
	if parentStderrR != nil {
		stderrDone = make(chan struct{})
		go func() {
			defer close(stderrDone)
			defer closeStderr()
			_, _ = io.Copy(stderrBuf, parentStderrR)
		}()
	}

	observer, obsErr := observeFn(int(pid))
	if obsErr != nil {
		var sigErr error
		if !errors.Is(obsErr, syscall.ECHILD) {
			sigErr = errors.Join(
				groupGone(syscall.Kill(-int(pid), syscall.SIGKILL)),
				groupGone(syscall.Kill(int(pid), syscall.SIGKILL)),
			)
		}
		_, reapErr := osProc.Wait()
		closeStderr()
		if stderrDone != nil {
			<-stderrDone
		}
		return nil, errors.Join(fmt.Errorf("tools: observe stdio process exit: %w", obsErr), sigErr, reapErr)
	}

	started = true
	group := &processGroupGuard{pgid: int(pid), signal: sigFn}

	var waitOnce sync.Once
	var waitErr error
	waitFn := func() error {
		waitOnce.Do(func() {
			observeErr := observer.Wait()
			signalErr := group.seal(observeErr)
			if closeObsErr := observer.Close(); closeObsErr != nil {
				observeErr = errors.Join(observeErr, fmt.Errorf("close exit observer: %w", closeObsErr))
			}
			var exitErr error
			state, reapErr := osProc.Wait()
			if reapErr != nil {
				_, reapObsErr := classifyStdioReapErr(reapErr)
				observeErr = errors.Join(observeErr, reapObsErr)
			} else if state != nil && !state.Success() {
				exitErr = &exec.ExitError{ProcessState: state}
			}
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
			var cleanErr error
			if onReap != nil {
				cleanErr = onReap()
			}
			waitErr = buildStdioWaitError(exitErr, observeErr, signalErr, errors.Join(stderrErr, cleanErr))
		})
		return waitErr
	}

	return &StdioProcess{
		pid:       int(pid),
		stdin:     parentStdinW,
		stdout:    parentStdoutR,
		stderr:    stderrBuf,
		terminate: group.terminate,
		kill:      group.kill,
		wait:      waitFn,
	}, nil
}
