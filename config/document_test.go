package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const docTestConfig = `{
  "providers": {
    "local": {"base_url": "http://localhost:8080", "api_format": "openai-compat", "api_key": "${DOC_TEST_KEY}"}
  },
  "models": {
    "agent": {"name": "m1", "provider": "local", "type": "dense"}
  },
  "defaults": {"chat": "agent", "agent": "agent"}
}`

func loadTestDoc(t *testing.T, body string) *Document {
	t.Helper()
	t.Setenv("DOC_TEST_KEY", "sekret-value")
	d, err := LoadDocument(writeTempConfig(t, body))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestLoadDocumentOriginAndRevision(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	p := writeTempConfig(t, docTestConfig)
	d, err := LoadDocument(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Origin(); got.Source != OriginExplicit || got.Path != p {
		t.Fatalf("origin = %+v", got)
	}
	sum := sha256.Sum256([]byte(docTestConfig))
	if got, want := d.Revision(), hex.EncodeToString(sum[:]); got != want {
		t.Fatalf("revision = %q, want %q", got, want)
	}
}

// Effective is expanded; authored keeps the literal; Config() is a copy.
func TestLoadDocumentSecretsSplitAndCopy(t *testing.T) {
	d := loadTestDoc(t, docTestConfig)
	if got := d.Config().Providers["local"].APIKey; got != "sekret-value" {
		t.Fatalf("effective api_key = %q, want expanded", got)
	}
	if got := d.authored.Providers["local"].APIKey; got != "${DOC_TEST_KEY}" {
		t.Fatalf("authored api_key = %q, want literal", got)
	}
	c := d.Config()
	c.Defaults["chat"] = "hacked"
	if d.Config().Defaults["chat"] != "agent" {
		t.Fatal("Config() aliases document state")
	}
}

func TestLoadDocumentMissingFile(t *testing.T) {
	if _, err := LoadDocument(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("want error")
	}
}

// Invalid config (defaults naming a missing role) must fail exactly like Load.
func TestLoadDocumentValidatesEffective(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	bad := `{"providers":{},"models":{},"defaults":{"chat":"ghost"}}`
	if _, err := LoadDocument(writeTempConfig(t, bad)); err == nil {
		t.Fatal("want validation error")
	}
}

func TestDefaultDocumentEnvOverride(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	p := writeTempConfig(t, docTestConfig)
	t.Setenv("GO_LLM_CONFIG", p)
	d, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Origin(); got.Source != OriginEnvOverride || got.Path != p {
		t.Fatalf("origin = %+v", got)
	}
}

func TestDefaultDocumentEnvSetButEmpty(t *testing.T) {
	t.Setenv("GO_LLM_CONFIG", "")
	if _, err := DefaultDocument(); err == nil {
		t.Fatal("want hard error for set-but-empty GO_LLM_CONFIG (Default parity)")
	}
}

// Working-dir winner, and env-beats-working-dir precedence. The user-config
// winner, and a working-dir file beating a different user config, are in
// workingdir_refusal_test.go, which fakes those locations through HOME
// (isolateDiscovery).
func TestDefaultDocumentWorkingDirAndPrecedence(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(literalKey(docTestConfig)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	// Unset GO_LLM_CONFIG for the working-dir leg, restoring whatever the
	// invoking shell had (it is commonly exported on dev machines).
	if prev, ok := os.LookupEnv("GO_LLM_CONFIG"); ok {
		t.Cleanup(func() { _ = os.Setenv("GO_LLM_CONFIG", prev) })
	}
	if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
		t.Fatal(err)
	}
	d, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}
	if d.Origin().Source != OriginWorkingDir {
		t.Fatalf("origin = %+v, want working-dir", d.Origin())
	}
	// env override beats the working-dir file
	p2 := writeTempConfig(t, docTestConfig)
	t.Setenv("GO_LLM_CONFIG", p2)
	d2, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}
	if d2.Origin().Source != OriginEnvOverride || d2.Origin().Path != p2 {
		t.Fatalf("precedence: origin = %+v, want env-override %s", d2.Origin(), p2)
	}
}

