package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/hostgit"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// mockLLMServer serves Ollama (/api/tags, /api/show, /api/chat) and/or
// OpenAI-compatible (/v1/models, /v1/chat/completions) endpoints over HTTP for
// untagged cross-package wiring tests.
type mockLLMServer struct {
	srv            *httptest.Server
	mu             sync.Mutex
	ollamaModels   []mockOllamaModel
	compatModels   []string
	chatStatus     int
	chatReply      string
	chatStep       func(call int32) (status int, reply, thinking string)
	onChat         func(r *http.Request)
	totalRequests  atomic.Int32
	modelsRequests atomic.Int32
	chatRequests   atomic.Int32
}

type mockOllamaModel struct {
	Name   string
	Digest string
	Family string
}

func newMockLLMServer(t *testing.T, ollamaModels []mockOllamaModel, compatModels []string, reply string) *mockLLMServer {
	t.Helper()
	m := &mockLLMServer{
		ollamaModels: append([]mockOllamaModel(nil), ollamaModels...),
		compatModels: append([]string(nil), compatModels...),
		chatReply:    reply,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockLLMServer) url() string { return m.srv.URL }

func (m *mockLLMServer) resetCounts() {
	m.totalRequests.Store(0)
	m.modelsRequests.Store(0)
	m.chatRequests.Store(0)
}

func (m *mockLLMServer) setOllamaModels(models []mockOllamaModel) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ollamaModels = append([]mockOllamaModel(nil), models...)
}

func (m *mockLLMServer) setChatStatus(code int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chatStatus = code
}

func (m *mockLLMServer) handle(w http.ResponseWriter, r *http.Request) {
	m.totalRequests.Add(1)
	m.mu.Lock()
	ollamaModels := append([]mockOllamaModel(nil), m.ollamaModels...)
	compatModels := append([]string(nil), m.compatModels...)
	chatStatus := m.chatStatus
	chatReply := m.chatReply
	chatStep := m.chatStep
	onChat := m.onChat
	m.mu.Unlock()

	switch r.URL.Path {
	case "/api/tags":
		m.modelsRequests.Add(1)
		type tagEntry struct {
			Name   string `json:"name"`
			Digest string `json:"digest"`
		}
		entries := make([]tagEntry, 0, len(ollamaModels))
		for _, om := range ollamaModels {
			entries = append(entries, tagEntry{Name: om.Name, Digest: om.Digest})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"models": entries})
	case "/api/show":
		m.modelsRequests.Add(1)
		var req struct {
			Model string `json:"model"`
			Name  string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		want := req.Model
		if want == "" {
			want = req.Name
		}
		fam := "gemma4"
		for _, om := range ollamaModels {
			if om.Name == want || om.Name == want+":latest" || om.Name+":latest" == want {
				if om.Family != "" {
					fam = om.Family
				}
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"details":      map[string]any{"family": fam, "parameter_size": "31B", "quantization_level": "Q4_K_M"},
			"capabilities": []string{"completion", "tools"},
			"model_info":   map[string]any{fam + ".context_length": 32768},
		})
	case "/api/chat":
		m.chatRequests.Add(1)
		if onChat != nil {
			onChat(r)
		}
		if chatStatus >= 400 {
			http.Error(w, "backend error", chatStatus)
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   req.Model,
			"message": map[string]any{"role": "assistant", "content": chatReply},
			"done":    true,
		})
	case "/v1/models":
		m.modelsRequests.Add(1)
		if chatStatus == http.StatusServiceUnavailable && len(compatModels) == 0 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		type item struct {
			ID string `json:"id"`
		}
		data := make([]item, 0, len(compatModels))
		for _, id := range compatModels {
			data = append(data, item{ID: id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	case "/v1/chat/completions":
		callNum := m.chatRequests.Add(1)
		if onChat != nil {
			onChat(r)
		}
		var chatThinking string
		if chatStep != nil {
			chatStatus, chatReply, chatThinking = chatStep(callNum)
		}
		if chatStatus >= 400 {
			http.Error(w, "backend error", chatStatus)
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			delta := map[string]any{"role": "assistant"}
			if chatReply != "" || chatThinking == "" {
				delta["content"] = chatReply
			}
			if chatThinking != "" {
				delta["reasoning_content"] = chatThinking
			}
			chunk1 := map[string]any{
				"id":    "chatcmpl-1",
				"model": req.Model,
				"choices": []map[string]any{{
					"index": 0,
					"delta": delta,
				}},
			}
			b1, _ := json.Marshal(chunk1)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b1)
			chunk2 := map[string]any{
				"id":    "chatcmpl-1",
				"model": req.Model,
				"choices": []map[string]any{{
					"index":         0,
					"delta":         map[string]any{},
					"finish_reason": "stop",
				}},
			}
			b2, _ := json.Marshal(chunk2)
			chunk3 := map[string]any{
				"id":      "chatcmpl-1",
				"model":   req.Model,
				"choices": []map[string]any{},
				"usage": map[string]any{
					"prompt_tokens":     10,
					"completion_tokens": 5,
					"total_tokens":      15,
				},
			}
			b3, _ := json.Marshal(chunk3)
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", b2, b3)
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		msg := map[string]any{"role": "assistant", "content": chatReply}
		if chatThinking != "" {
			msg["reasoning_content"] = chatThinking
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-1",
			"model": req.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": "stop",
			}},
		})
	default:
		http.NotFound(w, r)
	}
}

