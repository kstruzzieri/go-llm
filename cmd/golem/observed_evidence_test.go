package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

func sseChatHandler(t *testing.T, onReq func(w http.ResponseWriter, r *http.Request, body map[string]any)) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"test-model"}]}`))
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			onReq(w, r, body)
		default:
			http.NotFound(w, r)
		}
	}
}

func writeSSEText(w http.ResponseWriter, model, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	b, _ := json.Marshal(text)
	events := []string{
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":%s},"finish_reason":null}]}`, model, string(b)),
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, model),
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[],"usage":{"prompt_tokens":14,"completion_tokens":6,"total_tokens":20}}`, model),
		`[DONE]`,
	}
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func writeSSEToolCall(w http.ResponseWriter, model, callID, toolName, argsJSON string) {
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	encodedArgs, _ := json.Marshal(argsJSON)
	events := []string{
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%s}}]},"finish_reason":null}]}`, model, callID, toolName, string(encodedArgs)),
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`, model),
		fmt.Sprintf(`{"id":"1","model":%q,"choices":[],"usage":{"prompt_tokens":18,"completion_tokens":9,"total_tokens":27}}`, model),
		`[DONE]`,
	}
	for _, ev := range events {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// Acceptance 7: -no-cap-probe MUST NOT disable passive real-run observation,
// even when -input-ceiling is also set, and must send zero active probe requests.
func TestGolem_NoCapProbeStillRecordsRealRunObservations(t *testing.T) {
	var probeHits atomic.Int32
	var step atomic.Int32
	srv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if raw, _ := json.Marshal(body); strings.Contains(string(raw), `"get_time"`) {
			probeHits.Add(1)
		}
		if step.Add(1) == 1 {
			writeSSEToolCall(w, "test-model", "call_obs_1", "list", `{}`)
			return
		}
		writeSSEText(w, "test-model", "done inspecting workspace")
	}))
	defer srv.Close()

	root := t.TempDir()
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("HOME", t.TempDir())

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := fmt.Sprintf(`{
  "providers": {
    "local": {
      "base_url": %q,
      "api_format": "openai-compat",
      "api_key": "sk-golem-obs-key"
    }
  },
  "models": {
    "agent": {
      "name": "test-model",
      "provider": "local",
      "type": "dense",
      "context_window": 32768,
      "capabilities": ["chat", "stream", "tool_call"]
    }
  },
  "defaults": { "agent": "agent", "chat": "agent" }
}`, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	exit, _, stderr := runMainEnv(t, []string{"XDG_DATA_HOME=" + xdg},
		"-config", cfgPath,
		"-root", root,
		"-p", "list workspace files",
		"-no-probe",
		"-no-cap-probe",
		"-input-ceiling", "16384",
		"-no-session",
		"-no-memory",
		"-no-rag",
		"-no-project-context",
		"-no-auto-index",
		"-no-git-context",
	)
	if exit != 0 {
		t.Fatalf("golem run exit = %d, want 0\nstderr:\n%s", exit, stderr)
	}
	if probeHits.Load() != 0 {
		t.Fatalf("sent %d active probe requests under -no-cap-probe, want 0", probeHits.Load())
	}

	// Open the shared fingerprints.db and verify real-run observations + model_access persisted.
	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return xdg
		}
		return ""
	}, root)
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()
	if handle.Status() != fingerprint.StoreFile {
		t.Fatalf("store status = %s (%s), want file", handle.Status(), handle.Warning())
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	exp, err := configview.ExplainCapabilities(context.Background(), *cfg, handle.Log(), nil, provider.ModelKey{Provider: "local", Model: "test-model"})
	if err != nil {
		t.Fatalf("ExplainCapabilities: %v", err)
	}
	// Check raw evidence rows directly (explicit capabilities win in ExplainCapabilities,
	// so inspect stored observed rows + Access).
	binding, err := provider.EvidenceBindingFor(srv.URL, "openai-compat")
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}
	rows, err := handle.Log().EvidenceRows(context.Background(), binding.Endpoint, "test-model")
	if err != nil {
		t.Fatalf("EvidenceRows: %v", err)
	}
	readings := fingerprint.ReadCapabilities(rows, binding.Adapter, "", time.Now().Add(time.Second))
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		obs := readings[capName].Observed
		if obs == nil || obs.State != fingerprint.CapProbeYes || obs.Method != fingerprint.MethodObservedRun {
			t.Errorf("%s observed row = %+v, want yes/%s", capName, obs, fingerprint.MethodObservedRun)
		}
	}
	if exp.Access == nil || exp.Access.State != "answered" {
		t.Fatalf("model_access = %+v, want answered", exp.Access)
	}
}

// Fallback chain attribution: when primary returns 503 and fallback serves (or
// refuses with 400), observations and flags must be attributed to the fallback's
// materialized ProviderConfig, never the primary's.
func TestChainModelCaller_FallbackChainObservationAttribution(t *testing.T) {
	primarySrv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"overloaded"}}`))
	}))
	defer primarySrv.Close()

	fallbackMode := "ok"
	fallbackSrv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		if fallbackMode == "refuse400" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"bad request"}}`))
			return
		}
		writeSSEText(w, "test-model", "served by fallback")
	}))
	defer fallbackSrv.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"primary":  {BaseURL: primarySrv.URL, APIFormat: "openai-compat", APIKey: "sk-primary"},
			"fallback": {BaseURL: fallbackSrv.URL, APIFormat: "openai-compat", APIKey: "sk-fallback"},
		},
		Models: map[string]config.ModelConfig{
			"primary-role":  {Name: "test-model", Provider: "primary", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream", "tool_call"}},
			"fallback-role": {Name: "test-model", Provider: "fallback", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream", "tool_call"}},
		},
		Defaults: map[string]string{"agent": "primary-role"},
	}

	xdg := t.TempDir()
	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return xdg
		}
		return ""
	}, t.TempDir())
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()

	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	obs := newObservedEvidenceRecorder(handle.Log(), bundle.Effective)
	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlan{
		chain:   []string{"primary/test-model", "fallback/test-model"},
		useCase: "agent",
	}, obs)

	req := provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
		Tools:    []provider.Tool{{Type: "function", Function: provider.ToolFunction{Name: "read_file"}}},
	}

	// Case 1: primary 503 -> fallback succeeds.
	if _, err := caller.Chat(context.Background(), req, nil); err != nil {
		t.Fatalf("fallback success call: %v", err)
	}
	primaryBinding, _ := provider.EvidenceBindingFor(primarySrv.URL, "openai-compat")
	fallbackBinding, _ := provider.EvidenceBindingFor(fallbackSrv.URL, "openai-compat")

	if rows, _ := handle.Log().EvidenceRows(context.Background(), primaryBinding.Endpoint, "test-model"); len(rows) != 0 {
		t.Fatalf("primary got %d rows after 503, want 0", len(rows))
	}
	fbRows, err := handle.Log().EvidenceRows(context.Background(), fallbackBinding.Endpoint, "test-model")
	if err != nil {
		t.Fatalf("fallback EvidenceRows: %v", err)
	}
	fbReadings := fingerprint.ReadCapabilities(fbRows, fallbackBinding.Adapter, "", time.Now().Add(time.Second))
	if fbReadings["chat"].Observed == nil || fbReadings["stream"].Observed == nil {
		t.Fatalf("fallback missing chat/stream observed rows: %+v", fbReadings)
	}
	if acc, err := handle.Log().LatestModelAccess(context.Background(), primaryBinding.Endpoint, "sk-primary", "test-model"); err != nil || acc != nil {
		t.Fatalf("primary model_access after 503 = %+v (err=%v), want nil", acc, err)
	}
	if acc, err := handle.Log().LatestModelAccess(context.Background(), fallbackBinding.Endpoint, "sk-fallback", "test-model"); err != nil || acc == nil || acc.State != fingerprint.AccessAnswered {
		t.Fatalf("fallback model_access = %+v (err=%v), want answered", acc, err)
	}

	// Case 2: primary 503 -> fallback refuses with HTTP 400 -> flag lands on fallback only.
	fallbackMode = "refuse400"
	if _, err := caller.Chat(context.Background(), req, nil); err == nil {
		t.Fatal("expected HTTP 400 error from fallback")
	}
	if rows, _ := handle.Log().EvidenceRows(context.Background(), primaryBinding.Endpoint, "test-model"); len(rows) != 0 {
		t.Fatalf("primary got %d rows after fallback 400, want 0", len(rows))
	}
	fbRows, _ = handle.Log().EvidenceRows(context.Background(), fallbackBinding.Endpoint, "test-model")
	fbReadings = fingerprint.ReadCapabilities(fbRows, fallbackBinding.Adapter, "", time.Now().Add(time.Second))
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if fbReadings[capName].Flag == nil || fbReadings[capName].Flag.HTTPStatus != 400 {
			t.Errorf("fallback %s flag = %+v, want status 400", capName, fbReadings[capName].Flag)
		}
	}
}

type failingEvidenceStore struct {
	fingerprint.EvidenceStore
	err error
}

func (f failingEvidenceStore) ReadSnapshot(context.Context, string, string, *string, string, []string, time.Time) (fingerprint.EvidenceSnapshot, error) {
	return fingerprint.EvidenceSnapshot{}, f.err
}

func (f failingEvidenceStore) AppendEvidence(context.Context, ...fingerprint.EvidenceRow) error {
	return f.err
}

func (f failingEvidenceStore) AppendCheckResult(context.Context, string, string, string, []fingerprint.EvidenceRow, *fingerprint.ModelAccess) error {
	return f.err
}

// Recording failures are best-effort: never fail a completed turn or leak raw store errors.
func TestChainModelCaller_RecordingFailureNeverFailsTurn(t *testing.T) {
	srv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeSSEText(w, "test-model", "completed answer")
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {BaseURL: srv.URL, APIFormat: "openai-compat", APIKey: "sk-secret"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "test-model", Provider: "local", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream", "tool_call"}},
		},
		Defaults: map[string]string{"agent": "agent"},
	}
	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{Config: cfg})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	badStore := failingEvidenceStore{err: errors.New("RAW_SQLITE_INTERNAL_SECRET_FAILURE")}
	obs := newObservedEvidenceRecorder(badStore, bundle.Effective)
	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlan{
		chain:   []string{"local/test-model"},
		useCase: "agent",
	}, obs)

	res, err := caller.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
	}, nil)
	if err != nil {
		t.Fatalf("Chat failed because of observation store error: %v", err)
	}
	if res.Response.Content != "completed answer" {
		t.Fatalf("Content = %q, want %q", res.Response.Content, "completed answer")
	}
}

// Materialized -base-url override: real-run observations and model_access must
// be stored under the overridden canonical endpoint, not the config file's URL.
func TestGolem_BaseURLOverrideRecordsUnderMaterializedEndpoint(t *testing.T) {
	srv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeSSEText(w, "test-model", "overridden ok")
	}))
	defer srv.Close()

	root := t.TempDir()
	xdg := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := `{
  "providers": {
    "local": {
      "base_url": "http://127.0.0.1:1",
      "api_format": "openai-compat",
      "api_key": "sk-override-key"
    }
  },
  "models": {
    "agent": {
      "name": "test-model",
      "provider": "local",
      "type": "dense",
      "context_window": 32768,
      "capabilities": ["chat", "stream", "tool_call"]
    }
  },
  "defaults": { "agent": "agent", "chat": "agent" }
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	exit, _, stderr := runMainEnv(t, []string{"XDG_DATA_HOME=" + xdg},
		"-config", cfgPath,
		"-base-url", srv.URL,
		"-root", root,
		"-p", "hello",
		"-no-probe",
		"-no-cap-probe",
		"-no-session",
		"-no-memory",
		"-no-rag",
		"-no-project-context",
		"-no-auto-index",
		"-no-git-context",
	)
	if exit != 0 {
		t.Fatalf("golem run exit = %d, want 0\nstderr:\n%s", exit, stderr)
	}

	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return xdg
		}
		return ""
	}, root)
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()

	origBinding, _ := provider.EvidenceBindingFor("http://127.0.0.1:1", "openai-compat")
	overrideBinding, _ := provider.EvidenceBindingFor(srv.URL, "openai-compat")
	if rows, _ := handle.Log().EvidenceRows(context.Background(), origBinding.Endpoint, "test-model"); len(rows) != 0 {
		t.Fatalf("original un-overridden URL got %d rows, want 0", len(rows))
	}
	rows, err := handle.Log().EvidenceRows(context.Background(), overrideBinding.Endpoint, "test-model")
	if err != nil {
		t.Fatalf("EvidenceRows: %v", err)
	}
	readings := fingerprint.ReadCapabilities(rows, overrideBinding.Adapter, "", time.Now().Add(time.Second))
	if readings["chat"].Observed == nil || readings["stream"].Observed == nil {
		t.Fatalf("overridden endpoint missing chat/stream observed rows: %+v", readings)
	}
}

