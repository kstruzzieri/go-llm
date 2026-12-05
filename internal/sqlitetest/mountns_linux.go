package sqlitetest

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// mountNSEnv is set in InMountNamespace's child to the parent's mount
// namespace, so the child can check that it really has a namespace of its
// own before it mounts anything.
const mountNSEnv = "GO_LLM_SQLITETEST_MOUNTNS"

// InMountNamespace runs the calling top-level test again, in a child process
// in a new user and mount namespace, where EnterBindMountAlias can bind-mount
// without changing the host's mounts (#891 A2). In the parent it waits for the
// child, logs the child's output, fails or skips t as the child did, and
// returns false: the caller returns. In the child it returns true.
//
// It skips t when the system refuses to create the namespaces: user
// namespaces disabled (EPERM, ENOSPC, EINVAL), a security module denying
// them (EACCES, EPERM), or a seccomp filter refusing the clone (EPERM), as in
// docker. Any other start error fails t. Call it first, after any t.Setenv
// the child must inherit.
func InMountNamespace(t *testing.T) bool {
	t.Helper()
	self, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatalf("read this process's mount namespace: %v", err)
	}
	if parent := os.Getenv(mountNSEnv); parent != "" {
		if parent == self {
			t.Fatalf("the A2 child shares its parent's mount namespace %s; refusing to mount", self)
		}
		return true
	}
	name := t.Name()
	if strings.Contains(name, "/") {
		t.Fatalf("InMountNamespace needs a top-level test, not %q", name)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(name)+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), mountNSEnv+"="+self)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EINVAL) {
			t.Skipf("A2 needs a new user and mount namespace, which this system refuses to create: %v", err)
		}
		t.Fatalf("start the A2 child in a new user and mount namespace: %v", err)
	}
	result := func(verdict string) bool {
		return regexp.MustCompile(`(?m)^--- ` + verdict + `: ` + regexp.QuoteMeta(name) + ` \(`).Match(out)
	}
	switch {
	case err == nil && result("PASS"):
		t.Logf("A2 child, in its own user and mount namespace:\n%s", out)
	case err == nil && result("SKIP"):
		t.Skipf("the A2 child skipped:\n%s", out)
	default:
		t.Fatalf("the A2 child did not pass (exit: %v):\n%s", err, out)
	}
	return false
}

// EnterBindMountAlias is A2's working directory (#891, spec §9.1, §12). In
// InMountNamespace's child it binds <root>/a/work at <root>/b/work (not
// recursively), enters the real path and sets PWD to the alias, as a process
// started in /a/work under a $PWD naming /b/work is. It checks that the two
// anchors differ before it returns: Go's os.Getwd answers the alias, the
// kernel the real path, and ".." from each reaches a different directory
// (<root>/a and <root>/b). It returns the real and the alias working
// directory, symlinks resolved.
//
// It skips t when the namespace refuses the mounts with EPERM or EACCES: an
// unprivileged user namespace whose capabilities a security module withholds,
// as Ubuntu's AppArmor does under kernel.apparmor_restrict_unprivileged_userns.
// Any other mount error fails t. The bind is undone in t's cleanup, before
// the temp root is removed.
func EnterBindMountAlias(t *testing.T) (real, alias string) {
	t.Helper()
	if os.Getenv(mountNSEnv) == "" {
		t.Fatal("EnterBindMountAlias runs only in InMountNamespace's child")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, alias = filepath.Join(root, "a", "work"), filepath.Join(root, "b", "work")
	for _, d := range []string{real, alias} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mount := func(what string, err error) {
		t.Helper()
		switch {
		case err == nil:
		case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
			t.Skipf("A2 cannot %s in its user namespace (%v): unprivileged user namespaces are restricted here, for example by AppArmor's kernel.apparmor_restrict_unprivileged_userns", what, err)
		default:
			t.Fatalf("%s: %v", what, err)
		}
	}
	// Belt and braces: a mount namespace owned by a new user namespace
	// already receives the host's mounts as slaves, so nothing propagates
	// back.
	mount("make the namespace's mounts private", syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""))
	mount("bind-mount the working directory", syscall.Mount(real, alias, "", syscall.MS_BIND, ""))
	t.Cleanup(func() {
		if err := syscall.Unmount(alias, syscall.MNT_DETACH); err != nil {
			t.Errorf("unmount the A2 alias %s: %v", alias, err)
		}
	})
	t.Chdir(real)
	t.Setenv("PWD", alias)
	if wd, err := os.Getwd(); err != nil || wd != alias {
		t.Fatalf("A2 fixture: os.Getwd() = %q, %v; want the alias %q", wd, err, alias)
	}
	if wd, err := syscall.Getwd(); err != nil || wd != real {
		t.Fatalf("A2 fixture: the kernel working directory is %q, %v; want the real path %q", wd, err, real)
	}
	a, errA := os.Stat(filepath.Dir(real))
	b, errB := os.Stat(filepath.Dir(alias))
	if errA != nil || errB != nil || os.SameFile(a, b) {
		t.Fatalf("A2 fixture: the parents of the real path and the alias are one directory (%v, %v); want two", errA, errB)
	}
	return real, alias
}
