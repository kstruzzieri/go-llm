package providerbootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestCredentialStorePostOverrideEndpointBinding(t *testing.T) {
	const (
		origSecret     = "sk-original-endpoint-secret-0001"
		overrideSecret = "sk-override-endpoint-secret-0002"
	)

	var gotAuth atomic.Value
	gotAuth.Store("")
	overrideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer overrideSrv.Close()

	baseCfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"hosted": {BaseURL: "https://original.example.com", APIFormat: "openai-compat"},
		},
		Models:   map[string]config.ModelConfig{"agent": {Name: "test-model", Provider: "hosted", Type: "dense"}},
		Defaults: map[string]string{"agent": "agent"},
	}

	t.Run("override resolves against overridden endpoint and never leaks original key", func(t *testing.T) {
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", "https://original.example.com", origSecret); err != nil {
			t.Fatal(err)
		}
		if err := config.StoreProviderCredential(store, "hosted", overrideSrv.URL, overrideSecret); err != nil {
			t.Fatal(err)
		}

		b, err := New(context.Background(), Options{
			Config:                          baseCfg,
			OpenAICompatURLOverrideProvider: "hosted",
			OpenAICompatURLOverride:         overrideSrv.URL,
			ConfigOrigin:                    config.OriginUserConfig,
			CredentialStore:                 store,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = b.Close() }()

		if got := b.Config.Providers["hosted"].APIKey; got != overrideSecret {
			t.Fatalf("effective APIKey = %q, want %q", got, overrideSecret)
		}
		if !b.Config.APIKeyFromStore("hosted") || b.Config.APIKeyHasLiteral("hosted") {
			t.Fatalf("unexpected provenance: fromStore=%v hasLiteral=%v",
				b.Config.APIKeyFromStore("hosted"), b.Config.APIKeyHasLiteral("hosted"))
		}
		if !b.SecretMatcher("body containing " + overrideSecret) {
			t.Fatal("Bundle.SecretMatcher missed override credential")
		}
		if b.SecretMatcher(origSecret) {
			t.Fatal("Bundle.SecretMatcher unexpectedly matched original endpoint's credential")
		}

		p, ok := b.Providers.Get("hosted")
		if !ok {
			t.Fatal("hosted provider not registered")
		}
		if _, err := p.Chat(context.Background(), provider.ChatRequest{
			Model:    "test-model",
			Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
		}); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if got := gotAuth.Load().(string); got != "Bearer "+overrideSecret {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer "+overrideSecret)
		}
		// Caller's config must remain untouched.
		if baseCfg.Providers["hosted"].APIKey != "" {
			t.Fatal("New mutated caller's Config")
		}
	})

	t.Run("override with no key for overridden URL does not leak original endpoint key", func(t *testing.T) {
		gotAuth.Store("")
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", "https://original.example.com", origSecret); err != nil {
			t.Fatal(err)
		}

		b, err := New(context.Background(), Options{
			Config:                          baseCfg,
			OpenAICompatURLOverrideProvider: "hosted",
			OpenAICompatURLOverride:         overrideSrv.URL,
			ConfigOrigin:                    config.OriginUserConfig,
			CredentialStore:                 store,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = b.Close() }()

		if b.Config.Providers["hosted"].APIKey != "" {
			t.Fatal("overridden endpoint unexpectedly inherited original endpoint key")
		}
		if got := gotAuth.Load().(string); got != "" {
			t.Fatalf("Authorization = %q, want empty", got)
		}
	})

	t.Run("re-materializing already-resolved config with URL override drops stale store key", func(t *testing.T) {
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", "https://original.example.com", origSecret); err != nil {
			t.Fatal(err)
		}
		eff1, err := Materialize(baseCfg, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if errs := eff1.ResolveCredentials(config.OriginUserConfig, store); len(errs) != 0 {
			t.Fatalf("ResolveCredentials: %v", errs)
		}
		if eff1.Config().Providers["hosted"].APIKey != origSecret {
			t.Fatal("expected initial resolution to find origSecret")
		}

		eff2, err := Materialize(eff1.Config(), "", "hosted", "https://other.example.com")
		if err != nil {
			t.Fatal(err)
		}
		if eff2.Config().Providers["hosted"].APIKey != "" {
			t.Fatal("re-materialized override retained stale store-resolved key from original URL")
		}
	})

	t.Run("ollama URL override resolves against overridden ollama endpoint", func(t *testing.T) {
		ollamaCfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"ollama": {BaseURL: "http://127.0.0.1:11434", APIFormat: "ollama"},
			},
		}
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "ollama", "http://127.0.0.1:11434", origSecret); err != nil {
			t.Fatal(err)
		}
		if err := config.StoreProviderCredential(store, "ollama", "http://127.0.0.1:22434", overrideSecret); err != nil {
			t.Fatal(err)
		}
		eff, err := Materialize(ollamaCfg, "http://127.0.0.1:22434", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if errs := eff.ResolveCredentials(config.OriginUserConfig, store); len(errs) != 0 {
			t.Fatalf("ResolveCredentials: %v", errs)
		}
		if got := eff.Config().Providers["ollama"].APIKey; got != overrideSecret {
			t.Fatalf("ollama APIKey = %q, want %q", got, overrideSecret)
		}
	})

	t.Run("OriginWorkingDir never consults store in New", func(t *testing.T) {
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", overrideSrv.URL, overrideSecret); err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"hosted": {BaseURL: overrideSrv.URL, APIFormat: "openai-compat"},
			},
			Models:   map[string]config.ModelConfig{"agent": {Name: "test-model", Provider: "hosted", Type: "dense"}},
			Defaults: map[string]string{"agent": "agent"},
		}
		b, err := New(context.Background(), Options{
			Config:          cfg,
			ConfigOrigin:    config.OriginWorkingDir,
			CredentialStore: store,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = b.Close() }()
		if store.GetCount() != 0 {
			t.Fatalf("OriginWorkingDir consulted store %d times, want 0", store.GetCount())
		}
		if b.Config.Providers["hosted"].APIKey != "" {
			t.Fatal("OriginWorkingDir populated APIKey")
		}
	})

	t.Run("store error surfaces as secret-free ProviderWarning", func(t *testing.T) {
		store := config.NewMemoryCredentialStore()
		store.GetErr = config.ErrCredentialAccessDenied
		b, err := New(context.Background(), Options{
			Config:                          baseCfg,
			OpenAICompatURLOverrideProvider: "hosted",
			OpenAICompatURLOverride:         overrideSrv.URL,
			ConfigOrigin:                    config.OriginUserConfig,
			CredentialStore:                 store,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = b.Close() }()
		var found bool
		for _, w := range b.Warnings {
			var pw *ProviderWarning
			if errors.As(w, &pw) && pw.Op == "credential" && pw.Provider == "hosted" {
				found = true
				if !errors.Is(pw, config.ErrCredentialAccessDenied) {
					t.Fatalf("warning err = %v, want ErrCredentialAccessDenied", pw)
				}
				if strings.Contains(pw.Error(), origSecret) || strings.Contains(pw.Error(), overrideSecret) {
					t.Fatalf("warning leaked secret: %v", pw)
				}
			}
		}
		if !found {
			t.Fatalf("expected credential ProviderWarning, got warnings=%v", b.Warnings)
		}
	})
}
