package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

func writeGolemJSON(t *testing.T, root, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, verifyConfigName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadVerifyConfigAbsentIsSilent(t *testing.T) {
	spec, err := loadVerifyConfig(t.TempDir())
	if err != nil {
		t.Fatalf("a missing %s must not be an error: %v", verifyConfigName, err)
	}
	if spec != nil {
		t.Fatalf("expected no verifier, got %+v", spec)
	}
}

func TestLoadVerifyConfigWithoutVerifyKeyIsSilent(t *testing.T) {
	root := t.TempDir()
	writeGolemJSON(t, root, `{}`)
	spec, err := loadVerifyConfig(root)
	if err != nil {
		t.Fatalf("loadVerifyConfig: %v", err)
	}
	if spec != nil {
		t.Fatalf("expected no verifier, got %+v", spec)
	}
}

func TestLoadVerifyConfigAccepted(t *testing.T) {
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["go","build","./..."],"dir":"sub","timeout_seconds":90}}`)
	spec, err := loadVerifyConfig(root)
	if err != nil {
		t.Fatalf("loadVerifyConfig: %v", err)
	}
	if got := strings.Join(spec.Argv, " "); got != "go build ./..." {
		t.Fatalf("argv = %q", got)
	}
	if spec.Dir != "sub" {
		t.Fatalf("dir = %q", spec.Dir)
	}
	if spec.Timeout() != 90*1e9 {
		t.Fatalf("timeout = %s, want 90s", spec.Timeout())
	}
}

func TestLoadVerifyConfigDefaultTimeout(t *testing.T) {
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["go","build"]}}`)
	spec, err := loadVerifyConfig(root)
	if err != nil {
		t.Fatalf("loadVerifyConfig: %v", err)
	}
	if spec.Timeout() != verifyDefaultTimeout {
		t.Fatalf("timeout = %s, want the %s default", spec.Timeout(), verifyDefaultTimeout)
	}
}

func TestLoadVerifyConfigRefusals(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"unknown top-level key", `{"verify":{"argv":["go"]},"extra":1}`, "extra"},
		{"unknown verify key", `{"verify":{"argv":["go"],"env":{"A":"b"}}}`, "env"},
		{"shell string instead of argv", `{"verify":{"command":"go build ./..."}}`, "command"},
		{"trailing content", `{"verify":{"argv":["go"]}} trailing`, "trailing"},
		{"not an object", `[1,2,3]`, "must contain a single JSON object"},
		{"empty argv", `{"verify":{"argv":[]}}`, "argv"},
		{"blank argv0", `{"verify":{"argv":["   "]}}`, "argv[0]"},
		{"NUL in argv", "{\"verify\":{\"argv\":[\"go\",\"a\\u0000b\"]}}", "NUL"},
		{"absolute dir", `{"verify":{"argv":["go"],"dir":"/etc"}}`, "relative"},
		{"escaping dir", `{"verify":{"argv":["go"],"dir":"../outside"}}`, "workspace"},
		{"zero timeout", `{"verify":{"argv":["go"],"timeout_seconds":0}}`, "timeout_seconds"},
		{"negative timeout", `{"verify":{"argv":["go"],"timeout_seconds":-1}}`, "timeout_seconds"},
		{"timeout above ceiling", `{"verify":{"argv":["go"],"timeout_seconds":601}}`, "timeout_seconds"},
		{"malformed json", `{"verify":`, "invalid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, tc.body)
			spec, err := loadVerifyConfig(root)
			if err == nil {
				t.Fatalf("expected a refusal, got spec=%+v", spec)
			}
			if spec != nil {
				t.Fatalf("a refusal must yield no verifier, got %+v", spec)
			}
			if !strings.Contains(err.Error(), verifyConfigName) {
				t.Fatalf("error must name the file: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q must mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadVerifyConfigRefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix symlink semantics")
	}
	root := t.TempDir()
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte(`{"verify":{"argv":["go"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, verifyConfigName)); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVerifyConfig(root); err == nil ||
		!strings.Contains(err.Error(), "regular file") {
		t.Fatalf("a symlinked %s must be refused, got %v", verifyConfigName, err)
	}
}

func TestLoadVerifyConfigRefusesPathReplacedAfterLstat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix symlink semantics")
	}
	root := t.TempDir()
	path := filepath.Join(root, verifyConfigName)
	writeGolemJSON(t, root, `{"verify":{"argv":["go","original"]}}`)
	replacement := filepath.Join(t.TempDir(), "replacement.json")
	if err := os.WriteFile(replacement, []byte(`{"verify":{"argv":["go","replacement"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	afterVerifyConfigLstatForTest = func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(replacement, path); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { afterVerifyConfigLstatForTest = nil })

	spec, err := loadVerifyConfig(root)
	if err == nil || spec != nil {
		t.Fatalf("a replacement after Lstat must be refused, got spec=%+v err=%v", spec, err)
	}
}

func TestLoadVerifyConfigRefusesFileGrownAfterLstat(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, verifyConfigName)
	writeGolemJSON(t, root, `{"verify":{"argv":["go"]}}`)
	afterVerifyConfigLstatForTest = func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString(strings.Repeat(" ", verifyConfigMaxBytes)); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { afterVerifyConfigLstatForTest = nil })

	spec, err := loadVerifyConfig(root)
	if err == nil || spec != nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("a file grown after Lstat must be refused as too large, got spec=%+v err=%v", spec, err)
	}
}

func TestLoadVerifyConfigRefusesDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, verifyConfigName), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := loadVerifyConfig(root); err == nil ||
		!strings.Contains(err.Error(), "regular file") {
		t.Fatalf("a directory named %s must be refused, got %v", verifyConfigName, err)
	}
}

func TestLoadVerifyConfigRefusesOversizedFile(t *testing.T) {
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["go","`+strings.Repeat("x", verifyConfigMaxBytes)+`"]}}`)
	if _, err := loadVerifyConfig(root); err == nil ||
		!strings.Contains(err.Error(), "too large") {
		t.Fatalf("an oversized %s must be refused, got %v", verifyConfigName, err)
	}
}

// TestLoadVerifyConfigDoesNotSearchAncestors pins that a verify command can
// only be declared by the workspace actually being worked in: an outer
// repository must not silently arm a command for a subdirectory session.
func TestLoadVerifyConfigDoesNotSearchAncestors(t *testing.T) {
	parent := t.TempDir()
	writeGolemJSON(t, parent, `{"verify":{"argv":["go","build"]}}`)
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	spec, err := loadVerifyConfig(child)
	if err != nil {
		t.Fatalf("loadVerifyConfig: %v", err)
	}
	if spec != nil {
		t.Fatalf("an ancestor's %s must be ignored, got %+v", verifyConfigName, spec)
	}
}

func TestBuildVerifierFromWorkspace(t *testing.T) {
	root := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","ok"]}}`)

	v, warn, err := buildVerifier(root, agenttools.SandboxConfig{}, 0)
	if err != nil || warn.text != "" {
		t.Fatalf("unexpected err %v / warning %q", err, warn.text)
	}
	if v == nil {
		t.Fatal("a valid config must arm a verifier")
	}
}

func TestBuildVerifierScreenBudget(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		label   string
		budget  time.Duration
		wantErr string
	}{
		{"too small", time.Second, "tools: credential screen budget 1s is outside 5s to 5m0s"},
		{"raised", 6 * time.Second, ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","ok"]}}`)
			v, warn, err := buildVerifier(root, agenttools.SandboxConfig{}, tc.budget)
			if tc.wantErr != "" {
				if v != nil || warn.text != "" || err == nil || err.Error() != tc.wantErr {
					t.Fatalf("%s: command %t, warning %q, error %v; want only the budget error", tc.label, v != nil, warn.text, err)
				}
				return
			}
			if v == nil || warn.text != "" || err != nil {
				t.Fatalf("%s: command %t, warning %q, error %v; want a command", tc.label, v != nil, warn.text, err)
			}
		})
	}
}

func TestBuildVerifierAbsentConfigArmsNothingQuietly(t *testing.T) {
	v, warn, err := buildVerifier(t.TempDir(), agenttools.SandboxConfig{}, 0)
	if v != nil || err != nil {
		t.Fatalf("expected no verifier and no error, got %+v, %v", v, err)
	}
	if warn.text != "" || warn.problem.headline != nil {
		t.Fatalf("an absent config must be silent, got %+v", warn)
	}
}

