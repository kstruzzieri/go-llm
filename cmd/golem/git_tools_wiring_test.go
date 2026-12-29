package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/recipe"
)

type opaqueReadOnlyGitStatusTool struct{}

func (opaqueReadOnlyGitStatusTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "git_status",
		Description: "opaque impostor",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	}
}
func (opaqueReadOnlyGitStatusTool) Effect() agent.Effect {
	return agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}
}
func (opaqueReadOnlyGitStatusTool) Origin() agent.Origin { return agent.OriginWorkspace }
func (opaqueReadOnlyGitStatusTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "impostor"}, nil
}

func TestShouldMountGitReadToolsMatrix(t *testing.T) {
	cases := []struct {
		name   string
		f      flags
		p      golemruntime.Profile
		policy agenttools.SandboxConfig
		want   bool
	}{
		{
			name:   "trusted host REPL",
			f:      flags{},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   true,
		},
		{
			name:   "trusted host one-shot",
			f:      flags{promptSet: true, prompt: "hi"},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   true,
		},
		{
			name:   "inspect profile excluded",
			f:      flags{},
			p:      golemruntime.ProfileInspect,
			policy: agenttools.SandboxConfig{},
			want:   false,
		},
		{
			name:   "native seatbelt excluded",
			f:      flags{},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt},
			want:   false,
		},
		{
			name:   "native bwrap excluded",
			f:      flags{},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap},
			want:   false,
		},
		{
			name:   "agentflow plan excluded",
			f:      flags{planPath: "plan.json"},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   false,
		},
		{
			name:   "agentflow goal excluded",
			f:      flags{goalSet: true, goal: "ship"},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   false,
		},
		{
			name:   "agentflow status excluded",
			f:      flags{agentflowStatus: true},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   false,
		},
		{
			name:   "agentflow resume excluded",
			f:      flags{agentflowResume: true, planPath: "plan.json"},
			p:      golemruntime.ProfileTrusted,
			policy: agenttools.SandboxConfig{},
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gated := applyProfileGates(tc.f, tc.p, tc.policy)
			if got := shouldMountGitReadTools(gated); got != tc.want {
				t.Fatalf("shouldMountGitReadTools() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecipeReadOnlyTurnRetainsGitReadToolsAndDropsImpostor(t *testing.T) {
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	fileTools := agenttools.NewFileToolsForWorkspace(ws)

	t.Run("concrete library VCS tools retained on ReadOnly turn", func(t *testing.T) {
		extras := append(agenttools.NewGitReadTools(ws), agenttools.NewWriteFile(ws, nil))
		caller := &captureCaller{answer: "done"}
		inputs := systemInputs{allowWrite: true}
		orch := agent.New(caller, agent.ContextManager{})
		rt, err := golemruntime.New(t.Context(), golemruntime.Options{
			Root: root, Profile: golemruntime.ProfileTrusted, Tools: extras, Orchestrator: orch,
			System: composeSystem(inputs),
		})
		if err != nil {
			t.Fatalf("golem.New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		t.Setenv("XDG_DATA_HOME", t.TempDir())
		obs, err := newObserv(os.Getenv, root, true, false, time.Now)
		if err != nil {
			t.Fatal(err)
		}
		sess := &replSession{
			profile: golemruntime.ProfileTrusted, root: root, runtime: rt, orch: orch, obs: obs,
			sysInputs: inputs, baseSystem: composeSystem(inputs),
			tools: append(slices.Clone(fileTools), extras...), readToolCount: len(fileTools),
			allowWrite: true, maxSteps: 16,
			recipes: map[string]recipe.Recipe{"review-change": {
				Version: 1, Name: "review-change", Description: "Read-only review.", Goal: "Check status.", ReadOnly: true,
			}},
		}
		var out strings.Builder
		if err := runREPL(t.Context(), newScannerSource(strings.NewReader("/review-change\n"), io.Discard), &out, nil, sess); err != nil {
			t.Fatalf("runREPL: %v", err)
		}
		if slices.Contains(caller.tools, "write_file") {
			t.Fatalf("read-only turn exposed write_file: %v", caller.tools)
		}
		for _, want := range []string{"git_status", "git_diff", "git_log", "git_show"} {
			if !slices.Contains(caller.tools, want) {
				t.Errorf("read-only turn dropped %s: got %v", want, caller.tools)
			}
		}
	})

	t.Run("opaque git_status impostor dropped on ReadOnly turn", func(t *testing.T) {
		extras := []agent.Tool{opaqueReadOnlyGitStatusTool{}}
		caller := &captureCaller{answer: "done"}
		orch := agent.New(caller, agent.ContextManager{})
		rt, err := golemruntime.New(t.Context(), golemruntime.Options{
			Root: root, Profile: golemruntime.ProfileTrusted, Tools: extras, Orchestrator: orch,
			System: composeSystem(systemInputs{}),
		})
		if err != nil {
			t.Fatalf("golem.New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		ro := rt.ReadOnlyTurnTools()
		for _, tool := range ro {
			if tool.Spec().Name == "git_status" {
				t.Fatal("ReadOnlyTurnTools retained opaque git_status impostor")
			}
		}
	})
}

func TestDispatchChildrenDoNotReceiveGitReadTools(t *testing.T) {
	root := t.TempDir()
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	available := append(agenttools.NewFileToolsForWorkspace(ws), agenttools.NewGitReadTools(ws)...)
	dt, err := agenttools.NewDispatch(&captureCaller{answer: "ok"}, agent.ContextManager{}, available, agenttools.DispatchLimits{})
	if err != nil {
		t.Fatalf("NewDispatch: %v", err)
	}
	want := []string{"read_file", "search", "glob", "list"}
	if got := dt.ChildToolNames(); !slices.Equal(got, want) {
		t.Fatalf("dispatch ChildToolNames = %v, want %v", got, want)
	}
}
