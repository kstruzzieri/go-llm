package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
