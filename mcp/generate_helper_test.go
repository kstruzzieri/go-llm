package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/completion"
	"github.com/kstruzzieri/go-llm/provider"
)

// fimReqFor constructs a minimal FIM-shaped GenerateRequest for tests. It
// carries a literal-zero Temperature on purpose — FIM completions in import
// blocks rely on deterministic decoding, and the provider.Ptr round-trip is
// tested at TestRoutedGenerate_RoutingRequestShape.
func fimReqFor(model string) completion.GenerateRequest {
	return completion.GenerateRequest{
		Model:       model,
		Prompt:      "func add(a, b int) int {\n\treturn ",
		Suffix:      "\n}",
		Temperature: 0.0,
		NumPredict:  64,
		NumCtx:      8192,
		Stop:        []string{"<|endoftext|>"},
	}
}

// newServerWithRouter builds a minimal *Server whose only wired field is the
// router engine. routedGenerate and the fimGenerator closure consume the
// router via routerSnapshot, so this is sufficient to exercise the FIM
// routing semantics without standing up a full provider/registry stack.
func newServerWithRouter(eng *recordingRouteEngine) *Server {
	s := &Server{}
	s.router = eng
	return s
}

func TestRoutedGenerate_RejectsEmptyModel(t *testing.T) {
	eng := newRecordingRouteEngine("done")
	s := newServerWithRouter(eng)
	req := fimReqFor("")
	_, err := s.routedGenerate(context.Background(), req, provider.PriorityHigh, 0)
	if err == nil {
		t.Fatal("routedGenerate empty-model error = nil, want non-nil")
	}
	if got := routedGenerateCategory(err); got != generateToolConfig {
		t.Errorf("category = %q, want %q", got, generateToolConfig)
	}
	if !strings.Contains(err.Error(), "FIM-family") {
		t.Errorf("error = %q, want substring %q", err.Error(), "FIM-family")
	}
	if eng.called {
		t.Error("Router.Route invoked despite empty model")
	}
}

func TestRoutedGenerate_RouterUnavailable(t *testing.T) {
	s := &Server{} // router nil
	_, err := s.routedGenerate(context.Background(), fimReqFor("qwen3:8b"), provider.PriorityHigh, 0)
	if err == nil {
		t.Fatal("routedGenerate nil-router error = nil, want non-nil")
	}
	if got := routedGenerateCategory(err); got != generateToolConfig {
		t.Errorf("category = %q, want %q", got, generateToolConfig)
	}
}

func TestRoutedGenerate_RoutingRequestShape(t *testing.T) {
	eng := newRecordingRouteEngine("done")
	s := newServerWithRouter(eng)
	req := fimReqFor("qwen3:8b")
	plan, err := s.routedGenerate(context.Background(), req, provider.PriorityHigh, 0)
	if err != nil {
		t.Fatalf("routedGenerate error: %v", err)
	}
	if plan == nil {
		t.Fatal("routedGenerate returned nil plan")
	}
	rr := eng.last
	if rr.Model != "qwen3:8b" {
		t.Errorf("Model = %q, want %q", rr.Model, "qwen3:8b")
	}
	if rr.UseCase != "fim" {
		t.Errorf("UseCase = %q, want %q", rr.UseCase, "fim")
	}
	want := provider.CapGenerate | provider.CapInsert
	if rr.RequiredCaps != want {
		t.Errorf("RequiredCaps = %v, want %v", rr.RequiredCaps, want)
	}
	if rr.Suffix != req.Suffix {
		t.Errorf("Suffix = %q, want %q", rr.Suffix, req.Suffix)
	}
	if rr.Prompt != req.Prompt {
		t.Errorf("Prompt = %q, want %q", rr.Prompt, req.Prompt)
	}
	if rr.Priority != provider.PriorityHigh {
		t.Errorf("Priority = %v, want %v", rr.Priority, provider.PriorityHigh)
	}
	if len(rr.PreferredChain) != 0 {
		t.Errorf("PreferredChain = %v, want empty (FIM pin policy)", rr.PreferredChain)
	}
	// ExpectedOutput tracks req.NumPredict (the actual planned budget),
	// not the generic 200-token "fim" default — Router scoring + budget
	// gating must see the real output budget so tight-context requests
	// don't get over-reserved or rejected.
	if rr.ExpectedOutput != req.NumPredict {
		t.Errorf("ExpectedOutput = %d, want %d (req.NumPredict)", rr.ExpectedOutput, req.NumPredict)
	}
	if rr.Options.Temperature == nil {
		t.Fatal("Options.Temperature is nil, want non-nil pointer (FIM uses literal-zero temperature)")
	}
	if got := *rr.Options.Temperature; got != req.Temperature {
		t.Errorf("Options.Temperature = %v, want %v", got, req.Temperature)
	}
	if rr.Options.NumPredict != req.NumPredict {
		t.Errorf("Options.NumPredict = %d, want %d", rr.Options.NumPredict, req.NumPredict)
	}
	if rr.Options.NumCtx != req.NumCtx {
		t.Errorf("Options.NumCtx = %d, want %d", rr.Options.NumCtx, req.NumCtx)
	}
}

