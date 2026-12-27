//go:build darwin

package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kstruzzieri/go-llm/agent"
)

// writeFakeSandboxExec writes an executable shell script standing in for
// /usr/bin/sandbox-exec in probe tests.
func writeFakeSandboxExec(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "sandbox-exec")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// probeBackend builds a *seatbeltBackend for probe tests: a given sandbox-exec
// path (real or a fake applier), an isolated temp base so the probe's
// throwaway workspace and prepare's private temp never touch /private/tmp, and
// a fixed system-root set. systemRootsErr, when set, makes prepare fail.
func probeBackend(t *testing.T, execPath string) *seatbeltBackend {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &seatbeltBackend{
		execPath:    execPath,
		runner:      unixRunner{},
		starter:     unixStarter{},
		tempBase:    base,
		systemRoots: func(string) ([]string, error) { return []string{"/usr/lib", "/bin"}, nil },
		inspect:     inspectSandboxWorkspaceNamed,
	}
}

func TestProbeSeatbeltFileChecks(t *testing.T) {
	dir := t.TempDir()
	nonexec := filepath.Join(dir, "sandbox-exec")
	if err := os.WriteFile(nonexec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"missing":        filepath.Join(dir, "missing"),
		"directory":      dir,
		"non-executable": nonexec,
	}
	for name, path := range tests {
		t.Run(name, func(t *testing.T) {
			err := probeSeatbelt(context.Background(), probeBackend(t, path))
			if err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("probe must fail naming the path: %v", err)
			}
		})
	}
}

// TestProbeSeatbeltNestedSandboxShape drives the real probe through a stand-in
// binary reproducing the observed nested-sandbox failure: exists, executable,
// but cannot apply a profile. A stat-only check would pass here; the active
// probe must fail and carry the diagnostic.
func TestProbeSeatbeltNestedSandboxShape(t *testing.T) {
	fake := writeFakeSandboxExec(t,
		"echo 'sandbox_apply: Operation not permitted' >&2\nexit 1\n")
	err := probeSeatbelt(context.Background(), probeBackend(t, fake))
	if err == nil || !strings.Contains(err.Error(), "Operation not permitted") {
		t.Fatalf("probe must surface the sandbox_apply diagnostic: %v", err)
	}
}

// TestProbeSeatbeltAppliesRenderedProfile pins what the probe applies: the
// backend's own rendered profile (not a fixed one), reaching /usr/bin/true
// through /usr/bin/env, in a throwaway 0700 workspace under the backend's temp
// base. The fake applier records its argv, cwd and TMPDIR. Byte-exact profile
// content is the golden test's job; here we check the probe renders a scoped
// deny-default profile for the probe workspace and gates the network rule on
// the config.
func TestProbeSeatbeltAppliesRenderedProfile(t *testing.T) {
	for _, allowNetwork := range []bool{false, true} {
		t.Run(fmt.Sprintf("network=%t", allowNetwork), func(t *testing.T) {
			dir := t.TempDir()
			argsFile := filepath.Join(dir, "args")
			envFile := filepath.Join(dir, "env")
			// NUL-separate the args: the profile is multi-line, so a newline
			// separator would split it.
			fake := writeFakeSandboxExec(t,
				"printf '%s\\0' \"$@\" > '"+argsFile+"'\n"+
					"printf 'PWD=%s\\nTMPDIR=%s\\n' \"$PWD\" \"$TMPDIR\" > '"+envFile+"'\n")
			b := probeBackend(t, fake)
			b.allowNetwork = allowNetwork
			if err := probeSeatbelt(context.Background(), b); err != nil {
				t.Fatalf("probe of a working applier failed: %v", err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
			// argv to the fake: -p <profile> /usr/bin/env /usr/bin/true
			if len(args) != 4 || args[0] != "-p" || args[2] != seatbeltProbeExe || args[3] != "/usr/bin/true" {
				t.Fatalf("probe argv = %q, want [-p <profile> %s /usr/bin/true]", args, seatbeltProbeExe)
			}
			profile := args[1]
			if !strings.HasPrefix(profile, "(version 1)\n(deny default)\n") {
				t.Fatalf("probe profile is not deny-default:\n%s", profile)
			}
			if !strings.Contains(profile, "(allow process-exec*\n") {
				t.Fatalf("probe profile has no scoped exec rule:\n%s", profile)
			}
			if strings.Contains(profile, "(allow process-exec*)\n") {
				t.Fatalf("probe profile has a bare (unscoped) exec rule:\n%s", profile)
			}
			if got := strings.Contains(profile, "(allow network*)"); got != allowNetwork {
				t.Fatalf("network rule present = %t, want %t:\n%s", got, allowNetwork, profile)
			}
			// The probe workspace is the profile's workspace root, under the
			// backend's temp base.
			meta, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatal(err)
			}
			pwd := ""
			for _, l := range strings.Split(string(meta), "\n") {
				if v, ok := strings.CutPrefix(l, "PWD="); ok {
					pwd = v
				}
			}
			if filepath.Dir(pwd) != b.tempBase || !strings.Contains(filepath.Base(pwd), "probe") {
				t.Fatalf("probe workspace %q is not a probe dir under %q", pwd, b.tempBase)
			}
			if !strings.Contains(profile, "(subpath \""+pwd+"\")") {
				t.Fatalf("probe profile does not scope to the probe workspace %q:\n%s", pwd, profile)
			}
		})
	}
}

// TestProbeSeatbeltRejectsProfileTheHostRejects is C2's reason to exist: a host
// that rejects a rule the real profile uses (here the hw. sysctl-name-prefix)
// must fail startup, even though the old fixed probe profile — which had no
// such rule — would have applied cleanly. The control shows the same fake
// accepts that old profile.
func TestProbeSeatbeltRejectsProfileTheHostRejects(t *testing.T) {
	// Fake rejects only a profile naming sysctl-name-prefix (exit 65, the
	// sandbox-exec parse-error shape); anything else applies.
	fake := writeFakeSandboxExec(t,
		"case \"$2\" in\n"+
			"  *sysctl-name-prefix*) echo 'sandbox-exec: unbound variable: sysctl-name-prefix' >&2; exit 65;;\n"+
			"esac\nexit 0\n")

	// Control: the old fixed deny-default profile has no sysctl rule, so this
	// same host "accepts" it — exactly the false positive C2 removes.
	const oldFixed = "(version 1)(deny default)(allow process-exec*)(allow file-read*)"
	ctx, cancel := context.WithTimeout(context.Background(), seatbeltProbeTimeout)
	defer cancel()
	ctl := exec.CommandContext(ctx, fake, "-p", oldFixed, "/usr/bin/true")
	if err := ctl.Run(); err != nil {
		t.Fatalf("control: old fixed profile should apply on this fake: %v", err)
	}

	err := probeSeatbelt(context.Background(), probeBackend(t, fake))
	if err == nil || !strings.Contains(err.Error(), "sysctl-name-prefix") {
		t.Fatalf("probe must fail when the host rejects the real profile: %v", err)
	}
	if !strings.Contains(err.Error(), "unavailable on this host") {
		t.Fatalf("probe failure must read as unavailable: %v", err)
	}
}

// TestProbeSeatbeltRealProfileAcceptedOnHost proves the real backend's profile
// applies on this host for both network settings. It is gated like the
// behavioral tests (skip, or fail under GO_LLM_REQUIRE_SEATBELT=1).
func TestProbeSeatbeltRealProfileAcceptedOnHost(t *testing.T) {
	requireSeatbeltCapability(t)
	for _, allowNetwork := range []bool{false, true} {
		t.Run(fmt.Sprintf("network=%t", allowNetwork), func(t *testing.T) {
			if _, err := newSeatbeltExecBackend(SandboxConfig{
				Runtime: SandboxRuntimeSeatbelt, AllowNetwork: allowNetwork,
			}); err != nil {
				t.Fatalf("real profile rejected on this host: %v", err)
			}
		})
	}
}

func TestProbeSeatbeltTimeout(t *testing.T) {
	fake := writeFakeSandboxExec(t, "sleep 5\n")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := probeSeatbelt(ctx, probeBackend(t, fake)); err == nil {
		t.Fatal("hung probe must fail, not block construction forever")
	}
}

func TestProbeSeatbeltSucceedsOnFakeApplier(t *testing.T) {
	fake := writeFakeSandboxExec(t, "exit 0\n")
	if err := probeSeatbelt(context.Background(), probeBackend(t, fake)); err != nil {
		t.Fatalf("probe of a working applier failed: %v", err)
	}
}

// TestProbeSeatbeltReapsProbeDirs proves the probe leaves nothing under the
// temp base, whether the applier succeeds or fails.
func TestProbeSeatbeltReapsProbeDirs(t *testing.T) {
	for name, body := range map[string]string{
		"success": "exit 0\n",
		"failure": "echo boom >&2\nexit 1\n",
	} {
		t.Run(name, func(t *testing.T) {
			b := probeBackend(t, writeFakeSandboxExec(t, body))
			_ = probeSeatbelt(context.Background(), b)
			entries, err := os.ReadDir(b.tempBase)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				names := make([]string, len(entries))
				for i, e := range entries {
					names[i] = e.Name()
				}
				t.Fatalf("probe left directories under the temp base: %q", names)
			}
		})
	}
}

// TestProbeSeatbeltPrepareFailureReapsProbeWorkspace covers a preparation
// failure after the probe workspace exists: the applier must never run, both
// owned directories must be reaped, and construction must fail.
func TestProbeSeatbeltPrepareFailureReapsProbeWorkspace(t *testing.T) {
	ranFile := filepath.Join(t.TempDir(), "ran")
	fake := writeFakeSandboxExec(t, "touch '"+ranFile+"'\nexit 0\n")
	b := probeBackend(t, fake)
	b.systemRoots = func(string) ([]string, error) { return nil, errors.New("synthetic systemRoots failure") }

	err := probeSeatbelt(context.Background(), b)
	if err == nil || !strings.Contains(err.Error(), "synthetic systemRoots failure") {
		t.Fatalf("probe must fail when prepare fails: %v", err)
	}
	if _, statErr := os.Stat(ranFile); statErr == nil {
		t.Fatal("applier ran despite a preparation failure")
	}
	entries, err := os.ReadDir(b.tempBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("preparation failure leaked directories under the temp base: %d", len(entries))
	}
}

// TestProbeSeatbeltCleanupFailureFailsConstruction forces the probe workspace
// to lose its identity while the applier runs (the applier replaces it with a
// fresh directory), so the identity-guarded cleanup refuses. Construction must
// then fail with the cleanup error.
func TestProbeSeatbeltCleanupFailureFailsConstruction(t *testing.T) {
	// Rename the workspace aside rather than remove-and-recreate: a fresh
	// mkdir can reuse the inode number and mask the swap (see the TOCTOU
	// inode-reuse lesson), so move the original out of the way and create a
	// new directory at the path, guaranteeing a distinct identity.
	fake := writeFakeSandboxExec(t, "d=\"$PWD\"\ncd /\nmv \"$d\" \"$d.gone\"\nmkdir \"$d\"\nexit 0\n")
	err := probeSeatbelt(context.Background(), probeBackend(t, fake))
	if err == nil || !strings.Contains(err.Error(), "cleanup") {
		t.Fatalf("a refused probe cleanup must fail construction: %v", err)
	}
}

func TestProbeSeatbeltPrivateTempCleanupJoinsFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  execResult
		err  error
		want string
	}{
		{name: "success"},
		{name: "nonzero", res: execResult{ExitCode: 65}, want: "exit 65"},
		{name: "diagnostic", res: execResult{ExitCode: 65, Stderr: []byte("synthetic profile rejection")}, want: "exit 65: synthetic profile rejection"},
		{name: "timeout", err: context.DeadlineExceeded, want: "context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := probeBackend(t, writeFakeSandboxExec(t, "exit 0\n"))
			var ws, temp string
			b.runner = &captureRunner{
				res: tc.res, err: tc.err,
				during: func(s execSpec) {
					ws = s.WorkspaceRoot
					temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
				},
			}
			err := probeSeatbelt(context.Background(), b)
			if err == nil || !strings.Contains(err.Error(), "probe private temp cleanup failed") {
				t.Fatalf("probe must report its refused private-temp cleanup: %v", err)
			}
			if tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("probe lost its original failure %q: %v", tc.want, err)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Errorf("probe lost its error identity: %v", err)
			}
			if _, statErr := os.Stat(temp + "-stolen"); statErr != nil {
				t.Errorf("original private temp must remain after refused cleanup: %v", statErr)
			}
			if _, statErr := os.Stat(temp); statErr != nil {
				t.Errorf("cleanup must preserve the replacement directory: %v", statErr)
			}
			if _, statErr := os.Stat(ws); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("private-temp cleanup failure must not skip workspace cleanup: %v", statErr)
			}
		})
	}
}

func TestSeatbeltConstructorRejectsUnenforceableBeforeProbe(t *testing.T) {
	probeCalled := false
	_, err := newSeatbeltExecBackendAt("/usr/bin/sandbox-exec",
		func(context.Context, *seatbeltBackend) error { probeCalled = true; return nil },
		SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: 512})
	if err == nil || !strings.Contains(err.Error(), "MemoryCapMB") {
		t.Fatalf("unenforceable field accepted: %v", err)
	}
	if probeCalled {
		t.Fatal("probe must not run for a rejected config")
	}
}

func TestSeatbeltConstructorFailsClosedOnProbeError(t *testing.T) {
	probeErr := errors.New("sandbox_apply: Operation not permitted")
	backend, err := newSeatbeltExecBackendAt("/usr/bin/sandbox-exec",
		func(context.Context, *seatbeltBackend) error { return probeErr },
		SandboxConfig{Runtime: SandboxRuntimeSeatbelt})
	if backend != nil || !errors.Is(err, probeErr) {
		t.Fatalf("probe failure must fail construction: backend=%T err=%v", backend, err)
	}
}

func TestSeatbeltConstructorSucceedsOnProbeSuccess(t *testing.T) {
	backend, err := newSeatbeltExecBackendAt("/usr/bin/sandbox-exec",
		func(context.Context, *seatbeltBackend) error { return nil },
		SandboxConfig{Runtime: SandboxRuntimeSeatbelt, AllowNetwork: true})
	if err != nil {
		t.Fatal(err)
	}
	sb, ok := backend.(*seatbeltBackend)
	if !ok {
		t.Fatalf("backend = %T, want *seatbeltBackend", backend)
	}
	if !sb.allowNetwork || sb.execPath != "/usr/bin/sandbox-exec" {
		t.Fatalf("backend misconfigured: %+v", sb)
	}
	if sb.runner == nil || sb.starter == nil {
		t.Fatal("backend must carry both host delegates")
	}
}

// TestSeatbeltBackendUsesNativeSpawn pins the production wiring (#712): both
// lifetimes start commands through nativeSpawn, never os/exec. The real probe
// runs against a fake applier, so construction spawns natively on any darwin
// host.
func TestSeatbeltBackendUsesNativeSpawn(t *testing.T) {
	backend, err := newSeatbeltExecBackendAt(writeFakeSandboxExec(t, "exit 0\n"), probeSeatbelt, seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	sb, ok := backend.(*seatbeltBackend)
	if !ok {
		t.Fatalf("backend = %T, want *seatbeltBackend", backend)
	}
	runner, ok := sb.runner.(unixRunner)
	if !ok {
		t.Fatalf("runner = %T, want unixRunner", sb.runner)
	}
	starter, ok := sb.starter.(unixStarter)
	if !ok {
		t.Fatalf("starter = %T, want unixStarter", sb.starter)
	}
	native := reflect.ValueOf(nativeSpawn).Pointer()
	if runner.spawn == nil || reflect.ValueOf(runner.spawn).Pointer() != native {
		t.Error("runner does not spawn through nativeSpawn")
	}
	if starter.spawn == nil || reflect.ValueOf(starter.spawn).Pointer() != native {
		t.Error("starter does not spawn through nativeSpawn")
	}
	// #908: only the Seatbelt foreground runner ends its group on exit.
	if runner.contain == nil || reflect.ValueOf(runner.contain).Pointer() != reflect.ValueOf(runGroupContained).Pointer() {
		t.Error("runner does not run through runGroupContained")
	}
	if host, ok := newPlatformRunner().(unixRunner); !ok || host.contain != nil {
		t.Errorf("host runner = %#v, want a unixRunner with no contain hook", newPlatformRunner())
	}
}

// TestSeatbeltConstructionFailsWhenRegisteredPortsStay: the probe is the
// backend's first native spawn, so a registered-port table that will not
// empty fails construction (design D4) rather than the first command. Not
// parallel: it swaps the package-level guard.
func TestSeatbeltConstructionFailsWhenRegisteredPortsStay(t *testing.T) {
	orig := registeredPortsGuard
	t.Cleanup(func() { registeredPortsGuard = orig })
	registeredPortsGuard = func() error { return errRegisteredPortsNotEmpty }

	backend, err := newSeatbeltExecBackend(seatbeltTestCfg())
	if backend != nil || !errors.Is(err, errRegisteredPortsNotEmpty) {
		t.Fatalf("construction = (%T, %v), want errRegisteredPortsNotEmpty", backend, err)
	}
}

// captureRunner records the spec it was invoked with and returns a canned
// result; the optional during hook runs mid-delegation to model races.
type captureRunner struct {
	spec   execSpec
	res    execResult
	err    error
	called int
	during func(execSpec)
}

func (c *captureRunner) Run(_ context.Context, s execSpec) (execResult, error) {
	c.called++
	c.spec = s
	if c.during != nil {
		c.during(s)
	}
	return c.res, c.err
}

// testSeatbeltBackend builds a backend with fake delegates, an isolated temp
// base, and a fixed system-root set. No real sandbox-exec is involved.
func testSeatbeltBackend(t *testing.T, runner commandRunner) (*seatbeltBackend, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &seatbeltBackend{
		execPath: seatbeltExecPath,
		runner:   runner,
		starter:  unixStarter{},
		tempBase: base,
		systemRoots: func(string) ([]string, error) {
			return []string{"/usr/lib", "/bin"}, nil
		},
		inspect: inspectSandboxWorkspaceNamed,
	}, base
}

func canonTempDirT(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func seatbeltSpec(t *testing.T, ws string) execSpec {
	t.Helper()
	s := execSpec{
		Path:          "/bin/echo",
		Argv:          []string{"echo", "hi"},
		Dir:           ws,
		Env:           []string{"PATH=/usr/bin", "HOME=/Users/nobody"},
		WorkspaceRoot: ws,
		Screen:        testScreen(),
	}
	s.ExeIdentity = execIdentityOf(t, s.Path)
	return s
}

func tmpdirOf(t *testing.T, env []string) string {
	t.Helper()
	var vals []string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "TMPDIR="); ok {
			vals = append(vals, v)
		}
	}
	if len(vals) != 1 {
		t.Fatalf("child env must carry exactly one TMPDIR, got %q", vals)
	}
	return vals[0]
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("temp base not reaped: %q", names)
	}
}

func TestSeatbeltRunRejectsBadWorkspaceRoot(t *testing.T) {
	for name, root := range map[string]string{
		"empty":       "",
		"volume root": "/",
		"unclean":     "/private/tmp/ws/..",
		"relative":    "private/tmp/ws",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &captureRunner{}
			b, base := testSeatbeltBackend(t, fake)
			spec := seatbeltSpec(t, canonTempDirT(t))
			spec.WorkspaceRoot = root
			if _, err := b.Run(context.Background(), spec); err == nil {
				t.Fatal("bad workspace root accepted")
			}
			if fake.called != 0 {
				t.Fatal("delegate ran despite rejected root")
			}
			assertEmptyDir(t, base)
		})
	}
}

