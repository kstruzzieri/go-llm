// Package config loads and validates model configuration from models.json,
// providing model name resolution, provider lookups, and fallback chain walking.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/profileid"
	"github.com/kstruzzieri/go-llm/provider"
)

// Duration wraps time.Duration with JSON marshal/unmarshal support.
// It expects JSON strings in Go duration format (e.g. "5m", "30s", "1h30m").
type Duration struct {
	time.Duration
}

// UnmarshalJSON parses a quoted string as a Go duration.
// Returns an error for empty strings, non-string values, or invalid duration formats.
func (d *Duration) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("config: duration must be a string: %w", err)
	}
	if s == "" {
		return fmt.Errorf("config: duration must not be empty")
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("config: invalid duration %q: %w", s, err)
	}
	if parsed < 0 {
		return fmt.Errorf("config: duration must not be negative: %q", s)
	}
	d.Duration = parsed
	return nil
}

// MarshalJSON returns the duration as a quoted string (e.g. "5m0s").
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(d.String())
}

// ProviderConfig holds connection settings for an LLM provider (e.g. Ollama, vLLM).
type ProviderConfig struct {
	BaseURL   string   `json:"base_url"`
	Timeout   Duration `json:"timeout,omitzero"`
	APIKey    string   `json:"api_key,omitempty"`
	APIFormat string   `json:"api_format,omitempty"`
	// SlotDiscovery opts this provider into runtime slot-capability
	// discovery (GET /props total_slots) and, downstream, slot-governed
	// admission (#398). Opt-in; requires api_format "openai-compat" and a
	// backend the operator manages (llama-server, llama-swap) — enabling
	// it for a backend without /props degrades that backend to fail-safe
	// serial admission. Default false: ungoverned, existing behavior.
	SlotDiscovery bool `json:"slot_discovery,omitempty"`
	// CacheAffinity selects the prompt-cache key an openai-compat client
	// sends with a session: "openai" (body prompt_cache_key), "openrouter"
	// (x-session-id header), "opencode" (x-opencode-session header with the
	// raw session id), or "none". Empty lets the client infer the mode from
	// the base_url host (openaicompat.InferCacheAffinity), which sends nothing
	// to a host that documents no key. Other values, and any value on a
	// provider whose api_format is not "openai-compat", fail Load.
	CacheAffinity string `json:"cache_affinity,omitempty"`
}

// Compile-time check: ProviderConfig satisfies provider.ObservedProviderConfig
// so hosts pass materialized ProviderConfig values directly to
// provider.RecordObservedRun without unpacking keys or endpoints.
var _ provider.ObservedProviderConfig = ProviderConfig{}

// ObservedProviderEndpoint returns the connection fields
// provider.RecordObservedRun uses to derive canonical endpoint, adapter, and
// account identity.
func (p ProviderConfig) ObservedProviderEndpoint() (baseURL, apiFormat, apiKey string) {
	return p.BaseURL, p.APIFormat, p.APIKey
}

