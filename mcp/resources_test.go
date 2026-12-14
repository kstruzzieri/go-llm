package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestConfigViewResource pins the additive go-llm://configview/v1 resource:
// it renders the configview snapshot, performs ZERO network I/O on read, and
// leaves the overloaded chat role requirement-less (candidates stay unknown).
func TestConfigViewResource(t *testing.T) {
	var hits atomic.Int64
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgBody := `{
  "providers": {"local": {"base_url": "http://localhost:1", "api_format": "openai-compat"}},
	"models": {
	  "agent": {"name": "m1", "provider": "local", "type": "dense"},
	  "completion": {"name": "fim", "provider": "local", "type": "dense", "capabilities": ["generate", "insert"]}
	},
	"defaults": {"chat": "agent", "completion": "completion", "embedding": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	env := newTestEnv(t, mock, WithConfig(cfgPath))
	defer env.cleanup()

	before := hits.Load()
	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://configview/v1",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if got := hits.Load(); got != before {
		t.Fatalf("configview read performed %d network request(s); must be zero", got-before)
	}
	if len(result.Contents) == 0 {
		t.Fatal("expected non-empty contents")
	}

	var snap configview.Snapshot
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &snap); err != nil {
		t.Fatalf("configview/v1 not a Snapshot: %v", err)
	}
	if !snap.Ready {
		t.Fatalf("snapshot not ready: %+v", snap.Diagnostics)
	}
	if snap.Origin.Source != "explicit_path" {
		t.Fatalf("origin = %q, want explicit_path", snap.Origin.Source)
	}
	if strings.Contains(result.Contents[0].Text, cfgPath) {
		t.Fatal("resource leaks the config path")
	}
	// chat is deliberately requirement-less at the MCP boundary (it serves
	// both chat and generate ops); its candidates must be unknown, not guessed.
	sawChat := false
	for _, b := range snap.Bindings {
		if b.UseCase != "chat" {
			continue
		}
		sawChat = true
		for _, c := range b.Candidates {
			if c.Eligibility != configview.EligibilityUnknown {
				t.Fatalf("chat candidate %s = %s, want unknown (no declared shape)", c.Selector, c.Eligibility)
			}
		}
	}
	if !sawChat {
		t.Fatal("no chat binding in snapshot")
	}

	sawCompletion := false
	for _, b := range snap.Bindings {
		if b.UseCase != "completion" {
			continue
		}
		for _, c := range b.Candidates {
			if c.Selector != "local/fim" {
				continue
			}
			sawCompletion = true
			if c.Eligibility != configview.EligibilityEligible {
				t.Fatalf("completion candidate %s = %s, want eligible", c.Selector, c.Eligibility)
			}
		}
	}
	if !sawCompletion {
		t.Fatal("no local/fim completion candidate in snapshot")
	}
}

func TestConfigViewResourceReportsAutoDiscoveredOrigin(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgBody := `{
  "providers": {"local": {"base_url": "http://localhost:1", "api_format": "openai-compat"}},
  "models": {"agent": {"name": "m1", "provider": "local", "type": "dense"}},
  "defaults": {"chat": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_LLM_CONFIG", cfgPath)

	env := newTestEnv(t, http.NotFoundHandler())
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://configview/v1",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}

	var snap configview.Snapshot
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &snap); err != nil {
		t.Fatalf("configview/v1 not a Snapshot: %v", err)
	}
	if snap.Origin.Source != "env_override" {
		t.Fatalf("origin = %q, want env_override", snap.Origin.Source)
	}
	if strings.Contains(result.Contents[0].Text, cfgPath) {
		t.Fatal("resource leaks the auto-discovered config path")
	}
}

func TestConfigViewResourceProviderKeySource(t *testing.T) {
	const (
		synthLiteral = "SYNTHETIC-816-MCP-LITERAL-KEY"
		synthEnvA    = "SYNTHETIC-816-MCP-ENV-ALPHA"
		synthEnvB    = "SYNTHETIC-816-MCP-ENV-BRAVO"
	)
	t.Setenv("MCP_816_KEY_A", synthEnvA)
	t.Setenv("MCP_816_KEY_B", synthEnvB)

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgBody := `{
  "providers": {
    "keyless": {"base_url": "http://localhost:1", "api_format": "openai-compat"},
    "lit": {"base_url": "http://localhost:2", "api_format": "openai-compat", "api_key": "` + synthLiteral + `"},
    "single": {"base_url": "http://localhost:3", "api_format": "openai-compat", "api_key": "${MCP_816_KEY_A}"},
    "multi": {"base_url": "http://localhost:4", "api_format": "openai-compat", "api_key": "${MCP_816_KEY_A}:${MCP_816_KEY_B}"}
  },
  "models": {"agent": {"name": "m1", "provider": "keyless", "type": "dense"}},
  "defaults": {"chat": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	env := newTestEnv(t, http.NotFoundHandler(), WithConfig(cfgPath))
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://configview/v1",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	raw := result.Contents[0].Text
	for _, secret := range []string{synthLiteral, synthEnvA, synthEnvB} {
		if strings.Contains(raw, secret) {
			t.Fatalf("go-llm://configview/v1 leaked secret token")
		}
	}

	var snap configview.Snapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatalf("configview/v1 not a Snapshot: %v", err)
	}
	byName := map[string]configview.ProviderSummary{}
	for _, p := range snap.Providers {
		byName[p.Name] = p
	}
	cases := []struct {
		provider      string
		wantHasKey    bool
		wantKeySource configview.KeySource
		wantRefNames  []string
	}{
		{provider: "keyless", wantHasKey: false, wantKeySource: configview.KeySourceNone},
		{provider: "lit", wantHasKey: true, wantKeySource: configview.KeySourceLiteral},
		{provider: "single", wantHasKey: true, wantKeySource: configview.KeySourceEnvRef, wantRefNames: []string{"MCP_816_KEY_A"}},
		{provider: "multi", wantHasKey: true, wantKeySource: configview.KeySourceEnvRef, wantRefNames: []string{"MCP_816_KEY_A", "MCP_816_KEY_B"}},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			p, ok := byName[tc.provider]
			if !ok {
				t.Fatalf("provider %q missing from snapshot", tc.provider)
			}
			if p.HasKey != tc.wantHasKey || p.KeySource != tc.wantKeySource || !slices.Equal(p.KeyRefNames, tc.wantRefNames) {
				t.Errorf("%s = %+v, want HasKey=%v KeySource=%q KeyRefNames=%v",
					tc.provider, p, tc.wantHasKey, tc.wantKeySource, tc.wantRefNames)
			}
		})
	}
}

func TestHealthResource(t *testing.T) {
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	env := newTestEnv(t, mock)
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://health",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if len(result.Contents) == 0 {
		t.Fatal("expected non-empty contents")
	}

	var health map[string]any
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &health); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}

	ollamaSection, ok := health["ollama"].(map[string]any)
	if !ok {
		t.Fatal("missing ollama section in health")
	}
	if _, ok := ollamaSection["available"]; !ok {
		t.Error("missing 'available' field in ollama section")
	}

	ragSection, ok := health["rag"].(map[string]any)
	if !ok {
		t.Fatal("missing rag section in health")
	}
	if enabled, ok := ragSection["enabled"].(bool); !ok || enabled {
		t.Error("rag.enabled should be false in test (RAG disabled)")
	}
}

func TestModelsResource(t *testing.T) {
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b"}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	env := newTestEnv(t, mock)
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://models",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}

	var models []map[string]any
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &models); err != nil {
		t.Fatalf("unmarshal models: %v", err)
	}
	if len(models) != 1 {
		t.Errorf("model count = %d, want 1", len(models))
	}
}

func TestRAGStatsResourceDisabled(t *testing.T) {
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	env := newTestEnv(t, mock)
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://rag/stats",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}

	var stats map[string]any
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if enabled, ok := stats["enabled"].(bool); !ok || enabled {
		t.Error("expected enabled=false when RAG disabled")
	}
}

func TestConfigResource(t *testing.T) {
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	env := newTestEnv(t, mock)
	defer env.cleanup()

	result, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://config",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}

	var cfg map[string]any
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if _, ok := cfg["has_config"]; !ok {
		t.Error("missing 'has_config' field")
	}
	if _, ok := cfg["resolved"]; !ok {
		t.Error("missing 'resolved' field")
	}
}

func TestModelsResourceRoutesThroughRegistry(t *testing.T) {
	mock := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models":[{"name":"qwen3:8b","size":4700000000}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	env := newTestEnv(t, mock)
	defer env.cleanup()

	res, err := env.session.ReadResource(context.Background(), &gomcp.ReadResourceParams{
		URI: "go-llm://models",
	})
	if err != nil {
		t.Fatalf("ReadResource() error = %v", err)
	}
	if len(res.Contents) == 0 {
		t.Fatalf("ReadResource() returned no contents")
	}
	// listedModelInfo carries a "provider" field; the old direct-ollama path
	// (raw ollama.ModelInfo) did not. Asserting it proves we now route through
	// s.listModels / the registry.
	var listed []listedModelInfo
	if err := json.Unmarshal([]byte(res.Contents[0].Text), &listed); err != nil {
		t.Fatalf("unmarshal listed models: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("model count = %d, want 1", len(listed))
	}
	if listed[0].Provider == "" {
		t.Errorf("provider field empty; resource did not route through the registry")
	}
}

func TestModelDetailResourceUsesProviderRegistry(t *testing.T) {
	openAIMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"local-fim","object":"model"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer openAIMock.Close()

	cfgPath := writeOpenAICompatOnlyConfig(t, t.TempDir(), openAIMock.URL)
	s, err := NewServer(context.Background(), WithConfig(cfgPath), WithRAGDisabled())
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	result, err := s.handleModelDetailResource(context.Background(), &gomcp.ReadResourceRequest{
		Params: &gomcp.ReadResourceParams{URI: "go-llm://models/local-fim"},
	})
	if err != nil {
		t.Fatalf("handleModelDetailResource() error = %v", err)
	}

	var info struct {
		Provider string `json:"provider"`
		Name     string `json:"name"`
	}
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &info); err != nil {
		t.Fatalf("unmarshal model detail: %v", err)
	}
	if info.Provider != "vllm-local" || info.Name != "local-fim" {
		t.Fatalf("model detail = %+v, want vllm-local/local-fim", info)
	}
}

func TestModelDetailResourceUsesDirectMetadataWhenListFails(t *testing.T) {
	showHit := false
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.WriteHeader(http.StatusOK)
		case "/api/tags":
			http.Error(w, `{"error":"tags unavailable"}`, http.StatusServiceUnavailable)
		case "/api/show":
			showHit = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"details":{"family":"qwen3","parameter_size":"8B","quantization_level":"Q4_K_M"},"digest":"abc123","template":"{{.Prompt}}"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mock.Close()

	s, err := NewServer(context.Background(), WithOllamaURL(mock.URL), WithRAGDisabled())
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	defer func() { _ = s.Close() }()

	result, err := s.handleModelDetailResource(context.Background(), &gomcp.ReadResourceRequest{
		Params: &gomcp.ReadResourceParams{URI: "go-llm://models/qwen3:8b"},
	})
	if err != nil {
		t.Fatalf("handleModelDetailResource() error = %v", err)
	}
	if !showHit {
		t.Fatal("model detail resource did not fall back to direct model metadata")
	}

	var info struct {
		Provider      string `json:"provider"`
		Name          string `json:"name"`
		Family        string `json:"family"`
		ParameterSize string `json:"parameter_size"`
	}
	if err := json.Unmarshal([]byte(result.Contents[0].Text), &info); err != nil {
		t.Fatalf("unmarshal model detail: %v", err)
	}
	if info.Provider != "ollama" || info.Name != "qwen3:8b" {
		t.Fatalf("model detail = %+v, want ollama/qwen3:8b", info)
	}
	if info.Family != "qwen3" || info.ParameterSize != "8B" {
		t.Fatalf("model detail = %+v, want qwen3 8B metadata", info)
	}
}

// routeSnapshotEngine serves canned routing snapshots so the route://
// projections can be pinned without real breaker, warmth, or sticky clocks.
type routeSnapshotEngine struct {
	*recordingRouteEngine
	breakers map[string]provider.BreakerInfo
	warm     []provider.WarmModel
	sticky   map[string]provider.StickyRouteInfo
}

func (e routeSnapshotEngine) BreakerInfo(name string) (provider.BreakerInfo, bool) {
	info, ok := e.breakers[name]
	return info, ok
}

func (e routeSnapshotEngine) WarmthSnapshot() []provider.WarmModel { return e.warm }

func (e routeSnapshotEngine) StickyRoutes() map[string]provider.StickyRouteInfo { return e.sticky }

// routeResourceHandler is the method-expression form of a route:// handler.
type routeResourceHandler func(*Server, context.Context, *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error)

// TestRouteBreakersResourceJSON pins the route://breakers wire projection:
// state by name, zero times and absent error classes omitted, times in UTC,
// the last error reduced to its bounded routing class, and [] when no
// registered provider has a breaker yet. Raw error text can carry endpoint
// URLs and credentials, so it must never reach resource readers.
func TestRouteBreakersResourceJSON(t *testing.T) {
	edt := time.FixedZone("EDT", -4*60*60)
	openFailure := time.Date(2026, 10, 3, 8, 15, 30, 123_000_000, edt)
	halfOpenFailure := time.Date(2026, 10, 3, 7, 59, 0, 0, edt)
	urlErr := &url.Error{
		Op:  "Post",
		URL: "http://user:hunter2@10.9.8.7:8080/v1/chat/completions?api_key=sk-secret",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")},
	}

	reg := provider.NewRegistry()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		if err := reg.Register(&fakeRouteProvider{name: name}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{
		providerRegistry: reg,
		router: routeSnapshotEngine{
			recordingRouteEngine: newRecordingRouteEngine(""),
			breakers: map[string]provider.BreakerInfo{
				"alpha": {State: provider.BreakerClosed},
				"beta": {
					State:       provider.BreakerOpen,
					Failures:    3,
					LastFailure: openFailure,
					LastError:   urlErr,
					RecoverAt:   openFailure.Add(30 * time.Second),
				},
				"gamma": {
					State:       provider.BreakerHalfOpen,
					Failures:    3,
					LastFailure: halfOpenFailure,
					LastError:   &provider.HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"},
				},
			},
		},
	}

	res, err := s.handleRouteBreakersResource(context.Background(), nil)
	if err != nil {
		t.Fatalf("handleRouteBreakersResource() error = %v", err)
	}
	got := res.Contents[0].Text
	for _, leak := range []string{"10.9.8.7", "hunter2", "sk-secret", "refused", "Service Unavailable"} {
		if strings.Contains(got, leak) {
			t.Errorf("route://breakers leaks raw error text %q", leak)
		}
	}
	want := `[
  {
    "provider": "alpha",
    "state": "closed",
    "failures": 0
  },
  {
    "provider": "beta",
    "state": "open",
    "failures": 3,
    "last_failure": "2026-10-03T12:15:30.123Z",
    "recover_at": "2026-10-03T12:16:00.123Z",
    "last_error_class": "network"
  },
  {
    "provider": "gamma",
    "state": "half-open",
    "failures": 3,
    "last_failure": "2026-10-03T11:59:00Z",
    "last_error_class": "5xx"
  }
]`
	if got != want {
		t.Errorf("route://breakers JSON:\n%s\nwant:\n%s", got, want)
	}

	// Breakers are created lazily on first use, so registered providers
	// without one are skipped and an all-skipped read is [], never null.
	s.router = routeSnapshotEngine{recordingRouteEngine: newRecordingRouteEngine("")}
	res, err = s.handleRouteBreakersResource(context.Background(), nil)
	if err != nil {
		t.Fatalf("handleRouteBreakersResource() error = %v", err)
	}
	if got := res.Contents[0].Text; got != "[]" {
		t.Errorf("route://breakers with no breakers = %s, want []", got)
	}
}

// TestRouteWarmthAndStickyResourceJSON pins the route://warmth and
// route://sticky wire projections: flat provider/model keys, warmth sorted by
// provider then model, times in UTC, zero times and zero VRAM omitted, and the
// empty forms [] and {} rather than null.
func TestRouteWarmthAndStickyResourceJSON(t *testing.T) {
	edt := time.FixedZone("EDT", -4*60*60)
	loadedAt := time.Date(2026, 10, 3, 8, 0, 0, 0, edt)
	key := provider.ModelKey{Provider: "local", Model: "qwen3:8b"}
	embedKey := provider.ModelKey{Provider: "local", Model: "qwen3-embedding:8b"}
	populated := routeSnapshotEngine{
		recordingRouteEngine: newRecordingRouteEngine(""),
		// Deliberately unsorted. The embedding entry has VRAM 0 the way
		// OllamaWarmthSource.RecordUse leaves it until the next poll.
		warm: []provider.WarmModel{
			{Key: key, Info: provider.WarmthInfo{Loaded: true, Since: loadedAt, ExpiresAt: loadedAt.Add(5 * time.Minute), VRAM: 5.5}},
			{Key: embedKey, Info: provider.WarmthInfo{Loaded: true, Since: loadedAt, ExpiresAt: loadedAt.Add(5 * time.Minute)}},
			{Key: provider.ModelKey{Provider: "cloud", Model: "zeta"}, Info: provider.WarmthInfo{}},
		},
		sticky: map[string]provider.StickyRouteInfo{
			"9f86d081884c7d659a2feaa0c55ad015": {
				Key:        key,
				Score:      0.875,
				Reason:     "score=0.875, quality=high, speed=fast",
				CreatedAt:  loadedAt,
				LastUsedAt: loadedAt.Add(time.Minute),
				ExpiresAt:  loadedAt.Add(31 * time.Minute),
			},
			"2c26b46b68ffc68ff99b453c1d304134": {
				Key:    embedKey,
				Score:  0.5,
				Reason: "score=0.500, quality=medium, speed=fast",
			},
		},
	}
	empty := routeSnapshotEngine{recordingRouteEngine: newRecordingRouteEngine("")}

	tests := []struct {
		name   string
		read   routeResourceHandler
		engine routeSnapshotEngine
		want   string
	}{
		{"warmth empty", (*Server).handleRouteWarmthResource, empty, `[]`},
		{"warmth", (*Server).handleRouteWarmthResource, populated, `[
  {
    "provider": "cloud",
    "model": "zeta",
    "loaded": false
  },
  {
    "provider": "local",
    "model": "qwen3-embedding:8b",
    "loaded": true,
    "since": "2026-10-03T12:00:00Z",
    "expires_at": "2026-10-03T12:05:00Z"
  },
  {
    "provider": "local",
    "model": "qwen3:8b",
    "loaded": true,
    "since": "2026-10-03T12:00:00Z",
    "expires_at": "2026-10-03T12:05:00Z",
    "vram_gb": 5.5
  }
]`},
		{"sticky empty", (*Server).handleRouteStickyResource, empty, `{}`},
		{"sticky", (*Server).handleRouteStickyResource, populated, `{
  "2c26b46b68ffc68ff99b453c1d304134": {
    "provider": "local",
    "model": "qwen3-embedding:8b",
    "score": 0.5,
    "reason": "score=0.500, quality=medium, speed=fast"
  },
  "9f86d081884c7d659a2feaa0c55ad015": {
    "provider": "local",
    "model": "qwen3:8b",
    "score": 0.875,
    "reason": "score=0.875, quality=high, speed=fast",
    "created_at": "2026-10-03T12:00:00Z",
    "last_used_at": "2026-10-03T12:01:00Z",
    "expires_at": "2026-10-03T12:31:00Z"
  }
}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := tt.read(&Server{router: tt.engine}, context.Background(), nil)
			if err != nil {
				t.Fatalf("read error = %v", err)
			}
			if got := res.Contents[0].Text; got != tt.want {
				t.Errorf("JSON:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

// TestRouteResourcesWithoutRouter pins the empty forms for a server whose
// router is gone, as after Close: reads return [] or {}, never null or a panic.
func TestRouteResourcesWithoutRouter(t *testing.T) {
	for name, c := range map[string]struct {
		read routeResourceHandler
		want string
	}{
		"breakers": {(*Server).handleRouteBreakersResource, `[]`},
		"warmth":   {(*Server).handleRouteWarmthResource, `[]`},
		"sticky":   {(*Server).handleRouteStickyResource, `{}`},
	} {
		res, err := c.read(&Server{}, context.Background(), nil)
		if err != nil {
			t.Fatalf("%s: read error = %v", name, err)
		}
		if got := res.Contents[0].Text; got != c.want {
			t.Errorf("%s without router = %s, want %s", name, got, c.want)
		}
	}
}

// countingCapProber counts capability checks; profiling is not expected.
type countingCapProber struct{ calls atomic.Int64 }

func (p *countingCapProber) ProbeCapabilities(context.Context, string, fingerprint.CapabilityProbeRequest) (fingerprint.CapabilityProbeResult, error) {
	p.calls.Add(1)
	yes := func(c string, k fingerprint.EvidenceKind) fingerprint.ProbeAnswer {
		return fingerprint.ProbeAnswer{Capability: c, Source: fingerprint.EvidenceSourceProbe, Kind: k, State: fingerprint.CapProbeYes}
	}
	return fingerprint.CapabilityProbeResult{Method: fingerprint.MethodChatStreamTools, Requests: 1, Answers: []fingerprint.ProbeAnswer{
		yes("chat", fingerprint.EvidenceKindAnswer), yes("stream", fingerprint.EvidenceKindAnswer), yes("tool_call", fingerprint.EvidenceKindAnswer),
	}}, nil
}
func (p *countingCapProber) DetectKind(context.Context, string) (*fingerprint.KindDetection, error) {
	return nil, errors.New("profiling is not expected")
}
func (p *countingCapProber) ProbeChat(context.Context, string, interface{}) (*fingerprint.ChatMetrics, error) {
	return nil, errors.New("profiling is not expected")
}
func (p *countingCapProber) ProbeEmbedding(context.Context, string) (*fingerprint.EmbeddingMetrics, error) {
	return nil, errors.New("profiling is not expected")
}

// TestConfigViewResource_LogBoundRegistryStartsNoCheck pins that resource reads
// over a log-bound registry start no capability check.
func TestConfigViewResource_LogBoundRegistryStartsNoCheck(t *testing.T) {
	ctx := context.Background()
	cfgPath := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "providers": {"local": {"base_url": "http://127.0.0.1:1", "api_format": "openai-compat"}},
  "models": {"agent": {"name": "m1", "provider": "local", "type": "dense"}},
  "defaults": {"chat": "agent"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t, http.NotFoundHandler(), WithConfig(cfgPath))
	defer env.cleanup()

	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, filepath.Join(t.TempDir(), "fingerprints.db"), ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := fingerprint.NewStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	if err := reg.Register(&mutableModelProvider{fakeRouteProvider: &fakeRouteProvider{name: "local"}, models: []provider.ModelInfo{{Name: "m1"}}}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RefreshModels(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	binding, err := provider.EvidenceBindingFor("http://127.0.0.1:1", "openai-compat")
	if err != nil {
		t.Fatal(err)
	}
	prober := &countingCapProber{}
	mr, err := provider.NewModelRegistry(reg, nil,
		provider.WithEvidenceLog(store, func(string) (provider.EvidenceBinding, bool) { return binding, true }),
		provider.WithCapabilityProber(func(context.Context, provider.ModelKey, *provider.ModelInfo, provider.Provider) (*provider.FingerprintProberSpec, error) {
			return &provider.FingerprintProberSpec{Prober: prober}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	env.server.mu.Lock()
	env.server.providerRegistry, env.server.modelRegistry = reg, mr
	env.server.mu.Unlock()

	for _, uri := range []string{"go-llm://configview/v1", "go-llm://models", "go-llm://config", "go-llm://health"} {
		if _, err := env.session.ReadResource(ctx, &gomcp.ReadResourceParams{URI: uri}); err != nil {
			t.Fatalf("ReadResource(%s): %v", uri, err)
		}
	}
	if n := prober.calls.Load(); n != 0 {
		t.Fatalf("resource reads started %d checks; want 0", n)
	}
	// Positive control: the counter sees a caller's request.
	if _, err := mr.ResolveToolCall(ctx, provider.ModelKey{Provider: "local", Model: "m1"}); err != nil || prober.calls.Load() != 1 {
		t.Fatalf("control: err=%v calls=%d; want one check", err, prober.calls.Load())
	}
}