// Review finding 2 regression: when onToken returns an error carrying HTTP 400
// on the Done chunk, ExecuteChatStream finalizes the outcome with
// AttemptStatusUnknown and chainModelCaller must prefer plan.Outcome() over the
// chunk-captured pendingOutcome, recording no bogus run_refused flag.
func TestChainModelCaller_PostDoneCallbackAbortRecordsNoFlag(t *testing.T) {
	srv := httptest.NewServer(sseChatHandler(t, func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		writeSSEText(w, "test-model", "hello")
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {BaseURL: srv.URL, APIFormat: "openai-compat", APIKey: "sk-cb"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "test-model", Provider: "local", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream", "tool_call"}},
		},
		Defaults: map[string]string{"agent": "agent"},
	}
	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return t.TempDir()
		}
		return ""
	}, t.TempDir())
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()

	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{Config: cfg})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	obs := newObservedEvidenceRecorder(handle.Log(), bundle.Effective)
	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlan{
		chain:   []string{"local/test-model"},
		useCase: "agent",
	}, obs)

	cbErr := &provider.HTTPStatusError{StatusCode: 400, Status: "callback-400"}
	_, err = caller.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
	}, func(c provider.ChatResponse) error {
		if c.Done {
			return cbErr
		}
		return nil
	})
	if !errors.Is(err, cbErr) {
		t.Fatalf("Chat err = %v, want %v", err, cbErr)
	}
	binding, _ := provider.EvidenceBindingFor(srv.URL, "openai-compat")
	if rows, _ := handle.Log().EvidenceRows(context.Background(), binding.Endpoint, "test-model"); len(rows) != 0 {
		t.Fatalf("post-Done callback abort recorded %d rows, want 0", len(rows))
	}
}

