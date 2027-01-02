package golem

// These tests live in package golem so they can replace validateSandbox, the
// one seam between a native session and this host's backend: with it stubbed,
// every native policy constructs on every OS. Tests that need tools built by a
// real native backend use nativePolicyOrSkip instead.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/provider"
)

var (
	seatbeltPolicy = agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}
	bwrapPolicy    = agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap}
)

// stubValidateSandbox makes every policy available for the rest of the test.
func stubValidateSandbox(t *testing.T) {
	t.Helper()
	saved := validateSandbox
	validateSandbox = func(agenttools.SandboxConfig, string) error { return nil }
	t.Cleanup(func() { validateSandbox = saved })
}

// nativePolicyOrSkip returns this OS's native policy when its backend works
// here. GO_LLM_REQUIRE_SEATBELT or GO_LLM_REQUIRE_BWRAP=1 turns an
// unavailable backend into a failure instead of a skip.
func nativePolicyOrSkip(t *testing.T) agenttools.SandboxConfig {
	t.Helper()
	cfg, require := seatbeltPolicy, "GO_LLM_REQUIRE_SEATBELT"
	switch runtime.GOOS {
	case "darwin":
	case "linux":
		cfg, require = bwrapPolicy, "GO_LLM_REQUIRE_BWRAP"
	default:
		t.Skip("no native backend on " + runtime.GOOS)
	}
	if err := agenttools.ValidateSandbox(cfg, t.TempDir()); err != nil {
		if os.Getenv(require) == "1" {
			t.Fatalf("%s=1 but %s is unavailable: %v", require, cfg.Runtime, err)
		}
		t.Skipf("%s unavailable on this host: %v", cfg.Runtime, err)
	}
	return cfg
}

// countingCaller answers every turn and counts how many model calls it got.
type countingCaller struct{ calls atomic.Int32 }

func (c *countingCaller) Chat(_ context.Context, _ provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls.Add(1)
	if err := onToken(provider.ChatResponse{Content: "done"}); err != nil {
		return agent.ModelResult{}, err
	}
	return agent.ModelResult{Response: provider.ChatResponse{Content: "done", Done: true}}, nil
}

// opaqueVerifier is a host verifier: any agent.Verifier but the library slot.
type opaqueVerifier struct{}

func (opaqueVerifier) Verify(context.Context, agent.Approver) (string, error) { return "", nil }

// canonicalDir returns a fresh directory and its canonical spelling, derived
// from the standard library rather than from the code under test.
func canonicalDir(t *testing.T) (dir, canonical string) {
	t.Helper()
	dir = t.TempDir()
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return dir, canonical
}

func mustSlot(t *testing.T, root string, policy agenttools.SandboxConfig) *agenttools.VerifierSlot {
	t.Helper()
	slot, err := agenttools.NewVerifierSlot(root, policy)
	if err != nil {
		t.Fatalf("NewVerifierSlot: %v", err)
	}
	return slot
}

// newNative builds a Trusted runtime over root with the given policy, tools and
// orchestrator options, closing it at cleanup.
func newNative(t *testing.T, root string, policy agenttools.SandboxConfig, caller agent.ModelCaller, tools []agent.Tool, orchOpts ...agent.Option) (*Runtime, error) {
	t.Helper()
	rt, err := New(context.Background(), Options{
		Root:         root,
		Profile:      ProfileTrusted,
		Sandbox:      policy,
		Tools:        tools,
		Orchestrator: agent.New(caller, agent.ContextManager{}, orchOpts...),
	})
	if err == nil {
		t.Cleanup(func() { closeTestRuntime(t, rt) })
	}
	return rt, err
}

// hostExecSet is the library's background exec set over the host backend.
func hostExecSet(t *testing.T, root string, opts agenttools.ExecToolsOptions) []agent.Tool {
	t.Helper()
	mgr := agenttools.NewBackgroundManager()
	t.Cleanup(mgr.Shutdown)
	set, err := agenttools.NewExecToolsWithBackgroundOptions(root, mgr, opts)
	if err != nil {
		t.Fatalf("NewExecToolsWithBackgroundOptions: %v", err)
	}
	return set
}

// nativeExecSet is the same set over a real native backend for policy.
func nativeExecSet(t *testing.T, root string, policy agenttools.SandboxConfig, scratch bool) []agent.Tool {
	t.Helper()
	mgr, err := agenttools.NewSandboxedBackgroundManager(policy)
	if err != nil {
		t.Fatalf("NewSandboxedBackgroundManager: %v", err)
	}
	t.Cleanup(mgr.Shutdown)
	var opts agenttools.ExecToolsOptions
	if scratch {
		opts.Scratch = agenttools.ScratchConfig{Enabled: true}
	}
	set, err := agenttools.NewExecToolsWithBackgroundOptions(root, mgr, opts)
	if err != nil {
		t.Fatalf("NewExecToolsWithBackgroundOptions: %v", err)
	}
	return set
}

func runNative(t *testing.T, rt *Runtime, runID string) ([]Event, error) {
	t.Helper()
	var events []Event
	_, err := rt.Run(context.Background(), Turn{RunID: runID, Message: "go"}, func(e Event) error {
		events = append(events, e)
		return nil
	})
	return events, err
}

var replacePaths = map[string]func(rt *Runtime, caller agent.ModelCaller, tools []agent.Tool) error{
	"Replace": func(rt *Runtime, _ agent.ModelCaller, tools []agent.Tool) error {
		return rt.Replace("", tools)
	},
	"ReplaceConfiguration": func(rt *Runtime, caller agent.ModelCaller, tools []agent.Tool) error {
		return rt.ReplaceConfiguration(context.Background(), Configuration{Tools: tools, Orchestrator: agent.New(caller, agent.ContextManager{})})
	},
}

func TestNativeRequiresTrusted(t *testing.T) {
	var probes atomic.Int32
	saved := validateSandbox
	validateSandbox = func(agenttools.SandboxConfig, string) error { probes.Add(1); return nil }
	t.Cleanup(func() { validateSandbox = saved })

	for _, policy := range []agenttools.SandboxConfig{seatbeltPolicy, bwrapPolicy} {
		_, err := New(context.Background(), Options{
			Root:         t.TempDir(),
			Sandbox:      policy, // Profile is unset: the zero value is Inspect.
			Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
		})
		if !errors.Is(err, ErrProfileIncompatible) {
			t.Fatalf("Inspect + %s = %v, want ErrProfileIncompatible", policy.Runtime, err)
		}
	}
	if n := probes.Load(); n != 0 {
		t.Fatalf("validateSandbox ran %d time(s) for a profile that cannot be native, want 0", n)
	}
}

