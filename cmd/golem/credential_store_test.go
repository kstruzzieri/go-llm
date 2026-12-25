package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestCredentialStoreSecuritySurfaces(t *testing.T) {
	const (
		storeSecret   = "sk-golem-store-secret-11223344"
		literalSecret = "sk-golem-literal-secret-556677"
		envSecret     = "sk-golem-env-secret-88990011"
	)
	t.Setenv("GOLEM_690_ENV_KEY", envSecret)

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "models.json")
	raw := `{
  "providers": {
    "storeprov": {"base_url": "https://store.example.com", "api_format": "openai-compat"},
    "envprov":   {"base_url": "https://env.example.com", "api_format": "openai-compat", "api_key": "${GOLEM_690_ENV_KEY}"},
    "litprov":   {"base_url": "https://lit.example.com", "api_format": "openai-compat", "api_key": "` + literalSecret + `"},
    "keyless":   {"base_url": "https://open.example.com", "api_format": "openai-compat"}
  },
  "models": {"agent": {"name": "m", "provider": "storeprov", "type": "dense"}},
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store := config.NewMemoryCredentialStore()
	if err := config.StoreProviderCredential(store, "storeprov", "https://store.example.com", storeSecret); err != nil {
		t.Fatal(err)
	}
	eff, err := providerbootstrap.Materialize(cfg, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if errs := eff.ResolveCredentials(config.OriginUserConfig, store); len(errs) != 0 {
		t.Fatalf("ResolveCredentials: %v", errs)
	}
	effCfg := eff.Config()

	// 1. literalAPIKeyWarnings must warn ONLY on litprov, NOT on storeprov.
	warns := literalAPIKeyWarnings(effCfg)
	if len(warns) != 1 || !strings.Contains(warns[0], `"litprov"`) {
		t.Fatalf("literalAPIKeyWarnings = %v, want only litprov", warns)
	}
	for _, w := range warns {
		if strings.Contains(w, "storeprov") || strings.Contains(w, storeSecret) {
			t.Fatalf("unexpected warning or secret leak: %q", w)
		}
	}

	// 2. keySourceLines labels storeprov distinctly and never leaks secrets.
	ks := keySourceLines(effCfg)
	if got := ks["storeprov"]; got != "sends api_key from OS credential store" {
		t.Fatalf("keySourceLines[storeprov] = %q", got)
	}
	if got := ks["envprov"]; got != "sends api_key from $GOLEM_690_ENV_KEY" {
		t.Fatalf("keySourceLines[envprov] = %q", got)
	}
	if got := ks["litprov"]; got != "sends a literal api_key" {
		t.Fatalf("keySourceLines[litprov] = %q", got)
	}
	if _, ok := ks["keyless"]; ok {
		t.Fatalf("keyless provider got keySourceLine %q", ks["keyless"])
	}

	// 3. keyFix names the OS credential store on auth failure.
	rf := newRepairFacts(effCfg, config.Origin{Source: config.OriginUserConfig, Path: cfgPath}, true, repairRun{}, nil)
	src, lit := rf.keySource("storeprov")
	if src != "the OS credential store" || lit {
		t.Fatalf("rf.keySource(storeprov) = (%q, %v), want (%q, false)", src, lit, "the OS credential store")
	}

	// 4. remoteGrantIdentities binds credential_store cleanly and omits literal.
	ids := remoteGrantIdentities(effCfg)
	if id, ok := ids["storeprov"]; !ok || id.keyKind != "credential_store" || id.apiFormat != "openai-compat" {
		t.Fatalf("remoteGrantIdentities[storeprov] = (%+v, %v)", id, ok)
	}
	if _, ok := ids["litprov"]; ok {
		t.Fatal("literal provider unexpectedly included in remoteGrantIdentities")
	}
	if id, ok := ids["envprov"]; !ok || id.keyKind != "env_ref" {
		t.Fatalf("remoteGrantIdentities[envprov] = (%+v, %v)", id, ok)
	}
	if id, ok := ids["keyless"]; !ok || id.keyKind != "none" {
		t.Fatalf("remoteGrantIdentities[keyless] = (%+v, %v)", id, ok)
	}

	// 5. TOFU destination trust store round-trips credential_store, isolates
	// it from none/env_ref, renders cleanly, and persists zero secret bytes.
	dataBase := t.TempDir()
	trustStore, err := newDestinationTrustStoreAt(dataBase, "")
	if err != nil {
		t.Fatal(err)
	}
	dest, err := provider.NewDestination("storeprov", "https://store.example.com")
	if err != nil {
		t.Fatal(err)
	}
	origin := destinationTrustOrigin{Kind: "user-config"}
	rec, err := buildDestinationTrustRecord(dest, ids["storeprov"], origin, []string{"agent"}, time.Now())
	if err != nil {
		t.Fatalf("buildDestinationTrustRecord: %v", err)
	}
	if err := trustStore.Remember(context.Background(), rec); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	listed, err := trustStore.List(context.Background())
	if err != nil || len(listed) != 1 {
		t.Fatalf("List = (%d records, %v), want 1", len(listed), err)
	}
	if !listed[0].matches(dest, ids["storeprov"], origin, []string{"agent"}) {
		t.Fatal("saved credential_store TOFU record failed to match")
	}
	if listed[0].matches(dest, remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"}, origin, []string{"agent"}) {
		t.Fatal("credential_store TOFU record matched keyless identity")
	}
	if listed[0].matches(dest, remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "GOLEM_690_ENV_KEY"}, origin, []string{"agent"}) {
		t.Fatal("credential_store TOFU record matched env_ref identity")
	}
	var out bytes.Buffer
	writeSavedDestinations(&out, listed)
	if !strings.Contains(out.String(), "OS credential store") {
		t.Fatalf("writeSavedDestinations missing label: %s", out.String())
	}
	diskTrust, err := os.ReadFile(filepath.Join(dataBase, "golem", destTrustFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(diskTrust), storeSecret) {
		t.Fatal("destination-trust.json leaked credential secret")
	}
}

func TestCredentialLookupWarningsPolicy(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local":  {BaseURL: "http://127.0.0.1:8080", APIFormat: "openai-compat"},
			"remote": {BaseURL: "https://api.example.com", APIFormat: "openai-compat"},
		},
	}
	eff, err := providerbootstrap.Materialize(cfg, "", "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Unavailable store stays quiet for local loopback, warns for remote.
	unavail := []config.CredentialLookupError{
		{Provider: "local", Err: config.ErrCredentialStoreUnavailable},
		{Provider: "remote", Err: config.ErrCredentialStoreUnavailable},
	}
	lines := credentialLookupWarnings(eff, unavail)
	if len(lines) != 1 || !strings.Contains(lines[0], `"remote"`) || !strings.Contains(lines[0], "unavailable") ||
		!strings.Contains(lines[0], "GO_LLM_NO_CREDENTIAL_STORE=1") {
		t.Fatalf("unavailable warnings = %v, want only remote", lines)
	}

	// Access denied warns for both local and remote.
	denied := []config.CredentialLookupError{
		{Provider: "local", Err: config.ErrCredentialAccessDenied},
		{Provider: "remote", Err: config.ErrCredentialAccessDenied},
	}
	lines = credentialLookupWarnings(eff, denied)
	if len(lines) != 2 || !strings.Contains(lines[0], "access denied") {
		t.Fatalf("denied warnings = %v, want 2 lines", lines)
	}
}

func TestRunOneShotWithCredentialStoreEndToEnd(t *testing.T) {
	const (
		origSecret     = "sk-golem-e2e-orig-secret-0001"
		overrideSecret = "sk-golem-e2e-override-secret-0002"
	)

	var gotAuth atomic.Value
	gotAuth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "test-model"}}})
		case "/v1/chat/completions":
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"model\":\"test-model\",\"choices\":[{\"delta\":{\"content\":\"hello from store\"},\"finish_reason\":null}]}\n\n"))
				_, _ = w.Write([]byte("data: {\"model\":\"test-model\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "hello from store"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "models.json")
	cfgJSON := `{
  "providers": {
    "hosted": {"base_url": "` + srv.URL + `", "api_format": "openai-compat"}
  },
  "models": {
    "agent": {"name": "test-model", "provider": "hosted", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}
  },
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("explicit config resolves from store without literal warning", func(t *testing.T) {
		gotAuth.Store("")
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", srv.URL, origSecret); err != nil {
			t.Fatal(err)
		}

		stdout, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		stderr, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := os.CreateTemp(t.TempDir(), "stdin")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stdout.Close(); _ = stderr.Close(); _ = stdin.Close() }()

		err = run(
			[]string{"-root", ws, "-config", cfgPath, "-no-cap-probe", "-no-rag", "-p", "say hi"},
			stdin, stdout, stderr,
			runHooks{credentialStore: store},
		)
		if err != nil {
			errBytes, _ := os.ReadFile(stderr.Name())
			t.Fatalf("run failed: %v\nstderr:\n%s", err, string(errBytes))
		}
		if got := gotAuth.Load().(string); got != "Bearer "+origSecret {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer "+origSecret)
		}
		if store.GetCount() != 1 {
			t.Fatalf("store.GetCount() = %d, want 1 (no duplicate keychain lookups)", store.GetCount())
		}
		errBytes, _ := os.ReadFile(stderr.Name())
		errText := string(errBytes)
		if strings.Contains(errText, "plain-text api_key") {
			t.Fatalf("stderr falsely warned about literal api_key:\n%s", errText)
		}
		if strings.Contains(errText, origSecret) {
			t.Fatalf("stderr leaked stored secret:\n%s", errText)
		}
	})

	t.Run("working-dir models.json never consults store", func(t *testing.T) {
		gotAuth.Store("")
		wd := t.TempDir()
		if err := os.WriteFile(filepath.Join(wd, "models.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", srv.URL, origSecret); err != nil {
			t.Fatal(err)
		}
		// Ensure GO_LLM_CONFIG is unset so working-dir discovery wins.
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

		stdout, _ := os.CreateTemp(t.TempDir(), "stdout")
		stderr, _ := os.CreateTemp(t.TempDir(), "stderr")
		stdin, _ := os.CreateTemp(t.TempDir(), "stdin")
		defer func() { _ = stdout.Close(); _ = stderr.Close(); _ = stdin.Close() }()

		err = run(
			[]string{"-root", ws, "-no-cap-probe", "-no-rag", "-p", "say hi"},
			stdin, stdout, stderr,
			runHooks{credentialStore: store},
		)
		if err != nil {
			errBytes, _ := os.ReadFile(stderr.Name())
			t.Fatalf("run failed: %v\nstderr:\n%s", err, string(errBytes))
		}
		if store.GetCount() != 0 {
			t.Fatalf("OriginWorkingDir consulted store %d times, want 0", store.GetCount())
		}
		if got := gotAuth.Load().(string); got != "" {
			t.Fatalf("OriginWorkingDir sent Authorization %q, want empty", got)
		}
	})

	t.Run("base-url override resolves against overridden canonical endpoint", func(t *testing.T) {
		gotAuth.Store("")
		origPath := filepath.Join(t.TempDir(), "models.json")
		origJSON := `{
  "providers": {
    "hosted": {"base_url": "https://original.example.com", "api_format": "openai-compat"}
  },
  "models": {
    "agent": {"name": "test-model", "provider": "hosted", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}
  },
  "defaults": {"agent": "agent"}
}`
		if err := os.WriteFile(origPath, []byte(origJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		store := config.NewMemoryCredentialStore()
		if err := config.StoreProviderCredential(store, "hosted", "https://original.example.com", origSecret); err != nil {
			t.Fatal(err)
		}
		if err := config.StoreProviderCredential(store, "hosted", srv.URL, overrideSecret); err != nil {
			t.Fatal(err)
		}

		stdout, _ := os.CreateTemp(t.TempDir(), "stdout")
		stderr, _ := os.CreateTemp(t.TempDir(), "stderr")
		stdin, _ := os.CreateTemp(t.TempDir(), "stdin")
		defer func() { _ = stdout.Close(); _ = stderr.Close(); _ = stdin.Close() }()

		err := run(
			[]string{"-root", ws, "-config", origPath, "-base-url", srv.URL, "-no-cap-probe", "-no-rag", "-p", "say hi"},
			stdin, stdout, stderr,
			runHooks{credentialStore: store},
		)
		if err != nil {
			errBytes, _ := os.ReadFile(stderr.Name())
			t.Fatalf("run failed: %v\nstderr:\n%s", err, string(errBytes))
		}
		if got := gotAuth.Load().(string); got != "Bearer "+overrideSecret {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer "+overrideSecret)
		}
		if store.GetCount() != 1 {
			t.Fatalf("store.GetCount() = %d, want 1 (no duplicate keychain lookups)", store.GetCount())
		}
	})
}

func TestBootstrapIssuesAndProblemsCredentialOp(t *testing.T) {
	resolve := func(p string) (preflightEndpoint, bool) {
		switch p {
		case "local":
			return preflightEndpoint{BaseURL: "http://127.0.0.1:8080"}, true
		case "remote":
			return preflightEndpoint{BaseURL: "https://api.example.com"}, true
		default:
			return preflightEndpoint{}, false
		}
	}
	purposes := func(string) []string { return []string{"chat"} }

	warns := []error{
		&providerbootstrap.ProviderWarning{Provider: "local", Op: "credential", Err: config.ErrCredentialStoreUnavailable},
		&providerbootstrap.ProviderWarning{Provider: "remote", Op: "credential", Err: config.ErrCredentialStoreUnavailable},
		&providerbootstrap.ProviderWarning{Provider: "local", Op: "credential", Err: config.ErrCredentialAccessDenied},
	}
	issues := bootstrapIssues(warns, purposes, resolve)
	if len(issues) != 2 {
		t.Fatalf("bootstrapIssues len = %d, want 2 (local unavailable suppressed): %+v", len(issues), issues)
	}
	problems, _ := bootstrapProblems(issues, nil, repairFacts{})
	if len(problems) != 2 {
		t.Fatalf("bootstrapProblems len = %d, want 2", len(problems))
	}
	for _, p := range problems {
		hl := partsText(p.headline)
		fix := partsText(p.fix)
		if !strings.Contains(hl, "OS credential store") {
			t.Fatalf("headline = %q, want OS credential store wording", hl)
		}
		if strings.Contains(fix, "'s server") {
			t.Fatalf("credential warning misrouted to server fix: %q", fix)
		}
	}
}

func TestRunModelsWithStoreEndToEnd(t *testing.T) {
	const storeSecret = "sk-models-store-secret-77889900"

	var gotAuth atomic.Value
	gotAuth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "test-model"}}})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := `{
  "providers": {
    "hosted": {"base_url": "` + srv.URL + `", "api_format": "openai-compat"}
  },
  "models": {
    "agent": {"name": "test-model", "provider": "hosted", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}
  },
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	store := config.NewMemoryCredentialStore()
	if err := config.StoreProviderCredential(store, "hosted", srv.URL, storeSecret); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := runModelsWithStore(context.Background(), []string{"-root", ws, "-config", cfgPath, "-no-probe"}, &out, &errOut, store); err != nil {
		t.Fatalf("runModelsWithStore: %v\nstderr:\n%s", err, errOut.String())
	}
	if got := gotAuth.Load().(string); got != "Bearer "+storeSecret {
		t.Fatalf("Authorization = %q, want %q", got, "Bearer "+storeSecret)
	}
	if store.GetCount() != 1 {
		t.Fatalf("store.GetCount() = %d, want 1", store.GetCount())
	}
	if strings.Contains(errOut.String(), "plain-text api_key") || strings.Contains(errOut.String(), storeSecret) {
		t.Fatalf("unexpected stderr:\n%s", errOut.String())
	}

	other := newCredAuthServer(t, "test-model")
	for _, tc := range []struct {
		name, url string
		want      configview.KeySource
	}{
		{"configured", "", configview.KeySourceCredentialStore},
		{"override", other.URL, configview.KeySourceNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out.Reset()
			errOut.Reset()
			before := store.GetCount()
			args := []string{"-root", ws, "-config", cfgPath, "-json"}
			if tc.url != "" {
				args = append(args, "-base-url", tc.url)
			}
			if err := runModelsWithStore(t.Context(), args, &out, &errOut, store); err != nil {
				t.Fatal(err)
			}
			var snap configview.Snapshot
			if err := json.Unmarshal(out.Bytes(), &snap); err != nil || len(snap.Providers) != 1 {
				t.Fatalf("invalid provider snapshot: %v", err)
			}
			p := snap.Providers[0]
			if p.KeySource != tc.want || p.HasKey != (tc.want != configview.KeySourceNone) {
				t.Errorf("source = %q, has_key = %v", p.KeySource, p.HasKey)
			}
			if store.GetCount() != before+1 || strings.Contains(out.String()+errOut.String(), storeSecret) {
				t.Fatal("expected one lookup and no key in output")
			}
			if tc.url != "" {
				requireOnlyAuth(t, "override", other, "/v1/models", "")
			}
		})
	}
}
