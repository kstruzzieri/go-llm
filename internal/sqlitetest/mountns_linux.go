package sqlitetest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// mountNSEnv carries, from InMountNamespace's parent to its child, the
// parent's pid and the device and inode of its mount namespace, as
// "pid:dev:ino". Before it mounts anything the child proves from kernel
// references, not from this value alone, that it runs in a mount namespace of
// its own (requireOwnMountNamespace).
const mountNSEnv = "GO_LLM_SQLITETEST_MOUNTNS"

// parentNSFD is the descriptor at which a process in A2's namespace holds a
// reference to InMountNamespace's parent's mount namespace: the parent opens
// its own /proc/self/ns/mnt and passes it to its child, and InOwnProcess
// passes it on to a process started inside the namespace. An environment
// value alone, stale or inherited, comes without it. (The child cannot read
// the parent's /proc/<pid>/ns/mnt itself: the kernel refuses that across user
// namespaces.)
const parentNSFD = 3

// nsGetNSType is the NS_GET_NSTYPE ioctl, _IO(0xb7, 0x3) (Linux 4.11): the
// type of namespace an nsfs descriptor refers to.
const nsGetNSType = 0xb703

// proven records that requireOwnMountNamespace passed in this process, the
// only case in which InOwnProcess passes parentNSFD on.
var proven atomic.Bool

func init() { passOnFiles = passOnParentNamespace }

// mount is syscall.Mount. A test replaces it to show that a refused child
// never reaches a mount, and that a namespace refusing mounts skips A2.
var mount = syscall.Mount

// InMountNamespace runs the calling top-level test again, in a child process
// in a new user and mount namespace, where EnterBindMountAlias can bind-mount
// without changing the host's mounts (#891 A2). In the parent it waits for the
// child, logs the child's output, passes, fails or skips t as the child did,
// and returns false: the caller returns. In the child it returns true, after
// proving it has a mount namespace of its own (requireOwnMountNamespace) and
// that the namespace can bind-mount (probeMounts).
//
// It skips t when the kernel refuses the new namespaces (namespaceRefused),
// and the child skips t, at its top level, when the namespace refuses mounts.
// A failure to start the test binary fails t. Call it first, after any
// t.Setenv the child must inherit.
func InMountNamespace(t *testing.T) bool {
	t.Helper()
	if os.Getenv(mountNSEnv) != "" {
		requireOwnMountNamespace(t)
		probeMounts(t)
		return true
	}
	name := t.Name()
	if strings.Contains(name, "/") {
		t.Fatalf("InMountNamespace needs a top-level test, not %q", name)
	}
	self, err := namespaceOf("/proc/self/ns/mnt")
	if err != nil {
		t.Fatalf("read this process's mount namespace: %v", err)
	}
	ns, err := os.Open("/proc/self/ns/mnt")
	if err != nil {
		t.Fatalf("open this process's mount namespace: %v", err)
	}
	defer func() { _ = ns.Close() }()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(name)+"$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d:%s", mountNSEnv, os.Getpid(), self))
	cmd.ExtraFiles = []*os.File{ns} // parentNSFD in the child
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		if namespaceRefused(err) {
			t.Skipf("A2 needs a new user and mount namespace, which this system refuses to create: %v", err)
		}
		t.Fatalf("start the A2 child in a new user and mount namespace: %v (not a namespace refusal: the test binary did not start)", err)
	}
	reportChild(t, "the A2 child, in its own user and mount namespace", out, err)
	return false
}

// namespaceRefused reports whether err, from starting InMountNamespace's
// child, is the kernel refusing the new user or mount namespace: EPERM (user
// namespaces disabled for this user, a seccomp filter refusing the clone, as
// Docker's default profile does, or a refused uid or gid map), EINVAL (no
// namespace support), ENOSPC or EUSERS (a namespace limit reached). Anything
// else, EACCES and ENOENT included, is a failure to start the test binary.
func namespaceRefused(err error) bool {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EINVAL, syscall.ENOSPC, syscall.EUSERS} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// namespaceOf is the device and inode, "dev:ino", of the namespace file at
// path (a /proc/<pid>/ns entry): the kernel's reference to that namespace.
func namespaceOf(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("stat %s: no device and inode", path)
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

// isAncestor reports whether pid is this process's parent or an earlier
// ancestor, following each process's parent in /proc/<pid>/stat.
func isAncestor(pid int) (bool, error) {
	p := os.Getppid()
	for range 4096 {
		if p == pid {
			return true, nil
		}
		if p <= 1 {
			return false, nil
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p))
		if err != nil {
			return false, err
		}
		// "pid (comm) state ppid ...": comm may hold spaces and parentheses.
		i := bytes.LastIndexByte(b, ')')
		var fields []string
		if i >= 0 {
			fields = strings.Fields(string(b[i+1:]))
		}
		if len(fields) < 2 {
			return false, fmt.Errorf("parse /proc/%d/stat", p)
		}
		next, err := strconv.Atoi(fields[1])
		if err != nil {
			return false, fmt.Errorf("parse /proc/%d/stat: %w", p, err)
		}
		p = next
	}
	return false, errors.New("no end to this process's ancestry")
}

