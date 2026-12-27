package provider

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

type countingSelfReviewProvider struct {
	name       string
	models     []ModelInfo
	modelsHits atomic.Int32
	chatHits   atomic.Int32
	streamHits atomic.Int32
	chatErr    error
	streamErr  error
	streamPre  string // non-empty delivers visible content before streamErr
}

func (p *countingSelfReviewProvider) Name() string { return p.name }
func (p *countingSelfReviewProvider) Capabilities() Capability {
	return CapChat | CapGenerate | CapStream | CapToolCall
}
func (p *countingSelfReviewProvider) Health(context.Context) error { return nil }
func (p *countingSelfReviewProvider) Models(context.Context) ([]ModelInfo, error) {
	p.modelsHits.Add(1)
	return p.models, nil
}
func (p *countingSelfReviewProvider) Chat(_ context.Context, req ChatRequest) (*ChatResponse, error) {
	p.chatHits.Add(1)
	if p.chatErr != nil {
		return nil, p.chatErr
	}
	return &ChatResponse{Provider: p.name, Model: req.Model, Content: "ok", Done: true}, nil
}
func (p *countingSelfReviewProvider) ChatStream(_ context.Context, req ChatRequest, fn func(ChatResponse) error) error {
	p.streamHits.Add(1)
	if p.streamPre != "" {
		if err := fn(ChatResponse{Provider: p.name, Model: req.Model, Content: p.streamPre}); err != nil {
			return err
		}
	}
	if p.streamErr != nil {
		return p.streamErr
	}
	return fn(ChatResponse{Provider: p.name, Model: req.Model, Content: "ok", Done: true})
}
func (p *countingSelfReviewProvider) Generate(_ context.Context, req GenerateRequest) (*GenerateResponse, error) {
	return &GenerateResponse{Provider: p.name, Model: req.Model, Response: "ok", Done: true}, nil
}
func (p *countingSelfReviewProvider) GenerateStream(_ context.Context, req GenerateRequest, fn func(GenerateResponse) error) error {
	return fn(GenerateResponse{Provider: p.name, Model: req.Model, Response: "ok", Done: true})
}
func (p *countingSelfReviewProvider) Embed(_ context.Context, req EmbedRequest) (*EmbedResponse, error) {
	return &EmbedResponse{Provider: p.name, Model: req.Model, Embeddings: [][]float64{{1}}}, nil
}

type countingCapProber struct {
	probeHits atomic.Int32
}

func (p *countingCapProber) DetectKind(context.Context, string) (*fingerprint.KindDetection, error) {
	return &fingerprint.KindDetection{}, nil
}
func (p *countingCapProber) ProbeChat(context.Context, string, interface{}) (*fingerprint.ChatMetrics, error) {
	return &fingerprint.ChatMetrics{}, nil
}
func (p *countingCapProber) ProbeEmbedding(context.Context, string) (*fingerprint.EmbeddingMetrics, error) {
	return &fingerprint.EmbeddingMetrics{}, nil
}
func (p *countingCapProber) ProbeCapabilities(context.Context, string, fingerprint.CapabilityProbeRequest) (fingerprint.CapabilityProbeResult, error) {
	p.probeHits.Add(1)
	return fingerprint.CapabilityProbeResult{
		Requests: 1,
		Answers: []fingerprint.ProbeAnswer{{
			Capability: "tool_call",
			Source:     fingerprint.EvidenceSourceProbe,
			Kind:       fingerprint.EvidenceKindAnswer,
			State:      fingerprint.CapProbeYes,
		}},
	}, nil
}

func TestSelfReviewPolicyAndErrors(t *testing.T) {
	if got := SelfReviewAllow.String(); got != "allow" {
		t.Fatalf("SelfReviewAllow.String() = %q", got)
	}
	if got := SelfReviewRefuse.String(); got != "refuse" {
		t.Fatalf("SelfReviewRefuse.String() = %q", got)
	}
	if got := SelfReviewPolicy(99).String(); got != "unknown" {
		t.Fatalf("unknown policy String() = %q", got)
	}

	err := &SelfReviewRefusedError{
		Candidate:     ModelIdentity{Key: ModelKey{Provider: "p", Model: "bad\nmodel"}},
		Author:        ModelIdentity{Key: ModelKey{Provider: "p", Model: "bad\nmodel"}},
		UseCase:       "code-review",
		Chain:         []string{"p/a", "p/b", "p/c", "p/d"},
		Model:         "p/a",
		AfterFallback: true,
		PrimaryClass:  ErrorClass5xx,
	}
	if !errors.Is(err, ErrSelfReviewRefused) {
		t.Fatal("errors.Is(err, ErrSelfReviewRefused) = false, want true")
	}
	if IsInfrastructureError(err) {
		t.Fatal("IsInfrastructureError(SelfReviewRefusedError) = true, want false")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("SelfReviewRefusedError.Error() must escape control chars: %q", msg)
	}
	for _, want := range []string{"after fallback", "5xx", "code-review", "+1 more"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("SelfReviewRefusedError.Error() = %q, want %q", msg, want)
		}
	}
}

