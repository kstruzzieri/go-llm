package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

// narrowRaw is the command every narrowing test plans; it never spawns.
const narrowRaw = `{"argv":["go","version"]}`

// seatbeltNet is a native policy that allows network, with the other fields
// set so a test can see the denied copy keep them.
var seatbeltNet = SandboxConfig{
	Runtime: SandboxRuntimeSeatbelt, AllowNetwork: true, MemoryCapMB: 512, DropCaps: []string{"NET_RAW"},
}

// variantRunner records the policy of the backend it was bound into and
// counts its runs; it never spawns. fail, when set, ends each run the way a
// launched command can: "timeout", "canceled" or "failed".
type variantRunner struct {
	cfg   SandboxConfig
	calls atomic.Int32
	fail  string
}

func (r *variantRunner) Run(context.Context, execSpec) (execResult, error) {
	r.calls.Add(1)
	switch r.fail {
	case "timeout":
		return execResult{TimedOut: true, Notes: []string{"post-run note"}}, context.DeadlineExceeded
	case "canceled":
		return execResult{}, context.Canceled
	case "failed":
		return execResult{}, errors.New("cleanup refused")
	}
	return execResult{Stdout: []byte("ran")}, nil
}

// The PIDs of the one background process each stub backend can start, so a
// start result names the backend that started it.
const (
	originalPID = 101
	deniedPID   = 202
)

// oneJobStarter starts one fake process with pid, then refuses: a second
// start fails the call rather than panicking past the manager's reservation,
// which would leave Shutdown waiting forever.
func oneJobStarter(pid int) *fakeStarter {
	var started atomic.Bool
	return &fakeStarter{fn: func(_ execSpec, stdout, _ io.Writer) (backgroundProcess, error) {
		if started.Swap(true) {
			return nil, errors.New("stub starter already started its one job")
		}
		if _, err := io.WriteString(stdout, "job output\n"); err != nil {
			return nil, err
		}
		return newFakeProc(pid), nil
	}}
}

// variantBuilds is a fake networkVariant.build: it binds a fresh
// variantRunner and starter to the policy it is given, or fails with err.
type variantBuilds struct {
	mu      sync.Mutex
	err     error
	calls   int
	runner  *variantRunner // the last backend built
	starter *fakeStarter   // its background starter
}

func (b *variantBuilds) build(cfg SandboxConfig) (resolvedExecBackend, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if b.err != nil {
		return resolvedExecBackend{}, b.err
	}
	normalized, err := normalizeSandboxConfig(cfg)
	if err != nil {
		return resolvedExecBackend{}, err
	}
	b.runner = &variantRunner{cfg: normalized}
	b.starter = oneJobStarter(deniedPID)
	return bindExecBackend(hostBackend{commandRunner: b.runner, backgroundStarter: b.starter}, normalized), nil
}

func (b *variantBuilds) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// deniedCalls is the number of runs on the denied backend, 0 if none was built.
func (b *variantBuilds) deniedCalls() int32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.runner == nil {
		return 0
	}
	return b.runner.calls.Load()
}

// deniedStarts is the number of background starts on the denied backend, 0
// if none was built.
func (b *variantBuilds) deniedStarts() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.starter == nil {
		return 0
	}
	return b.starter.callCount()
}

// narrowFixture is run_command, start_command and an armed verifier over one
// stub backend, stamped as the sandboxed constructors stamp them. A variant,
// when cfg has one, builds through builds and keeps the default suspension
// predicate until inject is called.
type narrowFixture struct {
	rc        *RunCommand
	sc        *StartCommand
	verify    *VerifyCommand
	slot      *VerifierSlot
	original  *variantRunner
	starter   *fakeStarter // the original backend's background starter
	builds    *variantBuilds
	variant   *networkVariant
	suspended bool // the injected predicate's answer
}

func newNarrowFixture(t *testing.T, cfg SandboxConfig, scratch bool) *narrowFixture {
	t.Helper()
	normalized := mustNormalizeSandbox(t, cfg)
	f := &narrowFixture{
		original: &variantRunner{cfg: normalized},
		starter:  oneJobStarter(originalPID),
		builds:   &variantBuilds{},
	}
	backend := bindExecBackend(hostBackend{commandRunner: f.original, backgroundStarter: f.starter}, normalized)
	if backend.variant != nil {
		f.variant = backend.variant
		f.variant.build = f.builds.build
	}
	root := canonicalTempRoot(t)
	ws := mustWorkspace(t, root)
	f.rc = NewRunCommand(ws, backend)
	f.rc.sandbox = backend.approval
	m := newBackgroundManagerWithBackend(backend, &countingRandom{})
	t.Cleanup(m.Shutdown)
	f.sc = NewStartCommand(ws, m)
	var err error
	if f.verify, err = newVerifyCommandWithBackend(ws, backend, []string{"go", "version"}, "", time.Minute); err != nil {
		t.Fatal(err)
	}
	f.slot = newTestSlot(t, root, cfg)
	if err := f.slot.Set(f.verify); err != nil {
		t.Fatal(err)
	}
	if scratch {
		rt, err := newScratchRuntime(root, ScratchConfig{Enabled: true}, nil, normalized.Runtime)
		if err != nil {
			t.Fatal(err)
		}
		rt.tempBase = t.TempDir()
		f.rc.scratchRT, f.sc.scratchRT = rt, rt
	}
	return f
}

// inject replaces the default predicate with f.suspended.
func (f *narrowFixture) inject() {
	f.variant.suspended = func(context.Context) bool { return f.suspended }
}

func (f *narrowFixture) plan(t *testing.T) agent.ToolPlan {
	t.Helper()
	plan, err := f.rc.Plan(context.Background(), json.RawMessage(narrowRaw))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return plan
}

func (f *narrowFixture) invoke(t *testing.T) agent.ToolResult {
	t.Helper()
	res, err := f.rc.Invoke(context.Background(), json.RawMessage(narrowRaw))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	return res
}

// deniedApproval is the approval identity of cfg with network denied,
// derived without the variant under test.
func deniedApproval(t *testing.T, cfg SandboxConfig) sandboxApproval {
	t.Helper()
	cfg.AllowNetwork = false
	return approvalForSandbox(mustNormalizeSandbox(t, cfg))
}