// Public byte constructor must not alias caller memory.
func TestNewDocumentFromBytesCopiesInput(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	buf := []byte(docTestConfig)
	d, err := NewDocumentFromBytes(buf, Origin{Source: OriginProfile, Path: "embedded:test"})
	if err != nil {
		t.Fatal(err)
	}
	rev := d.Revision()
	for i := range buf {
		buf[i] = 'X'
	}
	if d.Revision() != rev {
		t.Fatal("revision derived from aliased memory")
	}
	d.mu.Lock()
	raw := string(d.rawBytes)
	d.mu.Unlock()
	if strings.Contains(raw, "XXXX") {
		t.Fatal("document aliases caller-mutated memory")
	}
}

// Parity with LoadDocument modulo origin.
func TestNewDocumentFromBytesParity(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	p := writeTempConfig(t, docTestConfig)
	viaFile, err := LoadDocument(p)
	if err != nil {
		t.Fatal(err)
	}
	viaBytes, err := NewDocumentFromBytes([]byte(docTestConfig), Origin{Source: OriginProfile})
	if err != nil {
		t.Fatal(err)
	}
	if viaFile.Revision() != viaBytes.Revision() {
		t.Fatal("revision differs by construction path")
	}
	if !reflect.DeepEqual(viaFile.authored, viaBytes.authored) {
		t.Fatal("authored differs by construction path")
	}
}

const docNestedConfig = `{
  "providers": {"local": {"base_url": "http://localhost:8080"}},
  "models": {
    "agent": {"name": "m1", "provider": "local", "type": "dense",
      "fallbacks": ["fast"],
      "options": {"temperature": 0.2},
      "think_tags": {"open": "<think>", "close": "</think>"}},
    "fast": {"name": "m2", "provider": "local", "type": "dense"}
  },
  "defaults": {"agent": "agent"}
}`

// Nested pointers/slices must not alias across clones.
func TestDocumentConfigDeepCloneNested(t *testing.T) {
	t.Setenv("DOC_TEST_KEY", "v")
	d, err := LoadDocument(writeTempConfig(t, docNestedConfig))
	if err != nil {
		t.Fatal(err)
	}
	c1 := d.Config()
	m := c1.Models["agent"]
	*m.Options.Temperature = 0.9
	m.Fallbacks[0] = "hacked"
	m.ThinkTags.Open = "hacked"
	c2 := d.Config()
	m2 := c2.Models["agent"]
	if *m2.Options.Temperature != 0.2 || m2.Fallbacks[0] != "fast" || m2.ThinkTags.Open != "<think>" {
		t.Fatalf("nested aliasing: %+v", m2)
	}
}

// Concurrent readers must be race-free (run under -race).
func TestDocumentConcurrentAccess(t *testing.T) {
	d := loadTestDoc(t, docTestConfig)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				_ = d.Config()
				_ = d.Revision()
				_ = d.Origin()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}

func TestParseDocumentInjectedEnv(t *testing.T) {
	t.Setenv("INJECTED_KEY", "")
	base := validBaseConfigMap()
	base["providers"].(map[string]any)["p"].(map[string]any)["api_key"] = "${INJECTED_KEY}"
	raw, _ := json.Marshal(base)

	// Ambient var is set-but-empty, which expansion treats as unset.
	snap := map[string]string{"INJECTED_KEY": "sekret"}
	lookup := func(k string) (string, bool) { v, ok := snap[k]; return v, ok }
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit}, DocumentOptions{LookupEnv: lookup})
	if err != nil {
		t.Fatalf("injected env must satisfy the ref: %v", err)
	}
	if got := d.Config().Providers["p"].APIKey; got != "sekret" {
		t.Fatal("injected value was not used") // never print credential material
	}

	// Same bytes without injection fail key_reference_unavailable.
	_, err = ParseDocument(raw, Origin{Source: OriginExplicit}, DocumentOptions{})
	assertDiag(t, err, CodeKeyReferenceUnavailable, SubjectProvider, "p")
}

func TestParseDocumentCopiesInput(t *testing.T) {
	base := validBaseConfigMap()
	raw, _ := json.Marshal(base)
	want := append([]byte(nil), raw...)
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit}, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range raw {
		raw[i] = 'X'
	}
	d.mu.Lock()
	got := append([]byte(nil), d.rawBytes...)
	d.mu.Unlock()
	if !bytes.Equal(got, want) {
		t.Fatal("caller slice mutation leaked into document")
	}
}

