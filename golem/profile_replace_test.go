package golem_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/golem"
)

// The three admission paths share one rule set, so each test below drives all
// of them through admitVia.
var admissionPaths = []string{"New", "Replace", "ReplaceConfiguration"}

// ownedReads is the Inspect universe, spelled out as a literal so no expected
// value is read back from the code under test.
var ownedReads = []string{"read_file", "search", "glob", "list"}

// admitVia offers tools to a runtime built from base through one admission
// path. For Replace and ReplaceConfiguration the runtime is first built with no
// extras, so a rejection leaves the original snapshot to inspect. The returned
// runtime is nil when New itself refused.
func admitVia(t *testing.T, path string, base golem.Options, tools []agent.Tool) (*golem.Runtime, *captureCaller, error) {
	t.Helper()
	caller := &captureCaller{answer: "ok"}
	if path == "New" {
		base.Root = t.TempDir()
		base.Tools = tools
		base.Orchestrator = agent.New(caller, agent.ContextManager{})
		rt, err := golem.New(context.Background(), base)
		if err != nil {
			return nil, caller, err
		}
		t.Cleanup(func() {
			if err := rt.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		return rt, caller, nil
	}
	rt := newProfileRuntime(t, caller, base)
	switch path {
	case "Replace":
		return rt, caller, rt.Replace("", tools)
	case "ReplaceConfiguration":
		return rt, caller, rt.ReplaceConfiguration(context.Background(), golem.Configuration{
			Tools:        tools,
			Orchestrator: agent.New(caller, agent.ContextManager{}),
		})
	}
	t.Fatalf("unknown admission path %q", path)
	return nil, nil, nil
}

// realDispatch builds the library's own dispatch tool over its own read tools.
func realDispatch(t *testing.T) agent.Tool {
	t.Helper()
	reads, err := agenttools.NewFileTools(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileTools: %v", err)
	}
	d, err := agenttools.NewDispatch(&captureCaller{answer: "ok"}, agent.ContextManager{}, reads, agenttools.DispatchLimits{})
	if err != nil {
		t.Fatalf("NewDispatch: %v", err)
	}
	return d
}

func TestReplaceEnforcesProfile(t *testing.T) {
	for _, path := range []string{"Replace", "ReplaceConfiguration"} {
		t.Run(path, func(t *testing.T) {
			spy := &profileSpyTool{name: "put_file", effect: agent.Effect{Class: agent.Write}}
			// Profile is left unset on purpose: the zero value is Inspect.
			rt, caller, err := admitVia(t, path, golem.Options{System: "ORIGINAL"}, []agent.Tool{spy})
			if !errors.Is(err, golem.ErrProfileIncompatible) {
				t.Fatalf("%s error = %v, want ErrProfileIncompatible", path, err)
			}
			if got := spy.calls(); got != [4]int32{} {
				t.Fatalf("spy Spec/Effect/Plan/Invoke calls = %v, want all zero", got)
			}
			// The rejected replacement installed nothing: the next turn still
			// sees the original system and only the four owned reads.
			if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, ownedReads) {
				t.Fatalf("next-turn tools = %v, want %v", got, ownedReads)
			}
			if got := shapeOf(caller.requests[0]).system; got != "ORIGINAL" {
				t.Fatalf("next-turn system = %q, want %q", got, "ORIGINAL")
			}
		})
	}
}

func TestReplaceCannotWidenAllowlist(t *testing.T) {
	allowlist := []string{"read_file", "search", "glob", "list", "run_command"}
	// Rows with several extras pin the per-extra loop: a check that stops after,
	// or only looks at, one position still passes every single-extra row.
	tests := []struct {
		name      string
		allowlist []string
		extras    []string
		owned     []string // owned reads the allowlist leaves mounted
		want      []string // first-turn tools after admission; nil: rejected
	}{
		{"run_command", allowlist, []string{"run_command"}, ownedReads, []string{"read_file", "search", "glob", "list", "run_command"}},
		{"write_file", allowlist, []string{"write_file"}, ownedReads, nil},
		{"run_command+write_file", allowlist, []string{"run_command", "write_file"}, ownedReads, nil},
		{"write_file+run_command", allowlist, []string{"write_file", "run_command"}, ownedReads, nil},
		{"lookup+run_command", append([]string{"lookup"}, allowlist...), []string{"lookup", "run_command"}, ownedReads, []string{"read_file", "search", "glob", "list", "lookup", "run_command"}},
		// dispatch is second, so rule (b) must read the second extra's own name.
		{"lookup+dispatch without read_file", []string{"dispatch", "lookup", "search", "glob", "list"}, []string{"lookup", "dispatch"}, []string{"search", "glob", "list"}, nil},
	}
	for _, path := range admissionPaths {
		for _, tc := range tests {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				var extras []agent.Tool
				var spies []*profileSpyTool
				for _, name := range tc.extras {
					if name == "dispatch" {
						extras = append(extras, realDispatch(t))
						continue
					}
					spy := &profileSpyTool{name: name, effect: agent.Effect{Class: agent.Exec}}
					spies = append(spies, spy)
					extras = append(extras, spy)
				}
				rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ToolAllowlist: tc.allowlist}, extras)
				if tc.want != nil {
					if err != nil {
						t.Fatalf("%s %s error = %v, want nil", path, tc.name, err)
					}
					if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, tc.want) {
						t.Fatalf("first-turn tools = %v, want %v", got, tc.want)
					}
					return
				}
				if !errors.Is(err, golem.ErrProfileIncompatible) {
					t.Fatalf("%s %s error = %v, want ErrProfileIncompatible", path, tc.name, err)
				}
				for _, spy := range spies {
					if plans, invokes := spy.plans.Load(), spy.invokes.Load(); plans != 0 || invokes != 0 {
						t.Fatalf("%s Plan/Invoke calls = %d/%d, want 0/0", spy.name, plans, invokes)
					}
				}
				if rt == nil {
					return // New refused: there is no runtime to widen.
				}
				if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, tc.owned) {
					t.Fatalf("next-turn tools = %v, want %v", got, tc.owned)
				}
			})
		}
	}
}