// requireOwnMountNamespace fails t, before anything is mounted, unless this
// process runs in a mount namespace other than the one its A2 parent was in.
// mountNSEnv must name an ancestor of this process: the parent
// InMountNamespace started it from, directly or through a process started
// inside the namespace (InOwnProcess). Descriptor parentNSFD must refer to a
// mount namespace (NS_GET_NSTYPE) whose device and inode are the ones the
// variable records, and this process's own mount namespace must differ. A
// stale or inherited value names a process that did not start this one, or
// comes without the descriptor, or names this process's own namespace, and
// fails t: never a skip, never a mount.
func requireOwnMountNamespace(t *testing.T) {
	t.Helper()
	marker := os.Getenv(mountNSEnv)
	pidText, recorded, ok := strings.Cut(marker, ":")
	pid, err := strconv.Atoi(pidText)
	if !ok || err != nil || pid <= 0 {
		t.Fatalf("A2 refuses to mount: %s=%q does not name a parent process and its mount namespace", mountNSEnv, marker)
	}
	switch ancestor, err := isAncestor(pid); {
	case err != nil:
		t.Fatalf("A2 refuses to mount: cannot tell whether process %d, which %s names, started this one: %v", pid, mountNSEnv, err)
	case !ancestor:
		t.Fatalf("A2 refuses to mount: process %d, which %s names, did not start this one", pid, mountNSEnv)
	}
	kind, _, errno := syscall.Syscall(syscall.SYS_IOCTL, parentNSFD, nsGetNSType, 0)
	if errno != 0 || kind != syscall.CLONE_NEWNS {
		t.Fatalf("A2 refuses to mount: descriptor %d is not the parent's mount namespace (NS_GET_NSTYPE: %d, %v)", parentNSFD, kind, errno)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(parentNSFD, &st); err != nil {
		t.Fatalf("A2 refuses to mount: stat descriptor %d: %v", parentNSFD, err)
	}
	if parent := fmt.Sprintf("%d:%d", st.Dev, st.Ino); parent != recorded {
		t.Fatalf("A2 refuses to mount: descriptor %d refers to mount namespace %s, not the %s that %s records", parentNSFD, parent, recorded, mountNSEnv)
	}
	self, err := namespaceOf("/proc/self/ns/mnt")
	if err != nil {
		t.Fatalf("A2 refuses to mount: read this process's mount namespace: %v", err)
	}
	if self == recorded {
		t.Fatalf("A2 refuses to mount: this process shares mount namespace %s with process %d, which started it", self, pid)
	}
	proven.Store(true)
}

// passOnParentNamespace gives a process InOwnProcess starts inside A2's
// namespace the parent's mount namespace at its own parentNSFD, so it can
// prove its isolation as this process did; only from a process that proved
// its own, and as a duplicate, so this process's parentNSFD stays open.
func passOnParentNamespace() ([]*os.File, error) {
	if !proven.Load() {
		return nil, nil
	}
	fd, err := syscall.Dup(parentNSFD)
	if err != nil {
		return nil, fmt.Errorf("duplicate the A2 parent's mount namespace: %w", err)
	}
	syscall.CloseOnExec(fd)
	return []*os.File{os.NewFile(uintptr(fd), "A2 parent mount namespace")}, nil
}

// probeMounts makes the namespace's mounts private, then binds one new
// directory onto another and detaches it, once, at the top of the child's
// test. A namespace that withholds mounts (EPERM, EACCES: an unprivileged
// user namespace whose capabilities a security module withholds, as Ubuntu's
// AppArmor does under kernel.apparmor_restrict_unprivileged_userns) skips the
// whole test with the reason, never one leaf at a time, so the parent reports
// SKIP rather than a PASS over skipped rows. Any other mount error fails t.
func probeMounts(t *testing.T) {
	t.Helper()
	check := func(what string, err error) {
		t.Helper()
		switch {
		case err == nil:
		case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
			t.Skipf("A2 cannot %s in its user namespace (%v): unprivileged user namespaces are restricted here, for example by AppArmor's kernel.apparmor_restrict_unprivileged_userns", what, err)
		default:
			t.Fatalf("A2 mount probe: %s: %v", what, err)
		}
	}
	// Belt and braces: a mount namespace owned by a new user namespace
	// already receives the host's mounts as slaves, so nothing propagates
	// back.
	check("make the namespace's mounts private", mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""))
	src, dst := t.TempDir(), t.TempDir()
	check("bind-mount a directory", mount(src, dst, "", syscall.MS_BIND, ""))
	if err := syscall.Unmount(dst, syscall.MNT_DETACH); err != nil {
		t.Fatalf("A2 mount probe: detach the probe bind at %s: %v", dst, err)
	}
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
// It proves the namespace is this process's own before the mount
// (requireOwnMountNamespace). InMountNamespace's probe already showed the
// namespace can bind-mount, so a mount error fails t. The bind is undone in
// t's cleanup, before the temp root is removed.
func EnterBindMountAlias(t *testing.T) (real, alias string) {
	t.Helper()
	requireOwnMountNamespace(t)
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
	if err := mount(real, alias, "", syscall.MS_BIND, ""); err != nil {
		t.Fatalf("bind-mount %s at %s: %v (the namespace's probe bind succeeded)", real, alias, err)
	}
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