func TestNativeAdmissionAllPaths(t *testing.T) {
	t.Run("host-bound exec tools", func(t *testing.T) {
		stubValidateSandbox(t)
		dir := t.TempDir()
		_, err := newNative(t, dir, seatbeltPolicy, &countingCaller{}, hostExecSet(t, dir, agenttools.ExecToolsOptions{}))
		if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), `"run_command" is not admitted in a native sandbox session`) {
			t.Fatalf("New = %v, want run_command rejected with ErrProfileIncompatible", err)
		}
		for _, path := range []string{"Replace", "ReplaceConfiguration"} {
			t.Run(path, func(t *testing.T) {
				dir := t.TempDir()
				caller := &countingCaller{}
				rt, err := newNative(t, dir, seatbeltPolicy, caller, nil)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				before := rt.EffectivePermissions().Tools
				err = replacePaths[path](rt, caller, hostExecSet(t, dir, agenttools.ExecToolsOptions{}))
				if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), `"run_command" is not admitted`) {
					t.Fatalf("%s = %v, want run_command rejected with ErrProfileIncompatible", path, err)
				}
				if after := rt.EffectivePermissions().Tools; !slices.Equal(after, before) {
					t.Fatalf("a rejected %s published %+v, want %+v", path, after, before)
				}
			})
		}
	})

	t.Run("opaque read tool", func(t *testing.T) {
		stubValidateSandbox(t)
		_, err := newNative(t, t.TempDir(), seatbeltPolicy, &countingCaller{}, []agent.Tool{&floorStub{name: "lookup", effect: agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}}})
		if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), "is not admitted in a native sandbox session") {
			t.Fatalf("New = %v, want the opaque tool rejected", err)
		}
	})

	t.Run("dispatch child ceiling", func(t *testing.T) {
		stubValidateSandbox(t)
		dir := t.TempDir()
		reads, err := agenttools.NewFileTools(dir)
		if err != nil {
			t.Fatalf("NewFileTools: %v", err)
		}
		d, err := agenttools.NewDispatch(&countingCaller{}, agent.ContextManager{}, append(reads, agenttools.Retrieve{}), agenttools.DispatchLimits{})
		if err != nil {
			t.Fatalf("NewDispatch: %v", err)
		}
		_, err = New(context.Background(), Options{
			Root:          dir,
			Profile:       ProfileTrusted,
			Sandbox:       seatbeltPolicy,
			Tools:         []agent.Tool{d},
			ToolAllowlist: []string{"read_file", "search", "glob", "list", "dispatch"},
			Orchestrator:  agent.New(&countingCaller{}, agent.ContextManager{}),
		})
		if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), `child tool "retrieve" is outside the frozen allowlist`) {
			t.Fatalf("New = %v, want the dispatch child-ceiling rule to report retrieve", err)
		}
	})
}

// TestNativeBackendScratchFrozenAcrossReplacement runs golem's frozen-scratch
// and unwrapped-publication rules against command tools a real native backend
// built, through the real binder. Both native CI jobs select the
// TestNativeBackend prefix with GO_LLM_REQUIRE_SEATBELT or
// GO_LLM_REQUIRE_BWRAP=1, where an unavailable backend fails instead of
// skipping. TestNativeScratchFrozenAtNew pins the same rules on every OS over a
// stubbed binder.
func TestNativeBackendScratchFrozenAcrossReplacement(t *testing.T) {
	policy := nativePolicyOrSkip(t)
	for _, path := range []string{"Replace", "ReplaceConfiguration"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			caller := &countingCaller{}
			// New mounts no command tools, so the frozen scratch identity is none.
			rt, err := newNative(t, dir, policy, caller, nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = replacePaths[path](rt, caller, nativeExecSet(t, dir, policy, true))
			if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), "scratch policy is frozen") {
				t.Fatalf("%s with a scratch set = %v, want the frozen scratch policy to refuse it", path, err)
			}
			// The same set without scratch is admissible, so the refusal was
			// the scratch change alone. It is published unwrapped.
			plain := nativeExecSet(t, dir, policy, false)
			if err := replacePaths[path](rt, caller, plain); err != nil {
				t.Fatalf("%s with the plain native set: %v", path, err)
			}
			rt.mu.Lock()
			published := rt.snap.tools[len(rt.fileTools):]
			rt.mu.Unlock()
			if !slices.Equal(published, plain) {
				t.Fatalf("published %v, want the caller's own tools %v unwrapped", published, plain)
			}
		})
	}

	// A session frozen with scratch refuses command tools without it.
	dir := t.TempDir()
	caller := &countingCaller{}
	rt, err := newNative(t, dir, policy, caller, nativeExecSet(t, dir, policy, true))
	if err != nil {
		t.Fatalf("New with a scratch set: %v", err)
	}
	if err := rt.Replace("", nativeExecSet(t, dir, policy, false)); !errors.Is(err, ErrProfileIncompatible) {
		t.Fatalf("Replace dropping scratch = %v, want ErrProfileIncompatible", err)
	}
	if err := rt.Replace("", nil); err != nil {
		t.Fatalf("Replace unmounting every command tool: %v", err)
	}
}

// stubBinder replaces checkSandboxBindings for the rest of the test: it admits
// every set, records the arguments golem passed, and returns *key.
type stubBinder struct {
	key     string // returned scratch identity
	gotKey  string // last scratchKey argument
	gotRoot string
	gotCfg  agenttools.SandboxConfig
}

func installStubBinder(t *testing.T) *stubBinder {
	t.Helper()
	b := &stubBinder{}
	saved := checkSandboxBindings
	checkSandboxBindings = func(_ []agent.Tool, cfg agenttools.SandboxConfig, root, scratchKey string) (string, error) {
		b.gotKey, b.gotRoot, b.gotCfg = scratchKey, root, cfg
		return b.key, nil
	}
	t.Cleanup(func() { checkSandboxBindings = saved })
	return b
}

// TestNativeScratchFrozenAtNew pins golem's own native rules on every OS, over
// a binder stub: New freezes the scratch identity the binder returns and hands
// it back on every replacement, a replacement whose identity differs (including
// from a frozen "") is refused and publishes nothing, and admitted extras are
// published unwrapped.
func TestNativeScratchFrozenAtNew(t *testing.T) {
	stubValidateSandbox(t)
	for _, path := range []string{"Replace", "ReplaceConfiguration"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct{ frozen, other string }{
				{frozen: "scr:frozen:", other: ""},
				{frozen: "", other: "scr:other:"},
			} {
				dir, root := canonicalDir(t)
				binder := installStubBinder(t)
				binder.key = tc.frozen
				caller := &countingCaller{}
				rt, err := newNative(t, dir, seatbeltPolicy, caller, nil)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if binder.gotKey != "" || binder.gotRoot != root || binder.gotCfg.Runtime != agenttools.SandboxRuntimeSeatbelt {
					t.Fatalf("New passed key %q, root %q, cfg %+v; want \"\", %q, seatbelt", binder.gotKey, binder.gotRoot, binder.gotCfg, root)
				}
				before := rt.EffectivePermissions()

				// A non-nil refused set: publishing it would change the
				// snapshot, so the check below can fail.
				binder.key = tc.other
				refused := &floorStub{name: "refused", effect: agent.Effect{Class: agent.Exec, Approval: agent.ApprovalNever}}
				err = replacePaths[path](rt, caller, []agent.Tool{refused})
				if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), "scratch policy is frozen") {
					t.Fatalf("frozen %q, %s returning %q = %v, want the frozen scratch policy to refuse it", tc.frozen, path, tc.other, err)
				}
				if binder.gotKey != tc.frozen {
					t.Fatalf("%s passed scratch key %q, want the frozen %q", path, binder.gotKey, tc.frozen)
				}
				if after := rt.EffectivePermissions(); !reflect.DeepEqual(after, before) {
					t.Fatalf("a refused %s published %+v, want %+v", path, after, before)
				}

				binder.key = tc.frozen
				opaque := &floorStub{name: "lookup", effect: agent.Effect{Class: agent.Exec, Approval: agent.ApprovalNever}}
				if err := replacePaths[path](rt, caller, []agent.Tool{opaque}); err != nil {
					t.Fatalf("frozen %q, %s returning it: %v", tc.frozen, path, err)
				}
				rt.mu.Lock()
				published := rt.snap.tools[len(rt.fileTools)]
				rt.mu.Unlock()
				if published != agent.Tool(opaque) {
					t.Fatalf("published %T, want the admitted tool itself, unwrapped", published)
				}
			}
		})
	}
}