// ModelConfig describes a model's identity, capabilities, and fallback chain.
//
// Capabilities is an optional explicit override of the type-derived default
// capability set. When non-empty it REPLACES the derived set (not merges)
// so users can carve down capabilities for backends that don't expose every
// endpoint — e.g. ["chat", "stream"] for an OpenAI-compat server lacking
// /v1/completions. When empty, capabilities derive from Type per
// ResolvedCapabilities. See validCapabilityNames for the accepted vocabulary.
type ModelConfig struct {
	Name          string `json:"name"`
	Provider      string `json:"provider,omitempty"`
	Description   string `json:"description,omitempty"`
	Type          string `json:"type"`
	Parameters    string `json:"parameters,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	// QualityCtxCeiling optionally sets this model's trained context (#479):
	// quality-sensitive use cases (chat, reasoning, code-review, planning,
	// analysis) budget against this, clamped to a known served window; with
	// an unknown window it is their budget. Overrides the catalog's
	// per-family value. 0 = unset (JSON cannot distinguish an
	// explicit 0 from absent); set it equal to context_window to opt out of a
	// catalog ceiling. Positive values override; negative values are rejected.
	QualityCtxCeiling int              `json:"quality_ctx_ceiling,omitempty"`
	Dimensions        int              `json:"dimensions,omitempty"`
	Capabilities      []string         `json:"capabilities,omitempty"`
	Fallbacks         []string         `json:"fallbacks,omitempty"`
	Options           *SamplingOptions `json:"options,omitempty"`
	// Slots optionally pins backend parallel-slot capacity for this
	// model, overriding runtime discovery (#400). Requires the model's
	// provider to opt into slot_discovery; validated at load and
	// rechecked at bootstrap. Must be >= 1 when present (0 = unset;
	// JSON cannot distinguish an explicit 0 from absent).
	Slots int `json:"slots,omitempty"`
	// ThinkMode optionally overrides the catalog/inferred think mode for
	// this model: "none", "always", "toggle", or "auto" (lowercased at
	// load). Empty means no override. Invalid values fail Load — user
	// config fails loud, unlike the lenient embedded-catalog parser.
	ThinkMode string `json:"think_mode,omitempty"`
	// ThinkTags optionally overrides the reasoning tag delimiters.
	ThinkTags *ThinkTagsConfig `json:"think_tags,omitempty"`
	// Price optionally prices this model's tokens so Golem can show an
	// estimated cost (see ModelPrice). There is no built-in price table:
	// absent means unpriced and the cost is simply not estimated. Like
	// QualityCtxCeiling it is a fact about one provider/model selector, so
	// roles sharing a selector cannot disagree on it and re-pointing a role
	// at another model clears it.
	Price *ModelPrice `json:"price,omitempty"`
}

// ModelPrice is one model's token prices in USD per 1,000,000 tokens (the
// unit providers publish), so 3 means $3 per million tokens. Input and
// Output are the plain per-token rates. CachedInput is the rate for input
// tokens served from a prompt cache and CacheWrite the rate for tokens
// written to one; nil means the provider has no such rate, which is
// different from 0 (free). Every present value must be finite and >= 0.
// Decoded from JSON, input and output are required (a free price is
// {"input": 0, "output": 0}) and an unknown member is refused; see
// UnmarshalJSON.
type ModelPrice struct {
	Input       float64  `json:"input"`
	Output      float64  `json:"output"`
	CachedInput *float64 `json:"cached_input,omitempty"`
	CacheWrite  *float64 `json:"cache_write,omitempty"`

	// problem is the strict-decode refusal UnmarshalJSON found, reported by
	// validate so the error names the role. JSON never carries it.
	problem string
}

// UnmarshalJSON decodes a price strictly, so "{}", a missing rate or a
// typo'd member cannot read as a legal $0 price: input and output must be
// present and non-null, and every member must be one of input, output,
// cached_input and cache_write. Such a refusal is recorded and returned by
// validate as CodeModelInvalid naming the role; a value of the wrong JSON
// type is still a decode (parse) error.
func (p *ModelPrice) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return fmt.Errorf("config: price: %w", err)
	}
	type plain ModelPrice // no methods: decodes without recursing
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("config: price: %w", err)
	}
	*p = ModelPrice(v)
	for _, k := range slices.Sorted(maps.Keys(members)) {
		switch k {
		case "input", "output", "cached_input", "cache_write":
		default:
			p.problem = fmt.Sprintf("price has unknown member %q", k)
			return nil
		}
	}
	for _, k := range []string{"input", "output"} {
		if raw, ok := members[k]; !ok || string(raw) == "null" {
			p.problem = fmt.Sprintf("price.%s is required (0 means free)", k)
			return nil
		}
	}
	return nil
}

// SamplingOptions are optional per-model defaults. Request values override
// these defaults; nil fields leave provider behavior unchanged.
type SamplingOptions struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	TopK        *int     `json:"top_k,omitempty"`
}

// ThinkTagsConfig is the models.json shape for custom reasoning delimiters.
// Both fields are required when the object is present, must differ, and must
// start with '<' (the streaming parser only enters tag matching on that byte).
type ThinkTagsConfig struct {
	Open  string `json:"open"`
	Close string `json:"close"`
}

// maxGolemSteps is the largest golem.max_steps a config may suggest, the same
// ceiling a recipe has (recipe.MaxStepsLimit): a config file can arrive with a
// cloned repository, so it must not set an open-ended run. -max-steps is not
// limited.
const maxGolemSteps = 200

// GolemDefaults holds optional advisory Golem CLI defaults embedded in a
// models.json or Model Profile under the top-level "golem" key. Explicit CLI
// flags always override these defaults, and authority boundaries (Runtime
// Profile, Permission Mode, sandbox, tool permissions, grants, and destination
// trust) are strictly excluded from this schema.
type GolemDefaults struct {
	Dispatch          *bool    `json:"dispatch,omitempty"`
	DispatchRole      string   `json:"dispatch_role,omitempty"`
	Delegate          *bool    `json:"delegate,omitempty"`
	DelegateRole      string   `json:"delegate_role,omitempty"`
	MaxSteps          *int     `json:"max_steps,omitempty"`
	EscalationProfile string   `json:"escalation_profile,omitempty"`
	WarnTokens        *int     `json:"warn_tokens,omitempty"`
	WarnCostUSD       *float64 `json:"warn_cost_usd,omitempty"`

	// problem records a strict-decode refusal (forbidden authority key) found
	// by UnmarshalJSON and reported by validate(). JSON never carries it.
	problem string
}

// UnmarshalJSON decodes GolemDefaults and rejects any authority-bearing key
// (runtime_profile, permission_mode, sandbox, allow_*, grants, trust, etc.)
// so a Model Profile can never widen authority. Benign future keys still pass
// through Document's schema walker untouched.
func (g *GolemDefaults) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		return nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return fmt.Errorf("config: golem: %w", err)
	}
	type plain GolemDefaults // no methods: decodes without recursing
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("config: golem: %w", err)
	}
	*g = GolemDefaults(v)
	for _, k := range slices.Sorted(maps.Keys(members)) {
		if forbiddenGolemDefaultKey(k) {
			g.problem = fmt.Sprintf("authority field %q is not allowed in golem defaults", k)
			return nil
		}
	}
	return nil
}

func forbiddenGolemDefaultKey(k string) bool {
	lower := strings.ToLower(k)
	if strings.HasPrefix(lower, "allow_") || strings.HasPrefix(lower, "approve_") || strings.HasPrefix(lower, "sandbox") {
		return true
	}
	switch lower {
	case "runtime_profile", "permission_mode", "profile", "mode",
		"grants", "trust", "trust_project_context", "strict_approval",
		"destination_trust", "destinations", "tool_allowlist",
		"mcp", "mcp_stdio", "mcp_http", "mcp_tools", "mcp_env":
		return true
	default:
		return false
	}
}

// Config is the top-level configuration loaded from models.json. An empty
// Models or Defaults is omitted when encoded, so saving a Document never adds
// a section the file did not have (#912); an absent section loads as empty.
type Config struct {
	Providers map[string]ProviderConfig `json:"providers"`
	Models    map[string]ModelConfig    `json:"models,omitempty"`
	Defaults  map[string]string         `json:"defaults,omitempty"`
	Golem     *GolemDefaults            `json:"golem,omitempty"`

	// resolved is the private, nonserialized sidecar SecretMatcher and
	// provenance helpers read: per provider, either the values its api_key's
	// ${NAME} references resolved to during finalize, or an OS credential
	// store resolution record (fromStore: true). Pure literal keys have no
	// entry.
	resolved map[string]resolvedKey
}

// resolvedKey pairs the effective api_key a template produced with the
// lookup results that built it, so a copy that later changes the key can
// tell its components are stale.
type resolvedKey struct {
	effective  string
	components []string
	names      []string // variable names, never values, in reference order
	hasLiteral bool     // true when the original template contained bytes outside ${NAME}
	fromStore  bool     // true when effective was resolved from the OS credential store
}

// APIKeyRefNames returns the environment variable names the provider's
// api_key referenced, in reference order, from the last successful finalize.
// It is nil for a literal key, no key, or an unknown provider. Names only:
// no resolved value is reachable through it. The slice is a copy.
//
// Like SecretMatcher, it is also nil when the record is stale: the
// provider's api_key no longer equals the value the record resolved to.
// A nil Config has no names.
func (c *Config) APIKeyRefNames(provider string) []string {
	if c == nil {
		return nil
	}
	rk, ok := c.resolved[provider]
	if !ok || rk.effective != c.Providers[provider].APIKey {
		return nil
	}
	return slices.Clone(rk.names)
}

// APIKeyHasLiteral reports whether provider's api_key contains any literal
// text (either a plain-text literal key or a mixed literal/${NAME} template).
// It returns false for keyless providers, pure ${NAME} templates, unknown
// providers, or a nil Config. When a previously finalized record is stale
// because api_key was mutated after finalize, any non-empty api_key fails
// closed and reports true.
func (c *Config) APIKeyHasLiteral(provider string) bool {
	if c == nil {
		return false
	}
	p, ok := c.Providers[provider]
	if !ok || p.APIKey == "" {
		return false
	}
	rk, ok := c.resolved[provider]
	if !ok || rk.effective != p.APIKey {
		return true
	}
	return rk.hasLiteral
}

// APIKeyFromStore reports whether provider's effective api_key was resolved
// from the OS credential store (and has not been mutated since). It returns
// false for keyless providers, literal keys, ${NAME} templates, unknown
// providers, or a nil Config.
func (c *Config) APIKeyFromStore(provider string) bool {
	if c == nil {
		return false
	}
	p, ok := c.Providers[provider]
	if !ok || p.APIKey == "" {
		return false
	}
	rk, ok := c.resolved[provider]
	return ok && rk.fromStore && rk.effective == p.APIKey
}

// ErrConfigNotFound indicates that Default could not find a models.json file
// in any of its discovery locations.
var ErrConfigNotFound = errors.New("config: no configuration file found")

// validModelTypes enumerates the allowed values for ModelConfig.Type.
var validModelTypes = map[string]bool{
	"dense":     true,
	"moe":       true,
	"embedding": true,
}

// validAPIFormats enumerates the allowed values for ProviderConfig.APIFormat.
// Empty is also allowed and is materialized to "ollama" by applyDefaults so
// existing configs that predate the field continue to load unchanged.
var validAPIFormats = map[string]bool{
	"ollama":        true,
	"openai-compat": true,
}

// validCacheAffinities enumerates the allowed values for
// ProviderConfig.CacheAffinity; empty means "infer from the host".
var validCacheAffinities = map[string]bool{
	"":           true,
	"none":       true,
	"openai":     true,
	"openrouter": true,
	"opencode":   true,
}

// ValidateProviderName verifies that a configured provider key is safe to use
// as a registry identity and in provider/model selectors.
func ValidateProviderName(name string) error {
	if name == "" {
		return fmt.Errorf("provider name must not be empty")
	}
	if strings.Contains(name, "/") {
		return fmt.Errorf("provider name %q must not contain %q", name, "/")
	}
	return nil
}

// validCapabilityNames is the schema vocabulary for ModelConfig.Capabilities,
// derived from provider.CanonicalCapabilityNames so the two never drift.
// User config accepts ONLY canonical single-bit names; catalog aliases like
// "completion" or "tools" that expand multiple bits are intentionally
// forbidden here so the "explicit Capabilities REPLACE derived" contract
// holds without surprise expansion at the override merge.
var validCapabilityNames = func() map[string]bool {
	m := make(map[string]bool, len(provider.CanonicalCapabilityNames))
	for _, name := range provider.CanonicalCapabilityNames {
		m[name] = true
	}
	return m
}()

// embeddingOnlyCapabilities are the capability tokens permitted on a model
// with Type=="embedding". Hybrid models that need additional capabilities
// must be configured as "dense" or "moe" with explicit capabilities; see
// the ModelConfig doc.
var embeddingOnlyCapabilities = map[string]bool{
	"embed": true,
}

// derivedCapabilitiesByType is the default capability vocabulary applied
// when ModelConfig.Capabilities is empty. Insert, tool_call, and thinking
// are never derived — they require explicit declaration or later runtime
// proof from the provider.
var derivedCapabilitiesByType = map[string][]string{
	"dense":     {"chat", "generate", "stream"},
	"moe":       {"chat", "generate", "stream"},
	"embedding": {"embed"},
}

// ResolvedCapabilities returns the effective capability tokens for this
// model. Explicit Capabilities entries REPLACE the type-derived default set
// (not merge); an empty list yields the derive-from-type defaults. The
// returned slice is a fresh copy callers may freely mutate.
func (m ModelConfig) ResolvedCapabilities() []string {
	if len(m.Capabilities) > 0 {
		out := make([]string, len(m.Capabilities))
		copy(out, m.Capabilities)
		return out
	}
	derived := derivedCapabilitiesByType[m.Type]
	if len(derived) == 0 {
		return nil
	}
	out := make([]string, len(derived))
	copy(out, derived)
	return out
}

// typeCompatible reports whether a model of fromType can fall back to a model of toType.
// Embedding models can only fall back to other embedding models.
// Dense and MoE models are interchangeable as fallbacks.
func typeCompatible(fromType, toType string) bool {
	if !validModelTypes[fromType] || !validModelTypes[toType] {
		return false
	}
	if fromType == "embedding" || toType == "embedding" {
		return fromType == "embedding" && toType == "embedding"
	}
	// dense and moe are mutually compatible
	return true
}

// Provider returns a pointer to the ProviderConfig for the given key, or
// nil if not found.
//
// The returned pointer addresses a COPY of the map value (Go does not allow
// taking the address of a map entry). Treat the result as read-only — any
// mutation through this pointer affects only the local copy, never the
// underlying Config. Callers that need a live, mutable handle should
// modify c.Providers[key] directly.
func (c *Config) Provider(key string) *ProviderConfig {
	p, ok := c.Providers[key]
	if !ok {
		return nil
	}
	return &p
}

// RoleConfig returns a pointer to the ModelConfig for the given role, or nil if not found.
func (c *Config) RoleConfig(role string) *ModelConfig {
	m, ok := c.Models[role]
	if !ok {
		return nil
	}
	return &m
}

// ModelFor resolves a use-case to a model name through the defaults chain.
// It looks up useCase in Defaults to find the role, then looks up that role in
// Models to return the model Name. Optional auxiliary use-cases such as
// summarize, route, rerank, verify, extract, approval, and vision fall back to
// existing defaults when absent. Returns "" if the use-case or its target role is not found.
func (c *Config) ModelFor(useCase string) string {
	role, ok := c.RoleForUseCase(useCase)
	if !ok {
		return ""
	}
	m, ok := c.Models[role]
	if !ok {
		return ""
	}
	return m.Name
}

// MustModelFor is like ModelFor but panics if the use-case cannot be resolved.
func (c *Config) MustModelFor(useCase string) string {
	name := c.ModelFor(useCase)
	if name == "" {
		panic(fmt.Sprintf("config: no model for use-case %q", useCase))
	}
	return name
}

// ProviderFor returns the provider config for a given role's model.
// It looks up the role in Models to find the Provider field, then returns
// the corresponding ProviderConfig. Returns nil if the role does not exist,
// the model has no Provider set (programmatic Config that bypassed
// applyDefaults), or the named provider is not present in cfg.Providers.
//
// This mirrors resolveRole's contract — empty Provider is not silently
// defaulted to "ollama". Load+applyDefaults guarantees a non-empty Provider
// for every model loaded from models.json; reaching this method with empty
// Provider means the caller constructed Config programmatically and
// skipped applyDefaults, in which case lying about the owner would
// misdirect downstream callers.
//
// As with Provider(), the returned pointer addresses a COPY of the map
// value and must be treated as read-only — mutations do not propagate to
// the underlying Config.
func (c *Config) ProviderFor(role string) *ProviderConfig {
	m, ok := c.Models[role]
	if !ok {
		return nil
	}
	if m.Provider == "" {
		return nil
	}
	return c.Provider(m.Provider)
}

// Default discovers and loads the configuration file from standard locations.
// It searches in order:
//  1. $GO_LLM_CONFIG environment variable (absolute or relative path)
//  2. ./models.json (current working directory)
//  3. ~/.config/go-llm/models.json (user config directory)
//
// Returns a descriptive error if no configuration file is found at any location.
//
// A ./models.json found in the working directory may not expand ${NAME}
// api_key references: any reference fails with CodeKeyReferenceRefused
// before the environment is read, because a cloned repository must not
// choose which of the user's secrets go to the URLs it names (#776). Load
// it by explicit path (Load) or name it in GO_LLM_CONFIG to use its
// references. Literal keys load from any location.
func Default() (*Config, error) {
	cfg, _, err := DefaultWithOrigin()
	return cfg, err
}

// DefaultWithOrigin is Default that also reports which rule chose the file
// and the path it chose (relative as discovered). On error the Origin is
// zero.
func DefaultWithOrigin() (*Config, Origin, error) {
	path, src, err := discoverConfigPath()
	if err != nil {
		return nil, Origin{}, err
	}
	cfg, err := loadFrom(path, src)
	if err != nil {
		return nil, Origin{}, err
	}
	return cfg, Origin{Source: src, Path: path}, nil
}

// discoverConfigPath resolves the models.json discovery order shared by
// Default and DefaultDocument, reporting which rule won:
//
//  1. $GO_LLM_CONFIG (set-but-empty is a hard error).
//  2. ./models.json in the current working directory.
//  3. Platform-standard user config directory (e.g., ~/.config on Linux,
//     ~/Library/Application Support on macOS, %AppData% on Windows).
//  4. Legacy fallback ~/.config/go-llm/models.json — preserves backward
//     compatibility for users who created configs at the old hardcoded path
//     on platforms where os.UserConfigDir() returns a different directory.
//
// When nothing matches, the error wraps ErrConfigNotFound with the same
// remediation hint Default has always produced.
//
// A ./models.json that is the same file (os.SameFile) as the user-config or
// legacy candidate reports that candidate's origin instead of
// OriginWorkingDir: running from inside the user's own config directory
// must not subject the user's config to the working-directory key-reference
// refusal (#776).
func discoverConfigPath() (string, OriginSource, error) {
	if envPath, ok := os.LookupEnv("GO_LLM_CONFIG"); ok {
		if envPath == "" {
			return "", "", diagWrap(CodeConfigDiscoveryInvalid, SubjectNone, "",
				fmt.Errorf("config: GO_LLM_CONFIG is set but empty"))
		}
		return envPath, OriginEnvOverride, nil
	}

	type candidate struct {
		path string
		src  OriginSource
	}
	var userCandidates []candidate
	configDir, configDirErr := os.UserConfigDir()
	if configDirErr == nil {
		userCandidates = append(userCandidates, candidate{filepath.Join(configDir, "go-llm", "models.json"), OriginUserConfig})
	}
	if home, err := os.UserHomeDir(); err == nil {
		userCandidates = append(userCandidates, candidate{filepath.Join(home, ".config", "go-llm", "models.json"), OriginLegacy})
	}

	if wd, err := os.Stat("models.json"); err == nil {
		for _, c := range userCandidates {
			if fi, err := os.Stat(c.path); err == nil && os.SameFile(wd, fi) {
				return c.path, c.src, nil
			}
		}
		return "models.json", OriginWorkingDir, nil
	}

	for _, c := range userCandidates {
		if _, err := os.Stat(c.path); err == nil {
			return c.path, c.src, nil
		}
	}

	// Build an actionable error message with the resolved config path when available.
	configHint := "<user-config-dir>/go-llm/models.json"
	if configDirErr == nil {
		configHint = filepath.Join(configDir, "go-llm", "models.json")
	}
	return "", "", fmt.Errorf("%w; set GO_LLM_CONFIG, "+
		"place models.json in the working directory, or create %s", ErrConfigNotFound, configHint)
}

// Load reads a models.json file from path, parses it, applies defaults, and validates.
// Input bytes must be valid UTF-8 (RFC 8259 §8.1); invalid UTF-8 is refused
// before JSON decoding with CodeParseError, its cause an *InvalidUTF8Error
// naming the first invalid byte offset without echoing the file's content.
// As part of loading, ${ENV} references in each provider's api_key are expanded
// from the environment (see expandProviderAPIKeys); this happens only on the
// file-backed Load path, so programmatically constructed Config values keep
// api_key literal. Naming the path is consent: references expand whatever
// directory the file is in.
func Load(path string) (*Config, error) { return loadFrom(path, OriginExplicit) }

// InvalidUTF8Error is the cause of a CodeParseError for models.json bytes
// that are not valid UTF-8 (#899); match it with errors.As. Offset is the
// 0-based byte offset of the first invalid sequence. It never carries the
// bytes or the text around them, which may be a secret such as an api_key.
type InvalidUTF8Error struct{ Offset int }

// Error names the offset only.
func (e *InvalidUTF8Error) Error() string {
	return fmt.Sprintf("invalid UTF-8 at byte offset %d", e.Offset)
}

// checkRawUTF8 refuses models.json bytes that are not valid UTF-8 (RFC 8259
// §8.1), preventing encoding/json from silently substituting U+FFFD into
// decoded strings and preventing invalid bytes in unknown fields from
// persisting across Document saves (#899). The cause is an
// *InvalidUTF8Error.
func checkRawUTF8(path string, data []byte) error {
	if utf8.Valid(data) {
		return nil
	}
	return diagWrap(CodeParseError, SubjectNone, "",
		fmt.Errorf("config: parse %q: %w", path, &InvalidUTF8Error{Offset: firstInvalidUTF8Offset(data)}))
}

// firstInvalidUTF8Offset returns the 0-based byte offset of the first invalid
// UTF-8 sequence in data. Genuine U+FFFD (3-byte \xef\xbf\xbd) decodes with
// size 3 and is skipped; invalid sequences decode as (utf8.RuneError, 1).
func firstInvalidUTF8Offset(data []byte) int {
	for i := 0; i < len(data); {
		r, size := utf8.DecodeRune(data[i:])
		if r == utf8.RuneError && size == 1 {
			return i
		}
		i += size
	}
	return len(data)
}

// loadFrom is Load with the origin that chose path; OriginWorkingDir
// refuses key references (see refuseKeyRefs).
func loadFrom(path string, src OriginSource) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, diagWrap(CodeIO, SubjectNone, "",
			fmt.Errorf("config: read %q: %w", path, err))
	}
	if err := checkRawUTF8(path, data); err != nil {
		return nil, err
	}

	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, diagWrap(CodeParseError, SubjectNone, "",
			fmt.Errorf("config: parse %q: %w", path, err))
	}

	if err := cfg.finalizeEnv(os.LookupEnv, src); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// finalizeEnv runs the post-unmarshal pipeline shared by Load and the
// Document paths: validate first (before materializing defaults), refuse
// key references when src is OriginWorkingDir (before any lookup), expand
// ${ENV} api_key references through lookup (spec §7; nil falls back to
// ambient os.LookupEnv), then apply defaults.
func (c *Config) finalizeEnv(lookup func(string) (string, bool), src OriginSource) error {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if err := c.validate(); err != nil {
		return err
	}
	if src == OriginWorkingDir {
		if err := refuseKeyRefs(c); err != nil {
			return err
		}
	}
	if err := c.expandProviderAPIKeys(lookup); err != nil {
		return err
	}
	c.applyDefaults()
	return nil
}

// refuseKeyRefs fails on the first provider (sorted order) whose api_key
// contains "${", malformed references included, without consulting the
// environment: a working-directory models.json may not choose which of the
// user's variables it sends (#776). The error names the first valid
// ${NAME} in that key, never a value.
func refuseKeyRefs(c *Config) error {
	for _, k := range slices.Sorted(maps.Keys(c.Providers)) {
		key := c.Providers[k].APIKey
		if !strings.Contains(key, "${") {
			continue
		}
		what := "an environment variable"
		for rest := key; ; {
			_, after, ok := strings.Cut(rest, "${")
			if !ok {
				break
			}
			name, tail, ok := strings.Cut(after, "}")
			if !ok {
				break
			}
			if validEnvName(name) {
				what = fmt.Sprintf("environment variable %q", name)
				break
			}
			rest = tail
		}
		return diagWrap(CodeKeyReferenceRefused, SubjectProvider, k,
			fmt.Errorf("config: provider %q api_key references %s, but this models.json was found in the working directory; "+
				"load it by explicit path or set GO_LLM_CONFIG to use its key references", k, what))
	}
	return nil
}

// expandAPIKeyRefs replaces every ${NAME} reference in value with the value of
// environment variable NAME, resolved through lookup. A value containing no
// "${" is returned verbatim, so existing literal keys keep working. A
// referenced variable that is unset or empty, or a malformed reference,
// returns an error naming providerName. Errors never contain an expanded
// secret value. Only the provider api_key field uses this helper.
// components holds each value lookup returned, and names the matching
// variable names, in reference order; both are nil for a literal value and
// on error. hasLiteral reports whether any byte outside a ${NAME} reference
// was present in value.
func expandAPIKeyRefs(providerName, value string, lookup func(string) (string, bool)) (expanded string, components, names []string, hasLiteral bool, err error) {
	if !strings.Contains(value, "${") {
		return value, nil, nil, value != "", nil
	}
	var b strings.Builder
	for i := 0; i < len(value); {
		if value[i] == '$' && i+1 < len(value) && value[i+1] == '{' {
			rel := strings.IndexByte(value[i+2:], '}')
			if rel < 0 {
				return "", nil, nil, false, diagWrap(CodeKeyReferenceMalformed, SubjectProvider, providerName,
					fmt.Errorf("config: provider %q api_key: malformed environment reference", providerName))
			}
			name := value[i+2 : i+2+rel]
			if !validEnvName(name) {
				return "", nil, nil, false, diagWrap(CodeKeyReferenceMalformed, SubjectProvider, providerName,
					fmt.Errorf("config: provider %q api_key: malformed environment reference", providerName))
			}
			v, ok := lookup(name)
			if !ok || v == "" {
				return "", nil, nil, false, diagWrap(CodeKeyReferenceUnavailable, SubjectProvider, providerName,
					fmt.Errorf("config: provider %q api_key references unset or empty environment variable %q", providerName, name))
			}
			b.WriteString(v)
			components = append(components, v)
			names = append(names, name)
			i += 2 + rel + 1
			continue
		}
		hasLiteral = true
		b.WriteByte(value[i])
		i++
	}
	return b.String(), components, names, hasLiteral, nil
}

// validEnvName reports whether s is a POSIX-style environment identifier
// matching [A-Za-z_][A-Za-z0-9_]*.
func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		digit := c >= '0' && c <= '9'
		if i == 0 && !letter {
			return false
		}
		if i > 0 && !letter && !digit {
			return false
		}
	}
	return true
}

// MustLoad is like Load but panics on error.
func MustLoad(path string) *Config {
	cfg, err := Load(path)
	if err != nil {
		panic(err)
	}
	return cfg
}

// expandProviderAPIKeys rewrites each provider's api_key, expanding ${ENV}
// references through lookup. Providers are visited in sorted order so the
// first error is deterministic when several reference bad variables.
// The call is one resolution transaction: each name is looked up at most
// once, and on success the resolved sidecar is replaced in full (never
// merged with an earlier generation).
func (cfg *Config) expandProviderAPIKeys(lookup func(string) (string, bool)) error {
	type result struct {
		v  string
		ok bool
	}
	memo := map[string]result{}
	memoLookup := func(name string) (string, bool) {
		r, hit := memo[name]
		if !hit {
			r.v, r.ok = lookup(name)
			memo[name] = r
		}
		return r.v, r.ok
	}
	keys := make([]string, 0, len(cfg.Providers))
	for k := range cfg.Providers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var resolved map[string]resolvedKey
	for _, k := range keys {
		p := cfg.Providers[k]
		expanded, components, names, hasLiteral, err := expandAPIKeyRefs(k, p.APIKey, memoLookup)
		if err != nil {
			return err
		}
		p.APIKey = expanded
		cfg.Providers[k] = p
		if len(components) > 0 {
			if resolved == nil {
				resolved = make(map[string]resolvedKey)
			}
			resolved[k] = resolvedKey{effective: expanded, components: components, names: names, hasLiteral: hasLiteral}
		}
	}
	cfg.resolved = resolved
	return nil
}

// applyDefaults materializes implicit provider assignments and timeout defaults.
func (cfg *Config) applyDefaults() {
	// Default timeout to 5m for any provider that has a zero timeout; default
	// empty APIFormat to "ollama" so configs predating the field keep working.
	for key, p := range cfg.Providers {
		if p.Timeout.Duration == 0 {
			p.Timeout.Duration = 5 * time.Minute
		}
		if p.APIFormat == "" {
			p.APIFormat = "ollama"
		}
		cfg.Providers[key] = p
	}

	// Materialize implicit provider: models without an explicit provider get "ollama".
	for role, m := range cfg.Models {
		if m.Provider == "" {
			m.Provider = "ollama"
			cfg.Models[role] = m
		}
	}
}

// validate checks all config invariants and returns the first error found.
func (cfg *Config) validate() error {
	// At least one provider is required.
	if len(cfg.Providers) == 0 {
		return diagWrap(CodeProviderRequired, SubjectNone, "",
			fmt.Errorf("config: at least one provider is required"))
	}

	// Validate providers (sorted for deterministic errors).
	providerKeys := make([]string, 0, len(cfg.Providers))
	for key := range cfg.Providers {
		providerKeys = append(providerKeys, key)
	}
	sort.Strings(providerKeys)
	for _, key := range providerKeys {
		if err := ValidateProviderName(key); err != nil {
			return diagWrap(CodeProviderNameInvalid, SubjectProvider, key,
				fmt.Errorf("config: %w", err))
		}
		p := cfg.Providers[key]
		if p.BaseURL == "" {
			return diagWrap(CodeProviderEndpointInvalid, SubjectProvider, key,
				fmt.Errorf("config: provider %q: base_url is required", key))
		}
		u, err := url.ParseRequestURI(p.BaseURL)
		if err != nil {
			return diagWrap(CodeProviderEndpointInvalid, SubjectProvider, key,
				fmt.Errorf("config: provider %q: invalid base_url: %w", key, err))
		}
		if u.Scheme == "" || u.Host == "" {
			return diagWrap(CodeProviderEndpointInvalid, SubjectProvider, key,
				fmt.Errorf("config: provider %q: base_url must include scheme and host", key))
		}
		// Defense-in-depth for programmatic Configs: file-loaded configs
		// cannot reach here with a negative timeout (Duration.UnmarshalJSON
		// rejects at parse). invalid_argument with a provider subject — an
		// argument-level invariant, no new diagnostic code.
		if p.Timeout.Duration < 0 {
			return diagWrap(CodeInvalidArgument, SubjectProvider, key,
				fmt.Errorf("config: provider %q: timeout must not be negative", key))
		}
		// Empty api_format defaults to "ollama" via applyDefaults; only
		// reject explicit unknown values so a typo like "ollma" surfaces
		// at load time instead of silently degrading.
		if p.APIFormat != "" && !validAPIFormats[p.APIFormat] {
			return diagWrap(CodeProviderFormatInvalid, SubjectProvider, key,
				fmt.Errorf("config: provider %q: invalid api_format %q", key, p.APIFormat))
		}
		format := p.APIFormat
		if format == "" {
			format = "ollama"
		}
		if !validCacheAffinities[p.CacheAffinity] {
			return diagWrap(CodeInvalidArgument, SubjectProvider, key,
				fmt.Errorf("config: provider %q: unknown cache_affinity %q", key, p.CacheAffinity))
		}
		// Only the openai-compat client sends a cache key; elsewhere the
		// setting would be silently ignored.
		if p.CacheAffinity != "" && format != "openai-compat" {
			return diagWrap(CodeInvalidArgument, SubjectProvider, key,
				fmt.Errorf("config: provider %q: cache_affinity requires api_format \"openai-compat\", got %q", key, format))
		}
		// Slot policy (410 spec s1): slot discovery is an openai-compat
		// capability. Bootstrap rechecks for programmatic Configs that
		// bypass Load.
		if p.SlotDiscovery {
			if format != "openai-compat" {
				return diagWrap(CodeSlotPolicyInvalid, SubjectProvider, key,
					fmt.Errorf("config: provider %q: slot_discovery requires api_format \"openai-compat\", got %q", key, format))
			}
		}
	}

	// Validate models (sorted for deterministic errors).
	modelKeys := make([]string, 0, len(cfg.Models))
	for role := range cfg.Models {
		modelKeys = append(modelKeys, role)
	}
	sort.Strings(modelKeys)
	for _, role := range modelKeys {
		m := cfg.Models[role]
		if m.Name == "" {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: name is required", role))
		}
		if m.Type == "" {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: type is required", role))
		}
		if !validModelTypes[m.Type] {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: invalid type %q", role, m.Type))
		}
		if m.ContextWindow < 0 {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: context_window must not be negative", role))
		}
		if m.Dimensions < 0 {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: dimensions must not be negative", role))
		}
		if err := validateSamplingOptions(role, m.Options); err != nil {
			return err
		}

		// Validate explicit capabilities (only when provided; empty defers to
		// type-driven derivation). Strict-reject unknowns so typos surface at
		// load time, and reject multi-bit aliases like "completion" so the
		// "explicit Capabilities REPLACE derived" contract holds without
		// surprise expansion at the override merge. Then enforce the
		// embedding-type-must-only-embed invariant per the design contract.
		// Tokens are lowercased to match provider.ParseCapsStrict's behavior;
		// JSON case ("Chat" vs "chat") must not cause silent disagreement.
		if len(m.Capabilities) > 0 {
			for _, cap := range m.Capabilities {
				lower := strings.ToLower(cap)
				if !validCapabilityNames[lower] {
					return diagWrap(CodeModelInvalid, SubjectRole, role,
						fmt.Errorf("config: model %q: unknown or non-canonical capability %q (canonical names: %v)", role, cap, provider.CanonicalCapabilityNames))
				}
				if m.Type == "embedding" && !embeddingOnlyCapabilities[lower] {
					return diagWrap(CodeModelInvalid, SubjectRole, role,
						fmt.Errorf("config: model %q: type %q must declare only embedding capabilities, got %q", role, m.Type, cap))
				}
			}
			// Final round-trip check: provider must accept the same tokens.
			// This catches drift if CanonicalCapabilityNames and the parser
			// ever diverge — a class of bug the consume-shared-list pattern
			// is designed to make impossible, but worth asserting in case
			// someone bypasses the list.
			if _, err := provider.ParseCapsStrict(m.Capabilities); err != nil {
				return diagWrap(CodeModelInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: %w", role, err))
			}
		}

		// Check provider exists. Use a local name distinct from the imported
		// "provider" package — shadowing would silently break any future
		// edit that needs to call provider.X inside this loop body.
		providerKey, implicit := m.Provider, false
		if providerKey == "" {
			providerKey, implicit = "ollama", true
		}
		if _, ok := cfg.Providers[providerKey]; !ok {
			if implicit {
				return diagWrap(CodeProviderNotFound, SubjectRole, role,
					fmt.Errorf("config: model %q: implicit provider \"ollama\" not found", role))
			}
			return diagWrap(CodeProviderNotFound, SubjectRole, role,
				fmt.Errorf("config: model %q: provider %q not found", role, providerKey))
		}

		if m.QualityCtxCeiling < 0 {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: quality_ctx_ceiling must not be negative", role))
		}

		// A strict-decode refusal (UnmarshalJSON) is reported here so it
		// names the role like every other price error.
		if m.Price != nil && m.Price.problem != "" {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: %s", role, m.Price.problem))
		}
		// Validate price here, not in the JSON decoder: a constructed Config
		// is the only way to carry NaN or Inf, and it must be refused too.
		if field := invalidPriceField(m.Price); field != "" {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: price.%s must be a finite number >= 0", role, field))
		}

		// Validate slots (#400 admission-capacity override). Bootstrap
		// rechecks for programmatic Configs that bypass Load.
		if m.Slots < 0 {
			return diagWrap(CodeModelInvalid, SubjectRole, role,
				fmt.Errorf("config: model %q: slots must be >= 1", role))
		}
		// Slot policy (410 spec s1): a slots pin is only meaningful on a
		// slot-discovery-governed provider.
		if m.Slots > 0 {
			if !cfg.Providers[providerKey].SlotDiscovery {
				return diagWrap(CodeSlotPolicyInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: slots override requires slot_discovery: true on provider %q", role, providerKey))
			}
		}

		// Validate and normalize think_mode (strict — user config fails loud
		// on unknown values, unlike the lenient embedded-catalog parser).
		// Write the lowercased value back so callers see the normalized form.
		if m.ThinkMode != "" {
			mode, err := provider.ParseThinkModeStrict(m.ThinkMode)
			if err != nil {
				return diagWrap(CodeThinkInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: %w", role, err))
			}
			m.ThinkMode = mode.String()
			cfg.Models[role] = m
		}

		// Validate think_tags: both delimiters required and must differ.
		// Tags-only overrides (no think_mode) are allowed.
		if tt := m.ThinkTags; tt != nil {
			if tt.Open == "" || tt.Close == "" {
				return diagWrap(CodeThinkInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: think_tags requires both open and close", role))
			}
			if tt.Open == tt.Close {
				return diagWrap(CodeThinkInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: think_tags open and close must differ", role))
			}
			// The streaming think parser only enters tag matching on a '<'
			// byte; any other leading byte validates but silently never
			// matches, so reject it here instead.
			if tt.Open[0] != '<' || tt.Close[0] != '<' {
				return diagWrap(CodeThinkInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: think_tags open and close must start with '<' (streaming parser constraint)", role))
			}
		}

		// Validate fallbacks.
		for _, fb := range m.Fallbacks {
			if fb == role {
				return diagWrap(CodeModelInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: lists itself as a fallback", role))
			}
			fbModel, ok := cfg.Models[fb]
			if !ok {
				return diagWrap(CodeModelInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: fallback %q references unknown role", role, fb))
			}
			if !typeCompatible(m.Type, fbModel.Type) {
				return diagWrap(CodeModelInvalid, SubjectRole, role,
					fmt.Errorf("config: model %q: fallback %q has incompatible type", role, fb))
			}
		}
	}

	// Validate defaults (sorted for deterministic errors).
	defaultKeys := make([]string, 0, len(cfg.Defaults))
	for key := range cfg.Defaults {
		defaultKeys = append(defaultKeys, key)
	}
	sort.Strings(defaultKeys)
	for _, key := range defaultKeys {
		role := cfg.Defaults[key]
		if _, ok := cfg.Models[role]; !ok {
			return diagWrap(CodeDefaultsInvalid, SubjectUseCase, key,
				fmt.Errorf("config: default %q references unknown role %q", key, role))
		}
	}

	if err := cfg.validateGolemDefaults(); err != nil {
		return err
	}

	// Enforce per-selector conflict invariants. Runs after the model loop
	// so think_mode is already normalized.
	if err := cfg.validateSelectorConflicts(); err != nil {
		return err
	}

	// Detect circular fallback chains.
	// Sort roles for deterministic error reporting.
	roles := make([]string, 0, len(cfg.Models))
	for role := range cfg.Models {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		if err := cfg.detectCycle(role); err != nil {
			return err
		}
	}

	return nil
}

// validateGolemDefaults validates the optional top-level "golem" advisory
// defaults block purely from the config struct (no filesystem or env access).
func (cfg *Config) validateGolemDefaults() error {
	g := cfg.Golem
	if g == nil {
		return nil
	}
	if g.problem != "" {
		return diagWrap(CodeDefaultsInvalid, SubjectNone, "",
			fmt.Errorf("config: golem: %s", g.problem))
	}
	if g.DispatchRole != "" {
		if _, ok := cfg.Models[g.DispatchRole]; !ok {
			return diagWrap(CodeDefaultsInvalid, SubjectRole, g.DispatchRole,
				fmt.Errorf("config: golem.dispatch_role references unknown role %q", g.DispatchRole))
		}
	}
	if g.DelegateRole != "" {
		if _, ok := cfg.Models[g.DelegateRole]; !ok {
			return diagWrap(CodeDefaultsInvalid, SubjectRole, g.DelegateRole,
				fmt.Errorf("config: golem.delegate_role references unknown role %q", g.DelegateRole))
		}
	}
	if g.MaxSteps != nil && (*g.MaxSteps < 1 || *g.MaxSteps > maxGolemSteps) {
		return diagWrap(CodeDefaultsInvalid, SubjectNone, "",
			fmt.Errorf("config: golem.max_steps must be between 1 and %d", maxGolemSteps))
	}
	if g.EscalationProfile != "" && !profileid.Valid(g.EscalationProfile) {
		return diagWrap(CodeDefaultsInvalid, SubjectNone, "",
			fmt.Errorf("config: golem.escalation_profile: invalid profile id %q", profileid.TruncateForError(g.EscalationProfile)))
	}
	if g.WarnTokens != nil && *g.WarnTokens < 0 {
		return diagWrap(CodeDefaultsInvalid, SubjectNone, "",
			fmt.Errorf("config: golem.warn_tokens must be >= 0"))
	}
	if g.WarnCostUSD != nil && (math.IsNaN(*g.WarnCostUSD) || math.IsInf(*g.WarnCostUSD, 0) || *g.WarnCostUSD < 0) {
		return diagWrap(CodeDefaultsInvalid, SubjectNone, "",
			fmt.Errorf("config: golem.warn_cost_usd must be a finite number >= 0"))
	}
	return nil
}

// invalidPriceField names the first price member that is not a finite number
// >= 0, or returns "" when p is nil or every present member is valid.
func invalidPriceField(p *ModelPrice) string {
	if p == nil {
		return ""
	}
	for _, f := range []struct {
		name string
		v    *float64
	}{{"input", &p.Input}, {"output", &p.Output}, {"cached_input", p.CachedInput}, {"cache_write", p.CacheWrite}} {
		if f.v != nil && (math.IsNaN(*f.v) || math.IsInf(*f.v, 0) || *f.v < 0) {
			return f.name
		}
	}
	return ""
}

func validateSamplingOptions(role string, opts *SamplingOptions) error {
	if opts == nil {
		return nil
	}
	if opts.Temperature != nil && (math.IsNaN(*opts.Temperature) || math.IsInf(*opts.Temperature, 0) || *opts.Temperature < 0) {
		return diagWrap(CodeModelInvalid, SubjectRole, role,
			fmt.Errorf("config: model %q: temperature must be non-negative", role))
	}
	if opts.TopP != nil && (math.IsNaN(*opts.TopP) || math.IsInf(*opts.TopP, 0) || *opts.TopP <= 0 || *opts.TopP > 1) {
		return diagWrap(CodeModelInvalid, SubjectRole, role,
			fmt.Errorf("config: model %q: top_p must be greater than 0 and at most 1", role))
	}
	if opts.TopK != nil && *opts.TopK < 0 {
		return diagWrap(CodeModelInvalid, SubjectRole, role,
			fmt.Errorf("config: model %q: top_k must be non-negative", role))
	}
	return nil
}

// validateSelectorConflicts enforces the per-selector conflict
// families statically (spec §1): roles sharing one effective
// provider/model selector cannot disagree on non-zero context_window,
// non-zero quality_ctx_ceiling, non-nil options, explicit capabilities, non-empty think_mode, non-nil
// think_tags, non-zero slots, or non-nil price (compared by value). Missing
// values mean "no override".
// Deterministic: sorted roles, first conflicting sorted pair errors.
// Bootstrap keeps its copies as defense in depth for programmatic Configs.
func (cfg *Config) validateSelectorConflicts() error {
	roles := make([]string, 0, len(cfg.Models))
	for role := range cfg.Models {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	groups := map[string][]string{} // selector string -> sorted roles
	selectorOrder := make([]string, 0)
	keyOf := func(m ModelConfig) string {
		p := m.Provider
		if p == "" {
			p = "ollama"
		}
		return p + "/" + m.Name
	}
	for _, role := range roles {
		k := keyOf(cfg.Models[role])
		if _, seen := groups[k]; !seen {
			selectorOrder = append(selectorOrder, k)
		}
		groups[k] = append(groups[k], role)
	}
	// Preserve first encounter while walking sorted roles. Sorting selector
	// text here would report a later role pair when two selectors conflict.
	for _, k := range selectorOrder {
		group := groups[k]
		for i := 0; i < len(group); i++ {
			for j := i + 1; j < len(group); j++ {
				a, b := cfg.Models[group[i]], cfg.Models[group[j]]
				if err := selectorPairConflict(k, group[i], group[j], a, b); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// selectorPairConflict mirrors the bootstrap defense-in-depth comparison
// list; maintain them together.
func selectorPairConflict(sel, ra, rb string, a, b ModelConfig) error {
	conflict := func(field string) error {
		return diagWrap(CodeSelectorConflict, SubjectRole, ra,
			fmt.Errorf("config: conflicting %s for %s: models %q and %q", field, sel, ra, rb))
	}
	if a.ContextWindow != 0 && b.ContextWindow != 0 && a.ContextWindow != b.ContextWindow {
		return conflict("context_window")
	}
	if a.QualityCtxCeiling != 0 && b.QualityCtxCeiling != 0 && a.QualityCtxCeiling != b.QualityCtxCeiling {
		return conflict("quality_ctx_ceiling")
	}
	if a.Options != nil && b.Options != nil && !reflect.DeepEqual(a.Options, b.Options) {
		return diagWrap(CodeSelectorConflict, SubjectRole, ra,
			fmt.Errorf("config: conflicting sampling defaults for %s: models %q and %q; defaults are per provider/model, so use identical options or distinct provider keys", sel, ra, rb))
	}
	if len(a.Capabilities) > 0 && len(b.Capabilities) > 0 {
		// Parse errors are unreachable here — the model loop already
		// rejected invalid capabilities; skipping (not failing) keeps this
		// check advisory-shaped.
		ca, aerr := provider.ParseCapsStrict(a.Capabilities)
		cb, berr := provider.ParseCapsStrict(b.Capabilities)
		if aerr == nil && berr == nil && ca != cb {
			return conflict("capability overrides")
		}
	}
	if a.ThinkMode != "" && b.ThinkMode != "" && a.ThinkMode != b.ThinkMode {
		return conflict("think_mode")
	}
	if a.ThinkTags != nil && b.ThinkTags != nil && *a.ThinkTags != *b.ThinkTags {
		return conflict("think_tags")
	}
	if a.Slots != 0 && b.Slots != 0 && a.Slots != b.Slots {
		return conflict("slots")
	}
	// DeepEqual follows the pointers, so equal values behind distinct
	// pointers agree; a present optional rate against an absent one differs.
	if a.Price != nil && b.Price != nil && !reflect.DeepEqual(a.Price, b.Price) {
		return conflict("price")
	}
	return nil
}

// detectCycle checks for circular fallback chains starting from startRole.
// It uses on-path tracking to avoid false positives on diamond-shaped graphs.
func (cfg *Config) detectCycle(startRole string) error {
	// Three-color DFS: onPath (grey) detects cycles without false positives
	// on diamond-shaped graphs; done (black) memoizes roles already proven
	// cycle-free so dense DAGs stay O(V+E). Without done, a diamond chain
	// re-walks every branch and validation goes exponential (2^depth paths).
	onPath := make(map[string]bool)
	done := make(map[string]bool)

	var walk func(role string) error
	walk = func(role string) error {
		if done[role] {
			return nil
		}
		if onPath[role] {
			return diagWrap(CodeModelInvalid, SubjectRole, startRole,
				fmt.Errorf("config: model %q: circular fallback chain", startRole))
		}
		m, ok := cfg.Models[role]
		if !ok {
			return nil
		}
		onPath[role] = true
		defer delete(onPath, role)

		for _, fb := range m.Fallbacks {
			if err := walk(fb); err != nil {
				return err
			}
		}
		done[role] = true
		return nil
	}

	return walk(startRole)
}