func TestNetworkVariantNilForHostAndDenied(t *testing.T) {
	for _, tt := range []struct {
		name    string
		cfg     SandboxConfig
		variant bool
	}{
		{"zero host", SandboxConfig{}, false},
		{"explicit host", SandboxConfig{Runtime: SandboxRuntimeHost}, false},
		{"seatbelt denied", SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, false},
		{"bwrap denied", SandboxConfig{Runtime: SandboxRuntimeBwrap, MemoryCapMB: 64}, false},
		{"seatbelt allowed", seatbeltNet, true},
		{"bwrap allowed", SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			normalized := mustNormalizeSandbox(t, tt.cfg)
			v := newNetworkVariant(normalized)
			if (v != nil) != tt.variant {
				t.Fatalf("newNetworkVariant(%+v) = %v, want variant %t", normalized, v, tt.variant)
			}
			bound := bindExecBackend(hostBackend{commandRunner: &markerRunner{}, backgroundStarter: starterOf()}, normalized)
			if (bound.variant != nil) != tt.variant {
				t.Fatalf("bindExecBackend(%+v).variant = %v, want variant %t", normalized, bound.variant, tt.variant)
			}
			if v == nil {
				return
			}
			want := normalized
			want.AllowNetwork = false
			if v.cfg.Runtime != want.Runtime || v.cfg.AllowNetwork || v.cfg.MemoryCapMB != want.MemoryCapMB ||
				v.cfg.CPULimit != want.CPULimit || !slices.Equal(v.cfg.DropCaps, want.DropCaps) {
				t.Fatalf("variant policy = %+v, want %+v", v.cfg, want)
			}
			if len(normalized.DropCaps) > 0 {
				normalized.DropCaps[0] = "MUTATED"
				if v.cfg.DropCaps[0] == "MUTATED" {
					t.Fatal("variant policy shares the original's DropCaps")
				}
			}
			if v.denied != nil {
				t.Fatal("variant built its backend at construction")
			}
		})
	}
}

func TestNetworkVariantNotBuiltWhenClean(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false) // default predicate: no run, so not suspended
	got, err := f.variant.forContext(context.Background())
	if got != nil || err != nil {
		t.Fatalf("forContext outside a run = (%v, %v), want (nil, nil)", got, err)
	}
	f.plan(t)
	if res := f.invoke(t); res.IsError {
		t.Fatalf("Invoke: %s", res.Content)
	}
	if n := f.builds.count(); n != 0 {
		t.Fatalf("backend constructor called %d times while clean", n)
	}
	if n := f.original.calls.Load(); n != 1 {
		t.Fatalf("original runner calls = %d, want 1", n)
	}
	var nilVariant *networkVariant
	if got, err := nilVariant.forContext(context.Background()); got != nil || err != nil {
		t.Fatalf("nil variant forContext = (%v, %v), want (nil, nil)", got, err)
	}
}

// TestNetworkVariantBuildsOnceAndRetriesAfterFailure pins the cache: a failed
// build is not cached and the next call tries again, and concurrent callers
// share one successful build.
func TestNetworkVariantBuildsOnceAndRetriesAfterFailure(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject()
	f.suspended = true
	f.builds.err = errors.New("probe failed")
	if got, err := f.variant.forContext(context.Background()); got != nil || err == nil || !strings.Contains(err.Error(), "probe failed") {
		t.Fatalf("failed build = (%v, %v), want the build error", got, err)
	}
	f.builds.mu.Lock()
	f.builds.err = nil
	f.builds.mu.Unlock()

	const callers = 8
	got := make([]*resolvedExecBackend, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, err := f.variant.forContext(context.Background())
			if err != nil {
				t.Errorf("forContext: %v", err)
			}
			got[i] = b
		}()
	}
	wg.Wait()
	if n := f.builds.count(); n != 2 {
		t.Fatalf("backend constructor calls = %d, want 2 (one failure, one success)", n)
	}
	for i, b := range got {
		if b == nil || b != got[0] {
			t.Fatalf("caller %d got backend %p, want the one cached %p", i, b, got[0])
		}
	}
	if got[0].sandbox.AllowNetwork {
		t.Fatal("cached backend allows network")
	}
}

func TestRunCommandPlanSelectsDeniedWhenSuspended(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cfg   SandboxConfig
		label string
	}{
		{"seatbelt", seatbeltNet, "network=denied"},
		{"bwrap", SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true, MemoryCapMB: 512, DropCaps: []string{"NET_RAW"}}, "network=ip-denied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newNarrowFixture(t, tt.cfg, false)
			f.inject()
			f.suspended = true
			plan := f.plan(t)
			want := deniedApproval(t, tt.cfg)
			if !strings.Contains(plan.Preview, "  sandbox: "+want.preview+"\n") ||
				!strings.Contains(want.preview, " "+tt.label+" ") || strings.Contains(plan.Preview, "network=allowed") {
				t.Fatalf("preview does not show the denied policy %q:\n%s", want.preview, plan.Preview)
			}
			if !strings.HasPrefix(plan.ApprovalKey, execApprovalKeyPrefix+want.keyComponent) {
				t.Fatalf("key = %q, want the denied digest %q", plan.ApprovalKey, want.keyComponent)
			}
			if res := f.invoke(t); res.IsError || res.Origin != agent.OriginWorkspace {
				t.Fatalf("narrowed Invoke = %+v, want workspace output", res)
			}
			if n := f.original.calls.Load(); n != 0 {
				t.Fatalf("original runner ran %d times", n)
			}
			if n := f.builds.deniedCalls(); n != 1 {
				t.Fatalf("denied runner calls = %d, want 1", n)
			}
			ran := f.builds.runner.cfg
			if ran.AllowNetwork || ran.Runtime != tt.cfg.Runtime || ran.MemoryCapMB != 512 || !slices.Equal(ran.DropCaps, []string{"NET_RAW"}) {
				t.Fatalf("runner policy = %+v, want the original with AllowNetwork=false", ran)
			}
		})
	}
}

func TestRunCommandCleanKeepsOriginalBackend(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject() // suspended stays false
	backend := f.rc.runner.(resolvedExecBackend)
	backend.variant = nil
	baseline := NewRunCommand(f.rc.ws, backend)
	baseline.sandbox = f.rc.sandbox
	want, err := baseline.Plan(context.Background(), json.RawMessage(narrowRaw))
	if err != nil {
		t.Fatal(err)
	}
	got := f.plan(t)
	if got.Preview != want.Preview || got.ApprovalKey != want.ApprovalKey {
		t.Fatalf("clean plan changed:\n got %q %q\nwant %q %q", got.ApprovalKey, got.Preview, want.ApprovalKey, want.Preview)
	}
	if !strings.HasPrefix(got.ApprovalKey, execApprovalKeyPrefix+backend.approval.keyComponent) ||
		!strings.Contains(got.Preview, "network=allowed") {
		t.Fatalf("clean plan does not carry the original policy: %q\n%s", got.ApprovalKey, got.Preview)
	}
	if res := f.invoke(t); res.IsError {
		t.Fatalf("Invoke: %s", res.Content)
	}
	if n := f.original.calls.Load(); n != 1 {
		t.Fatalf("original runner calls = %d, want 1", n)
	}
	if n := f.builds.count(); n != 0 {
		t.Fatalf("backend constructor called %d times while clean", n)
	}
}

func TestRunCommandScratchUsesNarrowedBackend(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, true)
	f.inject()
	f.suspended = true
	plan := f.plan(t)
	if !strings.Contains(plan.Preview, "  sandbox: "+deniedApproval(t, seatbeltNet).preview+"\n") ||
		!strings.Contains(plan.Preview, "  scratch: ") {
		t.Fatalf("scratched preview does not show the denied policy:\n%s", plan.Preview)
	}
	res := f.invoke(t)
	if res.IsError || res.Origin != agent.OriginWorkspace || !strings.HasPrefix(res.Content, "scratch: id=") {
		t.Fatalf("scratched Invoke = %+v", res)
	}
	if n := f.original.calls.Load(); n != 0 {
		t.Fatalf("original runner ran %d times", n)
	}
	if n := f.builds.deniedCalls(); n != 1 || f.builds.runner.cfg.AllowNetwork {
		t.Fatalf("denied runner calls = %d (policy %+v), want 1 with network denied", n, f.builds.runner.cfg)
	}
}