func buildWiringSession(
	t *testing.T,
	cfg *config.Config,
	root string,
	evidenceLog fingerprint.EvidenceStore,
	extraTools ...agent.Tool,
) (*replSession, *providerbootstrap.Bundle) {
	t.Helper()
	ctx := context.Background()

	activeRoute, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		t.Fatalf("PlanAgentRoute: %v", err)
	}
	eff, err := providerbootstrap.Materialize(cfg, "", "", "")
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	planOpts := providerbootstrap.PlanOptions{CapabilityProbes: evidenceLog != nil}
	netPlan, err := providerbootstrap.BuildNetworkPlan(eff, []providerbootstrap.PlannedRoute{activeRoute}, planOpts)
	if err != nil {
		t.Fatalf("BuildNetworkPlan: %v", err)
	}
	gate := provider.NewDestinationGate()
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:        gate,
		Edges:       netPlan.Edges,
		Interactive: false,
		Out:         io.Discard,
	})
	if err != nil {
		t.Fatalf("newDestinationAdmission: %v", err)
	}
	if err := adm.ensure(ctx); err != nil {
		t.Fatalf("adm.ensure: %v", err)
	}

	bundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:          cfg,
		EvidenceLog:     evidenceLog,
		DestinationGate: gate,
		ActiveProviders: netPlan.ActiveProviders,
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	t.Cleanup(func() { _ = bundle.Close() })

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	s, _, err := openSession(ctx, dbPath, "user:wiring-test")
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	var obs *observedEvidenceRecorder
	if evidenceLog != nil {
		obs = newObservedEvidenceRecorder(evidenceLog, bundle.Effective)
	}
	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlanFor(activeRoute), obs)
	orch := agent.New(caller, agent.ContextManager{})
	rt, err := golemruntime.New(ctx, golemruntime.Options{
		Root:         root,
		System:       "test system",
		Tools:        extraTools,
		Orchestrator: orch,
		SessionStore: s.store,
	})
	if err != nil {
		t.Fatalf("golemruntime.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	sess := &replSession{
		root:          root,
		session:       s,
		orch:          orch,
		runtime:       rt,
		destAdmission: adm,
		maxSteps:      8,
		selection: modelSelection{
			effective: bundle.Effective,
			models:    bundle.Models,
			router:    bundle.Router,
			planOpts:  planOpts,
			chain:     activeRoute.Chain,
			useCase:   activeRoute.UseCase,
		},
	}
	sess.syncAuthorsFromSession()
	return sess, bundle
}

// Scenario 1: Default repo models.json same-model self-review with lazy
// code-review admission, pre-call visibility before HTTP contact, and no
// downgrade to fast/lightweight tiers.
func TestSelfReviewWiring_DefaultModelsJSONSameModel(t *testing.T) {
	ctx := context.Background()
	srv := newMockLLMServer(t,
		[]mockOllamaModel{
			{Name: "gemma4:31b", Digest: "sha256:gemma4-31b", Family: "gemma4"},
		},
		[]string{"gemma4:31b", "qwen3.6:35b-a3b", "qwen3.5:9b-mtp"},
		"review looks fine",
	)

	cfg, err := config.Load(filepath.Join("..", "..", "models.json"))
	if err != nil {
		t.Fatalf("Load(models.json): %v", err)
	}
	for name, pc := range cfg.Providers {
		pc.BaseURL = srv.url()
		cfg.Providers[name] = pc
	}

	// Startup network plan must NOT eagerly include "code-review".
	activeRoute, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := providerbootstrap.Materialize(cfg, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	startupPlan, err := providerbootstrap.BuildNetworkPlan(eff, []providerbootstrap.PlannedRoute{activeRoute}, providerbootstrap.PlanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range startupPlan.Edges {
		if edge.Purpose == config.UseCaseCodeReview {
			t.Fatalf("startup BuildNetworkPlan eagerly admitted %q: %+v", config.UseCaseCodeReview, startupPlan.Edges)
		}
	}

	sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)

	// Authoring turn runs on default agent model (llamacpp/gemma4:31b).
	var turnOut bytes.Buffer
	if _, err := runOnce(ctx, &turnOut, nil, sess, "implement feature", nil); err != nil {
		t.Fatalf("authoring runOnce: %v", err)
	}
	wantKey := provider.ModelKey{Provider: "llamacpp", Model: "gemma4:31b"}
	if len(sess.authorModels) != 1 || sess.authorModels[0].Key != wantKey {
		t.Fatalf("authorModels = %+v, want [%v]", sess.authorModels, wantKey)
	}

	// Verify the pre-call self-review notice is already written BEFORE /v1/chat/completions arrives.
	var reviewOut bytes.Buffer
	var noticeSeenBeforeHTTP atomic.Bool
	srv.mu.Lock()
	srv.onChat = func(*http.Request) {
		if strings.Contains(reviewOut.String(), "self-review") {
			noticeSeenBeforeHTTP.Store(true)
		}
	}
	srv.mu.Unlock()

	res, err := executeCodeReviewChat(ctx, sess, &reviewOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review the diff"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		allowAdmission: true,
	})
	if err != nil {
		t.Fatalf("executeCodeReviewChat: %v", err)
	}
	if !noticeSeenBeforeHTTP.Load() {
		t.Fatalf("pre-call self-review notice was not written before HTTP chat arrived; out=%q", reviewOut.String())
	}
	if res.Authorship != provider.AuthorshipSelfReview {
		t.Fatalf("Authorship = %q, want %q", res.Authorship, provider.AuthorshipSelfReview)
	}
	if res.RouteOutcome == nil || res.RouteOutcome.ActualModel != wantKey || !res.RouteOutcome.SelfReview {
		t.Fatalf("RouteOutcome = %+v, want %v with SelfReview=true (no downgrade)", res.RouteOutcome, wantKey)
	}
	if !strings.Contains(res.Label, "self-review") || !strings.Contains(res.Label, wantKey.String()) {
		t.Fatalf("Label = %q, want self-review label naming %s", res.Label, wantKey.String())
	}

	// Strict refusal on default models.json refuses with 0 HTTP requests and
	// NEVER downgrades from gemma4:31b to fast (qwen3.6:35b-a3b) or lightweight (qwen3.5:9b-mtp).
	srv.resetCounts()
	_, err = executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review the diff"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewRefuse,
		allowAdmission: true,
	})
	if !errors.Is(err, provider.ErrSelfReviewRefused) {
		t.Fatalf("default models.json SelfReviewRefuse err = %v, want ErrSelfReviewRefused", err)
	}
	if srv.totalRequests.Load() != 0 {
		t.Fatalf("default models.json SelfReviewRefuse HTTP requests = %d, want 0", srv.totalRequests.Load())
	}
}

