package config

import "fmt"

// ModelSpec is the provider-free model description for bootstrap: the
// constructor owns the provider linkage. No Fallbacks — a single-model
// document has no valid fallback target.
type ModelSpec struct {
	Name              string
	Description       string
	Type              string // dense | moe | embedding
	Parameters        string
	ContextWindow     int
	QualityCtxCeiling int
	Dimensions        int
	Capabilities      []string
	Options           *SamplingOptions
	Slots             int
	ThinkMode         string
	ThinkTags         *ThinkTagsConfig
}

// BootstrapSpec describes an initially valid single-provider, single-model
// document with a guaranteed agent route. ProviderSpec has no api_key
// field; creation flows follow with SetProviderAPIKey as a second draft
// mutation.
type BootstrapSpec struct {
	ProviderName string
	Provider     ProviderSpec
	Role         string
	Model        ModelSpec
}

// NewDocument creates one generic-schema-valid provider/model document with
// an agent route (spec §4, #410 criterion 10). "Initially valid" means
// go-llm schema-valid — consumer capability floors (e.g. Firn's
// chat|stream|tool_call agent requirement) remain host-owned. No
// filesystem I/O; pair with SaveNew for managed-file creation. Every
// string in spec that is not valid UTF-8 is refused before rendering,
// without echoing it: CodeProviderNameInvalid for ProviderName,
// CodeInvalidArgument otherwise.
func NewDocument(spec BootstrapSpec, opts DocumentOptions) (*Document, error) {
	if spec.ProviderName == "" || spec.Role == "" {
		return nil, diagWrap(CodeInvalidArgument, SubjectNone, "",
			fmt.Errorf("config: new document: provider name and role are required"))
	}
	if err := refuseNonUTF8(CodeProviderNameInvalid, "new document", "provider name", spec.ProviderName); err != nil {
		return nil, err
	}
	// Rendering rewrites invalid UTF-8 to U+FFFD before finalize runs, so
	// closed vocabularies are checked here too: the vocabulary gate would
	// otherwise see, and quote, the rewritten value.
	fields := [][2]string{
		{"base_url", spec.Provider.BaseURL}, {"role", spec.Role},
		{"model name", spec.Model.Name}, {"description", spec.Model.Description},
		{"parameters", spec.Model.Parameters}, {"api_format", spec.Provider.APIFormat},
		{"type", spec.Model.Type}, {"think_mode", spec.Model.ThinkMode},
	}
	if tt := spec.Model.ThinkTags; tt != nil {
		fields = append(fields, [2]string{"think_tags open", tt.Open}, [2]string{"think_tags close", tt.Close})
	}
	for _, c := range spec.Model.Capabilities {
		fields = append(fields, [2]string{"capabilities", c})
	}
	for _, f := range fields {
		if err := refuseNonUTF8(CodeInvalidArgument, "new document", f[0], f[1]); err != nil {
			return nil, err
		}
	}
	// Reject before the render→reparse boundary, where Duration's
	// UnmarshalJSON invariant would surface as an empty-path parse_error.
	if spec.Provider.Timeout.Duration < 0 {
		return nil, diagWrap(CodeInvalidArgument, SubjectNone, "",
			fmt.Errorf("config: new document: provider timeout must not be negative"))
	}
	m := spec.Model
	authored := &Config{
		Providers: map[string]ProviderConfig{
			spec.ProviderName: {
				BaseURL: spec.Provider.BaseURL, Timeout: spec.Provider.Timeout,
				APIFormat:     spec.Provider.APIFormat,
				SlotDiscovery: spec.Provider.SlotDiscovery,
			},
		},
		Models: map[string]ModelConfig{
			spec.Role: {
				Name: m.Name, Provider: spec.ProviderName,
				Description: m.Description, Type: m.Type, Parameters: m.Parameters,
				ContextWindow: m.ContextWindow, QualityCtxCeiling: m.QualityCtxCeiling, Dimensions: m.Dimensions,
				Capabilities: m.Capabilities, Options: m.Options, Slots: m.Slots,
				ThinkMode: m.ThinkMode, ThinkTags: m.ThinkTags,
			},
		},
		Defaults: map[string]string{"agent": spec.Role},
	}
	if err := validateSamplingOptions(spec.Role, m.Options); err != nil {
		return nil, err
	}
	// Render→reparse gives ParseDocument-owned copies of every
	// caller-mutable input, runs the full finalize gate, and seeds rawBytes
	// canonical so the first save publishes byte-identical.
	raw, err := renderCanonical([]byte("{}"), authored)
	if err != nil {
		return nil, err
	}
	return ParseDocument(raw, Origin{Source: OriginProgrammatic}, opts)
}