func TestRunCommandVariantFailureFailsClosed(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		t.Run(fmt.Sprintf("scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			f.inject()
			f.suspended = true
			f.builds.err = errors.New("probe failed")
			plan, err := f.rc.Plan(context.Background(), json.RawMessage(narrowRaw))
			if err == nil || !strings.Contains(err.Error(), "probe failed") {
				t.Fatalf("Plan error = %v, want the build failure", err)
			}
			if plan.ApprovalKey != "" || plan.Preview != "" {
				t.Fatalf("failed Plan offered an approval: %q\n%s", plan.ApprovalKey, plan.Preview)
			}
			if res := f.invoke(t); !res.IsError || !strings.Contains(res.Content, "exec preview missing") {
				t.Fatalf("Invoke after a failed Plan = %+v", res)
			}
			if n := f.original.calls.Load(); n != 0 {
				t.Fatalf("original runner ran %d times after the variant failed", n)
			}
		})
	}
}

func TestRunCommandVariantStateMismatchInterleaved(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		for _, tt := range []struct {
			name           string
			plan, invokeIn bool
		}{
			{"approved denied, invoked clean", true, false},
			{"approved original, invoked suspended", false, true},
		} {
			t.Run(fmt.Sprintf("%s/scratch=%t", tt.name, scratch), func(t *testing.T) {
				f := newNarrowFixture(t, seatbeltNet, scratch)
				f.inject()
				f.suspended = tt.plan
				f.plan(t)
				f.suspended = tt.invokeIn
				res := f.invoke(t)
				if !res.IsError || res.Content != "approval state changed; retry" {
					t.Fatalf("Invoke = %+v, want the state-change refusal", res)
				}
				if n := f.original.calls.Load(); n != 0 {
					t.Fatalf("original runner ran %d times", n)
				}
				if n := f.builds.deniedCalls(); n != 0 {
					t.Fatalf("denied runner ran %d times", n)
				}
			})
		}
	}
}

// freshYes answers every call, fresh or not, with !deny and records the
// previews it was shown. onApprove runs inside a reusable-path Approve.
type freshYes struct {
	deny      bool
	fresh     int
	previews  []string
	onApprove func(ctx context.Context)
}

func (a *freshYes) Approve(ctx context.Context, _ provider.ToolCall, preview string) (bool, error) {
	a.previews = append(a.previews, preview)
	if a.onApprove != nil {
		a.onApprove(ctx)
	}
	return !a.deny, nil
}

func (a *freshYes) ApproveFresh(_ context.Context, _ provider.ToolCall, preview string, _ bool, _ agent.RiskReport, _ agent.Exposure) (bool, error) {
	a.fresh++
	a.previews = append(a.previews, preview)
	return !a.deny, nil
}

var _ agent.FreshApprover = (*freshYes)(nil)

// planCapture records the plan its run_command returns inside a run and
// whether approvals were suspended when it planned.
type planCapture struct {
	*RunCommand
	plan      agent.ToolPlan
	suspended bool
}

func (p *planCapture) Plan(ctx context.Context, raw json.RawMessage) (agent.ToolPlan, error) {
	p.suspended = agent.ApprovalsSuspended(ctx)
	plan, err := p.RunCommand.Plan(ctx, raw)
	p.plan = plan
	return plan, err
}

// foreignFetch is a read-only tool whose output is foreign content.
type foreignFetch struct{}

func (foreignFetch) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: "fetch", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (foreignFetch) Effect() agent.Effect {
	return agent.Effect{Class: agent.Read, Approval: agent.ApprovalNever}
}
func (foreignFetch) Origin() agent.Origin { return agent.OriginForeign }
func (foreignFetch) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "page"}, nil
}

func exposedPrior() *agent.Exposure {
	return &agent.Exposure{Recorded: true, Foreign: true, First: "tool:stub"}
}

func callScript(name, args string) []agent.ModelResult {
	return []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID: name + "-1", Type: "function",
			Function: provider.ToolCallFunction{Name: name, Arguments: json.RawMessage(args)},
		}}}},
		{Response: provider.ChatResponse{Content: "done", Done: true}},
	}
}

// runStrictCommand runs one strict orchestrator whose scripted model calls
// tool once with narrowRaw, from prior, and returns the run's single tool
// record and the result the model saw.
func runStrictCommand(t *testing.T, tool agent.Tool, prior *agent.Exposure, ap agent.Approver) (agent.ToolCallRecord, string) {
	t.Helper()
	return runStrictCall(t, tool, narrowRaw, prior, ap)
}

// runStrictCall is runStrictCommand with the call's arguments.
func runStrictCall(t *testing.T, tool agent.Tool, args string, prior *agent.Exposure, ap agent.Approver) (agent.ToolCallRecord, string) {
	t.Helper()
	res, err := agent.New(&proposalRunCaller{responses: callScript(tool.Spec().Name, args)}, agent.ContextManager{}).Run(
		context.Background(), agent.Request{
			Goal: "run it", Tools: []agent.Tool{tool}, Approver: ap,
			StrictApproval: true, PriorExposure: prior,
		}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("tool calls = %+v, want 1", res.ToolCalls)
	}
	var seen string
	for _, m := range res.Messages {
		if m.Role == "tool" {
			seen = m.Content
		}
	}
	return res.ToolCalls[0], seen
}

func TestHostPreviewUnchangedWhenSuspended(t *testing.T) {
	root := canonicalTempRoot(t)
	m := NewBackgroundManager()
	t.Cleanup(m.Shutdown)
	raw, err := NewExecTools(root)
	if err != nil {
		t.Fatal(err)
	}
	bg, err := NewExecToolsWithBackground(root, m)
	if err != nil {
		t.Fatal(err)
	}
	for name, tool := range map[string]agent.Tool{"raw runner": raw[0], "host backend": bg[0]} {
		t.Run(name, func(t *testing.T) {
			rc := tool.(*RunCommand)
			clean, err := rc.Plan(context.Background(), json.RawMessage(narrowRaw))
			if err != nil {
				t.Fatal(err)
			}
			capture := &planCapture{RunCommand: rc}
			// The approver says no, so nothing spawns.
			runStrictCommand(t, capture, exposedPrior(), &freshYes{deny: true})
			if !capture.suspended {
				t.Fatal("run_command did not plan while approvals were suspended")
			}
			if capture.plan.Preview != clean.Preview || capture.plan.ApprovalKey != clean.ApprovalKey {
				t.Fatalf("suspended host plan changed:\n got %q %q\nwant %q %q",
					capture.plan.ApprovalKey, capture.plan.Preview, clean.ApprovalKey, clean.Preview)
			}
			if strings.Contains(clean.Preview, "sandbox:") {
				t.Fatalf("host preview has a sandbox line:\n%s", clean.Preview)
			}
		})
	}
}

type commandOriginCase struct {
	name string
	cfg  SandboxConfig
	want agent.Origin
}

