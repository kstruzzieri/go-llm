package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
)

// credAuthServer fronts a useServer and records the Authorization header of
// every request, so a test can tell which credential an endpoint was sent.
type credAuthServer struct {
	*httptest.Server
	mu   sync.Mutex
	auth map[string][]string // request path -> Authorization values
}

func newCredAuthServer(t *testing.T, models ...string) *credAuthServer {
	t.Helper()
	inner := newUseServer(t, models...).Config.Handler
	s := &credAuthServer{auth: map[string][]string{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.auth[r.URL.Path] = append(s.auth[r.URL.Path], r.Header.Get("Authorization"))
		s.mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// requireOnlyAuth fails unless path was requested at least once and every
// request the server received, on any path, carried exactly want.
func requireOnlyAuth(t *testing.T, label string, s *credAuthServer, path, want string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.auth[path]) == 0 {
		t.Fatalf("%s: no %s request arrived, so this check proves nothing", label, path)
	}
	for p, values := range s.auth {
		for _, got := range values {
			if got != want {
				t.Fatalf("%s: a %s request carried Authorization %q, want %q", label, p, got, want)
			}
		}
	}
}

// A /use switch must look the new profile's key up under the new profile's
// own endpoint: both profiles name their provider "local", so only the
// endpoint tells the two stored keys apart. The store reaches the switch
// through runHooks, as it does from main, never by a field set in the test.
func TestUseSwitchResolvesStoreCredentialPerProfileEndpoint(t *testing.T) {
	const (
		secretA = "sk-use-alpha-store-secret-0001"
		secretB = "sk-use-beta-store-secret-0002"
	)
	profileStore, root := newUseWorkspace(t)
	a, b := newCredAuthServer(t, "chat-a"), newCredAuthServer(t, "chat-b")
	writeUserProfileFile(t, profileStore, "alpha", useProfileJSON(t, a.URL, "chat-a", nil))
	writeUserProfileFile(t, profileStore, "beta", useProfileJSON(t, b.URL, "chat-b", nil))

	creds := config.NewMemoryCredentialStore()
	if err := config.StoreProviderCredential(creds, "local", a.URL, secretA); err != nil {
		t.Fatal(err)
	}
	if err := config.StoreProviderCredential(creds, "local", b.URL, secretB); err != nil {
		t.Fatal(err)
	}

	out, errOut, _ := runUseSessionHooked(t, root,
		[]string{"-profile", "trusted", "-use", "user/alpha", "-no-rag"},
		runHooks{credentialStore: creds},
		useStep{line: "first goal"},
		useStep{line: "/use user/beta", await: "chat-a got:"},
		useStep{line: "second goal", await: "profile: user/beta"},
		useStep{line: "/exit", await: "chat-b got:"},
	)
	requireOnlyAuth(t, "alpha", a, "/v1/chat/completions", "Bearer "+secretA)
	requireOnlyAuth(t, "beta", b, "/v1/chat/completions", "Bearer "+secretB)
	for _, secret := range []string{secretA, secretB} {
		if strings.Contains(out+errOut, secret) {
			t.Fatalf("session output leaked a stored secret:\n%s\n%s", out, errOut)
		}
	}
}

// /escalate builds its own bundle for the escalation profile. That bundle
// must get the key stored for the escalation endpoint, and the primary
// server, whose provider has the same name, must receive no key.
func TestEscalateResolvesStoreCredentialForEscalationProfile(t *testing.T) {
	const escSecret = "sk-escalate-cloud-store-secret-0003"
	profileStore, root := newUseWorkspace(t)
	primary, cloud := newCredAuthServer(t, "primary-m"), newCredAuthServer(t, "cloud-m")
	writeUserProfileFile(t, profileStore, "primary", useProfileJSON(t, primary.URL, "primary-m", func(doc map[string]any) {
		doc["golem"] = map[string]any{"escalation_profile": "user/cloud"}
	}))
	writeUserProfileFile(t, profileStore, "cloud", useProfileJSON(t, cloud.URL, "cloud-m", nil))

	creds := config.NewMemoryCredentialStore()
	if err := config.StoreProviderCredential(creds, "local", cloud.URL, escSecret); err != nil {
		t.Fatal(err)
	}

	out, errOut, _ := runUseSessionHooked(t, root,
		[]string{"-profile", "trusted", "-use", "user/primary", "-no-rag"},
		runHooks{credentialStore: creds},
		useStep{line: "first goal"},
		useStep{line: "/escalate summarize the work", await: "primary-m got:"},
		useStep{line: "/exit", await: "cloud-m got:"},
	)
	requireOnlyAuth(t, "escalation", cloud, "/v1/chat/completions", "Bearer "+escSecret)
	requireOnlyAuth(t, "primary", primary, "/v1/chat/completions", "")
	if strings.Contains(out+errOut, escSecret) {
		t.Fatalf("session output leaked the stored secret:\n%s\n%s", out, errOut)
	}
}

// The models, index and source subcommands receive the store from runCLI's
// dispatch. Driving them through run covers that dispatch line as well as the
// subcommand's own lookup.
func TestSubcommandsResolveStoreCredentialThroughRun(t *testing.T) {
	const secret = "sk-subcommand-store-secret-0004"
	tests := []struct {
		name string
		path string
		args func(cfgPath, root, doc string) []string
	}{
		{"models", "/v1/models", func(cfgPath, root, _ string) []string {
			return []string{"models", "-config", cfgPath, "-root", root, "-no-probe"}
		}},
		{"index", "/v1/embeddings", func(cfgPath, root, _ string) []string {
			return []string{"index", "-config", cfgPath, "-root", root}
		}},
		{"source add", "/v1/embeddings", func(cfgPath, root, doc string) []string {
			return []string{"source", "add", "-config", cfgPath, "-root", root, doc}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			srv := newCredAuthServer(t, "chat-m", "embed-model")
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "notes.md"), []byte("zebra stripes are unique\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			doc := filepath.Join(t.TempDir(), "source.md")
			if err := os.WriteFile(doc, []byte("managed source body\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfgPath := filepath.Join(t.TempDir(), "models.json")
			cfgJSON := fmt.Sprintf(`{
  "providers": {"hosted": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"}},
  "models": {
    "agent":     {"name": "chat-m", "provider": "hosted", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]},
    "embedding": {"name": "embed-model", "provider": "hosted", "type": "embedding", "context_window": 8192}
  },
  "defaults": {"agent": "agent", "embedding": "embedding"}
}`, srv.URL)
			if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			creds := config.NewMemoryCredentialStore()
			if err := config.StoreProviderCredential(creds, "hosted", srv.URL, secret); err != nil {
				t.Fatal(err)
			}

			files := make([]*os.File, 3) // stdin, stdout, stderr
			for i := range files {
				if files[i], err = os.CreateTemp(t.TempDir(), "stream"); err != nil {
					t.Fatal(err)
				}
				defer func(f *os.File) { _ = f.Close() }(files[i])
			}
			runErr := run(tc.args(cfgPath, root, doc), files[0], files[1], files[2], runHooks{credentialStore: creds})
			stdout, _ := os.ReadFile(files[1].Name())
			stderr, _ := os.ReadFile(files[2].Name())
			if runErr != nil {
				t.Fatalf("run: %v\nstdout:\n%s\nstderr:\n%s", runErr, stdout, stderr)
			}
			requireOnlyAuth(t, tc.name, srv, tc.path, "Bearer "+secret)
			if strings.Contains(string(stdout)+string(stderr), secret) {
				t.Fatalf("output leaked the stored secret:\n%s\n%s", stdout, stderr)
			}
		})
	}
}

// Discovery can move a provider to another loopback port after the first
// lookup. Then the raw config and the store go to bootstrap, so the key is
// looked up again under the discovered endpoint. Otherwise the resolved
// config goes alone, so the store is not read a second time.
func TestBootstrapCredentialInput(t *testing.T) {
	raw, eff := &config.Config{Defaults: map[string]string{"is": "raw"}}, &config.Config{Defaults: map[string]string{"is": "eff"}}
	store := config.NewMemoryCredentialStore()
	tests := []struct {
		name       string
		discovered bool
		wantCfg    *config.Config
		wantStore  bool
	}{
		{"a discovered endpoint is resolved again from the raw config", true, raw, true},
		{"unchanged endpoints reuse the resolved config", false, eff, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotCfg, gotStore := bootstrapCredentialInput(raw, eff, tc.discovered, store)
			if gotCfg != tc.wantCfg {
				t.Fatalf("config is %q, want %q", gotCfg.Defaults["is"], tc.wantCfg.Defaults["is"])
			}
			if (gotStore != nil) != tc.wantStore {
				t.Fatalf("store passed = %v, want %v", gotStore != nil, tc.wantStore)
			}
		})
	}
}

// main is the only caller that supplies the real OS store. Constructing it
// reads nothing from the host.
func TestProductionRunHooksSupplyACredentialStore(t *testing.T) {
	t.Setenv("GO_LLM_NO_CREDENTIAL_STORE", "")
	if productionRunHooks().credentialStore == nil {
		t.Fatal("productionRunHooks has no credential store, so golem would never read a stored api_key")
	}
	t.Setenv("GO_LLM_NO_CREDENTIAL_STORE", "1")
	if productionRunHooks().credentialStore != nil {
		t.Fatal("headless opt-out still supplies a store")
	}
}
