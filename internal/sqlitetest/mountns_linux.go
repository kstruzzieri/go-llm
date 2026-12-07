package sqlitetest

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// mountNSEnv carries, from InMountNamespace's parent to its child,
// "<nonce>:<inode>": a nonce made for that one child, and the inode of the
// pipe holding its proof at descriptor proofFD (requireOwnMountNamespace).
// An environment value alone, stale or inherited, comes without that pipe.
const mountNSEnv = "GO_LLM_SQLITETEST_MOUNTNS"

// proofFD is the descriptor at which InMountNamespace's child reads its
// proof: the read end of a pipe holding "<nonce> <namespace>", the parent's
// nonce and its own /proc/self/ns/mnt link, written and closed for writing
// before the child starts. A pipe carries the proof where a reference to the
// parent's namespace cannot: the kernel refuses to stat the parent's
// /proc/<pid>/ns/mnt across user namespaces, and AppArmor's restricted user
// namespaces refuse to stat even a passed namespace descriptor.
const proofFD = 3

// proofDenied and mountsDenied are in the reasons InMountNamespace's child
// skips for (requireOwnMountNamespace, probeMounts): the only skips its
// parent takes from it (reportChild).
const (
	proofDenied  = "A2 cannot read its isolation proof"
	mountsDenied = "in its user namespace"
)

// proof is the proof this process read and checked, set only once
// requireOwnMountNamespace passed: InOwnProcess passes it on, and
// EnterBindMountAlias mounts only after it.
var proof atomic.Pointer[string]

func init() { passOnFiles = passOnProof }

// mount is syscall.Mount. A test replaces it to show that a refused child
// never reaches a mount, and that a namespace refusing mounts skips A2.
var mount = syscall.Mount

// runChild runs InMountNamespace's child. A test replaces it to show what a
// refused namespaced start reports.
var runChild = (*exec.Cmd).CombinedOutput

// readFD and readlink are the reads requireOwnMountNamespace's proof takes:
// what proofFD is, the proof on it, and this process's own mount namespace. A
// test replaces them to show that an environment denying any of them skips
// A2.
var (
	readFD   = syscall.Read
	readlink = os.Readlink
)

// InMountNamespace runs the calling top-level test again, in a child process
// in a new user and mount namespace, where EnterBindMountAlias can bind-mount
// without changing the host's mounts (#891 A2). In the parent it waits for the
// child, logs the child's output, passes, fails or skips t as the child did,
// and returns false: the caller returns. In the child it returns true, after
// proving it has a mount namespace of its own (requireOwnMountNamespace) and
// that the namespace can bind-mount (probeMounts).
//
// It skips t when the namespaced start is refused (namespaceRefused), and the
// child skips t, at its top level, when the namespace denies the proof's
// reads or refuses mounts; RequireA2Env=1 fails t instead of each such skip.
// A child that skips for any other reason fails t.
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
	self, err := os.Readlink("/proc/self/ns/mnt")
	if err != nil {
		t.Fatalf("read this process's mount namespace: %v", err)
	}
	nonce := rand.Text()
	r, marker, err := proofPipe(nonce, nonce+" "+self)
	if err != nil {
		t.Fatalf("write the A2 child's proof: %v", err)
	}
	defer func() { _ = r.Close() }()
	run := flag.Lookup("test.run").Value.String()
	skip := flag.Lookup("test.skip").Value.String()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+run,
		"-test.skip="+skipOtherTopLevelTests(name, skip), FramedVerbose, "-test.count=1")
	cmd.Env = append(os.Environ(), marker)
	cmd.ExtraFiles = []*os.File{r} // proofFD in the child
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	out, err := runChild(cmd)
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		var plain error
		if namespaceRefused(err, func() error { plain = startsWithoutNamespaces(t); return plain }) {
			skipA2(t, "A2's start in a new user and mount namespace was refused (%v), while the test binary starts without the namespaces; Go reports a refused clone, a refused uid or gid map and an exec refused inside the namespace alike", err)
		}
		if plain != nil {
			t.Fatalf("start the A2 child in a new user and mount namespace: %v; without them: %v (not a namespace refusal: the test binary does not start)", err, plain)
		}
		t.Fatalf("start the A2 child in a new user and mount namespace: %v (not a namespace refusal: the test binary did not start)", err)
	}
	reportChild(t, "the A2 child, in its own user and mount namespace", out, err, proofDenied, mountsDenied)
	return false
}

