//go:build unix

package tools

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kstruzzieri/go-llm/internal/testtemp"
)

// platformTestSetup makes the test process a clean native-sandbox parent. CI
// runners (observed: GitHub Actions on Linux) leak an inheritable descriptor
// into the test process, and both native backends' fail-closed descriptor
// audit (rejectInheritableFDs) would then refuse every spawn. Marking an
// inherited descriptor close-on-exec only changes what FUTURE children of
// this process inherit; the owner's use of its own copy is untouched.
// Production keeps the strict audit.
func platformTestSetup() {
	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	names, _ := f.Readdirnames(-1)
	_ = f.Close()
	for _, name := range names {
		if fd, err := strconv.Atoi(name); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
}

func TestInheritedFDAuditClosedExemptDescriptor(t *testing.T) {
	dir := t.TempDir()
	fd, err := syscall.Open(dir, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = syscall.Close(fd)
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(fd)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err = rejectInheritableFDs("test", dir, func(int) bool {
		_ = syscall.Close(fd)
		closed = true
		return true
	})
	if err != nil {
		t.Fatalf("audit of a closed exempt descriptor = %v, want no repair attempt", err)
	}
}

func TestInheritedFDAuditPreservesReusedDescriptor(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string) (fd int, replace func(targetFD int) func(), cleanup func())
	}{
		{
			name: "file replaced by different file",
			setup: func(t *testing.T, dir string) (int, func(int) func(), func()) {
				a := filepath.Join(dir, "a")
				b := filepath.Join(dir, "b")
				if err := os.WriteFile(a, []byte("a"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(b, []byte("b"), 0o600); err != nil {
					t.Fatal(err)
				}
				fd, err := syscall.Open(a, syscall.O_RDONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				replace := func(targetFD int) func() {
					rep, err := syscall.Open(b, syscall.O_RDONLY, 0)
					if err != nil {
						t.Fatalf("open replacement file: %v", err)
					}
					// Dup2 atomically closes targetFD and installs rep at targetFD
					// with FD_CLOEXEC clear, deterministically modeling close-and-reuse.
					if err := unix.Dup2(rep, targetFD); err != nil {
						_ = syscall.Close(rep)
						t.Fatalf("dup2 replacement file: %v", err)
					}
					_ = syscall.Close(rep)
					return func() {}
				}
				return fd, replace, func() { _ = syscall.Close(fd) }
			},
		},
		{
			name: "pipe replaced by new pipe",
			setup: func(t *testing.T, _ string) (int, func(int) func(), func()) {
				var p1 [2]int
				if err := syscall.Pipe(p1[:]); err != nil {
					t.Fatal(err)
				}
				replace := func(targetFD int) func() {
					var p2 [2]int
					if err := syscall.Pipe(p2[:]); err != nil {
						t.Fatalf("replacement pipe: %v", err)
					}
					if err := unix.Dup2(p2[0], targetFD); err != nil {
						_ = syscall.Close(p2[0])
						_ = syscall.Close(p2[1])
						t.Fatalf("dup2 replacement pipe: %v", err)
					}
					_ = syscall.Close(p2[0])
					return func() { _ = syscall.Close(p2[1]) }
				}
				return p1[0], replace, func() {
					_ = syscall.Close(p1[0])
					_ = syscall.Close(p1[1])
				}
			},
		},
		{
			name: "file reopened with different status flags",
			setup: func(t *testing.T, dir string) (int, func(int) func(), func()) {
				a := filepath.Join(dir, "same")
				if err := os.WriteFile(a, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				fd, err := syscall.Open(a, syscall.O_RDONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				replace := func(targetFD int) func() {
					rep, err := syscall.Open(a, syscall.O_RDWR, 0)
					if err != nil {
						t.Fatalf("reopen same file O_RDWR: %v", err)
					}
					if err := unix.Dup2(rep, targetFD); err != nil {
						_ = syscall.Close(rep)
						t.Fatalf("dup2 reopened file: %v", err)
					}
					_ = syscall.Close(rep)
					return func() {}
				}
				return fd, replace, func() { _ = syscall.Close(fd) }
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			fdDir := t.TempDir()
			fd, replace, cleanup := tc.setup(t, workDir)
			defer cleanup()

			if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(fd)), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			var extraCleanup func()
			err := rejectInheritableFDs("test", fdDir, func(int) bool {
				extraCleanup = replace(fd)
				return true
			})
			if extraCleanup != nil {
				defer extraCleanup()
			}
			if err != nil {
				t.Fatalf("audit with child-side descriptor exclusion = %v, want no parent repair", err)
			}
			flags, ferr := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if ferr != nil {
				t.Fatalf("F_GETFD on replacement fd %d: %v", fd, ferr)
			}
			if flags&unix.FD_CLOEXEC != 0 {
				t.Fatalf("replacement fd %d was mutated to FD_CLOEXEC (flags=%#x)", fd, flags)
			}
		})
	}
}

func TestInheritedFDAuditExemptionAndRefusal(t *testing.T) {
	t.Run("exempt descriptor is unchanged", func(t *testing.T) {
		fdDir := t.TempDir()
		f := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		fd, err := syscall.Open(f, syscall.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = syscall.Close(fd) }()
		if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(fd)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := rejectInheritableFDs("test", fdDir, func(int) bool { return true }); err != nil {
			t.Fatalf("exempt fd was refused: %v", err)
		}
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		if err != nil {
			t.Fatal(err)
		}
		if flags != 0 {
			t.Fatalf("exempt fd %d flags = %#x, want unchanged flags", fd, flags)
		}
	})

	for _, tc := range []struct {
		name string
		may  func(int) bool
	}{
		{name: "nil callback (bwrap)", may: nil},
		{name: "callback denies (seatbelt)", may: func(int) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fdDir := t.TempDir()
			f := filepath.Join(t.TempDir(), "target")
			if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
				t.Fatal(err)
			}
			fd, err := syscall.Open(f, syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = syscall.Close(fd) }()
			if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(fd)), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			err = rejectInheritableFDs("test", fdDir, tc.may)
			if err == nil || !strings.Contains(err.Error(), "refuses to spawn with inheritable host fd") {
				t.Fatalf("err = %v, want standard refusal", err)
			}
			flags, ferr := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if ferr != nil {
				t.Fatal(ferr)
			}
			if flags&unix.FD_CLOEXEC != 0 {
				t.Fatalf("refused fd %d was unexpectedly marked FD_CLOEXEC", fd)
			}
		})
	}
}

// TestInheritedFDAuditConcurrentForkLockNoDeadlock proves that calling
// maySkip outside syscall.ForkLock (when maySkip itself takes
// ForkLock.RLock, as Darwin's kernelControlID does) cannot deadlock against
// concurrent ForkLock.Lock writers (os/exec, nativeCmd.Start) or os.Pipe.
func TestInheritedFDAuditConcurrentForkLockNoDeadlock(t *testing.T) {
	fdDir := t.TempDir()
	f := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(f, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(fd)), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	// Writer contention on syscall.ForkLock.Lock (models concurrent spawn).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				syscall.ForkLock.Lock()
				runtime.Gosched()
				syscall.ForkLock.Unlock()
			}
		}
	}()
	// Concurrent os.Pipe (models ForkLock.RLock holders creating CLOEXEC fds).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				r, w, err := os.Pipe()
				if err == nil {
					_ = r.Close()
					_ = w.Close()
				}
			}
		}
	}()

	done := make(chan error, 1)
	calls := 0
	go func() {
		for range 40 {
			// The audit leaves FD_CLOEXEC clear, so every iteration exercises
			// maySkip's ForkLock.RLock as kernelControlID does.
			err := rejectInheritableFDs("test", fdDir, func(int) bool {
				calls++
				syscall.ForkLock.RLock()
				runtime.Gosched()
				syscall.ForkLock.RUnlock()
				return true
			})
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("concurrent audit failed: %v", err)
		}
		if calls != 40 {
			t.Errorf("concurrent audit callback calls = %d, want 40", calls)
		}
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags != 0 {
			t.Errorf("F_GETFD(%d) after concurrent audit = %d, %v; want unchanged flags", fd, flags, err)
		}
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatal("deadlock in rejectInheritableFDs under ForkLock contention")
	}
}

