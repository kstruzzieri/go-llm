package configview

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
)

func testConfig() *config.Config {
	return &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {BaseURL: "http://user:pass@localhost:8080/v1?key=zzz", APIFormat: "openai-compat", APIKey: "expanded-secret"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "m1", Provider: "local", Type: "dense", Fallbacks: []string{"fast"}},
			"fast":  {Name: "m2", Provider: "local", Type: "dense"},
			// explicit caps: omissions are DEFINITIVE (no tool_call → known-absent)
			"declared": {Name: "m3", Provider: "local", Type: "dense", Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{"chat": "agent", "agent": "agent"},
	}
}

func testInput() BuildInput {
	return BuildInput{
		Doc: DocSnapshot{Config: testConfig(),
			Origin: config.Origin{Source: config.OriginExplicit, Path: "/tmp/x/models.json"}, Revision: "r1"},
		Inventory: Inventory{
			Models: []InventoryModel{
				{
					Key:  provider.ModelKey{Provider: "local", Model: "m2"},
					Caps: provider.CapChat | provider.CapStream, KnownMask: provider.CapChat | provider.CapStream,
					ProfileSource: "static",
				},
				{
					Key:           provider.ModelKey{Provider: "local", Model: "m3"},
					Caps:          provider.CapChat | provider.CapStream | provider.CapToolCall,
					KnownMask:     provider.CapChat | provider.CapStream | provider.CapToolCall,
					ProfileSource: "runtime",
				},
			},
			Providers: []InventoryProvider{{Name: "local", Reachable: true}},
		},
		Requirements: map[string]provider.Capability{"agent": provider.CapChat | provider.CapStream | provider.CapToolCall},
		Profile:      ProfileState{ActiveID: "user/x", BaselineID: "user/x", Revision: "r1"},
	}
}

func bindingFor(t *testing.T, s Snapshot, uc string) RoleBinding {
	t.Helper()
	for _, b := range s.Bindings {
		if b.UseCase == uc {
			return b
		}
	}
	t.Fatalf("no binding for %q", uc)
	return RoleBinding{}
}

// Resolution walks the chain against inventory: m1 absent, m2 present →
// resolves to the FALLBACK entry.
func TestBuildResolutionWalk(t *testing.T) {
	s := Build(testInput())
	b := bindingFor(t, s, "agent")
	if b.ResolutionState != "resolved" || b.Resolved != "local/m2" || !b.IsFallback {
		t.Fatalf("agent binding = %+v", b)
	}
}

// Zero inventory → resolution unknown, never a false chain[0] claim.
func TestBuildResolutionUnknownWithoutInventory(t *testing.T) {
	in := testInput()
	in.Inventory = Inventory{}
	s := Build(in)
	b := bindingFor(t, s, "agent")
	if b.ResolutionState != "unknown" || b.Resolved != "" || b.IsFallback {
		t.Fatalf("binding = %+v, want unknown/empty", b)
	}
	if want := []string{"local/m1", "local/m2"}; !reflect.DeepEqual(b.Chain, want) {
		t.Fatalf("chain = %v, want %v", b.Chain, want)
	}
}

// A chain whose inventoried entries are all known-unreachable → none-eligible.
func TestBuildResolutionNoneEligible(t *testing.T) {
	in := testInput()
	in.Inventory.Providers = []InventoryProvider{{Name: "local", Reachable: false}}
	s := Build(in)
	b := bindingFor(t, s, "agent")
	if b.ResolutionState != "none-eligible" || b.Resolved != "" {
		t.Fatalf("binding = %+v, want none-eligible", b)
	}
}

// Explicit config capabilities are authoritative over inventory: tool_call
// omitted → KNOWN-absent → ineligible. Type-derived stays present-only → unknown.
func TestBuildCapsAuthority(t *testing.T) {
	s := Build(testInput())
	b := bindingFor(t, s, "agent")
	got := map[string]Candidate{}
	for _, c := range b.Candidates {
		got[c.Selector] = c
	}
	if c := got["local/m3"]; c.Eligibility != EligibilityIneligible ||
		!reflect.DeepEqual(c.Reasons, []string{"missing_capability:tool_call"}) {
		t.Fatalf("explicit-caps candidate = %+v, want ineligible/known-absent", c)
	}
	if c := got["local/m1"]; c.Eligibility != EligibilityUnknown ||
		!reflect.DeepEqual(c.Reasons, []string{"capability_unknown:tool_call"}) {
		t.Fatalf("type-derived candidate = %+v, want unknown", c)
	}
	for _, m := range s.Models {
		if m.Selector == "local/m3" {
			if want := []string{"chat", "stream"}; !reflect.DeepEqual(m.Caps, want) {
				t.Fatalf("explicit-caps model summary = %v, want %v", m.Caps, want)
			}
			return
		}
	}
	t.Fatal("local/m3 model summary missing")
}