func commandOriginCases() []commandOriginCase {
	return []commandOriginCase{
		{"host", SandboxConfig{}, agent.OriginWorkspace},
		{"seatbelt denied", SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, agent.OriginWorkspace},
		{"bwrap denied", SandboxConfig{Runtime: SandboxRuntimeBwrap}, agent.OriginWorkspace},
		{"seatbelt allowed", seatbeltNet, agent.OriginForeign},
		{"bwrap allowed", SandboxConfig{Runtime: SandboxRuntimeBwrap, AllowNetwork: true}, agent.OriginForeign},
	}
}

// TestSandboxCommandExposure follows two commands in one run. The first
// result must carry foreign provenance even when strict approval is off, and
// however the command ended: a timeout, a cancellation and a failed run count
// by the policy they ran under, as output does.
func TestSandboxCommandExposure(t *testing.T) {
	for _, tc := range commandOriginCases() {
		for _, scratch := range []bool{false, true} {
			for _, strict := range []bool{false, true} {
				for _, end := range []string{"", "timeout", "canceled", "failed"} {
					t.Run(fmt.Sprintf("%s/scratch=%t/strict=%t/end=%s", tc.name, scratch, strict, end), func(t *testing.T) {
						f := newNarrowFixture(t, tc.cfg, scratch)
						f.original.fail = end
						ap := &freshYes{}
						script := callScript("run_command", narrowRaw)
						script = []agent.ModelResult{script[0], script[0], script[1]}
						res, err := agent.New(&proposalRunCaller{responses: script}, agent.ContextManager{}).Run(
							t.Context(), agent.Request{Goal: "run twice", Tools: []agent.Tool{f.rc}, Approver: ap, StrictApproval: strict}, nil)
						if err != nil {
							t.Fatal(err)
						}
						if len(res.ToolCalls) != 2 || len(ap.previews) != 2 {
							t.Fatalf("calls = %+v, previews = %q", res.ToolCalls, ap.previews)
						}
						want := agent.Exposure{Recorded: true}
						if tc.want == agent.OriginForeign {
							want.Foreign, want.First = true, "tool:run_command"
						}
						// containment: STRICT-10
						if res.Exposure != want {
							t.Errorf("exposure = %+v, want %+v", res.Exposure, want)
						}
						fresh := 0
						if strict && tc.want == agent.OriginForeign {
							fresh = 1
						}
						denied, original := int(f.builds.deniedCalls()), int(f.original.calls.Load())
						if ap.fresh != fresh || denied != fresh || original != 2-fresh {
							t.Errorf("fresh prompts = %d, denied runs = %d, original runs = %d, want %d, %d, %d",
								ap.fresh, denied, original, fresh, fresh, 2-fresh)
						}
					})
				}
			}
		}
	}
}

// TestRunCommandVariantRealRunForeground and its scratch twin drive real
// strict orchestrators with the default suspension predicate.
func TestRunCommandVariantRealRunForeground(t *testing.T) { testVariantRealRun(t, false) }

func TestRunCommandVariantRealRunScratch(t *testing.T) { testVariantRealRun(t, true) }

func testVariantRealRun(t *testing.T, scratch bool) {
	t.Run("exposed", func(t *testing.T) {
		f := newNarrowFixture(t, seatbeltNet, scratch)
		ap := &freshYes{}
		rec, seen := runStrictCommand(t, f.rc, exposedPrior(), ap)
		if rec.IsError || !rec.Invoked {
			t.Fatalf("run_command record = %+v, result %q", rec, seen)
		}
		if scratch && !strings.Contains(seen, "scratch: id=") {
			t.Fatalf("scratched result = %q", seen)
		}
		if ap.fresh != 1 || len(ap.previews) != 1 || !strings.Contains(ap.previews[0], " network=denied ") {
			t.Fatalf("approver asked fresh %d times, previews %q; want one fresh denied-network preview", ap.fresh, ap.previews)
		}
		if n := f.original.calls.Load(); n != 0 {
			t.Fatalf("original runner ran %d times", n)
		}
		if n := f.builds.deniedCalls(); n != 1 || f.builds.runner.cfg.AllowNetwork {
			t.Fatalf("denied runner calls = %d (policy %+v), want 1 with network denied", n, f.builds.runner.cfg)
		}
	})
	t.Run("clean", func(t *testing.T) {
		f := newNarrowFixture(t, seatbeltNet, scratch)
		ap := &freshYes{}
		rec, seen := runStrictCommand(t, f.rc, nil, ap)
		if rec.IsError || !rec.Invoked {
			t.Fatalf("run_command record = %+v, result %q", rec, seen)
		}
		if ap.fresh != 0 || len(ap.previews) != 1 || !strings.Contains(ap.previews[0], " network=allowed ") {
			t.Fatalf("approver asked fresh %d times, previews %q; want one reusable allowed-network preview", ap.fresh, ap.previews)
		}
		if n := f.original.calls.Load(); n != 1 {
			t.Fatalf("original runner calls = %d, want 1", n)
		}
		if n := f.builds.count(); n != 0 {
			t.Fatalf("backend constructor called %d times while clean", n)
		}
	})
}

// TestRunCommandVariantStateMismatchRealRun approves a call while the run is
// clean, from an approver that exposes the run by running a nested
// orchestrator whose tool returns foreign content: the call must be refused,
// not run on the original backend.
func TestRunCommandVariantStateMismatchRealRun(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	var exposedInApproval bool
	ap := &freshYes{onApprove: func(ctx context.Context) {
		nested := agent.New(&proposalRunCaller{responses: callScript("fetch", `{}`)}, agent.ContextManager{})
		if _, err := nested.Run(ctx, agent.Request{Goal: "fetch", Tools: []agent.Tool{foreignFetch{}}}, nil); err != nil {
			t.Errorf("nested Run: %v", err)
		}
		exposedInApproval = agent.ApprovalsSuspended(ctx)
	}}
	rec, seen := runStrictCommand(t, f.rc, nil, ap)
	if !exposedInApproval {
		t.Fatal("the nested run did not expose the run")
	}
	if ap.fresh != 0 || len(ap.previews) != 1 || !strings.Contains(ap.previews[0], " network=allowed ") {
		t.Fatalf("approver asked fresh %d times, previews %q; want one clean approval", ap.fresh, ap.previews)
	}
	if !rec.IsError || !strings.Contains(seen, "approval state changed; retry") {
		t.Fatalf("run_command record = %+v, result %q; want the state-change refusal", rec, seen)
	}
	if n := f.original.calls.Load(); n != 0 {
		t.Fatalf("original runner ran %d times after the run was exposed", n)
	}
	if n := f.builds.deniedCalls(); n != 0 {
		t.Fatalf("denied runner ran %d times", n)
	}
}

// --- start_command and the post-write verifier (Task 11) ---

// startKey is the start_command key prefix for sandbox under scratch.
func startKey(scratch scratchApproval, sandbox sandboxApproval) string {
	return bgExecApprovalKeyPrefix + scratch.keyComponent + sandbox.keyComponent
}

// scratchOf is the scratch approval f's tools carry, zero when disabled.
func (f *narrowFixture) scratchOf() scratchApproval {
	if f.sc.scratchRT == nil {
		return scratchApproval{}
	}
	return f.sc.scratchRT.approval
}

