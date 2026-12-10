package main

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A pathname Unix socket in the shared workspace is reachable from inside
// Bubblewrap: an honest, documented limit of IP-only network denial, not a
// denial this test claims. Linux only, so the darwin run has no skip.
func TestNativeWiringBwrapUnixSocketIsReachable(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		if os.Getenv("GO_LLM_REQUIRE_BWRAP") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_BWRAP=1 but python3, which dials the socket, is missing: %v", err)
		}
		t.Skipf("python3 dials the socket: %v", err)
	}
	config, root := golemWorkspace(t)
	policy := nativePolicyForTest(t, root)
	withGolem(t, config, root, policy, []string{"-allow-exec"}, func(sess *replSession) {
		sock := filepath.Join(sess.root, "s.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		accepted := make(chan struct{}, 1)
		go func() {
			if conn, err := ln.Accept(); err == nil {
				_ = conn.Close()
				accepted <- struct{}{}
			}
		}()
		res := invokeTool(context.Background(), t, sess.tools, "run_command", map[string]any{"argv": []string{
			"python3", "-c", "import socket, sys; socket.socket(socket.AF_UNIX).connect(sys.argv[1])", sock}})
		select {
		case <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatalf("the workspace socket was not reached; the documented limit changed:\n%s", res.Content)
		}
	})
}

// TestNativeWiringToolchainNotice: a -sandbox-read-root given as a symlink,
// and a GOMODCACHE typed through that link, reach the Bubblewrap session
// through run() in the root's canonical spelling, and the startup permissions
// notice shows that spelling and every variable a command gets (#883).
func TestNativeWiringToolchainNotice(t *testing.T) {
	out, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	goRoot := canonicalDir(t, strings.TrimSpace(string(out)))
	config, root := golemWorkspace(t)
	policy := nativePolicyForTest(t, root)
	real := canonicalDir(t, t.TempDir())
	link := filepath.Join(t.TempDir(), "toolchain")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	wantRoots := []string{goRoot, real}
	slices.Sort(wantRoots)
	wantEnv := []string{"GOCACHE=<private temp>/gocache", "GOFLAGS=-buildvcs=false", "GOMODCACHE=" + real, "GOPROXY=off", "GOTOOLCHAIN=local"}
	flags := []string{"-allow-exec", "-sandbox-read-root", goRoot, "-sandbox-read-root", link,
		"-sandbox-env", "GOMODCACHE=" + link, "-sandbox-env", "GOPROXY=off", "-sandbox-env", "GOTOOLCHAIN=local",
		"-sandbox-env", "GOFLAGS=-buildvcs=false", "-sandbox-temp-env", "GOCACHE"}
	lines := withGolem(t, config, root, policy, flags, func(sess *replSession) {
		got := sess.runtime.EffectivePermissions().Command
		if !slices.Equal(got.ReadOnlyRoots, wantRoots) || !slices.Equal(got.Env, wantEnv) {
			t.Errorf("Command = %+v, want roots %q and Env %q", got, wantRoots, wantEnv)
		}
	})
	const sockets = "limits=IP network namespace isolated; pathname Unix sockets reachable inside the shared workspace"
	const mounts = " remain a channel; reviewed read-only system mounts, "
	const after = "workspace/snapshot and private temp; all capabilities dropped by the backend"
	quoted := func(values []string) string {
		var out []string
		for _, v := range values {
			out = append(out, strconv.Quote(v))
		}
		return "[" + strings.Join(out, ", ") + "]"
	}
	want := sockets + " or a declared read-only root" + mounts + "declared read-only roots, " + after + " read-only-roots=" + quoted(wantRoots) + " env=" + quoted(wantEnv)
	if !strings.Contains(lines[0], want) || strings.Contains(lines[0], link) {
		t.Fatalf("startup notice %q, want %q and not the link %s", lines[0], want, link)
	}
	lines = withGolem(t, config, root, policy, []string{"-allow-exec"}, func(*replSession) {})
	if !strings.Contains(lines[0], sockets+mounts+after+" scratch=") {
		t.Fatalf("default bwrap permissions changed: %s", lines[0])
	}

	home := canonicalDir(t, os.Getenv("HOME")) // golemWorkspace set a fresh test home.
	ssh := filepath.Join(home, ".ssh")
	if err := os.Mkdir(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"home", []string{"-sandbox", "bwrap", "-sandbox-read-root", home}, "is or covers the home directory"},
		{"workspace", []string{"-sandbox", "bwrap", "-sandbox-read-root", root}, "overlaps the workspace root"},
		{"empty", []string{"-sandbox", "bwrap", "-sandbox-read-root", ""}, "-sandbox-read-root must not be empty"},
		{"proxy", []string{"-sandbox", "bwrap", "-sandbox-env", "GOPROXY=https://proxy.golang.org"}, `GOPROXY accepts only "off"`},
		{"host", []string{"-sandbox-read-root", real}, "-sandbox-read-root requires -sandbox seatbelt or -sandbox bwrap"},
		{"developer-dir", []string{"-sandbox", "bwrap", "-sandbox-developer-dir"}, "-sandbox-developer-dir requires -sandbox seatbelt"},
		{"excluded", []string{"-sandbox", "bwrap", "-sandbox-read-root", ssh}, "excluded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, out, diag := runTestFiles(t)
			args := append([]string{"-config", config, "-root", root, "-allow-exec"}, tc.flags...)
			err := run(args, in, out, diag)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error()+readRunTestFile(t, diag), "https://proxy.golang.org") {
				t.Fatalf("startup refusal = %v, want %q with no proxy URL", err, tc.want)
			}
		})
	}
}