// TestMain doubles as a hermetic helper binary: when invoked with the sentinel first
// arg, it behaves as the child process the runner spawns, then exits.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__golem_exec_helper__" {
		os.Exit(helperMain(os.Args[2:]))
	}
	platformTestSetup()
	removeTemp := testtemp.Use()
	code := m.Run()
	removeTemp()
	os.Exit(code)
}

// helperMain handles hermetic helper sub-commands:
//
//	["echo", args...]              -> print args to stdout
//	["errto", args...]             -> print args to stderr
//	["fail"]                       -> exit with code 3
//	["lines", <n>]                 -> print n lines of 999 'x' and a newline
//	["dumpenv"]                    -> print env, one key=value per line
//	["sleep"]                      -> sleep 30s (plain sleeper, e.g. for timeout tests)
//	["groupkill", <pidfile>]       -> spawn a grandchild justsleep, write its PID to
//	                                  <pidfile>, then sleep 30s; used to verify that
//	                                  a group-kill reaps the grandchild too
//	["justsleep"]                  -> sleep 30s (grandchild target for groupkill test)
//	["stdinprobe"]                 -> read stdin to EOF, print "stdin:<bytes>"
//	["bothstreams"]                -> print "out-stream" to stdout, "err-stream" to stderr
//	["orphanleave", <pidfile>]     -> spawn a same-group justsleep grandchild with
//	                                  detached stdio (pipes released), write its PID
//	                                  to <pidfile>, exit 0 immediately
//	["holdpipeescape", <pidfile>]  -> same, but the pipe holder escapes via setsid
//	["dial", <network>, <addr>]    -> connect over tcp, or send one udp datagram,
//	                                  to addr; exit 1 on any failure
//
// Any other mode goes to platformHelperMain (darwin: helper_darwin_test.go).
func helperMain(args []string) int {
	if len(args) == 0 {
		return 0
	}
	switch args[0] {
	case "echo":
		_, _ = fmt.Fprintln(os.Stdout, strings.Join(args[1:], " "))
		return 0
	case "errto":
		_, _ = fmt.Fprintln(os.Stderr, strings.Join(args[1:], " "))
		return 0
	case "fail":
		return 3
	case "lines":
		n, _ := strconv.Atoi(args[1])
		line := strings.Repeat("x", 999) + "\n"
		for i := 0; i < n; i++ {
			_, _ = fmt.Fprint(os.Stdout, line)
		}
		return 0
	case "dumpenv":
		for _, e := range os.Environ() {
			_, _ = fmt.Fprintln(os.Stdout, e)
		}
		return 0
	case "sleep":
		time.Sleep(30 * time.Second)
		return 0
	case "groupkill":
		if len(args) < 2 {
			_, _ = fmt.Fprintln(os.Stderr, "groupkill: missing pidfile argument")
			return 1
		}
		pidfile := args[1]
		// Spawn a grandchild that will sleep in the same process group; a
		// group-kill of this process's group must also terminate it.
		self, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "groupkill: os.Executable:", err)
			return 1
		}
		child := exec.Command(self, "__golem_exec_helper__", "justsleep")
		// Explicitly do NOT set Setpgid on the grandchild so it stays in the
		// same process group as this helper and the group-kill from the runner
		// will reach it.
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "groupkill: child.Start:", err)
			return 1
		}
		// Write grandchild PID to the pidfile so the test can read it.
		if err := os.WriteFile(pidfile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "groupkill: WriteFile:", err)
			_ = child.Process.Kill()
			return 1
		}
		// Block until killed (along with the grandchild) by a group-kill.
		time.Sleep(30 * time.Second)
		return 0
	case "justsleep":
		// Grandchild target: just sleep; meant to be killed by a group SIGKILL.
		time.Sleep(30 * time.Second)
		return 0
	case "stdinprobe":
		// Reads stdin to EOF and reports the byte count; proves the nil-stdin
		// contract (os/exec wires /dev/null, so this sees immediate EOF).
		n, err := io.Copy(io.Discard, os.Stdin)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "stdinprobe:", err)
			return 1
		}
		_, _ = fmt.Fprintf(os.Stdout, "stdin:%d\n", n)
		return 0
	case "bothstreams":
		_, _ = fmt.Fprintln(os.Stdout, "out-stream")
		_, _ = fmt.Fprintln(os.Stderr, "err-stream")
		return 0
	case "orphanleave":
		// Natural-leader-exit fixture: spawn a same-group child whose stdio is
		// detached (nil Stdout/Stderr -> /dev/null, so the inherited pipes are
		// released), write its PID to the pidfile, and exit 0 immediately. The
		// child outlives this leader; only a residual group kill can reap it.
		if len(args) < 2 {
			_, _ = fmt.Fprintln(os.Stderr, "orphanleave: missing pidfile argument")
			return 1
		}
		self, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "orphanleave: os.Executable:", err)
			return 1
		}
		child := exec.Command(self, "__golem_exec_helper__", "justsleep")
		// No Setpgid: the child stays in this leader's process group.
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "orphanleave: child.Start:", err)
			return 1
		}
		if err := os.WriteFile(args[1], []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "orphanleave: WriteFile:", err)
			_ = child.Process.Kill()
			return 1
		}
		return 0
	case "holdpipeescape":
		if len(args) < 2 {
			_, _ = fmt.Fprintln(os.Stderr, "holdpipeescape: missing pidfile argument")
			return 1
		}
		self, err := os.Executable()
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "holdpipeescape: os.Executable:", err)
			return 1
		}
		child := exec.Command(self, "__golem_exec_helper__", "justsleep")
		child.Stdout = os.Stdout
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "holdpipeescape: child.Start:", err)
			return 1
		}
		if err := os.WriteFile(args[1], []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "holdpipeescape: WriteFile:", err)
			_ = child.Process.Kill()
			return 1
		}
		return 0
	case "dial":
		conn, err := net.DialTimeout(args[1], args[2], 3*time.Second)
		if err == nil {
			_, err = conn.Write([]byte("ping"))
			_ = conn.Close()
		}
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, "dial:", err)
			return 1
		}
		return 0
	}
	if code, handled := platformHelperMain(args); handled {
		return code
	}
	return 0
}

