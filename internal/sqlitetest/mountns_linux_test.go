package sqlitetest

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// mountnsHelperEnv selects the helper role of a test in this file when the
// test runs itself again as a child process.
const mountnsHelperEnv = "GO_LLM_SQLITETEST_MOUNTNS_HELPER"

// refuseStartEnv, set to 1, makes the A2 helper of
// TestA2SkipsWholeTestWhenMountsAreRefused find its namespaced start refused
// (refusedStart), as a host that denies CLONE_NEWUSER does. It passes from
// the test that sets it, through the test under test, to that helper.
const refuseStartEnv = "GO_LLM_SQLITETEST_REFUSE_START"

// refusedStart stands in for runChild where the namespaced start is refused:
// it starts nothing and returns EPERM, as a refused clone does.
func refusedStart(cmd *exec.Cmd) ([]byte, error) {
	return nil, &os.PathError{Op: "fork/exec", Path: cmd.Path, Err: syscall.EPERM}
}

// runSelf runs the top-level test name again as a child process with env
// added and files at descriptors 3 and up, and returns its combined -test.v
// output and its exit.
func runSelf(t *testing.T, name string, files []*os.File, env ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(name)+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), env...)
	cmd.ExtraFiles = files
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// topVerdict reports whether a helper run of the top-level test name ended
// as verdict ("SKIP" or "FAIL") at its top level, with the exit that verdict
// gives: SKIP only with a successful exit, FAIL only with a failed one. A
// helper's reasons are read only after this holds.
func topVerdict(out string, err error, name, verdict string) bool {
	if (err == nil) == (verdict == "FAIL") {
		return false
	}
	return regexp.MustCompile(`(?m)^--- ` + verdict + `: ` + regexp.QuoteMeta(name) + ` \(`).MatchString(out)
}

// neverTried are the reasons for which A2's helper never reaches a mount:
// the namespaced start was refused, or the namespace denied the proof.
var neverTried = []string{"A2's start in a new user and mount namespace was refused", "A2 cannot read its isolation proof"}

// mountsNeverTried reports whether a helper run of the top-level test name
// ended as want at its top level, with the matching exit, and names a
// neverTried reason: only then is there nothing for a mount test to show.
func mountsNeverTried(out string, err error, name, want string) bool {
	if !topVerdict(out, err, name, want) {
		return false
	}
	for _, r := range neverTried {
		if strings.Contains(out, r) {
			return true
		}
	}
	return false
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
			if !topVerdict(out, err, name, tc.want) || !strings.Contains(out, tc.reason) {
				t.Fatalf("%s=%q: exit %v; want %s at the test's top level, naming %q:\n%s", mountNSEnv, marker, err, tc.want, tc.reason, out)
			}
			if after != nil {
				after(t)
			}
		})
	}
}

// TestA2SkipsWholeTestWhenMountsAreRefused shows that a namespace which
// refuses mounts skips an A2 test at its top level, with the mount reason,
// rather than passing it over skipped rows, and that RequireA2Env=1 fails it
// with that reason instead (#891). Its helper is an A2 test with one
// bind-mount row, whose mount always fails with EPERM, as an unprivileged
// user namespace under AppArmor's restriction does; the row must not run.
// Where the namespaced start is refused, or the namespace denies the
// isolation proof, mounts are never tried and there is nothing to show: the
// whole test skips, at its own top level and before any row, so it never
// passes over skipped rows, and fails under RequireA2Env=1 (mountsNeverTried,
// which reads that reason only after the helper's exit and top-level
// verdict; TestA2MountRefusalTestSkipsAtItsTopLevel). Named mutation: skip
// per row in EnterBindMountAlias instead of in probeMounts (the helper
// reports PASS).
func TestA2SkipsWholeTestWhenMountsAreRefused(t *testing.T) {
	if os.Getenv(mountnsHelperEnv) == "deny-mount" {
		mount = func(string, string, string, uintptr, string) error { return syscall.EPERM }
		if os.Getenv(refuseStartEnv) == "1" {
			runChild = refusedStart
		}
		if !InMountNamespace(t) {
			return
		}
		t.Run("row", func(t *testing.T) { EnterBindMountAlias(t) })
		return
	}
	name := t.Name()
	const reason = "A2 cannot make the namespace's mounts private in its user namespace (operation not permitted)"
	// Asked once, of a helper that skips rather than fails, and answered on
	// this test's own t: a row that skipped would leave this test a PASS.
	if out, err := runSelf(t, name, nil, mountnsHelperEnv+"=deny-mount", RequireA2Env+"="); mountsNeverTried(out, err, name, "SKIP") {
		skipA2(t, "mounts are never tried here:\n%s", out)
	}
	for _, tc := range []struct {
		name, require, want, reason string
	}{
		{"mounts denied", "", "SKIP", reason},
		{"mounts denied, required", "1", "FAIL", RequireA2Env + "=1, but the A2 harness cannot run here: " + reason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, nil, mountnsHelperEnv+"=deny-mount", RequireA2Env+"="+tc.require)
			if !topVerdict(out, err, name, tc.want) || !strings.Contains(out, tc.reason) {
				t.Fatalf("exit %v; want %s at the A2 test's top level with the mount reason %q:\n%s", err, tc.want, tc.reason, out)
			}
			if strings.Contains(out, name+"/row") {
				t.Fatalf("a row ran after the namespace refused mounts:\n%s", out)
			}
		})
	}
}