// Scenario 2: Dual-alias, dual-adapter, ollama cp digest alias, and changed
// digest :latest re-pull.
func TestSelfReviewWiring_AliasesAdaptersAndDigests(t *testing.T) {
	ctx := context.Background()

	t.Run("dual provider alias on same openai-compat endpoint", func(t *testing.T) {
		sharedSrv := newMockLLMServer(t, nil, []string{"gemma4:latest"}, "ok")
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"author-p":   {BaseURL: sharedSrv.url(), APIFormat: "openai-compat"},
				"reviewer-p": {BaseURL: sharedSrv.url(), APIFormat: "openai-compat"},
			},
			Models: map[string]config.ModelConfig{
				"agent":    {Name: "gemma4:latest", Provider: "author-p", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
				"analysis": {Name: "gemma4:latest", Provider: "reviewer-p", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
			},
			Defaults: map[string]string{
				"agent":       "agent",
				"code-review": "analysis",
			},
		}
		sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
		if _, err := runOnce(ctx, io.Discard, nil, sess, "write code", nil); err != nil {
			t.Fatal(err)
		}
		sharedSrv.resetCounts()

		// Strict refusal refuses dual-alias with ZERO HTTP requests.
		_, err := executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
		}, nil, codeReviewOptions{policy: provider.SelfReviewRefuse, allowAdmission: true})
		if !errors.Is(err, provider.ErrSelfReviewRefused) {
			t.Fatalf("dual-alias refuse err = %v, want ErrSelfReviewRefused", err)
		}
		if sharedSrv.totalRequests.Load() != 0 {
			t.Fatalf("dual-alias refuse HTTP requests = %d, want 0", sharedSrv.totalRequests.Load())
		}
	})

	t.Run("dual adapter ollama untagged vs openai-compat latest on same endpoint", func(t *testing.T) {
		sharedSrv := newMockLLMServer(t,
			[]mockOllamaModel{{Name: "gemma4:latest", Digest: "sha256:dual", Family: "gemma4"}},
			[]string{"gemma4:latest"},
			"ok",
		)
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"ollama": {BaseURL: sharedSrv.url()},
				"compat": {BaseURL: sharedSrv.url(), APIFormat: "openai-compat"},
			},
			Models: map[string]config.ModelConfig{
				"agent":  {Name: "gemma4", Provider: "ollama", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
				"review": {Name: "gemma4:latest", Provider: "compat", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
			},
			Defaults: map[string]string{
				"agent":       "agent",
				"code-review": "review",
			},
		}
		sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
		if _, err := runOnce(ctx, io.Discard, nil, sess, "write code", nil); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		res, err := executeCodeReviewChat(ctx, sess, &out, provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
		}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true})
		if err != nil {
			t.Fatalf("dual-adapter allow: %v", err)
		}
		if res.Authorship != provider.AuthorshipSelfReview || !res.RouteOutcome.SelfReview {
			t.Fatalf("dual-adapter got (%q, SelfReview=%v), want self_review true", res.Authorship, res.RouteOutcome.SelfReview)
		}
	})

	t.Run("ollama cp digest alias and changed-digest latest repull", func(t *testing.T) {
		ollamaSrv := newMockLLMServer(t, []mockOllamaModel{
			{Name: "gemma4:latest", Digest: "sha256:aaa", Family: "gemma4"},
			{Name: "review-copy:latest", Digest: "sha256:aaa", Family: "gemma4"},
		}, nil, "ok")
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"ollama": {BaseURL: ollamaSrv.url()},
			},
			Models: map[string]config.ModelConfig{
				"agent":  {Name: "gemma4:latest", Provider: "ollama", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
				"review": {Name: "review-copy:latest", Provider: "ollama", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
			},
			Defaults: map[string]string{
				"agent":       "agent",
				"code-review": "review",
			},
		}
		sess, bundle := buildWiringSession(t, cfg, t.TempDir(), nil)
		if _, err := runOnce(ctx, io.Discard, nil, sess, "write code", nil); err != nil {
			t.Fatal(err)
		}

		// Digest alias (different model name, same sha256:aaa) => self_review.
		var out bytes.Buffer
		res, err := executeCodeReviewChat(ctx, sess, &out, provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
		}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true})
		if err != nil {
			t.Fatalf("digest alias review: %v", err)
		}
		if res.Authorship != provider.AuthorshipSelfReview || !res.RouteOutcome.SelfReview {
			t.Fatalf("digest alias got (%q, SelfReview=%v), want self_review true", res.Authorship, res.RouteOutcome.SelfReview)
		}

		// Re-pull gemma4:latest with a NEW digest sha256:bbb => different_model (quiet).
		ollamaSrv.setOllamaModels([]mockOllamaModel{
			{Name: "gemma4:latest", Digest: "sha256:bbb", Family: "gemma4"},
		})
		if _, err := bundle.Models.Refresh(ctx, provider.ModelKey{Provider: "ollama", Model: "gemma4:latest"}); err != nil {
			t.Fatalf("Refresh repulled model: %v", err)
		}
		var repullOut bytes.Buffer
		repullRes, err := executeCodeReviewChat(ctx, sess, &repullOut, provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
		}, nil, codeReviewOptions{
			policy:         provider.SelfReviewAllow,
			modelOverride:  "ollama/gemma4:latest",
			allowAdmission: true,
		})
		if err != nil {
			t.Fatalf("repulled review: %v", err)
		}
		if repullRes.Authorship != provider.AuthorshipDifferentModel || repullRes.RouteOutcome.SelfReview || repullOut.String() != "" || repullRes.Label != "" {
			t.Fatalf("repulled :latest got (%q, SelfReview=%v, out=%q, label=%q), want quiet different_model",
				repullRes.Authorship, repullRes.RouteOutcome.SelfReview, repullOut.String(), repullRes.Label)
		}
	})
}