func TestStartCommandSelectsDeniedWhenSuspended(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		t.Run(fmt.Sprintf("scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			f.inject()
			f.suspended = true
			plan := mustPlan(t, f.sc, json.RawMessage(narrowRaw))
			want := deniedApproval(t, seatbeltNet)
			if !strings.Contains(plan.Preview, "  sandbox:  "+want.preview+"\n") || strings.Contains(plan.Preview, "network=allowed") {
				t.Fatalf("preview does not show the denied policy %q:\n%s", want.preview, plan.Preview)
			}
			if !strings.HasPrefix(plan.ApprovalKey, startKey(f.scratchOf(), want)) {
				t.Fatalf("key = %q, want the denied digest %q", plan.ApprovalKey, want.keyComponent)
			}
			res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw))
			if res.IsError || !strings.Contains(res.Content, fmt.Sprintf("pid: %d\n", deniedPID)) {
				t.Fatalf("Invoke = %+v, want a job started on the denied backend", res)
			}
			if scratch != strings.HasPrefix(res.Content, "scratch: id=") {
				t.Fatalf("scratch=%t start result = %q", scratch, res.Content)
			}
			if n := f.starter.callCount(); n != 0 {
				t.Fatalf("original starter started %d jobs", n)
			}
			if n := f.builds.deniedStarts(); n != 1 || f.builds.runner.cfg.AllowNetwork {
				t.Fatalf("denied starts = %d (policy %+v), want 1 with network denied", n, f.builds.runner.cfg)
			}
		})
	}
}

func TestStartCommandCleanKeepsOriginalBackend(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		t.Run(fmt.Sprintf("scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			f.inject() // suspended stays false
			backend := f.sc.manager.backend
			backend.variant = nil
			baseline := NewStartCommand(f.sc.ws, newBackgroundManagerWithBackend(backend, &countingRandom{}))
			baseline.scratchRT = f.sc.scratchRT
			want := mustPlan(t, baseline, json.RawMessage(narrowRaw))
			got := mustPlan(t, f.sc, json.RawMessage(narrowRaw))
			if got.Preview != want.Preview || got.ApprovalKey != want.ApprovalKey {
				t.Fatalf("clean plan changed:\n got %q %q\nwant %q %q", got.ApprovalKey, got.Preview, want.ApprovalKey, want.Preview)
			}
			if !strings.HasPrefix(got.ApprovalKey, startKey(f.scratchOf(), backend.approval)) ||
				!strings.Contains(got.Preview, "network=allowed") {
				t.Fatalf("clean plan does not carry the original policy: %q\n%s", got.ApprovalKey, got.Preview)
			}
			res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw))
			if res.IsError || !strings.Contains(res.Content, fmt.Sprintf("pid: %d\n", originalPID)) {
				t.Fatalf("Invoke = %+v, want a job started on the original backend", res)
			}
			if n := f.builds.count(); n != 0 {
				t.Fatalf("backend constructor called %d times while clean", n)
			}
		})
	}
}

func TestStartCommandVariantFailureFailsClosed(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		t.Run(fmt.Sprintf("scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			f.inject()
			f.suspended = true
			f.builds.err = errors.New("probe failed")
			plan, err := f.sc.Plan(context.Background(), json.RawMessage(narrowRaw))
			if err == nil || !strings.Contains(err.Error(), "probe failed") {
				t.Fatalf("Plan error = %v, want the build failure", err)
			}
			if plan.ApprovalKey != "" || plan.Preview != "" {
				t.Fatalf("failed Plan offered an approval: %q\n%s", plan.ApprovalKey, plan.Preview)
			}
			if res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw)); !res.IsError || !strings.Contains(res.Content, "start preview missing") {
				t.Fatalf("Invoke after a failed Plan = %+v", res)
			}
			if n := f.starter.callCount(); n != 0 {
				t.Fatalf("original starter started %d jobs after the variant failed", n)
			}
		})
	}
}

func TestStartCommandVariantStateMismatchInterleaved(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		for _, tt := range []struct {
			name           string
			plan, invokeIn bool
		}{
			{"approved denied, invoked clean", true, false},
			{"approved original, invoked suspended", false, true},
		} {
			t.Run(fmt.Sprintf("%s/scratch=%t", tt.name, scratch), func(t *testing.T) {
				f := newNarrowFixture(t, seatbeltNet, scratch)
				f.inject()
				f.suspended = tt.plan
				mustPlan(t, f.sc, json.RawMessage(narrowRaw))
				f.suspended = tt.invokeIn
				res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw))
				if !res.IsError || res.Content != "approval state changed; retry" {
					t.Fatalf("Invoke = %+v, want the state-change refusal", res)
				}
				if n := f.starter.callCount(); n != 0 {
					t.Fatalf("original starter started %d jobs", n)
				}
				if n := f.builds.deniedStarts(); n != 0 {
					t.Fatalf("denied starter started %d jobs", n)
				}
				if jobs := f.sc.manager.List(); len(jobs) != 0 || activeCount(f.sc.manager) != 0 {
					t.Fatalf("manager holds %d jobs, %d active", len(jobs), activeCount(f.sc.manager))
				}
			})
		}
	}
}

// Read both jobs after the suspension state changes. Neither the manager's
// default policy nor the reader's current policy describes both jobs.
// stop_command reports the same state, exit code and notes as command_status,
// so it reads with the same origin.
func TestSandboxJobOutputOrigin(t *testing.T) {
	for _, tc := range commandOriginCases() {
		for _, scratch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/scratch=%t", tc.name, scratch), func(t *testing.T) {
				f := newNarrowFixture(t, tc.cfg, scratch)
				m := f.sc.manager
				start := func() {
					t.Helper()
					mustPlan(t, f.sc, json.RawMessage(narrowRaw))
					if res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw)); res.IsError || res.Origin == agent.OriginForeign {
						t.Fatalf("start should return only a local handle: %+v", res)
					}
				}
				start()
				wants := []agent.Origin{tc.want}
				if tc.want == agent.OriginForeign {
					f.inject()
					f.suspended = true
					start()
					wants = append(wants, agent.OriginWorkspace)
				}
				jobs := m.List()
				if len(jobs) != len(wants) {
					t.Fatalf("got %d jobs, want %d", len(jobs), len(wants))
				}
				for i, job := range jobs {
					want := wants[i]
					if _, err := m.Stop(t.Context(), job.Handle); err != nil {
						t.Fatal(err)
					}
					raw := json.RawMessage(fmt.Sprintf(`{"handle":%q}`, job.Handle))
					for _, read := range []agent.Tool{NewCommandStatus(m), NewCommandTail(m), NewStopCommand(m)} {
						res := mustInvoke(t, read, raw)
						if read.Spec().Name == "command_tail" && !strings.Contains(res.Content, "job output") {
							t.Errorf("missing job output: %q", res.Content)
						}
						// containment: STRICT-10
						if res.IsError || res.Origin != want {
							t.Errorf("%s job %d: origin = %s, want %s, result %q", read.Spec().Name, i, res.Origin, want, res.Content)
						}
					}
				}
			})
		}
	}
}