func TestInjectedEnvStableAcrossMutations(t *testing.T) {
	t.Setenv("SNAP_KEY", "ambient-before")
	base := validBaseConfigMap()
	base["providers"].(map[string]any)["p"].(map[string]any)["api_key"] = "${SNAP_KEY}"
	raw, _ := json.Marshal(base)
	snap := map[string]string{"SNAP_KEY": "v1"}
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit},
		DocumentOptions{LookupEnv: func(k string) (string, bool) { v, ok := snap[k]; return v, ok }})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SNAP_KEY", "") // unrelated ambient change cannot affect snapshot host
	if err := d.BindUseCase("chat", "agent"); err != nil {
		t.Fatalf("stable injected snapshot changed across mutation: %v", err)
	}
	if got := d.Config().Providers["p"].APIKey; got != "v1" {
		t.Fatal("snapshot value did not survive mutation")
	}
}

func TestNilLookupRechecksAmbientOnMutation(t *testing.T) {
	t.Setenv("AMBIENT_KEY", "present")
	base := validBaseConfigMap()
	base["providers"].(map[string]any)["p"].(map[string]any)["api_key"] = "${AMBIENT_KEY}"
	raw, _ := json.Marshal(base)
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit}, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AMBIENT_KEY", "")
	assertDiag(t, d.BindUseCase("chat", "agent"), CodeKeyReferenceUnavailable, SubjectProvider, "p")
}

// synLookup serves synthetic environment values to a Document.
func synLookup(env map[string]string) DocumentOptions {
	return DocumentOptions{LookupEnv: func(k string) (string, bool) { v, ok := env[k]; return v, ok }}
}

// An api_key expanded from the environment can hold bytes that are not
// UTF-8 (POSIX allows them). Document.Config must return them exactly, so
// a caller dials with the configured key and the SecretMatcher keeps the
// values each ${NAME} resolved to. Failures never print the key.
func TestDocumentConfigKeepsNonUTF8EnvKeyBytes(t *testing.T) {
	const partA, partB = "syn\xff\xfe-key-part-a", "syn-key-part-b\x80" // synthetic
	base := validBaseConfigMap()
	base["providers"].(map[string]any)["p"].(map[string]any)["api_key"] = "${SYN_A}.${SYN_B}"
	raw, _ := json.Marshal(base)
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit},
		synLookup(map[string]string{"SYN_A": partA, "SYN_B": partB}))
	if err != nil {
		t.Fatal(err)
	}
	cfg := d.Config()
	if cfg.Providers["p"].APIKey != partA+"."+partB {
		t.Fatal("Document.Config rewrote the api_key bytes")
	}
	wantMatch(t, "Document.Config components", cfg.SecretMatcher(), true, partA, partB)
	if got := cfg.APIKeyRefNames("p"); !slices.Equal(got, []string{"SYN_A", "SYN_B"}) {
		t.Fatalf("APIKeyRefNames = %v, want [SYN_A SYN_B] (record went stale)", got)
	}
}

// assertNoEcho fails unless err is a refusal whose message and diagnostic
// subject both omit marker, so a refused value cannot leak through either
// channel, whether quoted, escaped or repaired to U+FFFD.
func assertNoEcho(t *testing.T, err error, marker string) {
	t.Helper()
	if marker == "" {
		t.Fatal("assertNoEcho: an empty marker matches every error")
	}
	if err == nil {
		t.Fatal("assertNoEcho: want a refusal, got nil")
	}
	if strings.Contains(err.Error(), marker) {
		t.Fatalf("error echoes the refused value: %q", err)
	}
	if d, ok := DiagnosticOf(err); ok && strings.Contains(d.Subject, marker) {
		t.Fatalf("diagnostic subject echoes the refused value: %q", d.Subject)
	}
}

// p\uFFFD and chat\uFFFD decode to genuine U+FFFD names (valid UTF-8; ASCII
// escapes here keep tool-call serializers from stripping literal U+FFFD);
// "fast" gives BindUseCase a distinct target from chat\uFFFD's "agent" so
// route clobbering is observable; "gone" and "spare" plus a fork of "agent"
// let setup populate providerDrops, modelDrops and modelRawSeeds together.
const nonUTF8Fixture = `{
  "providers": {
    "p": {"base_url": "http://localhost:1234"},
    "p\uFFFD": {"base_url": "http://localhost:1", "api_format": "openai-compat",
      "api_key": "syn-old-test", "cache_affinity": "openai"},
    "gone": {"base_url": "http://localhost:3"}
  },
  "models": {
    "agent": {"name": "m", "type": "dense", "provider": "p", "future_role_field": true},
    "fast": {"name": "m2", "type": "dense", "provider": "p"},
    "spare": {"name": "m3", "type": "dense", "provider": "p"}
  },
  "defaults": {"agent": "agent", "chat\uFFFD": "agent"}
}`

