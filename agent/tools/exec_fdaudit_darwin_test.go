//go:build darwin

package tools

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSeatbeltAuditReplacementExcludedFromChild(t *testing.T) {
	requireSeatbeltCapability(t)
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			backend, err := newSeatbeltExecBackend(seatbeltTestCfg())
			if err != nil {
				t.Fatal(err)
			}
			id, err := kernelControlID(seatbeltNetsrcControl)
			if err != nil {
				t.Fatal(err)
			}
			socket, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(socket) }()
			if err := unix.Connect(socket, &unix.SockaddrCtl{ID: id}); err != nil {
				t.Fatal(err)
			}
			// Allocate a free high descriptor so child runtime startup cannot
			// reuse its number and obscure whether the host file was inherited.
			fd, err := unix.FcntlInt(uintptr(socket), unix.F_DUPFD, 200)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(fd) }()
			unix.CloseOnExec(socket)
			replacement, err := unix.Open(filepath.Join(t.TempDir(), "replacement"),
				unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = unix.Close(replacement) }()

			swapped := false
			backend.(*seatbeltBackend).beforeLaunch = func() {
				if swapped {
					return
				}
				flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
				if err != nil || flags != 0 {
					t.Errorf("F_GETFD(%d) after netsrc classification = %d, %v; want unchanged flags", fd, flags, err)
				}
				// Replace the recognized socket after the audit has finished.
				// Dup2 does not take ForkLock, just as concurrent host code can.
				done := make(chan error, 1)
				go func() { done <- unix.Dup2(replacement, fd) }()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				swapped = true
			}
			// Use a system shell so this proof also runs under -race: the
			// sanitizer in a Go helper cannot start under the Seatbelt profile.
			script := fmt.Sprintf("if ( : <&%d ) 2>/dev/null; then echo FD-AUDIT-INHERITED; else echo FD-AUDIT-EXCLUDED; fi", fd)
			spec := execSpec{
				Path: "/bin/sh", Argv: []string{"/bin/sh", "-c", script},
				Dir: canonTempDirT(t), ExeIdentity: execIdentityOf(t, "/bin/sh"),
				Env: []string{"PATH=/usr/bin:/bin"}, Screen: testScreen(),
			}
			spec.WorkspaceRoot = spec.Dir
			var output string
			var code int
			if background {
				out := &lockedBuffer{}
				proc, startErr := backend.Start(spec, out, out)
				if startErr != nil {
					t.Fatal(startErr)
				}
				defer func() { _ = proc.Kill() }()
				code, _, err = proc.Wait()
				output = out.String()
			} else {
				res, runErr := backend.Run(t.Context(), spec)
				code, err, output = res.ExitCode, runErr, string(res.Stdout)+string(res.Stderr)
			}
			if err != nil || code != 0 || !strings.Contains(output, "FD-AUDIT-EXCLUDED") {
				t.Fatalf("Seatbelt child after replacement = exit %d, %v, %q; want the replacement excluded", code, err, output)
			}
			if !swapped {
				t.Fatal("Seatbelt launch did not exercise descriptor replacement")
			}
			flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
			if err != nil || flags != 0 {
				t.Fatalf("F_GETFD(%d) after spawn = %d, %v; want the replacement unchanged", fd, flags, err)
			}
			// A host spawn must see the descriptor, proving the shell can
			// distinguish exclusion from a redirection or probe failure.
			control := exec.CommandContext(t.Context(), "/bin/sh", "-c", script)
			control.Env = []string{"PATH=/usr/bin:/bin"}
			out, err := control.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "FD-AUDIT-INHERITED" {
				t.Fatalf("host control after replacement = %q, %v; want the replacement inherited", out, err)
			}
		})
	}
}