// A start canceled after the manager took it may have spawned and been
// reaped, so its result counts by the policy it was approved to start under.
func TestSandboxAbandonedStartOrigin(t *testing.T) {
	for _, tc := range commandOriginCases() {
		for _, scratch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/scratch=%t", tc.name, scratch), func(t *testing.T) {
				f := newNarrowFixture(t, tc.cfg, scratch)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				proc := newFakeProc(originalPID)
				f.starter.fn = func(execSpec, io.Writer, io.Writer) (backgroundProcess, error) {
					cancel() // between spawn and registration
					return proc, nil
				}
				mustPlan(t, f.sc, json.RawMessage(narrowRaw))
				res, err := f.sc.Invoke(ctx, json.RawMessage(narrowRaw))
				if err != nil {
					t.Fatal(err)
				}
				if !res.IsError || !strings.Contains(res.Content, "start canceled") || res.Origin != tc.want {
					t.Errorf("abandoned start = %+v, want a canceled start with origin %s", res, tc.want)
				}
				if proc.killCount() == 0 || len(f.sc.manager.List()) != 0 {
					t.Errorf("abandoned start: kills = %d, jobs = %d, want a reaped process and no job", proc.killCount(), len(f.sc.manager.List()))
				}
			})
		}
	}
}

// TestRunningJobKeepsItsNetwork pins that narrowing applies to new starts
// only: a job started while clean keeps running on the original backend.
func TestRunningJobKeepsItsNetwork(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject()
	mustPlan(t, f.sc, json.RawMessage(narrowRaw))
	if res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw)); res.IsError {
		t.Fatalf("clean start: %s", res.Content)
	}
	f.suspended = true
	mustPlan(t, f.sc, json.RawMessage(narrowRaw))
	if res := mustInvoke(t, f.sc, json.RawMessage(narrowRaw)); res.IsError {
		t.Fatalf("suspended start: %s", res.Content)
	}
	jobs := f.sc.manager.List()
	if len(jobs) != 2 || jobs[0].PID != originalPID || jobs[0].State != backgroundStateRunning ||
		jobs[1].PID != deniedPID || jobs[1].State != backgroundStateRunning {
		t.Fatalf("jobs = %+v, want the clean job still running on the original backend beside a denied one", jobs)
	}
	if f.starter.callCount() != 1 || f.builds.deniedStarts() != 1 {
		t.Fatalf("starts: original %d, denied %d; want 1 each", f.starter.callCount(), f.builds.deniedStarts())
	}
}

// TestStartCommandVariantRealRun drives real strict orchestrators with the
// default suspension predicate.
func TestStartCommandVariantRealRun(t *testing.T) {
	for _, scratch := range []bool{false, true} {
		t.Run(fmt.Sprintf("exposed/scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			ap := &freshYes{}
			rec, seen := runStrictCommand(t, f.sc, exposedPrior(), ap)
			if rec.IsError || !rec.Invoked || !strings.Contains(seen, fmt.Sprintf("pid: %d\n", deniedPID)) {
				t.Fatalf("start_command record = %+v, result %q", rec, seen)
			}
			if ap.fresh != 1 || len(ap.previews) != 1 || !strings.Contains(ap.previews[0], " network=denied ") {
				t.Fatalf("approver asked fresh %d times, previews %q; want one fresh denied-network preview", ap.fresh, ap.previews)
			}
			if n := f.starter.callCount(); n != 0 {
				t.Fatalf("original starter started %d jobs", n)
			}
			if n := f.builds.deniedStarts(); n != 1 {
				t.Fatalf("denied starts = %d, want 1", n)
			}
		})
		t.Run(fmt.Sprintf("clean/scratch=%t", scratch), func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, scratch)
			ap := &freshYes{}
			rec, seen := runStrictCommand(t, f.sc, nil, ap)
			if rec.IsError || !rec.Invoked || !strings.Contains(seen, fmt.Sprintf("pid: %d\n", originalPID)) {
				t.Fatalf("start_command record = %+v, result %q", rec, seen)
			}
			if ap.fresh != 0 || len(ap.previews) != 1 || !strings.Contains(ap.previews[0], " network=allowed ") {
				t.Fatalf("approver asked fresh %d times, previews %q; want one reusable allowed-network preview", ap.fresh, ap.previews)
			}
			if n := f.builds.count(); n != 0 {
				t.Fatalf("backend constructor called %d times while clean", n)
			}
		})
	}
}

// verifyKey is the verify:v2 key of f's command under the normalized cfg,
// derived without the code under test's narrowing.
func (f *narrowFixture) verifyKey(t *testing.T, cfg SandboxConfig) string {
	t.Helper()
	return verifyApprovalKeyPrefix + verifyKeyDigest(sandboxFingerprint(mustNormalizeSandbox(t, cfg)), f.verify.pending.fingerprint)
}

func TestVerifierPreviewAndRunUseDeniedWhenSuspended(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject()
	f.suspended = true
	ap := approved()
	out, err := f.slot.Verify(context.Background(), ap)
	if err != nil {
		t.Fatal(err)
	}
	want := deniedApproval(t, seatbeltNet)
	if !strings.Contains(ap.preview, "  sandbox: "+want.preview+"\n") || strings.Contains(ap.preview, "network=allowed") {
		t.Fatalf("approver preview does not show the denied policy %q:\n%s", want.preview, ap.preview)
	}
	denied := seatbeltNet
	denied.AllowNetwork = false
	if wantKey := f.verifyKey(t, denied); ap.key != wantKey {
		t.Fatalf("key = %q, want the denied key %q", ap.key, wantKey)
	}
	if !strings.Contains(out, "status: passed\n") {
		t.Fatalf("observation:\n%s", out)
	}
	if n := f.original.calls.Load(); n != 0 {
		t.Fatalf("original runner ran %d times", n)
	}
	if n := f.builds.deniedCalls(); n != 1 || f.builds.runner.cfg.AllowNetwork {
		t.Fatalf("denied runner calls = %d (policy %+v), want 1 with network denied", n, f.builds.runner.cfg)
	}
	if f.slot.exec != f.verify || !f.verify.Sandbox().AllowNetwork || f.verify.Preview() == ap.preview {
		t.Fatal("narrowing changed the armed command")
	}
}

func TestVerifierCleanUnchanged(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject() // suspended stays false
	ap := approved()
	out, err := f.slot.Verify(context.Background(), ap)
	if err != nil {
		t.Fatal(err)
	}
	if want := agent.SanitizePreview(f.verify.Preview()); ap.preview != want || !strings.Contains(want, "network=allowed") {
		t.Fatalf("clean preview changed:\n got %s\nwant %s", ap.preview, want)
	}
	if wantKey := f.verifyKey(t, seatbeltNet); ap.key != wantKey {
		t.Fatalf("clean key = %q, want the original key %q", ap.key, wantKey)
	}
	if !strings.Contains(out, "status: passed\n") {
		t.Fatalf("observation:\n%s", out)
	}
	if n := f.original.calls.Load(); n != 1 {
		t.Fatalf("original runner calls = %d, want 1", n)
	}
	if n := f.builds.count(); n != 0 {
		t.Fatalf("backend constructor called %d times while clean", n)
	}
}

