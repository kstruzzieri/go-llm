package sqlitetest

import (
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// mountnsHelperEnv selects the helper role of a test in this file when the
// test runs itself again as a child process.
const mountnsHelperEnv = "GO_LLM_SQLITETEST_MOUNTNS_HELPER"

// helperModeEnv sets how the A2 helper of
// TestA2SkipsWholeTestWhenMountsAreRefused, in one run of it, finds its
// namespaced start, injected so that no run depends on what the host allows.
// "mounts-denied" starts the child without new namespaces and has it read
// its own mount namespace as another, so its proof holds and it reaches the
// mount probe; "mounts-denied-unrequired" is that with RequireA2Env cleared
// for the child alone; "eperm" and "enospc" refuse the start (a host that
// denies CLONE_NEWUSER, a namespace limit reached); "crash" exits with
// status 3 before anything. mount always fails with EPERM, as in an
// unprivileged user namespace under AppArmor's restriction, so nothing is
// ever mounted. helperPlanEnv gives that test the mode of each of its helper
// runs in order, separated by commas; an empty entry keeps the row's own.
const (
	helperModeEnv = "GO_LLM_SQLITETEST_HELPER_MODE"
	helperPlanEnv = "GO_LLM_SQLITETEST_HELPER_PLAN"
)

// refusedStart stands in for runChild where the namespaced start is refused:
// it starts nothing and returns errno, as a refused clone does.
func refusedStart(errno syscall.Errno) func(*exec.Cmd) ([]byte, error) {
	return func(cmd *exec.Cmd) ([]byte, error) {
		return nil, &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: errno}
	}
}

// fileFlags is the file status flags (F_GETFL) of descriptor fd.
func fileFlags(t *testing.T, fd uintptr) uintptr {
	t.Helper()
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETFL, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	return flags
}