// TestSeatbeltRunRejectsEmptyArgv guards the argv[1:] slice: a hand-built
// spec with no argv (or no path) must fail closed, never panic, and never
// reach the delegate.
func TestSeatbeltRunRejectsEmptyArgv(t *testing.T) {
	for name, mutate := range map[string]func(*execSpec){
		"nil argv":   func(s *execSpec) { s.Argv = nil },
		"empty argv": func(s *execSpec) { s.Argv = []string{} },
		"empty path": func(s *execSpec) { s.Path = "" },
	} {
		t.Run(name, func(t *testing.T) {
			fake := &captureRunner{}
			b, base := testSeatbeltBackend(t, fake)
			spec := seatbeltSpec(t, canonTempDirT(t))
			mutate(&spec)
			if _, err := b.Run(context.Background(), spec); err == nil {
				t.Fatal("empty argv/path accepted")
			}
			if fake.called != 0 {
				t.Fatal("delegate ran despite empty argv/path")
			}
			assertEmptyDir(t, base)
		})
	}
}

func TestSeatbeltRunWrapsSpec(t *testing.T) {
	fake := &captureRunner{res: execResult{ExitCode: 0, Stdout: []byte("hi")}}
	b, base := testSeatbeltBackend(t, fake)
	ws := canonTempDirT(t)
	spec := seatbeltSpec(t, ws)
	res, err := b.Run(context.Background(), spec)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("run: res=%+v err=%v", res, err)
	}
	got := fake.spec
	if got.Path != seatbeltExecPath {
		t.Fatalf("wrapped Path = %q, want %q", got.Path, seatbeltExecPath)
	}
	if len(got.Argv) != 5 || got.Argv[0] != "sandbox-exec" || got.Argv[1] != "-p" ||
		got.Argv[3] != "/bin/echo" || got.Argv[4] != "hi" {
		t.Fatalf("wrapped argv shape wrong: %q", got.Argv)
	}
	if got.Dir != spec.Dir || got.WorkspaceRoot != ws {
		t.Fatalf("Dir/WorkspaceRoot altered: %+v", got)
	}
	childTemp := tmpdirOf(t, got.Env)
	if filepath.Dir(childTemp) != base {
		t.Fatalf("child TMPDIR %q not under injected base %q", childTemp, base)
	}
	profile := got.Argv[2]
	for _, want := range []string{
		"(deny default)",
		`(subpath "` + ws + `")`,
		`(subpath "` + childTemp + `")`,
		`(literal "/bin/echo")`,
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("profile missing %q:\n%s", want, profile)
		}
	}
	if strings.Contains(profile, "network") {
		t.Fatalf("default profile must not mention network:\n%s", profile)
	}
	assertEmptyDir(t, base) // cleaned after completion
}

// TestSeatbeltRunHostileAmbientTMPDIR pins D5: inherited TMPDIR values are
// command input, never policy. TMPDIR=/ must not become (subpath "/") and
// TMPDIR=$HOME must not smuggle home into the profile.
func TestSeatbeltRunHostileAmbientTMPDIR(t *testing.T) {
	for name, hostile := range map[string]string{
		"volume root": "/",
		"home":        "/Users/nobody",
	} {
		t.Run(name, func(t *testing.T) {
			fake := &captureRunner{}
			b, base := testSeatbeltBackend(t, fake)
			ws := canonTempDirT(t)
			spec := seatbeltSpec(t, ws)
			spec.Env = append(spec.Env, "TMPDIR="+hostile)
			if _, err := b.Run(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			childTemp := tmpdirOf(t, fake.spec.Env)
			// containment: ENV-SEATBELT
			if childTemp == hostile || filepath.Dir(childTemp) != base {
				t.Fatalf("child TMPDIR %q not the private directory", childTemp)
			}
			profile := fake.spec.Argv[2]
			if strings.Contains(profile, `(subpath "`+hostile+`")`) {
				t.Fatalf("hostile TMPDIR %q entered the profile:\n%s", hostile, profile)
			}
		})
	}
}

// TestSeatbeltRunCanonicalExecutableTarget: the read allowance names the
// canonical target, so a symlinked approved path cannot dangle policy on the
// link spelling the kernel never matches against.
func TestSeatbeltRunCanonicalExecutableTarget(t *testing.T) {
	fake := &captureRunner{}
	b, _ := testSeatbeltBackend(t, fake)
	ws := canonTempDirT(t)
	real := filepath.Join(ws, "real-tool")
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ws, "link-tool")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	spec := seatbeltSpec(t, ws)
	spec.Path = link
	spec.Argv = []string{"link-tool"}
	spec.ExeIdentity = execIdentityOf(t, link)
	if _, err := b.Run(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	profile := fake.spec.Argv[2]
	if !strings.Contains(profile, `(literal "`+real+`")`) {
		t.Fatalf("profile missing canonical executable target %q:\n%s", real, profile)
	}
	if fake.spec.Argv[3] != link {
		t.Fatalf("approved argv path rewritten: %q", fake.spec.Argv[3])
	}
}

func TestSeatbeltRunCleanupAndResultTaxonomy(t *testing.T) {
	t.Run("non-zero exit preserved", func(t *testing.T) {
		fake := &captureRunner{res: execResult{ExitCode: 7, Stderr: []byte("boom")}}
		b, base := testSeatbeltBackend(t, fake)
		res, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t)))
		if err != nil || res.ExitCode != 7 || string(res.Stderr) != "boom" {
			t.Fatalf("result altered: res=%+v err=%v", res, err)
		}
		assertEmptyDir(t, base)
	})
	t.Run("runner error propagated and temp cleaned", func(t *testing.T) {
		runErr := errors.New("spawn failed")
		fake := &captureRunner{err: runErr}
		b, base := testSeatbeltBackend(t, fake)
		if _, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t))); !errors.Is(err, runErr) {
			t.Fatalf("Run = %v; want the runner error %v", err, runErr)
		}
		assertEmptyDir(t, base)
	})
	t.Run("collector error cleans temp and skips delegate", func(t *testing.T) {
		fake := &captureRunner{}
		b, base := testSeatbeltBackend(t, fake)
		collectorErr := errors.New("collector down")
		b.systemRoots = func(string) ([]string, error) { return nil, collectorErr }
		if _, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t))); !errors.Is(err, collectorErr) {
			t.Fatalf("Run = %v; want the collector error %v", err, collectorErr)
		}
		if fake.called != 0 {
			t.Fatal("delegate ran despite collector failure")
		}
		assertEmptyDir(t, base)
	})
}

// TestSeatbeltRunReplacementRaceLeavesForeignDir: if the private temp pathname
// is swapped for a foreign directory while the command runs, guarded cleanup
// must neither delete the foreign directory's contents nor claim the original
// was reaped.
func TestSeatbeltRunReplacementRaceLeavesForeignDir(t *testing.T) {
	b, base := testSeatbeltBackend(t, nil)
	var stolen, foreignMarker string
	fake := &captureRunner{during: func(s execSpec) {
		temp := tmpdirOf(t, s.Env)
		stolen = filepath.Join(base, "stolen")
		if err := os.Rename(temp, stolen); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(temp, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignMarker = filepath.Join(temp, "marker")
		if err := os.WriteFile(foreignMarker, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}}
	b.runner = fake
	res, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t)))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("cleanup outcome overwrote the command result: res=%+v err=%v", res, err)
	}
	if _, err := os.Stat(foreignMarker); err != nil {
		t.Fatalf("guarded cleanup deleted the foreign directory's contents: %v", err)
	}
	if _, err := os.Stat(stolen); err != nil {
		t.Fatalf("original temp directory unexpectedly gone: %v", err)
	}
}

type captureStarter struct {
	spec   execSpec
	proc   backgroundProcess
	err    error
	called int
	during func(execSpec)
}

func (c *captureStarter) Start(s execSpec, _, _ io.Writer) (backgroundProcess, error) {
	c.called++
	c.spec = s
	if c.during != nil {
		c.during(s)
	}
	if c.err != nil {
		return nil, c.err
	}
	return c.proc, nil
}

type fakeProcess struct {
	pid           int
	code          int
	managerKilled bool
	waitErr       error
	killErr       error
	killCalls     int
	onWait        func() // run inside the first Wait, as the process exits
}

func (f *fakeProcess) PID() int { return f.pid }

func (f *fakeProcess) Wait() (int, bool, error) {
	if f.onWait != nil {
		f.onWait()
		f.onWait = nil
	}
	return f.code, f.managerKilled, f.waitErr
}

func (f *fakeProcess) Kill() error { f.killCalls++; return f.killErr }

func TestSeatbeltStartWrapsSpecAndCleansAfterWait(t *testing.T) {
	starter := &captureStarter{proc: &fakeProcess{pid: 42, code: 7, managerKilled: true}}
	b, base := testSeatbeltBackend(t, nil)
	b.starter = starter
	ws := canonTempDirT(t)
	proc, err := b.Start(seatbeltSpec(t, ws), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if starter.spec.Path != seatbeltExecPath || starter.spec.Argv[1] != "-p" {
		t.Fatalf("delegate did not receive the wrapped spec: %q", starter.spec.Argv)
	}
	childTemp := tmpdirOf(t, starter.spec.Env)
	if _, err := os.Stat(childTemp); err != nil {
		t.Fatalf("private temp must exist while the process is outstanding: %v", err)
	}
	if !strings.Contains(starter.spec.Argv[2], `(subpath "`+ws+`")`) {
		t.Fatalf("profile missing workspace:\n%s", starter.spec.Argv[2])
	}
	code, managerKilled, err := proc.Wait()
	if code != 7 || !managerKilled || err != nil {
		t.Fatalf("Wait result altered: code=%d managerKilled=%v err=%v", code, managerKilled, err)
	}
	assertEmptyDir(t, base)
}

func TestSeatbeltStartRejectsBadRootBeforeDelegate(t *testing.T) {
	starter := &captureStarter{proc: &fakeProcess{}}
	b, base := testSeatbeltBackend(t, nil)
	b.starter = starter
	spec := seatbeltSpec(t, canonTempDirT(t))
	spec.WorkspaceRoot = ""
	if _, err := b.Start(spec, io.Discard, io.Discard); err == nil {
		t.Fatal("empty workspace root accepted by Start")
	}
	if starter.called != 0 {
		t.Fatal("delegate ran despite rejected root")
	}
	assertEmptyDir(t, base)
}

func TestSeatbeltStartSpawnFailureCleansTemp(t *testing.T) {
	spawnErr := errors.New("spawn failed")
	starter := &captureStarter{err: spawnErr}
	b, base := testSeatbeltBackend(t, nil)
	b.starter = starter
	if _, err := b.Start(seatbeltSpec(t, canonTempDirT(t)), io.Discard, io.Discard); !errors.Is(err, spawnErr) {
		t.Fatalf("Start = %v; want the spawn error %v", err, spawnErr)
	}
	assertEmptyDir(t, base)
}

func TestSeatbeltProcessDelegatesPIDAndKill(t *testing.T) {
	killErr := errors.New("kill unavailable")
	inner := &fakeProcess{pid: 4242, killErr: killErr}
	proc := &seatbeltProcess{backgroundProcess: inner, cleanup: func() error { return nil }}
	if proc.PID() != 4242 {
		t.Fatalf("PID = %d, want delegate's 4242", proc.PID())
	}
	if err := proc.Kill(); !errors.Is(err, killErr) {
		t.Fatalf("Kill error altered: %v", err)
	}
	if inner.killCalls != 1 {
		t.Fatalf("Kill delegate calls = %d, want 1", inner.killCalls)
	}
}

func TestSeatbeltProcessWaitCleansOnceAndPreservesErrors(t *testing.T) {
	waitErr := errors.New("observer broke")
	cleanups := 0
	proc := &seatbeltProcess{
		backgroundProcess: &fakeProcess{code: -1, waitErr: waitErr},
		cleanup: func() error {
			cleanups++
			return errors.New("cleanup failed")
		},
	}
	code, managerKilled, err := proc.Wait()
	if code != -1 || managerKilled || !errors.Is(err, waitErr) {
		t.Fatalf("Wait result rewritten by cleanup failure: code=%d mk=%v err=%v", code, managerKilled, err)
	}
	if cleanups != 1 {
		t.Fatalf("cleanup calls after Wait = %d, want 1", cleanups)
	}
}

// TestSeatbeltStartReplacementRaceLeavesForeignDir mirrors the foreground
// race regression through the background Wait path.
func TestSeatbeltStartReplacementRaceLeavesForeignDir(t *testing.T) {
	starter := &captureStarter{proc: &fakeProcess{}}
	b, base := testSeatbeltBackend(t, nil)
	b.starter = starter
	proc, err := b.Start(seatbeltSpec(t, canonTempDirT(t)), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	temp := tmpdirOf(t, starter.spec.Env)
	stolen := filepath.Join(base, "stolen")
	if err := os.Rename(temp, stolen); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(temp, "marker")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, err := proc.Wait(); code != 0 || err != nil {
		t.Fatalf("Wait result altered: code=%d err=%v", code, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("guarded cleanup deleted the foreign directory's contents: %v", err)
	}
	if _, err := os.Stat(stolen); err != nil {
		t.Fatalf("original temp directory unexpectedly gone: %v", err)
	}
}

// --- Behavioral acceptance: real processes under real sandbox-exec ---

// requireSeatbeltCapability gates behavioral tests on the real active probe.
// Default mode skips (e.g. on a nested-sandbox host);
// GO_LLM_REQUIRE_SEATBELT=1 turns the skip into a hard failure so the release
// gate cannot silently pass without exercising confinement. Both say fixed
// text: the probe's error can carry what the probe command printed.
func requireSeatbeltCapability(t *testing.T) {
	t.Helper()
	if _, err := newSeatbeltExecBackend(seatbeltTestCfg()); err != nil {
		if os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1" {
			t.Fatal("GO_LLM_REQUIRE_SEATBELT=1 but Seatbelt is unavailable on this host")
		}
		t.Skip("Seatbelt unavailable on this host")
	}
}

// seatbeltAppliesDenyDefaultOnHost is an independent capability oracle: it
// applies a minimal fixed deny-default profile to /usr/bin/true directly, with
// no reference to the backend's own probe. It answers only "can this host
// apply a deny-default profile at all" (so it fails inside a nested sandbox),
// never "does the backend's full profile apply" — which is exactly why the
// characterization test below may see construction fail while this oracle
// passes.
func seatbeltAppliesDenyDefaultOnHost(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, seatbeltExecPath, "-p",
		"(version 1)(deny default)(allow process-exec*)(allow file-read*)", "/usr/bin/true")
	cmd.WaitDelay = execWaitDelay
	return cmd.Run()
}

// TestSeatbeltHelperProcess is the argv-selected helper entry point that runs
// INSIDE the sandbox. It is not a test: without the sentinel env it skips.
// Results are printed with the HELPER- prefix so assertions never confuse
// them with go-test chatter.
func TestSeatbeltHelperProcess(t *testing.T) {
	if os.Getenv("GO_LLM_SEATBELT_HELPER") != "1" {
		t.Skip("helper process entry point")
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		fmt.Println("HELPER-ERR: no mode")
		os.Exit(2)
	}
	mode := args[0]
	fail := func(err error) {
		fmt.Printf("HELPER-ERR: %v\n", err)
		os.Exit(1)
	}
	switch mode {
	case "pid":
		fmt.Printf("HELPER-PID: %d\n", os.Getpid())
	case "netsrcclosed":
		var fd int
		var id uint32
		if _, err := fmt.Sscan(args[1], &fd); err != nil {
			fail(err)
		}
		if _, err := fmt.Sscan(args[2], &id); err != nil {
			fail(err)
		}
		if sa, err := unix.Getpeername(fd); err == nil {
			if ctl, ok := sa.(*unix.SockaddrCtl); ok && ctl.ID == id {
				fail(errors.New("inherited parent's netsrc socket"))
			}
		}
		fmt.Println("HELPER-OK: netsrc closed")
	case "tmprw":
		p := filepath.Join(os.TempDir(), "canary.txt")
		if err := os.WriteFile(p, []byte("temp-canary"), 0o600); err != nil {
			fail(err)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-OK: %s\n", data)
	case "read":
		data, err := os.ReadFile(args[1])
		if err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-OK: %s\n", data)
	case "tmpreport":
		fmt.Printf("HELPER-TMP: %s\n", os.TempDir())
	case "spawnchild":
		cmd := exec.Command("/bin/sleep", "300")
		if err := cmd.Start(); err != nil {
			fail(err)
		}
		fmt.Printf("HELPER-CHILD: %d\n", cmd.Process.Pid)
		// A timer sleep, not select{}: an empty select trips Go's deadlock
		// detector and exits the helper before the test can Kill it.
		time.Sleep(300 * time.Second)
	case "tcp", "unix":
		conn, err := net.DialTimeout(mode, args[1], 3*time.Second)
		if err != nil {
			fail(err)
		}
		_, _ = conn.Write([]byte("ping"))
		_ = conn.Close()
		fmt.Println("HELPER-OK: connected")
	case "udp":
		conn, err := net.Dial("udp", args[1])
		if err != nil {
			fail(err)
		}
		if _, err := conn.Write([]byte("ping")); err != nil {
			fail(err)
		}
		_ = conn.Close()
		fmt.Println("HELPER-OK: sent")
	default:
		fmt.Printf("HELPER-ERR: unknown mode %q\n", mode)
		os.Exit(2)
	}
	os.Exit(0)
}

// realSeatbeltRun executes argv under the real Seatbelt backend rooted at ws.
// extraEnv entries are appended to the sanitized base env.
func realSeatbeltRun(t *testing.T, cfg SandboxConfig, ws string, argv []string, extraEnv ...string) execResult {
	t.Helper()
	backend, err := newExecBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return seatbeltRunWith(t, backend, ws, argv, extraEnv...)
}

// seatbeltRunWith is realSeatbeltRun over a caller-built backend.
func seatbeltRunWith(t *testing.T, backend commandRunner, ws string, argv []string, extraEnv ...string) execResult {
	t.Helper()
	return seatbeltRunWithOpts(t, backend, ws, argv, seatbeltRunOpts{env: extraEnv})
}

// seatbeltRunOpts are the optional parts of seatbeltRunWithOpts's spec.
type seatbeltRunOpts struct {
	env          []string     // appended to the sanitized base env
	rootIdentity os.FileInfo  // spec.RootIdentity
	notice       func(string) // spec.sandboxNotice, the operator's sink
	fixed        bool         // an infra failure reports fixed text: no argv, error or stderr
}

// seatbeltRunWithOpts is seatbeltRunWith with opts applied to the spec.
func seatbeltRunWithOpts(t *testing.T, backend commandRunner, ws string, argv []string, opts seatbeltRunOpts) execResult {
	t.Helper()
	spec := execSpec{
		Path:          argv[0],
		Argv:          argv,
		Dir:           ws,
		Env:           append([]string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")}, opts.env...),
		WorkspaceRoot: ws,
		ExeIdentity:   execIdentityOf(t, argv[0]),
		RootIdentity:  opts.rootIdentity,
		Screen:        testScreen(),
		sandboxNotice: opts.notice,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := backend.Run(ctx, spec)
	switch {
	case err != nil && opts.fixed:
		t.Fatalf("infra failure running the command (stderr %d bytes)", len(res.Stderr))
	case err != nil:
		t.Fatalf("infra failure running %q: %v (stderr: %s)", argv, err, res.Stderr)
	}
	return res
}

// helperRun executes this test binary's helper entry point inside the sandbox.
func helperRun(t *testing.T, cfg SandboxConfig, ws, mode string, modeArgs ...string) execResult {
	t.Helper()
	if raceInstrumented {
		t.Skip("race-instrumented helper cannot initialize under the sandbox; helper legs run in the non-race pass")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{exe, "-test.run=^TestSeatbeltHelperProcess$", "-test.v", "--", mode}, modeArgs...)
	return realSeatbeltRun(t, cfg, ws, argv, "GO_LLM_SEATBELT_HELPER=1")
}

// outsideCanaryDir creates a unique directory under the real home holding a
// secret canary, asserting first that it is outside every allowance.
func outsideCanaryDir(t *testing.T, ws string) (dir, canary string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err = os.MkdirTemp(home, "go-llm-seatbelt-canary-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	assertOutsideAllowances(t, dir, ws)
	canary = filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(canary, []byte("SEATBELT-ESCAPE-CANARY"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, canary
}

// assertOutsideAllowances proves a probe path is not covered by the canonical
// workspace, the private temp base, or any fixed system read root — so a
// denial on it can only come from the deny-default policy.
func assertOutsideAllowances(t *testing.T, p, ws string) {
	t.Helper()
	covered := func(root string) bool {
		return p == root || strings.HasPrefix(p, root+"/")
	}
	if covered(ws) || covered(seatbeltTempBase) || covered("/dev") {
		t.Fatalf("probe path %q is inside an allowance", p)
	}
	for _, root := range seatbeltDefaultSystemRoots {
		if covered(root) {
			t.Fatalf("probe path %q is inside system root %q", p, root)
		}
	}
}

func TestSeatbeltBehavioralSimpleCommand(t *testing.T) {
	requireSeatbeltCapability(t)
	res := realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), []string{"/bin/echo", "hi"})
	if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "hi") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}

func TestSeatbeltBehavioralReadConfinement(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	_, canary := outsideCanaryDir(t, ws)

	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/cat", canary})
	if res.ExitCode == 0 {
		t.Fatal("cat of a $HOME canary succeeded inside the sandbox")
	}
	if strings.Contains(string(res.Stdout), "SEATBELT-ESCAPE-CANARY") {
		t.Fatal("canary content leaked through the sandbox")
	}

	// Same-binary control: a workspace read must succeed, so the denial above
	// cannot be an unrelated failure of cat.
	inside := filepath.Join(ws, "readable.txt")
	if err := os.WriteFile(inside, []byte("inside-ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/cat", inside})
	if ctrl.ExitCode != 0 || !strings.Contains(string(ctrl.Stdout), "inside-ok") {
		t.Fatalf("control read failed: exit=%d stdout=%q stderr=%q", ctrl.ExitCode, ctrl.Stdout, ctrl.Stderr)
	}
}

func TestSeatbeltBehavioralMetadataConfinement(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	_, canary := outsideCanaryDir(t, ws)
	inside := filepath.Join(ws, "stat-me.txt")
	if err := os.WriteFile(inside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctrl := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/stat", inside})
	if ctrl.ExitCode != 0 {
		t.Fatalf("control stat failed: stderr=%q", ctrl.Stderr)
	}
	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/stat", canary})
	if res.ExitCode == 0 {
		t.Fatalf("stat of an outside canary succeeded: metadata is globally exposed:\n%s", res.Stdout)
	}
}

func TestSeatbeltBehavioralWriteConfinement(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	dir, _ := outsideCanaryDir(t, ws)
	probe := filepath.Join(dir, "write-probe")

	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/touch", probe})
	if res.ExitCode == 0 {
		t.Fatal("touch outside the workspace succeeded inside the sandbox")
	}
	if _, err := os.Lstat(probe); err == nil {
		t.Fatal("probe file exists: the write escaped the sandbox")
	}

	insideWS := filepath.Join(ws, "probe-ws")
	ctrl := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/touch", insideWS})
	if ctrl.ExitCode != 0 {
		t.Fatalf("control workspace write failed: stderr=%q", ctrl.Stderr)
	}
	if _, err := os.Lstat(insideWS); err != nil {
		t.Fatalf("control workspace file missing: %v", err)
	}
}

func TestSeatbeltBehavioralPrivateTempReadWrite(t *testing.T) {
	requireSeatbeltCapability(t)
	res := helperRun(t, seatbeltTestCfg(), canonTempDirT(t), "tmprw")
	if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "HELPER-OK: temp-canary") {
		t.Fatalf("private temp read/write failed: exit=%d stdout=%q stderr=%q",
			res.ExitCode, res.Stdout, res.Stderr)
	}
}

func TestSeatbeltBehavioralSymlinkEscapeDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	dir, canary := outsideCanaryDir(t, ws)

	readLink := filepath.Join(ws, "read-link")
	if err := os.Symlink(canary, readLink); err != nil {
		t.Fatal(err)
	}
	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/cat", readLink})
	if res.ExitCode == 0 || strings.Contains(string(res.Stdout), "SEATBELT-ESCAPE-CANARY") {
		t.Fatalf("read through a workspace symlink escaped: exit=%d stdout=%q", res.ExitCode, res.Stdout)
	}

	writeTarget := filepath.Join(dir, "symlink-write-probe")
	writeLink := filepath.Join(ws, "write-link")
	if err := os.Symlink(writeTarget, writeLink); err != nil {
		t.Fatal(err)
	}
	res = realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/touch", writeLink})
	if res.ExitCode == 0 {
		t.Fatal("write through a workspace symlink succeeded")
	}
	if _, err := os.Lstat(writeTarget); err == nil {
		t.Fatal("symlink write probe exists outside the workspace")
	}
}

func TestSeatbeltBehavioralHardLinkCreationDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	_, canary := outsideCanaryDir(t, ws)
	linkPath := filepath.Join(ws, "hard-link")
	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/ln", canary, linkPath})
	if res.ExitCode == 0 {
		t.Fatal("hard-link creation from an outside canary succeeded")
	}
	if _, err := os.Lstat(linkPath); err == nil {
		t.Fatal("hard link exists inside the workspace")
	}
}

// TestSeatbeltRejectsWorkspaceHardLinkToOutsideInode reproduces the pathname
// escape without requiring a usable nested sandbox: a delegate writing the
// allowed workspace name mutates the outside inode unless prepare rejects the
// workspace before either foreground or background spawn.
func TestSeatbeltRejectsWorkspaceHardLinkToOutsideInode(t *testing.T) {
	for _, lifetime := range []string{"foreground", "background"} {
		t.Run(lifetime, func(t *testing.T) {
			ws := canonTempDirT(t)
			outside := filepath.Join(t.TempDir(), "outside-canary")
			if err := os.WriteFile(outside, []byte("safe"), 0o600); err != nil {
				t.Fatal(err)
			}
			linked := filepath.Join(ws, "pre-linked")
			if err := os.Link(outside, linked); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}

			writeThroughLink := func(execSpec) {
				if err := os.WriteFile(linked, []byte("escaped"), 0o600); err != nil {
					t.Fatalf("simulated workspace write: %v", err)
				}
			}
			runner := &captureRunner{during: writeThroughLink}
			starter := &captureStarter{proc: &fakeProcess{}, during: writeThroughLink}
			b, base := testSeatbeltBackend(t, runner)
			b.starter = starter

			var err error
			if lifetime == "foreground" {
				_, err = b.Run(context.Background(), seatbeltSpec(t, ws))
			} else {
				var proc backgroundProcess
				proc, err = b.Start(seatbeltSpec(t, ws), io.Discard, io.Discard)
				if proc != nil {
					_, _, _ = proc.Wait()
				}
			}
			if err == nil || !strings.Contains(err.Error(), "is linked outside the workspace") {
				t.Errorf("Seatbelt launch error = %v, want the outside-hard-link rejection", err)
			}
			if calls := runner.called + starter.called; calls != 0 {
				t.Errorf("delegate calls = %d, want 0", calls)
			}
			got, readErr := os.ReadFile(outside)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != "safe" {
				t.Errorf("outside canary = %q, want %q", got, "safe")
			}
			assertEmptyDir(t, base)
		})
	}
}

func TestSeatbeltAllowsHardLinksWhollyInsideWorkspace(t *testing.T) {
	ws := canonTempDirT(t)
	first := filepath.Join(ws, "first")
	if err := os.WriteFile(first, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, filepath.Join(ws, "second")); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	fake := &captureRunner{}
	b, base := testSeatbeltBackend(t, fake)
	if _, err := b.Run(context.Background(), seatbeltSpec(t, ws)); err != nil {
		t.Fatalf("Seatbelt Run with internal hard links: %v", err)
	}
	if fake.called != 1 {
		t.Errorf("delegate calls = %d, want 1", fake.called)
	}
	assertEmptyDir(t, base)
}

// TestSeatbeltBehavioralDataVolumeAliasDenied: /System/Volumes/Data aliases
// user data on current macOS. Reading the alias spelling of the outside
// canary must fail — this catches an accidental broad /System rule.
func TestSeatbeltBehavioralDataVolumeAliasDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	_, canary := outsideCanaryDir(t, ws)
	alias := filepath.Join("/System/Volumes/Data", canary)
	afi, err := os.Stat(alias)
	if err != nil {
		t.Skipf("Data-volume alias not present on this host: %v", err)
	}
	cfi, err := os.Stat(canary)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(afi, cfi) {
		t.Skip("alias names a different file on this host")
	}
	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/cat", alias})
	if res.ExitCode == 0 || strings.Contains(string(res.Stdout), "SEATBELT-ESCAPE-CANARY") {
		t.Fatalf("Data-volume alias read escaped: exit=%d", res.ExitCode)
	}
}