// spawnerCase names one spawner the unix runner and starter suites drive.
type spawnerCase struct {
	name  string
	spawn spawnFunc
}

// spawnerCases is os/exec (the zero value) plus this platform's other
// spawners: darwin adds nativeSpawn (helper_darwin_test.go).
func spawnerCases() []spawnerCase {
	return append([]spawnerCase{{"osexec", nil}}, platformSpawnerCases()...)
}

func helperSpec(t *testing.T, args ...string) execSpec {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{self, "__golem_exec_helper__"}, args...)
	return execSpec{Path: self, Argv: argv, Dir: t.TempDir(), Env: []string{"PATH=/usr/bin:/bin"}, Screen: testScreen()}
}

func TestUnixRunnerEchoAndExit(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			r := unixRunner{spawn: sc.spawn}
			res, err := r.Run(context.Background(), helperSpec(t, "echo", "hello", "world"))
			if err != nil {
				t.Fatal(err)
			}
			if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "hello world") {
				t.Errorf("exit=%d stdout=%q", res.ExitCode, res.Stdout)
			}
		})
	}
}

func TestUnixRunnerNonZeroExit(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			r := unixRunner{spawn: sc.spawn}
			res, err := r.Run(context.Background(), helperSpec(t, "fail"))
			if err != nil {
				t.Fatalf("non-zero exit must not be a runner error: %v", err)
			}
			if res.ExitCode != 3 {
				t.Errorf("exit = %d, want 3", res.ExitCode)
			}
		})
	}
}