// loadAllPendingNonUTF8Doc loads nonUTF8Fixture with unsaved bookkeeping in
// all three raw maps (a provider tombstone, a fork seed, a role tombstone),
// so a refusal that resets any of them fails the unchanged-state check.
func loadAllPendingNonUTF8Doc(t *testing.T) *Document {
	t.Helper()
	d := loadTestDoc(t, nonUTF8Fixture)
	if err := d.RemoveProvider("gone"); err != nil {
		t.Fatal(err)
	}
	facts := ModelFacts{Key: provider.ModelKey{Provider: "p", Model: "m4"}, Type: "dense"}
	if err := d.ForkRoleModel("agent", "agent-fork", facts,
		ForkRoleModelOpts{SetRoleModelOpts: SetRoleModelOpts{ConfirmUnknown: true}}); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("spare"); err != nil {
		t.Fatal(err)
	}
	if len(d.providerDrops) == 0 || len(d.modelDrops) == 0 || len(d.modelRawSeeds) == 0 {
		t.Fatalf("setup: want pending provider drops, model drops and seeds, got %d, %d and %d",
			len(d.providerDrops), len(d.modelDrops), len(d.modelRawSeeds))
	}
	return d
}

// A string that is not valid UTF-8 would be saved with U+FFFD in place of
// the bad bytes, so the provider and binding setters refuse it up front,
// without echoing it and with the document unchanged (#894).
func TestProviderSettersRefuseNonUTF8(t *testing.T) {
	spec := ProviderSpec{BaseURL: "http://localhost:2", APIFormat: "openai-compat"}
	const leakyURL = "http://u:SYNMARK@localhost:2/\xff"
	cases := []struct {
		name      string
		code      ErrorCode
		hasMarker bool
		run       func(*Document) error
	}{
		{"add provider name collides with p\uFFFD", CodeProviderNameInvalid, false,
			func(d *Document) error { return d.AddProvider("p\xff", spec) }},
		{"add provider name", CodeProviderNameInvalid, true,
			func(d *Document) error { return d.AddProvider("SYNMARK\xff", spec) }},
		{"add provider name with slash", CodeProviderNameInvalid, true,
			func(d *Document) error { return d.AddProvider("a/SYNMARK\xff", spec) }},
		{"add provider base_url", CodeInvalidArgument, true,
			func(d *Document) error { return d.AddProvider("q", ProviderSpec{BaseURL: leakyURL}) }},
		// The refused edits target p\uFFFD, which holds a key and a
		// cache_affinity, so a refusal that disturbs the target shows.
		{"update provider base_url", CodeInvalidArgument, true,
			func(d *Document) error { return d.UpdateProvider("p\uFFFD", ProviderSpec{BaseURL: leakyURL}) }},
		{"update missing provider base_url", CodeInvalidArgument, true,
			func(d *Document) error { return d.UpdateProvider("missing", ProviderSpec{BaseURL: leakyURL}) }},
		{"set api key literal", CodeInvalidArgument, true,
			func(d *Document) error { return d.SetProviderAPIKey("p\uFFFD", "syn-SYNMARK-\xff\xfe-key") }},
		{"set api key on missing provider", CodeInvalidArgument, true,
			func(d *Document) error { return d.SetProviderAPIKey("missing", "syn-SYNMARK-\xff") }},
		{"bind use case collides with chat\uFFFD", CodeInvalidArgument, false,
			func(d *Document) error { return d.BindUseCase("chat\xff", "fast") }},
		{"bind use case", CodeInvalidArgument, true,
			func(d *Document) error { return d.BindUseCase("SYNMARK\xff", "fast") }},
		{"bind use case, missing role", CodeInvalidArgument, true,
			func(d *Document) error { return d.BindUseCase("SYNMARK\xff", "missing") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := loadAllPendingNonUTF8Doc(t)
			before := snapshotDoc(t, d)
			err := c.run(d)
			assertDiag(t, err, c.code, SubjectNone, "")
			if !strings.Contains(err.Error(), "not valid UTF-8") {
				t.Fatalf("error = %q, want it to say the value is not valid UTF-8", err)
			}
			if c.hasMarker {
				assertNoEcho(t, err, "SYNMARK")
			}
			before.assertUnchanged(t, d)
		})
	}
}