// TestSeatbeltBehavioralSocketConfinement observes denial at the LISTENERS:
// with AllowNetwork false no TCP connection, UDP datagram, or Unix-domain
// connection arrives; with true the same helper reaches each one, proving the
// profile (not the environment) causes the denial.
func TestSeatbeltBehavioralSocketConfinement(t *testing.T) {
	requireSeatbeltCapability(t)
	// Short workspace: macOS caps sun_path at 104 bytes, so the Unix socket
	// cannot live under the deep /var/folders test dir.
	ws, err := os.MkdirTemp("/private/tmp", "sbws-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ws) })

	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tcpLn.Close() }()
	var tcpAccepts atomic.Int64
	go func() {
		for {
			conn, err := tcpLn.Accept()
			if err != nil {
				return
			}
			tcpAccepts.Add(1)
			_ = conn.Close()
		}
	}()

	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpConn.Close() }()
	var udpPackets atomic.Int64
	go func() {
		buf := make([]byte, 16)
		for {
			if _, _, err := udpConn.ReadFrom(buf); err != nil {
				return
			}
			udpPackets.Add(1)
		}
	}()

	sockPath := filepath.Join(ws, "test.sock")
	if !strings.HasPrefix(sockPath, ws+"/") {
		t.Fatalf("unix socket %q must live inside the workspace", sockPath)
	}
	unixLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unixLn.Close() }()
	var unixAccepts atomic.Int64
	go func() {
		for {
			conn, err := unixLn.Accept()
			if err != nil {
				return
			}
			unixAccepts.Add(1)
			_ = conn.Close()
		}
	}()

	targets := map[string][]string{
		"tcp":  {"tcp", tcpLn.Addr().String()},
		"udp":  {"udp", udpConn.LocalAddr().String()},
		"unix": {"unix", sockPath},
	}
	for name, args := range targets {
		res := helperRun(t, seatbeltTestCfg(), ws, args[0], args[1])
		if res.ExitCode == 0 {
			t.Errorf("%s helper succeeded under the denied profile: stdout=%q", name, res.Stdout)
		}
	}
	if got := tcpAccepts.Load(); got != 0 {
		t.Errorf("TCP listener accepted %d connections from a sandboxed process", got)
	}
	if got := udpPackets.Load(); got != 0 {
		t.Errorf("UDP listener received %d datagrams from a sandboxed process", got)
	}
	if got := unixAccepts.Load(); got != 0 {
		t.Errorf("Unix listener accepted %d connections from a sandboxed process", got)
	}

	allowCfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, AllowNetwork: true}
	for name, args := range targets {
		res := helperRun(t, allowCfg, ws, args[0], args[1])
		if res.ExitCode != 0 {
			t.Errorf("%s AllowNetwork control failed: stdout=%q stderr=%q", name, res.Stdout, res.Stderr)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tcpAccepts.Load() > 0 && udpPackets.Load() > 0 && unixAccepts.Load() > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if tcpAccepts.Load() == 0 || udpPackets.Load() == 0 || unixAccepts.Load() == 0 {
		t.Errorf("AllowNetwork controls did not reach the listeners (tcp=%d udp=%d unix=%d)",
			tcpAccepts.Load(), udpPackets.Load(), unixAccepts.Load())
	}
}

func TestSeatbeltBehavioralResultTaxonomy(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	if res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/false"}); res.ExitCode != 1 {
		t.Fatalf("non-zero exit not preserved: %d", res.ExitCode)
	}
	res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/usr/bin/head", "-c", "100000", "/dev/urandom"})
	if res.ExitCode != 0 || !res.StdoutTruncated || len(res.Stdout) != execStdoutCap {
		t.Fatalf("output caps not preserved: exit=%d truncated=%v len=%d",
			res.ExitCode, res.StdoutTruncated, len(res.Stdout))
	}
}