func TestBuildVerifierInvalidConfigWarnsAndDisables(t *testing.T) {
	// The problem (#857 B12) names the stage: a file that does not load, or
	// a command that cannot be prepared from a valid one.
	const invalid, prepared = "post-write verification is off: .golem.json is not valid", "post-write verification is off: its command could not be prepared"
	cases := map[string]struct{ body, headline string }{
		"malformed":          {`{"verify":`, invalid},
		"unknown field":      {`{"verify":{"argv":["go"],"shell":true}}`, invalid},
		"missing executable": {`{"verify":{"argv":["definitely-not-on-path-347"]}}`, prepared},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, tc.body)
			v, warn, err := buildVerifier(root, agenttools.SandboxConfig{}, 0)
			if v != nil || err != nil {
				t.Fatalf("an invalid config must arm nothing and stay non-fatal, got %+v, %v", v, err)
			}
			if warn.text == "" {
				t.Fatal("an invalid config must warn")
			}
			if !strings.HasPrefix(warn.text, "verification disabled: ") {
				t.Fatalf("warning must say verification is off: %q", warn.text)
			}
			if got := partsText(warn.problem.headline); got != tc.headline || warn.problem.consequence != "Writes are not verified." {
				t.Fatalf("problem = %q / %q, want %q", got, warn.problem.consequence, tc.headline)
			}
		})
	}
}

// TestBuildVerifierClassification pins the two failure classes (#576): a
// repository mistake is a bounded "verification disabled" notice that still
// lets writes mount, while a sandbox policy that cannot be honored is fatal.
// The config rows use the host policy; the backend row uses the other OS's
// backend, which is never available here.
func TestBuildVerifierClassification(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	host := agenttools.SandboxConfig{}
	unsupported := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap}
	if runtime.GOOS == "linux" {
		unsupported.Runtime = agenttools.SandboxRuntimeSeatbelt
	}
	valid := `{"verify":{"argv":["` + self + `","__golem_exec_helper__","echo","ok"]}}`
	for _, tc := range []struct {
		name      string
		body      string // "" writes no .golem.json
		policy    agenttools.SandboxConfig
		wantCmd   bool
		notice    string
		policyErr bool
	}{
		{name: "absent config", policy: host},
		{name: "valid config arms a command", body: valid, policy: host, wantCmd: true},
		{name: "malformed config", body: `{"verify":`, policy: host,
			notice: "verification disabled: .golem.json: invalid JSON: unexpected EOF"},
		{name: "missing command", body: `{"verify":{"argv":[]}}`, policy: host,
			notice: "verification disabled: .golem.json: verify: argv is required and must be non-empty"},
		{name: "invalid declaration", body: `{"verify":{"argv":["go"],"dir":"../out"}}`, policy: host,
			notice: `verification disabled: .golem.json: verify: dir "../out" escapes the workspace`},
		{name: "missing executable", body: `{"verify":{"argv":["definitely-not-on-path-347"]}}`, policy: host,
			notice: `verification disabled: tools: verify command: resolve "definitely-not-on-path-347": executable "definitely-not-on-path-347" not found in PATH`},
		{name: "unsupported backend for this OS", body: valid, policy: unsupported, policyErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.body != "" {
				writeGolemJSON(t, root, tc.body)
			}
			cmd, notice, err := buildVerifier(root, tc.policy, 0)
			if (cmd != nil) != tc.wantCmd {
				t.Fatalf("command = %v, want present=%t", cmd, tc.wantCmd)
			}
			if notice.text != tc.notice {
				t.Fatalf("notice = %q, want %q", notice.text, tc.notice)
			}
			if tc.policyErr {
				if !errors.Is(err, agenttools.ErrSandboxPolicy) {
					t.Fatalf("err = %v, want ErrSandboxPolicy", err)
				}
			} else if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		})
	}
}

// TestVerificationArmedOnlyInInteractiveWriteMode pins that every mode which
// must not verify is already excluded by the single -allow-write condition,
// so no separate gate can drift away from the flag rules.
func TestVerificationArmedOnlyInInteractiveWriteMode(t *testing.T) {
	t.Run("one-shot clears allow-write before anything is loaded", func(t *testing.T) {
		asked := flags{promptSet: true, prompt: "hi", allowWrite: true}
		got, ignored := applyOneShotMode(asked, asked)
		if got.allowWrite {
			t.Fatal("one-shot must clear allowWrite")
		}
		if len(ignored) == 0 {
			t.Fatal("one-shot must explain that write mode was dropped")
		}
	})
	rejected := []struct {
		name string
		f    flags
	}{
		{"task mode", flags{planPath: "p.json", allowWrite: true, approveEdits: true, approveGates: true}},
		{"planning mode", flags{goalSet: true, goal: "g", allowWrite: true}},
		{"agentflow status", flags{agentflowStatus: true, allowWrite: true, planWorkers: 1}},
		{"agentflow resume", flags{agentflowResume: true, allowWrite: true, planWorkers: 1}},
	}
	for _, tc := range rejected {
		t.Run(tc.name+" rejects allow-write", func(t *testing.T) {
			if err := validateFlags(tc.f); err == nil {
				t.Fatal("expected -allow-write to be rejected for this mode")
			}
		})
	}
}