func TestNativeVerifierBinding(t *testing.T) {
	stubValidateSandbox(t)
	dir, root := canonicalDir(t)
	otherRoot := t.TempDir()
	allowed := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true}

	rejected := []struct {
		name     string
		verifier agent.Verifier
	}{
		{"slot bound to another root", mustSlot(t, otherRoot, seatbeltPolicy)},
		{"slot bound to another policy", mustSlot(t, root, allowed)},
		{"host slot", mustSlot(t, root, agenttools.SandboxConfig{})},
		{"typed-nil slot", (*agenttools.VerifierSlot)(nil)},
		{"opaque verifier", opaqueVerifier{}},
	}
	for _, tc := range rejected {
		t.Run("New/"+tc.name, func(t *testing.T) {
			_, err := newNative(t, dir, seatbeltPolicy, &countingCaller{}, nil, agent.WithVerifier(tc.verifier))
			if !errors.Is(err, ErrProfileIncompatible) {
				t.Fatalf("New = %v, want ErrProfileIncompatible", err)
			}
		})
	}

	t.Run("bound slot", func(t *testing.T) {
		caller := &countingCaller{}
		rt, err := newNative(t, dir, seatbeltPolicy, caller, nil, agent.WithVerifier(mustSlot(t, dir, seatbeltPolicy)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := runNative(t, rt, "bound"); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if n := caller.calls.Load(); n != 1 {
			t.Fatalf("model calls = %d, want 1", n)
		}
	})

	t.Run("swap after admission", func(t *testing.T) {
		caller := &countingCaller{}
		orch := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(mustSlot(t, dir, seatbeltPolicy)))
		rt, err := New(context.Background(), Options{Root: dir, Profile: ProfileTrusted, Sandbox: seatbeltPolicy, Orchestrator: orch})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { closeTestRuntime(t, rt) })
		agent.WithVerifier(mustSlot(t, otherRoot, seatbeltPolicy))(orch)
		events, err := runNative(t, rt, "swapped")
		if !errors.Is(err, ErrProfileIncompatible) {
			t.Fatalf("Run after the swap = %v, want ErrProfileIncompatible", err)
		}
		if got, want := eventTypeNames(events), []string{"run.started", "run.failed"}; !slices.Equal(got, want) {
			t.Fatalf("events = %v, want %v", got, want)
		}
		if n := caller.calls.Load(); n != 0 {
			t.Fatalf("model calls = %d, want 0", n)
		}
	})

	t.Run("ReplaceConfiguration", func(t *testing.T) {
		caller := &countingCaller{}
		rt, err := newNative(t, dir, seatbeltPolicy, caller, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rt.mu.Lock()
		snap := rt.snap
		rt.mu.Unlock()
		before := rt.EffectivePermissions()
		mismatched := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(mustSlot(t, otherRoot, seatbeltPolicy)))
		if err := rt.ReplaceConfiguration(context.Background(), Configuration{Orchestrator: mismatched}); !errors.Is(err, ErrProfileIncompatible) {
			t.Fatalf("ReplaceConfiguration with a mismatched slot = %v, want ErrProfileIncompatible", err)
		}
		rt.mu.Lock()
		unchanged := rt.snap == snap
		rt.mu.Unlock()
		if after := rt.EffectivePermissions(); !unchanged || !reflect.DeepEqual(after, before) {
			t.Fatalf("a refused ReplaceConfiguration published (snapshot unchanged %v): %+v, want %+v", unchanged, after, before)
		}
		bound := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(mustSlot(t, dir, seatbeltPolicy)))
		if err := rt.ReplaceConfiguration(context.Background(), Configuration{Orchestrator: bound}); err != nil {
			t.Fatalf("ReplaceConfiguration with a bound slot: %v", err)
		}
	})

	t.Run("Trusted host keeps any verifier", func(t *testing.T) {
		caller := &countingCaller{}
		rt, err := newNative(t, dir, agenttools.SandboxConfig{}, caller, nil, agent.WithVerifier(opaqueVerifier{}))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := runNative(t, rt, "host"); err != nil {
			t.Fatalf("Run: %v", err)
		}
	})
}

type swappingVerifierCaller struct {
	swap  func()
	calls int
}

func (c *swappingVerifierCaller) Chat(context.Context, provider.ChatRequest, func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls++
	if c.calls == 1 {
		if c.swap != nil {
			c.swap()
		}
		return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID: "write", Type: "function", Function: provider.ToolCallFunction{
				Name: "write_file", Arguments: []byte(`{"path":"fixture.txt","content":"synthetic fixture"}`),
			},
		}}}}, nil
	}
	return agent.ModelResult{Response: provider.ChatResponse{Content: "done", Done: true}}, nil
}

type invokedVerifier struct{ ran bool }

func (v *invokedVerifier) Verify(context.Context, agent.Approver) (string, error) {
	v.ran = true
	return "unexpected host verifier", nil
}

type verifierSwapStore struct{ swap func() }

func (s verifierSwapStore) Load(context.Context, string) (*conversation.Conversation, error) {
	s.swap()
	return nil, conversation.ErrNotFound
}

func (verifierSwapStore) Save(_ context.Context, c conversation.Conversation) (int64, error) {
	return c.Revision + 1, nil
}

type approveVerifierWrite struct{}

func (approveVerifierWrite) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return true, nil
}

func TestNativeVerifierPinnedForWholeTurn(t *testing.T) {
	stubValidateSandbox(t)
	for _, initialNil := range []bool{false, true} {
		for _, swapAt := range []string{"model callback", "session load"} {
			t.Run(fmt.Sprintf("nil=%t/%s", initialNil, swapAt), func(t *testing.T) {
				dir := t.TempDir()
				ws, err := agenttools.NewWorkspace(dir)
				if err != nil {
					t.Fatal(err)
				}
				var initial agent.Verifier
				if !initialNil {
					initial = mustSlot(t, dir, seatbeltPolicy)
				}
				replacement := &invokedVerifier{}
				caller := &swappingVerifierCaller{}
				orch := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(initial))
				swap := func() { agent.WithVerifier(replacement)(orch) }
				opts := Options{
					Root: dir, Profile: ProfileTrusted, Sandbox: seatbeltPolicy, Orchestrator: orch,
					Tools: []agent.Tool{agenttools.NewWriteFile(ws, nil)},
				}
				turn := Turn{RunID: "pinned", Message: "write fixture", Approver: approveVerifierWrite{}}
				if swapAt == "session load" {
					opts.SessionStore = verifierSwapStore{swap: swap}
					turn.ThreadID = "thread"
				} else {
					caller.swap = swap
				}
				rt, err := New(context.Background(), opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { closeTestRuntime(t, rt) })
				if _, err := rt.Run(context.Background(), turn, func(Event) error { return nil }); err != nil {
					t.Fatal(err)
				}
				if replacement.ran {
					t.Error("a verifier installed after validation ran in the active turn")
				}
				if data, err := os.ReadFile(filepath.Join(dir, "fixture.txt")); err != nil || string(data) != "synthetic fixture" {
					t.Fatalf("admitted write = %q, %v", data, err)
				}
				if _, err := runNative(t, rt, "next"); !errors.Is(err, ErrProfileIncompatible) {
					t.Fatalf("next turn accepted the replacement: %v", err)
				}
				if caller.calls != 2 {
					t.Fatalf("model calls = %d, want 2 from the first turn only", caller.calls)
				}
			})
		}
	}
}