// TestA2MountRefusalTestSkipsAtItsTopLevel shows what
// TestA2SkipsWholeTestWhenMountsAreRefused reports where mounts are never
// tried (#891): SKIP at its top level with the reason, no row run, never a
// PASS over skipped rows; and FAIL with that reason under RequireA2Env=1. It
// runs that test as a child whose A2 helper finds its namespaced start
// refused (refuseStartEnv), as on a host that denies CLONE_NEWUSER. Named
// mutation: skip on each row's t instead of the test's own (the test passes
// over two skipped rows).
func TestA2MountRefusalTestSkipsAtItsTopLevel(t *testing.T) {
	const name = "TestA2SkipsWholeTestWhenMountsAreRefused"
	const refused = "A2's start in a new user and mount namespace was refused (fork/exec "
	for _, tc := range []struct {
		name, require, want, reason string
	}{
		{"the namespaced start refused", "", "SKIP", "mounts are never tried here:"},
		{"the namespaced start refused, required", "1", "FAIL", RequireA2Env + "=1, but the A2 harness cannot run here: mounts are never tried here:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, nil, refuseStartEnv+"=1", RequireA2Env+"="+tc.require)
			if !topVerdict(out, err, name, tc.want) || !strings.Contains(out, tc.reason) || !strings.Contains(out, refused) {
				t.Fatalf("exit %v; want %s at the test's top level, naming %q and %q:\n%s", err, tc.want, tc.reason, refused, out)
			}
			if strings.Contains(out, name+"/") {
				t.Fatalf("a row ran where mounts are never tried:\n%s", out)
			}
		})
	}
}

// TestMountsNeverTriedNeedsTheVerdictFirst pins how a helper's "nothing to
// show" reason is accepted (#891): only from a run whose exit and top-level
// verdict match what was wanted. A helper that prints the reason and then
// fails, or never reaches a top-level verdict, or reports it on a row, is
// not accepted. Named mutation: read the reason before the exit and the
// verdict line (the failing rows are accepted).
func TestMountsNeverTriedNeedsTheVerdictFirst(t *testing.T) {
	const name = "TestA2Helper"
	reason := "    x_test.go:1: A2 cannot read its isolation proof (descriptor 3: permission denied)\n"
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		name, out string
		err       error
		want      string
		accepted  bool
	}{
		{"the reason, a top-level SKIP and a successful exit", reason + "--- SKIP: TestA2Helper (0.00s)\nPASS\n", nil, "SKIP", true},
		{"the reason, then a failed exit", reason + "--- FAIL: TestA2Helper (0.00s)\nFAIL\n", failed, "SKIP", false},
		{"the reason and a top-level SKIP, but a failed exit", reason + "--- SKIP: TestA2Helper (0.00s)\n", failed, "SKIP", false},
		{"the reason and no top-level verdict", reason, nil, "SKIP", false},
		{"the reason on a row's SKIP", reason + "    --- SKIP: TestA2Helper/row (0.00s)\n--- PASS: TestA2Helper (0.00s)\n", nil, "SKIP", false},
		{"no reason", "--- SKIP: TestA2Helper (0.00s)\n", nil, "SKIP", false},
		{"required: the reason, a top-level FAIL and a failed exit", reason + "--- FAIL: TestA2Helper (0.00s)\n", failed, "FAIL", true},
		{"required: a top-level FAIL with a successful exit", reason + "--- FAIL: TestA2Helper (0.00s)\n", nil, "FAIL", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mountsNeverTried(tc.out, tc.err, name, tc.want); got != tc.accepted {
				t.Errorf("mountsNeverTried(exit %v, want %s) = %v, want %v:\n%s", tc.err, tc.want, got, tc.accepted, tc.out)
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
		runChild = refusedStart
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
			if !topVerdict(out, err, name, tc.want) || !strings.Contains(out, tc.reason) || !strings.Contains(out, known) {
				t.Fatalf("exit %v; want %s at the test's top level, naming %q and %q:\n%s", err, tc.want, tc.reason, known, out)
			}
		})
	}
	if err := startsWithoutNamespaces(t); err != nil {
		t.Errorf("startsWithoutNamespaces: %v; want the test binary started", err)
	}
}
