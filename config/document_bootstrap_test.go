package config

import (
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// nonUTF8BootstrapSpec is a valid spec; each refusal case below replaces one
// of its strings. ThinkTags is a fresh pointer per call.
func nonUTF8BootstrapSpec() BootstrapSpec {
	return BootstrapSpec{
		ProviderName: "p",
		Provider:     ProviderSpec{BaseURL: "http://localhost:1"},
		Role:         "r",
		Model: ModelSpec{Name: "m", Type: "dense",
			ThinkTags: &ThinkTagsConfig{Open: "<t>", Close: "</t>"}},
	}
}

// NewDocument renders before it validates, and rendering rewrites invalid
// UTF-8 to U+FFFD, so every spec string, closed vocabularies included, is
// refused up front without echoing it (#894).
func TestNewDocumentRefusesNonUTF8(t *testing.T) {
	cases := []struct {
		name   string
		code   ErrorCode
		mutate func(*BootstrapSpec)
	}{
		{"provider name", CodeProviderNameInvalid, func(s *BootstrapSpec) { s.ProviderName = "SYNMARK\xff" }},
		{"provider name with slash", CodeProviderNameInvalid, func(s *BootstrapSpec) { s.ProviderName = "a/SYNMARK\xff" }},
		{"base_url", CodeInvalidArgument, func(s *BootstrapSpec) { s.Provider.BaseURL = "http://u:SYNMARK@localhost:1/\xff" }},
		{"role", CodeInvalidArgument, func(s *BootstrapSpec) { s.Role = "SYNMARK\xff" }},
		{"model name", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.Name = "SYNMARK\xff" }},
		{"description", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.Description = "SYNMARK\x80" }},
		{"parameters", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.Parameters = "7B\x80SYNMARK" }},
		{"think_tags open", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.ThinkTags.Open = "<SYNMARK\xff>" }},
		{"think_tags close", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.ThinkTags.Close = "</SYNMARK\xff>" }},
		{"api_format", CodeInvalidArgument, func(s *BootstrapSpec) { s.Provider.APIFormat = "SYNMARK\xff" }},
		{"type", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.Type = "SYNMARK\xff" }},
		{"think_mode", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.ThinkMode = "SYNMARK\xff" }},
		{"capabilities", CodeInvalidArgument, func(s *BootstrapSpec) { s.Model.Capabilities = []string{"chat", "SYNMARK\xff"} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := nonUTF8BootstrapSpec()
			c.mutate(&spec)
			d, err := NewDocument(spec, DocumentOptions{})
			if d != nil {
				t.Fatal("NewDocument returned a document for a refused spec")
			}
			assertDiag(t, err, c.code, SubjectNone, "")
			if !strings.Contains(err.Error(), "not valid UTF-8") {
				t.Fatalf("error = %q, want it to say the value is not valid UTF-8", err)
			}
			assertNoEcho(t, err, "SYNMARK")
		})
	}
}