// TestRoutedGenerate_ExpectedOutputTracksNumPredict exercises both branches
// of the expectedOutput selection in routedGenerate: when req.NumPredict is
// set, it propagates verbatim; when unset (zero), the use-case default
// (DefaultExpectedOutput("fim") = 200) is the safety fallback.
func TestRoutedGenerate_ExpectedOutputTracksNumPredict(t *testing.T) {
	t.Run("explicit NumPredict propagates", func(t *testing.T) {
		eng := newRecordingRouteEngine("done")
		s := newServerWithRouter(eng)
		req := fimReqFor("qwen3:8b")
		req.NumPredict = 8 // tight-context smoke-test budget
		if _, err := s.routedGenerate(context.Background(), req, provider.PriorityHigh, 0); err != nil {
			t.Fatalf("routedGenerate error: %v", err)
		}
		if eng.last.ExpectedOutput != 8 {
			t.Errorf("ExpectedOutput = %d, want 8 (req.NumPredict)", eng.last.ExpectedOutput)
		}
	})
	t.Run("zero NumPredict falls back to use-case default", func(t *testing.T) {
		eng := newRecordingRouteEngine("done")
		s := newServerWithRouter(eng)
		req := fimReqFor("qwen3:8b")
		req.NumPredict = 0
		if _, err := s.routedGenerate(context.Background(), req, provider.PriorityHigh, 0); err != nil {
			t.Fatalf("routedGenerate error: %v", err)
		}
		if want := provider.DefaultExpectedOutput("fim"); eng.last.ExpectedOutput != want {
			t.Errorf("ExpectedOutput = %d, want %d (DefaultExpectedOutput(fim) fallback)", eng.last.ExpectedOutput, want)
		}
	})
}

func TestRoutedGenerate_StreamingAddsCapStream(t *testing.T) {
	eng := newRecordingRouteEngine("done")
	s := newServerWithRouter(eng)
	_, err := s.routedGenerate(context.Background(), fimReqFor("qwen3:8b"), provider.PriorityHigh, provider.CapStream)
	if err != nil {
		t.Fatalf("routedGenerate error: %v", err)
	}
	want := provider.CapGenerate | provider.CapInsert | provider.CapStream
	if eng.last.RequiredCaps != want {
		t.Errorf("RequiredCaps = %v, want %v", eng.last.RequiredCaps, want)
	}
}

func TestRoutedGenerate_PriorityForwarded(t *testing.T) {
	for _, p := range []provider.Priority{provider.PriorityNormal, provider.PriorityHigh, provider.PriorityCritical} {
		t.Run(p.String(), func(t *testing.T) {
			eng := newRecordingRouteEngine("done")
			s := newServerWithRouter(eng)
			if _, err := s.routedGenerate(context.Background(), fimReqFor("qwen3:8b"), p, 0); err != nil {
				t.Fatalf("routedGenerate error: %v", err)
			}
			if eng.last.Priority != p {
				t.Errorf("Priority = %v, want %v", eng.last.Priority, p)
			}
		})
	}
}

func TestRoutedGenerate_RouteErrorCategorised(t *testing.T) {
	eng := newRecordingRouteEngine("done")
	eng.routeErr = errors.New("no candidates")
	s := newServerWithRouter(eng)
	_, err := s.routedGenerate(context.Background(), fimReqFor("qwen3:8b"), provider.PriorityHigh, 0)
	if err == nil {
		t.Fatal("routedGenerate route-error = nil, want non-nil")
	}
	if got := routedGenerateCategory(err); got != generateToolRouter {
		t.Errorf("category = %q, want %q", got, generateToolRouter)
	}
	if !errors.Is(err, eng.routeErr) {
		t.Errorf("Unwrap chain does not preserve original route error")
	}
}