// Scenario 3: Multi-author tracking across delegate_code, /model set, /new,
// /resume, /clear, and reviewRun isolation.
func TestSelfReviewWiring_MultiAuthorAndSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	srvA := newMockLLMServer(t, nil, []string{"model-a"}, "authored by A")
	srvB := newMockLLMServer(t, nil, []string{"model-b"}, "delegated to B")
	srvC := newMockLLMServer(t, nil, []string{"model-c"}, "reviewed by C")

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"pa": {BaseURL: srvA.url(), APIFormat: "openai-compat"},
			"pb": {BaseURL: srvB.url(), APIFormat: "openai-compat"},
			"pc": {BaseURL: srvC.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":    {Name: "model-a", Provider: "pa", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"delegate": {Name: "model-b", Provider: "pb", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
			"reviewer": {Name: "model-c", Provider: "pc", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
		},
		Defaults: map[string]string{
			"agent":       "agent",
			"code-review": "reviewer",
		},
	}

	sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
	firstSessionID := sess.session.id

	// Turn 1 authors with pa/model-a.
	if _, err := runOnce(ctx, io.Discard, nil, sess, "write feature", nil); err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	// Simulate delegate_code tool call outcome attributed to pb/model-b in an authoring turn.
	if err := sess.recordTurnAuthors(ctx, agent.Result{
		ToolCalls: []agent.ToolCallRecord{{
			Name: "delegate_code",
			RouteOutcome: &provider.RouteOutcome{
				ActualModel: provider.ModelKey{Provider: "pb", Model: "model-b"},
			},
		}},
	}, sess.identityResolver(), nil, false); err != nil {
		t.Fatal(err)
	}

	if len(sess.authorModels) != 2 {
		t.Fatalf("authorModels len = %d (%+v), want 2 (pa/model-a and pb/model-b)", len(sess.authorModels), sess.authorModels)
	}

	// Reviewing with the delegate model (pb/model-b) must be detected as self-review.
	var delegateReviewOut bytes.Buffer
	delRes, err := executeCodeReviewChat(ctx, sess, &delegateReviewOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		modelOverride:  "pb/model-b",
		allowAdmission: true,
	})
	if err != nil {
		t.Fatalf("delegate review: %v", err)
	}
	if delRes.Authorship != provider.AuthorshipSelfReview || !delRes.RouteOutcome.SelfReview {
		t.Fatalf("delegate review = (%q, %v), want self_review true", delRes.Authorship, delRes.RouteOutcome.SelfReview)
	}

	// A reviewRun turn must NOT pollute authorModels with pc/model-c.
	reviewCaller := newCodeReviewModelCaller(sess, io.Discard, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		allowAdmission: true,
	})
	reviewOrch := agent.New(reviewCaller, agent.ContextManager{})
	primaryOrch := sess.orch
	if err := sess.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
		System:       "test system",
		Orchestrator: reviewOrch,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := runOnceWithOptions(ctx, io.Discard, nil, sess, "review only", nil, turnRunOptions{reviewRun: true}); err != nil {
		t.Fatalf("reviewRun: %v", err)
	}
	if err := sess.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
		System:       "test system",
		Orchestrator: primaryOrch,
	}); err != nil {
		t.Fatal(err)
	}
	if len(sess.authorModels) != 2 {
		t.Fatalf("reviewRun polluted authorModels: %+v", sess.authorModels)
	}

	// /model set retains authorModels.
	var modelOut bytes.Buffer
	dispatchSlash(ctx, &modelOut, sess, "/model set reviewer")
	if sess.selection.requested != "reviewer" {
		t.Fatalf("/model set failed: %s", modelOut.String())
	}
	if len(sess.authorModels) != 2 {
		t.Fatalf("/model set dropped authorModels: %+v", sess.authorModels)
	}

	// /new clears authorModels, /resume restores them from sessions.db, /clear wipes them.
	dispatchSlash(ctx, io.Discard, sess, "/new")
	if len(sess.authorModels) != 0 {
		t.Fatalf("/new did not clear authorModels: %+v", sess.authorModels)
	}
	dispatchSlash(ctx, io.Discard, sess, "/resume "+firstSessionID)
	if len(sess.authorModels) != 2 {
		t.Fatalf("/resume did not restore authorModels: %+v", sess.authorModels)
	}
	dispatchSlash(ctx, io.Discard, sess, "/clear")
	if len(sess.authorModels) != 0 {
		t.Fatalf("/clear did not clear authorModels: %+v", sess.authorModels)
	}
}