// Before #894, AddProvider("p\xff") was saved as "p\uFFFD" and replaced the
// existing provider of that name, erasing its api_key and cache_affinity;
// BindUseCase("chat\xff") likewise rerouted "chat\uFFFD". Refused, the save
// keeps both, and the genuine U+FFFD names stay usable.
func TestAddProviderNonUTF8KeepsExistingProviderOnSave(t *testing.T) {
	path := writeTempConfig(t, nonUTF8Fixture)
	d, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	spec := ProviderSpec{BaseURL: "http://localhost:2", APIFormat: "openai-compat"}
	if err := d.AddProvider("p\xff", spec); err == nil {
		t.Error(`AddProvider("p\xff") accepted`)
	}
	if err := d.BindUseCase("chat\xff", "fast"); err == nil {
		t.Error(`BindUseCase("chat\xff") accepted`)
	}
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	re, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := re.Config()
	got, ok := cfg.Providers["p\uFFFD"]
	if !ok || got.APIKey != "syn-old-test" || got.CacheAffinity != "openai" || got.BaseURL != "http://localhost:1" {
		t.Fatalf("saved p\uFFFD lost fields: present=%v key kept=%v affinity=%q base_url=%q",
			ok, got.APIKey == "syn-old-test", got.CacheAffinity, got.BaseURL)
	}
	if cfg.Defaults["chat\uFFFD"] != "agent" {
		t.Fatalf("saved chat\uFFFD routes to %q, want agent", cfg.Defaults["chat\uFFFD"])
	}
	assertDiag(t, re.AddProvider("p\uFFFD", spec), CodeProviderExists, SubjectProvider, "p\uFFFD")
	if err := re.BindUseCase("chat\uFFFD", "fast"); err != nil {
		t.Fatalf("BindUseCase on a genuine U+FFFD name: %v", err)
	}
	if got := re.Config().Defaults["chat\uFFFD"]; got != "fast" {
		t.Fatalf("chat\uFFFD routes to %q after rebinding, want fast", got)
	}
	assertNoEcho(t, re.AddProvider("SYNMARK\xff", spec), "\uFFFD")
}

// The check applies to the api_key as passed: a ${NAME} reference followed
// by a stray byte is refused before the environment is read, while a plain
// reference whose environment value is not UTF-8 keeps its exact bytes.
func TestSetProviderAPIKeyChecksValueAsPassed(t *testing.T) {
	const envVal = "syn-env-\xff\xfe-value" // synthetic
	calls := 0
	lookup := func(name string) (string, bool) {
		calls++
		if name == "SYN" {
			return envVal, true
		}
		return "", false
	}
	raw, _ := json.Marshal(validBaseConfigMap())
	d, err := ParseDocument(raw, Origin{Source: OriginExplicit}, DocumentOptions{LookupEnv: lookup})
	if err != nil {
		t.Fatal(err)
	}

	calls = 0
	before := snapshotDoc(t, d)
	err = d.SetProviderAPIKey("p", "${SYN}\xff")
	assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")
	if !strings.Contains(err.Error(), "not valid UTF-8") {
		t.Fatalf("error = %q, want it to say the value is not valid UTF-8", err)
	}
	assertNoEcho(t, err, "SYN")
	if calls != 0 {
		t.Fatalf("LookupEnv called %d times; want the refusal before any lookup", calls)
	}
	before.assertUnchanged(t, d)

	if err := d.SetProviderAPIKey("p", "${SYN}"); err != nil {
		t.Fatal(err)
	}
	if calls == 0 {
		t.Fatal("the ${SYN} reference was not resolved through LookupEnv")
	}
	cfg := d.Config()
	if cfg.Providers["p"].APIKey != envVal {
		t.Fatal("expanded api_key bytes were rewritten")
	}
	wantMatch(t, "SecretMatcher", cfg.SecretMatcher(), true, envVal)
	if got := cfg.APIKeyRefNames("p"); !slices.Equal(got, []string{"SYN"}) {
		t.Fatalf("APIKeyRefNames = %v, want [SYN]", got)
	}
	if out := renderToString(t, d); !strings.Contains(out, `"${SYN}"`) || strings.Contains(out, "syn-env-") {
		t.Fatal("render must hold the ${SYN} template and never the expanded value")
	}
}