// ollamaObservedMock serves a native Ollama endpoint whose one listed model
// carries a content digest. /api/chat streams one complete tool call, or
// answers with *chatStatus while that is nonzero.
func ollamaObservedMock(t *testing.T, model, digest string, chatStatus *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			_, _ = fmt.Fprintf(w, `{"models":[{"name":%q,"model":%q,"digest":%q,"details":{"family":"mystery","parameter_size":"8B"}}]}`, model, model, digest)
		case "/api/show":
			_, _ = w.Write([]byte(`{"details":{"family":"mystery","parameter_size":"8B"},"capabilities":["completion","tools"]}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[]}`))
		case "/api/chat":
			if status := int(chatStatus.Load()); status != 0 {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"request refused"}`))
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = fmt.Fprintf(w, `{"model":%q,"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"read_file","arguments":{"path":"a.go"}}}]},"done":false}`+"\n", model)
			_, _ = fmt.Fprintf(w, `{"model":%q,"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":12,"eval_count":4}`+"\n", model)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Native Ollama: the registry reads capability evidence at the model's live
// content digest, and golem's startup refresh publishes no listing snapshot.
// A real run's observations and refusal flags must therefore be filed under
// the executed model's live digest, or routing never reads them.
func TestChainModelCaller_OllamaObservationUsesLiveDigest(t *testing.T) {
	const model, liveDigest = "mystery:latest", "sha256:live-digest-0123"
	var chatStatus atomic.Int32
	srv := ollamaObservedMock(t, model, liveDigest, &chatStatus)

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {BaseURL: srv.URL, APIFormat: "ollama"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: model, Provider: "local", Type: "dense", ContextWindow: 32768},
		},
		Defaults: map[string]string{"agent": "agent"},
	}
	xdg := t.TempDir()
	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return xdg
		}
		return ""
	}, t.TempDir())
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()

	// As runCLI wires it with probing on: the registry reads the automatic
	// probe log, the recorder writes the shared log.
	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{
		Config: cfg,
		EvidenceLog: handle.AutomaticProbeLog(func(name string) (string, bool) {
			pc, ok := cfg.Providers[name]
			return pc.APIKey, ok
		}),
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlan{
		chain:   []string{"local/" + model},
		useCase: "agent",
	}, newObservedEvidenceRecorder(handle.Log(), bundle.Effective))
	req := provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "read a.go"}},
		Tools: []provider.Tool{{Type: "function", Function: provider.ToolFunction{
			Name: "read_file", Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		}}},
	}
	key := provider.ModelKey{Provider: "local", Model: model}
	binding, err := provider.EvidenceBindingFor(srv.URL, "ollama")
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}

	if before, err := bundle.Models.ExplainToolCall(context.Background(), key); err != nil || before.Valid {
		t.Fatalf("before any run: ExplainToolCall = %+v (err=%v), want no stored tool_call answer", before, err)
	}
	if _, err := caller.Chat(context.Background(), req, nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	rows, err := handle.Log().EvidenceRows(context.Background(), binding.Endpoint, model)
	if err != nil || len(rows) == 0 {
		t.Fatalf("EvidenceRows = %d rows (err=%v), want the run's observations", len(rows), err)
	}
	for _, r := range rows {
		if r.Digest != liveDigest {
			t.Errorf("%s %s row filed under digest %q, want the live digest %q", r.Capability, r.Kind, r.Digest, liveDigest)
		}
	}
	// The registry itself must now read the observed tool_call answer.
	after, err := bundle.Models.ExplainToolCall(context.Background(), key)
	if err != nil {
		t.Fatalf("ExplainToolCall: %v", err)
	}
	if !after.Valid || after.State != fingerprint.CapProbeYes || after.TestedAt.IsZero() {
		t.Errorf("after a completed tool call: ExplainToolCall = %+v, want the observed yes read at the live digest", after)
	}

	// A refused run's flags are filed under the same identity.
	chatStatus.Store(http.StatusBadRequest)
	if _, err := caller.Chat(context.Background(), req, nil); err == nil {
		t.Fatal("expected the HTTP 400 refusal")
	}
	rows, err = handle.Log().EvidenceRows(context.Background(), binding.Endpoint, model)
	if err != nil {
		t.Fatalf("EvidenceRows after refusal: %v", err)
	}
	readings := fingerprint.ReadCapabilities(rows, binding.Adapter, liveDigest, time.Now().Add(time.Second))
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if f := readings[capName].Flag; f == nil || f.HTTPStatus != http.StatusBadRequest {
			t.Errorf("%s flag at the live digest = %+v, want run_refused with status 400", capName, f)
		}
	}
}