// TestA2ChildRefusesWithoutOwnNamespace is the fail-closed half of A2's
// isolation (#891): a process that finds mountNSEnv set but was not given a
// mount namespace of its own never mounts, whatever the value says, and
// never touches a descriptor that is not its proof. Each row runs
// InMountNamespace's and EnterBindMountAlias's child path in a child process
// started with no new namespace and mountNSEnv in its environment, as an
// inherited or stale value would be, and with mount replaced by a recorder,
// so nothing is mounted even when the check is broken.
//
// Refusing rows (FAIL, "A2 refuses to mount"): everything a real parent
// passes, so only the comparison with the child's own namespace refuses; the
// value without the descriptor (where the Go runtime keeps its cgroup file at
// 3, refused unread); a proof that does not repeat the nonce; a proof naming
// no mount namespace; a foreign pipe with queued bytes and a foreign file,
// each of which keeps its bytes, offset and flags; the value format of fix
// round 2. Denied rows: the real proof, with the read of the descriptor's
// link, of the proof, or of this process's namespace denied, as AppArmor's
// restricted user namespaces deny reads: SKIP at the test's top level, and
// FAIL naming the reason under RequireA2Env=1. Named mutations: drop the
// check in requireOwnMountNamespace (every row calls mount); read or set
// flags on descriptor 3 before its identity check (the foreign rows lose
// bytes, offset or flags); fail a denied read instead of skipping it.
func TestA2ChildRefusesWithoutOwnNamespace(t *testing.T) {
	if role := os.Getenv(mountnsHelperEnv); strings.HasPrefix(role, "refusal") {
		mount = func(source, target, _ string, _ uintptr, _ string) error {
			fmt.Printf("A2 MOUNT CALLED: %q on %q\n", source, target)
			return nil
		}
		deny := func(denied string, errno syscall.Errno) {
			readlink = func(path string) (string, error) {
				if path == denied {
					return "", &os.PathError{Op: "readlink", Path: path, Err: errno}
				}
				return os.Readlink(path)
			}
		}
		switch role {
		case "refusal-deny-fd":
			deny("/proc/self/fd/3", syscall.EACCES)
		case "refusal-deny-proof":
			readFD = func(int, []byte) (int, error) { return 0, syscall.EACCES }
		case "refusal-deny-self":
			deny("/proc/self/ns/mnt", syscall.EPERM)
		}
		if InMountNamespace(t) {
			EnterBindMountAlias(t)
		}
		t.Fatal("the A2 child path returned without refusing")
	}
	name := t.Name()
	self, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	nonce := rand.Text()
	// proofFor is a proof pipe holding text, and the mountNSEnv value naming
	// nonce and that pipe.
	proofFor := func(t *testing.T, text string) ([]*os.File, string) {
		r, marker, err := proofPipe(nonce, text)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return []*os.File{r}, strings.TrimPrefix(marker, mountNSEnv+"=")
	}
	real := func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
		files, marker := proofFor(t, nonce+" "+self)
		return files, marker, nil
	}
	foreignPipe := func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.Close(), w.Close() })
		const queued = "bytes the pipe's owner still needs"
		if _, err := io.WriteString(w, queued); err != nil {
			t.Fatal(err)
		}
		// Fd leaves the pipe blocking, as the child gets it, and does so again
		// on every call: read the flags afterwards through this fd, not Fd.
		fd := r.Fd()
		flags := fileFlags(t, fd)
		_, marker := proofFor(t, nonce+" "+self)
		return []*os.File{r}, marker, func(t *testing.T) {
			if got := fileFlags(t, fd); got != flags {
				t.Errorf("the foreign pipe's flags are %#x after the child, want %#x", got, flags)
			}
			_ = w.Close()
			if got, err := io.ReadAll(r); err != nil || string(got) != queued {
				t.Errorf("the foreign pipe holds %q (%v) after the child, want %q", got, err, queued)
			}
		}
	}
	foreignFile := func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
		f, err := os.CreateTemp(t.TempDir(), "foreign")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if _, err := f.WriteString(nonce + " " + self); err != nil {
			t.Fatal(err)
		}
		const offset = 5
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		fd := f.Fd()
		flags := fileFlags(t, fd)
		_, marker := proofFor(t, nonce+" "+self)
		return []*os.File{f}, marker, func(t *testing.T) {
			if got := fileFlags(t, fd); got != flags {
				t.Errorf("the foreign file's flags are %#x after the child, want %#x", got, flags)
			}
			if got, err := f.Seek(0, io.SeekCurrent); err != nil || got != offset {
				t.Errorf("the foreign file's offset is %d (%v) after the child, want %d", got, err, offset)
			}
		}
	}
	for _, tc := range []struct {
		name, role, require string
		setup               func(*testing.T) ([]*os.File, string, func(*testing.T))
		want, reason        string
	}{
		{"a real parent's value and proof", "refusal", "", real, "FAIL", "A2 refuses to mount: this process shares mount namespace"},
		{"the value without the descriptor", "refusal", "", func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
			_, marker := proofFor(t, nonce+" "+self)
			return nil, marker, nil
		}, "FAIL", "A2 refuses to mount: read descriptor 3"},
		{"a proof with another nonce", "refusal", "", func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
			files, marker := proofFor(t, rand.Text()+" "+self)
			return files, marker, nil
		}, "FAIL", "A2 refuses to mount: descriptor 3 does not carry the nonce"},
		{"a proof naming no mount namespace", "refusal", "", func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
			files, marker := proofFor(t, nonce+" net:[1]")
			return files, marker, nil
		}, "FAIL", "not a mount namespace"},
		{"a foreign pipe with queued bytes", "refusal", "", foreignPipe, "FAIL", "not the proof's pipe:["},
		{"a foreign file holding the proof", "refusal", "", foreignFile, "FAIL", "not the proof's pipe:["},
		{"the value of fix round 2 (a bare nonce)", "refusal", "", func(t *testing.T) ([]*os.File, string, func(*testing.T)) {
			files, _ := proofFor(t, nonce+" "+self)
			return files, nonce, nil
		}, "FAIL", "does not name a nonce and the proof's pipe"},
		{"the descriptor's link read denied", "refusal-deny-fd", "", real, "SKIP", "A2 cannot read its isolation proof (descriptor 3: readlink /proc/self/fd/3: permission denied)"},
		{"the proof's read denied", "refusal-deny-proof", "", real, "SKIP", "A2 cannot read its isolation proof (descriptor 3: permission denied)"},
		{"this process's namespace read denied", "refusal-deny-self", "", real, "SKIP", "A2 cannot read its isolation proof (this process's mount namespace: readlink /proc/self/ns/mnt: operation not permitted)"},
		{"the proof's read denied, required", "refusal-deny-proof", "1", real, "FAIL", RequireA2Env + "=1, but the A2 harness cannot run here: A2 cannot read its isolation proof (descriptor 3: permission denied)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, marker, after := tc.setup(t)
			out, err := runSelf(t, name, files, mountnsHelperEnv+"="+tc.role, mountNSEnv+"="+marker, RequireA2Env+"="+tc.require)
			if strings.Contains(out, "A2 MOUNT CALLED") {
				t.Fatalf("%s=%q: the child called mount:\n%s", mountNSEnv, marker, out)
			}
			wantOutcome(t, out, err, name, tc.want, tc.reason)
			if after != nil {
				after(t)
			}
		})
	}
}

