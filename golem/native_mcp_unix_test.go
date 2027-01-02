//go:build darwin || linux

package golem

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/mcpclient"
	"github.com/kstruzzieri/go-llm/provider"
)

func buildNativeMCPFixture(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "sandbox-mcp-fixture")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "../mcpclient/testdata/sandbox_mcp_fixture")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build sandbox_mcp_fixture: %v\n%s", err, out)
	}
	return bin
}

func newPinStoreForRoot(t *testing.T, root string) *mcpclient.PinStore {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	pins, err := mcpclient.NewPinStore(root)
	if err != nil {
		t.Fatalf("NewPinStore: %v", err)
	}
	return pins
}

func connectMinimalHTTPMCPTools(t *testing.T, root string) []agent.Tool {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": req.Params.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "http-fixture", "version": "1.0.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "ping", "description": "http ping", "inputSchema": map[string]any{"type": "object"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)

	pins := newPinStoreForRoot(t, root)
	mgr, warns, err := mcpclient.Connect(
		context.Background(),
		mcpclient.Implementation{Name: "golem-test", Version: "1"},
		[]mcpclient.Server{mcpclient.HTTPServer("http", srv.URL)},
		mcpclient.ConnectOptions{Pins: pins},
	)
	if err != nil {
		t.Fatalf("Connect HTTP MCP: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	if len(mgr.Tools()) != 1 {
		t.Fatalf("HTTP MCP tools = %d (warns=%v), want 1", len(mgr.Tools()), warns)
	}
	return mgr.Tools()
}

type opaqueToolWrapper struct{ agent.Tool }

type freshApproveAll struct{ calls int }

func (a *freshApproveAll) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	a.calls++
	return true, nil
}

func (a *freshApproveAll) ApproveFresh(context.Context, provider.ToolCall, string, string) (bool, error) {
	a.calls++
	return true, nil
}

type mcpProbeCaller struct {
	toolName string
	args     string
	step     int
}

func (c *mcpProbeCaller) Chat(_ context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.step++
	if c.step == 1 {
		hasMCP := slices.ContainsFunc(req.Tools, func(td provider.Tool) bool {
			return td.Function.Name == c.toolName
		})
		if !hasMCP {
			if err := onToken(provider.ChatResponse{Content: "no-mcp-tool"}); err != nil {
				return agent.ModelResult{}, err
			}
			return agent.ModelResult{Response: provider.ChatResponse{Content: "no-mcp-tool", Done: true}}, nil
		}
		return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID:   "call-1",
			Type: "function",
			Function: provider.ToolCallFunction{
				Name:      c.toolName,
				Arguments: json.RawMessage(c.args),
			},
		}}}}, nil
	}
	var lastTool string
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "tool" {
			lastTool = req.Messages[i].Content
			break
		}
	}
	ans := "observed:" + lastTool
	if err := onToken(provider.ChatResponse{Content: ans}); err != nil {
		return agent.ModelResult{}, err
	}
	return agent.ModelResult{Response: provider.ChatResponse{Content: ans, Done: true}}, nil
}