func TestDispatchRequiresFourReadsInAllowlist(t *testing.T) {
	tests := []struct {
		name      string
		allowlist []string
		wantErr   bool
	}{
		{"missing read_file", []string{"dispatch", "search", "glob", "list"}, true},
		{"missing search", []string{"dispatch", "read_file", "glob", "list"}, true},
		{"missing glob", []string{"dispatch", "read_file", "search", "list"}, true},
		{"missing list", []string{"dispatch", "read_file", "search", "glob"}, true},
		{"all four reads", []string{"dispatch", "read_file", "search", "glob", "list"}, false},
	}
	for _, path := range admissionPaths {
		for _, tc := range tests {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ToolAllowlist: tc.allowlist}, []agent.Tool{realDispatch(t)})
				if tc.wantErr {
					if !errors.Is(err, golem.ErrProfileIncompatible) {
						t.Fatalf("%s error = %v, want ErrProfileIncompatible", path, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s error = %v, want nil", path, err)
				}
				want := []string{"read_file", "search", "glob", "list", "dispatch"}
				if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
					t.Fatalf("first-turn tools = %v, want %v", got, want)
				}
			})
		}
	}
}

// TestHostDispatchRequiresFourReadsInAllowlist pins rule (b) by name. A host
// tool named dispatch is not a library Dispatch, so the child-ceiling check
// cannot see any children and only rule (b) rejects it.
func TestHostDispatchRequiresFourReadsInAllowlist(t *testing.T) {
	tests := []struct {
		name      string
		allowlist []string
		wantErr   bool
	}{
		{"missing read_file", []string{"dispatch", "search", "glob", "list"}, true},
		{"missing search", []string{"dispatch", "read_file", "glob", "list"}, true},
		{"missing glob", []string{"dispatch", "read_file", "search", "list"}, true},
		{"missing list", []string{"dispatch", "read_file", "search", "glob"}, true},
		{"all four reads", []string{"dispatch", "read_file", "search", "glob", "list"}, false},
	}
	for _, path := range admissionPaths {
		for _, tc := range tests {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				host := &profileSpyTool{name: "dispatch", effect: agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}}
				rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ToolAllowlist: tc.allowlist}, []agent.Tool{host})
				if tc.wantErr {
					if !errors.Is(err, golem.ErrProfileIncompatible) {
						t.Fatalf("%s error = %v, want ErrProfileIncompatible", path, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s error = %v, want nil", path, err)
				}
				want := []string{"read_file", "search", "glob", "list", "dispatch"}
				if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
					t.Fatalf("first-turn tools = %v, want %v", got, want)
				}
			})
		}
	}
}

