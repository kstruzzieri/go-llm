package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func createExecutableFile(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func planRunCommand(t *testing.T, rc *RunCommand, argv []string, dir string, timeoutSec *int) (string, string, string) {
	t.Helper()
	payload := map[string]any{"argv": argv}
	if dir != "" {
		payload["dir"] = dir
	}
	if timeoutSec != nil {
		payload["timeout_seconds"] = *timeoutSec
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := rc.Plan(context.Background(), raw)
	if err != nil {
		t.Fatalf("Plan(%v): %v", argv, err)
	}
	if plan.PrefixGrant == nil {
		return plan.ApprovalKey, "", ""
	}
	return plan.ApprovalKey, plan.PrefixGrant.Key, plan.PrefixGrant.Label
}

func TestRunCommandPrefixGrant_GoTestAllowlistAndRejectionMatrix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable permission bits test is POSIX-specific")
	}
	wsRoot := t.TempDir()
	// The aliased spellings name the same directory on a case-insensitive
	// filesystem and a second one elsewhere, so the grammar sees an existing
	// directory on both.
	for _, d := range []string{"pkg", "pkg/sub", "submod", "submod/inner", ".git", ".ssh", ".GIT", ".SSH", ".\u017f\u017fh"} {
		if err := os.MkdirAll(filepath.Join(wsRoot, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Create a symlink inside the workspace pointing outside.
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(wsRoot, "escape_link")); err != nil {
		t.Fatal(err)
	}
	// Create an external toolchain dir containing a fake external `go` binary and a fake `sh` binary.
	extBin := t.TempDir()
	extGo := createExecutableFile(t, extBin, "go")
	extSh := createExecutableFile(t, extBin, "sh")
	extLinkToSh := filepath.Join(extBin, "go-link-dir", "go")
	if err := os.MkdirAll(filepath.Dir(extLinkToSh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extSh, extLinkToSh); err != nil {
		t.Fatal(err)
	}
	// Create a workspace-local `go` executable and an external symlink pointing into the workspace.
	wsLocalGo := createExecutableFile(t, wsRoot, "go")
	wsSubGo := createExecutableFile(t, filepath.Join(wsRoot, "bin"), "go")
	extLinkIntoWS := filepath.Join(t.TempDir(), "go")
	if err := os.Symlink(wsLocalGo, extLinkIntoWS); err != nil {
		t.Fatal(err)
	}
	// Workspace-local symlink pointing out to external `go`.
	wsLinkToExtGo := filepath.Join(wsRoot, "tools", "go")
	if err := os.MkdirAll(filepath.Dir(wsLinkToExtGo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extGo, wsLinkToExtGo); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", extBin)

	ws, err := NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	rc := NewRunCommand(ws, &fakeRunner{})

	allowedCases := []struct {
		name      string
		argv      []string
		dir       string
		wantLabel string
	}{
		{"bare go test", []string{"go", "test"}, "", "go test"},
		{"dot", []string{"go", "test", "."}, "", "go test"},
		{"recursive dot", []string{"go", "test", "./..."}, "", "go test"},
		{"subpackage", []string{"go", "test", "./pkg"}, "", "go test"},
		{"subpackage recursive", []string{"go", "test", "./pkg/..."}, "", "go test"},
		{"nested subpackage", []string{"go", "test", "./pkg/sub"}, "", "go test"},
		{"multiple local packages", []string{"go", "test", "./pkg", "./submod/..."}, "", "go test"},
		{"common safe flags", []string{"go", "test", "-v", "-race", "-short", "-json", "-failfast", "-fullpath", "-cover", "./..."}, "", "go test"},
		{"bool flag explicit true/false", []string{"go", "test", "-v=true", "-race=false", "./..."}, "", "go test"},
		{"count and run separate", []string{"go", "test", "-count", "1", "-run", "^TestFoo/sub-case$", "./pkg"}, "", "go test"},
		{"count and run equals", []string{"go", "test", "-count=1", "-run=TestA|TestB", "-skip=TestSlow", "./pkg/..."}, "", "go test"},
		{"timeout parallel p cpu", []string{"go", "test", "-timeout=30s", "-parallel", "4", "-p=2", "-cpu=1,2,4", "./..."}, "", "go test"},
		{"covermode and shuffle", []string{"go", "test", "-covermode=atomic", "-shuffle=on", "./..."}, "", "go test"},
		{"list flag", []string{"go", "test", "-list=Test.*", "./pkg"}, "", "go test"},
		{"flags after package", []string{"go", "test", "./pkg", "-v", "-run", "TestBar"}, "", "go test"},
		{"absolute external go binary", []string{extGo, "test", "-v", "./..."}, "", "go test"},
		{"subdir cwd", []string{"go", "test", "./inner/..."}, "submod", "go test (dir: submod)"},
	}

	var baseRootPrefixKey string
	for _, tc := range allowedCases {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			exactKey, prefixKey, label := planRunCommand(t, rc, tc.argv, tc.dir, nil)
			if exactKey == "" {
				t.Fatal("exact ApprovalKey must not be empty")
			}
			if !scratchIdentitySupported {
				// Without OS file identity the exact key is the only one offered.
				if prefixKey != "" {
					t.Fatalf("prefix key = %q without file identity support, want none", prefixKey)
				}
				return
			}
			if !strings.HasPrefix(prefixKey, execPrefixApprovalKeyPrefix) {
				t.Fatalf("prefix key = %q, want prefix %q", prefixKey, execPrefixApprovalKeyPrefix)
			}
			if prefixKey == exactKey {
				t.Fatalf("prefix key must be distinct from exact key: %q", prefixKey)
			}
			if label != tc.wantLabel {
				t.Fatalf("label = %q, want %q", label, tc.wantLabel)
			}
			if tc.dir == "" {
				if baseRootPrefixKey == "" {
					baseRootPrefixKey = prefixKey
				} else if prefixKey != baseRootPrefixKey {
					t.Fatalf("all root-cwd go test variants must share one prefix key: got %q, want %q", prefixKey, baseRootPrefixKey)
				}
			}
		})
	}

	rejectedCases := []struct {
		name string
		argv []string
		dir  string
	}{
		// Non-test subcommands & other tools
		{"go build", []string{"go", "build", "./..."}, ""},
		{"go run", []string{"go", "run", "./pkg"}, ""},
		{"go generate", []string{"go", "generate", "./..."}, ""},
		{"go mod tidy", []string{"go", "mod", "tidy"}, ""},
		{"go alone", []string{"go"}, ""},
		{"shell", []string{"sh", "-c", "go test ./..."}, ""},

		// Workspace-local / non-go executables
		{"relative ./go", []string{"./go", "test", "./..."}, ""},
		{"relative bin/go", []string{"bin/go", "test", "./..."}, ""},
		{"abs workspace go", []string{wsLocalGo, "test", "./..."}, ""},
		{"abs workspace sub go", []string{wsSubGo, "test", "./..."}, ""},
		{"external symlink into workspace", []string{extLinkIntoWS, "test", "./..."}, ""},
		{"workspace symlink to external go", []string{wsLinkToExtGo, "test", "./..."}, ""},
		{"external go symlink to sh", []string{extLinkToSh, "test", "./..."}, ""},

		// Code-execution & build-escape flags
		{"-exec", []string{"go", "test", "-exec", "/bin/sh", "./..."}, ""},
		{"-exec=", []string{"go", "test", "-exec=/bin/sh", "./..."}, ""},
		{"-toolexec", []string{"go", "test", "-toolexec", "/bin/sh", "./..."}, ""},
		{"-toolexec=", []string{"go", "test", "-toolexec=/bin/sh", "./..."}, ""},
		{"-vettool", []string{"go", "test", "-vettool=/bin/sh", "./..."}, ""},
		{"-o", []string{"go", "test", "-o", "out.bin", "./pkg"}, ""},
		{"-c", []string{"go", "test", "-c", "./pkg"}, ""},
		{"-overlay", []string{"go", "test", "-overlay", "ov.json", "./..."}, ""},
		{"-modfile", []string{"go", "test", "-modfile", "alt.mod", "./..."}, ""},
		{"-mod=mod", []string{"go", "test", "-mod=mod", "./..."}, ""},
		{"-mod mod", []string{"go", "test", "-mod", "mod", "./..."}, ""},
		{"-mod=readonly", []string{"go", "test", "-mod=readonly", "./..."}, ""},
		{"-mod=vendor", []string{"go", "test", "-mod=vendor", "./..."}, ""},
		{"-tags integration", []string{"go", "test", "-tags=integration", "./..."}, ""},
		{"-tags agentflow_integration", []string{"go", "test", "-tags", "agentflow_integration", "./..."}, ""},
		{"-bench", []string{"go", "test", "-bench=.", "./..."}, ""},
		{"-benchmem", []string{"go", "test", "-benchmem", "./..."}, ""},
		{"-benchtime", []string{"go", "test", "-benchtime=2s", "./..."}, ""},
		{"-work", []string{"go", "test", "-work", "./..."}, ""},
		{"-C", []string{"go", "test", "-C", outsideDir, "./..."}, ""},
		{"-coverprofile", []string{"go", "test", "-coverprofile=cov.out", "./..."}, ""},
		{"-cpuprofile", []string{"go", "test", "-cpuprofile=cpu.out", "./..."}, ""},
		{"-memprofile", []string{"go", "test", "-memprofile=mem.out", "./..."}, ""},
		{"-outputdir", []string{"go", "test", "-outputdir=/tmp", "./..."}, ""},
		{"-ldflags", []string{"go", "test", "-ldflags=-s", "./..."}, ""},
		{"-gcflags", []string{"go", "test", "-gcflags=all=-N", "./..."}, ""},
		{"-asmflags", []string{"go", "test", "-asmflags=all=-D", "./..."}, ""},
		{"-buildmode", []string{"go", "test", "-buildmode=plugin", "./..."}, ""},
		{"-compiler", []string{"go", "test", "-compiler=gccgo", "./..."}, ""},
		{"-args", []string{"go", "test", "./...", "-args", "-foo"}, ""},
		{"double dash", []string{"go", "test", "--", "./..."}, ""},
		{"double dash flag", []string{"go", "test", "--exec=/bin/sh", "./..."}, ""},
		{"double dash bool", []string{"go", "test", "--v", "./..."}, ""},
		{"unknown flag", []string{"go", "test", "-unknown", "./..."}, ""},
		{"-run smuggled flag", []string{"go", "test", "-run", "-exec", "./..."}, ""},
		{"-run missing value", []string{"go", "test", "-run"}, ""},
		{"-count invalid", []string{"go", "test", "-count=-1", "./..."}, ""},
		{"-tags invalid chars", []string{"go", "test", "-tags=-exec", "./..."}, ""},
		{"-covermode invalid", []string{"go", "test", "-covermode=evil", "./..."}, ""},

		// Out-of-workspace / non-local package patterns
		{"parent dir", []string{"go", "test", ".."}, ""},
		{"parent recursive", []string{"go", "test", "../..."}, ""},
		{"nested parent escape", []string{"go", "test", "./pkg/../../etc"}, ""},
		{"absolute path", []string{"go", "test", outsideDir}, ""},
		{"bare ellipsis", []string{"go", "test", "..."}, ""},
		{"stdlib pattern", []string{"go", "test", "std"}, ""},
		{"all pattern", []string{"go", "test", "all"}, ""},
		{"external module path", []string{"go", "test", "github.com/example/pkg"}, ""},
		{"symlink escape dir", []string{"go", "test", "./escape_link/..."}, ""},
		{"protected .git pattern", []string{"go", "test", "./.git/..."}, ""},
		{"protected .GIT case-folded pattern", []string{"go", "test", "./.GIT/..."}, ""},
		{"protected .Git trailing dot pattern", []string{"go", "test", "./.Git./..."}, ""},
		{"protected .ssh pattern", []string{"go", "test", "./.ssh"}, ""},
		{"protected .SSH case-folded pattern", []string{"go", "test", "./.SSH"}, ""},
		{"protected .git cwd", []string{"go", "test", "."}, ".git"},
		{"protected .GIT case-folded cwd", []string{"go", "test", "."}, ".GIT"},
		{"protected .SSH case-folded cwd", []string{"go", "test", "."}, ".SSH"},
		{"protected .ssh long-s pattern", []string{"go", "test", "./.\u017f\u017fh"}, ""},
		{"protected .ssh long-s cwd", []string{"go", "test", "."}, ".\u017f\u017fh"},
		{"control character in -run", []string{"go", "test", "-run=TestA\nTestB", "./pkg"}, ""},
		{"nonexistent package dir", []string{"go", "test", "./does-not-exist"}, ""},
		{"backslash pattern", []string{"go", "test", `.\\pkg`}, ""},
	}

	for _, tc := range rejectedCases {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"argv": tc.argv, "dir": tc.dir})
			if err != nil {
				t.Fatal(err)
			}
			plan, err := rc.Plan(context.Background(), raw)
			if err != nil {
				t.Fatalf("Plan(%v) failed before the grammar could reject it: %v", tc.argv, err)
			}
			if plan.PrefixGrant != nil {
				t.Fatalf("argv=%v dir=%q unexpectedly produced PrefixGrant=%+v", tc.argv, tc.dir, plan.PrefixGrant)
			}
		})
	}
}

