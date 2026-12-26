package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCredentialAccountVectors pins all 8 Firn v1 test vectors from
// go-llm#690 (#issuecomment-7360222430 / firn-ide internal/ai/credaccount_test.go)
// verbatim so Firn and Golem interoperate with zero migration.
func TestCredentialAccountVectors(t *testing.T) {
	if CredentialServiceV1 != "io.github.kstruzzieri.go-llm.provider-api-key.v1" {
		t.Fatalf("CredentialServiceV1 = %q", CredentialServiceV1)
	}
	vectors := []struct {
		provider string
		rawURL   string
		want     string
	}{
		{
			provider: "Team:West",
			rawURL:   "https://API.Example.COM:443/v1/",
			want:     "team-west-9aa8162a6bec783fad081717996b1eac4ce28b6b40f8d20e3c193d460a5930d5",
		},
		{
			provider: "openai",
			rawURL:   "https://api.openai.com/",
			want:     "openai-92c76abe3c5ac941f59821e716064e996cb926047ee1582956b61a99d361527e",
		},
		{
			provider: "OpenAI",
			rawURL:   "https://api.openai.com/",
			want:     "openai-7ffb5cd6105796bbe18d76488342006e0eef439818a313f44edf3634b78b2836",
		},
		{
			provider: "local-ollama",
			rawURL:   "http://127.0.0.1:11434/",
			want:     "local-ollama-71d270aa35c1479306e46e3835bd91ec9829457c8fd449a33af4d9394e5efcde",
		},
		{
			provider: "ipv6-edge",
			rawURL:   "https://[2001:0db8::1]:443/v1/",
			want:     "ipv6-edge-31ba3f647cdfe765f9b5916b81b924cbf438cd2f692635c2af29e02fef183e9f",
		},
		{
			provider: ":::",
			rawURL:   "https://api.example.com/v1",
			want:     "provider-e04bf264cb547451581b3cbe7babc3c4ee0afca0ffd0fd3e0ae7835f0d25eba7",
		},
		{
			provider: "Azure-OpenAI-Production-EastUS-2",
			rawURL:   "https://eastus.example.com/openai/",
			want:     "azure-openai-production-b0d3cdfb8dd0b27868cd6f9086fd54fe4a21692fbbf4fd6d572e35b5f0885f2c",
		},
		{
			provider: "Z\u00fcrich-LLM",
			rawURL:   "https://llm.example.ch/v1",
			want:     "z-rich-llm-275c9c32a31d51129cac1673a5aec0fe7263042dd7fd2003ea5d1e0a5c953495",
		},
	}

	for _, tc := range vectors {
		t.Run(tc.provider, func(t *testing.T) {
			got, err := CredentialAccount(tc.provider, tc.rawURL)
			if err != nil {
				t.Fatalf("CredentialAccount(%q, %q): %v", tc.provider, tc.rawURL, err)
			}
			if got != tc.want {
				t.Fatalf("CredentialAccount(%q, %q)\n got: %s\nwant: %s", tc.provider, tc.rawURL, got, tc.want)
			}
			if len(got) < 66 || len(got) > 89 {
				t.Fatalf("account length = %d, want [66, 89]", len(got))
			}
			for i := 0; i < len(got); i++ {
				c := got[i]
				if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
					t.Fatalf("account %q contains disallowed byte %q at %d", got, c, i)
				}
			}
		})
	}
}

func TestCredentialAccountRejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		url      string
	}{
		{"empty provider", "", "https://api.example.com"},
		{"slash in provider", "a/b", "https://api.example.com"},
		{"empty url", "openai", ""},
		{"userinfo in url", "openai", "https://user:supersecret@api.example.com"},
		{"query in url", "openai", "https://api.example.com?key=supersecret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CredentialAccount(tc.provider, tc.url)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}

func TestResolveCredentialStoreLookupRules(t *testing.T) {
	const (
		storedSecret  = "sk-store-canary-9876543210"
		literalSecret = "sk-literal-canary-12345678"
		envSecret     = "sk-env-canary-abcdefgh1234"
	)

	makeStore := func(t *testing.T, providerName, baseURL, secret string) *MemoryCredentialStore {
		t.Helper()
		store := NewMemoryCredentialStore()
		acct, err := CredentialAccount(providerName, baseURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Set(CredentialServiceV1, acct, secret); err != nil {
			t.Fatal(err)
		}
		return store
	}

	t.Run("hit populates APIKey, SecretMatcher, APIKeyFromStore and keeps APIKeyHasLiteral false", func(t *testing.T) {
		store := makeStore(t, "openai", "https://api.openai.com", storedSecret)
		cfg := &Config{
			Providers: map[string]ProviderConfig{
				"openai": {BaseURL: "https://API.OpenAI.com:443/", APIFormat: "openai-compat"},
			},
		}
		errs := cfg.ResolveCredentialStore(OriginUserConfig, store)
		if len(errs) != 0 {
			t.Fatalf("unexpected lookup errors: %v", errs)
		}
		if got := cfg.Providers["openai"].APIKey; got != storedSecret {
			t.Fatalf("APIKey = %q, want %q", got, storedSecret)
		}
		if !cfg.APIKeyFromStore("openai") {
			t.Fatal("APIKeyFromStore = false, want true")
		}
		if cfg.APIKeyHasLiteral("openai") {
			t.Fatal("APIKeyHasLiteral = true, want false")
		}
		if names := cfg.APIKeyRefNames("openai"); names != nil {
			t.Fatalf("APIKeyRefNames = %v, want nil", names)
		}
		matcher := cfg.SecretMatcher()
		if !matcher("leaked " + storedSecret + " here") {
			t.Fatal("SecretMatcher missed store-resolved secret")
		}
		cloned := cfg.clone()
		if !cloned.APIKeyFromStore("openai") || cloned.APIKeyHasLiteral("openai") {
			t.Fatal("provenance did not survive clone")
		}
		// Post-resolution mutation must invalidate APIKeyFromStore and fail closed on APIKeyHasLiteral.
		mut := cfg.clone()
		p := mut.Providers["openai"]
		p.APIKey = "sk-mutated-9999"
		mut.Providers["openai"] = p
		if mut.APIKeyFromStore("openai") {
			t.Fatal("mutated key still reports APIKeyFromStore")
		}
		if !mut.APIKeyHasLiteral("openai") {
			t.Fatal("mutated key did not fail closed as literal")
		}
	})

	t.Run("OriginWorkingDir never consults store", func(t *testing.T) {
		store := makeStore(t, "openai", "https://api.openai.com", storedSecret)
		cfg := &Config{
			Providers: map[string]ProviderConfig{
				"openai": {BaseURL: "https://api.openai.com", APIFormat: "openai-compat"},
			},
		}
		errs := cfg.ResolveCredentialStore(OriginWorkingDir, store)
		if len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		if store.GetCount() != 0 {
			t.Fatalf("OriginWorkingDir consulted store %d times, want 0", store.GetCount())
		}
		if cfg.Providers["openai"].APIKey != "" {
			t.Fatal("OriginWorkingDir populated APIKey from store")
		}
	})

	t.Run("non-empty authored api_key wins without consulting store", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			apiKey string
		}{
			{"literal", literalSecret},
			{"whitespace-only exact check", " "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := makeStore(t, "openai", "https://api.openai.com", storedSecret)
				cfg := &Config{
					Providers: map[string]ProviderConfig{
						"openai": {BaseURL: "https://api.openai.com", APIFormat: "openai-compat", APIKey: tc.apiKey},
					},
				}
				errs := cfg.ResolveCredentialStore(OriginUserConfig, store)
				if len(errs) != 0 {
					t.Fatalf("unexpected errors: %v", errs)
				}
				if store.GetCount() != 0 {
					t.Fatalf("non-empty api_key consulted store %d times, want 0", store.GetCount())
				}
				if cfg.Providers["openai"].APIKey != tc.apiKey {
					t.Fatalf("APIKey = %q, want %q", cfg.Providers["openai"].APIKey, tc.apiKey)
				}
				if cfg.APIKeyFromStore("openai") {
					t.Fatal("non-empty authored key reported APIKeyFromStore")
				}
			})
		}

		// Expanded ${ENV} reference also wins without consulting store.
		t.Setenv("TEST_CRED_ENV_WIN", envSecret)
		path := filepath.Join(t.TempDir(), "models.json")
		raw := `{"providers":{"openai":{"base_url":"https://api.openai.com","api_format":"openai-compat","api_key":"${TEST_CRED_ENV_WIN}"}},"models":{"a":{"name":"m","provider":"openai","type":"dense"}}}`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		store := makeStore(t, "openai", "https://api.openai.com", storedSecret)
		if errs := cfg.ResolveCredentialStore(OriginExplicit, store); len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		if store.GetCount() != 0 {
			t.Fatalf("env-ref api_key consulted store %d times, want 0", store.GetCount())
		}
		if cfg.Providers["openai"].APIKey != envSecret {
			t.Fatalf("APIKey = %q, want env secret", cfg.Providers["openai"].APIKey)
		}
		if cfg.APIKeyFromStore("openai") {
			t.Fatal("env-ref key reported APIKeyFromStore")
		}
	})

	t.Run("miss and empty stored secret leave provider keyless without error", func(t *testing.T) {
		store := makeStore(t, "emptyprov", "https://empty.example.com", "")
		cfg := &Config{
			Providers: map[string]ProviderConfig{
				"missing":   {BaseURL: "https://missing.example.com", APIFormat: "openai-compat"},
				"emptyprov": {BaseURL: "https://empty.example.com", APIFormat: "openai-compat"},
			},
		}
		errs := cfg.ResolveCredentialStore(OriginUserConfig, store)
		if len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		for _, name := range []string{"missing", "emptyprov"} {
			if cfg.Providers[name].APIKey != "" {
				t.Fatalf("%s unexpectedly got APIKey", name)
			}
			if cfg.APIKeyFromStore(name) {
				t.Fatalf("%s reported APIKeyFromStore", name)
			}
		}
	})

	t.Run("endpoint binding prevents key read for different endpoint or name case", func(t *testing.T) {
		store := makeStore(t, "openai", "https://api.openai.com", storedSecret)
		cfg := &Config{
			Providers: map[string]ProviderConfig{
				"openai": {BaseURL: "https://evil.example.com", APIFormat: "openai-compat"},
				"OpenAI": {BaseURL: "https://api.openai.com", APIFormat: "openai-compat"},
			},
		}
		if errs := cfg.ResolveCredentialStore(OriginUserConfig, store); len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		if cfg.Providers["openai"].APIKey != "" || cfg.Providers["OpenAI"].APIKey != "" {
			t.Fatal("endpoint/case mismatch leaked stored secret")
		}
	})

	t.Run("unavailable and access denied return typed secret-free diagnostics", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			inject   error
			wantErr  error
			wantCode ErrorCode
		}{
			{"unavailable", ErrCredentialStoreUnavailable, ErrCredentialStoreUnavailable, CodeCredentialStoreUnavailable},
			{"access denied", ErrCredentialAccessDenied, ErrCredentialAccessDenied, CodeCredentialAccessDenied},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := NewMemoryCredentialStore()
				store.GetErr = tc.inject
				cfg := &Config{
					Providers: map[string]ProviderConfig{
						"hosted": {BaseURL: "https://api.example.com", APIFormat: "openai-compat"},
					},
				}
				errs := cfg.ResolveCredentialStore(OriginUserConfig, store)
				if len(errs) != 1 {
					t.Fatalf("got %d errors, want 1", len(errs))
				}
				if errs[0].Provider != "hosted" {
					t.Fatalf("Provider = %q, want hosted", errs[0].Provider)
				}
				if !errors.Is(errs[0], tc.wantErr) {
					t.Fatalf("errors.Is(%v, %v) = false", errs[0], tc.wantErr)
				}
				assertDiag(t, errs[0], tc.wantCode, SubjectProvider, "hosted")
				if strings.Contains(errs[0].Error(), storedSecret) {
					t.Fatal("error leaked secret")
				}
				if cfg.Providers["hosted"].APIKey != "" {
					t.Fatal("failed lookup populated APIKey")
				}
			})
		}
	})

	t.Run("shallow copy keeps provider keys and provenance private", func(t *testing.T) {
		t.Setenv("TEST_COW_KEY", envSecret)
		path := filepath.Join(t.TempDir(), "models.json")
		raw := `{
  "providers": {
    "envp": {"base_url": "https://env.example.com", "api_format": "openai-compat", "api_key": "${TEST_COW_KEY}"},
    "storep": {"base_url": "https://store.example.com", "api_format": "openai-compat"}
  },
  "models": {"a": {"name": "m", "provider": "envp", "type": "dense"}}
}`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		orig, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		cp := *orig

		store := makeStore(t, "storep", "https://store.example.com", storedSecret)
		if errs := cp.ResolveCredentialStore(OriginExplicit, store); len(errs) != 0 {
			t.Fatalf("unexpected errors: %v", errs)
		}
		if cp.Providers["storep"].APIKey != storedSecret || !cp.APIKeyFromStore("storep") || cp.APIKeyHasLiteral("storep") {
			t.Fatal("copy did not resolve the provider with store provenance")
		}
		if orig.Providers["storep"].APIKey != "" || orig.APIKeyFromStore("storep") || orig.APIKeyHasLiteral("storep") || orig.SecretMatcher()(storedSecret) {
			t.Fatal("resolving the shallow copy changed the original keyless provider")
		}
		if len(orig.resolved) != 1 {
			t.Fatalf("original resolved map len = %d, want 1", len(orig.resolved))
		}
	})
}