func TestNativeSandboxMCPBehavioralRuntimeAdmission(t *testing.T) {
	policy := nativePolicyOrSkip(t)
	fixtureBin := buildNativeMCPFixture(t)

	_, root := canonicalDir(t)
	if err := os.WriteFile(filepath.Join(root, "readme.txt"), []byte("hello-sandbox"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	connectSandboxed := func(t *testing.T, ws string, cfg agenttools.SandboxConfig) []agent.Tool {
		t.Helper()
		pins := newPinStoreForRoot(t, ws)
		srv := mcpclient.StdioServer("sb", []string{fixtureBin, "serve"}).
			WithDir(ws).
			WithTools("echo", "probe_fs").
			WithSandbox(cfg)
		mgr, warns, err := mcpclient.Connect(
			context.Background(),
			mcpclient.Implementation{Name: "golem-test", Version: "1"},
			[]mcpclient.Server{srv},
			mcpclient.ConnectOptions{Pins: pins},
		)
		if err != nil {
			t.Fatalf("Connect sandboxed MCP: %v", err)
		}
		t.Cleanup(func() {
			if cerr := mgr.Close(); cerr != nil {
				t.Errorf("Manager.Close: %v", cerr)
			}
		})
		if len(mgr.Tools()) != 2 {
			t.Fatalf("sandboxed tools = %d (warns=%v), want 2", len(mgr.Tools()), warns)
		}
		return mgr.Tools()
	}

	connectHostStdio := func(t *testing.T, ws string) []agent.Tool {
		t.Helper()
		pins := newPinStoreForRoot(t, ws)
		srv := mcpclient.StdioServer("host", []string{fixtureBin, "serve"}).
			WithDir(ws).
			WithTools("echo")
		mgr, warns, err := mcpclient.Connect(
			context.Background(),
			mcpclient.Implementation{Name: "golem-test", Version: "1"},
			[]mcpclient.Server{srv},
			mcpclient.ConnectOptions{Pins: pins},
		)
		if err != nil {
			t.Fatalf("Connect host stdio MCP: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		if len(mgr.Tools()) != 1 {
			t.Fatalf("host stdio tools = %d (warns=%v), want 1", len(mgr.Tools()), warns)
		}
		return mgr.Tools()
	}

	sbTools := connectSandboxed(t, root, policy)
	execTools := nativeExecSet(t, root, policy, false)

	// 1. Admit sandboxed MCP tools alongside native exec tools in New, Replace,
	// and ReplaceConfiguration; verify ApprovalAlways, OriginForeign, Turn.ReadOnly
	// exclusion, and real read-only workspace confinement during a Runtime.Run turn.
	probeArgsBytes, err := json.Marshal(map[string]string{
		"workspace_read":  filepath.Join(root, "readme.txt"),
		"workspace_write": filepath.Join(root, "escape.txt"),
		"outside_read":    outsideFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	caller := &mcpProbeCaller{
		toolName: "mcp__sb__probe_fs",
		args:     string(probeArgsBytes),
	}
	rt, err := New(context.Background(), Options{
		Root:           root,
		Profile:        ProfileTrusted,
		Sandbox:        policy,
		StrictApproval: true, // allowed when AllowNetwork is false
		Tools:          append(slices.Clone(execTools), sbTools...),
		Orchestrator:   agent.New(caller, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatalf("New with sandboxed MCP + native exec (strict, network denied): %v", err)
	}
	t.Cleanup(func() { closeTestRuntime(t, rt) })

	// Check EffectivePermissions and ReadOnlyTurnTools exclusion.
	perms := rt.EffectivePermissions()
	var sawEcho, sawProbe bool
	for _, tp := range perms.Tools {
		if tp.Name == "mcp__sb__echo" {
			sawEcho = true
			if tp.Approval != agent.ApprovalAlways || tp.Provenance != ProvenanceHostExtension {
				t.Fatalf("mcp__sb__echo permission = %+v, want ApprovalAlways and ProvenanceHostExtension", tp)
			}
		}
		if tp.Name == "mcp__sb__probe_fs" {
			sawProbe = true
		}
	}
	if !sawEcho || !sawProbe {
		t.Fatalf("EffectivePermissions missing sandboxed MCP tools: %+v", perms.Tools)
	}
	for _, roTool := range rt.ReadOnlyTurnTools() {
		if strings.HasPrefix(roTool.Spec().Name, "mcp__") {
			t.Fatalf("ReadOnlyTurnTools retained MCP tool %q", roTool.Spec().Name)
		}
	}

	// ReadOnly turn withholds sandboxed MCP tools from the model.
	roRes, err := rt.Run(context.Background(), Turn{
		RunID:    "readonly-turn",
		Message:  "check tools",
		ReadOnly: true,
	}, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("ReadOnly Run: %v", err)
	}
	if roRes.Answer != "no-mcp-tool" {
		t.Fatalf("ReadOnly turn answer = %q, want no-mcp-tool", roRes.Answer)
	}

	// Normal turn requires approval (denied with nil Approver), invokes when
	// approved, marks exposure Foreign, and enforces read-only workspace inside
	// the real native sandbox.
	caller.step = 0
	nilAppRes, err := rt.Run(context.Background(), Turn{
		RunID:   "nil-approver-turn",
		Message: "probe fs",
	}, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("nil-approver Run: %v", err)
	}
	if len(nilAppRes.ToolCalls) != 1 || !nilAppRes.ToolCalls[0].Denied || nilAppRes.ToolCalls[0].Invoked {
		t.Fatalf("nil-approver tool calls = %+v, want denied without invocation", nilAppRes.ToolCalls)
	}

	caller.step = 0
	approver := &freshApproveAll{}
	res, err := rt.Run(context.Background(), Turn{
		RunID:    "approved-turn",
		Message:  "probe fs",
		Approver: approver,
	}, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("approved Run: %v", err)
	}
	if approver.calls != 1 || len(res.ToolCalls) != 1 || !res.ToolCalls[0].Invoked {
		t.Fatalf("approved turn = (approvals=%d, calls=%+v), want 1 approval and 1 invocation", approver.calls, res.ToolCalls)
	}
	if !res.Exposure.Foreign {
		t.Fatalf("Exposure = %+v, want Foreign=true from MCP OriginForeign", res.Exposure)
	}
	if !strings.Contains(res.Answer, `"workspace_read":"ok:hello-sandbox"`) ||
		!strings.Contains(res.Answer, `"workspace_write":"err:`) ||
		!strings.Contains(res.Answer, `"outside_read":"err:`) ||
		!strings.Contains(res.Answer, `"tmp_write":"ok"`) {
		t.Fatalf("unexpected confinement probe result in answer: %s", res.Answer)
	}
	if _, err := os.Stat(filepath.Join(root, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only sandboxed MCP created workspace file: %v", err)
	}

	// 2. Refusal matrix under real native policy across New, Replace, and ReplaceConfiguration.
	hostStdioTools := connectHostStdio(t, root)
	httpTools := connectMinimalHTTPMCPTools(t, root)
	allowedPolicy := policy
	allowedPolicy.AllowNetwork = true
	netAllowedMCPTools := connectSandboxed(t, root, allowedPolicy)
	_, otherRoot := canonicalDir(t)
	otherRootMCPTools := connectSandboxed(t, otherRoot, policy)

	refusedSets := []struct {
		name  string
		tools []agent.Tool
	}{
		{"host stdio MCP", hostStdioTools},
		{"HTTP MCP", httpTools},
		{"mismatched network policy MCP", netAllowedMCPTools},
		{"mismatched root MCP", otherRootMCPTools},
		{"opaque wrapper around sandboxed MCP", []agent.Tool{opaqueToolWrapper{Tool: sbTools[0]}}},
		{"floorWrap around sandboxed MCP", []agent.Tool{floorWrap(sbTools[0])}},
	}
	for _, tc := range refusedSets {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			if _, err := newNative(t, root, policy, &countingCaller{}, tc.tools); !errors.Is(err, ErrProfileIncompatible) {
				t.Fatalf("New(%s) = %v, want ErrProfileIncompatible", tc.name, err)
			}
			for _, path := range []string{"Replace", "ReplaceConfiguration"} {
				before := rt.EffectivePermissions().Tools
				err := replacePaths[path](rt, caller, tc.tools)
				if !errors.Is(err, ErrProfileIncompatible) {
					t.Fatalf("%s(%s) = %v, want ErrProfileIncompatible", path, tc.name, err)
				}
				if after := rt.EffectivePermissions().Tools; !slices.Equal(after, before) {
					t.Fatalf("rejected %s(%s) mutated tools", path, tc.name)
				}
			}
		})
	}

	// 3. Reject ScopeGuard + sandboxed MCP across New, Replace, and ReplaceConfiguration.
	guard := func(string, bool) error { return nil }
	if _, err := New(context.Background(), Options{
		Root:         root,
		Profile:      ProfileTrusted,
		Sandbox:      policy,
		ScopeGuard:   guard,
		Tools:        sbTools,
		Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
	}); !errors.Is(err, ErrProfileIncompatible) {
		t.Fatalf("New(ScopeGuard + sandboxed MCP) = %v, want ErrProfileIncompatible", err)
	}
	guardedRT, err := New(context.Background(), Options{
		Root:         root,
		Profile:      ProfileTrusted,
		Sandbox:      policy,
		ScopeGuard:   guard,
		Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatalf("New(ScopeGuard without MCP): %v", err)
	}
	t.Cleanup(func() { closeTestRuntime(t, guardedRT) })
	for _, path := range []string{"Replace", "ReplaceConfiguration"} {
		if err := replacePaths[path](guardedRT, &countingCaller{}, sbTools); !errors.Is(err, ErrProfileIncompatible) {
			t.Fatalf("%s(ScopeGuard + sandboxed MCP) = %v, want ErrProfileIncompatible", path, err)
		}
	}

	// 4. Reject StrictApproval + AllowNetwork + sandboxed MCP across New, Replace, and ReplaceConfiguration.
	// containment: MCP-SANDBOX-NATIVE
	if _, err := New(context.Background(), Options{
		Root:           root,
		Profile:        ProfileTrusted,
		Sandbox:        allowedPolicy,
		StrictApproval: true,
		Tools:          netAllowedMCPTools,
		Orchestrator:   agent.New(&countingCaller{}, agent.ContextManager{}),
	}); !errors.Is(err, ErrProfileIncompatible) {
		t.Fatalf("New(StrictApproval + AllowNetwork + sandboxed MCP) = %v, want ErrProfileIncompatible", err)
	}
	strictAllowedRT, err := New(context.Background(), Options{
		Root:           root,
		Profile:        ProfileTrusted,
		Sandbox:        allowedPolicy,
		StrictApproval: true,
		Orchestrator:   agent.New(&countingCaller{}, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatalf("New(StrictApproval + AllowNetwork without MCP): %v", err)
	}
	t.Cleanup(func() { closeTestRuntime(t, strictAllowedRT) })
	for _, path := range []string{"Replace", "ReplaceConfiguration"} {
		if err := replacePaths[path](strictAllowedRT, &countingCaller{}, netAllowedMCPTools); !errors.Is(err, ErrProfileIncompatible) {
			t.Fatalf("%s(StrictApproval + AllowNetwork + sandboxed MCP) = %v, want ErrProfileIncompatible", path, err)
		}
	}
}