// Scenario 4: Different model stays completely quiet and never claims independence.
func TestSelfReviewWiring_DifferentModelQuietNoIndependenceClaim(t *testing.T) {
	ctx := context.Background()
	authorSrv := newMockLLMServer(t, nil, []string{"author-model"}, "authored")
	reviewerSrv := newMockLLMServer(t, nil, []string{"reviewer-model"}, "looks good")

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
			"reviewer": {BaseURL: reviewerSrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":  {Name: "author-model", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"review": {Name: "reviewer-model", Provider: "reviewer", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
		},
		Defaults: map[string]string{
			"agent":       "agent",
			"code-review": "review",
		},
	}

	sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
	if _, err := runOnce(ctx, io.Discard, nil, sess, "write code", nil); err != nil {
		t.Fatal(err)
	}

	var reviewOut bytes.Buffer
	res, err := executeCodeReviewChat(ctx, sess, &reviewOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review code"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		allowAdmission: true,
	})
	if err != nil {
		t.Fatalf("executeCodeReviewChat: %v", err)
	}
	if res.Authorship != provider.AuthorshipDifferentModel {
		t.Fatalf("Authorship = %q, want %q", res.Authorship, provider.AuthorshipDifferentModel)
	}
	if res.RouteOutcome == nil || res.RouteOutcome.SelfReview {
		t.Fatalf("RouteOutcome = %+v, want SelfReview=false", res.RouteOutcome)
	}
	if reviewOut.String() != "" || res.Label != "" {
		t.Fatalf("different model review must stay quiet: out=%q label=%q", reviewOut.String(), res.Label)
	}
	combined := strings.ToLower(reviewOut.String() + " " + res.Label)
	if strings.Contains(combined, "independent") || strings.Contains(combined, "independence") {
		t.Fatalf("output/label must never claim independence: %q", combined)
	}

	// A second REPL now uses the reviewer to write code. The already-open
	// REPL must notice this before its next review, without a /resume.
	other, _, err := openSession(ctx, sess.session.dbPath, sess.session.id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if err := other.saveAuthorState(ctx, []provider.ModelIdentity{res.Reviewer}, nil, nil); err != nil {
		t.Fatal(err)
	}
	reviewerSrv.resetCounts()
	_, err = executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review again"}},
	}, nil, codeReviewOptions{policy: provider.SelfReviewRefuse, allowAdmission: true})
	if !errors.Is(err, provider.ErrSelfReviewRefused) || reviewerSrv.totalRequests.Load() != 0 {
		t.Fatalf("review after concurrent write: err=%v requests=%d, want refusal before contact", err, reviewerSrv.totalRequests.Load())
	}
}

// Scenario 5: Plan-time and execution-time fallback to authoring model under
// both SelfReviewAllow and SelfReviewRefuse.
func TestSelfReviewWiring_PlanAndExecutionFallbackToAuthor(t *testing.T) {
	ctx := context.Background()
	reviewerSrv := newMockLLMServer(t, nil, []string{"rev-model"}, "reviewed")
	authorSrv := newMockLLMServer(t, nil, []string{"auth-model"}, "self-reviewed")
	tinySrv := newMockLLMServer(t, nil, []string{"tiny-model"}, "tiny review")

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"reviewer": {BaseURL: reviewerSrv.url(), APIFormat: "openai-compat"},
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
			"tiny":     {BaseURL: tinySrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":  {Name: "auth-model", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"review": {Name: "rev-model", Provider: "reviewer", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768, Fallbacks: []string{"agent", "small"}},
			"small":  {Name: "tiny-model", Provider: "tiny", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
		},
		Defaults: map[string]string{
			"agent":       "agent",
			"code-review": "review",
		},
	}

	sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
	if _, err := runOnce(ctx, io.Discard, nil, sess, "write code", nil); err != nil {
		t.Fatal(err)
	}

	// Make reviewer fail chat with HTTP 503 so execution falls back toward author.
	reviewerSrv.setChatStatus(http.StatusServiceUnavailable)
	authorSrv.resetCounts()
	tinySrv.resetCounts()

	// Execution-time fallback under SelfReviewAllow lands on author and emits fallback self-review notice + label.
	var allowOut bytes.Buffer
	var noticeBeforeFallback atomic.Bool
	authorSrv.mu.Lock()
	authorSrv.onChat = func(*http.Request) {
		noticeBeforeFallback.Store(strings.Contains(allowOut.String(), "fallback switched to authoring model author/auth-model (self-review)"))
	}
	authorSrv.mu.Unlock()
	allowRes, err := executeCodeReviewChat(ctx, sess, &allowOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		allowAdmission: true,
	})
	if err != nil {
		t.Fatalf("execution fallback allow: %v", err)
	}
	if !allowRes.FallbackSelf || allowRes.Authorship != provider.AuthorshipSelfReview || !allowRes.RouteOutcome.SelfReview {
		t.Fatalf("allowRes = (%+v), want FallbackSelf=true AuthorshipSelfReview RouteOutcome.SelfReview=true", allowRes)
	}
	if !noticeBeforeFallback.Load() || strings.Count(allowOut.String(), "self-review") != 1 || !strings.Contains(allowRes.Label, "self-review via fallback") {
		t.Errorf("want one notice before author contact and a fallback label: out=%q label=%q", allowOut.String(), allowRes.Label)
	}

	// Execution-time fallback under SelfReviewRefuse fails closed and never contacts author or tiny.
	authorSrv.resetCounts()
	tinySrv.resetCounts()
	_, err = executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewRefuse,
		allowAdmission: true,
	})
	var refused *provider.SelfReviewRefusedError
	if !errors.Is(err, provider.ErrSelfReviewRefused) || !errors.As(err, &refused) || !refused.AfterFallback {
		t.Fatalf("execution fallback refuse err = %v, want AfterFallback SelfReviewRefusedError", err)
	}
	if authorSrv.chatRequests.Load() != 0 || tinySrv.chatRequests.Load() != 0 {
		t.Fatalf("fallback chat requests = (author=%d, tiny=%d), want (0, 0)", authorSrv.chatRequests.Load(), tinySrv.chatRequests.Load())
	}

	// A fresh registry forces the reviewer listing to fail during planning.
	// Reusing the warm profile above would just repeat the chat failure.
	reviewerSrv.mu.Lock()
	reviewerSrv.compatModels = nil
	reviewerSrv.mu.Unlock()
	cold, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
	cold.authorModels = sess.authorModels
	reviewerSrv.resetCounts()
	authorSrv.resetCounts()
	tinySrv.resetCounts()
	_, err = executeCodeReviewChat(ctx, cold, io.Discard, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewRefuse,
		allowAdmission: true,
	})
	if !errors.Is(err, provider.ErrSelfReviewRefused) || !errors.As(err, &refused) || refused.AfterFallback {
		t.Fatalf("plan-time refusal = %v, want SelfReviewRefusedError before execution", err)
	}
	if reviewerSrv.modelsRequests.Load() == 0 || reviewerSrv.chatRequests.Load() != 0 || authorSrv.totalRequests.Load() != 0 || tinySrv.totalRequests.Load() != 0 {
		t.Fatalf("want only reviewer listing requests, got listings=%d chats=%d author=%d tiny=%d",
			reviewerSrv.modelsRequests.Load(), reviewerSrv.chatRequests.Load(), authorSrv.totalRequests.Load(), tinySrv.totalRequests.Load())
	}
}