// TestFIMGenerator_GenerateOmitsCapStream asserts the non-streaming closure
// passes extraCaps = 0 to routedGenerate, leaving CapStream OFF in the
// recorded RoutingRequest. Spec §6 makes CapStream streaming-only;
// over-requesting it on Generate would make the Router over-filter.
func TestFIMGenerator_GenerateOmitsCapStream(t *testing.T) {
	eng := newRecordingRouteEngine("hello")
	s := newServerWithRouter(eng)
	gen := s.fimGenerator(provider.PriorityHigh)
	res, err := gen.Generate(context.Background(), fimReqFor("qwen3:8b"))
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}
	if res.Response != "hello" {
		t.Errorf("Response = %q, want %q", res.Response, "hello")
	}
	if eng.last.Priority != provider.PriorityHigh {
		t.Errorf("recorded Priority = %v, want PriorityHigh", eng.last.Priority)
	}
	wantCaps := provider.CapGenerate | provider.CapInsert
	if eng.last.RequiredCaps != wantCaps {
		t.Errorf("Generate RequiredCaps = %v, want %v (must NOT include CapStream)", eng.last.RequiredCaps, wantCaps)
	}
	if eng.last.RequiredCaps&provider.CapStream != 0 {
		t.Errorf("Generate RequiredCaps included CapStream; non-streaming path must pass extraCaps = 0")
	}
	// Outcome propagation guard for the structured #82 drift telemetry seam.
	// recordingRouteEngine's RoutePlan returns a non-nil RouteOutcome on
	// successful execution (provider/route_plan.go handleResult); a regression
	// that drops translateRouteOutcome would silently leave Outcome nil here.
	if res.Outcome == nil {
		t.Fatal("res.Outcome is nil; mcpFIMGenerator must translate provider.RouteOutcome")
	}
	if want := "fake/qwen3:8b"; res.Outcome.PlannedModel != want {
		t.Errorf("Outcome.PlannedModel = %q, want %q", res.Outcome.PlannedModel, want)
	}
	// Drift-detector contract (per completion.RouteOutcome doc): on a
	// successful no-fallback route, the qualified PlannedModel string
	// must equal Provider+"/"+Model. If this fails, either the format
	// invariants are wrong (PlannedModel unqualified, or Provider/Model
	// qualified) or RouteOutcome translation dropped the provider
	// component.
	if drift := res.Outcome.PlannedModel != res.Provider+"/"+res.Model; drift {
		t.Errorf("drift detector reported drift on a no-fallback success: PlannedModel=%q vs %q+\"/\"+%q", res.Outcome.PlannedModel, res.Provider, res.Model)
	}
}