// A fallback that serves the request is another model with its own digest:
// its observations are filed under the fallback's live digest, never the
// primary's, and the primary's 503 records nothing.
func TestChainModelCaller_OllamaFallbackObservationUsesFallbackDigest(t *testing.T) {
	const model, primaryDigest, fallbackDigest = "mystery:latest", "sha256:primary-digest-aaaa", "sha256:fallback-digest-bbbb"
	var primaryStatus, fallbackStatus atomic.Int32
	primaryStatus.Store(http.StatusServiceUnavailable)
	primarySrv := ollamaObservedMock(t, model, primaryDigest, &primaryStatus)
	fallbackSrv := ollamaObservedMock(t, model, fallbackDigest, &fallbackStatus)

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"primary":  {BaseURL: primarySrv.URL, APIFormat: "ollama"},
			"fallback": {BaseURL: fallbackSrv.URL, APIFormat: "ollama"},
		},
		Models: map[string]config.ModelConfig{
			"primary-role":  {Name: model, Provider: "primary", Type: "dense", ContextWindow: 32768},
			"fallback-role": {Name: model, Provider: "fallback", Type: "dense", ContextWindow: 32768},
		},
		Defaults: map[string]string{"agent": "primary-role"},
	}
	xdg := t.TempDir()
	handle, err := fingerprint.OpenSharedStore(context.Background(), func(k string) string {
		if k == "XDG_DATA_HOME" {
			return xdg
		}
		return ""
	}, t.TempDir())
	if err != nil {
		t.Fatalf("OpenSharedStore: %v", err)
	}
	defer func() { _ = handle.Close() }()
	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{Config: cfg})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	caller := newActiveChainCallerWithObserver(bundle.Router, chainPlan{
		chain:   []string{"primary/" + model, "fallback/" + model},
		useCase: "agent",
	}, newObservedEvidenceRecorder(handle.Log(), bundle.Effective))
	res, err := caller.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.ChatMessage{{Role: "user", Content: "read a.go"}},
		Tools:    []provider.Tool{{Type: "function", Function: provider.ToolFunction{Name: "read_file"}}},
	}, nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got := res.RouteOutcome.ActualModel.Provider; got != "fallback" {
		t.Fatalf("served by %q, want the fallback", got)
	}

	primaryBinding, _ := provider.EvidenceBindingFor(primarySrv.URL, "ollama")
	fallbackBinding, _ := provider.EvidenceBindingFor(fallbackSrv.URL, "ollama")
	if rows, _ := handle.Log().EvidenceRows(context.Background(), primaryBinding.Endpoint, model); len(rows) != 0 {
		t.Fatalf("primary got %d rows after its 503, want 0", len(rows))
	}
	rows, err := handle.Log().EvidenceRows(context.Background(), fallbackBinding.Endpoint, model)
	if err != nil || len(rows) == 0 {
		t.Fatalf("fallback EvidenceRows = %d rows (err=%v), want the run's observations", len(rows), err)
	}
	for _, r := range rows {
		if r.Digest != fallbackDigest {
			t.Errorf("fallback %s row filed under digest %q, want %q", r.Capability, r.Digest, fallbackDigest)
		}
	}
}