// Scenario 6: Unknown authorship (empty author set & real temp git repo with
// external dirty edits, while co-edited self-review remains self_review).
func TestSelfReviewWiring_UnknownAuthorshipAndExternalGitEdits(t *testing.T) {
	for _, path := range []string{"app.go", "internal/newpkg/app.go"} {
		t.Run(path, func(t *testing.T) {
			testExternalGitEdit(t, path)
		})
	}
}

func testExternalGitEdit(t *testing.T, path string) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd, err := hostgit.Command(ctx, "git", repo, repo, hostgit.IsolatedReadOnlyEnv(), args...)
		if err != nil {
			t.Fatalf("hostgit.Command(%v): %v", args, err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "initial")

	authorSrv := newMockLLMServer(t, nil, []string{"author-model"}, "authored")
	reviewerSrv := newMockLLMServer(t, nil, []string{"reviewer-model"}, "reviewed")
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
			"reviewer": {BaseURL: reviewerSrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":  {Name: "author-model", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"review": {Name: "reviewer-model", Provider: "reviewer", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768},
		},
		Defaults: map[string]string{
			"agent":       "agent",
			"code-review": "review",
		},
	}

	sess, _ := buildWiringSession(t, cfg, repo, nil)

	// 1. Empty author set -> AuthorshipUnknown.
	var emptyOut bytes.Buffer
	emptyRes, err := executeCodeReviewChat(ctx, sess, &emptyOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true})
	if err != nil {
		t.Fatalf("empty author review: %v", err)
	}
	if emptyRes.Authorship != provider.AuthorshipUnknown || !strings.Contains(emptyOut.String(), "authorship unknown") {
		t.Fatalf("empty author review = (%q, out=%q), want authorship unknown", emptyRes.Authorship, emptyOut.String())
	}

	// 2. The author edits a tracked file or creates a new untracked package.
	preDirty, preOK := sess.capturePreTurnGitBaseline(ctx)
	if !preOK {
		t.Fatal("capturePreTurnGitBaseline failed in real git repo")
	}
	file := filepath.Join(repo, path)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package app\n// model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sess.recordTurnAuthors(ctx, agent.Result{
		Steps: []agent.StepRecord{{
			RouteOutcome: &provider.RouteOutcome{
				ActualModel: provider.ModelKey{Provider: "author", Model: "author-model"},
			},
		}},
	}, sess.identityResolver(), preDirty, preOK); err != nil {
		t.Fatal(err)
	}

	var cleanOut bytes.Buffer
	cleanRes, err := executeCodeReviewChat(ctx, sess, &cleanOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true})
	if err != nil {
		t.Fatalf("clean attributed review: %v", err)
	}
	if cleanRes.Authorship != provider.AuthorshipDifferentModel || cleanRes.ExternalDirty || cleanOut.String() != "" {
		t.Fatalf("attributed review = (%q, external=%v, out=%q), want quiet different_model",
			cleanRes.Authorship, cleanRes.ExternalDirty, cleanOut.String())
	}

	// 3. Overwrite in place without changing the file size or directory entries.
	// A different reviewer must see unknown authorship, the author still sees self-review.
	if err := os.WriteFile(file, []byte("package app\n// human\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var extOut bytes.Buffer
	extRes, err := executeCodeReviewChat(ctx, sess, &extOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true})
	if err != nil {
		t.Fatalf("external dirty review: %v", err)
	}
	if extRes.Authorship != provider.AuthorshipUnknown || !extRes.ExternalDirty || !strings.Contains(extOut.String(), "external edits") {
		t.Fatalf("external dirty different reviewer = (%q, external=%v, out=%q), want unknown+external",
			extRes.Authorship, extRes.ExternalDirty, extOut.String())
	}

	var coEditSelfOut bytes.Buffer
	coEditSelfRes, err := executeCodeReviewChat(ctx, sess, &coEditSelfOut, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "review"}},
	}, nil, codeReviewOptions{
		policy:         provider.SelfReviewAllow,
		modelOverride:  "author/author-model",
		allowAdmission: true,
	})
	if err != nil {
		t.Fatalf("co-edited self review: %v", err)
	}
	if coEditSelfRes.Authorship != provider.AuthorshipSelfReview {
		t.Fatalf("co-edited same model = %q, want self_review (must never hide behind unknown)", coEditSelfRes.Authorship)
	}
}

func TestDirtySnapshotUnverifiableEntries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create func(*testing.T, string)
	}{
		{"embedded repository", func(t *testing.T, repo string) {
			runTestGit(t, repo, "init", "embedded")
		}},
		{"file larger than hash limit", func(t *testing.T, repo string) {
			file := filepath.Join(repo, "large.txt")
			writeTestFile(t, file, "start", 0o600)
			if err := os.Truncate(file, reviewDirtyHashMaxBytes+1); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := t.TempDir()
			runTestGit(t, repo, "init")
			sess := &replSession{root: repo}
			pre, ok := sess.capturePreTurnGitBaseline(ctx)
			if !ok {
				t.Fatal("missing Git baseline")
			}
			tc.create(t, repo)
			sess.updateAttributedGitDirty(ctx, pre, ok)
			if !sess.hasExternalDirtyEdits(ctx) {
				t.Fatal("an incomplete snapshot cannot establish authorship")
			}
		})
	}
}

