package sqlitetest

import (
	"crypto/rand"
	"fmt"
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

// TestA2ChildRefusesWithoutOwnNamespace is the fail-closed half of A2's
// isolation (#891): a process that finds mountNSEnv set but was not given a
// mount namespace of its own never mounts, whatever the value says. Each row
// runs InMountNamespace's and EnterBindMountAlias's child path in a child
// process started with no new namespace and mountNSEnv in its environment, as
// an inherited or stale value would be, and with mount replaced by a
// recorder, so nothing is mounted even when the check is broken.
//
// Refusing rows (FAIL, "A2 refuses to mount"): everything a real parent
// passes (its nonce and its proof), so only the comparison with the child's
// own namespace refuses; the nonce without the descriptor (where the Go
// runtime keeps its cgroup file at 3, it is refused unread); a proof that
// does not repeat the nonce; a proof naming no mount namespace; a pipe still
// open for writing; the proof in a file, not a pipe; the value format before
// #891's fix round 2. Denied rows (SKIP at the test's top level, nothing
// mounted): the real proof, with the read of the descriptor's kind, of the
// proof, or of this process's namespace denied, as AppArmor's restricted
// user namespaces deny reads. Named mutations: drop the check in
// requireOwnMountNamespace (every row calls mount); fail a denied read
// instead of skipping it (the denied rows fail).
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
	pipe := func(text string) []*os.File {
		r, err := proofPipe(text)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return []*os.File{r}
	}
	open := func() []*os.File {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.Close(), w.Close() })
		return []*os.File{r}
	}
	file := func() []*os.File {
		f, err := os.CreateTemp(t.TempDir(), "proof")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(nonce + " " + self); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return []*os.File{f}
	}
	for _, tc := range []struct {
		name, role, marker string
		files              func() []*os.File
		reason             string
		skip               bool
	}{
		{"a real parent's nonce and proof", "refusal", nonce, func() []*os.File { return pipe(nonce + " " + self) }, "shares mount namespace", false},
		{"the nonce without the descriptor", "refusal", nonce, func() []*os.File { return nil }, "read descriptor 3", false},
		{"a proof with another nonce", "refusal", nonce, func() []*os.File { return pipe(rand.Text() + " " + self) }, "does not carry the nonce", false},
		{"a proof naming no mount namespace", "refusal", nonce, func() []*os.File { return pipe(nonce + " net:[1]") }, "not a mount namespace", false},
		{"a descriptor still open for writing", "refusal", nonce, open, "resource temporarily unavailable", false},
		{"a file holding the proof, not a pipe", "refusal", nonce, file, "not the proof's pipe", false},
		{"the value before fix round 2", "refusal", fmt.Sprintf("%d:4:4026532585", os.Getpid()), func() []*os.File { return pipe(nonce + " " + self) }, "does not carry the nonce", false},
		{"the descriptor's kind read denied", "refusal-deny-fd", nonce, func() []*os.File { return pipe(nonce + " " + self) }, "A2 cannot read its isolation proof (descriptor 3: readlink /proc/self/fd/3: permission denied)", true},
		{"the proof's read denied", "refusal-deny-proof", nonce, func() []*os.File { return pipe(nonce + " " + self) }, "A2 cannot read its isolation proof (descriptor 3: permission denied)", true},
		{"this process's namespace read denied", "refusal-deny-self", nonce, func() []*os.File { return pipe(nonce + " " + self) }, "A2 cannot read its isolation proof (this process's mount namespace: readlink /proc/self/ns/mnt: operation not permitted)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, tc.files(), mountnsHelperEnv+"="+tc.role, mountNSEnv+"="+tc.marker)
			if strings.Contains(out, "A2 MOUNT CALLED") {
				t.Fatalf("%s=%q: the child called mount:\n%s", mountNSEnv, tc.marker, out)
			}
			if tc.skip {
				top := regexp.MustCompile(`(?m)^--- SKIP: ` + regexp.QuoteMeta(name) + ` \(`)
				if err != nil || !top.MatchString(out) || !strings.Contains(out, tc.reason) {
					t.Fatalf("%s=%q: exit %v; want the test skipped at its top level, naming %q:\n%s", mountNSEnv, tc.marker, err, tc.reason, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, "A2 refuses to mount") || !strings.Contains(out, tc.reason) {
				t.Fatalf("%s=%q: exit %v; want a refusal naming %q:\n%s", mountNSEnv, tc.marker, err, tc.reason, out)
			}
		})
	}
}