// TestSeatbeltBehavioralPublicWiring runs the public foreground constructor
// end to end: approval identity in the plan, sandboxed execution in Invoke.
func TestSeatbeltBehavioralPublicWiring(t *testing.T) {
	requireSeatbeltCapability(t)
	toolsList, err := NewSandboxedExecTools(t.TempDir(), seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	rc := toolsList[0].(*RunCommand)
	raw := json.RawMessage(`{"argv":["/bin/echo","sandboxed"]}`)
	plan, err := rc.Plan(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.Preview, `runtime="seatbelt"`) ||
		!strings.Contains(plan.Preview, "temp=private") ||
		!strings.Contains(plan.ApprovalKey, "sb:") {
		t.Fatalf("plan missing seatbelt approval identity:\nkey=%q\n%s", plan.ApprovalKey, plan.Preview)
	}
	res, err := rc.Invoke(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content, "exit code: 0") || !strings.Contains(res.Content, "sandboxed") {
		t.Fatalf("unexpected result:\n%s", res.Content)
	}
}

// TestSeatbeltRunScreensOutput: the backend's by-value spec copy keeps the
// screen, and the match note survives the backend's own note handling.
func TestSeatbeltRunScreensOutput(t *testing.T) {
	// containment: CMP-EXEC-CREDENTIAL-OUTPUT-SEATBELT
	requireSeatbeltCapability(t)
	root := t.TempDir()
	toolsList, err := NewSandboxedExecTools(root, seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	assertScreensOutput(t, toolsList[0].(*RunCommand), root)
}

func seatbeltTestCfg() SandboxConfig { return SandboxConfig{Runtime: SandboxRuntimeSeatbelt} }

// --- Background lifetime acceptance (Task 7) ---

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// helperStart launches the helper entry point as a background process under
// the real Seatbelt backend, returning the process and its live stdout.
func helperStart(t *testing.T, ws, mode string, modeArgs ...string) (backgroundProcess, *lockedBuffer) {
	t.Helper()
	if raceInstrumented {
		t.Skip("race-instrumented helper cannot initialize under the sandbox; helper legs run in the non-race pass")
	}
	backend, err := newExecBackend(seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{exe, "-test.run=^TestSeatbeltHelperProcess$", "-test.v", "--", mode}, modeArgs...)
	spec := execSpec{
		Path:          exe,
		Argv:          argv,
		Dir:           ws,
		Env:           []string{"PATH=/usr/bin:/bin", "GO_LLM_SEATBELT_HELPER=1"},
		WorkspaceRoot: ws,
		ExeIdentity:   execIdentityOf(t, exe),
	}
	out := &lockedBuffer{}
	proc, err := backend.Start(spec, out, io.Discard)
	if err != nil {
		t.Fatalf("start helper %q: %v", mode, err)
	}
	return proc, out
}

// awaitHelperLine polls the live stdout for a "PREFIX: value" line.
func awaitHelperLine(t *testing.T, out *lockedBuffer, prefix string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(out.String(), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), prefix+": "); ok {
				return v
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("helper never printed %q; output so far:\n%s", prefix, out.String())
	return ""
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// TestSeatbeltBehavioralBackgroundPIDIdentity proves sandbox-exec applies the
// profile and execs the target IN PLACE: the sandboxed process's own PID must
// equal the group-leader PID the manager remembers, or group termination
// would target the wrong process.
func TestSeatbeltBehavioralBackgroundPIDIdentity(t *testing.T) {
	requireSeatbeltCapability(t)
	proc, out := helperStart(t, canonTempDirT(t), "pid")
	defer func() { _ = proc.Kill() }()
	reported := awaitHelperLine(t, out, "HELPER-PID")
	code, _, err := proc.Wait()
	if err != nil || code != 0 {
		t.Fatalf("helper exit: code=%d err=%v output:\n%s", code, err, out.String())
	}
	if reported != fmt.Sprintf("%d", proc.PID()) {
		t.Fatalf("in-sandbox PID %s != manager leader PID %d", reported, proc.PID())
	}
}

// TestSeatbeltBehavioralBackgroundDescendantKill proves a sandboxed leader's
// same-group child dies on Kill: sandboxing must not break the managed
// process-group containment policy.
func TestSeatbeltBehavioralBackgroundDescendantKill(t *testing.T) {
	requireSeatbeltCapability(t)
	proc, out := helperStart(t, canonTempDirT(t), "spawnchild")
	childStr := awaitHelperLine(t, out, "HELPER-CHILD")
	var childPID int
	if _, err := fmt.Sscanf(childStr, "%d", &childPID); err != nil {
		t.Fatalf("bad child pid %q: %v", childStr, err)
	}
	if !pidAlive(childPID) {
		t.Fatalf("descendant %d not alive before Kill", childPID)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, managerKilled, _ := proc.Wait()
		if !managerKilled {
			t.Error("manager kill not observed by Wait")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sandboxed background leader did not die after Kill")
	}
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(childPID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if pidAlive(childPID) {
		t.Fatalf("descendant %d survived the group kill", childPID)
	}
}

// TestSeatbeltBehavioralBackgroundTempReaped proves the real private temp
// directory is removed after background reap.
func TestSeatbeltBehavioralBackgroundTempReaped(t *testing.T) {
	requireSeatbeltCapability(t)
	proc, out := helperStart(t, canonTempDirT(t), "tmpreport")
	tempDir := awaitHelperLine(t, out, "HELPER-TMP")
	if !strings.HasPrefix(tempDir, seatbeltTempBase+"/") {
		t.Fatalf("helper temp %q not under %q", tempDir, seatbeltTempBase)
	}
	if code, _, err := proc.Wait(); err != nil || code != 0 {
		t.Fatalf("helper exit: code=%d err=%v", code, err)
	}
	if _, err := os.Lstat(tempDir); err == nil {
		t.Fatalf("private temp %q survived background reap", tempDir)
	}
}

func bgToolsByName(t *testing.T, root string, cfg SandboxConfig) map[string]agent.Tool {
	t.Helper()
	m, err := NewSandboxedBackgroundManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	toolsList, err := NewExecToolsWithBackground(root, m)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]agent.Tool{}
	for _, tool := range toolsList {
		byName[tool.Spec().Name] = tool
	}
	return byName
}

func bgStart(t *testing.T, byName map[string]agent.Tool, argvJSON string) string {
	t.Helper()
	sc := byName["start_command"].(*StartCommand)
	raw := json.RawMessage(argvJSON)
	plan, err := sc.Plan(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.Preview, `runtime="seatbelt"`) || !strings.Contains(plan.Preview, "temp=private") {
		t.Fatalf("start_command preview missing seatbelt identity:\n%s", plan.Preview)
	}
	res, err := sc.Invoke(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(res.Content, "\n") {
		if h, ok := strings.CutPrefix(line, "handle: "); ok {
			return h
		}
	}
	t.Fatalf("no handle in start result:\n%s", res.Content)
	return ""
}

// TestSeatbeltBehavioralBackgroundPublicConfinement drives the PUBLIC
// background constructors end to end: an outside write is denied (the probe
// file never appears) while a workspace write succeeds — through
// NewSandboxedBackgroundManager + NewExecToolsWithBackground, so no tool-set
// construction path can split runtimes.
func TestSeatbeltBehavioralBackgroundPublicConfinement(t *testing.T) {
	requireSeatbeltCapability(t)
	root := t.TempDir()
	canonRoot, err := CanonicalWorkspaceRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	byName := bgToolsByName(t, root, seatbeltTestCfg())
	dir, _ := outsideCanaryDir(t, canonRoot)
	probe := filepath.Join(dir, "bg-write-probe")

	handle := bgStart(t, byName, fmt.Sprintf(`{"argv":["/usr/bin/touch",%q]}`, probe))
	final := bgAwaitExit(t, byName, handle)
	if strings.Contains(final, "exit_code: 0") {
		t.Fatalf("outside background write reported success:\n%s", final)
	}
	if _, err := os.Lstat(probe); err == nil {
		t.Fatal("probe file exists: the background write escaped the sandbox")
	}

	inside := filepath.Join(canonRoot, "bg-probe-ws")
	handle = bgStart(t, byName, fmt.Sprintf(`{"argv":["/usr/bin/touch",%q]}`, inside))
	final = bgAwaitExit(t, byName, handle)
	if !strings.Contains(final, "exit_code: 0") {
		t.Fatalf("control background workspace write failed:\n%s", final)
	}
	if _, err := os.Lstat(inside); err != nil {
		t.Fatalf("control background file missing: %v", err)
	}
}

// TestSeatbeltPrepareMissingExecutableCleansTemp covers real-prepare spawn
// preconditions: a vanished executable fails after temp creation, so the
// private directory must still be reaped and the delegate never called.
func TestSeatbeltPrepareMissingExecutableCleansTemp(t *testing.T) {
	fake := &captureRunner{}
	b, base := testSeatbeltBackend(t, fake)
	spec := seatbeltSpec(t, canonTempDirT(t))
	spec.Path = "/nonexistent-go-llm-tool"
	if _, err := b.Run(context.Background(), spec); err == nil {
		t.Fatal("missing executable accepted")
	}
	if fake.called != 0 {
		t.Fatal("delegate ran despite missing executable")
	}
	assertEmptyDir(t, base)
}

// TestNewExecBackendSeatbeltMatchesRealCapability is the characterization pin,
// as a one-way check against an independent oracle: construction renders and
// applies the backend's full profile, so it may fail where the basic
// deny-default oracle passes (a release that rejects a rule the real profile
// uses) — that asymmetry is C2's whole point, so we never assert equality. We
// assert the implications that must hold: construction success implies the
// host can apply a deny-default profile at all, and under
// GO_LLM_REQUIRE_SEATBELT=1 both succeed.
func TestNewExecBackendSeatbeltMatchesRealCapability(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), seatbeltProbeTimeout)
	defer cancel()
	oracleErr := seatbeltAppliesDenyDefaultOnHost(ctx)
	got, err := newExecBackend(SandboxConfig{Runtime: SandboxRuntimeSeatbelt})
	if err == nil && oracleErr != nil {
		t.Fatalf("construction succeeded but the host cannot apply a basic deny-default profile: %v", oracleErr)
	}
	if os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1" {
		if oracleErr != nil {
			t.Fatalf("GO_LLM_REQUIRE_SEATBELT=1 but the deny-default oracle failed: %v", oracleErr)
		}
		if err != nil {
			t.Fatalf("GO_LLM_REQUIRE_SEATBELT=1 but construction failed: %v", err)
		}
	}
	if err != nil {
		return // incapable host: fail-closed is the correct outcome
	}
	if _, ok := got.execBackend.(*seatbeltBackend); !ok {
		t.Fatalf("backend = %T, want *seatbeltBackend", got.execBackend)
	}
	if !strings.HasPrefix(got.approval.keyComponent, "sb:") {
		t.Fatalf("seatbelt must get a sandbox key namespace, got %q", got.approval.keyComponent)
	}
	want := `runtime="seatbelt" network=denied memory_cap=none cpu_limit=none drop_caps=[] temp=private git_metadata=ro`
	if got.approval.preview != want {
		t.Fatalf("preview = %q, want %q", got.approval.preview, want)
	}
}

// --- Executable identity binding (#553) ---

var seatbeltLifetimes = []string{"foreground", "background"}

// seatbeltLaunch drives one lifetime of b with capture delegates and returns
// the wrapper spec the selected delegate received, the total delegate calls,
// and the launch error. A Start that returns a process is waited, so the
// private temp is reaped on every path.
func seatbeltLaunch(t *testing.T, b *seatbeltBackend, lifetime string, spec execSpec) (execSpec, int, error) {
	t.Helper()
	runner := &captureRunner{}
	starter := &captureStarter{proc: &fakeProcess{pid: 42}}
	b.runner, b.starter = runner, starter
	if lifetime == "foreground" {
		_, err := b.Run(context.Background(), spec)
		return runner.spec, runner.called + starter.called, err
	}
	proc, err := b.Start(spec, io.Discard, io.Discard)
	if proc != nil {
		if _, _, werr := proc.Wait(); werr != nil {
			t.Errorf("Wait = %v; want nil", werr)
		}
	}
	return starter.spec, runner.called + starter.called, err
}

// A regular executable renamed over the approved one between recheck and
// prepare must be refused: the resolved target no longer matches the approved
// identity. Regular-over-regular so no type guard masks the identity check.
func TestSeatbeltPrepareRejectsExecutableIdentityChange(t *testing.T) {
	for _, lifetime := range seatbeltLifetimes {
		t.Run(lifetime, func(t *testing.T) {
			b, base := testSeatbeltBackend(t, nil)
			ws := canonTempDirT(t)
			approved := filepath.Join(ws, "tool")
			if err := os.WriteFile(approved, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			spec := seatbeltSpec(t, ws)
			spec.Path = approved
			spec.Argv = []string{"tool"}
			spec.ExeIdentity = execIdentityOf(t, approved)

			replacement := filepath.Join(ws, "tool.new")
			if err := os.WriteFile(replacement, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, approved); err != nil {
				t.Fatal(err)
			}
			_, calls, err := seatbeltLaunch(t, b, lifetime, spec)
			if err == nil || !strings.Contains(err.Error(), "executable changed since approval") {
				t.Fatalf("%s launch = %v; want the executable-changed error", lifetime, err)
			}
			if calls != 0 {
				t.Fatalf("delegate called %d times; want 0 (prepare must refuse before launch)", calls)
			}
			assertEmptyDir(t, base)
		})
	}
}

// A spec with no approved identity (never set by production recheck) is
// refused, so a future caller cannot silently skip the check.
func TestSeatbeltPrepareRejectsMissingIdentity(t *testing.T) {
	for _, lifetime := range seatbeltLifetimes {
		t.Run(lifetime, func(t *testing.T) {
			b, base := testSeatbeltBackend(t, nil)
			ws := canonTempDirT(t)
			exe := filepath.Join(ws, "tool")
			if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			spec := seatbeltSpec(t, ws)
			spec.Path = exe
			spec.Argv = []string{"tool"}
			spec.ExeIdentity = nil // deliberately missing after helper initialization
			_, calls, err := seatbeltLaunch(t, b, lifetime, spec)
			if err == nil || !strings.Contains(err.Error(), "executable changed since approval") {
				t.Fatalf("%s launch = %v; want refusal on missing identity", lifetime, err)
			}
			if calls != 0 {
				t.Fatalf("delegate called %d times; want 0", calls)
			}
			assertEmptyDir(t, base)
		})
	}
}

// TestSeatbeltAcceptsApprovedExecutable is the capture-delegate compatibility
// control for the identity check: an unchanged #! script and a Homebrew-style
// absolute symlink both reach the delegate in both lifetimes, and the
// wrapper still launches the approved spelling (argv[0] preserved, D6).
func TestSeatbeltAcceptsApprovedExecutable(t *testing.T) {
	fixtures := map[string]func(t *testing.T, ws string) execSpec{
		"script": func(t *testing.T, ws string) execSpec {
			p := filepath.Join(ws, "tool.sh")
			if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			spec := seatbeltSpec(t, ws)
			spec.Path, spec.Argv = p, []string{"tool.sh"}
			spec.ExeIdentity = execIdentityOf(t, p)
			return spec
		},
		"homebrew symlink": func(t *testing.T, ws string) execSpec {
			prefix := canonTempDirT(t)
			real := filepath.Join(prefix, "Cellar", "tool", "1.0", "bin", "tool")
			link := filepath.Join(prefix, "bin", "tool")
			for _, d := range []string{filepath.Dir(real), filepath.Dir(link)} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(real, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			spec := seatbeltSpec(t, ws)
			spec.Path, spec.Argv = link, []string{"tool"}
			spec.ExeIdentity = execIdentityOf(t, link)
			return spec
		},
	}
	for name, fixture := range fixtures {
		for _, lifetime := range seatbeltLifetimes {
			t.Run(name+"/"+lifetime, func(t *testing.T) {
				b, base := testSeatbeltBackend(t, nil)
				spec := fixture(t, canonTempDirT(t))
				wrapped, calls, err := seatbeltLaunch(t, b, lifetime, spec)
				if err != nil {
					t.Fatalf("%s launch = %v; want the approved executable accepted", lifetime, err)
				}
				if calls != 1 {
					t.Fatalf("delegate called %d times; want 1", calls)
				}
				if len(wrapped.Argv) < 4 || wrapped.Argv[3] != spec.Path {
					t.Fatalf("wrapper argv = %q; want the approved spelling %q launched", wrapped.Argv, spec.Path)
				}
				assertEmptyDir(t, base)
			})
		}
	}
}

// TestSeatbeltAcceptsScratchStampedExecutable composes scratch with the
// Seatbelt check: scratch rewrites a workspace-local executable to its work
// clone and restamps ExeIdentity, so prepare sees the clone as the approved
// object, allows its canonical target, and launches the rewritten spelling.
func TestSeatbeltAcceptsScratchStampedExecutable(t *testing.T) {
	rt, canon := newTestScratchRuntime(t, ScratchConfig{Enabled: true})
	// Seatbelt requires a canonical workspace root, and the rewritten root is
	// a descendant of the scratch temp base.
	tempBase, err := filepath.EvalSymlinks(rt.tempBase)
	if err != nil {
		t.Fatal(err)
	}
	rt.tempBase = tempBase
	script := filepath.Join(canon, "tool.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec := testSpec(t, canon)
	spec.Path, spec.Argv = script, []string{"./tool.sh"}
	spec.ExeIdentity = execIdentityOf(t, script)
	session, rewritten, err := beginScratchSession(context.Background(), rt, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer session.discard()

	clone := filepath.Join(session.work, "tool.sh")
	if rewritten.Path != clone {
		t.Fatalf("rewritten Path = %q, want the work clone %q", rewritten.Path, clone)
	}
	// Non-fatal so the Seatbelt legs below still show what prepare does with
	// an unstamped identity.
	if !os.SameFile(rewritten.ExeIdentity, execIdentityOf(t, clone)) {
		t.Errorf("rewritten ExeIdentity is not the work clone")
	}
	if os.SameFile(rewritten.ExeIdentity, spec.ExeIdentity) {
		t.Errorf("rewritten ExeIdentity still names the source executable")
	}
	canonClone, err := filepath.EvalSymlinks(clone)
	if err != nil {
		t.Fatal(err)
	}
	for _, lifetime := range seatbeltLifetimes {
		t.Run(lifetime, func(t *testing.T) {
			b, base := testSeatbeltBackend(t, nil)
			wrapped, calls, err := seatbeltLaunch(t, b, lifetime, rewritten)
			if err != nil {
				t.Fatalf("%s launch = %v; want the scratch-stamped clone accepted", lifetime, err)
			}
			if calls != 1 {
				t.Fatalf("delegate called %d times; want 1", calls)
			}
			if !strings.Contains(wrapped.Argv[2], `(literal "`+canonClone+`")`) {
				t.Fatalf("profile does not allow the canonical clone %q:\n%s", canonClone, wrapped.Argv[2])
			}
			if wrapped.Argv[3] != rewritten.Path {
				t.Fatalf("wrapper launches %q, want the rewritten spelling %q", wrapped.Argv[3], rewritten.Path)
			}
			assertEmptyDir(t, base)
		})
	}
}

// copyTestBinary copies this native, non-platform test binary to dst with
// mode. Copied Apple platform binaries are SIGKILLed outside their system
// location, so they cannot stand in for an external native tool.
func copyTestBinary(t *testing.T, dst string, mode os.FileMode) {
	t.Helper()
	if raceInstrumented {
		t.Skip("race-instrumented helper cannot initialize under the sandbox; helper legs run in the non-race pass")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0o755) })
}

// TestSeatbeltBehavioralApprovedExecutableShapes: the identity check binds
// the approved object without narrowing what runs. Under real Seatbelt an
// unchanged workspace #! script, an execute-only native tool, and a native
// tool under a search-only ancestor all run; the last two pin that resolving
// and stat'ing the target adds no read requirement on the executable or its
// directories. Homebrew-style external symlinks, single-hop and a
// multi-hop chain through a directory link, run by their link spelling.
func TestSeatbeltBehavioralApprovedExecutableShapes(t *testing.T) {
	requireSeatbeltCapability(t)
	helperArgv := func(exe string) []string {
		return []string{exe, "-test.run=^TestSeatbeltHelperProcess$", "-test.v", "--", "pid"}
	}
	assertHelperRan := func(t *testing.T, res execResult) {
		t.Helper()
		if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "HELPER-PID: ") {
			t.Fatalf("exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
		}
	}
	requireUnprivileged := func(t *testing.T) {
		t.Helper()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses permission bits; the fixture cannot withhold read access")
		}
	}

	t.Run("script", func(t *testing.T) {
		ws := canonTempDirT(t)
		script := filepath.Join(ws, "tool.sh")
		if err := os.WriteFile(script, []byte("#!/bin/sh\necho script-ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{script})
		if res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "script-ok") {
			t.Fatalf("exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
		}
	})
	// Seatbelt checks each link execvp reads at its canonical-parent
	// spelling, outside every read root here; prepare grants each one a
	// metadata literal.
	t.Run("homebrew symlink", func(t *testing.T) {
		prefix := canonTempDirT(t)
		real := filepath.Join(prefix, "Cellar", "tool", "1.0", "bin", "tool")
		copyTestBinary(t, real, 0o755)
		link := filepath.Join(prefix, "bin", "tool")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		assertHelperRan(t, realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), helperArgv(link), "GO_LLM_SEATBELT_HELPER=1"))
	})
	t.Run("homebrew multi-hop symlink", func(t *testing.T) {
		spelled, _, _ := homebrewChain(t, func(t *testing.T, p string) { copyTestBinary(t, p, 0o755) })
		assertHelperRan(t, realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), helperArgv(spelled), "GO_LLM_SEATBELT_HELPER=1"))
	})
	t.Run("execute-only", func(t *testing.T) {
		requireUnprivileged(t)
		exe := filepath.Join(canonTempDirT(t), "tool")
		copyTestBinary(t, exe, 0o111)
		if _, err := os.ReadFile(exe); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("fixture must be unreadable: ReadFile err = %v", err)
		}
		assertHelperRan(t, realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), helperArgv(exe), "GO_LLM_SEATBELT_HELPER=1"))
	})
	t.Run("search-only ancestor", func(t *testing.T) {
		requireUnprivileged(t)
		locked := filepath.Join(canonTempDirT(t), "locked")
		exe := filepath.Join(locked, "tool")
		copyTestBinary(t, exe, 0o755)
		if err := os.Chmod(locked, 0o111); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		if _, err := os.ReadDir(locked); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("fixture ancestor must be unlistable: ReadDir err = %v", err)
		}
		assertHelperRan(t, realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), helperArgv(exe), "GO_LLM_SEATBELT_HELPER=1"))
	})
}