// TestFIMGenerator_GenerateStreamRequiresCapStream asserts the streaming
// closure passes extraCaps = provider.CapStream to routedGenerate, and
// that the chunk stream observed by the user callback is byte-identical
// to the upstream provider chunk sequence with no wrapping. Together with
// TestFIMGenerator_GenerateOmitsCapStream this proves the streaming bit
// is set ONLY by GenerateStream and never leaks into the non-streaming
// path.
func TestFIMGenerator_GenerateStreamRequiresCapStream(t *testing.T) {
	// recordingRouteEngine returns a single-chunk stream by default; the
	// chunk parity assertion verifies the user-callback sequence is the
	// same as the upstream provider chunk sequence with no extra wrapping.
	eng := newRecordingRouteEngine("hello")
	s := newServerWithRouter(eng)
	gen := s.fimGenerator(provider.PriorityHigh)

	var (
		got       []string
		doneSeen  bool
		doneCount int
	)
	res, err := gen.GenerateStream(context.Background(), fimReqFor("qwen3:8b"), func(ch completion.GenerateChunk) error {
		got = append(got, ch.Response)
		if ch.Done {
			doneSeen = true
			doneCount++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("GenerateStream error: %v", err)
	}
	if want := []string{"hello"}; !equalStrings(got, want) {
		t.Errorf("chunks = %v, want %v", got, want)
	}
	if res.Response != "hello" {
		t.Errorf("aggregated Response = %q, want %q", res.Response, "hello")
	}
	if !doneSeen {
		t.Error("no chunk with Done=true; Generator contract requires final chunk Done=true on success")
	}
	if doneCount != 1 {
		t.Errorf("Done=true chunks = %d, want exactly 1", doneCount)
	}
	wantCaps := provider.CapGenerate | provider.CapInsert | provider.CapStream
	if eng.last.RequiredCaps != wantCaps {
		t.Errorf("GenerateStream RequiredCaps = %v, want %v", eng.last.RequiredCaps, wantCaps)
	}
	if eng.last.RequiredCaps&provider.CapStream == 0 {
		t.Errorf("GenerateStream RequiredCaps missing CapStream; streaming path must pass extraCaps = provider.CapStream")
	}
	// Outcome propagation guard: ExecuteGenerateStream stamps RouteOutcome on
	// the terminal Done chunk; mcpFIMGenerator captures it and translates it
	// into completion.RouteOutcome via resultFromAggregatedStream. A regression
	// that drops the capture would leave res.Outcome nil silently.
	if res.Outcome == nil {
		t.Fatal("res.Outcome is nil; streaming path must capture and translate provider.RouteOutcome from the terminal chunk")
	}
	if want := "fake/qwen3:8b"; res.Outcome.PlannedModel != want {
		t.Errorf("Outcome.PlannedModel = %q, want %q", res.Outcome.PlannedModel, want)
	}
	// Drift-detector contract on the streaming path: the qualified
	// PlannedModel string must equal Provider+"/"+Model on a no-fallback
	// success. Catches regressions in resultFromAggregatedStream's
	// Provider population (the streaming sibling of the same assertion in
	// TestFIMGenerator_GenerateOmitsCapStream).
	if drift := res.Outcome.PlannedModel != res.Provider+"/"+res.Model; drift {
		t.Errorf("drift detector reported drift on a no-fallback streaming success: PlannedModel=%q vs %q+\"/\"+%q", res.Outcome.PlannedModel, res.Provider, res.Model)
	}
}

func TestFIMGenerator_GenerateRejectsEmptyModelEarly(t *testing.T) {
	eng := newRecordingRouteEngine("done")
	s := newServerWithRouter(eng)
	gen := s.fimGenerator(provider.PriorityHigh)
	_, err := gen.Generate(context.Background(), fimReqFor(""))
	if err == nil {
		t.Fatal("Generate empty-model error = nil, want non-nil")
	}
	if got := routedGenerateCategory(err); got != generateToolConfig {
		t.Errorf("category = %q, want %q", got, generateToolConfig)
	}
	if eng.called {
		t.Error("Router.Route invoked despite empty model")
	}
}

func TestFIMGenerator_GenerateStreamEnforcesMaxBytes(t *testing.T) {
	t.Run("exact boundary passes", func(t *testing.T) {
		eng := newRecordingRouteEngine("12345")
		s := newServerWithRouter(eng)
		gen := &mcpFIMGenerator{server: s, priority: provider.PriorityHigh, maxStreamBytes: 5}

		var got []string
		res, err := gen.GenerateStream(context.Background(), fimReqFor("qwen3:8b"), func(ch completion.GenerateChunk) error {
			got = append(got, ch.Response)
			return nil
		})
		if err != nil {
			t.Fatalf("GenerateStream error = %v, want nil", err)
		}
		if res.Response != "12345" {
			t.Errorf("Response = %q, want %q", res.Response, "12345")
		}
		if !equalStrings(got, []string{"12345"}) {
			t.Errorf("chunks = %v, want [12345]", got)
		}
	})

	t.Run("exceeds limit fails without forwarding offending chunk", func(t *testing.T) {
		eng := newRecordingRouteEngine("123456")
		s := newServerWithRouter(eng)
		gen := &mcpFIMGenerator{server: s, priority: provider.PriorityHigh, maxStreamBytes: 5}

		var called int
		res, err := gen.GenerateStream(context.Background(), fimReqFor("qwen3:8b"), func(completion.GenerateChunk) error {
			called++
			return nil
		})
		if !errors.Is(err, provider.ErrCollectLimitExceeded) {
			t.Fatalf("GenerateStream error = %v, want ErrCollectLimitExceeded", err)
		}
		if got := routedGenerateCategory(err); got != generateToolOllama {
			t.Errorf("category = %q, want %q", got, generateToolOllama)
		}
		if called != 0 {
			t.Errorf("callback invoked %d times, want 0", called)
		}
		if res.Response != "" {
			t.Errorf("Response = %q, want empty on limit error", res.Response)
		}
	})
}

// equalStrings is redeclared locally to keep mcp tests from depending on
// completion test fixtures (different package). Trivial slice equality.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