// retrieveStub is a plain read-only retrieve tool. It is not a PlanningTool,
// so NewDispatch accepts it as the optional child.
type retrieveStub struct{}

func (retrieveStub) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: "retrieve", Parameters: json.RawMessage(`{"type":"object"}`)}
}

func (retrieveStub) Effect() agent.Effect {
	return agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}
}

func (retrieveStub) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "index chunk"}, nil
}

// retrieveDispatch builds the library's dispatch over its own reads plus a
// retrieve stub, so unscoped children can call retrieve.
func retrieveDispatch(t *testing.T) agent.Tool {
	t.Helper()
	reads, err := agenttools.NewFileTools(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileTools: %v", err)
	}
	d, err := agenttools.NewDispatch(&captureCaller{answer: "ok"}, agent.ContextManager{}, append(reads, retrieveStub{}), agenttools.DispatchLimits{})
	if err != nil {
		t.Fatalf("NewDispatch: %v", err)
	}
	return d
}

// TestDispatchChildrenMustLieInsideAllowlist pins that a dispatch's children
// are bound by the frozen ceiling: an unscoped child can call retrieve, so a
// dispatch carrying it is admitted only when the allowlist names retrieve.
func TestDispatchChildrenMustLieInsideAllowlist(t *testing.T) {
	reads := []string{"read_file", "search", "glob", "list", "dispatch"}
	tests := []struct {
		name      string
		allowlist []string
		retrieve  bool   // dispatch carries a retrieve child
		wantErr   string // "" means admitted
	}{
		{"retrieve child outside allowlist", reads, true, `golem: tool incompatible with profile: dispatch child tool "retrieve" is outside the frozen allowlist`},
		{"retrieve child inside allowlist", append(slices.Clone(reads), "retrieve"), true, ""},
		{"no retrieve child, allowlist without retrieve", reads, false, ""},
	}
	for _, path := range admissionPaths {
		for _, tc := range tests {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				d := realDispatch(t)
				if tc.retrieve {
					d = retrieveDispatch(t)
				}
				rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ToolAllowlist: tc.allowlist}, []agent.Tool{d})
				if tc.wantErr != "" {
					if !errors.Is(err, golem.ErrProfileIncompatible) || err.Error() != tc.wantErr {
						t.Fatalf("%s error = %v, want %q", path, err, tc.wantErr)
					}
					if rt == nil {
						return // New refused: there is no runtime to widen.
					}
					if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, ownedReads) {
						t.Fatalf("next-turn tools = %v, want %v", got, ownedReads)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s error = %v, want nil", path, err)
				}
				want := []string{"read_file", "search", "glob", "list", "dispatch"}
				if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
					t.Fatalf("first-turn tools = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestDispatchRejectedWithScopeGuard(t *testing.T) {
	allowAll := func(string, bool) error { return nil }
	for _, path := range admissionPaths {
		t.Run(path+"/guard", func(t *testing.T) {
			_, _, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ScopeGuard: allowAll}, []agent.Tool{realDispatch(t)})
			if !errors.Is(err, golem.ErrProfileIncompatible) {
				t.Fatalf("%s error = %v, want ErrProfileIncompatible", path, err)
			}
		})
		t.Run(path+"/no guard", func(t *testing.T) {
			rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted}, []agent.Tool{realDispatch(t)})
			if err != nil {
				t.Fatalf("%s error = %v, want nil", path, err)
			}
			want := []string{"read_file", "search", "glob", "list", "dispatch"}
			if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
				t.Fatalf("first-turn tools = %v, want %v", got, want)
			}
		})
	}
}

