//go:build linux

package golem

// Declared toolchains end to end under Linux Bubblewrap (#883): a scripted
// model asks for run_command, a recording approver approves it and keeps the
// preview, and the real bwrap backend runs a real Go toolchain under the
// session's policy. Each leg also runs without the grant or setting it relies
// on, and fails there. The linux-sandbox job runs TestNativeBackend* with
// GO_LLM_REQUIRE_BWRAP=1.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

// scriptedTimeout is every scripted run_command's timeout_seconds. GOCACHE is
// cold for each command because bwrap gives every invocation a fresh /tmp.
const scriptedTimeout = 300

type scriptedCaller struct {
	argv   []string
	result string
}

func (c *scriptedCaller) Chat(_ context.Context, req provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if n := len(req.Messages); n > 0 && req.Messages[n-1].Role == "tool" {
		c.result = req.Messages[n-1].Content
		return agent.ModelResult{Response: provider.ChatResponse{Content: "done", Done: true}}, nil
	}
	args, err := json.Marshal(map[string]any{"argv": c.argv, "timeout_seconds": scriptedTimeout})
	if err != nil {
		return agent.ModelResult{}, err
	}
	return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
		ID: "run", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: args},
	}}}}, nil
}

type recordingApprover struct{ previews []string }

func (a *recordingApprover) Approve(_ context.Context, _ provider.ToolCall, preview string) (bool, error) {
	a.previews = append(a.previews, preview)
	return true, nil
}

type toolchainSession struct {
	t        *testing.T
	rt       *Runtime
	caller   *scriptedCaller
	approver *recordingApprover
	turns    int
}