// cloneFixture populates every map, slice and pointer reachable from
// Config, with non-UTF-8 bytes in keys, cross-references and credentials.
// It is not a valid config; clone does not validate.
func cloneFixture() *Config {
	const prov, role, key = "syn\xffprov", "role\xfe", "syn-key-\xfe\xff-0001"
	return &Config{
		Providers: map[string]ProviderConfig{prov: {
			BaseURL: "http://u:p\xff@localhost:1", Timeout: Duration{5}, APIKey: key,
			APIFormat: "openai-compat", SlotDiscovery: true, CacheAffinity: "none",
		}},
		Models: map[string]ModelConfig{role: {
			Name: "m\xff", Provider: prov, Description: "d\x80", Type: "dense",
			Capabilities: []string{"chat"}, Fallbacks: []string{role},
			Options: &SamplingOptions{
				Temperature: provider.Ptr(0.2), TopP: provider.Ptr(0.9), TopK: provider.Ptr(40),
			},
			ThinkTags: &ThinkTagsConfig{Open: "<t\xff>", Close: "</t>"},
			Price: &ModelPrice{
				Input: 1, Output: 2, CachedInput: provider.Ptr(0.1), CacheWrite: provider.Ptr(0.2),
				problem: "kept",
			},
		}},
		Defaults: map[string]string{"agent": role},
		Golem: &GolemDefaults{
			Dispatch:          provider.Ptr(true),
			DispatchRole:      role,
			Delegate:          provider.Ptr(false),
			DelegateRole:      role,
			MaxSteps:          provider.Ptr(24),
			EscalationProfile: "user/cloud\xff",
			WarnTokens:        provider.Ptr(1000000),
			WarnCostUSD:       provider.Ptr(2.0),
			problem:           "kept",
		},
		resolved: map[string]resolvedKey{prov: {
			effective: key, components: []string{key}, names: []string{"SYN"},
		}},
	}
}

// referenceFields lists, as Type.Field, every map, slice, pointer,
// interface, chan or func field reachable from t.
func referenceFields(t reflect.Type) []string {
	var out []string
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map || t.Kind() == reflect.Array {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return
		}
		seen[t] = true
		for i := range t.NumField() {
			f := t.Field(i)
			switch f.Type.Kind() {
			case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Interface, reflect.Chan, reflect.Func:
				out = append(out, t.Name()+"."+f.Name)
			}
			walk(f.Type)
		}
	}
	walk(t)
	return out
}

// Config.clone must be byte-exact and share no reference with its source.
// A map, slice or pointer field added anywhere under Config fails here
// until cloneFixture populates it, and then until clone deep-copies it.
func TestConfigCloneIsByteExactAndSharesNothing(t *testing.T) {
	orig := cloneFixture()
	cp := orig.clone()
	if !reflect.DeepEqual(orig, cp) {
		t.Fatal("clone is not an exact copy (bytes or fields changed)")
	}
	covered := map[string]bool{}
	var walk func(path string, a, b reflect.Value)
	walk = func(path string, a, b reflect.Value) {
		switch a.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map:
			if a.IsNil() || (a.Kind() != reflect.Pointer && a.Len() == 0) {
				return
			}
			covered[path] = true
			if a.Pointer() == b.Pointer() {
				t.Errorf("%s: clone shares memory with the original", path)
			}
			switch a.Kind() {
			case reflect.Pointer:
				walk(path, a.Elem(), b.Elem())
			case reflect.Slice:
				for i := range a.Len() {
					walk(path, a.Index(i), b.Index(i))
				}
			case reflect.Map:
				for it := a.MapRange(); it.Next(); {
					walk(path, it.Value(), b.MapIndex(it.Key()))
				}
			}
		case reflect.Array:
			for i := range a.Len() {
				walk(path, a.Index(i), b.Index(i))
			}
		case reflect.Struct:
			for i := range a.NumField() {
				walk(a.Type().Name()+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i))
			}
		case reflect.Interface, reflect.Chan, reflect.Func:
			t.Errorf("%s: clone cannot deep-copy a %s", path, a.Kind())
		}
	}
	walk("Config", reflect.ValueOf(orig).Elem(), reflect.ValueOf(cp).Elem())
	for _, f := range referenceFields(reflect.TypeOf(Config{})) {
		if !covered[f] {
			t.Errorf("cloneFixture leaves %s nil or empty: populate it so this test checks clone copies it", f)
		}
	}
}