func TestUnixRunnerTimeoutKills(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			r := unixRunner{spawn: sc.spawn}
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			res, err := r.Run(ctx, helperSpec(t, "sleep", "30"))
			if err == nil {
				t.Fatal("want timeout error")
			}
			if !res.TimedOut {
				t.Error("want TimedOut=true")
			}
			if time.Since(start) > 10*time.Second {
				t.Error("kill did not take effect promptly")
			}
		})
	}
}

func TestUnixRunnerEnvIsolation(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			r := unixRunner{spawn: sc.spawn}
			spec := helperSpec(t, "dumpenv")
			spec.Env = []string{"PATH=/usr/bin:/bin", "HOME=/home/x"}
			res, err := r.Run(context.Background(), spec)
			if err != nil {
				t.Fatal(err)
			}
			dump := string(res.Stdout)
			if !strings.Contains(dump, "HOME=/home/x") || !strings.Contains(dump, "PATH=") {
				t.Errorf("allowlisted vars missing:\n%s", dump)
			}
			if strings.Contains(dump, "__golem_exec_helper__") {
				t.Error("sentinel leaked into env (should be argv only)")
			}
		})
	}
}

func TestUnixRunnerOutputCap(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			r := unixRunner{spawn: sc.spawn}
			// 40 lines of 1000 bytes: over the cap, each line short enough to screen.
			res, err := r.Run(context.Background(), helperSpec(t, "lines", "40"))
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Stdout) > execStdoutCap || !res.StdoutTruncated {
				t.Errorf("len=%d truncated=%v want <=%d and truncated", len(res.Stdout), res.StdoutTruncated, execStdoutCap)
			}
		})
	}
}