func TestBuildCapsAuthorityForSharedSelector(t *testing.T) {
	in := testInput()
	in.Doc.Config.Models["a-derived"] = config.ModelConfig{Name: "m3", Provider: "local", Type: "dense"}

	b := bindingFor(t, Build(in), "agent")
	for _, c := range b.Candidates {
		if c.Selector == "local/m3" {
			if c.Eligibility != EligibilityIneligible ||
				!reflect.DeepEqual(c.Reasons, []string{"missing_capability:tool_call"}) {
				t.Fatalf("shared explicit-caps candidate = %+v, want ineligible/known-absent", c)
			}
			return
		}
	}
	t.Fatal("local/m3 candidate missing")
}

// Exact sorted sequences — not just determinism.
func TestBuildExactOrdering(t *testing.T) {
	s := Build(testInput())
	var ucs []string
	for _, b := range s.Bindings {
		ucs = append(ucs, b.UseCase)
	}
	if want := []string{"agent", "chat"}; !reflect.DeepEqual(ucs, want) {
		t.Fatalf("binding order = %v, want %v", ucs, want)
	}
	b := bindingFor(t, s, "agent")
	var sels []string
	for _, c := range b.Candidates {
		sels = append(sels, c.Selector)
	}
	if want := []string{"local/m1", "local/m2", "local/m3"}; !reflect.DeepEqual(sels, want) {
		t.Fatalf("candidate order = %v, want %v", sels, want)
	}
	var models []string
	for _, m := range s.Models {
		models = append(models, m.Selector)
	}
	if want := []string{"local/m1", "local/m2", "local/m3"}; !reflect.DeepEqual(models, want) {
		t.Fatalf("model order = %v, want %v", models, want)
	}
}

// Two roles sharing a selector with different non-empty types → Type "" and
// a selector_type_conflict diagnostic.
func TestBuildSelectorTypeConflict(t *testing.T) {
	in := testInput()
	cfg := in.Doc.Config
	m := cfg.Models["fast"]
	m.Name = "m1"  // now agent and fast both point at local/m1...
	m.Type = "moe" // ...with disagreeing types
	cfg.Models["fast"] = m
	s := Build(in)
	found := false
	for _, d := range s.Diagnostics {
		if d.Code == "selector_type_conflict" && d.Subject == "local/m1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no selector_type_conflict diagnostic: %+v", s.Diagnostics)
	}
	for _, ms := range s.Models {
		if ms.Selector == "local/m1" && ms.Type != "" {
			t.Fatalf("conflicted selector kept type %q", ms.Type)
		}
	}
}

