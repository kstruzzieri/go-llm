package sqlitetest

import (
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
// mount namespace of its own refuses before any mount, whatever the value
// says. Each row runs InMountNamespace's and EnterBindMountAlias's child path
// in a child process started with no new namespace and mountNSEnv in its
// environment, as an inherited or stale value would be, and with mount
// replaced by a recorder, so nothing is mounted even when the check is
// broken. Rows: everything a real parent passes (its value and its mount
// namespace's descriptor), so only the comparison with the child's own
// namespace refuses; the value without the descriptor; a process that did
// not start the child; a namespace the descriptor does not refer to; the
// format before #891's fix round (the namespace link). Named mutation: drop
// the check in requireOwnMountNamespace (the child calls mount).
func TestA2ChildRefusesWithoutOwnNamespace(t *testing.T) {
	if os.Getenv(mountnsHelperEnv) == "refusal" {
		mount = func(source, target, _ string, _ uintptr, _ string) error {
			fmt.Printf("A2 MOUNT CALLED: %q on %q\n", source, target)
			return nil
		}
		if InMountNamespace(t) {
			EnterBindMountAlias(t)
		}
		t.Fatal("the A2 child path returned without refusing")
	}
	name := t.Name()
	self, err := namespaceOf("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := os.Open("/proc/self/ns/mnt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ns.Close() }()
	real := fmt.Sprintf("%d:%s", os.Getpid(), self)
	for _, tc := range []struct {
		name, marker string
		files        []*os.File
		reason       string
	}{
		{"a real parent's value and descriptor", real, []*os.File{ns}, "shares mount namespace"},
		{"a real parent's value alone", real, nil, "is not the parent's mount namespace"},
		{"a process that did not start it", fmt.Sprintf("%d:%s", 1<<22+1, self), []*os.File{ns}, "did not start this one"},
		{"a namespace the descriptor does not refer to", fmt.Sprintf("%d:1:1", os.Getpid()), []*os.File{ns}, "not the 1:1"},
		{"the namespace link", link, []*os.File{ns}, "does not name a parent process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runSelf(t, name, tc.files, mountnsHelperEnv+"=refusal", mountNSEnv+"="+tc.marker)
			if strings.Contains(out, "A2 MOUNT CALLED") {
				t.Fatalf("%s=%q: the child called mount:\n%s", mountNSEnv, tc.marker, out)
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
// kernel refuses the namespace itself, there is nothing to show, and it
// skips. Named mutation: skip per row in EnterBindMountAlias instead of in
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
	if strings.Contains(out, "which this system refuses to create") {
		t.Skipf("the kernel refuses the A2 namespace here, so mounts are never tried:\n%s", out)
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
// namespace (EPERM, EINVAL, ENOSPC, EUSERS); EACCES or ENOENT from starting
// the test binary is a failure. Errors arrive as fork/exec path errors.
func TestNamespaceRefusedSeparatesStartFailures(t *testing.T) {
	for errno, want := range map[syscall.Errno]bool{
		syscall.EPERM: true, syscall.EINVAL: true, syscall.ENOSPC: true, syscall.EUSERS: true,
		syscall.EACCES: false, syscall.ENOENT: false, syscall.ENOEXEC: false,
	} {
		err := &os.PathError{Op: "fork/exec", Path: os.Args[0], Err: errno}
		if got := namespaceRefused(err); got != want {
			t.Errorf("namespaceRefused(%v) = %v, want %v", err, got, want)
		}
	}
}