func TestVerifierVariantFailureRendersError(t *testing.T) {
	f := newNarrowFixture(t, seatbeltNet, false)
	f.inject()
	f.suspended = true
	f.builds.err = errors.New("probe failed")
	ap := approved()
	out, err := f.slot.Verify(context.Background(), ap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "status: error\nreason: tools: network-denied sandbox unavailable; command not run: probe failed\n") {
		t.Fatalf("observation does not report the build failure:\n%s", out)
	}
	if ap.calls != 0 {
		t.Fatalf("approver asked %d times for a command that cannot run", ap.calls)
	}
	if n := f.original.calls.Load(); n != 0 {
		t.Fatalf("original runner ran %d times after the variant failed", n)
	}
}

func TestVerifierVariantStateMismatch(t *testing.T) {
	for _, tt := range []struct {
		name             string
		approveIn, runIn bool
	}{
		{"approved denied, run clean", true, false},
		{"approved original, run suspended", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newNarrowFixture(t, seatbeltNet, false)
			f.inject()
			f.suspended = tt.approveIn
			ap := &freshYes{onApprove: func(context.Context) { f.suspended = tt.runIn }}
			out, err := f.slot.Verify(context.Background(), ap)
			if err != nil {
				t.Fatal(err)
			}
			if len(ap.previews) != 1 {
				t.Fatalf("approver asked %d times, want 1", len(ap.previews))
			}
			if !strings.HasSuffix(out, "status: error\nreason: approval state changed; retry\n") {
				t.Fatalf("observation does not carry the state-change refusal:\n%s", out)
			}
			if n := f.original.calls.Load(); n != 0 {
				t.Fatalf("original runner ran %d times", n)
			}
			if n := f.builds.deniedCalls(); n != 0 {
				t.Fatalf("denied runner ran %d times", n)
			}
		})
	}
}

// runStrictVerified runs one strict orchestrator whose scripted model writes
// a file, so f's slot verifies the batch, from prior, and returns the write's
// observation with the verification appended.
func runStrictVerified(t *testing.T, f *narrowFixture, prior *agent.Exposure, ap agent.Approver) string {
	t.Helper()
	return runStrictVerifiedOn(t, f.rc.ws, f.slot, prior, ap)
}

// runStrictVerifiedOn is runStrictVerified over ws and slot.
func runStrictVerifiedOn(t *testing.T, ws *Workspace, slot *VerifierSlot, prior *agent.Exposure, ap agent.Approver) string {
	t.Helper()
	caller := &proposalRunCaller{responses: callScript("write_file", `{"path":"a.txt","content":"x\n"}`)}
	res, err := agent.New(caller, agent.ContextManager{}).RunWithVerifier(context.Background(), agent.Request{
		Goal: "write it", Tools: []agent.Tool{NewWriteFile(ws, nil)}, Approver: ap,
		StrictApproval: true, PriorExposure: prior,
	}, nil, slot)
	if err != nil {
		t.Fatalf("RunWithVerifier: %v", err)
	}
	var seen []string
	for _, m := range res.Messages {
		if m.Role == "tool" {
			seen = append(seen, m.Content)
		}
	}
	if len(seen) != 1 {
		t.Fatalf("tool messages = %q, want 1", seen)
	}
	return seen[0]
}

// TestVerifierVariantRealRun drives real strict orchestrators with the
// default suspension predicate.
func TestVerifierVariantRealRun(t *testing.T) {
	t.Run("exposed", func(t *testing.T) {
		f := newNarrowFixture(t, seatbeltNet, false)
		ap := &freshYes{}
		seen := runStrictVerified(t, f, exposedPrior(), ap)
		if !strings.Contains(seen, "status: passed\n") {
			t.Fatalf("observation:\n%s", seen)
		}
		if ap.fresh != 2 || len(ap.previews) != 2 || !strings.Contains(ap.previews[1], " network=denied ") {
			t.Fatalf("approver asked fresh %d times, previews %q; want the verifier's fresh denied-network preview", ap.fresh, ap.previews)
		}
		if n := f.original.calls.Load(); n != 0 {
			t.Fatalf("original runner ran %d times", n)
		}
		if n := f.builds.deniedCalls(); n != 1 {
			t.Fatalf("denied runner calls = %d, want 1", n)
		}
	})
	t.Run("clean", func(t *testing.T) {
		f := newNarrowFixture(t, seatbeltNet, false)
		ap := &freshYes{}
		seen := runStrictVerified(t, f, nil, ap)
		if !strings.Contains(seen, "status: passed\n") {
			t.Fatalf("observation:\n%s", seen)
		}
		if ap.fresh != 0 || len(ap.previews) != 2 || ap.previews[1] != agent.SanitizePreview(f.verify.Preview()) {
			t.Fatalf("approver asked fresh %d times, previews %q; want the verifier's own preview", ap.fresh, ap.previews)
		}
		if n := f.original.calls.Load(); n != 1 {
			t.Fatalf("original runner calls = %d, want 1", n)
		}
		if n := f.builds.count(); n != 0 {
			t.Fatalf("backend constructor called %d times while clean", n)
		}
	})
}

// TestNoVariantUnchangedWhenSuspended pins host and native network-denied
// sessions: an exposed strict run shows start_command and the verifier the
// previews they show while clean and runs them on the original backend.
func TestNoVariantUnchangedWhenSuspended(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  SandboxConfig
	}{
		{"host", SandboxConfig{}},
		{"seatbelt denied", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: 512}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newNarrowFixture(t, tt.cfg, false)
			if f.variant != nil {
				t.Fatal("policy has a network variant")
			}
			clean := mustPlan(t, f.sc, json.RawMessage(narrowRaw))
			ap := &freshYes{}
			rec, seen := runStrictCommand(t, f.sc, exposedPrior(), ap)
			if rec.IsError || !strings.Contains(seen, fmt.Sprintf("pid: %d\n", originalPID)) {
				t.Fatalf("start_command record = %+v, result %q", rec, seen)
			}
			if ap.fresh != 1 || len(ap.previews) != 1 || ap.previews[0] != agent.SanitizePreview(clean.Preview) {
				t.Fatalf("start previews %q, want the clean preview %q", ap.previews, clean.Preview)
			}

			ap = &freshYes{}
			if out := runStrictVerified(t, f, exposedPrior(), ap); !strings.Contains(out, "status: passed\n") {
				t.Fatalf("observation:\n%s", out)
			}
			if ap.fresh != 2 || len(ap.previews) != 2 || ap.previews[1] != agent.SanitizePreview(f.verify.Preview()) {
				t.Fatalf("verifier previews %q, want its own preview", ap.previews)
			}
			if n := f.original.calls.Load(); n != 1 {
				t.Fatalf("original runner calls = %d, want 1", n)
			}
		})
	}
}

// --- Real backends (Task 12) ---