// Scenario 7: Strict refusal (SelfReviewRefuse) with real SQLite EvidenceLog
// and active CapabilityProber sends ZERO HTTP requests (0 /v1/models, 0 probes,
// 0 chats), even after an authoring turn bumps evidenceStore.Generation().
func TestSelfReviewWiring_StrictRefusalZeroHTTPWithEvidenceLogAndProber(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	workspace := t.TempDir()
	sharedStore, err := fingerprint.OpenSharedStore(ctx, func(k string) string {
		if k == "XDG_DATA_HOME" {
			return dataDir
		}
		return ""
	}, workspace)
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	t.Cleanup(func() { _ = sharedStore.Close() })

	authorSrv := newMockLLMServer(t, nil, []string{"gemma4:latest"}, "authored")
	fallbackSrv := newMockLLMServer(t, nil, []string{"tiny:latest"}, "tiny")
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
			"fallback": {BaseURL: fallbackSrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "gemma4:latest", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"tiny":  {Name: "tiny:latest", Provider: "fallback", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
		},
		Defaults: map[string]string{
			"agent":       "agent",
			"code-review": "agent",
		},
	}

	sess, _ := buildWiringSession(t, cfg, workspace, sharedStore.Log())

	// Authoring turn runs through observedEvidenceRecorder, bumping Generation()
	// so syncGeneration clears cached profiles before the next Route().
	if _, err := runOnce(ctx, io.Discard, nil, sess, "write feature", nil); err != nil {
		t.Fatalf("authoring run: %v", err)
	}

	authorSrv.resetCounts()
	fallbackSrv.resetCounts()

	// Test both tool-free and tool-requiring code-review refusal under SelfReviewRefuse.
	for _, withTools := range []bool{false, true} {
		req := provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "review diff"}},
		}
		if withTools {
			req.Tools = []provider.Tool{{
				Type:     "function",
				Function: provider.ToolFunction{Name: "read_file", Parameters: json.RawMessage(`{"type":"object"}`)},
			}}
		}
		_, err := executeCodeReviewChat(ctx, sess, io.Discard, req, nil, codeReviewOptions{
			policy:         provider.SelfReviewRefuse,
			chainOverride:  []string{"author/gemma4:latest", "fallback/tiny:latest"},
			strictChain:    false,
			allowAdmission: true,
		})
		if !errors.Is(err, provider.ErrSelfReviewRefused) {
			t.Fatalf("withTools=%v err = %v, want ErrSelfReviewRefused", withTools, err)
		}
		if !strings.Contains(err.Error(), `defaults."code-review"`) {
			t.Fatalf("withTools=%v err = %q, want config guidance naming defaults.\"code-review\"", withTools, err.Error())
		}
	}

	if authorSrv.totalRequests.Load() != 0 || fallbackSrv.totalRequests.Load() != 0 {
		t.Fatalf("strict refusal HTTP requests = (author=%d, fallback=%d), want (0, 0)",
			authorSrv.totalRequests.Load(), fallbackSrv.totalRequests.Load())
	}
}

// Scenario 8: /review thinking-only answer recovery honors the fallback model
// pin instead of re-resolving the configured code-review chain back to primary.
func TestSelfReviewWiring_ReviewFallbackThinkingRecoveryStaysPinned(t *testing.T) {
	ctx := context.Background()
	repo := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a + b + 0 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	primarySrv := newMockLLMServer(t, nil, []string{"rev-model"}, "")
	authorSrv := newMockLLMServer(t, nil, []string{"gemma4:latest"}, "authored")

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"reviewer": {BaseURL: primarySrv.url(), APIFormat: "openai-compat"},
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":  {Name: "gemma4:latest", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"review": {Name: "rev-model", Provider: "reviewer", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768, Fallbacks: []string{"agent"}},
		},
		Defaults: map[string]string{
			"agent":                  "agent",
			config.UseCaseCodeReview: "review",
		},
	}

	sess, _ := buildWiringSession(t, cfg, repo, nil)
	if _, err := runOnce(ctx, io.Discard, nil, sess, "touch main.go", nil); err != nil {
		t.Fatalf("authoring runOnce: %v", err)
	}

	t.Run("fallback thinking-only recovery stays pinned to fallback reviewer", func(t *testing.T) {
		primaryReply := `{"summary":"wrongly switched back to primary","findings":[],"missing_context":[],"stated_verdict":"approve"}`
		recoveredReply := `{"summary":"recovered from pinned fallback","findings":[],"missing_context":[],"stated_verdict":"approve"}`

		primarySrv.resetCounts()
		authorSrv.resetCounts()
		primarySrv.mu.Lock()
		primarySrv.chatStep = func(call int32) (int, string, string) {
			if call == 1 {
				// One 503 leaves the circuit breaker closed, so a non-pinned
				// recovery retry would route right back to primarySrv.
				return http.StatusServiceUnavailable, "", ""
			}
			return http.StatusOK, primaryReply, ""
		}
		primarySrv.mu.Unlock()

		authorSrv.mu.Lock()
		authorSrv.chatStep = func(call int32) (int, string, string) {
			if call == 1 {
				return http.StatusOK, "", "inspecting add() diff invariants..."
			}
			return http.StatusOK, recoveredReply, ""
		}
		authorSrv.mu.Unlock()

		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/review")
		got := out.String()

		if primarySrv.chatRequests.Load() != 1 {
			t.Fatalf("primarySrv chatRequests = %d, want 1 (recovery must stay pinned to fallback)", primarySrv.chatRequests.Load())
		}
		if authorSrv.chatRequests.Load() != 2 {
			t.Fatalf("authorSrv chatRequests = %d, want 2 (initial thinking-only + pinned recovery)", authorSrv.chatRequests.Load())
		}
		if strings.Contains(got, "wrongly switched back to primary") {
			t.Fatalf("recovery switched back to primary reviewer:\n%s", got)
		}
		for _, want := range []string{
			"review: fallback switched to authoring model author/gemma4:latest (self-review)\n",
			"recovered from pinned fallback",
			"self-review via fallback (author/gemma4:latest)",
			"derived_verdict: approve\n",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("/review output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "review: self-review (author/gemma4:latest authored changes in this session)") {
			t.Errorf("pinned recovery emitted a duplicate planned self-review pre-notice after fallback:\n%s", got)
		}
		if sess.advisory == nil || sess.advisory.Model != "author/gemma4:latest" || !strings.Contains(sess.advisory.Content, "self-review via fallback (author/gemma4:latest)") {
			t.Fatalf("staged advisory = %+v, want author/gemma4:latest with fallback self-review attribution", sess.advisory)
		}
	})

	t.Run("unavailable fallback on recovery does not switch back to primary", func(t *testing.T) {
		primaryReply := `{"summary":"wrongly switched back to primary","findings":[],"missing_context":[],"stated_verdict":"approve"}`
		prior := &agent.Advisory{Source: "prior", Content: "keep prior advisory"}
		sess.advisory = prior

		primarySrv.resetCounts()
		authorSrv.resetCounts()
		primarySrv.mu.Lock()
		primarySrv.chatStep = func(call int32) (int, string, string) {
			if call == 1 {
				return http.StatusServiceUnavailable, "", ""
			}
			return http.StatusOK, primaryReply, ""
		}
		primarySrv.mu.Unlock()

		authorSrv.mu.Lock()
		authorSrv.chatStep = func(call int32) (int, string, string) {
			if call == 1 {
				return http.StatusOK, "", "thinking before server outage..."
			}
			return http.StatusServiceUnavailable, "", ""
		}
		authorSrv.mu.Unlock()

		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/review")
		got := out.String()

		if primarySrv.chatRequests.Load() != 1 {
			t.Fatalf("primarySrv chatRequests = %d, want 1 (unavailable recovery must not switch back to primary)", primarySrv.chatRequests.Load())
		}
		if authorSrv.chatRequests.Load() != 2 {
			t.Fatalf("authorSrv chatRequests = %d, want 2", authorSrv.chatRequests.Load())
		}
		if !strings.Contains(got, "review failed: the reviewer's reply was malformed") {
			t.Fatalf("expected malformed output failure after unavailable thinking-only recovery, got:\n%s", got)
		}
		if sess.advisory != prior {
			t.Fatalf("failed recovery mutated prior advisory: got %+v, want %+v", sess.advisory, prior)
		}
	})
}

