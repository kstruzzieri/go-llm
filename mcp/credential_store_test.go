package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestServerWithCredentialStoreReachesTransportAndRespectsWorkingDir(t *testing.T) {
	const storeSecret = "sk-mcp-store-secret-11223344"

	var gotAuth atomic.Value
	gotAuth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "test-model"}}})
		case "/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgJSON := `{
  "providers": {
    "hosted": {"base_url": "` + srv.URL + `", "api_format": "openai-compat"}
  },
  "models": {"chat": {"name": "test-model", "provider": "hosted", "type": "dense"}},
  "defaults": {"chat": "chat"}
}`

	t.Run("explicit config resolves key from store", func(t *testing.T) {
		gotAuth.Store("")
		cfgPath := filepath.Join(t.TempDir(), "models.json")
		if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", srv.URL, storeSecret); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		s, err := NewServer(ctx, WithConfig(cfgPath), WithRAGDisabled(), WithCredentialStore(store))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer func() { _ = s.Close() }()

		if err := s.ensureModelRegistry(ctx); err != nil {
			t.Fatalf("ensureModelRegistry: %v", err)
		}
		p, ok := s.providerRegistry.Get("hosted")
		if !ok {
			t.Fatal("hosted provider not registered")
		}
		bctx, err := s.destGate.Bind(ctx, provider.DestinationPurposeModelRefresh, "hosted")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Models(bctx); err != nil {
			t.Fatalf("Models: %v", err)
		}
		if got := gotAuth.Load().(string); got != "Bearer "+storeSecret {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer "+storeSecret)
		}
		before := store.GetCount()
		view, err := s.handleConfigViewResource(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw := view.Contents[0].Text
		var snap configview.Snapshot
		if err := json.Unmarshal([]byte(raw), &snap); err != nil || len(snap.Providers) != 1 {
			t.Fatalf("invalid config view: %v", err)
		}
		if !snap.Providers[0].HasKey || snap.Providers[0].KeySource != configview.KeySourceCredentialStore {
			t.Error("MCP config view lost the stored key source")
		}
		if strings.Contains(raw, storeSecret) || store.GetCount() != before {
			t.Error("config view leaked a secret or read the store again")
		}
	})

	t.Run("working-dir discovery never consults store", func(t *testing.T) {
		gotAuth.Store("")
		wd := t.TempDir()
		if err := os.WriteFile(filepath.Join(wd, "models.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", srv.URL, storeSecret); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GO_LLM_CONFIG", "")
		_ = os.Unsetenv("GO_LLM_CONFIG")
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(wd); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		ctx := context.Background()
		s, err := NewServer(ctx, WithRAGDisabled(), WithCredentialStore(store))
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer func() { _ = s.Close() }()

		if err := s.ensureModelRegistry(ctx); err != nil {
			t.Fatalf("ensureModelRegistry: %v", err)
		}
		if store.GetCount() != 0 {
			t.Fatalf("OriginWorkingDir consulted store %d times, want 0", store.GetCount())
		}
		if got := gotAuth.Load().(string); got != "" {
			t.Fatalf("OriginWorkingDir sent Authorization %q, want empty", got)
		}
	})
}