// bgAwaitExit polls command_status in byName until handle's job leaves the
// running state and returns that status.
func bgAwaitExit(t *testing.T, byName map[string]agent.Tool, handle string) string {
	t.Helper()
	status := byName["command_status"].(*CommandStatus)
	raw := json.RawMessage(fmt.Sprintf(`{"handle":%q}`, handle))
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		res, err := status.Invoke(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(res.Content, "state: running") {
			return res.Content
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("background job never exited")
	return ""
}

// narrowRoute is one of the four command routes network narrowing covers.
type narrowRoute string

const (
	routeForeground narrowRoute = "foreground"
	routeScratch    narrowRoute = "scratch"
	routeBackground narrowRoute = "background"
	routeVerifier   narrowRoute = "verifier"
)

// runNarrowRoute runs argv once on route over a real backend for cfg, in a
// strict run over root (exposed when prior is set) whose approver says yes,
// and returns the preview that approved the command and what the command
// reported. It waits for a background job to exit.
func runNarrowRoute(t *testing.T, route narrowRoute, cfg SandboxConfig, root string, argv []string, prior *agent.Exposure) (preview, result string) {
	t.Helper()
	ap := &freshYes{}
	if route == routeVerifier {
		ws := mustWorkspace(t, root)
		cmd, err := NewSandboxedVerifyCommand(ws, cfg, argv, "", 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		slot := newTestSlot(t, root, cfg)
		if err := slot.Set(cmd); err != nil {
			t.Fatal(err)
		}
		result = runStrictVerifiedOn(t, ws, slot, prior, ap)
		if len(ap.previews) != 2 {
			t.Fatalf("previews %q, want the write's and the verifier's", ap.previews)
		}
		return ap.previews[1], result
	}
	m, err := NewSandboxedBackgroundManager(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Shutdown)
	var opts ExecToolsOptions
	opts.Scratch.Enabled = route == routeScratch
	set, err := NewExecToolsWithBackgroundOptions(root, m, opts)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]agent.Tool{}
	for _, tool := range set {
		byName[tool.Spec().Name] = tool
	}
	if route == routeScratch {
		// Both backends bind the snapshot's root, which must be canonical.
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		byName["run_command"].(*RunCommand).scratchRT.tempBase = base
	}
	name := "run_command"
	if route == routeBackground {
		name = "start_command"
	}
	raw, err := json.Marshal(map[string]any{"argv": argv})
	if err != nil {
		t.Fatal(err)
	}
	rec, seen := runStrictCall(t, byName[name], string(raw), prior, ap)
	if rec.IsError || !rec.Invoked || len(ap.previews) != 1 {
		t.Fatalf("%s record = %+v, result %q, previews %q", name, rec, seen, ap.previews)
	}
	if route != routeBackground {
		return ap.previews[0], seen
	}
	_, handle, _ := strings.Cut(seen, "handle: ")
	handle, _, _ = strings.Cut(handle, "\n")
	return ap.previews[0], bgAwaitExit(t, byName, handle)
}

// countingListener is a local TCP listener or UDP socket that counts the
// connections or datagrams it receives until the test ends.
type countingListener struct {
	addr string
	hits atomic.Int64
}

func listenCounting(t *testing.T, network string) *countingListener {
	t.Helper()
	l := &countingListener{}
	if network == "tcp" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		l.addr = ln.Addr().String()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				l.hits.Add(1)
				_ = conn.Close()
			}
		}()
		return l
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	l.addr = pc.LocalAddr().String()
	go func() {
		buf := make([]byte, 256)
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return
			}
			l.hits.Add(1)
		}
	}()
	return l
}

// reached reports whether anything arrived within wait.
func (l *countingListener) reached(wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for l.hits.Load() == 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// narrowedDialCompleted rejects commands that never ran. TCP must fail;
// UDP may report a successful send inside an isolated network namespace,
// so host non-receipt is its denial assertion.
func narrowedDialCompleted(route narrowRoute, network, result string) bool {
	exitCode := "[1-9][0-9]*"
	if network == "udp" {
		exitCode = "[0-9]+"
	}
	switch route {
	case routeVerifier:
		return strings.Contains(result, "status: failed\n") ||
			(network == "udp" && strings.Contains(result, "status: passed\n"))
	case routeBackground:
		return regexp.MustCompile(`(?m)^exit_code: ` + exitCode + `$`).MatchString(result)
	}
	return regexp.MustCompile(`(?m)^exit code: ` + exitCode + `$`).MatchString(result)
}

func TestNarrowedDialCompleted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		route  narrowRoute
		result string
		tcp    bool
		udp    bool
	}{
		{"foreground denied", routeForeground, "exit code: 1\n", true, true},
		{"foreground sent", routeForeground, "exit code: 0\n", false, true},
		{"scratch sent", routeScratch, "scratch: id=scr-test\nexit code: 0\n", false, true},
		{"background denied", routeBackground, "state: exited\nexit_code: 1\n", true, true},
		{"background sent", routeBackground, "state: exited\nexit_code: 0\n", false, true},
		{"verifier denied", routeVerifier, "status: failed\nexit_code: 1\n", true, true},
		{"verifier sent", routeVerifier, "status: passed\nexit_code: 0\n", false, true},
		{"foreground not run", routeForeground, "exec preview missing; retry", false, false},
		{"foreground spawn failed", routeForeground, "exit code: -1\n", false, false},
		{"background running", routeBackground, "state: running\n", false, false},
		{"background spawn failed", routeBackground, "exit_code: -1\n", false, false},
		{"verifier skipped", routeVerifier, "status: skipped\nreason: not approved\n", false, false},
		{"verifier error", routeVerifier, "status: error\nreason: unavailable\n", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for network, want := range map[string]bool{"tcp": tc.tcp, "udp": tc.udp} {
				if got := narrowedDialCompleted(tc.route, network, tc.result); got != want {
					t.Errorf("narrowedDialCompleted(%q, %q, %q) = %t, want %t", tc.route, network, tc.result, got, want)
				}
			}
		})
	}
}

// proveNarrowRoute is the behavioural proof of network narrowing (#584) for
// route on a real native backend that allows network: in a strict run with
// a recorded foreign exposure, the command dialing a local TCP listener or
// sending a UDP datagram is approved on a preview showing deniedLabel and
// reaches nothing; the same command in a clean run is approved on a
// network=allowed preview and arrives. dial returns the command's argv.
func proveNarrowRoute(t *testing.T, route narrowRoute, cfg SandboxConfig, deniedLabel, root string, dial func(network, addr string) []string) {
	t.Helper()
	for _, network := range []string{"tcp", "udp"} {
		for _, exposed := range []bool{true, false} {
			state, prior, label := "clean", (*agent.Exposure)(nil), " network=allowed "
			if exposed {
				state, prior, label = "exposed", exposedPrior(), " network="+deniedLabel+" "
			}
			t.Run(network+"/"+state, func(t *testing.T) {
				l := listenCounting(t, network)
				preview, result := runNarrowRoute(t, route, cfg, root, dial(network, l.addr), prior)
				if !strings.Contains(preview, label) {
					t.Errorf("approved preview lacks %q:\n%s", label, preview)
				}
				switch {
				case exposed && l.reached(500*time.Millisecond):
					t.Errorf("%s listener reached from an exposed run's %s command; result:\n%s", network, route, result)
				case exposed && !narrowedDialCompleted(route, network, result):
					t.Errorf("exposed %s command did not report a completed %s attempt (TCP must fail); result:\n%s", route, network, result)
				case !exposed && !l.reached(5*time.Second):
					t.Errorf("clean control: %s listener never reached; result:\n%s", network, result)
				}
			})
		}
	}
}