func TestNativePermissionsCopy(t *testing.T) {
	stubValidateSandbox(t)
	const (
		seatbeltProfile = "deny-default profile with reviewed system reads, the approved program's linked libraries, allowed workspace and private temp"
		seatbeltRoots   = "deny-default profile with reviewed system reads, declared read-only roots, the approved program's linked libraries, allowed workspace and private temp"
		noQuota         = "no memory/CPU quota"
		netAllowed      = "networking explicitly allowed by policy; filesystem limits remain"
		bwrapMounts     = "reviewed read-only system mounts, workspace/snapshot and private temp"
		bwrapRoots      = "reviewed read-only system mounts, declared read-only roots, workspace/snapshot and private temp"
		rootSockets     = "pathname Unix sockets reachable inside the shared workspace or a declared read-only root remain a channel"
		bwrapCaps       = "all capabilities dropped by the backend"
		bwrapMemory     = "RLIMIT_AS per-process virtual address space plus separate private tmpfs quotas; not aggregate process-tree memory"
	)
	tests := []struct {
		name   string
		policy agenttools.SandboxConfig
		want   CommandPermissions
	}{
		{"host", agenttools.SandboxConfig{}, CommandPermissions{
			Runtime: "host", Network: "unrestricted", Warning: "unsandboxed; runs with the host user's filesystem and network authority",
		}},
		{"seatbelt denied", seatbeltPolicy, CommandPermissions{Runtime: "seatbelt", Network: "denied", Limits: []string{
			seatbeltProfile, "network operations denied", noQuota,
		}}},
		{"seatbelt allowed", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true}, CommandPermissions{
			Runtime: "seatbelt", Network: "allowed", Limits: []string{seatbeltProfile, netAllowed, noQuota},
		}},
		// #722: a declared root or developer directory names the roots in the
		// first limit; either alone is enough.
		{"seatbelt denied with a root", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{"/opt/tools"}}, CommandPermissions{
			Runtime: "seatbelt", Network: "denied", Limits: []string{seatbeltRoots, "network operations denied", noQuota},
			ReadOnlyRoots: []string{"/opt/tools"},
		}},
		{"seatbelt allowed with a developer directory", agenttools.SandboxConfig{
			Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true, DeveloperDirectory: "/Library/Developer/CommandLineTools",
		}, CommandPermissions{
			Runtime: "seatbelt", Network: "allowed", Limits: []string{seatbeltRoots, netAllowed, noQuota},
			DeveloperDirectory: "/Library/Developer/CommandLineTools",
			Env:                []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "PYTHONDONTWRITEBYTECODE=1"},
		}},
		{"bwrap denied", bwrapPolicy, CommandPermissions{Runtime: "bwrap", Network: "ip-denied", Limits: []string{
			"IP network namespace isolated",
			"pathname Unix sockets reachable inside the shared workspace remain a channel",
			bwrapMounts, bwrapCaps,
		}}},
		{"bwrap allowed", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true}, CommandPermissions{
			Runtime: "bwrap", Network: "allowed", Limits: []string{netAllowed, bwrapMounts, bwrapCaps},
		}},
		{"bwrap denied with memory cap", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, MemoryCapMB: 512}, CommandPermissions{
			Runtime: "bwrap", Network: "ip-denied", Limits: []string{
				"IP network namespace isolated",
				"pathname Unix sockets reachable inside the shared workspace remain a channel",
				bwrapMounts, bwrapCaps, bwrapMemory,
			},
		}},
		{"bwrap allowed with memory cap", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true, MemoryCapMB: 512}, CommandPermissions{
			Runtime: "bwrap", Network: "allowed", Limits: []string{netAllowed, bwrapMounts, bwrapCaps, bwrapMemory},
		}},
		{"bwrap denied with a root", agenttools.SandboxConfig{
			Runtime:       agenttools.SandboxRuntimeBwrap,
			ReadOnlyRoots: []string{"/usr/local/go"},
			Env:           []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}},
			TempEnv:       []string{"GOCACHE"},
		}, CommandPermissions{
			Runtime: "bwrap", Network: "ip-denied", Limits: []string{
				"IP network namespace isolated",
				rootSockets,
				bwrapRoots, bwrapCaps,
			},
			ReadOnlyRoots: []string{"/usr/local/go"},
			Env:           []string{"GOCACHE=<private temp>/gocache", "GOPROXY=off"},
		}},
		{"bwrap allowed with a root", agenttools.SandboxConfig{
			Runtime:       agenttools.SandboxRuntimeBwrap,
			AllowNetwork:  true,
			ReadOnlyRoots: []string{"/usr/local/go"},
		}, CommandPermissions{
			Runtime:       "bwrap",
			Network:       "allowed",
			Limits:        []string{netAllowed, bwrapRoots, bwrapCaps},
			ReadOnlyRoots: []string{"/usr/local/go"},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := newNative(t, t.TempDir(), tc.policy, &countingCaller{}, nil)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := rt.EffectivePermissions().Command; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Command =\n%#v\nwant\n%#v", got, tc.want)
			}
		})
	}
}

