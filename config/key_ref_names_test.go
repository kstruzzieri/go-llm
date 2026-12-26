package config

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const namesCanaryA = "CANARY-776-a1b2c3d4e5f60718"
const namesCanaryB = "CANARY-776-0918f7e6d5c4b3a2"

func loadNamesConfig(t *testing.T, apiKey string) *Config {
	t.Helper()
	t.Setenv("NAMES_TEST_A", namesCanaryA)
	t.Setenv("NAMES_TEST_B", namesCanaryB)
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(wdConfig(apiKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestAPIKeyRefNames(t *testing.T) {
	cfg := loadNamesConfig(t, "${NAMES_TEST_A}x${NAMES_TEST_B}")
	got := cfg.APIKeyRefNames("p")
	want := []string{"NAMES_TEST_A", "NAMES_TEST_B"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
	if strings.Contains(strings.Join(got, ","), "CANARY") {
		t.Fatal("names contain a resolved value")
	}
	got[0] = "MUTATED"
	if again := cfg.APIKeyRefNames("p"); !reflect.DeepEqual(again, want) {
		t.Fatalf("returned slice aliases internal state: %v", again)
	}
	if cfg.APIKeyRefNames("nope") != nil {
		t.Fatal("unknown provider must be nil")
	}
	if lit := loadNamesConfig(t, "sk-literal"); lit.APIKeyRefNames("p") != nil {
		t.Fatal("literal key must be nil")
	}
}

func TestAPIKeyRefNamesSurviveClone(t *testing.T) {
	t.Setenv("NAMES_TEST_A", namesCanaryA)
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(wdConfig("${NAMES_TEST_A}")), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	c := doc.Config()
	if got := c.APIKeyRefNames("p"); !reflect.DeepEqual(got, []string{"NAMES_TEST_A"}) {
		t.Fatalf("clone names = %v", got)
	}
	// Mutating one clone's record must not leak into the next.
	c.resolved["p"].names[0] = "MUTATED"
	if got := doc.Config().APIKeyRefNames("p"); !reflect.DeepEqual(got, []string{"NAMES_TEST_A"}) {
		t.Fatalf("clone shares names: %v", got)
	}
}

// A copy whose key was rewritten without re-finalizing has stale names, as
// SecretMatcher treats its components; a nil Config has none.
func TestAPIKeyRefNamesStaleAndNil(t *testing.T) {
	cfg := loadNamesConfig(t, "${NAMES_TEST_A}")
	rewritten := *cfg
	rewritten.Providers = maps.Clone(cfg.Providers)
	p := rewritten.Providers["p"]
	p.APIKey = "sk-rewritten-776"
	rewritten.Providers["p"] = p
	if got := rewritten.APIKeyRefNames("p"); got != nil {
		t.Fatalf("rewritten key still reports names %v", got)
	}
	if got := cfg.APIKeyRefNames("p"); !reflect.DeepEqual(got, []string{"NAMES_TEST_A"}) {
		t.Fatalf("original names = %v", got)
	}
	if got := (*Config)(nil).APIKeyRefNames("p"); got != nil {
		t.Fatalf("nil Config names = %v", got)
	}
}

func TestAPIKeyHasLiteral(t *testing.T) {
	tests := []struct {
		name   string
		apiKey string
		want   bool
	}{
		{name: "keyless", apiKey: "", want: false},
		{name: "pure single env ref", apiKey: "${NAMES_TEST_A}", want: false},
		{name: "pure adjacent env refs", apiKey: "${NAMES_TEST_A}${NAMES_TEST_B}", want: false},
		{name: "mixed prefix and env ref", apiKey: "Bearer ${NAMES_TEST_A}", want: true},
		{name: "mixed separator between env refs", apiKey: "${NAMES_TEST_A}x${NAMES_TEST_B}", want: true},
		{name: "mixed suffix and env ref", apiKey: "${NAMES_TEST_A}-suffix", want: true},
		{name: "pure literal", apiKey: "sk-literal-value", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadNamesConfig(t, tc.apiKey)
			if got := cfg.APIKeyHasLiteral("p"); got != tc.want {
				t.Fatalf("APIKeyHasLiteral(%q) = %v, want %v", tc.apiKey, got, tc.want)
			}
			if cloned := cfg.clone(); cloned.APIKeyHasLiteral("p") != tc.want {
				t.Fatalf("cloned APIKeyHasLiteral(%q) = %v, want %v", tc.apiKey, cloned.APIKeyHasLiteral("p"), tc.want)
			}
		})
	}
	cfg := loadNamesConfig(t, "${NAMES_TEST_A}")
	if cfg.APIKeyHasLiteral("missing") {
		t.Fatal("unknown provider reported literal")
	}
	if (*Config)(nil).APIKeyHasLiteral("p") {
		t.Fatal("nil Config reported literal")
	}
	// Stale post-finalize mutation must fail closed as literal.
	rewritten := *cfg
	rewritten.Providers = maps.Clone(cfg.Providers)
	p := rewritten.Providers["p"]
	p.APIKey = "sk-mutated"
	rewritten.Providers["p"] = p
	if !rewritten.APIKeyHasLiteral("p") {
		t.Fatal("stale mutated api_key did not fail closed as literal")
	}
}