func TestDocumentStoreProviderCredentialWritesZeroSecretBytesToModelsJSON(t *testing.T) {
	const (
		oldLiteral = "sk-old-literal-secret-1111"
		newSecret  = "sk-os-store-secret-99998888"
	)
	dir := t.TempDir()
	path := filepath.Join(dir, "models.json")
	raw := `{
  "providers": {
    "hosted": {"base_url": "https://API.Example.com:443/v1/", "api_format": "openai-compat", "api_key": "` + oldLiteral + `"}
  },
  "models": {"agent": {"name": "m", "provider": "hosted", "type": "dense"}},
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMemoryCredentialStore()

	if err := doc.StoreProviderCredential("hosted", newSecret, store); err != nil {
		t.Fatalf("StoreProviderCredential: %v", err)
	}
	if err := doc.SaveReplace(path, doc.Revision()); err != nil {
		t.Fatalf("SaveReplace: %v", err)
	}

	diskBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	disk := string(diskBytes)
	if strings.Contains(disk, newSecret) || strings.Contains(disk, oldLiteral) {
		t.Fatalf("models.json on disk contains secret bytes: %s", disk)
	}

	gotSecret, err := LookupProviderCredential(store, "hosted", "https://api.example.com/v1")
	if err != nil {
		t.Fatalf("LookupProviderCredential: %v", err)
	}
	if gotSecret != newSecret {
		t.Fatalf("stored secret = %q, want %q", gotSecret, newSecret)
	}

	// Reload and resolve through store.
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Providers["hosted"].APIKey != "" {
		t.Fatal("reloaded models.json still had inline api_key")
	}
	if errs := reloaded.ResolveCredentialStore(OriginExplicit, store); len(errs) != 0 {
		t.Fatalf("ResolveCredentialStore: %v", errs)
	}
	if reloaded.Providers["hosted"].APIKey != newSecret || !reloaded.APIKeyFromStore("hosted") {
		t.Fatal("reloaded config did not resolve secret from store")
	}

	// Empty secret refused without touching store or document.
	if err := doc.StoreProviderCredential("hosted", "", store); err == nil {
		t.Fatal("empty secret accepted")
	} else {
		assertDiag(t, err, CodeInvalidArgument, SubjectProvider, "hosted")
	}

	// Store failure leaves document unchanged and leaks no secret.
	if err := doc.SetProviderAPIKey("hosted", oldLiteral); err != nil {
		t.Fatal(err)
	}
	store.SetErr = ErrCredentialAccessDenied
	err = doc.StoreProviderCredential("hosted", "sk-secret-must-not-leak-7777", store)
	assertDiag(t, err, CodeCredentialAccessDenied, SubjectProvider, "hosted")
	if strings.Contains(err.Error(), "sk-secret-must-not-leak-7777") {
		t.Fatalf("error leaked secret: %v", err)
	}
	if doc.Config().Providers["hosted"].APIKey != oldLiteral {
		t.Fatal("failed store write mutated document")
	}

	// OriginWorkingDir document must refuse StoreProviderCredential without touching store.
	wdDoc, err := NewDocumentFromBytes([]byte(raw), Origin{Source: OriginWorkingDir, Path: "models.json"})
	if err != nil {
		t.Fatal(err)
	}
	wdStore := NewMemoryCredentialStore()
	err = wdDoc.StoreProviderCredential("hosted", newSecret, wdStore)
	assertDiag(t, err, CodeKeyReferenceRefused, SubjectProvider, "hosted")
	if strings.Contains(err.Error(), newSecret) {
		t.Fatalf("working-dir refusal leaked secret: %v", err)
	}
	if _, lerr := LookupProviderCredential(wdStore, "hosted", "https://api.example.com/v1"); !errors.Is(lerr, ErrCredentialNotFound) {
		t.Fatalf("working-dir refusal unexpectedly wrote to store: %v", lerr)
	}
}

func TestStoreLookupDeleteHelpers(t *testing.T) {
	store := NewMemoryCredentialStore()
	const secret = "sk-helper-secret-55556666"

	if err := StoreProviderCredential(store, "openai", "https://api.openai.com/", ""); err == nil {
		t.Fatal("expected empty secret refusal")
	} else {
		assertDiag(t, err, CodeInvalidArgument, SubjectProvider, "openai")
	}
	if err := StoreProviderCredential(nil, "openai", "https://api.openai.com/", secret); err == nil {
		t.Fatal("expected nil store error")
	} else {
		assertDiag(t, err, CodeCredentialStoreUnavailable, SubjectProvider, "openai")
	}
	if err := StoreProviderCredential(store, "openai", "https://api.openai.com/", secret); err != nil {
		t.Fatalf("StoreProviderCredential: %v", err)
	}
	got, err := LookupProviderCredential(store, "openai", "https://API.OPENAI.COM:443")
	if err != nil || got != secret {
		t.Fatalf("LookupProviderCredential = (%q, %v), want (%q, nil)", got, err, secret)
	}
	if err := DeleteProviderCredential(store, "openai", "https://api.openai.com"); err != nil {
		t.Fatalf("DeleteProviderCredential: %v", err)
	}
	_, err = LookupProviderCredential(store, "openai", "https://api.openai.com")
	if !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("post-delete lookup err = %v, want ErrCredentialNotFound", err)
	}
	assertDiag(t, err, CodeCredentialNotFound, SubjectProvider, "openai")
}