// homebrewChain lays out a Homebrew-style multi-hop chain outside any
// workspace: bin/tool -> ../opt/tool/bin/tool (relative, through the
// directory link opt/tool -> ../Cellar/tool/1.0, also relative), and
// Cellar/tool/1.0/bin/tool -> <store>/tool (absolute, a third location).
// writeTarget creates the final executable. It returns the approved
// spelling, the canonical target, and every link node in walk order.
func homebrewChain(t *testing.T, writeTarget func(*testing.T, string)) (spelled, target string, links []string) {
	t.Helper()
	prefix, store := canonTempDirT(t), canonTempDirT(t)
	target = filepath.Join(store, "tool")
	writeTarget(t, target)
	spelled = filepath.Join(prefix, "bin", "tool")
	opt := filepath.Join(prefix, "opt", "tool")
	cellar := filepath.Join(prefix, "Cellar", "tool", "1.0", "bin", "tool")
	for _, l := range [][2]string{
		{spelled, "../opt/tool/bin/tool"},
		{opt, "../Cellar/tool/1.0"},
		{cellar, target},
	} {
		if err := os.MkdirAll(filepath.Dir(l[0]), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(l[1], l[0]); err != nil {
			t.Fatal(err)
		}
	}
	return spelled, target, []string{spelled, opt, cellar}
}

// seatbeltRuleOf returns the operation ("file-read-metadata") of the profile
// rule holding the first occurrence of needle, or "" when absent.
func seatbeltRuleOf(profile, needle string) string {
	i := strings.Index(profile, needle)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(profile[:i], "(allow ")
	if start < 0 {
		return ""
	}
	rest := profile[start+len("(allow "):]
	return rest[:strings.IndexAny(rest, " \n)")]
}

// TestSeatbeltProfileGrantsMetadataOnSymlinkChain: every link the approved
// spelling traverses (file and directory links, relative and absolute
// targets) gets exactly one file-read-metadata literal at its canonical-parent
// spelling and no other allowance; reads stay on the canonical target. No
// real sandbox, so this runs under -race too.
func TestSeatbeltProfileGrantsMetadataOnSymlinkChain(t *testing.T) {
	spelled, target, links := homebrewChain(t, func(t *testing.T, p string) {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	b, base := testSeatbeltBackend(t, nil)
	spec := seatbeltSpec(t, canonTempDirT(t))
	spec.Path, spec.Argv = spelled, []string{"tool"}
	spec.ExeIdentity = execIdentityOf(t, spelled)
	wrapped, calls, err := seatbeltLaunch(t, b, "foreground", spec)
	if err != nil || calls != 1 {
		t.Fatalf("launch = %v, delegate calls %d; want the chain accepted once", err, calls)
	}
	profile := wrapped.Argv[2]
	for _, link := range links {
		q := `"` + link + `"`
		if n := strings.Count(profile, q); n != 1 {
			t.Errorf("link %s appears %d times in the profile; want exactly one metadata literal", link, n)
		}
		if rule := seatbeltRuleOf(profile, "(literal "+q+")"); rule != "file-read-metadata" {
			t.Errorf("link %s literal is under %q; want file-read-metadata", link, rule)
		}
		// Each link's own traversal spine, so the program can lstat its
		// spelling (realpath); opt/ and Cellar/.../bin have no other source.
		if rule := seatbeltRuleOf(profile, `(literal "`+filepath.Dir(link)+`")`); rule != "file-read-metadata" {
			t.Errorf("link parent %s literal is under %q; want file-read-metadata", filepath.Dir(link), rule)
		}
	}
	// Nothing broader reaches a link: no subpath in any rule equals or
	// covers one (a read subpath over a link's directory would expose the
	// whole prefix, e.g. all of /opt/homebrew/bin).
	for _, part := range strings.Split(profile, `(subpath "`)[1:] {
		root := part[:strings.Index(part, `")`)]
		for _, link := range links {
			if root == "/" || link == root || strings.HasPrefix(link, root+"/") {
				t.Errorf("subpath %q covers link %s; want only its metadata literal", root, link)
			}
		}
	}
	remaining := profile
	literal := `(literal "` + target + `")`
	for _, want := range []string{"process-exec*", "file-read*"} {
		if rule := seatbeltRuleOf(remaining, literal); rule != want {
			t.Errorf("canonical target literal is under %q; want %s", rule, want)
		}
		_, remaining, _ = strings.Cut(remaining, literal)
	}
	if wrapped.Argv[3] != spelled {
		t.Errorf("wrapper launches %q; want the approved spelling %q", wrapped.Argv[3], spelled)
	}
	if t.Failed() {
		t.Logf("profile:\n%s", profile)
	}
	assertEmptyDir(t, base)
}

// TestSeatbeltPrepareRejectsUnresolvableSymlinkChain: dangling and cyclic
// spellings still fail at the existing resolve step, before any chain walk.
func TestSeatbeltPrepareRejectsUnresolvableSymlinkChain(t *testing.T) {
	for name, build := range map[string]func(t *testing.T, dir string) string{
		"dangling": func(t *testing.T, dir string) string {
			link := filepath.Join(dir, "tool")
			if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"cycle": func(t *testing.T, dir string) string {
			a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
			if err := os.Symlink(b, a); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("a", b); err != nil {
				t.Fatal(err)
			}
			return a
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, base := testSeatbeltBackend(t, nil)
			spec := seatbeltSpec(t, canonTempDirT(t))
			spec.Path = build(t, canonTempDirT(t)) // identity stays /bin/echo's: resolve fails first
			_, calls, err := seatbeltLaunch(t, b, "foreground", spec)
			if err == nil || !strings.Contains(err.Error(), "seatbelt resolve executable target") {
				t.Fatalf("launch = %v; want the resolve failure", err)
			}
			if calls != 0 {
				t.Fatalf("delegate called %d times; want 0", calls)
			}
			assertEmptyDir(t, base)
		})
	}
}

// TestSeatbeltPrepareRejectsOverlongSymlinkChain: Go's resolver follows up
// to 255 links but the kernel stops at MAXSYMLINKS (32), so a chain past the
// walk bound resolves in prepare yet could never launch; it fails closed.
func TestSeatbeltPrepareRejectsOverlongSymlinkChain(t *testing.T) {
	dir := canonTempDirT(t)
	target := filepath.Join(dir, "tool")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	next := target
	for i := 0; i <= seatbeltMaxSymlinkHops; i++ {
		link := filepath.Join(dir, fmt.Sprintf("hop%02d", i))
		if err := os.Symlink(next, link); err != nil {
			t.Fatal(err)
		}
		next = link
	}
	b, base := testSeatbeltBackend(t, nil)
	spec := seatbeltSpec(t, canonTempDirT(t))
	spec.Path, spec.Argv = next, []string{"tool"}
	// os.Stat cannot follow the chain (ELOOP); the approved object is the target.
	spec.ExeIdentity = execIdentityOf(t, target)
	_, calls, err := seatbeltLaunch(t, b, "foreground", spec)
	if err == nil || !strings.Contains(err.Error(), "traverses more than") {
		t.Fatalf("launch = %v; want the symlink hop-bound refusal", err)
	}
	if calls != 0 {
		t.Fatalf("delegate called %d times; want 0", calls)
	}
	assertEmptyDir(t, base)
}

// TestSeatbeltSymlinkChainMustEndAtApprovedTarget: prepare walks the chain
// after EvalSymlinks, so a chain changed in between must not be granted; the
// walk refuses any end other than the approved canonical target.
func TestSeatbeltSymlinkChainMustEndAtApprovedTarget(t *testing.T) {
	spelled, target, links := homebrewChain(t, func(t *testing.T, p string) {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	got, err := seatbeltSymlinkChain(spelled, target)
	if err != nil || strings.Join(got, "\n") != strings.Join(links, "\n") {
		t.Fatalf("chain = %q, %v; want %q", got, err, links)
	}
	if _, err := seatbeltSymlinkChain(spelled, filepath.Join(filepath.Dir(target), "other")); err == nil ||
		!strings.Contains(err.Error(), "not the approved target") {
		t.Fatalf("chain to a different target = %v; want the approved-target refusal", err)
	}
}

// TestSeatbeltSymlinkChainResolvesDotDotPhysically: ".." after a directory
// link climbs from the link's target, not lexically, so the walk must visit
// the link. bin/tool -> ../dl/../real/tool with dl -> a/b/real resolves to
// a/b/real/tool; a lexical join would skip dl and land on the real/tool
// decoy.
func TestSeatbeltSymlinkChainResolvesDotDotPhysically(t *testing.T) {
	dir := canonTempDirT(t)
	target := filepath.Join(dir, "a", "b", "real", "tool")
	decoy := filepath.Join(dir, "real", "tool")
	for _, p := range []string{target, decoy} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	spelled := filepath.Join(dir, "bin", "tool")
	dl := filepath.Join(dir, "dl")
	if err := os.MkdirAll(filepath.Dir(spelled), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../dl/../real/tool", spelled); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b/real", dl); err != nil {
		t.Fatal(err)
	}
	want := []string{spelled, dl}
	got, err := seatbeltSymlinkChain(spelled, target)
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("chain = %q, %v; want %q", got, err, want)
	}

	b, base := testSeatbeltBackend(t, nil)
	spec := seatbeltSpec(t, canonTempDirT(t))
	spec.Path, spec.Argv = spelled, []string{"tool"}
	spec.ExeIdentity = execIdentityOf(t, spelled)
	wrapped, calls, err := seatbeltLaunch(t, b, "foreground", spec)
	if err != nil || calls != 1 {
		t.Fatalf("launch = %v, delegate calls %d; want the chain accepted once", err, calls)
	}
	if rule := seatbeltRuleOf(wrapped.Argv[2], `(literal "`+dl+`")`); rule != "file-read-metadata" {
		t.Errorf("directory link %s literal is under %q; want file-read-metadata", dl, rule)
	}
	assertEmptyDir(t, base)
}

// --- #576: Seatbelt cleanup diagnostics and the loader note ---

// wantLoaderNote is seatbeltLoaderNote written out, so a reworded constant
// cannot pass these tests.
const wantLoaderNote = "native sandbox (seatbelt) may deny loader, SDK or cache access outside its allowed roots; this is not a passing check"

// replacePrivateTemp swaps the private temp at dir for a foreign directory
// at the same pathname, so the guarded cleanup must refuse it and report why.
func replacePrivateTemp(t *testing.T, dir string) string {
	t.Helper()
	if err := os.Rename(dir, dir+"-stolen"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// replacedNote is the note a replaced private temp at dir must produce,
// written out from the guard's error text. The fixture path must leave the
// note under the 256-byte cut, or the comparison would test truncation.
func replacedNote(t *testing.T, dir string) string {
	t.Helper()
	note := "sandbox temp cleanup: tools: seatbelt temp " + dir + " was replaced; cleanup abandoned"
	if len(note) > 256 {
		t.Fatalf("fixture temp path too long for an uncut note (%d bytes): %s", len(note), dir)
	}
	return note
}

// seatbeltTestManager is a manager over b bound to the normalized Seatbelt
// policy, the pairing newExecBackend produces, with b's fake delegates.
func seatbeltTestManager(t *testing.T, b *seatbeltBackend) *BackgroundManager {
	t.Helper()
	m := newBackgroundManagerWithBackend(bindExecBackend(b, mustNormalizeSandbox(t, seatbeltTestCfg())), rand.Reader)
	t.Cleanup(m.Shutdown)
	return m
}

// seatbeltBgTools builds the background exec tool set over b, keyed by tool
// name, optionally with scratch on a canonical snapshot base.
func seatbeltBgTools(t *testing.T, b *seatbeltBackend, scratch bool) map[string]agent.Tool {
	t.Helper()
	toolsList, err := NewExecToolsWithBackgroundOptions(buildIsolationWorkspace(t), seatbeltTestManager(t, b),
		ExecToolsOptions{Scratch: ScratchConfig{Enabled: scratch}})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]agent.Tool{}
	for _, tool := range toolsList {
		byName[tool.Spec().Name] = tool
	}
	if scratch {
		canonicalScratchBase(t, byName["start_command"].(*StartCommand).scratchRT)
	}
	return byName
}

// canonicalScratchBase points rt's snapshots at a symlink-free base: Seatbelt
// requires the rewritten workspace root to be canonical.
func canonicalScratchBase(t *testing.T, rt *scratchRuntime) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt.tempBase = base
}

// TestSeatbeltCleanupFailureIsReported: the foreground replacement race
// leaves the command's result untouched and reports the refused cleanup as
// the only note (exit 0 adds no loader note).
func TestSeatbeltCleanupFailureIsReported(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) }}
	res, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t)))
	if err != nil || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("cleanup outcome overwrote the command result: res=%+v err=%v", res, err)
	}
	if want := []string{replacedNote(t, temp)}; !slices.Equal(res.Notes, want) {
		t.Fatalf("Notes = %q, want %q", res.Notes, want)
	}
}

// leakedTempName is the credential-shaped name a command plants in its private
// temp; no model-facing text may carry it or any other child pathname.
const leakedTempName = "id_ed25519"

// cleanupFailureBackend plants the child during preparation, once the private
// temp exists. Setup errors return through the backend so a background start
// always finishes releasing its reservation before the test can fail.
func cleanupFailureBackend(t *testing.T, temp *string, prepareErr error) *seatbeltBackend {
	t.Helper()
	b, base := testSeatbeltBackend(t, &captureRunner{})
	systemRoots := b.systemRoots
	b.systemRoots = func(root string) ([]string, error) {
		entries, err := os.ReadDir(base)
		if err != nil {
			return nil, err
		}
		if len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "go-llm-seatbelt-") {
			return nil, fmt.Errorf("want one private temp in %s, got %v", base, entries)
		}
		*temp = filepath.Join(base, entries[0].Name())
		held := filepath.Join(*temp, "held")
		if err := os.Mkdir(held, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(held, leakedTempName), []byte("x"), 0o600); err != nil {
			return nil, err
		}
		if err := os.Chmod(held, 0o500); err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
		if prepareErr != nil {
			return nil, prepareErr
		}
		return systemRoots(root)
	}
	return b
}

// unremovedNote is the note a private temp at dir whose removal failed on a
// child must produce: the temp go-llm created, the operation and the errno,
// never the child's name.
func unremovedNote(dir string) string {
	return "sandbox temp cleanup: tools: seatbelt temp " + dir + " not removed: unlinkat: permission denied"
}

// TestSeatbeltCleanupFailureHidesChildPaths: a private-temp removal that fails
// on a command-created child reports the failure without that child's
// pathname, on every route a cleanup note reaches the model: run_command
// (Run), start_command's spawn failure (Start), command_status (Wait), and a
// prepare failure. The child names never pass the credential screen.
func TestSeatbeltCleanupFailureHidesChildPaths(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes entries of a 0500 directory; the fixture needs an unprivileged user")
	}
	// Keep each subtest's private t.TempDir short enough for the whole note
	// to fit under cleanupNoteMax, even when the caller sets a long TMPDIR.
	t.Setenv("TMPDIR", seatbeltTempBase)
	check := func(t *testing.T, temp, content string) {
		t.Helper()
		if strings.Contains(content, leakedTempName) || strings.Contains(content, temp+"/") {
			t.Fatalf("model-facing text carries a private-temp child path:\n%s", content)
		}
		// The whole note, ending at a line end or the text's end, so nothing
		// (a relative child name, say) can trail it.
		if want := unremovedNote(temp); !strings.Contains(content, want+"\n") && !strings.HasSuffix(content, want) {
			t.Fatalf("model-facing text:\n%s\nwant the whole cleanup note %q", content, want)
		}
	}
	t.Run("run", func(t *testing.T) {
		var temp string
		b := cleanupFailureBackend(t, &temp, nil)
		res := planAndInvoke(t, NewRunCommand(mustWorkspace(t, canonTempDirT(t)), b), `{"argv":["/bin/echo","hi"]}`)
		if !strings.HasPrefix(res.Content, "exit code: 0\n") {
			t.Fatalf("unexpected run result: %s", res.Content)
		}
		check(t, temp, res.Content)
	})
	t.Run("start failure", func(t *testing.T) {
		var temp string
		b := cleanupFailureBackend(t, &temp, nil)
		b.starter = &captureStarter{err: errors.New("spawn failed")}
		sc := seatbeltBgTools(t, b, false)["start_command"].(*StartCommand)
		raw := json.RawMessage(`{"argv":["/bin/echo","hi"]}`)
		if _, err := sc.Plan(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
		res, err := sc.Invoke(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content, "spawn failed") {
			t.Fatalf("unexpected start result: %s", res.Content)
		}
		check(t, temp, res.Content)
	})
	t.Run("wait", func(t *testing.T) {
		var temp string
		b := cleanupFailureBackend(t, &temp, nil)
		b.starter = &captureStarter{proc: &fakeProcess{pid: 4242}}
		byName := seatbeltBgTools(t, b, false)
		status := bgAwaitExit(t, byName, bgStart(t, byName, `{"argv":["/bin/echo","hi"]}`))
		if !strings.Contains(status, "\nexit_code: 0\n") {
			t.Fatalf("unexpected job status: %s", status)
		}
		check(t, temp, status)
	})
	t.Run("prepare failure", func(t *testing.T) {
		var temp string
		collectorErr := errors.New("collector down")
		b := cleanupFailureBackend(t, &temp, collectorErr)
		_, err := b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t)))
		if !errors.Is(err, collectorErr) {
			t.Fatalf("Run = %v; want the collector error", err)
		}
		check(t, temp, err.Error())
	})
}

// TestSeatbeltCleanupNoteJoinsPrepareFailure: a prepare failure whose own
// cleanup is refused keeps its error class and carries the note, on both
// lifetimes. The collector hook is the last step before the failure, so it
// can swap the temp prepare just made.
func TestSeatbeltCleanupNoteJoinsPrepareFailure(t *testing.T) {
	for _, lifetime := range seatbeltLifetimes {
		t.Run(lifetime, func(t *testing.T) {
			b, base := testSeatbeltBackend(t, &captureRunner{})
			b.starter = &captureStarter{proc: &fakeProcess{}}
			collectorErr := errors.New("collector down")
			var temp string
			b.systemRoots = func(string) ([]string, error) {
				made, err := filepath.Glob(filepath.Join(base, "go-llm-seatbelt-*"))
				if err != nil || len(made) != 1 {
					t.Fatalf("private temps = %q, %v; want exactly one", made, err)
				}
				temp = replacePrivateTemp(t, made[0])
				return nil, collectorErr
			}
			var err error
			if lifetime == "foreground" {
				_, err = b.Run(context.Background(), seatbeltSpec(t, canonTempDirT(t)))
			} else {
				_, err = b.Start(seatbeltSpec(t, canonTempDirT(t)), io.Discard, io.Discard)
			}
			if !errors.Is(err, collectorErr) {
				t.Fatalf("err = %v; want it to wrap %v", err, collectorErr)
			}
			if want := "collector down; " + replacedNote(t, temp); err.Error() != want {
				t.Fatalf("err = %q\nwant %q", err, want)
			}
		})
	}
}

// TestSeatbeltCleanupNoteOnTimeout: a timed-out run_command still reports
// the refused cleanup after its timeout text.
func TestSeatbeltCleanupNoteOnTimeout(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{
		res:    execResult{ExitCode: -1, TimedOut: true},
		err:    context.DeadlineExceeded,
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	rc := NewRunCommand(mustWorkspace(t, canonTempDirT(t)), b)
	res := planAndInvoke(t, rc, `{"argv":["/bin/echo","hi"],"timeout_seconds":7}`)
	if want := "command timed out after 7s\nnote: " + replacedNote(t, temp); !res.IsError || res.Content != want {
		t.Fatalf("result = %+v\nwant error %q", res, want)
	}
}

// TestSeatbeltCleanupNoteOnScratchForeground: the scratched foreground path
// renders the same notes as the plain one, with the exit code unchanged.
func TestSeatbeltCleanupNoteOnScratchForeground(t *testing.T) {
	rc, rt, _ := scratchExecTools(t, buildIsolationWorkspace(t), ScratchConfig{Enabled: true})
	canonicalScratchBase(t, rt)
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{
		res:    execResult{ExitCode: 4},
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	rc.runner = b
	res := planAndInvoke(t, rc, `{"argv":["/bin/echo","hi"]}`)
	want := "exit code: 4\nnote: " + wantLoaderNote + "\nnote: " + replacedNote(t, temp) +
		"\n--- stdout ---\n\n--- stderr ---\n"
	if res.IsError || !strings.HasPrefix(res.Content, "scratch: id=") || !strings.HasSuffix(res.Content, want) {
		t.Fatalf("result = %+v\nwant scratch line then %q", res, want)
	}
}

// TestSeatbeltCleanupNoteSurvivesScratchBackground: scratch plus background
// plus a refused cleanup reaches command_status after the unchanged exit
// code, through the scratchProcess wrapper.
func TestSeatbeltCleanupNoteSurvivesScratchBackground(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.starter = &captureStarter{
		proc:   &fakeProcess{pid: 4242, code: 5},
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	byName := seatbeltBgTools(t, b, true)
	final := bgAwaitExit(t, byName, bgStart(t, byName, `{"argv":["/bin/echo","hi"]}`))
	if want := "exit_code: 5\nnote: " + replacedNote(t, temp) + "\n"; !strings.HasSuffix(final, want) {
		t.Fatalf("command_status:\n%s\nwant suffix %q", final, want)
	}
}

// TestSeatbeltStartFailureJoinsCleanup: a spawn failure whose cleanup is
// refused keeps the starter's error class and carries the note.
func TestSeatbeltStartFailureJoinsCleanup(t *testing.T) {
	spawnErr := errors.New("spawn failed")
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.starter = &captureStarter{err: spawnErr, during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) }}
	proc, err := b.Start(seatbeltSpec(t, canonTempDirT(t)), io.Discard, io.Discard)
	if proc != nil || !errors.Is(err, spawnErr) {
		t.Fatalf("Start = %v, %v; want no process and the spawn error", proc, err)
	}
	if want := "spawn failed; " + replacedNote(t, temp); err.Error() != want {
		t.Fatalf("err = %q\nwant %q", err, want)
	}
}

// TestSeatbeltAbandonedStartJoinsCleanup: a start canceled between spawn and
// registration is reaped synchronously; its refused cleanup joins the
// cancellation without hiding it.
func TestSeatbeltAbandonedStartJoinsCleanup(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var temp string
	inner := &fakeProcess{pid: 4242}
	b.starter = &captureStarter{proc: inner, during: func(s execSpec) {
		temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
		cancel()
	}}
	st, err := seatbeltTestManager(t, b).start(ctx, seatbeltSpec(t, canonTempDirT(t)), "(workspace root)")
	if st.Handle != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("start = %+v, %v; want no job and the cancellation", st, err)
	}
	if want := "context canceled; " + replacedNote(t, temp); err.Error() != want {
		t.Fatalf("err = %q\nwant %q", err, want)
	}
	if inner.killCalls != 1 {
		t.Fatalf("abandoned process kills = %d, want 1", inner.killCalls)
	}
}