// observedRunCaps returns the capabilities with a real-run observed yes for
// model at baseURL (openai-compat, name-only), read from the store golem uses
// for root. Call it after the run has returned.
func observedRunCaps(t *testing.T, root, baseURL, model string) []string {
	t.Helper()
	h := mcOpen(t, root)
	defer func() { _ = h.Close() }()
	binding, err := provider.EvidenceBindingFor(baseURL, "openai-compat")
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}
	rows, err := h.Log().EvidenceRows(context.Background(), binding.Endpoint, model)
	if err != nil {
		t.Fatalf("EvidenceRows: %v", err)
	}
	readings := fingerprint.ReadCapabilities(rows, binding.Adapter, "", time.Now().Add(time.Second))
	var caps []string
	for _, name := range []string{"chat", "stream", "tool_call"} {
		if o := readings[name].Observed; o != nil && o.State == fingerprint.CapProbeYes && o.Method == fingerprint.MethodObservedRun {
			caps = append(caps, name)
		}
	}
	return caps
}

func requireObservedRun(t *testing.T, what, root, baseURL, model string) {
	t.Helper()
	if caps := observedRunCaps(t, root, baseURL, model); !slices.Contains(caps, "chat") || !slices.Contains(caps, "stream") {
		t.Errorf("%s: observed capabilities for %s = %v, want chat and stream recorded from the real run", what, model, caps)
	}
}

