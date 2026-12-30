// Package configproj projects Active models.json, the Profiles catalog
// (curated + user), Slash Recipes metadata, and /consult adapter status for
// Golem Workbench's read-only Profiles & Recipes tab without exposing secret
// values, local filesystem paths, recipe templates, or consultant binaries.
package configproj

import (
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

// Schema and safety bounds for Stage 1 read-only configuration projection.
const (
	SnapshotVersion = 1
	maxUserProfiles = 64
	maxRecipes      = 128
)

// ProfileView.Provenance wire enum ("managed" is reserved for Stage 2).
const (
	ProvenanceActive  = "active"
	ProvenanceCurated = "curated"
	ProvenanceUser    = "user"
	ProvenanceManaged = "managed" // reserved for Stage 2; never emitted in Stage 1
)

// ProviderView.AuthKind values.
const (
	AuthKindNone            = "none"
	AuthKindEnvRef          = "env_ref"
	AuthKindLiteralRedacted = "literal_redacted"
	AuthKindCredentialStore = "credential_store"
)

// RoleRouteView.Health values computed offline against live Ops reachability.
const (
	RouteHealthPrimaryReachable    = "primary_reachable"
	RouteHealthFallbackAvailable   = "fallback_available"
	RouteHealthBlocked             = "blocked"
	RouteHealthRemoteGrantRequired = "remote_grant_required"
	RouteHealthUnknown             = "unknown"
)

// RecipeCatalog.State values.
const (
	RecipeStateOK            = "ok"
	RecipeStateEmpty         = "empty"
	RecipeStateNotPresent    = "not_present"
	RecipeStateDirUnreadable = "dir_unreadable"
	RecipeStateNoLocation    = "no_location"
)

// ConsultStatus.Status values.
const (
	ConsultStatusOK       = "ok"
	ConsultStatusDisabled = "disabled"
	ConsultStatusError    = "error"
)

// Input carries the active Document, live Ops snapshot, and optional overrides
// for deterministic testing. Production callers leave StoreRoot, CommandsDir,
// ConsultPath, LookupEnv, and Now empty/nil to use standard host defaults.
type Input struct {
	Doc              *config.Document
	ActiveStoredKeys map[string]bool // presence only, bound to this active document generation
	ReloadDiagnostic *ReloadDiagnostic
	Ops              opsview.Snapshot
	StoreRoot        string
	CommandsDir      string
	ConsultPath      string
	ConsultAbsent    bool
	LookupEnv        func(string) (string, bool)
	Now              func() time.Time
}

// ReloadDiagnostic carries a bounded, path-free reload error notice.
type ReloadDiagnostic struct {
	Code    string `json:"code"`
	Subject string `json:"subject,omitempty"`
}

// DiagnosticView carries a bounded fixed diagnostic code and optional subject.
type DiagnosticView struct {
	Code    string `json:"code"`
	Subject string `json:"subject,omitempty"`
}

// Snapshot is the JSON wire payload returned by GET /api/v1/config.
type Snapshot struct {
	Version     int            `json:"version"`
	GeneratedAt string         `json:"generated_at"`
	Active      ActiveConfig   `json:"active"`
	Profiles    ProfileCatalog `json:"profiles"`
	Recipes     RecipeCatalog  `json:"recipes"`
	Consult     ConsultStatus  `json:"consult"`
	Display     ConfigDisplay  `json:"display"`
}

// ActiveConfig describes the currently loaded models.json (or configless state).
type ActiveConfig struct {
	Ready              bool              `json:"ready"`
	OriginSource       string            `json:"origin_source"`
	Revision           string            `json:"revision,omitempty"`
	ReadOnly           bool              `json:"read_only"`
	ReadOnlyDiagnostic *DiagnosticView   `json:"read_only_diagnostic,omitempty"`
	ReloadDiagnostic   *ReloadDiagnostic `json:"reload_diagnostic,omitempty"`
	Diagnostics        []DiagnosticView  `json:"diagnostics"`
	Profile            ProfileView       `json:"profile"`
}

// ProfileCatalog holds Active + Curated + User profiles and store health.
type ProfileCatalog struct {
	ActiveProfileID         string          `json:"active_profile_id,omitempty"`
	ActiveProfileDiagnostic *DiagnosticView `json:"active_profile_diagnostic,omitempty"`
	StoreDiagnostic         *DiagnosticView `json:"store_diagnostic,omitempty"`
	ProfilesTruncated       bool            `json:"profiles_truncated"`
	Profiles                []ProfileView   `json:"profiles"`
}

// ProfileView is one selectable profile card with providers, roles, and models.
type ProfileView struct {
	ID                 string                    `json:"id"`
	Label              string                    `json:"label"`
	Provenance         string                    `json:"provenance"`
	Description        string                    `json:"description,omitempty"`
	Revision           string                    `json:"revision,omitempty"`
	ReadOnly           bool                      `json:"read_only"`
	ReadOnlyDiagnostic *DiagnosticView           `json:"read_only_diagnostic,omitempty"`
	LoadError          *DiagnosticView           `json:"load_error,omitempty"`
	Diagnostics        []DiagnosticView          `json:"diagnostics,omitempty"`
	Providers          []ProviderView            `json:"providers"`
	Roles              []RoleRouteView           `json:"roles"`
	Models             []configview.ModelSummary `json:"models"`
}

// EnvRefStatus reports presence only for one ${ENV_VAR} API-key reference.
type EnvRefStatus struct {
	Name   string `json:"name"`
	EnvSet bool   `json:"env_set"`
}

// ProviderView projects one provider with redacted credential status and
// offline Ops reachability join.
type ProviderView struct {
	Name          string         `json:"name"`
	Endpoint      string         `json:"endpoint,omitempty"`
	APIFormat     string         `json:"api_format,omitempty"`
	Loopback      bool           `json:"loopback"`
	SlotDiscovery bool           `json:"slot_discovery"`
	AuthKind      string         `json:"auth_kind"`
	AuthLabel     string         `json:"auth_label"`
	EnvRefs       []EnvRefStatus `json:"env_refs,omitempty"`
	OpsState      string         `json:"ops_state"`
	OpsRuntime    string         `json:"ops_runtime,omitempty"`
	OpsMatched    bool           `json:"ops_matched"`
}

// RouteHopView is one candidate step in a use-case fallback chain.
type RouteHopView struct {
	Selector            string `json:"selector"`
	Provider            string `json:"provider"`
	BackendModel        string `json:"backend_model"`
	Reachability        string `json:"reachability"`
	IsFallback          bool   `json:"is_fallback"`
	RemoteGrantRequired bool   `json:"remote_grant_required"`
}

// RoleRouteView is one use-case route with Go-computed offline live health.
type RoleRouteView struct {
	UseCase               string         `json:"use_case"`
	Role                  string         `json:"role"`
	Primary               string         `json:"primary"`
	PrimaryProvider       string         `json:"primary_provider"`
	PrimaryModel          string         `json:"primary_model"`
	Fallbacks             []RouteHopView `json:"fallbacks"`
	Chain                 []RouteHopView `json:"chain"`
	Health                string         `json:"health"`
	HealthLabel           string         `json:"health_label"`
	ConfigResolutionState string         `json:"config_resolution_state"`
	Source                string         `json:"source"`
}

// RecipeCatalog holds metadata-only slash recipes and basename-only problems.
type RecipeCatalog struct {
	State            string              `json:"state"`
	RecipesTruncated bool                `json:"recipes_truncated"`
	Recipes          []RecipeView        `json:"recipes"`
	Problems         []RecipeProblemView `json:"problems"`
}

// RecipeView projects one valid recipe without goal, context, defaults, or criteria text.
type RecipeView struct {
	Name        string               `json:"name"`
	Usage       string               `json:"usage"`
	Description string               `json:"description"`
	ModelHint   *RecipeModelHintView `json:"model_hint,omitempty"`
	ReadOnly    bool                 `json:"read_only,omitempty"`
	MaxSteps    int                  `json:"max_steps,omitempty"`
	Inputs      []RecipeInputView    `json:"inputs"`
}

// RecipeModelHintView is a recipe's routing hint metadata.
type RecipeModelHintView struct {
	Role    string `json:"role,omitempty"`
	UseCase string `json:"use_case,omitempty"`
}

// RecipeInputView describes one recipe input without exposing its default value.
type RecipeInputView struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// RecipeProblemView reports one recipe load problem with a fixed code and
// basename-only filename.
type RecipeProblemView struct {
	Code     string `json:"code"`
	Filename string `json:"filename,omitempty"`
	Name     string `json:"name,omitempty"`
}

// ConsultStatus reports bounded /consult configuration status without exposing
// executable paths, digests, or argv.
type ConsultStatus struct {
	Status      string             `json:"status"`
	Diagnostic  *ConsultDiagnostic `json:"diagnostic,omitempty"`
	Consultants []ConsultantView   `json:"consultants"`
}

// ConsultDiagnostic holds the fixed rule text and consultant index from
// *consult.ConfigError or the fixed "consultants_unreadable" fallback.
type ConsultDiagnostic struct {
	ConsultantIndex int    `json:"consultant_index"`
	Rule            string `json:"rule"`
}

// ConsultantView holds safe metadata for one configured consultant.
type ConsultantView struct {
	Name                    string `json:"name"`
	Adapter                 string `json:"adapter"`
	Model                   string `json:"model"`
	Transport               string `json:"transport"`
	TimeoutSeconds          int    `json:"timeout_seconds"`
	MaxOutputBytes          int    `json:"max_output_bytes"`
	SHA256Pinned            bool   `json:"sha256_pinned"`
	TrustedProcessEgress    bool   `json:"trusted_process_egress"`
	TrustedVendorRuntime    bool   `json:"trusted_vendor_runtime"`
	DisabledMCPServersCount int    `json:"disabled_mcp_servers_count"`
}

// CLICommandHint is one copyable CLI command for Stage 1 read-only guidance.
type CLICommandHint struct {
	Label   string `json:"label"`
	Command string `json:"command"`
}

// ConfigDisplay is the Go-composed view-model for Profiles & Recipes.
type ConfigDisplay struct {
	Headline       string           `json:"headline"`
	Tone           string           `json:"tone"`
	FindingText    string           `json:"finding_text"`
	SummaryLine    string           `json:"summary_line"`
	Stage2Note     string           `json:"stage2_note"`
	CLICommands    []CLICommandHint `json:"cli_commands"`
	MarkdownReport string           `json:"markdown_report"`
}