// TestA2SkipsWholeTestWhenMountsAreRefused shows that a namespace which
// refuses mounts skips an A2 test at its top level, with the mount reason,
// rather than passing it over skipped rows (#891). Its helper is an A2 test
// with one bind-mount row, whose mount always fails with EPERM, as an
// unprivileged user namespace under AppArmor's restriction does; the helper
// must report SKIP with that reason, and the row must not run. Where the
// kernel refuses the namespace itself, or the namespace denies the isolation
// proof, mounts are never tried, there is nothing to show, and it skips.
// Named mutation: skip per row in EnterBindMountAlias instead of in
// probeMounts (the helper reports PASS).
func TestA2SkipsWholeTestWhenMountsAreRefused(t *testing.T) {
	if os.Getenv(mountnsHelperEnv) == "deny-mount" {
		mount = func(string, string, string, uintptr, string) error { return syscall.EPERM }
		if !InMountNamespace(t) {
			return
		}
		t.Run("row", func(t *testing.T) { EnterBindMountAlias(t) })
		return
	}
	out, err := runSelf(t, t.Name(), nil, mountnsHelperEnv+"=deny-mount")
	for _, never := range []string{"which this system refuses to create", "A2 cannot read its isolation proof"} {
		if strings.Contains(out, never) {
			t.Skipf("mounts are never tried here:\n%s", out)
		}
	}
	top := regexp.MustCompile(`(?m)^--- SKIP: ` + regexp.QuoteMeta(t.Name()) + ` \(`)
	if err != nil || !top.MatchString(out) || !strings.Contains(out, "A2 cannot make the namespace's mounts private in its user namespace (operation not permitted)") {
		t.Fatalf("exit %v; want the A2 test skipped at its top level with the mount reason:\n%s", err, out)
	}
	if strings.Contains(out, t.Name()+"/row") {
		t.Fatalf("a row ran after the namespace refused mounts:\n%s", out)
	}
}

// TestNamespaceRefusedSeparatesStartFailures pins InMountNamespace's skip
// rule (#891): a start error skips A2 only when it is the kernel refusing the
// namespace (EPERM, EINVAL, ENOSPC, EUSERS) and the test binary starts
// without the namespaces. The same errno from execve after the clone
// succeeded (the binary does not start without them either) is a failure, as
// is EACCES, ENOENT or ENOEXEC. Errors arrive as fork/exec path errors. It
// also starts the real test binary without the namespaces. Named mutation:
// skip on EPERM without starting the binary again (the exec rows fail).
func TestNamespaceRefusedSeparatesStartFailures(t *testing.T) {
	execFails := func(errno syscall.Errno) error {
		return &os.PathError{Op: "fork/exec", Path: os.Args[0], Err: errno}
	}
	for _, tc := range []struct {
		name  string
		errno syscall.Errno
		plain error // the start without the namespaces; nil: it started
		want  bool
	}{
		{"clone refused (EPERM)", syscall.EPERM, nil, true},
		{"exec refused after the clone (EPERM)", syscall.EPERM, execFails(syscall.EPERM), false},
		{"no namespace support (EINVAL)", syscall.EINVAL, nil, true},
		{"exec refused after the clone (EINVAL)", syscall.EINVAL, execFails(syscall.EINVAL), false},
		{"namespace limit (ENOSPC)", syscall.ENOSPC, nil, true},
		{"namespace limit (EUSERS)", syscall.EUSERS, nil, true},
		{"binary not executable (EACCES)", syscall.EACCES, nil, false},
		{"binary missing (ENOENT)", syscall.ENOENT, nil, false},
		{"binary not executable format (ENOEXEC)", syscall.ENOEXEC, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := namespaceRefused(execFails(tc.errno), func() error { return tc.plain }); got != tc.want {
				t.Errorf("namespaceRefused(%v) with the start without namespaces %v = %v, want %v", tc.errno, tc.plain, got, tc.want)
			}
		})
	}
	if err := startsWithoutNamespaces(t); err != nil {
		t.Errorf("startsWithoutNamespaces: %v; want the test binary started", err)
	}
}