func requireNoObservedRun(t *testing.T, what, root, baseURL, model string) {
	t.Helper()
	if caps := observedRunCaps(t, root, baseURL, model); len(caps) != 0 {
		t.Errorf("%s: observed capabilities for %s = %v, want none: no request reached it", what, model, caps)
	}
}

func sessionTool(t *testing.T, sess *replSession, name string) agent.Tool {
	t.Helper()
	for _, tl := range sess.tools {
		if tl.Spec().Name == name {
			return tl
		}
	}
	t.Fatalf("%s is not mounted", name)
	return nil
}

// Every caller golem builds after startup must carry the recorder, or the
// model calls it makes record nothing. Each case sends requests through one
// caller only, to a model no other caller in the case reaches.
func TestREPL_RebuiltCallersRecordRealRuns(t *testing.T) {
	dispatchArgs := json.RawMessage(`{"tasks":["say hello"]}`)

	t.Run("/model set", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			_ = slash(t, sess, "/model set swap")
			if _, err := runOnce(t.Context(), io.Discard, nil, sess, "who serves", nil); err != nil {
				t.Fatalf("turn after /model set: %v", err)
			}
		})
		requireObservedRun(t, "the turn after /model set", fx.root, fx.alt.url, "alt-model")
		requireNoObservedRun(t, "the startup model", fx.root, fx.primary.url, "agent-model")
	})

	t.Run("dispatch built at startup", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, []string{"-dispatch"}, func(t *testing.T, sess *replSession) {
			if out, err := sessionTool(t, sess, agenttools.DispatchToolName).Invoke(t.Context(), dispatchArgs); err != nil || out.IsError {
				t.Fatalf("dispatch = %+v, %v; want success", out, err)
			}
		})
		requireObservedRun(t, "a dispatched child", fx.root, fx.primary.url, "agent-model")
	})

	t.Run("dispatch rebuilt by /model set", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, []string{"-dispatch"}, func(t *testing.T, sess *replSession) {
			_ = slash(t, sess, "/model set swap")
			if out, err := sessionTool(t, sess, agenttools.DispatchToolName).Invoke(t.Context(), dispatchArgs); err != nil || out.IsError {
				t.Fatalf("dispatch after /model set = %+v, %v; want success", out, err)
			}
		})
		requireObservedRun(t, "a child dispatched after /model set", fx.root, fx.alt.url, "alt-model")
		requireNoObservedRun(t, "the startup model", fx.root, fx.primary.url, "agent-model")
	})

	t.Run("delegate_code", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, []string{"-delegate", "-delegate-role", "swap"}, func(t *testing.T, sess *replSession) {
			if out, err := sessionTool(t, sess, "delegate_code").Invoke(t.Context(), json.RawMessage(`{"prompt":"write func A"}`)); err != nil || out.IsError {
				t.Fatalf("delegate_code = %+v, %v; want success", out, err)
			}
		})
		requireObservedRun(t, "the delegate's call", fx.root, fx.alt.url, "alt-model")
		requireNoObservedRun(t, "the startup model", fx.root, fx.primary.url, "agent-model")
	})
}

