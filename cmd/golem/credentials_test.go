package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/configproj"
)

const credentialFixture = `{
  "providers":{"hosted":{"base_url":"https://example.invalid","api_format":"openai-compat"}},
  "models":{"agent":{"provider":"hosted","name":"test","type":"dense"}},
  "defaults":{"agent":"agent"}
}`

func TestCredentialsCommand(t *testing.T) {
	pinNoDiscovery(t)
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(credentialFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	store := config.NewMemoryCredentialStore()
	key := rand.Text()
	invoke := func(input string, args ...string) (string, error) {
		t.Helper()
		in, out, diag := runTestFiles(t)
		if _, err := in.WriteString(input); err != nil {
			t.Fatal(err)
		}
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		err := run(append([]string{"credentials"}, args...), in, out, diag, runHooks{credentialStore: store})
		stdout := readRunTestFile(t, out)
		if strings.Contains(stdout+readRunTestFile(t, diag)+fmt.Sprint(err), key) {
			t.Fatal("key echoed")
		}
		return strings.TrimSpace(stdout), err
	}
	account, err := config.CredentialAccount("hosted", "https://example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	got, err := invoke("", "account", "-config", path, "hosted")
	if err != nil || got != account || store.GetCount() != 0 {
		t.Fatalf("account = %q, err = %v, lookups = %d", got, err, store.GetCount())
	}
	if _, err := invoke(key+"\r\n", "set", "-config", path, "hosted"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, input string
		args        []string
	}{
		{"empty", "\n", []string{"hosted"}},
		{"multiline", key + "\nsecond", []string{"hosted"}},
		{"invalid utf8", "\xff", []string{"hosted"}},
		{"too large", strings.Repeat("x", 65537), []string{"hosted"}},
		{"unknown provider", key, []string{"missing"}},
		{"argv", "", []string{"hosted", key}},
		{"flag", "", []string{"-key=" + key}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := invoke(tc.input, append([]string{"set", "-config", path}, tc.args...)...); err == nil {
				t.Error("expected refusal")
			}
		})
	}
	if got, err := store.Get(config.CredentialServiceV1, account); err != nil || got != key {
		t.Fatal("stored key mismatch")
	}
	if readFile(t, path) != credentialFixture {
		t.Fatal("config changed")
	}
	t.Chdir(filepath.Dir(path))
	if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke("replacement", "set", "hosted"); err == nil {
		t.Error("accepted auto-discovered working-directory config")
	}
	withRef := strings.Replace(credentialFixture, `"base_url":`, `"api_key":"${TEST_CREDENTIAL_REF}","base_url":`, 1)
	t.Setenv("TEST_CREDENTIAL_REF", key)
	if err := os.WriteFile(path, []byte(withRef), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke("replacement", "set", "-config", path, "hosted"); err == nil {
		t.Error("stored an ineffective key behind an environment reference")
	}
	if got, err := store.Get(config.CredentialServiceV1, account); err != nil || got != key {
		t.Fatal("a refused operation overwrote the key")
	}
}

func TestWorkbenchStoredKeyPresence(t *testing.T) {
	store := config.NewMemoryCredentialStore()
	key := rand.Text()
	if err := config.StoreProviderCredential(store, "hosted", "https://example.invalid", key); err != nil {
		t.Fatal(err)
	}
	doc := parseDocJSON(t, credentialFixture)
	dir := t.TempDir()
	deps := workbenchDeps{storeRoot: dir, commandsDir: dir, consultAbsent: true, storedKeys: storedKeyPresence(store)}
	p := newWorkbenchProvider(t.Context(), doc, deps)
	defer p.closeTicks()
	check := func(want string, count int) {
		t.Helper()
		snap := p.ConfigSnapshot(t.Context())
		raw, err := json.Marshal(snap)
		if err != nil || strings.Contains(string(raw), key) || p.state.Load().specs[0].APIKey != "" {
			t.Fatal("stored key reached the view or Ops probes")
		}
		if got := snap.Active.Profile.Providers[0].AuthKind; got != want || store.GetCount() != count {
			t.Fatalf("auth kind = %q, lookups = %d", got, store.GetCount())
		}
	}
	check(configproj.AuthKindCredentialStore, 1)
	p.applyReloadResult(doc, nil)
	check(configproj.AuthKindCredentialStore, 1)
	p.applyReloadResult(parseDocJSON(t, strings.Replace(credentialFixture, "example.invalid", "other.invalid", 1)), nil)
	check(configproj.AuthKindNone, 2)
}