func TestVerificationState(t *testing.T) {
	dir, root := canonicalDir(t)
	disabled := mustSlot(t, dir, agenttools.SandboxConfig{})
	disabled.Disable("verification disabled: test")
	armed := mustSlot(t, dir, agenttools.SandboxConfig{})
	ws, err := agenttools.NewWorkspace(dir)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	cmd, err := agenttools.NewVerifyCommand(ws, []string{"go", "version"}, "", time.Minute)
	if err != nil {
		t.Fatalf("NewVerifyCommand: %v", err)
	}
	if err := armed.Set(cmd); err != nil {
		t.Fatalf("Set: %v", err)
	}

	tests := []struct {
		name     string
		profile  Profile
		policy   agenttools.SandboxConfig
		verifier agent.Verifier // nil: none installed
		want     Verification
	}{
		{"none", ProfileTrusted, agenttools.SandboxConfig{}, nil, Verification{State: "none"}},
		{"absent", ProfileTrusted, agenttools.SandboxConfig{}, mustSlot(t, dir, agenttools.SandboxConfig{}), Verification{State: "absent", Target: root}},
		{"disabled", ProfileTrusted, agenttools.SandboxConfig{}, disabled, Verification{State: "disabled", Target: root}},
		{"armed", ProfileTrusted, agenttools.SandboxConfig{}, armed, Verification{State: "armed", Target: root}},
		{"host-verifier", ProfileTrusted, agenttools.SandboxConfig{}, opaqueVerifier{}, Verification{State: "host-verifier"}},
		{"native absent", ProfileTrusted, seatbeltPolicy, mustSlot(t, dir, seatbeltPolicy), Verification{State: "absent", Target: root}},
		// Inspect has no post-write verification, whatever is installed.
		{"inspect with an armed slot", ProfileInspect, agenttools.SandboxConfig{}, armed, Verification{State: "none"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stubValidateSandbox(t)
			var opts []agent.Option
			if tc.verifier != nil {
				opts = append(opts, agent.WithVerifier(tc.verifier))
			}
			rt, err := New(context.Background(), Options{
				Root:         dir,
				Profile:      tc.profile,
				Sandbox:      tc.policy,
				Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}, opts...),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { closeTestRuntime(t, rt) })
			if got := rt.EffectivePermissions().Verification; got != tc.want {
				t.Fatalf("Verification = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestEffectivePermissionsScratch(t *testing.T) {
	dir := t.TempDir()
	scratchOn := agenttools.ExecToolsOptions{Scratch: agenttools.ScratchConfig{Enabled: true}}
	withScratch := func() []agent.Tool { return hostExecSet(t, dir, scratchOn) }
	without := func(set []agent.Tool, name string) []agent.Tool {
		return slices.DeleteFunc(set, func(tool agent.Tool) bool { return tool.Spec().Name == name })
	}
	named := func(set []agent.Tool, name string) agent.Tool {
		return set[slices.IndexFunc(set, func(tool agent.Tool) bool { return tool.Spec().Name == name })]
	}
	tests := []struct {
		name  string
		tools []agent.Tool
		want  bool
	}{
		{"no command tools", nil, false},
		{"command tools without scratch", hostExecSet(t, dir, agenttools.ExecToolsOptions{}), false},
		{"command tools with scratch", withScratch(), true},
		// The command tools decide, not the query tool: scratch_changes may be
		// left out, and one from another set says nothing about these commands.
		{"scratch command tools without scratch_changes", without(withScratch(), "scratch_changes"), true},
		{"plain command tools beside another set's scratch_changes", append(hostExecSet(t, dir, agenttools.ExecToolsOptions{}), named(withScratch(), "scratch_changes")), false},
		// One command tool on the live workspace makes it false.
		{"scratch run_command beside a plain start_command", []agent.Tool{named(withScratch(), "run_command"), named(hostExecSet(t, dir, agenttools.ExecToolsOptions{}), "start_command")}, false},
		{"opaque tool named run_command", []agent.Tool{&floorStub{name: "run_command", effect: agent.Effect{Class: agent.Exec}}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := New(context.Background(), Options{
				Root:         dir,
				Profile:      ProfileTrusted,
				Tools:        tc.tools,
				Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			t.Cleanup(func() { closeTestRuntime(t, rt) })
			if got := rt.EffectivePermissions().Scratch; got != tc.want {
				t.Fatalf("Scratch = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNativeConstructionFailsClosed(t *testing.T) {
	saved := validateSandbox
	validateSandbox = func(agenttools.SandboxConfig, string) error {
		return fmt.Errorf("probe refused: %w", agenttools.ErrSandboxPolicy)
	}
	t.Cleanup(func() { validateSandbox = saved })
	// No Orchestrator: bootstrap would load the missing config and fail with a
	// config error, so ErrSandboxPolicy proves validation ran first.
	_, err := New(context.Background(), Options{
		Root:       t.TempDir(),
		Profile:    ProfileTrusted,
		Sandbox:    seatbeltPolicy,
		ConfigPath: filepath.Join(t.TempDir(), "missing-models.json"),
	})
	if !errors.Is(err, agenttools.ErrSandboxPolicy) {
		t.Fatalf("New = %v, want ErrSandboxPolicy (not a config error)", err)
	}
}

// newStrictNative is New over a fresh root with policy and StrictApproval set
// to strict, closing the runtime at cleanup.
func newStrictNative(t *testing.T, policy agenttools.SandboxConfig, strict bool) (*Runtime, error) {
	t.Helper()
	rt, err := New(context.Background(), Options{
		Root:           t.TempDir(),
		Profile:        ProfileTrusted,
		Sandbox:        policy,
		StrictApproval: strict,
		Orchestrator:   agent.New(&countingCaller{}, agent.ContextManager{}),
	})
	if err == nil {
		t.Cleanup(func() { closeTestRuntime(t, rt) })
	}
	return rt, err
}

// TestStrictStartupValidatesDeniedVariant pins #584's start check: with
// StrictApproval, a native policy that allows network also validates its
// network-denied copy, so a host that cannot run that copy refuses the
// session instead of failing at the first narrowed command. Every probe after
// the session's own fails here.
func TestStrictStartupValidatesDeniedVariant(t *testing.T) {
	refused := fmt.Errorf("denied probe refused: %w", agenttools.ErrSandboxPolicy)
	seatbeltNet := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true}
	bwrapNet := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true, MemoryCapMB: 512, DropCaps: []string{"NET_RAW"}}
	bwrapDenied := bwrapNet
	bwrapDenied.AllowNetwork = false
	for _, tc := range []struct {
		name   string
		policy agenttools.SandboxConfig
		strict bool
		probes []agenttools.SandboxConfig
	}{
		{"strict seatbelt allowed", seatbeltNet, true, []agenttools.SandboxConfig{seatbeltNet, seatbeltPolicy}},
		{"strict bwrap allowed", bwrapNet, true, []agenttools.SandboxConfig{bwrapNet, bwrapDenied}},
		{"seatbelt allowed", seatbeltNet, false, []agenttools.SandboxConfig{seatbeltNet}},
		{"bwrap allowed", bwrapNet, false, []agenttools.SandboxConfig{bwrapNet}},
		{"strict seatbelt denied", seatbeltPolicy, true, []agenttools.SandboxConfig{seatbeltPolicy}},
		{"strict bwrap denied", bwrapPolicy, true, []agenttools.SandboxConfig{bwrapPolicy}},
		{"strict host", agenttools.SandboxConfig{}, true, []agenttools.SandboxConfig{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes []agenttools.SandboxConfig
			saved := validateSandbox
			validateSandbox = func(cfg agenttools.SandboxConfig, _ string) error {
				probes = append(probes, cfg)
				if len(probes) > 1 {
					return refused
				}
				return nil
			}
			t.Cleanup(func() { validateSandbox = saved })
			_, err := newStrictNative(t, tc.policy, tc.strict)
			if !reflect.DeepEqual(probes, tc.probes) {
				t.Errorf("probes = %+v, want %+v", probes, tc.probes)
			}
			if refuses := len(tc.probes) > 1; refuses != errors.Is(err, refused) || (!refuses && err != nil) {
				t.Fatalf("New = %v, want refused %v", err, refuses)
			}
		})
	}
}

// TestCommandPermissionsStrictLine pins the narrowing limit (#584): strict
// approval adds it after a native network-allowed policy's limits, and on
// bwrap also adds the pathname-socket limit after it (the network-allowed row
// does not list it), because the denied copy keeps that channel. Host, a network-denied policy and strict off add
// nothing; TestNativePermissionsCopy pins the strict-off values.
func TestCommandPermissionsStrictLine(t *testing.T) {
	stubValidateSandbox(t)
	const (
		strictLine  = "strict approval denies network to commands once a conversation is exposed"
		unixSockets = "pathname Unix sockets reachable inside the shared workspace remain a channel"
		rootSockets = "pathname Unix sockets reachable inside the shared workspace or a declared read-only root remain a channel"
	)
	for _, tc := range []struct {
		name   string
		policy agenttools.SandboxConfig
		extra  []string
	}{
		{"host", agenttools.SandboxConfig{}, nil},
		{"seatbelt denied", seatbeltPolicy, nil},
		{"bwrap denied", bwrapPolicy, nil},
		{"seatbelt allowed", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true}, []string{strictLine}},
		{"bwrap allowed", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true}, []string{strictLine, unixSockets}},
		{"bwrap allowed with memory cap", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true, MemoryCapMB: 512}, []string{strictLine, unixSockets}},
		{"bwrap allowed with a root", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true, ReadOnlyRoots: []string{"/usr/local/go"}}, []string{strictLine, rootSockets}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := func(strict bool) CommandPermissions {
				t.Helper()
				rt, err := newStrictNative(t, tc.policy, strict)
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				return rt.EffectivePermissions().Command
			}
			off, on := command(false), command(true)
			want := off
			want.Limits = append(slices.Clone(off.Limits), tc.extra...)
			if !reflect.DeepEqual(on, want) {
				t.Fatalf("strict Command =\n%#v\nwant\n%#v", on, want)
			}
		})
	}
}

// TestSeatbeltSessionBindsCanonicalRootSpelling needs a case-insensitive
// filesystem: a differently cased root resolves to the same directory, but
// native tools and the verifier slot carry the workspace's own spelling, so the
// session must bind to that. The darwin Seatbelt CI job selects it with
// GO_LLM_REQUIRE_SEATBELT=1, where a case-sensitive filesystem fails instead of
// skipping. On a case-sensitive filesystem (Linux) both spellings always agree,
// so the rule cannot be observed there.
func TestSeatbeltSessionBindsCanonicalRootSpelling(t *testing.T) {
	stubValidateSandbox(t)
	dir, canonical := canonicalDir(t)
	alias := strings.ToUpper(canonical)
	if _, err := os.Stat(alias); alias == canonical || err != nil {
		if os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1" {
			t.Fatalf("GO_LLM_REQUIRE_SEATBELT=1 but %q does not resolve: the filesystem is case-sensitive", alias)
		}
		t.Skip("needs a case-insensitive filesystem")
	}
	rt, err := newNative(t, alias, seatbeltPolicy, &countingCaller{}, nil, agent.WithVerifier(mustSlot(t, dir, seatbeltPolicy)))
	if err != nil {
		t.Fatalf("New over %q: %v", alias, err)
	}
	if got := rt.EffectivePermissions().Root; got != canonical {
		t.Fatalf("Root = %q, want %q", got, canonical)
	}
}

// TestRuntimeSandboxInputMutation: New keeps its own copy of the caller's
// policy, so mutating Options.Sandbox's slices afterwards reaches neither the
// frozen policy nor EffectivePermissions.
func TestRuntimeSandboxInputMutation(t *testing.T) {
	stubValidateSandbox(t)
	policy := agenttools.SandboxConfig{
		Runtime:            agenttools.SandboxRuntimeSeatbelt,
		DropCaps:           []string{"ALL"},
		ReadOnlyRoots:      []string{"/opt/toolchain"},
		DeveloperDirectory: "/Library/Developer/CommandLineTools",
		Env:                []agenttools.SandboxEnv{{Name: "GOMODCACHE", Value: "/opt/toolchain/mod"}},
		TempEnv:            []string{"GOCACHE"},
	}
	want := policy.Clone()
	rt, err := newNative(t, t.TempDir(), policy, &countingCaller{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	before := rt.EffectivePermissions()
	// The comparison below bites only if the projection carries every
	// toolchain field the mutation reaches.
	if c := before.Command; !slices.Equal(c.ReadOnlyRoots, []string{"/opt/toolchain"}) || c.DeveloperDirectory != policy.DeveloperDirectory ||
		!slices.Contains(c.Env, "GOMODCACHE=/opt/toolchain/mod") || !slices.Contains(c.Env, "GOCACHE=<private temp>/gocache") {
		t.Fatalf("EffectivePermissions().Command = %+v, want the policy's roots, developer directory and Env", c)
	}

	policy.DropCaps[0] = "NONE"
	policy.ReadOnlyRoots[0] = "/Users/victim"
	policy.Env[0].Value = "/Users/victim/mod"
	policy.TempEnv[0] = "HOME"

	if !reflect.DeepEqual(rt.sandbox, want) {
		t.Fatalf("frozen policy followed the caller's mutation: %+v, want %+v", rt.sandbox, want)
	}
	if after := rt.EffectivePermissions(); !reflect.DeepEqual(after, before) {
		t.Fatalf("EffectivePermissions changed after the caller mutated its policy:\n%+v\nwant\n%+v", after, before)
	}
}

// TestEffectivePermissionsToolchainDeepCopy: the projection reports the
// declared roots sorted and deduplicated as the backend normalizes them, the
// developer directory, and Env as SandboxConfig.EffectiveEnv("<private
// temp>") with the three developer-directory settings; every returned slice
// is the caller's own, so mutating one reaches neither the runtime nor the
// next snapshot.
func TestEffectivePermissionsToolchainDeepCopy(t *testing.T) {
	stubValidateSandbox(t)
	policy := agenttools.SandboxConfig{
		Runtime:            agenttools.SandboxRuntimeSeatbelt,
		ReadOnlyRoots:      []string{"/opt/b", "/opt/a", "/opt/b"},
		DeveloperDirectory: "/Library/Developer/CommandLineTools",
		Env:                []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}, {Name: "GOMODCACHE", Value: "/opt/a/mod"}},
		TempEnv:            []string{"GOCACHE"},
	}
	rt, err := newNative(t, t.TempDir(), policy, &countingCaller{}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	wantRoots := []string{"/opt/a", "/opt/b"}
	// Spelled out, so the expectation is not read back from the code under
	// test; the EffectiveEnv comparison below ties the two together.
	wantEnv := []string{
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GOCACHE=<private temp>/gocache",
		"GOMODCACHE=/opt/a/mod", "GOPROXY=off", "PYTHONDONTWRITEBYTECODE=1",
	}
	if got := policy.EffectiveEnv("<private temp>"); !slices.Equal(got, wantEnv) {
		t.Fatalf("EffectiveEnv = %q, want %q", got, wantEnv)
	}
	check := func(label string, c CommandPermissions) {
		t.Helper()
		if !slices.Equal(c.ReadOnlyRoots, wantRoots) || c.DeveloperDirectory != policy.DeveloperDirectory || !slices.Equal(c.Env, wantEnv) {
			t.Fatalf("%s: Command = %+v, want roots %q, developer directory %q, Env %q", label, c, wantRoots, policy.DeveloperDirectory, wantEnv)
		}
	}
	first := rt.EffectivePermissions().Command
	check("first snapshot", first)
	for i := range first.ReadOnlyRoots {
		first.ReadOnlyRoots[i] = "/Users/victim"
	}
	for i := range first.Env {
		first.Env[i] = "HOME=/Users/victim"
	}
	check("after mutating the first snapshot", rt.EffectivePermissions().Command)
	if !slices.Equal(rt.sandbox.ReadOnlyRoots, policy.ReadOnlyRoots) {
		t.Fatalf("frozen roots = %q, want %q", rt.sandbox.ReadOnlyRoots, policy.ReadOnlyRoots)
	}

	// Inspect runs no commands, so it reports no toolchain.
	inspect := commandPermissions(ProfileInspect, policy, false)
	if inspect.ReadOnlyRoots != nil || inspect.DeveloperDirectory != "" || inspect.Env != nil {
		t.Fatalf("Inspect Command = %+v, want no toolchain fields", inspect)
	}
}

type stubSandboxedMCPTool struct {
	name    string
	root    string
	policy  agenttools.SandboxConfig
	effects atomic.Int32
	plans   atomic.Int32
	invokes atomic.Int32
}

func (s *stubSandboxedMCPTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: s.name, Parameters: json.RawMessage(`{"type":"object"}`)}
}

func (s *stubSandboxedMCPTool) Origin() agent.Origin { return agent.OriginForeign }

func (s *stubSandboxedMCPTool) Effect() agent.Effect {
	s.effects.Add(1)
	return agent.Effect{
		Class:    agent.Read | agent.Write | agent.Exec | agent.Network,
		Approval: agent.ApprovalAlways,
	}
}

func (s *stubSandboxedMCPTool) Plan(context.Context, json.RawMessage) (agent.ToolPlan, error) {
	s.plans.Add(1)
	return agent.ToolPlan{Effect: s.Effect(), Preview: "mcp preview"}, nil
}

func (s *stubSandboxedMCPTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	s.invokes.Add(1)
	return agent.ToolResult{Content: "mcp-ok"}, nil
}

type stubOpaqueToolWrap struct{ agent.Tool }

// TestNativeSandboxedMCPAdmission verifies golem's portable native MCP
// admission invariants on every OS: strictApproval is frozen before initial
// admission, verified sandboxed MCP tools compose with a single
// CheckSandboxBindings call over remaining extras, ApprovalAlways/OriginForeign
// and Turn.ReadOnly exclusion hold, and mismatched policies, opaque wrappers,
// ScopeGuard, and StrictApproval+AllowNetwork are rejected across New,
// Replace, and ReplaceConfiguration without touching Effect/Plan/Invoke.
func TestNativeSandboxedMCPAdmission(t *testing.T) {
	// containment: MCP-SANDBOX-ADMISSION
	stubValidateSandbox(t)
	savedIsSandboxed := isSandboxedTool
	isSandboxedTool = func(tool agent.Tool, cfg agenttools.SandboxConfig, root string) bool {
		st, ok := tool.(*stubSandboxedMCPTool)
		if !ok || st == nil || root == "" || st.root != root {
			return false
		}
		if agenttools.SandboxPolicyEqual(cfg, agenttools.SandboxConfig{}) ||
			agenttools.SandboxPolicyEqual(st.policy, agenttools.SandboxConfig{}) {
			return false
		}
		return agenttools.SandboxPolicyEqual(st.policy, cfg)
	}
	t.Cleanup(func() { isSandboxedTool = savedIsSandboxed })

	for _, basePolicy := range []agenttools.SandboxConfig{seatbeltPolicy, bwrapPolicy} {
		t.Run(string(basePolicy.Runtime), func(t *testing.T) {
			dir, root := canonicalDir(t)
			ws, err := agenttools.NewWorkspace(root)
			if err != nil {
				t.Fatalf("NewWorkspace: %v", err)
			}
			writes := agenttools.NewMutatingTools(ws, nil)

			var bindCalls atomic.Int32
			var gotRemaining [][]string
			realBinder := checkSandboxBindings
			checkSandboxBindings = func(tools []agent.Tool, cfg agenttools.SandboxConfig, r, scratchKey string) (string, error) {
				bindCalls.Add(1)
				names := make([]string, len(tools))
				for i, tl := range tools {
					names[i] = tl.Spec().Name
				}
				gotRemaining = append(gotRemaining, names)
				return realBinder(tools, cfg, r, scratchKey)
			}
			t.Cleanup(func() { checkSandboxBindings = realBinder })

			mcpA := &stubSandboxedMCPTool{name: "mcp__fs__read", root: root, policy: basePolicy}
			mcpB := &stubSandboxedMCPTool{name: "mcp__fs__list", root: root, policy: basePolicy}
			mixed := []agent.Tool{writes[0], mcpA, writes[1], mcpB}

			rt, err := New(context.Background(), Options{
				Root:           dir,
				Profile:        ProfileTrusted,
				Sandbox:        basePolicy,
				StrictApproval: true, // allowed when AllowNetwork is false
				Tools:          mixed,
				Orchestrator:   agent.New(&countingCaller{}, agent.ContextManager{}),
			})
			if err != nil {
				t.Fatalf("New(mixed native + sandboxed MCP): %v", err)
			}
			t.Cleanup(func() { closeTestRuntime(t, rt) })

			if n := bindCalls.Load(); n != 1 {
				t.Fatalf("CheckSandboxBindings calls = %d, want exactly 1", n)
			}
			if want := []string{"write_file", "edit_file"}; !slices.Equal(gotRemaining[0], want) {
				t.Fatalf("CheckSandboxBindings received %q, want only non-MCP extras %q", gotRemaining[0], want)
			}

			// Verify unwrapped publication, ApprovalAlways, OriginForeign, and ReadOnlyTurnTools exclusion.
			rt.mu.Lock()
			published := slices.Clone(rt.snap.tools[len(rt.fileTools):])
			rt.mu.Unlock()
			if published[1] != agent.Tool(mcpA) || published[3] != agent.Tool(mcpB) {
				t.Fatalf("published tools wrapped sandboxed MCP adapters: %v", published)
			}
			if ot, ok := published[1].(agent.OriginTool); !ok || ot.Origin() != agent.OriginForeign {
				t.Fatalf("published MCP Origin = %v (ok=%t), want OriginForeign", ot, ok)
			}
			for _, tp := range rt.EffectivePermissions().Tools {
				if strings.HasPrefix(tp.Name, "mcp__") && (tp.Approval != agent.ApprovalAlways || tp.Provenance != ProvenanceHostExtension) {
					t.Fatalf("permission %+v, want ApprovalAlways and ProvenanceHostExtension", tp)
				}
			}
			for _, ro := range rt.ReadOnlyTurnTools() {
				if strings.HasPrefix(ro.Spec().Name, "mcp__") {
					t.Fatalf("ReadOnlyTurnTools retained %q", ro.Spec().Name)
				}
			}

			// Refusal cases across New, Replace, and ReplaceConfiguration.
			allowedPolicy := basePolicy
			allowedPolicy.AllowNetwork = true
			_, otherRoot := canonicalDir(t)

			refused := []struct {
				name string
				make func() *stubSandboxedMCPTool
				wrap func(agent.Tool) agent.Tool
			}{
				{
					name: "host policy MCP",
					make: func() *stubSandboxedMCPTool {
						return &stubSandboxedMCPTool{name: "mcp__host__read", root: root, policy: agenttools.SandboxConfig{}}
					},
				},
				{
					name: "mismatched network policy MCP",
					make: func() *stubSandboxedMCPTool {
						return &stubSandboxedMCPTool{name: "mcp__net__read", root: root, policy: allowedPolicy}
					},
				},
				{
					name: "mismatched root MCP",
					make: func() *stubSandboxedMCPTool {
						return &stubSandboxedMCPTool{name: "mcp__other__read", root: otherRoot, policy: basePolicy}
					},
				},
				{
					name: "opaque struct wrapper",
					make: func() *stubSandboxedMCPTool {
						return &stubSandboxedMCPTool{name: "mcp__wrap__read", root: root, policy: basePolicy}
					},
					wrap: func(tl agent.Tool) agent.Tool { return stubOpaqueToolWrap{Tool: tl} },
				},
				{
					name: "floorWrap wrapper",
					make: func() *stubSandboxedMCPTool {
						return &stubSandboxedMCPTool{name: "mcp__floor__read", root: root, policy: basePolicy}
					},
					wrap: floorWrap,
				},
			}
			for _, tc := range refused {
				t.Run("refuse/"+tc.name, func(t *testing.T) {
					checkNoSideEffects := func(st *stubSandboxedMCPTool) {
						t.Helper()
						if st.effects.Load() != 0 || st.plans.Load() != 0 || st.invokes.Load() != 0 {
							t.Fatalf("rejected tool had Effect=%d Plan=%d Invoke=%d, want 0",
								st.effects.Load(), st.plans.Load(), st.invokes.Load())
						}
					}
					stNew := tc.make()
					var candNew agent.Tool = stNew
					if tc.wrap != nil {
						candNew = tc.wrap(stNew)
					}
					if _, err := newNative(t, dir, basePolicy, &countingCaller{}, []agent.Tool{candNew}); !errors.Is(err, ErrProfileIncompatible) {
						t.Fatalf("New(%s) = %v, want ErrProfileIncompatible", tc.name, err)
					}
					checkNoSideEffects(stNew)

					for _, path := range []string{"Replace", "ReplaceConfiguration"} {
						before := rt.EffectivePermissions().Tools
						stRep := tc.make()
						var candRep agent.Tool = stRep
						if tc.wrap != nil {
							candRep = tc.wrap(stRep)
						}
						if err := replacePaths[path](rt, &countingCaller{}, []agent.Tool{candRep}); !errors.Is(err, ErrProfileIncompatible) {
							t.Fatalf("%s(%s) = %v, want ErrProfileIncompatible", path, tc.name, err)
						}
						checkNoSideEffects(stRep)
						if after := rt.EffectivePermissions().Tools; !slices.Equal(after, before) {
							t.Fatalf("rejected %s(%s) altered snapshot", path, tc.name)
						}
					}
				})
			}

			// ScopeGuard refusal across New, Replace, and ReplaceConfiguration (before bootstrap).
			guard := func(string, bool) error { return nil }
			stGuardNew := &stubSandboxedMCPTool{name: "mcp__fs__guarded", root: root, policy: basePolicy}
			_, err = New(context.Background(), Options{
				Root:       dir,
				Profile:    ProfileTrusted,
				Sandbox:    basePolicy,
				ScopeGuard: guard,
				Tools:      []agent.Tool{stGuardNew},
				ConfigPath: filepath.Join(t.TempDir(), "missing-models.json"),
			})
			if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), "ScopeGuard") {
				t.Fatalf("New(ScopeGuard + sandboxed MCP) = %v, want ErrProfileIncompatible before bootstrap", err)
			}
			if stGuardNew.effects.Load() != 0 {
				t.Fatalf("Effect called %d times on ScopeGuard-rejected MCP tool", stGuardNew.effects.Load())
			}
			guardedRT, err := New(context.Background(), Options{
				Root:         dir,
				Profile:      ProfileTrusted,
				Sandbox:      basePolicy,
				ScopeGuard:   guard,
				Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
			})
			if err != nil {
				t.Fatalf("New(ScopeGuard without MCP): %v", err)
			}
			t.Cleanup(func() { closeTestRuntime(t, guardedRT) })
			for _, path := range []string{"Replace", "ReplaceConfiguration"} {
				stRep := &stubSandboxedMCPTool{name: "mcp__fs__guarded", root: root, policy: basePolicy}
				if err := replacePaths[path](guardedRT, &countingCaller{}, []agent.Tool{stRep}); !errors.Is(err, ErrProfileIncompatible) {
					t.Fatalf("%s(ScopeGuard + sandboxed MCP) = %v, want ErrProfileIncompatible", path, err)
				}
				if stRep.effects.Load() != 0 {
					t.Fatalf("%s called Effect on ScopeGuard-rejected MCP tool", path)
				}
			}

			// StrictApproval + AllowNetwork refusal across New (proving strictApproval
			// is frozen before initial admitTools and before bootstrap), Replace, and
			// ReplaceConfiguration.
			stStrictNew := &stubSandboxedMCPTool{name: "mcp__fs__net", root: root, policy: allowedPolicy}
			_, err = New(context.Background(), Options{
				Root:           dir,
				Profile:        ProfileTrusted,
				Sandbox:        allowedPolicy,
				StrictApproval: true,
				Tools:          []agent.Tool{stStrictNew},
				ConfigPath:     filepath.Join(t.TempDir(), "missing-models.json"),
			})
			if !errors.Is(err, ErrProfileIncompatible) || !strings.Contains(err.Error(), "strict approval") {
				t.Fatalf("New(StrictApproval + AllowNetwork + sandboxed MCP) = %v, want ErrProfileIncompatible before bootstrap", err)
			}
			if stStrictNew.effects.Load() != 0 {
				t.Fatalf("Effect called %d times on strict-rejected MCP tool", stStrictNew.effects.Load())
			}
			strictAllowedRT, err := New(context.Background(), Options{
				Root:           dir,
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
				stRep := &stubSandboxedMCPTool{name: "mcp__fs__net", root: root, policy: allowedPolicy}
				if err := replacePaths[path](strictAllowedRT, &countingCaller{}, []agent.Tool{stRep}); !errors.Is(err, ErrProfileIncompatible) {
					t.Fatalf("%s(StrictApproval + AllowNetwork + sandboxed MCP) = %v, want ErrProfileIncompatible", path, err)
				}
				if stRep.effects.Load() != 0 {
					t.Fatalf("%s called Effect on strict-rejected MCP tool", path)
				}
			}

			// Positive control: StrictApproval=false + AllowNetwork=true admits sandboxed MCP.
			nonStrictAllowedRT, err := New(context.Background(), Options{
				Root:         dir,
				Profile:      ProfileTrusted,
				Sandbox:      allowedPolicy,
				Tools:        []agent.Tool{&stubSandboxedMCPTool{name: "mcp__fs__net", root: root, policy: allowedPolicy}},
				Orchestrator: agent.New(&countingCaller{}, agent.ContextManager{}),
			})
			if err != nil {
				t.Fatalf("New(StrictApproval=false + AllowNetwork + sandboxed MCP): %v", err)
			}
			closeTestRuntime(t, nonStrictAllowedRT)
		})
	}
}