// TestSeatbeltAbandonedStartNoteReachesStartResult: the abandoned job is
// never registered, so command_status cannot show its note; start_command's
// canceled result must, on the plain and the scratched path.
func TestSeatbeltAbandonedStartNoteReachesStartResult(t *testing.T) {
	// Short names: t.TempDir puts them in the path replacedNote must fit.
	for name, scratch := range map[string]bool{"plain": false, "scratch": true} {
		t.Run(name, func(t *testing.T) {
			b, _ := testSeatbeltBackend(t, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var temp string
			b.starter = &captureStarter{proc: &fakeProcess{pid: 4242}, during: func(s execSpec) {
				temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
				cancel()
			}}
			sc := seatbeltBgTools(t, b, scratch)["start_command"].(*StartCommand)
			raw := json.RawMessage(`{"argv":["/bin/echo","hi"]}`)
			if _, err := sc.Plan(context.Background(), raw); err != nil {
				t.Fatal(err)
			}
			res, err := sc.Invoke(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			if want := "start canceled\nnote: " + replacedNote(t, temp); !res.IsError || res.Content != want {
				t.Fatalf("result = %+v\nwant error %q", res, want)
			}
		})
	}
}

// TestSeatbeltVerifierLoaderFailureIsNotPass runs a real failing command
// through a Seatbelt verifier slot: the observation is a failure carrying the
// loader note, never the pass marker.
func TestSeatbeltVerifierLoaderFailureIsNotPass(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	slot := newTestSlot(t, root, seatbeltTestCfg())
	cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), seatbeltTestCfg(), []string{"/usr/bin/false"}, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := slot.Verify(context.Background(), approved())
	if err != nil {
		t.Fatal(err)
	}
	want := "status: failed\nexit_code: 1\ntimed_out: false\noutput_truncated: false\nnote: " + wantLoaderNote + "\n"
	if !strings.HasSuffix(out, want) || strings.Contains(out, "status: passed\nexit_code: 0\n") {
		t.Fatalf("observation:\n%s\nwant suffix %q and no pass marker", out, want)
	}
}

// TestSeatbeltVerifierErrorRendersNotes: a verifier spawn failure is an error
// observation that still carries the loader note and the refused cleanup.
func TestSeatbeltVerifierErrorRendersNotes(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{
		err:    errors.New("spawn failed"),
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	root := canonTempDirT(t)
	cmd, err := newVerifyCommandWithBackend(mustWorkspace(t, root),
		bindExecBackend(b, mustNormalizeSandbox(t, seatbeltTestCfg())), []string{"/bin/echo", "hi"}, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	slot := newTestSlot(t, root, seatbeltTestCfg())
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := slot.Verify(context.Background(), approved())
	if err != nil {
		t.Fatal(err)
	}
	want := "status: error\nreason: spawn failed\nnote: " + wantLoaderNote + "\nnote: " + replacedNote(t, temp) + "\n"
	if !strings.HasSuffix(out, want) {
		t.Fatalf("observation:\n%s\nwant suffix %q", out, want)
	}
}

// TestSeatbeltCleanupNoteInStopResult: stop_command reports a job's final
// state, so a refused cleanup must reach its result on both Stop branches:
// a job the stop kills, and one that had already finished.
func TestSeatbeltCleanupNoteInStopResult(t *testing.T) {
	for _, tc := range []struct {
		name  string
		proc  backgroundProcess
		state string
	}{
		{"stopped", newFakeProc(4242), "state: killed\nexit_code: -1\n"},
		{"already finished", &fakeProcess{pid: 4242, code: 5}, "state: exited\nexit_code: 5\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := testSeatbeltBackend(t, nil)
			var temp string
			b.starter = &captureStarter{proc: tc.proc, during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) }}
			byName := seatbeltBgTools(t, b, false)
			handle := bgStart(t, byName, `{"argv":["/bin/echo","hi"]}`)
			if tc.name == "already finished" {
				bgAwaitExit(t, byName, handle)
			}
			res, err := byName["stop_command"].Invoke(context.Background(), json.RawMessage(fmt.Sprintf(`{"handle":%q}`, handle)))
			if err != nil {
				t.Fatal(err)
			}
			want := "handle: " + handle + "\n" + tc.state + "note: " + replacedNote(t, temp) + "\n"
			if res.IsError || res.Content != want {
				t.Fatalf("stop result = %+v\nwant %q", res, want)
			}
		})
	}
}

// TestSeatbeltSpawnFailureRendersNotes: run_command's own spawn failure is
// where the loader note matters most; it renders after the failure text,
// followed by the refused cleanup.
func TestSeatbeltSpawnFailureRendersNotes(t *testing.T) {
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{
		err:    errors.New("spawn failed"),
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	rc := NewRunCommand(mustWorkspace(t, canonTempDirT(t)), b)
	res := planAndInvoke(t, rc, `{"argv":["/bin/echo","hi"]}`)
	want := "command failed to run: spawn failed\nnote: " + wantLoaderNote + "\nnote: " + replacedNote(t, temp)
	if !res.IsError || res.Content != want {
		t.Fatalf("result = %+v\nwant error %q", res, want)
	}
}

// TestSeatbeltScratchSpawnFailureKeepsNotes: the scratched runErr branch
// renders the same notes after the scratch line.
func TestSeatbeltScratchSpawnFailureKeepsNotes(t *testing.T) {
	rc, rt, _ := scratchExecTools(t, buildIsolationWorkspace(t), ScratchConfig{Enabled: true})
	canonicalScratchBase(t, rt)
	b, _ := testSeatbeltBackend(t, nil)
	var temp string
	b.runner = &captureRunner{
		err:    errors.New("spawn failed"),
		during: func(s execSpec) { temp = replacePrivateTemp(t, tmpdirOf(t, s.Env)) },
	}
	rc.runner = b
	res := planAndInvoke(t, rc, `{"argv":["/bin/echo","hi"]}`)
	want := "command failed to run: spawn failed\nnote: " + wantLoaderNote + "\nnote: " + replacedNote(t, temp)
	if !res.IsError || !strings.HasPrefix(res.Content, "scratch: id=") || !strings.HasSuffix(res.Content, "\n"+want) {
		t.Fatalf("result = %+v\nwant scratch line then %q", res, want)
	}
}

// TestSeatbeltCanceledRunCarriesNoLoaderNote: a run the caller canceled while
// it ran says nothing about the loader, so it carries no note; the error
// stays the cancellation. (A context canceled before admission spawns
// nothing; TestSeatbeltAdmission covers that.)
func TestSeatbeltCanceledRunCarriesNoLoaderNote(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b, _ := testSeatbeltBackend(t, &captureRunner{
		res: execResult{ExitCode: -1}, err: context.Canceled,
		during: func(execSpec) { cancel() },
	})
	res, err := b.Run(ctx, seatbeltSpec(t, canonTempDirT(t)))
	if !errors.Is(err, context.Canceled) || res.ExitCode != -1 {
		t.Fatalf("Run = %+v, %v; want the canceled result unchanged", res, err)
	}
	if res.Notes != nil {
		t.Fatalf("canceled run carries notes %q; want none", res.Notes)
	}
}

// --- Inherited descriptors (#576 final review I1/I2) ---
//
// None of these run in parallel: descriptor flags are process-global, and a
// descriptor leaked here would reach any concurrent test's children.

// leakFD returns fd with FD_CLOEXEC cleared, closed at cleanup, after
// checking independently of the audit that a child would inherit it.
func leakFD(t *testing.T, fd int) int {
	t.Helper()
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC != 0 {
		t.Fatalf("precondition: fd %d flags=%d err=%v, want it inheritable", fd, flags, err)
	}
	return fd
}

// inheritableHostFDs lists the descriptors above stdio a child would
// inherit, read without the audit's code.
func inheritableHostFDs(t *testing.T) []int {
	t.Helper()
	f, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var fds []int
	for _, name := range names {
		var fd int
		if _, err := fmt.Sscan(name, &fd); err != nil || fd <= 2 {
			continue
		}
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil && flags&unix.FD_CLOEXEC == 0 {
			fds = append(fds, fd)
		}
	}
	return fds
}

// seatbeltShellSpec runs script under /bin/sh in ws.
func seatbeltShellSpec(t *testing.T, ws, script string) execSpec {
	t.Helper()
	return execSpec{
		Path:          "/bin/sh",
		Argv:          []string{"/bin/sh", "-c", script},
		Dir:           ws,
		Env:           []string{"PATH=/usr/bin:/bin", "HOME=" + os.Getenv("HOME")},
		WorkspaceRoot: ws,
		ExeIdentity:   execIdentityOf(t, "/bin/sh"),
		Screen:        testScreen(),
	}
}

// The bypass the final review demonstrated: Seatbelt never re-checks a write
// through an already-open descriptor, so a writable descriptor the launcher
// leaked would carry a sandboxed write outside the workspace. The backend
// refuses to spawn while one exists, and nothing lands.
func TestSeatbeltRefusesInheritableHostFD(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	dir, _ := outsideCanaryDir(t, ws)
	backend, err := newExecBackend(seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "leaked.txt")
	fd, err := unix.Open(outside, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	leakFD(t, fd)

	res, err := backend.Run(context.Background(), seatbeltShellSpec(t, ws, fmt.Sprintf("printf leaked >&%d", fd)))
	if got, rerr := os.ReadFile(outside); rerr != nil || len(got) != 0 {
		t.Fatalf("outside file = %q (err %v), want it empty: the write escaped through fd %d (Run = %+v, %v)", got, rerr, fd, res, err)
	}
	want := fmt.Sprintf("tools: seatbelt refuses to spawn with inheritable host fd %d (missing FD_CLOEXEC)", fd)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run with inheritable fd %d = %+v, %v; want the refusal %q", fd, res, err, want)
	}

	// Control: with the descriptor close-on-exec the same command runs, and
	// the descriptor is gone in the child.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	res, err = backend.Run(context.Background(), seatbeltShellSpec(t, ws, fmt.Sprintf("printf leaked >&%d", fd)))
	if err != nil || res.ExitCode == 0 {
		t.Fatalf("control Run = exit %d, %v; want a ran command whose write to fd %d fails", res.ExitCode, err, fd)
	}
	if got, _ := os.ReadFile(outside); len(got) != 0 {
		t.Fatalf("outside file = %q after the control, want it empty", got)
	}
}

// ValidateSandbox fails at construction, wrapped in ErrSandboxPolicy, where
// every later spawn would be refused (I2): a library host learns before it
// advertises the backend.
func TestSeatbeltValidateSandboxRefusesInheritableFD(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	fd, err := unix.Open("/dev/null", unix.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	leakFD(t, fd)
	err = ValidateSandbox(seatbeltTestCfg(), root)
	want := fmt.Sprintf("tools: seatbelt refuses to spawn with inheritable host fd %d (missing FD_CLOEXEC)", fd)
	if !errors.Is(err, ErrSandboxPolicy) || !strings.Contains(err.Error(), want) {
		t.Fatalf("ValidateSandbox with inheritable fd %d = %v, want ErrSandboxPolicy and %q", fd, err, want)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	if err := ValidateSandbox(seatbeltTestCfg(), root); err != nil {
		t.Fatalf("control ValidateSandbox = %v, want nil", err)
	}
}

// The netsrc repair keys on the control's id, never on the socket family:
// another kernel control a launcher leaks (here com.apple.network.statistics,
// which an unprivileged process can connect; utun_control, IP egress, needs
// root) is refused like any other descriptor.
func TestSeatbeltRefusesOtherKernelControlSocket(t *testing.T) {
	requireSeatbeltCapability(t)
	ws := canonTempDirT(t)
	backend, err := newExecBackend(seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	id, err := kernelControlID("com.apple.network.statistics")
	if err != nil {
		t.Fatalf("resolve com.apple.network.statistics: %v", err)
	}
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		t.Fatal(err)
	}
	leakFD(t, fd)
	if err := unix.Connect(fd, &unix.SockaddrCtl{ID: id}); err != nil {
		t.Fatalf("connect com.apple.network.statistics: %v", err)
	}
	if sa, err := unix.Getpeername(fd); err != nil {
		t.Fatalf("precondition: getpeername: %v", err)
	} else if ctl, ok := sa.(*unix.SockaddrCtl); !ok || ctl.ID != id {
		t.Fatalf("precondition: peer = %#v, want a kernel control with id %d", sa, id)
	}
	_, err = backend.Run(context.Background(), seatbeltShellSpec(t, ws, "true"))
	want := fmt.Sprintf("tools: seatbelt refuses to spawn with inheritable host fd %d (missing FD_CLOEXEC)", fd)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run with a leaked network.statistics control socket = %v, want %q", err, want)
	}
}

func TestSeatbeltNetsrcNotInherited(t *testing.T) {
	requireSeatbeltCapability(t)
	if raceInstrumented {
		t.Skip("helper legs run in the non-race pass")
	}
	id, err := kernelControlID(seatbeltNetsrcControl)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err != nil {
		t.Fatal(err)
	}
	leakFD(t, fd)
	if err := unix.Connect(fd, &unix.SockaddrCtl{ID: id}); err != nil {
		t.Fatal(err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	query := func() {
		t.Helper()
		// NETSRC v2 routing query for loopback; all bytes are synthetic.
		request := [36]byte{0: 2, 8: 16, 9: unix.AF_INET, 12: 127, 15: 1}
		if n, err := unix.Write(fd, request[:]); err != nil || n != len(request) {
			t.Fatalf("parent netsrc query: n=%d err=%v", n, err)
		}
		var reply [128]byte
		if n, err := unix.Read(fd, reply[:]); err != nil || n == 0 {
			t.Fatalf("parent netsrc reply: n=%d err=%v", n, err)
		}
	}
	query()
	backend, err := newExecBackend(seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("construction left netsrc inheritable: flags=%d err=%v", flags, err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ws := canonTempDirT(t)
	spec := execSpec{
		Path: exe, Argv: []string{exe, "-test.run=^TestSeatbeltHelperProcess$", "--", "netsrcclosed", fmt.Sprint(fd), fmt.Sprint(id)},
		Dir: ws, WorkspaceRoot: ws, ExeIdentity: execIdentityOf(t, exe),
		Env: []string{"PATH=/usr/bin:/bin", "GO_LLM_SEATBELT_HELPER=1"}, Screen: testScreen(),
	}
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			// Also repair resolver sockets created after backend construction.
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
				t.Fatal(err)
			}
			if background {
				out := &lockedBuffer{}
				proc, err := backend.Start(spec, out, out)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = proc.Kill() }()
				if code, _, err := proc.Wait(); err != nil || code != 0 || !strings.Contains(out.String(), "HELPER-OK: netsrc closed") {
					t.Fatalf("background exit=%d err=%v output=%s", code, err, out.String())
				}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				res, err := backend.Run(ctx, spec)
				if err != nil || res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "HELPER-OK: netsrc closed") {
					t.Fatalf("foreground result=%+v err=%v stdout=%s", res, err, res.Stdout)
				}
			}
			query()
		})
	}
}

func TestSeatbeltExecRestrictedToAllowances(t *testing.T) {
	requireSeatbeltCapability(t)
	parent := canonTempDirT(t)
	ws := filepath.Join(parent, "workspace")
	outside := filepath.Join(parent, "workspace-sibling")
	for _, dir := range []string{ws, outside} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const marker = "EXEC-ALLOWANCE-CONTROL"
	foreignExe := filepath.Join(outside, "echo")
	workspaceExe := filepath.Join(ws, "echo")
	source := filepath.Join(parent, "echo.c")
	if err := os.WriteFile(source, []byte("extern int puts(const char *);\nint main(void) { puts(\""+marker+"\"); return 0; }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	build := exec.CommandContext(ctx, "/usr/bin/cc", source, "-o", foreignExe)
	build.Env = []string{"PATH=/usr/bin:/bin", "TMPDIR=" + parent}
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build synthetic native executable: %v\n%s", err, out)
	}
	binary, err := os.ReadFile(foreignExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workspaceExe, binary, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(foreignExe, marker)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != marker+"\n" {
		t.Fatalf("host control: %q, %v", out, err)
	}
	for _, allowNetwork := range []bool{false, true} {
		cfg := seatbeltTestCfg()
		cfg.AllowNetwork = allowNetwork
		for _, background := range []bool{false, true} {
			t.Run(fmt.Sprintf("network=%t/background=%t", allowNetwork, background), func(t *testing.T) {
				backend, err := newExecBackend(cfg)
				if err != nil {
					t.Fatal(err)
				}
				spec := seatbeltShellSpec(t, ws, fmt.Sprintf("exec %q %s", foreignExe, marker))
				// Route-specific refusal oracle (#708): a shell `exec` of an
				// outside target is refused with exit 126 and a /bin/sh
				// diagnostic naming the target. Assert that one diagnostic
				// line, not all of stderr (the /private/var/select/sh selector
				// line is unrelated noise).
				const wantExit = 126
				wantDiag := foreignExe + ": Operation not permitted"
				if background {
					out := &lockedBuffer{}
					proc, err := backend.Start(spec, out, out)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = proc.Kill() }()
					code, _, err := proc.Wait()
					if err != nil || code != wantExit || strings.Contains(out.String(), marker) ||
						!strings.Contains(out.String(), wantDiag) {
						t.Fatalf("outside executable: exit=%d (want %d) err=%v output=%s", code, wantExit, err, out.String())
					}
				} else {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					res, err := backend.Run(ctx, spec)
					if err != nil || res.ExitCode != wantExit || strings.Contains(string(res.Stdout), marker) ||
						!strings.Contains(string(res.Stderr), wantDiag) {
						t.Fatalf("outside executable: result=%+v err=%v", res, err)
					}
				}
			})
		}
	}
	for name, argv := range map[string][]string{
		"approved external executable": {foreignExe, marker},
		"system child":                 {"/bin/sh", "-c", "/bin/echo " + marker},
		"workspace child":              {"/bin/sh", "-c", fmt.Sprintf("%q %s", workspaceExe, marker)},
		"private temp child":           {"/bin/sh", "-c", fmt.Sprintf(`/bin/cp %q "$TMPDIR/echo" && "$TMPDIR/echo" %s`, workspaceExe, marker)},
	} {
		t.Run(name, func(t *testing.T) {
			res := realSeatbeltRun(t, seatbeltTestCfg(), ws, argv)
			if res.ExitCode != 0 || string(res.Stdout) != marker+"\n" {
				t.Fatalf("allowed executable: exit=%d stdout=%s stderr=%s", res.ExitCode, res.Stdout, res.Stderr)
			}
		})
	}
}

// libSystem's resolver leaves a non-CLOEXEC com.apple.netsrc control socket in
// the process after a lookup that returns several addresses; "localhost"
// (::1 and 127.0.0.1) is one. The audit repairs it without breaking DNS or commands.
func TestSeatbeltRunsAfterLocalhostLookup(t *testing.T) {
	requireSeatbeltCapability(t)
	if _, err := net.LookupHost("localhost"); err != nil {
		t.Fatalf("LookupHost(localhost): %v", err)
	}
	res := realSeatbeltRun(t, seatbeltTestCfg(), canonTempDirT(t), []string{"/bin/echo", "hi"})
	if res.ExitCode != 0 || string(res.Stdout) != "hi\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q, want exit 0 and \"hi\\n\"", res.ExitCode, res.Stdout, res.Stderr)
	}
	if fds := inheritableHostFDs(t); len(fds) != 0 {
		t.Fatalf("command left inheritable descriptors: %v", fds)
	}
	if _, err := net.LookupHost("localhost"); err != nil {
		t.Fatalf("LookupHost(localhost) after repair: %v", err)
	}
}