// Projection hygiene: never echo secrets, credentials, or paths.
// Failure messages deliberately do NOT include the serialized snapshot.
func TestBuildProjectionHygiene(t *testing.T) {
	s := Build(testInput())
	if got := s.Providers[0].Endpoint; got != "http://localhost:8080" {
		t.Fatalf("endpoint = %q", got)
	}
	if !s.Providers[0].HasKey {
		t.Fatal("HasKey should be true")
	}
	if s.Providers[0].KeySource != KeySourceLiteral || s.Providers[0].KeyRefNames != nil {
		t.Fatalf("provider key form = (%q, %v), want (%q, nil)", s.Providers[0].KeySource, s.Providers[0].KeyRefNames, KeySourceLiteral)
	}
	if s.Origin.Source != "explicit_path" {
		t.Fatalf("origin wire = %q", s.Origin.Source)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, banned := range []string{"expanded-secret", "user:pass", "key=zzz", "/tmp/x"} {
		if bytes.Contains(raw, []byte(banned)) {
			t.Fatalf("snapshot JSON leaks a banned token (offset %d)", bytes.Index(raw, []byte(banned)))
		}
	}
}

func TestBuildDeterministic(t *testing.T) {
	a, b := Build(testInput()), Build(testInput())
	if !reflect.DeepEqual(a, b) {
		t.Fatal("Build not deterministic")
	}
}

// Golden v1 wire contract, shared by CLI and MCP consumers: field names,
// empty/null behavior, ordering. Any diff = deliberate contract change → v2.
func TestSnapshotGoldenContract(t *testing.T) {
	in := BuildInput{
		Doc: DocSnapshot{Config: &config.Config{
			Providers: map[string]config.ProviderConfig{"p": {BaseURL: "http://h:1", APIFormat: "openai-compat"}},
			Models:    map[string]config.ModelConfig{"agent": {Name: "m", Provider: "p", Type: "dense"}},
			Defaults:  map[string]string{"agent": "agent"},
		}, Origin: config.Origin{Source: config.OriginProgrammatic}},
		Requirements: map[string]provider.Capability{"agent": provider.CapChat},
	}
	got, err := json.MarshalIndent(Build(in), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != snapshotGoldenV1 {
		t.Fatalf("v1 wire contract drifted:\n--- got ---\n%s\n--- want ---\n%s", got, snapshotGoldenV1)
	}
}

// snapshotGoldenV1 was captured from the first green run, hand-reviewed for
// field names, omitted empties, and null semantics, then FROZEN.
const snapshotGoldenV1 = `{
  "ready": true,
  "origin": {
    "source": "programmatic"
  },
  "bindings": [
    {
      "use_case": "agent",
      "role": "agent",
      "resolution_state": "unknown",
      "is_fallback": false,
      "chain": [
        "p/m"
      ],
      "candidates": [
        {
          "selector": "p/m",
          "eligibility": "eligible"
        }
      ],
      "source": "config-default"
    }
  ],
  "models": [
    {
      "selector": "p/m",
      "provider": "p",
      "type": "dense",
      "caps": [
        "chat",
        "generate",
        "stream"
      ],
      "profile_source": "config"
    }
  ],
  "providers": [
    {
      "name": "p",
      "endpoint": "http://h:1",
      "api_format": "openai-compat",
      "has_key": false,
      "slot_discovery": false
    }
  ],
  "profile": {
    "dirty": false
  }
}`

func TestBound64CutsOnARuneBoundary(t *testing.T) {
	a63 := strings.Repeat("a", 63)
	for _, c := range []struct{ in, want string }{
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{strings.Repeat("a", 65), strings.Repeat("a", 64)},
		{a63 + "\u00e9", a63}, // a two-byte rune straddling the cap is dropped whole
		{a63 + "\u20ac", a63}, // three bytes
	} {
		if got := bound64(c.in); got != c.want || !utf8.ValidString(got) {
			t.Fatalf("bound64(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// #479: quality_ctx_ceiling is projected additively (v1, omitempty) from the
// inventory when present, else from config. The frozen golden is unchanged
// because its model sets no ceiling.
func TestModelSummaryQualityCtxCeiling(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"p": {BaseURL: "http://h:1", APIFormat: "openai-compat"}},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "m", Provider: "p", Type: "dense", QualityCtxCeiling: 24576},
			"chat":  {Name: "q", Provider: "p", Type: "dense"},
		},
		Defaults: map[string]string{"agent": "agent", "chat": "chat"},
	}
	in := BuildInput{
		Doc: DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginProgrammatic}},
		Inventory: Inventory{Models: []InventoryModel{{
			Key: provider.ModelKey{Provider: "p", Model: "q"}, Family: "qwen2.5",
			ContextWindow: 131072, QualityCtxCeiling: 32768,
		}}},
	}
	snap := Build(in)
	got := map[string]int{}
	for _, m := range snap.Models {
		got[m.Selector] = m.QualityCtxCeiling
	}
	if got["p/m"] != 24576 || got["p/q"] != 32768 {
		t.Fatalf("QualityCtxCeiling by selector = %v, want p/m 24576 (config), p/q 32768 (inventory)", got)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"quality_ctx_ceiling":32768`) {
		t.Fatalf("wire key missing: %s", raw)
	}
}

// #479 R5: InventoryModel's wire key is pinned directly (Golem's models -json
// emits it), present when nonzero and absent at 0 (omitempty keeps v1
// additive for zero-valued output).
func TestInventoryModelQualityCtxCeilingWire(t *testing.T) {
	m := InventoryModel{Key: provider.ModelKey{Provider: "p", Model: "q"}, QualityCtxCeiling: 32768}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"quality_ctx_ceiling":32768`) {
		t.Fatalf("nonzero wire key missing: %s", raw)
	}
	m.QualityCtxCeiling = 0
	if raw, err = json.Marshal(m); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "quality_ctx_ceiling") {
		t.Fatalf("key present at 0, want omitted: %s", raw)
	}
}