func TestGitReadToolsRejectedWithScopeGuard(t *testing.T) {
	allowAll := func(string, bool) error { return nil }
	ws, err := agenttools.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range agenttools.NewGitReadTools(ws) {
		name := tool.Spec().Name
		for _, path := range admissionPaths {
			t.Run(name+"/"+path+"/guard", func(t *testing.T) {
				_, _, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ScopeGuard: allowAll}, []agent.Tool{tool})
				if !errors.Is(err, golem.ErrProfileIncompatible) {
					t.Fatalf("%s(%s) error = %v, want ErrProfileIncompatible", path, name, err)
				}
			})
			t.Run(name+"/"+path+"/no guard", func(t *testing.T) {
				rt, caller, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted}, []agent.Tool{tool})
				if err != nil {
					t.Fatalf("%s(%s) error = %v, want nil", path, name, err)
				}
				want := []string{"read_file", "search", "glob", "list", name}
				if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
					t.Fatalf("first-turn tools = %v, want %v", got, want)
				}
			})
		}
	}
}

func TestReplaceConfigurationAcceptsStartupEquivalentSet(t *testing.T) {
	t.Run("trusted startup set including dispatch", func(t *testing.T) {
		lookup := &profileSpyTool{name: "lookup", effect: agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}}
		startup := []agent.Tool{lookup, realDispatch(t)}
		caller := &captureCaller{answer: "ok"}
		rt := newProfileRuntime(t, caller, golem.Options{Profile: golem.ProfileTrusted, Tools: startup})
		want := []string{"read_file", "search", "glob", "list", "lookup", "dispatch"}

		// The /model rebuild shape: a new orchestrator and the same extras.
		if err := rt.ReplaceConfiguration(context.Background(), golem.Configuration{
			System:       "REBUILT",
			Tools:        startup,
			Orchestrator: agent.New(caller, agent.ContextManager{}),
		}); err != nil {
			t.Fatalf("ReplaceConfiguration with the startup set: %v", err)
		}
		// The /think and renewCanary shape: Replace with the same tools.
		if err := rt.Replace("RENEWED", startup); err != nil {
			t.Fatalf("Replace with the startup set: %v", err)
		}
		if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, want) {
			t.Fatalf("first-turn tools = %v, want %v", got, want)
		}
		if got := shapeOf(caller.requests[0]).system; got != "RENEWED" {
			t.Fatalf("first-turn system = %q, want %q", got, "RENEWED")
		}
	})
	t.Run("inspect accepts empty tools", func(t *testing.T) {
		for _, empty := range [][]agent.Tool{nil, {}} {
			caller := &captureCaller{answer: "ok"}
			rt := newProfileRuntime(t, caller, golem.Options{})
			if err := rt.ReplaceConfiguration(context.Background(), golem.Configuration{
				System:       "REBUILT",
				Tools:        empty,
				Orchestrator: agent.New(caller, agent.ContextManager{}),
			}); err != nil {
				t.Fatalf("ReplaceConfiguration(Tools=%#v): %v", empty, err)
			}
			if err := rt.Replace("RENEWED", empty); err != nil {
				t.Fatalf("Replace(tools=%#v): %v", empty, err)
			}
			if got := firstTurnToolNames(t, rt, caller); !slices.Equal(got, ownedReads) {
				t.Fatalf("first-turn tools = %v, want %v", got, ownedReads)
			}
			if got := shapeOf(caller.requests[0]).system; got != "RENEWED" {
				t.Fatalf("first-turn system = %q, want %q", got, "RENEWED")
			}
		}
	})
}

func TestRejectedReplaceNeverInvokesTool(t *testing.T) {
	for _, path := range admissionPaths {
		t.Run(path, func(t *testing.T) {
			spy := &profileSpyTool{name: "run_command", effect: agent.Effect{Class: agent.Exec}}
			_, _, err := admitVia(t, path, golem.Options{Profile: golem.ProfileTrusted, ToolAllowlist: []string{"read_file"}}, []agent.Tool{spy})
			if !errors.Is(err, golem.ErrProfileIncompatible) {
				t.Fatalf("%s error = %v, want ErrProfileIncompatible", path, err)
			}
			// Admission needs the tool's name, so Spec may run; planning and
			// invoking a rejected tool never may.
			if plans, invokes := spy.plans.Load(), spy.invokes.Load(); plans != 0 || invokes != 0 {
				t.Fatalf("rejected tool Plan/Invoke calls = %d/%d, want 0/0", plans, invokes)
			}
		})
	}
}