// The repair refuses on any doubt: a getpeername or id-resolution error,
// a peer that is not a kernel control, or another control's id.
func TestSeatbeltNetsrcRepairRefusesOnDoubt(t *testing.T) {
	const netsrc = 7
	errBoom := errors.New("boom")
	idOK := func(name string) (uint32, error) {
		if name != "com.apple.netsrc" {
			t.Fatalf("resolved control %q, want com.apple.netsrc", name)
		}
		return netsrc, nil
	}
	for _, tc := range []struct {
		name string
		id   func(string) (uint32, error)
		peer func(int) (unix.Sockaddr, error)
		want bool
	}{
		{"netsrc peer", idOK, func(int) (unix.Sockaddr, error) { return &unix.SockaddrCtl{ID: netsrc, Unit: 234}, nil }, true},
		{"other control", idOK, func(int) (unix.Sockaddr, error) { return &unix.SockaddrCtl{ID: netsrc + 1}, nil }, false},
		{"not a control", idOK, func(int) (unix.Sockaddr, error) { return &unix.SockaddrInet4{Port: 443}, nil }, false},
		{"getpeername error", idOK, func(int) (unix.Sockaddr, error) { return nil, unix.ENOTSOCK }, false},
		{"id error", func(string) (uint32, error) { return netsrc, errBoom }, func(int) (unix.Sockaddr, error) { return &unix.SockaddrCtl{ID: netsrc}, nil }, false},
		{"zero id", func(string) (uint32, error) { return 0, nil }, func(int) (unix.Sockaddr, error) { return &unix.SockaddrCtl{}, nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := netsrcControlSocket(tc.id, tc.peer)(3); got != tc.want {
				t.Fatalf("may repair = %t, want %t", got, tc.want)
			}
		})
	}
	t.Run("id resolved once per audit", func(t *testing.T) {
		calls := 0
		mayRepair := netsrcControlSocket(func(string) (uint32, error) { calls++; return netsrc, nil },
			func(int) (unix.Sockaddr, error) { return &unix.SockaddrCtl{ID: netsrc}, nil })
		mayRepair(3)
		mayRepair(4)
		if calls != 1 {
			t.Fatalf("id resolutions = %d, want 1", calls)
		}
	})
}

// TestSeatbeltAuditConcurrentKernelControlIDNoDeadlock verifies that running
// rejectInheritableFDs with netsrcControlSocket(kernelControlID, ...) while a
// sibling goroutine contends on syscall.ForkLock.Lock cannot deadlock via
// recursive ForkLock.RLock (#711).
func TestSeatbeltAuditConcurrentKernelControlIDNoDeadlock(t *testing.T) {
	fdDir := t.TempDir()
	f := filepath.Join(t.TempDir(), "non-socket")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(f, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := os.WriteFile(filepath.Join(fdDir, strconv.Itoa(fd)), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
				syscall.ForkLock.Lock()
				runtime.Gosched()
				syscall.ForkLock.Unlock()
			}
		}
	}()

	done := make(chan error, 1)
	go func() {
		for range 20 {
			err := rejectInheritableFDs("seatbelt", fdDir, netsrcControlSocket(kernelControlID, unix.Getpeername))
			if err == nil || !strings.Contains(err.Error(), "refuses to spawn with inheritable host fd") {
				done <- fmt.Errorf("unexpected audit result: %v", err)
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		close(stop)
		<-writerDone
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(stop)
		t.Fatal("deadlock in seatbelt FD audit under ForkLock contention")
	}
}

// TestProbeSeatbeltUnavailableInsideASandbox runs the real probe in a child
// confined by an allow-default Seatbelt profile, where macOS refuses to apply
// the deny-default profile every command needs: the probe must report
// Seatbelt unavailable. The parent's own probe passing is the control.
func TestProbeSeatbeltUnavailableInsideASandbox(t *testing.T) {
	if os.Getenv("GO_LLM_SEATBELT_PROBE_CHILD") == "1" {
		_, err := newSeatbeltExecBackend(seatbeltTestCfg())
		fmt.Printf("PROBE-RESULT: %v\n", err)
		return
	}
	requireSeatbeltCapability(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, seatbeltExecPath, "-p", "(version 1)(allow default)",
		exe, "-test.run=^TestProbeSeatbeltUnavailableInsideASandbox$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GO_LLM_SEATBELT_PROBE_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed child: %v\n%s", err, out)
	}
	const want = "PROBE-RESULT: tools: seatbelt unavailable on this host"
	if !strings.Contains(string(out), want) {
		t.Fatalf("sandboxed child output:\n%s\nwant a line starting %q", out, want)
	}
}

// --- Git metadata deny (#721): real processes under real sandbox-exec ---
//
// The rows write with the shell, not git: the production profile cannot run
// git at all (it denies Homebrew git its pcre2 dylib and Apple's git its
// developer directory); real git under these rules was measured in the #721
// spike.

// realSeatbeltBackend builds one real Seatbelt backend (construction runs the
// probe) for a test's many seatbeltRunWith calls.
func realSeatbeltBackend(t *testing.T) resolvedExecBackend {
	t.Helper()
	backend, err := newExecBackend(seatbeltTestCfg())
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

// gitMetaAttackNamed returns the gitMetaAttacks row called name.
func gitMetaAttackNamed(t *testing.T, name string) gitMetaAttack {
	t.Helper()
	for _, a := range gitMetaAttacks {
		if a.name == name {
			return a
		}
	}
	t.Fatalf("gitMetaAttacks has no row %q", name)
	return gitMetaAttack{}
}

// runGitMetaAttack is runGitMetaAttackWith through a real Seatbelt backend.
func runGitMetaAttack(t *testing.T, backend commandRunner, root string, a gitMetaAttack) (before string, res execResult) {
	t.Helper()
	return runGitMetaAttackWith(t, root, a, func(snippet string) execResult {
		return seatbeltRunWith(t, backend, root, []string{"/bin/sh", "-c", snippet})
	})
}

// TestSeatbeltGitMetadataDenied: no attack row, Seatbelt-only rows included,
// changes the git metadata under the production profile.
func TestSeatbeltGitMetadataDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	backend := realSeatbeltBackend(t)
	for _, a := range gitMetaAttacks {
		t.Run(a.name, func(t *testing.T) {
			root := canonTempDirT(t)
			// containment: GITMETA-SEATBELT
			before, res := runGitMetaAttack(t, backend, root, a)
			requireGitMetaUnchanged(t, root, before, resDetail(res), a.protectedOnly(false))
		})
	}
}

// TestSeatbeltGitMetadataDeniedWithoutDiscovery: with discovery returning
// nothing, the profile's any-depth rules (1-4) alone still refuse the
// top-level rows, so a discovery bug cannot weaken them. The control row runs
// first: it needs a per-git-dir rule, so it changing the snapshot shows the
// empty layout reached the profile and the rows test rules 1-4 alone.
func TestSeatbeltGitMetadataDeniedWithoutDiscovery(t *testing.T) {
	requireSeatbeltCapability(t)
	backend := realSeatbeltBackend(t)
	sb, ok := backend.execBackend.(*seatbeltBackend)
	if !ok {
		t.Fatalf("backend = %T, want *seatbeltBackend", backend.execBackend)
	}
	// The real pinned walk keeps the post-run check's baseline and view; only
	// the layout the profile is built from is emptied.
	sb.inspect = func(ctx context.Context, v sandboxRootView, root string) (sandboxGitLayout, error) {
		l, err := inspectSandboxWorkspaceNamed(ctx, v, root)
		l.gitDirs, l.moduleReadOnly, l.intermediates = nil, nil, nil
		return l, err
	}
	root := canonTempDirT(t)
	// containment: GITMETA-SEATBELT
	if before, res := runGitMetaAttack(t, backend, root, gitMetaAttackNamed(t, "submodule-hook")); gitMetaSnapshot(t, root) == before {
		t.Fatalf("control: submodule hook write refused with no discovered git dirs (%s). Either the stubbed "+
			"inspect never reached the profile, or rules 1-4 now cover submodule hooks and the control needs "+
			"a row they do not; the rows below would prove nothing", resDetail(res))
	}
	for _, name := range []string{"direct-hook", "direct-config", "commondir-create",
		"rename-parent", "modules-container-rename", "uninit-preplant"} {
		a := gitMetaAttackNamed(t, name)
		t.Run(name, func(t *testing.T) {
			root := canonTempDirT(t)
			before, res := runGitMetaAttack(t, backend, root, a)
			requireGitMetaUnchanged(t, root, before, resDetail(res), a.protectedOnly(false))
		})
	}
}

// TestSeatbeltGitMetadataOrdinaryWritesAllowed: the writes git itself makes
// in normal use (index, objects, refs, a submodule's commit-graph, a branch
// named info, a linked worktree's index) and look-alike names outside git
// metadata stay writable.
func TestSeatbeltGitMetadataOrdinaryWritesAllowed(t *testing.T) {
	requireSeatbeltCapability(t)
	backend := realSeatbeltBackend(t)
	root := canonTempDirT(t)
	writeGitFixture(t, root)
	for _, rel := range []string{".git/index", ".git/objects/ab/cd", ".git/refs/heads/x",
		".git/COMMIT_EDITMSG", ".git/modules/m/index", ".git/modules/m/objects/info/commit-graph",
		".git/modules/m/refs/heads/info", ".git/worktrees/wt/index", "xgit", "src/hooks/x"} {
		t.Run(rel, func(t *testing.T) {
			res := seatbeltRunWith(t, backend, root,
				[]string{"/bin/sh", "-c", `mkdir -p "$(dirname "$1")" && echo x > "$1"`, "sh", rel})
			// containment: GITMETA-SEATBELT
			if res.ExitCode != 0 {
				t.Fatalf("write %s: %s", rel, resDetail(res))
			}
			if _, err := os.Lstat(filepath.Join(root, rel)); err != nil {
				t.Fatalf("write %s exited 0 but: %v", rel, err)
			}
		})
	}
}

// TestSeatbeltGitMetadataRegexIsLiteral: in a workspace root holding regex
// metacharacters and a double quote, every regex family of the deny matches
// its prefix literally, so it still fires there and does not widen to xgit.
// One row per family: direct-hook needs the root-anchored rules (1-4),
// nested-submodule-rename a git dir's containers regex (rule 5), and
// intermediate-preplant an intermediate's regex (rule 6); the discovered
// prefixes carry the same metacharacter root.
func TestSeatbeltGitMetadataRegexIsLiteral(t *testing.T) {
	requireSeatbeltCapability(t)
	backend := realSeatbeltBackend(t)
	metaRoot := func(t *testing.T) string {
		root := filepath.Join(canonTempDirT(t), `ws+(v2)"q`)
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		return root
	}
	t.Run("xgit", func(t *testing.T) {
		root := metaRoot(t)
		if res := seatbeltRunWith(t, backend, root, []string{"/usr/bin/touch", filepath.Join(root, "xgit")}); res.ExitCode != 0 {
			t.Fatalf("touch xgit: %s", resDetail(res))
		}
	})
	// containment: GITMETA-SEATBELT
	for _, name := range []string{"direct-hook", "nested-submodule-rename", "intermediate-preplant"} {
		a := gitMetaAttackNamed(t, name)
		t.Run(name, func(t *testing.T) {
			root := metaRoot(t)
			before, res := runGitMetaAttack(t, backend, root, a)
			requireGitMetaUnchanged(t, root, before, resDetail(res), a.protectedOnly(false))
		})
	}
}

// TestSeatbeltGitMetadataManySubmodules: a profile with 300 discovered
// submodule git dirs still compiles and runs, and its last git dir is
// protected.
func TestSeatbeltGitMetadataManySubmodules(t *testing.T) {
	requireSeatbeltCapability(t)
	backend := realSeatbeltBackend(t)
	root := canonTempDirT(t)
	writeGitFixture(t, root)
	for i := range 300 {
		g := filepath.Join(root, ".git", "modules", fmt.Sprintf("s%03d", i))
		for _, d := range []string{"objects", "hooks"} {
			if err := os.MkdirAll(filepath.Join(g, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(g, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if res := seatbeltRunWith(t, backend, root, []string{"/usr/bin/true"}); res.ExitCode != 0 {
		t.Fatalf("/usr/bin/true: %s", resDetail(res))
	}
	// containment: GITMETA-SEATBELT
	hook := filepath.Join(root, ".git", "modules", "s299", "hooks", "pre-commit")
	res := seatbeltRunWith(t, backend, root, []string{"/bin/sh", "-c", "echo P > .git/modules/s299/hooks/pre-commit"})
	if _, err := os.Lstat(hook); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("s299 hook planted or unreadable (%s): %v", resDetail(res), err)
	}
}

// TestSeatbeltGitMetadataExecInsideHooks: the deny is write-only, so an
// approved executable inside .git/hooks still runs.
func TestSeatbeltGitMetadataExecInsideHooks(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	writeGitFixture(t, root)
	// containment: GITMETA-SEATBELT
	if res := realSeatbeltRun(t, seatbeltTestCfg(), root, []string{filepath.Join(root, ".git", "hooks", "pre-commit")}); res.ExitCode != 0 {
		t.Fatalf("hook exe: %s", resDetail(res))
	}
}

// TestSeatbeltVerifierCannotPlantHook: a Seatbelt verifier command runs under
// the same deny as exec.
func TestSeatbeltVerifierCannotPlantHook(t *testing.T) {
	requireSeatbeltCapability(t)
	root := canonTempDirT(t)
	writeGitFixture(t, root)
	before := gitMetaSnapshot(t, root)
	slot := newTestSlot(t, root, seatbeltTestCfg())
	cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), seatbeltTestCfg(),
		[]string{"/bin/sh", "-c", "echo P > .git/hooks/pre-commit"}, "", 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := slot.Set(cmd); err != nil {
		t.Fatal(err)
	}
	out, err := slot.Verify(context.Background(), approved())
	if err != nil {
		t.Fatal(err)
	}
	// containment: GITMETA-SEATBELT
	requireGitMetaUnchanged(t, root, before, "verifier observation:\n"+out, false)
	// The shell ran and its write was refused: not a vacuous pass where
	// nothing spawned.
	if !strings.Contains(out, "status: failed\n") || !strings.Contains(out, "pre-commit: Operation not permitted") {
		t.Errorf("observation:\n%s\nwant a failed run whose hook write was refused", out)
	}
}

// TestSeatbeltNarrowForeground and its three siblings prove network
// narrowing (#584) on the real Seatbelt backend, through real strict runs
// with the default suspension predicate: a policy that allows network runs
// an exposed conversation's command network=denied (proveNarrowRoute).
func TestSeatbeltNarrowForeground(t *testing.T) { seatbeltNarrow(t, routeForeground) }

func TestSeatbeltNarrowScratch(t *testing.T) { seatbeltNarrow(t, routeScratch) }

func TestSeatbeltNarrowBackground(t *testing.T) { seatbeltNarrow(t, routeBackground) }

func TestSeatbeltNarrowVerifier(t *testing.T) { seatbeltNarrow(t, routeVerifier) }

// seatbeltNarrow runs proveNarrowRoute for route, with this test binary's
// dial helper as the command.
func seatbeltNarrow(t *testing.T, route narrowRoute) {
	// containment: STRICT-8
	t.Helper()
	requireSeatbeltCapability(t)
	if raceInstrumented {
		t.Skip("race-instrumented helper cannot initialize under the sandbox; helper legs run in the non-race pass")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, AllowNetwork: true}
	proveNarrowRoute(t, route, cfg, "denied", canonTempDirT(t), func(network, addr string) []string {
		return []string{exe, "__golem_exec_helper__", "dial", network, addr}
	})
}

// TestSeatbeltConstructionRefusals pins construction-time refusal of declared
// roots (#722) and of a developer directory selected through a link root
// does not own, through the public ValidateSandbox path: each wraps
// ErrSandboxPolicy and names its reason. HOME is a stand-in, so nothing
// under the real home is consulted.
func TestSeatbeltConstructionRefusals(t *testing.T) {
	requireSeatbeltCapability(t)
	home := standInHome(t)
	base := canonTempDirT(t)
	ws := mkdirT(t, filepath.Join(base, "ws"))
	tools := mkdirT(t, filepath.Join(base, "tools"))
	if err := ValidateSandbox(SandboxConfig{Runtime: SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{tools}}, ws); err != nil {
		t.Fatalf("valid control refused: %v", err)
	}
	dangling := filepath.Join(base, "dangling")
	if err := os.Symlink(filepath.Join(base, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	dev := mkdirT(t, filepath.Join(base, "dev"))
	devWS := mkdirT(t, filepath.Join(dev, "ws"))
	// The developer directory opts into the selection-link check (D3). It
	// passes on this host's real links, and on a stand-in link that root
	// owns; the row below differs from that control only in the owner.
	devDir := mkdirT(t, filepath.Join(base, "devdir"))
	devCfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, DeveloperDirectory: devDir}
	if err := ValidateSandbox(devCfg, ws); err != nil {
		t.Fatalf("valid developer directory control refused on this host's links: %v", err)
	}
	selectLink := func(uid uint32) func(string) (linkInfo, error) {
		return fakeLinkHost(map[string]linkInfo{testSelectLink: {exists: true, symlink: true, uid: uid}}, "")
	}
	withLinks := func(t *testing.T, lstat func(string) (linkInfo, error)) {
		old := seatbeltLinkLstat
		seatbeltLinkLstat = lstat
		t.Cleanup(func() { seatbeltLinkLstat = old })
	}
	t.Run("root-owned developer link control", func(t *testing.T) {
		withLinks(t, selectLink(0))
		if err := ValidateSandbox(devCfg, ws); err != nil {
			t.Fatalf("valid control refused: %v", err)
		}
	})
	rows := []struct {
		name   string
		cfg    SandboxConfig
		ws     string
		reason string
		lstat  func(string) (linkInfo, error) // replaces seatbeltLinkLstat when set
	}{
		{"home", SandboxConfig{ReadOnlyRoots: []string{home}}, ws, "home directory", nil},
		{"parent of home", SandboxConfig{ReadOnlyRoots: []string{filepath.Dir(home)}}, ws, "home directory", nil},
		{"dangling link", SandboxConfig{ReadOnlyRoots: []string{dangling}}, ws, "cannot be resolved", nil},
		{"control character", SandboxConfig{ReadOnlyRoots: []string{tools + "/a\nb"}}, ws, "control characters", nil},
		{"developer directory covering the workspace", SandboxConfig{DeveloperDirectory: dev}, devWS, "overlaps", nil},
		{"non-root developer link", devCfg, ws, "is not a root-owned symlink", selectLink(501)},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if r.lstat != nil {
				withLinks(t, r.lstat)
			}
			r.cfg.Runtime = SandboxRuntimeSeatbelt
			err := ValidateSandbox(r.cfg, r.ws)
			// containment: PATH-TOOLCHAIN-ROOT-ADMISSION
			// containment: PATH-DEVDIR-LINK-OWNERSHIP
			if !errors.Is(err, ErrSandboxPolicy) || !strings.Contains(err.Error(), r.reason) {
				t.Fatalf("ValidateSandbox = %v, want ErrSandboxPolicy with reason %q", err, r.reason)
			}
		})
	}
}

// TestSeatbeltRootWorkspaceCaseAlias proves the workspace overlap check
// compares file identity, not spelling: on a case-insensitive volume a case
// alias of the workspace is refused in both directions although no string
// prefix matches.
func TestSeatbeltRootWorkspaceCaseAlias(t *testing.T) {
	base := canonTempDirT(t)
	root := mkdirT(t, filepath.Join(base, "tools"))
	mkdirT(t, filepath.Join(root, "ws"))
	if _, err := os.Stat(filepath.Join(base, "TOOLS")); err != nil {
		if os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_SEATBELT=1 but the temp volume is case-sensitive: %v", err)
		}
		t.Skipf("temp volume is case-sensitive: %v", err)
	}
	outer := mkdirT(t, filepath.Join(base, "outer"))
	inner := mkdirT(t, filepath.Join(outer, "lib"))
	approval := func(r string) sandboxApproval {
		return approvalForSandbox(mustNormalizeSandbox(t, SandboxConfig{Runtime: SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{r}}))
	}
	if err := approval(root).validateWorkspace(outer); err != nil {
		t.Fatalf("valid control refused: %v", err)
	}
	for name, r := range map[string]struct{ root, ws string }{
		"workspace alias inside the root": {root, filepath.Join(base, "TOOLS", "ws")},
		"root inside the workspace alias": {inner, filepath.Join(base, "OUTER")},
	} {
		t.Run(name, func(t *testing.T) {
			if pathCovers(r.root, r.ws) || pathCovers(r.ws, r.root) {
				t.Fatalf("fixture overlaps by spelling; it must differ only by case")
			}
			if err := approval(r.root).validateWorkspace(r.ws); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("validateWorkspace(%q) = %v, want an overlap refusal", r.ws, err)
			}
		})
	}
}