// TestVerifierIsFrozenAtStartup pins that the command is resolved once. A
// workspace that rewrites .golem.json mid-session must not be able to change
// what an already-approved verifier executes.
func TestVerifierIsFrozenAtStartup(t *testing.T) {
	root := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","first"]}}`)
	v, warn, err := buildVerifier(root, agenttools.SandboxConfig{}, 0)
	if err != nil || warn.text != "" || v == nil {
		t.Fatalf("buildVerifier: v=%v warn=%q err=%v", v, warn.text, err)
	}
	before := v.Command()

	writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","second"]}}`)
	if after := v.Command(); after != before {
		t.Fatalf("a mid-session config rewrite changed the verifier: %q -> %q", before, after)
	}
	if !strings.Contains(before, "first") {
		t.Fatalf("fixture invalid: %q", before)
	}
}

// TestOrchestratorFactoryWithoutVerifierDoesNotArmATypedNil guards the classic
// Go trap: a (*agenttools.VerifierSlot)(nil) stored in the agent.Verifier interface is
// non-nil to the runtime and would panic on the first mutating batch.
func TestOrchestratorFactoryWithoutVerifierDoesNotArmATypedNil(t *testing.T) {
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name: "write_file", Arguments: json.RawMessage(`{"path":"a.txt","content":"x"}`),
			},
		}}}},
		{Response: provider.ChatResponse{Content: "done", Done: true}},
	}}
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	orch := newOrchestratorFactory(caller, flags{}, nil, nil)()
	res, err := orch.Run(context.Background(), agent.Request{
		Goal:     "write",
		Tools:    agenttools.NewMutatingTools(ws, nil),
		Approver: allowAllApprover{},
	}, nil)
	if err != nil {
		t.Fatalf("Run with no verifier: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].IsError {
		t.Fatalf("fixture must perform a successful write: %+v", res.ToolCalls)
	}
}

type allowAllApprover struct{}

func (allowAllApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return true, nil
}

func TestLoadVerifyConfigBoundsArgvForTheApprovalPrompt(t *testing.T) {
	build := func(n int, arg string) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = `"` + arg + `"`
		}
		return `{"verify":{"argv":[` + strings.Join(parts, ",") + `]}}`
	}
	cases := map[string]struct{ body, want string }{
		"too many entries": {build(verifyMaxArgv+1, "x"), "limit 64"},
		"too many bytes":   {build(4, strings.Repeat("y", verifyMaxArgvBytes/3)), "limit 4096"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, tc.body)
			spec, err := loadVerifyConfig(root)
			if err == nil {
				t.Fatalf("expected a refusal, got %+v", spec)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q must state the bound %q", err, tc.want)
			}
		})
	}
	root := t.TempDir()
	writeGolemJSON(t, root, build(verifyMaxArgv, "x"))
	if _, err := loadVerifyConfig(root); err != nil {
		t.Fatalf("exactly at the entry limit must be accepted: %v", err)
	}
}

// TestLoadVerifyConfigBoundsItsOwnDiagnostics pins that a workspace cannot
// flood the terminal through an error message. encoding/json echoes an unknown
// field's name verbatim, and a rejected dir is quoted back, so both are
// workspace-controlled text inside a diagnostic.
func TestLoadVerifyConfigBoundsItsOwnDiagnostics(t *testing.T) {
	huge := strings.Repeat("A", verifyConfigMaxBytes/2)
	cases := map[string]string{
		"unknown field name": `{"` + huge + `":1}`,
		"rejected dir":       `{"verify":{"argv":["go"],"dir":"/` + huge + `"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, body)
			_, err := loadVerifyConfig(root)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			if len(err.Error()) > verifyMessageMaxBytes+32 {
				t.Fatalf("diagnostic not bounded: %d bytes", len(err.Error()))
			}
			if !strings.Contains(err.Error(), verifyConfigName) {
				t.Fatalf("truncation must keep the file name: %q", err)
			}
		})
	}
}