// An interactive session defers its preflight to the first goal and builds the
// caller that goal uses there (#946): that caller records too.
func TestLazyPreflight_FirstGoalRecordsRealRun(t *testing.T) {
	srv := newLazyServer(t, "tools")
	root := t.TempDir()
	repl := startLazyREPL(t, srv.URL, `"agent": `+lazyModel("tools", lazyToolCaps, 32768), "-no-probe", "-root", root)
	mustContain(t, "the first goal", repl.cmd("hello"), "answered")
	_ = repl.close()
	requireObservedRun(t, "the first goal of a lazy session", root, srv.URL, "tools")
}

// /use rebuilds dispatch and delegate_code on the new profile's provider
// stack: the rebuilt tools record too. No goal runs, so only the tool under
// test reaches the profile's model.
func TestREPL_UseRebuiltToolsRecordRealRuns(t *testing.T) {
	for _, tc := range []struct {
		name, golem, tool, args string
	}{
		{"dispatch", `{"dispatch": true}`, agenttools.DispatchToolName, `{"tasks":["say hello"]}`},
		{"delegate_code", `{"delegate": true, "delegate_role": "coding"}`, "delegate_code", `{"prompt":"write func A"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newModelSwitchFixture(t, "")
			storeRoot := withIsolatedProfileStore(t)
			role := `{"name": "alt-model", "provider": "alt", "type": "dense", "context_window": 16384, "capabilities": ["chat", "generate", "stream", "tool_call"]}`
			writeUserProfileFile(t, storeRoot, "next", fmt.Sprintf(`{
  "providers": {"alt": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"}},
  "models": {"agent": %s, "coding": %s},
  "defaults": {"agent": "agent"},
  "golem": %s
}`, fx.alt.url, role, role, tc.golem))
			// Profile routing defaults apply only under the Trusted runtime profile.
			fx.withSession(t, []string{"-profile", "trusted"}, func(t *testing.T, sess *replSession) {
				if got := slash(t, sess, "/use user/next"); !strings.Contains(got, "profile: user/next\n") || strings.Contains(got, "was suppressed") {
					t.Fatalf("/use user/next =\n%s", got)
				}
				if out, err := sessionTool(t, sess, tc.tool).Invoke(t.Context(), json.RawMessage(tc.args)); err != nil || out.IsError {
					t.Fatalf("%s after /use = %+v, %v; want success", tc.tool, out, err)
				}
			})
			requireObservedRun(t, tc.tool+" rebuilt by /use", fx.root, fx.alt.url, "alt-model")
			requireNoObservedRun(t, "the startup model", fx.root, fx.primary.url, "agent-model")
		})
	}
}

// The deferred preflight rebuilds dispatch for the checked chain, and, when
// discovery moved the provider stack, delegate_code too (#946): both record.
func TestLazyPreflight_RebuiltToolsRecordRealRuns(t *testing.T) {
	lazySession := func(t *testing.T, cfgPath, root string, extra []string, body func(t *testing.T, sess *replSession)) {
		t.Helper()
		stdin, stdout, stderr := runTestFiles(t)
		errStop := errors.New("stop after session ready")
		args := append([]string{"-config", cfgPath, "-root", root, "-no-cap-probe", "-no-session", "-no-memory", "-no-rag",
			"-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor"}, extra...)
		err := run(args, stdin, stdout, stderr, runHooks{
			forceLazyPreflight: true,
			startAutoIndex:     func() func() { return func() {} },
			afterSessionReady: func(sess *replSession) error {
				if !sess.lazyPreflight.pending() {
					t.Error("the session started without a deferred preflight")
				}
				if perr := sess.ensurePreflight(t.Context(), io.Discard); perr != nil {
					t.Errorf("ensurePreflight: %v", perr)
					return errStop
				}
				body(t, sess)
				return errStop
			},
		})
		if !errors.Is(err, errStop) {
			t.Fatalf("run = %v\nstderr:\n%s", err, readRunTestFile(t, stderr))
		}
	}

	t.Run("dispatch", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		lazySession(t, fx.configPath, fx.root, []string{"-no-probe", "-dispatch"}, func(t *testing.T, sess *replSession) {
			if out, err := sessionTool(t, sess, agenttools.DispatchToolName).Invoke(t.Context(), json.RawMessage(`{"tasks":["say hello"]}`)); err != nil || out.IsError {
				t.Fatalf("dispatch after the deferred preflight = %+v, %v; want success", out, err)
			}
		})
		requireObservedRun(t, "a child dispatched after the deferred preflight", fx.root, fx.primary.url, "agent-model")
	})

	t.Run("delegate_code on a discovered provider stack", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		// The configured primary port is dead; discovery finds the live one, so
		// the preflight rebuilds the provider stack and delegate_code with it.
		raw, err := os.ReadFile(fx.configPath)
		if err != nil {
			t.Fatal(err)
		}
		moved := strings.Replace(string(raw), fx.primary.url, deadURL(t), 1)
		if moved == string(raw) {
			t.Fatal("fixture config shape changed")
		}
		if err := os.WriteFile(fx.configPath, []byte(moved), 0o600); err != nil {
			t.Fatal(err)
		}
		scanOnly(t, fx.primary.url)
		lazySession(t, fx.configPath, fx.root, []string{"-delegate", "-delegate-role", "swap"}, func(t *testing.T, sess *replSession) {
			if !sess.lazyPreflight.backend.rebuilt {
				t.Fatal("discovery did not rebuild the provider stack")
			}
			if out, err := sessionTool(t, sess, "delegate_code").Invoke(t.Context(), json.RawMessage(`{"prompt":"write func A"}`)); err != nil || out.IsError {
				t.Fatalf("delegate_code after the deferred preflight = %+v, %v; want success", out, err)
			}
		})
		requireObservedRun(t, "delegate_code rebuilt by the deferred preflight", fx.root, fx.alt.url, "alt-model")
	})
}

// An /escalate turn rebuilds dispatch on the escalation profile's own provider
// stack: a child it dispatches records under the dispatch role's endpoint,
// which nothing else in the session reaches.
func TestREPL_EscalateRebuiltDispatchRecordsRealRuns(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	isolateUserDirs(t)
	unsetenvForTest(t, sourceEnvBaseURL)

	primarySrv := newScriptedEscalateServer(t, "primary-m", nil)
	kidSrv := newScriptedEscalateServer(t, "kid-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "kid-m", "child done", 8, 3)
	})
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(callIndex int, _ string, w http.ResponseWriter, _ *http.Request) {
		if callIndex == 0 {
			writeEscalateToolCall(w, "cloud-m", "call-dispatch-1", agenttools.DispatchToolName, `{"tasks":["say hello"]}`, 15, 5)
			return
		}
		writeEscalateChatReply(w, "cloud-m", "escalation done", 20, 6)
	})

	role := func(name, prov string) string {
		return fmt.Sprintf(`{"name": %q, "provider": %q, "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}`, name, prov)
	}
	writeUserProfileFile(t, storeRoot, "primary", fmt.Sprintf(`{
  "providers": {"local": {"base_url": %q, "api_format": "openai-compat"}},
  "models": {"agent": %s},
  "defaults": {"agent": "agent"},
  "golem": {"escalation_profile": "user/cloud"}
}`, primarySrv.srv.URL, role("primary-m", "local")))
	writeUserProfileFile(t, storeRoot, "cloud", fmt.Sprintf(`{
  "providers": {"cloud": {"base_url": %q, "api_format": "openai-compat"}, "kid": {"base_url": %q, "api_format": "openai-compat"}},
  "models": {"agent": %s, "child": %s},
  "defaults": {"agent": "agent"},
  "golem": {"dispatch": true, "dispatch_role": "child"}
}`, escSrv.srv.URL, kidSrv.srv.URL, role("cloud-m", "cloud"), role("kid-m", "kid")))

	root := t.TempDir()
	repl := startLiveREPL(t, runHooks{}, "-root", root, "-profile", "trusted", "-use", "user/primary",
		"-no-rag", "-no-auto-index", "-no-memory", "-no-session", "-no-git-context", "-no-project-context",
		"-no-editor", "-no-color", "-no-probe", "-no-cap-probe")
	mustContain(t, "/escalate", repl.cmd("/escalate dispatch one child"), "escalation done")
	_ = repl.close()

	requireObservedRun(t, "the child an escalated turn dispatched", root, kidSrv.srv.URL, "kid-m")
	requireObservedRun(t, "the escalated turn", root, escSrv.srv.URL, "cloud-m")
	requireNoObservedRun(t, "the primary model", root, primarySrv.srv.URL, "primary-m")
}