func TestRouteOutcomeSelfReviewJSONRoundTrip(t *testing.T) {
	plain := RouteOutcome{
		PlannedModel: ModelKey{Provider: "p", Model: "m"},
		ActualModel:  ModelKey{Provider: "p", Model: "m"},
	}
	rawPlain, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawPlain), "self_review") {
		t.Fatalf("false SelfReview should be omitted from JSON: %s", rawPlain)
	}

	flagged := plain
	flagged.SelfReview = true
	rawFlagged, err := json.Marshal(flagged)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawFlagged), `"self_review":true`) {
		t.Fatalf("true SelfReview missing from JSON: %s", rawFlagged)
	}
	var decoded RouteOutcome
	if err := json.Unmarshal(rawFlagged, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.SelfReview {
		t.Fatalf("decoded.SelfReview = false, want true")
	}
}

func TestRouterChainSelfReviewRefuseZeroTrafficNoDowngrade(t *testing.T) {
	ctx := context.Background()
	authorProv := &countingSelfReviewProvider{
		name:   "author-ep",
		models: []ModelInfo{{Name: "gemma4:31b", ContextWindow: 32768}},
	}
	fallbackProv := &countingSelfReviewProvider{
		name:   "small-ep",
		models: []ModelInfo{{Name: "qwen3:8b", ContextWindow: 32768}},
	}
	provReg := NewRegistry()
	if err := provReg.Register(authorProv); err != nil {
		t.Fatal(err)
	}
	if err := provReg.Register(fallbackProv); err != nil {
		t.Fatal(err)
	}

	prober := &countingCapProber{}
	authorBind, _ := EvidenceBindingFor("http://127.0.0.1:11434", "openai-compat")
	fallbackBind, _ := EvidenceBindingFor("http://127.0.0.1:11435", "openai-compat")
	evStore := newEvidenceLog(t)
	mr, err := NewModelRegistry(
		provReg,
		nil,
		WithEvidenceLog(evStore, func(name string) (EvidenceBinding, bool) {
			switch name {
			case "author-ep":
				return authorBind, true
			case "small-ep":
				return fallbackBind, true
			default:
				return EvidenceBinding{}, false
			}
		}),
		WithCapabilityProber(func(context.Context, ModelKey, *ModelInfo, Provider) (*FingerprintProberSpec, error) {
			return &FingerprintProberSpec{Prober: prober}, nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(mr, provReg)
	cleanupRouter(t, router)

	authorID := mr.IdentityFor(ModelKey{Provider: "author-ep", Model: "gemma4:31b"}, "")
	_, err = router.Route(ctx, RoutingRequest{
		UseCase:          "code-review",
		PreferredChain:   []string{"author-ep/gemma4:31b", "small-ep/qwen3:8b"},
		StrictChain:      false,
		RequiredCaps:     CapChat | CapStream | CapToolCall,
		Messages:         []ChatMessage{{Role: "user", Content: "review diff"}},
		SelfReviewPolicy: SelfReviewRefuse,
		AuthorModels:     []ModelIdentity{authorID},
	})
	var refused *SelfReviewRefusedError
	if !errors.Is(err, ErrSelfReviewRefused) || !errors.As(err, &refused) {
		t.Fatalf("Route() err = %v, want SelfReviewRefusedError", err)
	}
	if refused.AfterFallback {
		t.Fatalf("refused.AfterFallback = true, want false")
	}
	if authorProv.modelsHits.Load() != 0 || fallbackProv.modelsHits.Load() != 0 {
		t.Fatalf("Models hits = (%d, %d), want (0, 0)", authorProv.modelsHits.Load(), fallbackProv.modelsHits.Load())
	}
	if prober.probeHits.Load() != 0 {
		t.Fatalf("probeHits = %d, want 0", prober.probeHits.Load())
	}
}

func TestRouterChainSelfReviewExecutionFallback(t *testing.T) {
	ctx := context.Background()
	makeSetup := func(primaryErr error, streamPre string) (*Router, *ModelRegistry, *countingSelfReviewProvider, *countingSelfReviewProvider, *countingSelfReviewProvider) {
		primary := &countingSelfReviewProvider{
			name:      "reviewer",
			models:    []ModelInfo{{Name: "rev-model", ContextWindow: 32768}},
			chatErr:   primaryErr,
			streamErr: primaryErr,
			streamPre: streamPre,
		}
		author := &countingSelfReviewProvider{
			name:   "author",
			models: []ModelInfo{{Name: "auth-model", ContextWindow: 32768}},
		}
		tiny := &countingSelfReviewProvider{
			name:   "tiny",
			models: []ModelInfo{{Name: "tiny-model", ContextWindow: 32768}},
		}
		provReg := NewRegistry()
		for _, p := range []Provider{primary, author, tiny} {
			if err := provReg.Register(p); err != nil {
				t.Fatal(err)
			}
		}
		mr, err := NewModelRegistry(provReg, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range []ModelKey{
			{Provider: "reviewer", Model: "rev-model"},
			{Provider: "author", Model: "auth-model"},
			{Provider: "tiny", Model: "tiny-model"},
		} {
			seedChainProfile(t, mr, &ModelProfile{
				Key:           k,
				Caps:          CapChat | CapStream,
				Quality:       TierGood,
				Speed:         TierGood,
				ContextWindow: 32768,
			})
		}
		r := NewRouter(mr, provReg)
		cleanupRouter(t, r)
		return r, mr, primary, author, tiny
	}

	t.Run("SelfReviewAllow stamps RouteOutcome.SelfReview on execution fallback", func(t *testing.T) {
		infraErr := &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
		router, mr, _, author, _ := makeSetup(infraErr, "")
		authorID := mr.IdentityFor(ModelKey{Provider: "author", Model: "auth-model"}, "")

		req := RoutingRequest{
			UseCase:          "code-review",
			PreferredChain:   []string{"reviewer/rev-model", "author/auth-model", "tiny/tiny-model"},
			StrictChain:      true,
			RequiredCaps:     CapChat | CapStream,
			Messages:         []ChatMessage{{Role: "user", Content: "review"}},
			SelfReviewPolicy: SelfReviewAllow,
			AuthorModels:     []ModelIdentity{authorID},
		}
		plan, err := router.Route(ctx, req)
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if plan.SelfReview {
			t.Fatalf("plan.SelfReview = true for non-author primary, want false")
		}
		if len(plan.Fallbacks) < 1 || !plan.Fallbacks[0].SelfReview {
			t.Fatalf("plan.Fallbacks[0].SelfReview = false, want true")
		}
		var notices int
		plan.SetSelfReviewFallbackNotice(func(key ModelKey) {
			notices++
			if key != authorID.Key || author.chatHits.Load() != 0 {
				t.Errorf("fallback notice for %v after %d author calls", key, author.chatHits.Load())
			}
		})
		resp, err := plan.ExecuteChat(ctx)
		if err != nil {
			t.Fatalf("ExecuteChat: %v", err)
		}
		if resp.RouteOutcome == nil || !resp.RouteOutcome.SelfReview || resp.RouteOutcome.FallbacksUsed != 1 {
			t.Fatalf("ExecuteChat outcome = %+v, want SelfReview=true FallbacksUsed=1", resp.RouteOutcome)
		}
		if notices != 1 {
			t.Errorf("fallback notices = %d, want 1", notices)
		}

		// Also verify ExecuteChatStream stamps Done chunk's RouteOutcome.SelfReview.
		plan2, err := router.Route(ctx, req)
		if err != nil {
			t.Fatalf("Route stream: %v", err)
		}
		var doneOutcome *RouteOutcome
		if err := plan2.ExecuteChatStream(ctx, func(ch ChatResponse) error {
			if ch.Done {
				doneOutcome = ch.RouteOutcome
			}
			return nil
		}); err != nil {
			t.Fatalf("ExecuteChatStream: %v", err)
		}
		if doneOutcome == nil || !doneOutcome.SelfReview || doneOutcome.FallbacksUsed != 1 {
			t.Fatalf("ExecuteChatStream outcome = %+v, want SelfReview=true FallbacksUsed=1", doneOutcome)
		}
		if author.chatHits.Load() != 1 || author.streamHits.Load() != 1 {
			t.Fatalf("author hits = (%d, %d), want (1, 1)", author.chatHits.Load(), author.streamHits.Load())
		}
	})

	t.Run("SelfReviewRefuse truncates at author fallback and fails closed without downgrading to tiny", func(t *testing.T) {
		infraErr := &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
		router, mr, _, author, tiny := makeSetup(infraErr, "")
		authorID := mr.IdentityFor(ModelKey{Provider: "author", Model: "auth-model"}, "")

		req := RoutingRequest{
			UseCase:          "code-review",
			PreferredChain:   []string{"reviewer/rev-model", "author/auth-model", "tiny/tiny-model"},
			StrictChain:      true,
			RequiredCaps:     CapChat | CapStream,
			Messages:         []ChatMessage{{Role: "user", Content: "review"}},
			SelfReviewPolicy: SelfReviewRefuse,
			AuthorModels:     []ModelIdentity{authorID},
		}
		plan, err := router.Route(ctx, req)
		if err != nil {
			t.Fatalf("Route: %v", err)
		}
		if len(plan.Fallbacks) != 0 {
			t.Fatalf("plan.Fallbacks len = %d, want 0 (truncated before author fallback)", len(plan.Fallbacks))
		}

		_, err = plan.ExecuteChat(ctx)
		var refused *SelfReviewRefusedError
		if !errors.Is(err, ErrSelfReviewRefused) || !errors.As(err, &refused) {
			t.Fatalf("ExecuteChat err = %v, want SelfReviewRefusedError", err)
		}
		if !refused.AfterFallback || refused.PrimaryClass != ErrorClass5xx {
			t.Fatalf("refused = %+v, want AfterFallback=true PrimaryClass=5xx", refused)
		}

		plan2, err := router.Route(ctx, req)
		if err != nil {
			t.Fatalf("Route stream: %v", err)
		}
		err = plan2.ExecuteChatStream(ctx, func(ChatResponse) error { return nil })
		refused = nil
		if !errors.Is(err, ErrSelfReviewRefused) || !errors.As(err, &refused) || !refused.AfterFallback {
			t.Fatalf("ExecuteChatStream err = %v, want AfterFallback SelfReviewRefusedError", err)
		}
		if author.chatHits.Load() != 0 || author.streamHits.Load() != 0 || tiny.chatHits.Load() != 0 || tiny.streamHits.Load() != 0 {
			t.Fatalf("fallback providers must not be contacted: author=(%d,%d) tiny=(%d,%d)",
				author.chatHits.Load(), author.streamHits.Load(), tiny.chatHits.Load(), tiny.streamHits.Load())
		}
	})

	t.Run("SelfReviewRefuse does not mask non-infra 400 or post-delivery stream failure", func(t *testing.T) {
		badReq := &HTTPStatusError{StatusCode: 400, Status: "400 Bad Request"}
		router, mr, _, _, _ := makeSetup(badReq, "")
		authorID := mr.IdentityFor(ModelKey{Provider: "author", Model: "auth-model"}, "")
		req := RoutingRequest{
			UseCase:          "code-review",
			PreferredChain:   []string{"reviewer/rev-model", "author/auth-model"},
			StrictChain:      true,
			RequiredCaps:     CapChat | CapStream,
			Messages:         []ChatMessage{{Role: "user", Content: "review"}},
			SelfReviewPolicy: SelfReviewRefuse,
			AuthorModels:     []ModelIdentity{authorID},
		}
		plan, err := router.Route(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = plan.ExecuteChat(ctx)
		if errors.Is(err, ErrSelfReviewRefused) {
			t.Fatalf("400 should not become ErrSelfReviewRefused: %v", err)
		}

		infraErr := &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
		router2, mr2, _, _, _ := makeSetup(infraErr, "partial visible chunk")
		req.AuthorModels = []ModelIdentity{mr2.IdentityFor(ModelKey{Provider: "author", Model: "auth-model"}, "")}
		plan2, err := router2.Route(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		err = plan2.ExecuteChatStream(ctx, func(ChatResponse) error { return nil })
		if errors.Is(err, ErrSelfReviewRefused) {
			t.Fatalf("post-delivery stream failure should not become ErrSelfReviewRefused: %v", err)
		}
	})
}

func TestRouterSelfReviewRefuseDigestAliasAndOpenBreaker(t *testing.T) {
	ctx := context.Background()

	t.Run("digest alias refuses after metadata lookup with zero probes", func(t *testing.T) {
		ollamaProv := &countingSelfReviewProvider{
			name: "ollama",
			models: []ModelInfo{
				{Name: "review-copy:latest", Digest: "sha256:same-weights", ContextWindow: 32768},
				{Name: "other:latest", Digest: "sha256:other-weights", ContextWindow: 32768},
			},
		}
		provReg := NewRegistry()
		if err := provReg.Register(ollamaProv); err != nil {
			t.Fatal(err)
		}
		prober := &countingCapProber{}
		bind, _ := EvidenceBindingFor("http://127.0.0.1:11434", "ollama")
		mr, err := NewModelRegistry(
			provReg,
			nil,
			WithEvidenceLog(newEvidenceLog(t), func(name string) (EvidenceBinding, bool) {
				return bind, name == "ollama"
			}),
			WithCapabilityProber(func(context.Context, ModelKey, *ModelInfo, Provider) (*FingerprintProberSpec, error) {
				return &FingerprintProberSpec{Prober: prober}, nil
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		mr.SetCapabilityFloor(func(ModelKey) []string { return []string{"chat", "stream"} })
		router := NewRouter(mr, provReg)
		cleanupRouter(t, router)

		authorID := mr.IdentityFor(ModelKey{Provider: "ollama", Model: "gemma4:latest"}, "sha256:same-weights")
		_, err = router.Route(ctx, RoutingRequest{
			UseCase:          "code-review",
			PreferredChain:   []string{"ollama/review-copy:latest", "ollama/other:latest"},
			StrictChain:      true,
			RequiredCaps:     CapChat | CapStream | CapToolCall,
			Messages:         []ChatMessage{{Role: "user", Content: "review"}},
			SelfReviewPolicy: SelfReviewRefuse,
			AuthorModels:     []ModelIdentity{authorID},
		})
		if !errors.Is(err, ErrSelfReviewRefused) {
			t.Fatalf("Route(digest alias) err = %v, want ErrSelfReviewRefused", err)
		}
		if prober.probeHits.Load() != 0 {
			t.Fatalf("probeHits = %d, want 0 (never probe authoring digest alias)", prober.probeHits.Load())
		}
	})

	t.Run("statically eliminated author with open breaker falls through to non-author", func(t *testing.T) {
		mr, provReg := newChainTestRegistry(t,
			ModelKey{Provider: "author", Model: "m1"},
			ModelKey{Provider: "reviewer", Model: "m2"},
		)
		router := NewRouter(mr, provReg)
		cleanupRouter(t, router)

		// Trip author's circuit breaker so normal selection eliminates it.
		infraErr := &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
		for range 3 {
			router.RecordFailure(ModelKey{Provider: "author", Model: "m1"}, infraErr)
		}

		authorID := mr.IdentityFor(ModelKey{Provider: "author", Model: "m1"}, "")
		plan, err := router.Route(ctx, RoutingRequest{
			UseCase:          "code-review",
			PreferredChain:   []string{"author/m1", "reviewer/m2"},
			StrictChain:      true,
			RequiredCaps:     CapChat | CapStream,
			Messages:         []ChatMessage{{Role: "user", Content: "review"}},
			SelfReviewPolicy: SelfReviewRefuse,
			AuthorModels:     []ModelIdentity{authorID},
		})
		if err != nil {
			t.Fatalf("Route with open author breaker = %v, want fallback to reviewer/m2", err)
		}
		if plan.Profile.Key != (ModelKey{Provider: "reviewer", Model: "m2"}) || plan.SelfReview {
			t.Fatalf("plan = (%v, SelfReview=%v), want reviewer/m2 false", plan.Profile.Key, plan.SelfReview)
		}
	})
}

func TestRouterGlobalNonChainSelfReviewRefuse(t *testing.T) {
	ctx := context.Background()
	authorProv := &countingSelfReviewProvider{
		name:   "author",
		models: []ModelInfo{{Name: "big-model", ContextWindow: 32768}},
	}
	otherProv := &countingSelfReviewProvider{
		name:   "other",
		models: []ModelInfo{{Name: "small-model", ContextWindow: 32768}},
	}
	provReg := NewRegistry()
	if err := provReg.Register(authorProv); err != nil {
		t.Fatal(err)
	}
	if err := provReg.Register(otherProv); err != nil {
		t.Fatal(err)
	}
	mr, err := NewModelRegistry(provReg, nil)
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(mr, provReg)
	cleanupRouter(t, router)

	authorID := mr.IdentityFor(ModelKey{Provider: "author", Model: "big-model"}, "")

	// 1. Direct qualified Model selector refuses with zero Models() calls.
	_, err = router.Route(ctx, RoutingRequest{
		UseCase:          "code-review",
		Model:            "author/big-model",
		RequiredCaps:     CapChat | CapStream,
		Messages:         []ChatMessage{{Role: "user", Content: "review"}},
		SelfReviewPolicy: SelfReviewRefuse,
		AuthorModels:     []ModelIdentity{authorID},
	})
	if !errors.Is(err, ErrSelfReviewRefused) {
		t.Fatalf("direct qualified Route err = %v, want ErrSelfReviewRefused", err)
	}
	if authorProv.modelsHits.Load() != 0 {
		t.Fatalf("direct qualified Route Models hits = %d, want 0", authorProv.modelsHits.Load())
	}

	// A cold recommendation cannot rule out the author without contacting it.
	req := RoutingRequest{
		UseCase:          "code-review",
		RequiredCaps:     CapChat | CapStream,
		Messages:         []ChatMessage{{Role: "user", Content: "review"}},
		SelfReviewPolicy: SelfReviewRefuse,
		AuthorModels:     []ModelIdentity{authorID},
	}
	if err := provReg.AddModelToIndex("big-model", "author"); err != nil {
		t.Fatal(err)
	}
	noTraffic := func(t *testing.T) {
		t.Helper()
		if authorProv.modelsHits.Load() != 0 || otherProv.modelsHits.Load() != 0 {
			t.Errorf("unexpected discovery: author=%d other=%d", authorProv.modelsHits.Load(), otherProv.modelsHits.Load())
		}
	}
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		chain    []string
	}{
		{name: "cold recommendation"},
		{name: "provider-scoped recommendation", provider: "author"},
		{name: "bare selector", model: "big-model"},
		{name: "bare chain entry", chain: []string{"big-model"}},
		{name: "recommendation tail", chain: []string{"absent/missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authorProv.modelsHits.Store(0)
			otherProv.modelsHits.Store(0)
			rr := req
			rr.Provider, rr.Model, rr.PreferredChain = tc.provider, tc.model, tc.chain
			if _, err := router.Route(ctx, rr); !errors.Is(err, ErrSelfReviewRefused) {
				t.Errorf("Route = %v, want ErrSelfReviewRefused", err)
			}
			noTraffic(t)
		})
	}
	authorProv.modelsHits.Store(0)
	otherProv.modelsHits.Store(0)

	// Global Recommend where author outscores other refuses without downgrading.
	mr.SetCapabilityFloor(func(ModelKey) []string { return []string{"chat", "stream"} })
	seedChainProfile(t, mr, &ModelProfile{
		Key:           ModelKey{Provider: "author", Model: "big-model"},
		Caps:          CapChat | CapStream,
		Quality:       TierGreat,
		Speed:         TierGood,
		ContextWindow: 32768,
	})
	seedChainProfile(t, mr, &ModelProfile{
		Key:           ModelKey{Provider: "other", Model: "small-model"},
		Caps:          CapChat | CapStream,
		Quality:       TierBasic,
		Speed:         TierGood,
		ContextWindow: 32768,
	})
	_, err = router.Route(ctx, req)
	if !errors.Is(err, ErrSelfReviewRefused) {
		t.Fatalf("global Recommend Route err = %v, want ErrSelfReviewRefused", err)
	}
	noTraffic(t)

	// A better cached non-author must still win under the same policy.
	req.AuthorModels = []ModelIdentity{mr.IdentityFor(ModelKey{Provider: "other", Model: "small-model"}, "")}
	plan, err := router.Route(ctx, req)
	if err != nil || plan == nil || plan.Profile.Key != authorID.Key || plan.SelfReview || len(plan.Fallbacks) != 0 || plan.refusedFallback == nil {
		t.Fatalf("expected higher-ranked non-author with guarded fallback, plan=%v err=%v", plan, err)
	}
	noTraffic(t)

	// A statically disqualified author must not confine discovery to its
	// cached profile when another provider has an uncached reviewer.
	req.AuthorModels = []ModelIdentity{authorID}
	mr.invalidateProfile(ModelKey{Provider: "other", Model: "small-model"})
	for range 3 {
		router.RecordFailure(authorID.Key, &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"})
	}
	plan, err = router.Route(ctx, req)
	if err != nil || plan == nil || plan.Profile.Key.Provider != "other" || plan.SelfReview || otherProv.modelsHits.Load() == 0 {
		t.Fatalf("expected discovery of non-author with open author breaker, plan=%v err=%v", plan, err)
	}
}
