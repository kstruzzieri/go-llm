//go:build unix

package mcpclient

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"testing"
)

// inheritableAtInit records any descriptors above stdio still missing
// FD_CLOEXEC after init runs: empty unless the sanitizer failed.
var inheritableAtInit []int

// init makes this test process a clean native-sandbox parent, mirroring
// agent/tools' platformTestSetup, golem's test init, and cmd/golem's test init.
// CI runners (observed: GitHub Actions on Linux and macOS) leak an inheritable
// descriptor into test processes, which causes both native backends'
// fail-closed descriptor audit (rejectInheritableFDs) to refuse every spawn in
// TestNativeSandboxMCPBehavioral. Marking an inherited descriptor close-on-exec
// only changes what future children of this test process inherit; the owner's
// use of its own copy is untouched, and production keeps the strict audit.
func init() {
	for _, fd := range descriptorsAboveStdio() {
		syscall.CloseOnExec(fd)
	}
	inheritableAtInit = inheritableFDs()
}

// descriptorsAboveStdio lists this process's open descriptors above stdio,
// read from /proc/self/fd on Linux and /dev/fd elsewhere.
func descriptorsAboveStdio() []int {
	dir := "/dev/fd"
	if runtime.GOOS == "linux" {
		dir = "/proc/self/fd"
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	selfFD := int(f.Fd())
	names, _ := f.Readdirnames(-1)
	_ = f.Close()
	var fds []int
	for _, name := range names {
		if fd, err := strconv.Atoi(name); err == nil && fd > 2 && fd != selfFD {
			fds = append(fds, fd)
		}
	}
	slices.Sort(fds)
	return fds
}

// inheritableFDs lists open descriptors above stdio without FD_CLOEXEC, read
// via F_GETFD independently of the sanitizer.
func inheritableFDs() []int {
	var fds []int
	for _, fd := range descriptorsAboveStdio() {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0)
		if errno == 0 && flags&syscall.FD_CLOEXEC == 0 {
			fds = append(fds, fd)
		}
	}
	return fds
}

func TestInheritedDescriptorsAreCloseOnExec(t *testing.T) {
	if len(inheritableAtInit) != 0 {
		t.Fatalf("descriptors %v are inheritable; the native fd audit would refuse every spawn", inheritableAtInit)
	}
}

func TestInheritedDescriptorsSanitizedInSubprocess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = r.Close()
		_ = w.Close()
	}()
	// ExtraFiles passes fd 3 into the child test binary with FD_CLOEXEC cleared,
	// reproducing the inheritable pipe descriptor GitHub Actions runners leak.
	cmd := exec.Command(exe, "-test.run=^TestInheritedDescriptorsAreCloseOnExec$")
	cmd.ExtraFiles = []*os.File{r}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test binary failed with inherited fd: %v\n%s", err, out)
	}
}