// A genuine U+FFFD is valid UTF-8 and survives construction in every free-
// form field. U+FFFD sits in the base_url path (url.ParseRequestURI refuses
// it in userinfo) and inside the tags (finalize requires a leading "<").
func TestNewDocumentKeepsGenuineReplacementChar(t *testing.T) {
	const r = "\uFFFD"
	spec := BootstrapSpec{
		ProviderName: "p" + r,
		Provider:     ProviderSpec{BaseURL: "http://localhost:1/" + r},
		Role:         "r" + r,
		Model: ModelSpec{Name: "m" + r, Type: "dense", Description: "d" + r, Parameters: "7B" + r,
			ThinkTags: &ThinkTagsConfig{Open: "<t" + r + ">", Close: "</t" + r + ">"}},
	}
	d, err := NewDocument(spec, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := d.Config()
	if p, ok := cfg.Providers["p"+r]; !ok || p.BaseURL != spec.Provider.BaseURL {
		t.Fatalf("provider p%s: present=%v base_url=%q", r, ok, p.BaseURL)
	}
	m, ok := cfg.Models["r"+r]
	if !ok || m.Provider != "p"+r || m.Name != "m"+r || m.Description != "d"+r || m.Parameters != "7B"+r ||
		m.ThinkTags == nil || *m.ThinkTags != *spec.Model.ThinkTags {
		t.Fatalf("role r%s: present=%v got %+v", r, ok, m)
	}
	if cfg.Defaults["agent"] != "r"+r {
		t.Fatalf("agent routes to %q, want r%s", cfg.Defaults["agent"], r)
	}
}

func TestNewDocumentBootstrap(t *testing.T) {
	spec := BootstrapSpec{
		ProviderName: "llamacpp",
		Provider:     ProviderSpec{BaseURL: "http://127.0.0.1:8090", APIFormat: "openai-compat"},
		Role:         "coder",
		Model:        ModelSpec{Name: "qwen3-coder-next", Type: "moe"},
	}
	d, err := NewDocument(spec, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := d.Config()
	if cfg.Models["coder"].Provider != "llamacpp" {
		t.Fatal("constructor did not own provider linkage")
	}
	if cfg.Defaults["agent"] != "coder" {
		t.Fatal("agent route not guaranteed")
	}
	if d.Origin().Source != OriginProgrammatic {
		t.Fatalf("origin source = %q", d.Origin().Source)
	}

	_, err = NewDocument(BootstrapSpec{
		Role: "r", Provider: ProviderSpec{BaseURL: "http://h"},
		Model: ModelSpec{Name: "m", Type: "dense"},
	}, DocumentOptions{})
	assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")
	_, err = NewDocument(BootstrapSpec{
		ProviderName: "p", Provider: ProviderSpec{BaseURL: "http://h"},
		Model: ModelSpec{Name: "m", Type: "dense"},
	}, DocumentOptions{})
	assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")

	_, err = NewDocument(BootstrapSpec{
		ProviderName: "p", Provider: ProviderSpec{BaseURL: "nope"},
		Role: "r", Model: ModelSpec{Name: "m", Type: "dense"},
	}, DocumentOptions{})
	assertDiag(t, err, CodeProviderEndpointInvalid, SubjectProvider, "p")

	// Generic go-llm validity is deliberately weaker than Firn's agent floor.
	if _, err := NewDocument(BootstrapSpec{
		ProviderName: "p", Provider: ProviderSpec{BaseURL: "http://h"},
		Role: "embed", Model: ModelSpec{Name: "e", Type: "embedding"},
	}, DocumentOptions{}); err != nil {
		t.Fatalf("embedding must remain generically valid: %v", err)
	}
}

// A negative provider Timeout is an argument-level defect and must classify
// as invalid_argument — not fall through to the render→reparse boundary
// where it surfaces as a misleading empty-path parse_error.
func TestNewDocumentRejectsNegativeProviderTimeout(t *testing.T) {
	_, err := NewDocument(BootstrapSpec{
		ProviderName: "p",
		Provider:     ProviderSpec{BaseURL: "http://h", Timeout: Duration{Duration: -5 * time.Second}},
		Role:         "r",
		Model:        ModelSpec{Name: "m", Type: "dense"},
	}, DocumentOptions{})
	assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")
}

func TestNewDocumentRejectsNonFiniteSamplingOptions(t *testing.T) {
	ptr := func(v float64) *float64 { return &v }
	tests := []struct {
		name    string
		options SamplingOptions
	}{
		{"temperature NaN", SamplingOptions{Temperature: ptr(math.NaN())}},
		{"temperature +Inf", SamplingOptions{Temperature: ptr(math.Inf(1))}},
		{"temperature -Inf", SamplingOptions{Temperature: ptr(math.Inf(-1))}},
		{"top_p NaN", SamplingOptions{TopP: ptr(math.NaN())}},
		{"top_p +Inf", SamplingOptions{TopP: ptr(math.Inf(1))}},
		{"top_p -Inf", SamplingOptions{TopP: ptr(math.Inf(-1))}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewDocument(BootstrapSpec{
				ProviderName: "p",
				Provider:     ProviderSpec{BaseURL: "http://h"},
				Role:         "sampler",
				Model:        ModelSpec{Name: "m", Type: "dense", Options: &tt.options},
			}, DocumentOptions{})
			assertDiag(t, err, CodeModelInvalid, SubjectRole, "sampler")
		})
	}
}

// TestNewDocumentFullFieldRoundTrip populates EVERY ModelSpec and
// ProviderSpec field (slot-governed combo so slot policy passes) and pins
// the effective model against a full ModelConfig literal — a dropped field
// in the constructor's copy goes red here. The effective view materializes
// nothing on a fully-populated model: applyDefaults only touches provider
// timeout/api_format and an EMPTY model Provider; think_mode normalizes from
// authored "TOGGLE" to effective "toggle".
func TestNewDocumentFullFieldRoundTrip(t *testing.T) {
	temperature, topP, topK := 0.7, 0.9, 40
	spec := BootstrapSpec{
		ProviderName: "llamacpp",
		Provider: ProviderSpec{
			BaseURL:       "http://127.0.0.1:8090",
			Timeout:       Duration{Duration: 90 * time.Second},
			APIFormat:     "openai-compat",
			SlotDiscovery: true,
		},
		Role: "coder",
		Model: ModelSpec{
			Name:              "qwen3-coder-next",
			Description:       "primary coder",
			Type:              "moe",
			Parameters:        "79.7B",
			ContextWindow:     262144,
			QualityCtxCeiling: 32768,
			Dimensions:        4096,
			Capabilities:      []string{"chat"},
			Options:           &SamplingOptions{Temperature: &temperature, TopP: &topP, TopK: &topK},
			Slots:             2,
			ThinkMode:         "TOGGLE",
			ThinkTags:         &ThinkTagsConfig{Open: "<t>", Close: "</t>"},
		},
	}
	d, err := NewDocument(spec, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := ModelConfig{
		Name:              "qwen3-coder-next",
		Provider:          "llamacpp",
		Description:       "primary coder",
		Type:              "moe",
		Parameters:        "79.7B",
		ContextWindow:     262144,
		QualityCtxCeiling: 32768,
		Dimensions:        4096,
		Capabilities:      []string{"chat"},
		Options:           &SamplingOptions{Temperature: &temperature, TopP: &topP, TopK: &topK},
		Slots:             2,
		ThinkMode:         "toggle",
		ThinkTags:         &ThinkTagsConfig{Open: "<t>", Close: "</t>"},
	}
	if got := d.Config().Models["coder"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("effective model = %+v, want %+v", got, want)
	}
	if got := d.authored.Models["coder"].ThinkMode; got != "TOGGLE" {
		t.Fatalf("authored think_mode = %q, want %q", got, "TOGGLE")
	}
	gotP, err := d.AuthoredProvider("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	if gotP != spec.Provider {
		t.Fatalf("authored provider = %+v, want %+v", gotP, spec.Provider)
	}
}

// TestModelSpecParityWithModelConfig forces a conscious ModelSpec decision
// whenever ModelConfig grows a field: every ModelConfig field except the
// constructor-owned Provider and the bootstrap-excluded Fallbacks and Price
// must have a same-named ModelSpec counterpart, and nothing extra. Price is
// excluded because a first-run document has no price to ask for; it is added
// to a model afterwards by editing models.json.
func TestModelSpecParityWithModelConfig(t *testing.T) {
	skip := map[string]bool{"Provider": true, "Fallbacks": true, "Price": true}
	want, got := map[string]bool{}, map[string]bool{}
	cfgT := reflect.TypeOf(ModelConfig{})
	for i := 0; i < cfgT.NumField(); i++ {
		if name := cfgT.Field(i).Name; !skip[name] {
			want[name] = true
		}
	}
	specT := reflect.TypeOf(ModelSpec{})
	for i := 0; i < specT.NumField(); i++ {
		got[specT.Field(i).Name] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ModelSpec fields %v != ModelConfig fields minus {Provider, Fallbacks, Price} %v", got, want)
	}
}

func TestNewDocumentFirstRenderCanonical(t *testing.T) {
	d, err := NewDocument(BootstrapSpec{
		ProviderName: "p", Provider: ProviderSpec{BaseURL: "http://h"},
		Role: "agent", Model: ModelSpec{Name: "m", Type: "dense"},
	}, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "boot.json")
	if err := d.SaveNew(path); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}
	var publishes int
	original := publishReplaceFn
	publishReplaceFn = func(path string, data []byte, revision string) error {
		publishes++
		return original(path, data, revision)
	}
	t.Cleanup(func() { publishReplaceFn = original })
	if err := reloaded.SaveReplace(path, reloaded.Revision()); err != nil {
		t.Fatal(err)
	}
	if publishes != 0 {
		t.Fatalf("bootstrap required %d normalization publication(s)", publishes)
	}
}

func TestNewDocumentOwnsEveryMutableInput(t *testing.T) {
	temperature, topP, topK := 0.5, 0.8, 20
	caps := []string{"chat"}
	options := &SamplingOptions{Temperature: &temperature, TopP: &topP, TopK: &topK}
	tags := &ThinkTagsConfig{Open: "<t>", Close: "</t>"}
	d, err := NewDocument(BootstrapSpec{
		ProviderName: "p", Provider: ProviderSpec{BaseURL: "http://h"},
		Role: "agent",
		Model: ModelSpec{
			Name: "m", Type: "dense", Capabilities: caps,
			Options: options, ThinkMode: "toggle", ThinkTags: tags,
		},
	}, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}

	caps[0] = "stream"
	temperature, topP, topK = 99, 0.1, 1
	tags.Open = "<changed>"

	got := d.Config().Models["agent"]
	if len(got.Capabilities) != 1 || got.Capabilities[0] != "chat" ||
		got.Options == nil || got.Options.Temperature == nil ||
		got.Options.TopP == nil || got.Options.TopK == nil ||
		*got.Options.Temperature != 0.5 ||
		*got.Options.TopP != 0.8 || *got.Options.TopK != 20 ||
		got.ThinkTags == nil || got.ThinkTags.Open != "<t>" {
		t.Fatal("caller-owned mutable input leaked into the document")
	}
}