// skipOtherTopLevelTests confines the child to name while Go's test runner
// applies the parent's original run and skip filters to its subtests. Go
// splits filters on ungrouped / and |, so rewriting the run expression would
// have to reproduce the testing package's filter grammar.
func skipOtherTopLevelTests(name, skip string) string {
	// A different Go test identifier either extends name, ends earlier, or
	// differs at some character. Identifiers contain no regexp metacharacters.
	other := []string{name + "."}
	for i, c := range name {
		other = append(other, name[:i]+"($|[^"+string(c)+"])")
	}
	pattern := "^(" + strings.Join(other, "|") + ")"
	if skip != "" {
		pattern += "|" + skip
	}
	return pattern
}

// namespaceRefused reports whether err, from starting InMountNamespace's
// child, can be the namespaced start refused: EPERM (user namespaces
// disabled for this user, a seccomp filter refusing the clone, as Docker's
// default profile does, a refused uid or gid map, or an exec refused inside
// the new namespace), EINVAL (no namespace support), ENOSPC or EUSERS (a
// namespace limit reached), and the same binary starts without the
// namespaces (startsPlain returns nil). Go reports a refused clone and an
// error after it alike (syscall.forkExec returns both as a bare Errno), so
// this is all that can be known. Anything else, EACCES and ENOENT included,
// or one of these when the binary does not start without the namespaces
// either, is a failure to start the test binary.
func namespaceRefused(err error, startsPlain func() error) bool {
	for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EINVAL, syscall.ENOSPC, syscall.EUSERS} {
		if errors.Is(err, errno) {
			return startsPlain() == nil
		}
	}
	return false
}

// startsWithoutNamespaces starts the test binary as InMountNamespace starts
// its child, without the new namespaces, the proof and the test, and returns
// nil if it started, whatever its exit.
func startsWithoutNamespaces(t *testing.T) error {
	err := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$", "-test.count=1").Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil
	}
	return err
}

// proofPipe returns the read end of a pipe that holds text and is closed for
// writing, to pass to a child at proofFD, and the mountNSEnv entry naming
// nonce and that pipe.
func proofPipe(nonce, text string) (*os.File, string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	_, err = io.WriteString(w, text)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	var st syscall.Stat_t
	if err == nil {
		err = syscall.Fstat(int(r.Fd()), &st)
	}
	if err != nil {
		_ = r.Close()
		return nil, "", err
	}
	return r, fmt.Sprintf("%s=%s:%d", mountNSEnv, nonce, st.Ino), nil
}

// readProof reads the proof at descriptor proofFD, and touches that
// descriptor only once its link names the pipe the marker records
// (pipe:[<inode>]): an inherited descriptor, a foreign pipe or file or the Go
// runtime's own cgroup file, is refused unread, its offset, queued bytes and
// flags as they were. The proof's own pipe was closed for writing before
// this process started, so the read ends.
func readProof(pipe string) (string, error) {
	kind, err := readlink(fmt.Sprintf("/proc/self/fd/%d", proofFD))
	if err != nil {
		return "", err
	}
	if kind != pipe {
		return "", fmt.Errorf("it is %s, not the proof's %s; left untouched", kind, pipe)
	}
	var text []byte
	buf := make([]byte, 512)
	for len(text) <= 4096 {
		n, err := readFD(proofFD, buf)
		switch {
		case errors.Is(err, syscall.EINTR):
		case err != nil:
			return "", err
		case n == 0:
			return string(text), nil
		default:
			text = append(text, buf[:n]...)
		}
	}
	return "", errors.New("longer than any A2 proof")
}