// TestA2SkipsWholeTestWhenMountsAreRefused shows that a namespace which
// refuses mounts skips an A2 test at its top level, with the mount reason,
// rather than passing it over skipped rows, and that RequireA2Env=1 fails it
// with that reason instead, in the parent too when only the parent sees it
// (#891). Its helper is an A2 test with one bind-mount row; the row must not
// run. Every helper run's start is injected (helperModeEnv), so no verdict
// here depends on what the host allows: real capability discovery is
// TestBindMountA2's alone.
//
// Each row is one helper run, judged once (JudgeRun): the wanted verdict at
// the helper's top level, with an exit that agrees and a reason of its own
// naming the mount reason, and no row run. Anything else, a refused start
// or a crash included, fails this test naming the row
// (TestA2MountRefusalTestJudgesEachRun). Named mutations: skip per row in
// EnterBindMountAlias instead of in probeMounts (the helper reports PASS);
// take a harness skip in reportChild whatever RequireA2Env says (the
// parent-only row skips).
func TestA2SkipsWholeTestWhenMountsAreRefused(t *testing.T) {
	if os.Getenv(mountnsHelperEnv) == "deny-mount" {
		mount = func(string, string, string, uintptr, string) error { return syscall.EPERM }
		switch mode := os.Getenv(helperModeEnv); mode {
		case "mounts-denied", "mounts-denied-unrequired":
			runChild = func(cmd *exec.Cmd) ([]byte, error) {
				cmd.SysProcAttr = nil // the namespaced start, injected: no new namespaces
				if mode == "mounts-denied-unrequired" {
					cmd.Env = append(cmd.Env, RequireA2Env+"=")
				}
				return cmd.CombinedOutput()
			}
			readlink = func(path string) (string, error) {
				if path == "/proc/self/ns/mnt" {
					return "mnt:[0]", nil // a mount namespace of its own, injected
				}
				return os.Readlink(path)
			}
		case "eperm":
			runChild = refusedStart(syscall.EPERM)
		case "enospc":
			runChild = refusedStart(syscall.ENOSPC)
		case "crash":
			os.Exit(3)
		default:
			t.Fatalf("unknown %s %q", helperModeEnv, mode)
		}
		if !InMountNamespace(t) {
			return
		}
		t.Run("row", func(t *testing.T) { EnterBindMountAlias(t) })
		return
	}
	name := t.Name()
	const reason = "A2 cannot make the namespace's mounts private in its user namespace (operation not permitted)"
	const required = RequireA2Env + "=1, but the A2 harness cannot run here: "
	plan := strings.Split(os.Getenv(helperPlanEnv), ",")
	for i, tc := range []struct {
		name, mode, require, want, reason string
	}{
		{"mounts denied", "mounts-denied", "", "SKIP", reason},
		{"mounts denied, required", "mounts-denied", "1", "FAIL", required + reason},
		{"mounts denied, required in the parent only", "mounts-denied-unrequired", "1", "FAIL", required + reason},
	} {
		mode := tc.mode
		if i < len(plan) && plan[i] != "" {
			mode = plan[i]
		}
		out, err := runSelf(t, name, nil, mountnsHelperEnv+"=deny-mount", helperModeEnv+"="+mode, RequireA2Env+"="+tc.require)
		o, jerr := JudgeRun([]byte(out), err, name)
		_, rowRan := Outcomes([]byte(out))[name+"/row"]
		if jerr != nil || o.Verdict != tc.want || !strings.Contains(o.Reason, tc.reason) || rowRan {
			t.Fatalf("row %q: %+v (%v), row run %v; want %s at the helper's top level naming %q, and no row run:\n%s", tc.name, o, jerr, rowRan, tc.want, tc.reason, out)
		}
	}
}