func TestExecuteCodeReviewChat_RecoveryPinValidation(t *testing.T) {
	ctx := context.Background()
	reviewerSrv := newMockLLMServer(t, nil, []string{"rev-model"}, "reviewed")
	authorSrv := newMockLLMServer(t, nil, []string{"gemma4:latest"}, "pinned-ok")

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"reviewer": {BaseURL: reviewerSrv.url(), APIFormat: "openai-compat"},
			"author":   {BaseURL: authorSrv.url(), APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent":  {Name: "gemma4:latest", Provider: "author", Capabilities: []string{"chat", "stream", "tool_call"}, ContextWindow: 32768},
			"review": {Name: "rev-model", Provider: "reviewer", Capabilities: []string{"chat", "stream"}, ContextWindow: 32768, Fallbacks: []string{"agent"}},
		},
		Defaults: map[string]string{
			"agent":                  "agent",
			config.UseCaseCodeReview: "review",
		},
	}

	sess, _ := buildWiringSession(t, cfg, t.TempDir(), nil)
	// Warm model listings once so zero-HTTP assertions below isolate executeCodeReviewChat.
	if _, err := executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "warm"}},
	}, nil, codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true}); err != nil {
		t.Fatalf("warm executeCodeReviewChat: %v", err)
	}

	tests := []struct {
		name      string
		provider  string
		model     string
		opts      codeReviewOptions
		wantErr   string
		wantChats int32
	}{
		{
			name:     "rejects provider containing slash",
			provider: "author/evil",
			model:    "gemma4:latest",
			opts:     codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true},
			wantErr:  "invalid pinned provider",
		},
		{
			name:     "rejects pin outside configured strict review chain",
			provider: "rogue",
			model:    "unlisted",
			opts:     codeReviewOptions{policy: provider.SelfReviewAllow, allowAdmission: true},
			wantErr:  "not in preferred chain",
		},
		{
			name:     "rejects pin mismatching explicit modelOverride",
			provider: "author",
			model:    "gemma4:latest",
			opts:     codeReviewOptions{policy: provider.SelfReviewAllow, modelOverride: "reviewer/rev-model", allowAdmission: true},
			wantErr:  "does not match model override",
		},
		{
			name:      "accepts pin matching bare modelOverride",
			provider:  "author",
			model:     "gemma4:latest",
			opts:      codeReviewOptions{policy: provider.SelfReviewAllow, modelOverride: "gemma4:latest", allowAdmission: true},
			wantChats: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reviewerSrv.resetCounts()
			authorSrv.resetCounts()

			res, err := executeCodeReviewChat(ctx, sess, io.Discard, provider.ChatRequest{
				Provider: tc.provider,
				Model:    tc.model,
				Messages: []provider.ChatMessage{{Role: "user", Content: "recover"}},
			}, nil, tc.opts)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				if reviewerSrv.totalRequests.Load() != 0 || authorSrv.totalRequests.Load() != 0 {
					t.Fatalf("unexpected HTTP contact on invalid pin: reviewer=%d author=%d",
						reviewerSrv.totalRequests.Load(), authorSrv.totalRequests.Load())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if reviewerSrv.chatRequests.Load() != 0 || authorSrv.chatRequests.Load() != tc.wantChats {
				t.Fatalf("chatRequests = (reviewer=%d, author=%d), want (0, %d)",
					reviewerSrv.chatRequests.Load(), authorSrv.chatRequests.Load(), tc.wantChats)
			}
			if res.RouteOutcome == nil || res.RouteOutcome.ActualModel != (provider.ModelKey{Provider: "author", Model: "gemma4:latest"}) {
				t.Fatalf("RouteOutcome = %+v, want author/gemma4:latest", res.RouteOutcome)
			}
		})
	}
}