func newToolchainSession(t *testing.T, root string, policy agenttools.SandboxConfig, scratch bool) *toolchainSession {
	t.Helper()
	var opts agenttools.ExecToolsOptions
	if scratch {
		opts.Scratch = agenttools.ScratchConfig{Enabled: true}
	}
	tools, err := agenttools.NewSandboxedExecToolsWithOptions(root, policy, opts)
	if err != nil {
		t.Fatalf("NewSandboxedExecToolsWithOptions: %v", err)
	}
	s := &toolchainSession{t: t, caller: &scriptedCaller{}, approver: &recordingApprover{}}
	if s.rt, err = newNative(t, root, policy, s.caller, tools); err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

var exitCodeLine = regexp.MustCompile(`(?m)^exit code: (-?\d+)$`)

func (s *toolchainSession) run(argv ...string) (int, string) {
	s.t.Helper()
	s.turns++
	s.caller.argv, s.caller.result = argv, ""
	turn := Turn{RunID: fmt.Sprintf("run-%d", s.turns), Message: "run the command", Approver: s.approver}
	if _, err := s.rt.Run(context.Background(), turn, func(Event) error { return nil }); err != nil {
		s.t.Fatalf("turn running %q: %v", argv, err)
	}
	m := exitCodeLine.FindStringSubmatch(s.caller.result)
	if m == nil {
		s.t.Fatalf("%q did not run:\n%s", argv, s.caller.result)
	}
	code, err := strconv.Atoi(m[1])
	if err != nil {
		s.t.Fatal(err)
	}
	return code, s.caller.result
}

func (s *toolchainSession) ok(argv ...string) string {
	s.t.Helper()
	code, res := s.run(argv...)
	if code != 0 {
		s.t.Fatalf("%q exited %d:\n%s", argv, code, res)
	}
	return res
}

func (s *toolchainSession) fails(reason string, argv ...string) {
	s.t.Helper()
	code, res := s.run(argv...)
	if code == 0 {
		s.t.Fatalf("%q succeeded without what it relies on:\n%s", argv, res)
	}
	if !strings.Contains(res, reason) {
		s.t.Fatalf("%q failed (exit %d) without the expected reason %q:\n%s", argv, code, reason, res)
	}
}

func (s *toolchainSession) requirePreviews(want ...string) {
	s.t.Helper()
	want = append(want, fmt.Sprintf("  timeout: %ds\n", scriptedTimeout))
	if len(s.approver.previews) == 0 {
		s.t.Fatal("no approval preview was recorded")
	}
	for _, p := range s.approver.previews {
		for _, w := range want {
			if !strings.Contains(p, w) {
				s.t.Errorf("approval preview lacks %s:\n%s", w, p)
			}
		}
	}
}

func hostGo(t *testing.T) (goroot, modcache string) {
	t.Helper()
	out, err := exec.Command("go", "env", "GOROOT", "GOMODCACHE").Output()
	if err != nil {
		t.Fatalf("go env: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		t.Fatalf("go env printed %q", out)
	}
	if goroot, err = agenttools.CanonicalToolchainRoot(lines[0]); err != nil {
		t.Fatal(err)
	}
	return goroot, lines[1]
}

func hostGoRun(t *testing.T, goroot, dir string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command(filepath.Join(goroot, "bin", "go"), args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "GOCACHE=" + t.TempDir(), "GOTOOLCHAIN=local"}, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("host go %q: %v\n%s", args, err, out)
	}
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func repoGoLine(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "go "); ok {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("no go directive in ../go.mod")
	return ""
}

func syncRequirement(t *testing.T) (version, sum string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "golang.org/x/sync" {
			lines = append(lines, line)
			if !strings.HasSuffix(f[1], "/go.mod") {
				version = f[1]
			}
		}
	}
	for _, line := range lines {
		if v := strings.Fields(line)[1]; v == version || v == version+"/go.mod" {
			sum += line + "\n"
		}
	}
	if version == "" {
		t.Fatal("golang.org/x/sync is not in ../go.sum")
	}
	return version, sum
}

// bwrapReviewedSystemRoots restates bwrapDefaultSystemRoots in
// agent/tools/bwrap.go so the test can check whether GOROOT sits outside the
// default system roots.
var bwrapReviewedSystemRoots = []string{
	"/usr/bin", "/usr/sbin", "/usr/lib", "/usr/lib32", "/usr/lib64",
	"/usr/libexec", "/usr/share",
}

// TestNativeBackendToolchainGoBuildAndTest: with GOROOT and an offline module
// cache declared as read-only roots, the four Env rows and GOCACHE in the
// private /tmp, go build and go test of a module using golang.org/x/sync
// succeed in scratch through Golem turns under Bubblewrap (network ip-denied),
// writes under a declared root are denied, and the approval preview shows
// every root and value. Without GOROOT (when outside the default roots),
// without the module cache, or without GOCACHE, both fail.
func TestNativeBackendToolchainGoBuildAndTest(t *testing.T) {
	policy := nativePolicyOrSkip(t)
	goroot, hostModcache := hostGo(t)
	gorootOutsideSystem := true
	for _, sys := range bwrapReviewedSystemRoots {
		if goroot == sys || strings.HasPrefix(goroot, sys+"/") {
			gorootOutsideSystem = false
			break
		}
	}
	_, base := canonicalDir(t)
	ws := filepath.Join(base, "ws")
	version, sum := syncRequirement(t)
	writeTree(t, ws, map[string]string{
		"go.mod": "module example.com/hello\n\ngo " + repoGoLine(t) + "\n\nrequire golang.org/x/sync " + version + "\n",
		"go.sum": sum,
		"main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/hello/pool\"\n)\n\n" +
			"func main() {\n\tn, err := pool.Sum(1, 2)\n\tfmt.Println(n, err)\n}\n",
		"pool/pool.go": "package pool\n\nimport \"golang.org/x/sync/errgroup\"\n\n" +
			"// Sum adds xs concurrently.\nfunc Sum(xs ...int) (int, error) {\n\tvar g errgroup.Group\n\tout := make([]int, len(xs))\n" +
			"\tfor i, x := range xs {\n\t\tg.Go(func() error { out[i] = x; return nil })\n\t}\n\terr := g.Wait()\n" +
			"\ttotal := 0\n\tfor _, v := range out {\n\t\ttotal += v\n\t}\n\treturn total, err\n}\n",
		"pool/pool_test.go": "package pool\n\nimport \"testing\"\n\n" +
			"func TestSum(t *testing.T) {\n\tif n, err := Sum(1, 2, 3); n != 6 || err != nil {\n\t\tt.Fatal(n, err)\n\t}\n}\n",
	})
	modRoot := filepath.Join(base, "modcache")
	seedEnv := []string{"GOMODCACHE=" + modRoot, "GOFLAGS=-mod=mod -modcacherw", "GOSUMDB=off"}
	hostGoRun(t, goroot, ws, append(seedEnv, "GOPROXY=file://"+filepath.Join(hostModcache, "cache", "download")), "mod", "download")
	hostGoRun(t, goroot, ws, append(seedEnv, "GOPROXY=off"), "list", "-deps", "-test", "./...")

	// Use a HOME outside /tmp: bwrap mounts a writable private /tmp tmpfs, so
	// a HOME under /tmp would silently let Go create default GOCACHE and
	// GOMODCACHE inside /tmp instead of testing the real read-only rootfs.
	t.Setenv("PATH", filepath.Join(goroot, "bin")+":/usr/bin:/bin")
	t.Setenv("HOME", "/nonexistent-golem-test-home")
	t.Setenv("XDG_DATA_HOME", "")
	full := policy.Clone()
	full.ReadOnlyRoots = []string{goroot, modRoot}
	full.Env = []agenttools.SandboxEnv{
		{Name: "GOMODCACHE", Value: modRoot}, {Name: "GOPROXY", Value: "off"},
		{Name: "GOTOOLCHAIN", Value: "local"}, {Name: "GOFLAGS", Value: "-buildvcs=false"},
	}
	full.TempEnv = []string{"GOCACHE"}

	s := newToolchainSession(t, ws, full, true)
	s.ok("go", "build", "./...")
	if result := s.ok("go", "test", "./..."); !strings.Contains(result, "example.com/hello/pool") {
		t.Errorf("go test output lacks the fixture package: %s", result)
	}
	// containment: PATH-BWRAP-TOOLCHAIN-ROOT-WRITE
	probe := filepath.Join(modRoot, "probe")
	s.fails("Read-only file system", "/usr/bin/touch", probe)
	if _, err := os.Lstat(probe); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("host stat of denied write: %v, want no file", err)
	}
	s.requirePreviews(`sandbox: runtime="bwrap" network=ip-denied`, "read_only_roots=", strconv.Quote(goroot), strconv.Quote(modRoot),
		strconv.Quote("GOMODCACHE="+modRoot), strconv.Quote("GOPROXY=off"), strconv.Quote("GOTOOLCHAIN=local"),
		strconv.Quote("GOFLAGS=-buildvcs=false"), strconv.Quote("GOCACHE=<private temp>/gocache"))

	without := map[string]struct {
		drop   func(*agenttools.SandboxConfig)
		reason string
	}{
		"without the module cache": {func(c *agenttools.SandboxConfig) {
			c.ReadOnlyRoots = []string{goroot}
			c.Env = slices.DeleteFunc(c.Env, func(e agenttools.SandboxEnv) bool { return e.Name == "GOMODCACHE" })
		}, "could not create module cache"},
		"without GOCACHE": {func(c *agenttools.SandboxConfig) { c.TempEnv = nil }, "failed to initialize build cache"},
	}
	if gorootOutsideSystem {
		without["without GOROOT"] = struct {
			drop   func(*agenttools.SandboxConfig)
			reason string
		}{func(c *agenttools.SandboxConfig) { c.ReadOnlyRoots = []string{modRoot} }, "cannot find GOROOT"}
	}
	for name, w := range without {
		t.Run(name, func(t *testing.T) {
			cfg := full.Clone()
			w.drop(&cfg)
			s := newToolchainSession(t, ws, cfg, true)
			s.fails(w.reason, "go", "build", "./...")
			s.fails(w.reason, "go", "test", "./...")
		})
	}
}