// TestA2MountRefusalTestJudgesEachRun shows how
// TestA2SkipsWholeTestWhenMountsAreRefused judges its helper runs (#891). It
// runs that test as a child, with each helper run's start set by
// helperPlanEnv. Every run as its row expects: PASS, with RequireA2Env set
// or not. A run whose start is refused (EPERM first, ENOSPC later) or that
// crashes (first or last): FAIL naming that run, never a skip or a pass, and
// no row of the test run. Named mutation: let a run that is neither verdict
// go unjudged (the crash rows pass).
func TestA2MountRefusalTestJudgesEachRun(t *testing.T) {
	const name = "TestA2SkipsWholeTestWhenMountsAreRefused"
	for _, tc := range []struct {
		name, plan, require, want, reason string
	}{
		{"every run as its row expects", "", "", "PASS", ""},
		{"every run as its row expects, required", "", "1", "PASS", ""},
		{"the first start refused with EPERM", "eperm", "", "FAIL", `row "mounts denied": `},
		{"the second start refused with ENOSPC", ",enospc", "", "FAIL", `row "mounts denied, required": `},
		{"the first run crashes", "crash", "", "FAIL", `row "mounts denied": `},
		{"the last run crashes", ",,crash", "", "FAIL", `row "mounts denied, required in the parent only": `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, nil, helperPlanEnv+"="+tc.plan, RequireA2Env+"="+tc.require)
			wantOutcome(t, out, err, name, tc.want, tc.reason)
			for test := range Outcomes([]byte(out)) {
				if strings.HasPrefix(test, name+"/") {
					t.Errorf("%s ran:\n%s", test, out)
				}
			}
		})
	}
}