// requireOwnMountNamespace ends t, before anything is mounted, unless this
// process runs in a mount namespace other than the one its A2 parent was in.
// mountNSEnv must name a nonce and the pipe at descriptor proofFD; that pipe
// must hold the same nonce and a mount namespace, and this process's own
// mount namespace must differ from it. A stale or inherited value comes
// without that pipe, or with a proof that does not repeat it, or with this
// process's own namespace, and fails t. An environment that denies one of
// the reads (EACCES, EPERM: AppArmor's restricted user namespaces) skips t,
// at the child's top level, with nothing mounted (skipA2). Never a mount
// without the proof.
func requireOwnMountNamespace(t *testing.T) {
	t.Helper()
	marker := os.Getenv(mountNSEnv)
	denied := func(what string, err error) {
		t.Helper()
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			skipA2(t, proofDenied+" (%s: %v), so nothing was mounted: unprivileged user namespaces are restricted here, for example by AppArmor's kernel.apparmor_restrict_unprivileged_userns", what, err)
		}
	}
	nonce, ino, _ := strings.Cut(marker, ":")
	if _, err := strconv.ParseUint(ino, 10, 64); nonce == "" || err != nil {
		t.Fatalf("A2 refuses to mount: %s=%q does not name a nonce and the proof's pipe", mountNSEnv, marker)
	}
	text, err := readProof("pipe:[" + ino + "]")
	if err != nil {
		denied(fmt.Sprintf("descriptor %d", proofFD), err)
		t.Fatalf("A2 refuses to mount: read descriptor %d, the proof %s=%q needs: %v", proofFD, mountNSEnv, marker, err)
	}
	got, parent, _ := strings.Cut(text, " ")
	if got != nonce {
		t.Fatalf("A2 refuses to mount: descriptor %d does not carry the nonce %s=%q holds", proofFD, mountNSEnv, marker)
	}
	_ = syscall.Close(proofFD) // the proof's own pipe, read to its end
	if !strings.HasPrefix(parent, "mnt:[") || !strings.HasSuffix(parent, "]") {
		t.Fatalf("A2 refuses to mount: descriptor %d names %q, not a mount namespace", proofFD, parent)
	}
	self, err := readlink("/proc/self/ns/mnt")
	if err != nil {
		denied("this process's mount namespace", err)
		t.Fatalf("A2 refuses to mount: read this process's mount namespace: %v", err)
	}
	if self == parent {
		t.Fatalf("A2 refuses to mount: this process shares mount namespace %s with the process that started it", self)
	}
	proof.Store(&text)
}

// passOnProof gives a process InOwnProcess starts inside A2's namespace the
// proof this process checked, in a pipe of its own at its proofFD, and the
// mountNSEnv entry naming it, so it can prove its isolation as this process
// did; only from a process that proved its own.
func passOnProof() ([]*os.File, []string, error) {
	p := proof.Load()
	if p == nil {
		return nil, nil, nil
	}
	nonce, _, _ := strings.Cut(*p, " ")
	r, marker, err := proofPipe(nonce, *p)
	if err != nil {
		return nil, nil, fmt.Errorf("pass on the A2 proof: %w", err)
	}
	return []*os.File{r}, []string{marker}, nil
}

// probeMounts makes the namespace's mounts private, then binds one new
// directory onto another and detaches it, once, at the top of the child's
// test. A namespace that withholds mounts (EPERM, EACCES: an unprivileged
// user namespace whose capabilities a security module withholds, as Ubuntu's
// AppArmor does under kernel.apparmor_restrict_unprivileged_userns) skips the
// whole test with the reason (skipA2), never one leaf at a time, so the
// parent reports SKIP rather than a PASS over skipped rows. Any other mount
// error fails t.
func probeMounts(t *testing.T) {
	t.Helper()
	check := func(what string, err error) {
		t.Helper()
		switch {
		case err == nil:
		case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES):
			skipA2(t, "A2 cannot %s "+mountsDenied+" (%v): unprivileged user namespaces are restricted here, for example by AppArmor's kernel.apparmor_restrict_unprivileged_userns", what, err)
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
// It mounts only in a process whose isolation InMountNamespace proved
// (requireOwnMountNamespace), and fails t otherwise. InMountNamespace's probe
// already showed the namespace can bind-mount, so a mount error fails t. The
// bind is undone in t's cleanup, before the temp root is removed.
func EnterBindMountAlias(t *testing.T) (real, alias string) {
	t.Helper()
	if proof.Load() == nil {
		t.Fatal("A2 refuses to mount: this process has not proven a mount namespace of its own (InMountNamespace's child proves it first)")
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