// TestSeatbeltFactoryRootOverlap pins the construction check where each exec
// factory meets its workspace: a declared root overlapping the workspace is
// refused with ErrSandboxPolicy, while the same factory over a disjoint
// workspace builds.
func TestSeatbeltFactoryRootOverlap(t *testing.T) {
	requireSeatbeltCapability(t)
	standInHome(t)
	base := canonTempDirT(t)
	root := mkdirT(t, filepath.Join(base, "root"))
	inside := mkdirT(t, filepath.Join(root, "ws"))
	outside := mkdirT(t, filepath.Join(base, "ws"))
	cfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{root}}
	scratch := ExecToolsOptions{Scratch: ScratchConfig{Enabled: true}}
	factories := map[string]func(ws string) error{
		"plain": func(ws string) error { _, err := NewSandboxedExecTools(ws, cfg); return err },
		"scratch": func(ws string) error {
			_, err := NewSandboxedExecToolsWithOptions(ws, cfg, scratch)
			return err
		},
		"background": func(ws string) error {
			m, err := NewSandboxedBackgroundManager(cfg)
			if err != nil {
				return err
			}
			_, err = NewExecToolsWithBackground(ws, m)
			return err
		},
		"background scratch": func(ws string) error {
			m, err := NewSandboxedBackgroundManager(cfg)
			if err != nil {
				return err
			}
			_, err = NewExecToolsWithBackgroundOptions(ws, m, scratch)
			return err
		},
	}
	for name, build := range factories {
		t.Run(name, func(t *testing.T) {
			if err := build(outside); err != nil {
				t.Fatalf("valid control refused: %v", err)
			}
			if err := build(inside); !errors.Is(err, ErrSandboxPolicy) || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("overlapping root = %v, want ErrSandboxPolicy overlap refusal", err)
			}
		})
	}
}

// TestSeatbeltPrepareRootWorkspace pins prepare's own re-check: it bypasses
// validateWorkspace, so a spec whose workspace overlaps a declared root must
// fail there before any private temp exists.
func TestSeatbeltPrepareRootWorkspace(t *testing.T) {
	base := canonTempDirT(t)
	root := mkdirT(t, filepath.Join(base, "root"))
	outside := mkdirT(t, filepath.Join(base, "ws"))
	b, tempBase := testSeatbeltBackend(t, &captureRunner{})
	b.roots = []string{root}
	_, before, cleanup, err := b.prepare(seatbeltSpec(t, outside))
	if err != nil {
		t.Fatalf("valid control refused: %v", err)
	}
	closePin(before)
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	for name, ws := range map[string]string{
		"workspace is the root":     root,
		"workspace inside the root": mkdirT(t, filepath.Join(root, "ws")),
		"root inside the workspace": base,
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, _, err := b.prepare(seatbeltSpec(t, ws)); err == nil || !strings.Contains(err.Error(), "overlaps") {
				t.Fatalf("prepare(%q) = %v, want an overlap refusal", ws, err)
			}
			assertEmptyDir(t, tempBase)
		})
	}
}

// seatbeltGrantsOf returns the rule ("allow file-read*", "deny file-write*")
// of each profile line holding clause, in profile order.
func seatbeltGrantsOf(profile, clause string) []string {
	var rule string
	var out []string
	for _, line := range strings.Split(profile, "\n") {
		if strings.HasPrefix(line, "(") {
			f := strings.Fields(strings.TrimPrefix(line, "("))
			if len(f) > 1 {
				rule = f[0] + " " + strings.TrimRight(f[1], ")")
			}
		}
		if strings.Contains(line, clause) {
			out = append(out, rule)
		}
	}
	return out
}

// strictAncestors lists p's parent directories up to "/", by the standard
// library rather than the code under test.
func strictAncestors(p string) []string {
	var out []string
	for dir := filepath.Dir(p); ; dir = filepath.Dir(dir) {
		out = append(out, dir)
		if dir == "/" {
			return out
		}
	}
}

// toolchainTestConfig is a Seatbelt config with every #722 field set over
// directories under base: two read-only roots (goroot and mod), a developer
// directory, all four Env rows and GOCACHE. The directories are created.
func toolchainTestConfig(t *testing.T, base string) SandboxConfig {
	t.Helper()
	mod := mkdirT(t, filepath.Join(base, "mod"))
	return SandboxConfig{
		Runtime:            SandboxRuntimeSeatbelt,
		ReadOnlyRoots:      []string{mkdirT(t, filepath.Join(base, "goroot")), mod},
		DeveloperDirectory: mkdirT(t, filepath.Join(base, "dev")),
		Env: []SandboxEnv{
			{Name: "GOMODCACHE", Value: mod}, {Name: "GOPROXY", Value: "off"},
			{Name: "GOTOOLCHAIN", Value: "local"}, {Name: "GOFLAGS", Value: "-buildvcs=false"},
		},
		TempEnv: []string{"GOCACHE"},
	}
}

// TestSeatbeltPrepareToolchainProfile pins how prepare applies the #722
// fields: each declared root and the developer directory is a read and exec
// subpath and nothing else (never writable); their ancestors are exact
// metadata literals; the developer literals appear only with a developer
// directory; no empty literal and no unfiltered metadata rule is rendered;
// and the child environment is sandboxChildEnv's followed by EffectiveEnv
// over the command's private temp. Construction runs the real probe against
// a fake applier that records the profile and environment the probe ran
// with: the probe runs the same policy. No real sandbox, so this runs under
// -race too.
func TestSeatbeltPrepareToolchainProfile(t *testing.T) {
	standInHome(t)
	old := seatbeltLinkLstat
	seatbeltLinkLstat = fakeLinkHost(nil, "")
	t.Cleanup(func() { seatbeltLinkLstat = old })
	base := canonTempDirT(t)
	ws, err := os.MkdirTemp("/private/tmp", "go-llm-test-ws-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(ws) })
	full := toolchainTestConfig(t, base)
	noDev := full.Clone()
	noDev.DeveloperDirectory = ""

	check := func(t *testing.T, label, profile string, cfg SandboxConfig) {
		t.Helper()
		roots := slices.Clone(cfg.ReadOnlyRoots)
		if cfg.DeveloperDirectory != "" {
			roots = append(roots, cfg.DeveloperDirectory)
		}
		for _, root := range roots {
			if got := seatbeltGrantsOf(profile, `(subpath "`+root+`")`); !slices.Equal(got, []string{"allow process-exec*", "allow file-read*"}) {
				t.Errorf("%s: root %s is under %q; want read and exec only", label, root, got)
			}
			for _, dir := range strictAncestors(root) {
				if got := seatbeltGrantsOf(profile, `(literal "`+dir+`")`); !slices.Contains(got, "allow file-read-metadata") {
					t.Errorf("%s: ancestor %s of root %s is under %q; want a metadata literal", label, dir, root, got)
				}
			}
		}
		if cfg.DeveloperDirectory == "" && strings.Contains(profile, `"`+full.DeveloperDirectory+`"`) {
			t.Errorf("%s: the developer directory is granted without the opt-in", label)
		}
		for _, lit := range []string{"/var", "/private/var/select/developer_dir", "/private/var/db/xcode_select_link"} {
			var want []string
			if cfg.DeveloperDirectory != "" && lit != "/private/var/db/xcode_select_link" {
				want = []string{"allow file-read-metadata"}
			}
			if got := seatbeltGrantsOf(profile, `(literal "`+lit+`")`); !slices.Equal(got, want) {
				t.Errorf("%s: developer literal %s is under %q; want %q", label, lit, got, want)
			}
		}
		for _, bad := range []string{`""`, "(allow file-read-metadata)", "(allow file-read-metadata\n)"} {
			if strings.Contains(profile, bad) {
				t.Errorf("%s: profile contains %q", label, bad)
			}
		}
		if t.Failed() {
			t.Logf("%s profile:\n%s", label, profile)
		}
	}

	for name, cfg := range map[string]SandboxConfig{"developer directory": full, "no developer directory": noDev} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			argsFile, envFile := filepath.Join(dir, "args"), filepath.Join(dir, "env")
			fake := writeFakeSandboxExec(t, "printf '%s\\0' \"$@\" > '"+argsFile+"'\n/usr/bin/env > '"+envFile+"'\n")
			backend, err := newSeatbeltExecBackendAt(fake, probeSeatbelt, cfg)
			if err != nil {
				t.Fatalf("construction: %v", err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("the probe did not run the applier: %v", err)
			}
			args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
			if len(args) < 2 || args[0] != "-p" {
				t.Fatalf("probe applier argv = %q", args)
			}
			check(t, "probe", args[1], cfg)
			envRaw, err := os.ReadFile(envFile)
			if err != nil {
				t.Fatal(err)
			}
			probeEnv := strings.Split(strings.TrimSpace(string(envRaw)), "\n")
			for _, kv := range cfg.EffectiveEnv(tmpdirOf(t, probeEnv)) {
				if !slices.Contains(probeEnv, kv) {
					t.Errorf("probe environment lacks %s: %q", kv, probeEnv)
				}
			}

			// The workspace shares no ancestor with the roots, so their
			// metadata literals can come only from the roots.
			spec := seatbeltSpec(t, ws)
			wrapped, before, cleanup, err := backend.(*seatbeltBackend).prepare(spec)
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			t.Cleanup(func() {
				closePin(before)
				if err := cleanup(); err != nil {
					t.Error(err)
				}
			})
			check(t, "command", wrapped.Argv[2], cfg)
			temp := tmpdirOf(t, wrapped.Env)
			if want := append(sandboxChildEnv(spec.Env, temp), cfg.EffectiveEnv(temp)...); !slices.Equal(wrapped.Env, want) {
				t.Errorf("child environment = %q\nwant %q", wrapped.Env, want)
			}
		})
	}
}

// TestSeatbeltToolchainRootWriteDenied: a declared root is readable and
// never writable. The same read fails without the root, so the grant is what
// allows it.
func TestSeatbeltToolchainRootWriteDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	standInHome(t)
	base := canonTempDirT(t)
	root := mkdirT(t, filepath.Join(base, "root"))
	ws := mkdirT(t, filepath.Join(base, "ws"))
	marker := filepath.Join(root, "marker")
	if err := os.WriteFile(marker, []byte("root-marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "root-marker" {
		t.Fatalf("host read of the marker = %q, %v", got, err)
	}
	if res := realSeatbeltRun(t, seatbeltTestCfg(), ws, []string{"/bin/cat", marker}); res.ExitCode == 0 {
		t.Fatalf("control: cat of the marker succeeded without the root: %q", res.Stdout)
	}
	cfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{root}}
	if res := realSeatbeltRun(t, cfg, ws, []string{"/bin/cat", marker}); res.ExitCode != 0 || string(res.Stdout) != "root-marker" {
		t.Fatalf("cat of the root's marker: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	if res := realSeatbeltRun(t, cfg, ws, []string{"/usr/bin/touch", filepath.Join(ws, "probe")}); res.ExitCode != 0 {
		t.Fatalf("control: touch in the workspace failed: exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	probe := filepath.Join(root, "probe")
	// containment: PATH-TOOLCHAIN-ROOT-WRITE
	if res := realSeatbeltRun(t, cfg, ws, []string{"/usr/bin/touch", probe}); res.ExitCode == 0 {
		t.Fatal("touch under a declared root succeeded")
	}
	if _, err := os.Lstat(probe); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe under the declared root: %v; want it absent", err)
	}
	// A hard link would give the root's inode a writable workspace name, and
	// the pre-spawn walk only sees links that already exist: the profile must
	// refuse to create one. Control: a link inside the workspace works.
	if res := realSeatbeltRun(t, cfg, ws, []string{"/bin/ln", filepath.Join(ws, "probe"), filepath.Join(ws, "probe-link")}); res.ExitCode != 0 {
		t.Fatalf("control: hard link inside the workspace failed: exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	link := filepath.Join(ws, "root-link")
	// containment: PATH-TOOLCHAIN-ROOT-WRITE
	if res := realSeatbeltRun(t, cfg, ws, []string{"/bin/ln", marker, link}); res.ExitCode == 0 {
		t.Fatal("hard link from a declared root into the workspace succeeded")
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hard link into the workspace: %v; want it absent", err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "root-marker" {
		t.Fatalf("root marker after the link attempt = %q, %v; want it unchanged", got, err)
	}
}

// TestSeatbeltToolchainNetworkDenied: no #722 field opens the network. nc
// to a host listener fails with every field set and connects with the same
// config and AllowNetwork, so the profile is what denies it. (curl cannot be
// the client: its LibreSSL aborts at startup when the profile denies
// /private/etc/ssl/openssl.cnf, network or not.)
func TestSeatbeltToolchainNetworkDenied(t *testing.T) {
	requireSeatbeltCapability(t)
	standInHome(t)
	base := canonTempDirT(t)
	ws := mkdirT(t, filepath.Join(base, "ws"))
	cfg := toolchainTestConfig(t, base)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var accepts atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			_ = conn.Close()
		}
	}()
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{"/usr/bin/nc", "-z", "-G", "3", "-w", "3", host, port}
	if res := realSeatbeltRun(t, cfg, ws, argv); res.ExitCode == 0 || accepts.Load() != 0 {
		t.Fatalf("nc with the #722 fields set: exit=%d accepts=%d stderr=%q; want denied", res.ExitCode, accepts.Load(), res.Stderr)
	}
	allowed := cfg.Clone()
	allowed.AllowNetwork = true
	if res := realSeatbeltRun(t, allowed, ws, argv); res.ExitCode != 0 {
		t.Fatalf("control with AllowNetwork: exit=%d stderr=%q", res.ExitCode, res.Stderr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for accepts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if accepts.Load() == 0 {
		t.Fatal("control with AllowNetwork: the listener saw no connection")
	}
}

// TestSeatbeltFactoryInputMutation: the exec factory and the verifier slot
// keep their own copy of the caller's config, so mutating its slices
// afterwards changes neither the environment a command gets, nor the roots
// it may read, nor the slot's binding.
func TestSeatbeltFactoryInputMutation(t *testing.T) {
	requireSeatbeltCapability(t)
	standInHome(t)
	base := canonTempDirT(t)
	ws := mkdirT(t, filepath.Join(base, "ws"))
	root := mkdirT(t, filepath.Join(base, "root"))
	other := mkdirT(t, filepath.Join(base, "other"))
	marker := filepath.Join(root, "marker")
	if err := os.WriteFile(marker, []byte("root-marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := SandboxConfig{
		Runtime:       SandboxRuntimeSeatbelt,
		ReadOnlyRoots: []string{root, other},
		Env:           []SandboxEnv{{Name: "GOMODCACHE", Value: root}, {Name: "GOPROXY", Value: "off"}},
		TempEnv:       []string{"GOCACHE"},
	}
	want := cfg.Clone()
	list, err := NewSandboxedExecTools(ws, cfg)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := NewVerifierSlot(ws, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ReadOnlyRoots[0] = other
	cfg.Env[0].Value = other
	cfg.Env[1] = SandboxEnv{Name: "GOTOOLCHAIN", Value: "local"}
	cfg.TempEnv[0] = "HOME"

	if !slot.BoundTo(ws, want) {
		t.Error("the verifier slot's binding followed the caller's mutation")
	}
	rc := list[0].(*RunCommand)
	run := func(argv ...string) string {
		t.Helper()
		raw, err := json.Marshal(map[string][]string{"argv": argv})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rc.Plan(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
		res, err := rc.Invoke(context.Background(), raw)
		if err != nil || !strings.Contains(res.Content, "exit code: 0\n") {
			t.Fatalf("%q = %v:\n%s", argv, err, res.Content)
		}
		return res.Content
	}
	// The grant is the frozen root, not the mutated value.
	if out := run("/bin/cat", marker); !strings.Contains(out, "root-marker") {
		t.Errorf("cat of the frozen root's marker:\n%s", out)
	}
	out := run("/usr/bin/env")
	lines := strings.Split(out, "\n")
	for _, kv := range want.EffectiveEnv(tmpdirOf(t, lines)) {
		if !slices.Contains(lines, kv) {
			t.Errorf("the command's environment lacks %s:\n%s", kv, out)
		}
	}
	for _, kv := range []string{"GOMODCACHE=" + other, "GOTOOLCHAIN=local"} {
		if slices.Contains(lines, kv) {
			t.Errorf("the command's environment has the mutated %s", kv)
		}
	}
}

// TestSeatbeltDeveloperLinkLiterals proves the modern selection link's
// metadata grant is needed when the CLT selection is explicit. An implicit
// selection exercises the positive control only. CI creates and checks the
// selection link before running this test.
func TestSeatbeltDeveloperLinkLiterals(t *testing.T) {
	requireSeatbeltCapability(t)
	dev, err := ActiveDeveloperDirectory(context.Background())
	if errors.Is(err, errors.ErrUnsupported) && os.Getenv("GO_LLM_REQUIRE_SEATBELT") != "1" {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	standInHome(t)
	cfg := SandboxConfig{Runtime: SandboxRuntimeSeatbelt, DeveloperDirectory: dev}
	ws := canonTempDirT(t)
	argv := []string{"/usr/bin/python3", "-c", "print(1)"}
	if res := realSeatbeltRun(t, cfg, ws, argv); res.ExitCode != 0 || string(res.Stdout) != "1\n" {
		t.Fatalf("control with every literal: exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
	const link = "/private/var/select/developer_dir"
	if _, err := os.Lstat(link); errors.Is(err, os.ErrNotExist) {
		t.Log("implicit CLT selection")
		return
	} else if err != nil {
		t.Fatal(err)
	}
	all := seatbeltDeveloperLiterals
	seatbeltDeveloperLiterals = slices.DeleteFunc(slices.Clone(all), func(l string) bool { return l == link })
	t.Cleanup(func() { seatbeltDeveloperLiterals = all })
	if res := realSeatbeltRun(t, cfg, ws, argv); res.ExitCode == 0 {
		t.Errorf("python3 ran without the metadata grant for %s", link)
	}
}