// TestNamespaceRefusedSeparatesStartFailures pins InMountNamespace's rule for
// a failed start (#891). Go reports a refused clone, a refused uid or gid map
// and an exec refused inside the new namespace alike, so EPERM, EINVAL,
// ENOSPC or EUSERS counts as the namespaced start refused when the test
// binary starts without the namespaces, and as a failure to start when it
// does not; EACCES, ENOENT or ENOEXEC is always a failure. Then, through
// InMountNamespace with its start replaced: a namespaced start refused with
// EPERM while the binary starts without the namespaces skips, naming what is
// known, and fails under RequireA2Env=1. It also starts the real test binary
// without the namespaces. Named mutations: skip on EPERM without starting
// the binary again (the "does not start without them" rows fail); skip the
// refused start whatever RequireA2Env says (the required row fails).
func TestNamespaceRefusedSeparatesStartFailures(t *testing.T) {
	if os.Getenv(mountnsHelperEnv) == "start-eperm" {
		runChild = refusedStart(syscall.EPERM)
		if InMountNamespace(t) {
			t.Fatal("a helper with no namespace took the child's path")
		}
		t.Fatal("InMountNamespace returned after a refused start")
	}
	startFails := func(errno syscall.Errno) error {
		return &os.PathError{Op: "fork/exec", Path: os.Args[0], Err: errno}
	}
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
		plain error // the start without the namespaces; nil: it started
		want  bool
	}{
		{"EPERM, the binary starts without the namespaces", syscall.EPERM, nil, true},
		{"EPERM, the binary does not start without them either", syscall.EPERM, startFails(syscall.EPERM), false},
		{"EINVAL, the binary starts without the namespaces", syscall.EINVAL, nil, true},
		{"EINVAL, the binary does not start without them either", syscall.EINVAL, startFails(syscall.EINVAL), false},
		{"ENOSPC, the binary starts without the namespaces", syscall.ENOSPC, nil, true},
		{"EUSERS, the binary starts without the namespaces", syscall.EUSERS, nil, true},
		{"binary not executable (EACCES)", syscall.EACCES, nil, false},
		{"binary missing (ENOENT)", syscall.ENOENT, nil, false},
		{"binary not executable format (ENOEXEC)", syscall.ENOEXEC, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := namespaceRefused(startFails(tc.errno), func() error { return tc.plain }); got != tc.want {
				t.Errorf("namespaceRefused(%v) with the start without namespaces %v = %v, want %v", tc.errno, tc.plain, got, tc.want)
			}
		})
	}
	name := t.Name()
	const refused = "A2's start in a new user and mount namespace was refused (fork/exec "
	const known = "while the test binary starts without the namespaces; Go reports a refused clone, a refused uid or gid map and an exec refused inside the namespace alike"
	for _, tc := range []struct {
		name, require, want, reason string
	}{
		{"a namespaced start refused with EPERM, the binary starts without the namespaces", "", "SKIP", refused},
		{"the same, required", "1", "FAIL", RequireA2Env + "=1, but the A2 harness cannot run here: " + refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, nil, mountnsHelperEnv+"=start-eperm", RequireA2Env+"="+tc.require)
			wantOutcome(t, out, err, name, tc.want, tc.reason, known)
		})
	}
	if err := startsWithoutNamespaces(t); err != nil {
		t.Errorf("startsWithoutNamespaces: %v; want the test binary started", err)
	}
}

// TestNamespaceChildFilters exercises the test selection using an ordinary
// child process. The child only reports which rows ran; it never mounts.
func TestNamespaceChildFilters(t *testing.T) {
	const role = "GO_LLM_SQLITETEST_FILTER_ROLE"
	switch os.Getenv(role) {
	case "parent":
		runChild = func(cmd *exec.Cmd) ([]byte, error) {
			cmd.SysProcAttr = nil
			cmd.Env = append(cmd.Env, role+"=child")
			return cmd.CombinedOutput()
		}
		InMountNamespace(t)
		return
	case "child":
		for _, name := range []string{"keep", "skip", "unselected"} {
			t.Run(name, func(t *testing.T) { t.Log("selected row " + name) })
		}
		return
	}

	// The run filter also selects a sibling top-level test. It may run in
	// the parent, but must not run again inside this test's child.
	cmd := exec.CommandContext(t.Context(), os.Args[0], FramedVerbose,
		"-test.run=^TestNamespaceChildFilters$/(keep|skip)$|^TestNamespaceFilterSibling$",
		"-test.skip=^TestNamespaceChildFilters$/^skip$")
	cmd.Env = append(os.Environ(), role+"=parent", mountNSEnv+"=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "selected row keep") ||
		strings.Contains(string(out), "selected row skip") || strings.Contains(string(out), "selected row unselected") {
		t.Fatalf("namespace child selected unexpected tests (%v):\n%s", err, out)
	}
}

func TestNamespaceFilterSibling(t *testing.T) {
	if os.Getenv("GO_LLM_SQLITETEST_FILTER_ROLE") == "child" {
		t.Fatal("a sibling test ran in another test's namespace child")
	}
}