// fixtureDeadline delivers DeadlineExceeded on demand so helper startup time
// cannot consume the timeout under test. The public run_command test also
// exercises a real timer.
func fixtureDeadline(t *testing.T) (context.Context, func()) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(context.Canceled) })
	return fixtureDeadlineContext{ctx}, func() { cancel(context.DeadlineExceeded) }
}

type fixtureDeadlineContext struct{ context.Context }

func (c fixtureDeadlineContext) Err() error { return context.Cause(c.Context) }

// TestUnixRunnerGroupKillReapsChild verifies that the Setpgid + group-kill machinery
// in unixRunner actually reaps grandchildren that share the leader's process group,
// not just the leader itself.
func TestUnixRunnerGroupKillReapsChild(t *testing.T) {
	for _, sc := range spawnerCases() {
		t.Run(sc.name, func(t *testing.T) {
			pidfile := t.TempDir() + "/grandchild.pid"

			r := unixRunner{spawn: sc.spawn}
			ctx, expire := fixtureDeadline(t)
			spec := helperSpec(t, "groupkill", pidfile)

			// Run the "groupkill" helper in the background so we can poll the pidfile
			// while it runs.
			type result struct {
				res execResult
				err error
			}
			done := make(chan result, 1)
			go func() {
				res, err := r.Run(ctx, spec)
				done <- result{res, err}
			}()

			// Poll for the pidfile (written by the helper after the grandchild starts).
			var grandchildPID int
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				data, err := os.ReadFile(pidfile)
				if err == nil && len(data) > 0 {
					pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
					if parseErr == nil && pid > 0 {
						grandchildPID = pid
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			if grandchildPID == 0 {
				t.Fatal("timed out waiting for grandchild pidfile to appear")
			}

			expire()
			r2 := <-done
			if !r2.res.TimedOut {
				t.Errorf("want TimedOut=true, got TimedOut=%v err=%v", r2.res.TimedOut, r2.err)
			}

			// Poll up to 5s confirming the grandchild is gone (SIGKILL to group must have
			// reached it). A zombie counts as gone; see processGone.
			if !waitProcessGone(grandchildPID) {
				t.Errorf("grandchild pid %d still alive after group-kill", grandchildPID)
			}
		})
	}
}