// #479 R3: with no inventory, a selector shared by several roles shows the
// ceiling any of them sets (zero means unset), as bootstrap installs it, not
// just the first sorted role's value.
func TestModelSummaryQualityCtxCeilingSharedSelector(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"p": {BaseURL: "http://h:1", APIFormat: "openai-compat"}},
		Models: map[string]config.ModelConfig{
			"a": {Name: "m", Provider: "p", Type: "dense"},
			"b": {Name: "m", Provider: "p", Type: "dense", QualityCtxCeiling: 24576},
		},
		Defaults: map[string]string{"agent": "a", "chat": "b"},
	}
	snap := Build(BuildInput{Doc: DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginProgrammatic}}})
	for _, m := range snap.Models {
		if m.Selector == "p/m" {
			if m.QualityCtxCeiling != 24576 {
				t.Fatalf("p/m QualityCtxCeiling = %d, want 24576 (role b)", m.QualityCtxCeiling)
			}
			return
		}
	}
	t.Fatalf("no p/m summary in %+v", snap.Models)
}

// #816: key_source and key_ref_names are projected additively (v1, omitempty)
// for literal, single-reference, multi-reference, and empty keys without ever
// leaking any literal or expanded key value.
func TestBuildProviderKeySource(t *testing.T) {
	const (
		synthLiteral = "SYNTHETIC-816-LITERAL-KEY-VALUE"
		synthEnvA    = "SYNTHETIC-816-ENV-SECRET-ALPHA"
		synthEnvB    = "SYNTHETIC-816-ENV-SECRET-BRAVO"
		synthStore   = "SYNTHETIC-690-STORE-SECRET-VAL"
	)
	t.Setenv("SYNTH_816_A", synthEnvA)
	t.Setenv("SYNTH_816_B", synthEnvB)

	loadCfg := func(t *testing.T, apiKeyJSON string) *config.Config {
		t.Helper()
		keyField := ""
		if apiKeyJSON != "" {
			keyField = `, "api_key": ` + apiKeyJSON
		}
		raw := `{
			"providers": {"p": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"` + keyField + `}},
			"models": {"agent": {"name": "m", "provider": "p", "type": "dense"}},
			"defaults": {"agent": "agent"}
		}`
		path := filepath.Join(t.TempDir(), "models.json")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		return cfg
	}

	cases := []struct {
		name           string
		buildCfg       func(t *testing.T) *config.Config
		wantHasKey     bool
		wantKeySource  KeySource
		wantRefNames   []string
		wantWireSource string // empty means key_source must be omitted
		wantWireRefs   string // empty means key_ref_names must be omitted
	}{
		{
			name:          "omitted key",
			buildCfg:      func(t *testing.T) *config.Config { return loadCfg(t, "") },
			wantHasKey:    false,
			wantKeySource: KeySourceNone,
			wantRefNames:  nil,
		},
		{
			name:          "empty key string",
			buildCfg:      func(t *testing.T) *config.Config { return loadCfg(t, `""`) },
			wantHasKey:    false,
			wantKeySource: KeySourceNone,
			wantRefNames:  nil,
		},
		{
			name:           "literal key loaded from file",
			buildCfg:       func(t *testing.T) *config.Config { return loadCfg(t, `"`+synthLiteral+`"`) },
			wantHasKey:     true,
			wantKeySource:  KeySourceLiteral,
			wantRefNames:   nil,
			wantWireSource: `"key_source":"literal"`,
		},
		{
			name: "literal key programmatic",
			buildCfg: func(t *testing.T) *config.Config {
				return &config.Config{
					Providers: map[string]config.ProviderConfig{
						"p": {BaseURL: "http://127.0.0.1:8080", APIFormat: "openai-compat", APIKey: synthLiteral},
					},
					Models:   map[string]config.ModelConfig{"agent": {Name: "m", Provider: "p", Type: "dense"}},
					Defaults: map[string]string{"agent": "agent"},
				}
			},
			wantHasKey:     true,
			wantKeySource:  KeySourceLiteral,
			wantRefNames:   nil,
			wantWireSource: `"key_source":"literal"`,
		},
		{
			name:           "single env_ref",
			buildCfg:       func(t *testing.T) *config.Config { return loadCfg(t, `"${SYNTH_816_A}"`) },
			wantHasKey:     true,
			wantKeySource:  KeySourceEnvRef,
			wantRefNames:   []string{"SYNTH_816_A"},
			wantWireSource: `"key_source":"env_ref"`,
			wantWireRefs:   `"key_ref_names":["SYNTH_816_A"]`,
		},
		{
			name:           "multi env_ref",
			buildCfg:       func(t *testing.T) *config.Config { return loadCfg(t, `"${SYNTH_816_A}:${SYNTH_816_B}"`) },
			wantHasKey:     true,
			wantKeySource:  KeySourceEnvRef,
			wantRefNames:   []string{"SYNTH_816_A", "SYNTH_816_B"},
			wantWireSource: `"key_source":"env_ref"`,
			wantWireRefs:   `"key_ref_names":["SYNTH_816_A","SYNTH_816_B"]`,
		},
		{
			name: "credential store resolved key",
			buildCfg: func(t *testing.T) *config.Config {
				cfg := loadCfg(t, "")
				store := config.NewMemoryCredentialStore()
				if err := config.StoreProviderCredential(store, "p", "http://127.0.0.1:8080", synthStore); err != nil {
					t.Fatal(err)
				}
				if errs := cfg.ResolveCredentialStore(config.OriginUserConfig, store); len(errs) != 0 {
					t.Fatalf("ResolveCredentialStore: %v", errs)
				}
				return cfg
			},
			wantHasKey:     true,
			wantKeySource:  KeySourceCredentialStore,
			wantRefNames:   nil,
			wantWireSource: `"key_source":"credential_store"`,
		},
		{
			name: "stale rewritten key falls back to literal",
			buildCfg: func(t *testing.T) *config.Config {
				cfg := loadCfg(t, `"${SYNTH_816_A}"`)
				rewritten := *cfg
				rewritten.Providers = maps.Clone(cfg.Providers)
				p := rewritten.Providers["p"]
				p.APIKey = synthLiteral
				rewritten.Providers["p"] = p
				return &rewritten
			},
			wantHasKey:     true,
			wantKeySource:  KeySourceLiteral,
			wantRefNames:   nil,
			wantWireSource: `"key_source":"literal"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.buildCfg(t)
			snap := Build(BuildInput{
				Doc: DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginExplicit}},
			})
			if len(snap.Providers) != 1 {
				t.Fatalf("providers len = %d, want 1", len(snap.Providers))
			}
			ps := snap.Providers[0]
			if ps.HasKey != tc.wantHasKey || ps.KeySource != tc.wantKeySource || !reflect.DeepEqual(ps.KeyRefNames, tc.wantRefNames) {
				t.Fatalf("provider = (has_key=%v, key_source=%q, key_ref_names=%v), want (%v, %q, %v)",
					ps.HasKey, ps.KeySource, ps.KeyRefNames, tc.wantHasKey, tc.wantKeySource, tc.wantRefNames)
			}

			raw, err := json.Marshal(snap)
			if err != nil {
				t.Fatal(err)
			}
			wire := string(raw)

			// Explicit non-leak pin: no literal, expanded, or store key value may appear.
			for _, secret := range []string{synthLiteral, synthEnvA, synthEnvB, synthStore} {
				if strings.Contains(wire, secret) {
					t.Fatalf("snapshot JSON leaked secret token (offset %d)", strings.Index(wire, secret))
				}
			}

			if tc.wantWireSource == "" {
				if strings.Contains(wire, `"key_source"`) {
					t.Fatalf("key_source present for keyless provider: %s", wire)
				}
			} else if !strings.Contains(wire, tc.wantWireSource) {
				t.Fatalf("wire missing %s: %s", tc.wantWireSource, wire)
			}

			if tc.wantWireRefs == "" {
				if strings.Contains(wire, `"key_ref_names"`) {
					t.Fatalf("key_ref_names unexpectedly present: %s", wire)
				}
			} else if !strings.Contains(wire, tc.wantWireRefs) {
				t.Fatalf("wire missing %s: %s", tc.wantWireRefs, wire)
			}

			// Defensive copy pin: mutating snapshot slice must not alias cfg.
			if len(ps.KeyRefNames) > 0 {
				orig := append([]string(nil), ps.KeyRefNames...)
				ps.KeyRefNames[0] = "MUTATED"
				if got := cfg.APIKeyRefNames("p"); !reflect.DeepEqual(got, orig) {
					t.Fatalf("mutating snapshot KeyRefNames aliased cfg: got %v, want %v", got, orig)
				}
			}
		})
	}
}