func TestRunCommandPrefixGrant_PATHShadowingWorkspaceBinaryRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX PATH test")
	}
	wsRoot := t.TempDir()
	createExecutableFile(t, wsRoot, "go")
	extBin := t.TempDir()
	createExecutableFile(t, extBin, "go")
	// Workspace root precedes external bin in PATH -> resolves workspace binary -> must refuse PrefixGrant.
	t.Setenv("PATH", wsRoot+string(os.PathListSeparator)+extBin)

	ws, err := NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	rc := NewRunCommand(ws, &fakeRunner{})
	_, prefixKey, _ := planRunCommand(t, rc, []string{"go", "test", "./..."}, "", nil)
	if prefixKey != "" {
		t.Fatalf("PATH-shadowed workspace go binary must not produce PrefixGrant, got %q", prefixKey)
	}
}

func TestRunCommandPrefixGrant_KeyBindingSensitivity(t *testing.T) {
	if !scratchIdentitySupported {
		t.Skip("prefix grants need OS file identity (Linux and macOS)")
	}
	wsRoot1 := t.TempDir()
	wsRoot2 := t.TempDir()
	for _, r := range []string{wsRoot1, wsRoot2} {
		if err := os.MkdirAll(filepath.Join(r, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	extBin1 := t.TempDir()
	createExecutableFile(t, extBin1, "go")
	extBin2 := t.TempDir()
	createExecutableFile(t, extBin2, "go")

	t.Setenv("PATH", extBin1)
	t.Setenv("LANG", "C.UTF-8")

	ws1, err := NewWorkspace(wsRoot1)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := NewWorkspace(wsRoot2)
	if err != nil {
		t.Fatal(err)
	}

	rcBase := NewRunCommand(ws1, &fakeRunner{})
	_, baseKey, _ := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", nil)
	if !strings.HasPrefix(baseKey, execPrefixApprovalKeyPrefix) {
		t.Fatalf("baseKey = %q, want %q prefix", baseKey, execPrefixApprovalKeyPrefix)
	}

	t.Run("distinct cwd changes key", func(t *testing.T) {
		_, k, _ := planRunCommand(t, rcBase, []string{"go", "test", "."}, "sub", nil)
		if k == "" || k == baseKey {
			t.Fatalf("cwd change must change prefix key: got %q vs base %q", k, baseKey)
		}
	})

	t.Run("distinct workspace root changes key", func(t *testing.T) {
		rc2 := NewRunCommand(ws2, &fakeRunner{})
		_, k, _ := planRunCommand(t, rc2, []string{"go", "test", "./..."}, "", nil)
		if k == "" || k == baseKey {
			t.Fatalf("workspace root change must change prefix key: got %q vs base %q", k, baseKey)
		}
	})

	t.Run("distinct env value changes key", func(t *testing.T) {
		t.Setenv("LANG", "en_US.UTF-8")
		_, k, _ := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", nil)
		if k == "" || k == baseKey {
			t.Fatalf("env value change must change prefix key: got %q vs base %q", k, baseKey)
		}
	})

	t.Run("distinct timeout changes key", func(t *testing.T) {
		to := 30
		_, k, label := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", &to)
		if k == "" || k == baseKey {
			t.Fatalf("timeout change must change prefix key: got %q vs base %q", k, baseKey)
		}
		// Two grants that differ only by timeout must read differently.
		if want := "go test (timeout: 30s)"; label != want {
			t.Fatalf("label = %q, want %q", label, want)
		}
		if _, _, label = planRunCommand(t, rcBase, []string{"go", "test", "."}, "sub", &to); label != "go test (timeout: 30s, dir: sub)" {
			t.Fatalf("label with dir = %q", label)
		}
	})

	t.Run("distinct sandbox policy changes key", func(t *testing.T) {
		rcSB := NewRunCommand(ws1, &fakeRunner{})
		rcSB.sandbox = sandboxApproval{keyComponent: "sb:denied:", preview: "runtime=seatbelt network=denied"}
		_, kDenied, _ := planRunCommand(t, rcSB, []string{"go", "test", "./..."}, "", nil)
		rcSBAllow := NewRunCommand(ws1, &fakeRunner{})
		rcSBAllow.sandbox = sandboxApproval{keyComponent: "sb:allowed:", preview: "runtime=seatbelt network=allowed"}
		_, kAllowed, _ := planRunCommand(t, rcSBAllow, []string{"go", "test", "./..."}, "", nil)
		if kDenied == baseKey || kAllowed == baseKey || kDenied == kAllowed {
			t.Fatalf("sandbox/network policy must change prefix key: host=%q denied=%q allowed=%q", baseKey, kDenied, kAllowed)
		}
	})

	t.Run("scratch policy changes key", func(t *testing.T) {
		rt, err := newScratchRuntime(wsRoot1, ScratchConfig{Enabled: true}, nil, SandboxRuntimeHost)
		if err != nil {
			t.Fatal(err)
		}
		rcScr := NewRunCommand(ws1, &fakeRunner{})
		rcScr.scratchRT = rt
		_, kScr, _ := planRunCommand(t, rcScr, []string{"go", "test", "./..."}, "", nil)
		if kScr == "" || kScr == baseKey {
			t.Fatalf("scratch policy must change prefix key: got %q vs base %q", kScr, baseKey)
		}
	})

	t.Run("distinct executable path changes key", func(t *testing.T) {
		t.Setenv("PATH", extBin2)
		_, k, _ := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", nil)
		if k == "" || k == baseKey {
			t.Fatalf("executable path change must change prefix key: got %q vs base %q", k, baseKey)
		}
	})

	t.Run("replaced executable inode at same path changes key", func(t *testing.T) {
		swapDir := t.TempDir()
		goPath := createExecutableFile(t, swapDir, "go")
		t.Setenv("PATH", swapDir)
		_, beforeKey, _ := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", nil)
		// Atomically replace binary with a brand-new inode at the exact same path.
		tmpPath := filepath.Join(swapDir, "go.new")
		if err := os.WriteFile(tmpPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpPath, goPath); err != nil {
			t.Fatal(err)
		}
		_, afterKey, _ := planRunCommand(t, rcBase, []string{"go", "test", "./..."}, "", nil)
		if beforeKey == "" || afterKey == "" || beforeKey == afterKey {
			t.Fatalf("executable inode replacement at same path must change prefix key: before=%q after=%q", beforeKey, afterKey)
		}
	})
}

// A symlinked go can be pointed at a hard link of the same file after approval:
// the path and the inode still match, only the real path tells.
func TestRunCommandPrefixGrant_RetargetedGoSymlinkRefusedAtLaunch(t *testing.T) {
	if !scratchIdentitySupported {
		t.Skip("prefix grants need OS file identity (Linux and macOS)")
	}
	base := t.TempDir()
	wsRoot, bin := filepath.Join(base, "ws"), filepath.Join(base, "bin")
	for _, d := range []string{wsRoot, bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	target := createExecutableFile(t, filepath.Join(base, "toolchain"), "go")
	link := filepath.Join(bin, "go")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	ws, err := NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	rc := NewRunCommand(ws, fr)
	raw := json.RawMessage(`{"argv":["go","test","./..."]}`)
	plan := func() {
		t.Helper()
		p, err := rc.Plan(context.Background(), raw)
		if err != nil || p.PrefixGrant == nil {
			t.Fatalf("Plan: PrefixGrant=%v err=%v", p.PrefixGrant, err)
		}
	}

	plan()
	if res, err := rc.Invoke(context.Background(), raw); err != nil || res.IsError || !fr.called {
		t.Fatalf("unchanged go: res=%+v err=%v called=%v", res, err, fr.called)
	}

	fr.called = false
	plan()
	inside := filepath.Join(wsRoot, "go")
	if err := os.Link(target, inside); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	res, err := rc.Invoke(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if fr.called || !res.IsError || !strings.Contains(res.Content, "executable changed since approval") {
		t.Fatalf("retargeted go: called=%v res=%+v", fr.called, res)
	}
}

func TestNonRunCommandToolsNeverEmitPrefixGrant(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable test")
	}
	wsRoot := t.TempDir()
	extBin := t.TempDir()
	createExecutableFile(t, extBin, "go")
	t.Setenv("PATH", extBin)

	ws, err := NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewBackgroundManager()
	t.Cleanup(func() { mgr.Shutdown() })

	start := NewStartCommand(ws, mgr)
	raw, _ := json.Marshal(map[string]any{"argv": []string{"go", "test", "./..."}})
	startPlan, err := start.Plan(context.Background(), raw)
	if err != nil {
		t.Fatalf("StartCommand.Plan: %v", err)
	}
	if startPlan.PrefixGrant != nil {
		t.Fatalf("start_command must never emit PrefixGrant, got %+v", startPlan.PrefixGrant)
	}
	startRes, err := start.Invoke(context.Background(), raw)
	if err != nil || startRes.IsError {
		t.Fatalf("StartCommand.Invoke: res=%+v err=%v", startRes, err)
	}
	handle := ""
	for _, line := range strings.Split(startRes.Content, "\n") {
		if h, ok := strings.CutPrefix(line, "handle: "); ok {
			handle = strings.TrimSpace(h)
			break
		}
	}
	if handle == "" {
		t.Fatalf("could not parse background handle from %q", startRes.Content)
	}

	stop := NewStopCommand(mgr)
	stopRaw, _ := json.Marshal(map[string]any{"handle": handle})
	stopPlan, err := stop.Plan(context.Background(), stopRaw)
	if err != nil {
		t.Fatalf("StopCommand.Plan: %v", err)
	}
	if stopPlan.PrefixGrant != nil {
		t.Fatalf("stop_command must never emit PrefixGrant, got %+v", stopPlan.PrefixGrant)
	}

	wf := NewWriteFile(ws, nil)
	wfPlan, err := wf.Plan(context.Background(), json.RawMessage(`{"path":"a.txt","content":"hi"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan: %v", err)
	}
	if wfPlan.PrefixGrant != nil {
		t.Fatalf("write_file must never emit PrefixGrant, got %+v", wfPlan.PrefixGrant)
	}

	pf := newPromoteFixture(t)
	promoteRaw, _ := json.Marshal(map[string]any{"id": pf.id, "path": "dir/new.txt"})
	promotePlan, perr := pf.tool.Plan(context.Background(), promoteRaw)
	if perr != nil {
		t.Fatalf("PromoteArtifact.Plan: %v", perr)
	}
	if promotePlan.PrefixGrant != nil {
		t.Fatalf("promote_artifact must never emit PrefixGrant, got %+v", promotePlan.PrefixGrant)
	}
}

type zeroSysFileInfo struct{ os.FileInfo }

func (zeroSysFileInfo) Sys() any { return nil }

func TestBuildExecPrefixGrant_ZeroFileIdentityFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable test")
	}
	wsRoot := t.TempDir()
	extBin := t.TempDir()
	extGo := createExecutableFile(t, extBin, "go")
	ws, err := NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	goInfo, err := os.Stat(extGo)
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Lstat(ws.root)
	if err != nil {
		t.Fatal(err)
	}
	p := execPending{
		path:              extGo,
		identity:          zeroSysFileInfo{goInfo},
		argv:              []string{"go", "test", "./..."},
		dir:               ws.root,
		workspaceRoot:     ws.root,
		workspaceIdentity: rootInfo,
		env:               []string{"PATH=" + extBin},
		timeout:           execDefaultTimeout,
	}
	if cand, realExe := buildExecPrefixGrant(ws, p); cand != nil || realExe != "" {
		t.Fatalf("zero OS file identity must fail closed, got cand=%+v realExe=%q", cand, realExe)
	}
}
