// Package runview projects content-light Golem Run Telemetry (telemetry.jsonl),
// current-workspace Mutation Receipt verification (checkpoints/<hash>.db),
// offline Ops cold-load correlation, and Go-composed display/Markdown views
// without exposing prompts, workspace source, relative paths, or tool outputs.
package runview

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/kstruzzieri/go-llm/internal/opsview"
)

// Schema and safety caps for Stage 1 read-only Run Telemetry and Receipts.
const (
	SnapshotVersion       = 1
	maxTelemetryTailBytes = 4 * 1024 * 1024 // 4 MiB tail window
	maxTelemetryLineBytes = 64 * 1024       // 64 KiB per JSONL line
	maxRetainedRuns       = 50
	maxSpansPerRun        = 500
	maxReceiptsWindow     = 100
)

// TelemetrySnapshot.State values.
const (
	TelemetryStateOK          = "ok"
	TelemetryStateEmpty       = "empty"
	TelemetryStateNotPresent  = "not_present"
	TelemetryStateUnavailable = "unavailable"
	TelemetryStateUnsafePath  = "unsafe_path"
)

// RunSummary.TimingSource values.
const (
	TimingRecorded  = "recorded"
	TimingEstimated = "estimated_from_durations"
)

// ReceiptLedger.State values.
const (
	LedgerStateOK                   = "ok"
	LedgerStateEmpty                = "empty"
	LedgerStateNotPresent           = "not_present"
	LedgerStateActiveJournal        = "store_active_journal"
	LedgerStateSchemaUnsupported    = "schema_unsupported"
	LedgerStateChanged              = "store_changed"
	LedgerStateCorrupt              = "store_corrupt"
	LedgerStateUnavailable          = "store_unavailable"
	LedgerStateWorkspaceUnavailable = "workspace_unavailable"
)

// ReceiptLedger.KeyState values.
const (
	KeyStateAvailable   = "available"
	KeyStateUnavailable = "unavailable"
	KeyStateUnsafe      = "unsafe"
)

// Fixed, path-free ReceiptLedger.KeyCode values.
const (
	KeyCodeMissing    = "key_missing"
	KeyCodeInsecure   = "key_insecure"
	KeyCodeUnreadable = "key_unreadable"
	KeyCodeUnsafePath = "key_unsafe_path"
)

// ReceiptEntry.Status values (the 5 explicit per-receipt verification states).
const (
	ReceiptStatusVerifiedApplied          = "verified_applied"
	ReceiptStatusVerifiedIntentOnly       = "verified_intent_only"
	ReceiptStatusUnverifiedKeyUnavailable = "unverified_key_unavailable"
	ReceiptStatusUnverifiedKeyMismatch    = "unverified_key_mismatch"
	ReceiptStatusInvalid                  = "invalid"
)

// Standing honesty notices for Run Telemetry, Mutation Receipts, and Stage 2 traces.
const (
	TelemetryScopeNotice = "Global user telemetry across workspaces (telemetry.jsonl); content-light spans only (zero prompts, files, or tool outputs)."
	ReceiptsScopeNotice  = "Scoped to current workspace checkpoints ledger (last 100 receipts). Verifies signature & workspace binding only; run `golem audit workspace` for full undo_of lineage and live workspace drift."
	TracesDisclosure     = "Content-full Run Traces (traces/) contain prompts, file excerpts, and tool outputs and are withheld in Stage 1 read-only Workbench. Stage 2 will gate them behind explicit -include-traces opt-in."
	ReceiptsAuditCommand = "golem audit workspace"
)

// Options configures a runview Reader.
type Options struct {
	DataDirBase   string
	WorkspaceRoot string
	Getenv        func(string) string
	Now           func() time.Time
}

// Reader loads bounded Run Telemetry and verified current-workspace Mutation
// Receipts. It reuses a verified ledger while the checkpoint files and the
// identity and availability of the signing key remain unchanged.
type Reader struct {
	dataDirBase   string
	workspaceRoot string
	getenv        func(string) string
	now           func() time.Time

	mu           sync.Mutex
	cachedLedger *cachedReceiptLedger
}

type cachedReceiptLedger struct {
	dbPath  string
	dbObs   auditStoreObservation
	keyPath string
	key     receiptKeyIdentity
	ledger  ReceiptLedger
}

// NewReader constructs a read-only runview Reader.
func NewReader(opts Options) *Reader {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Reader{
		dataDirBase:   opts.DataDirBase,
		workspaceRoot: opts.WorkspaceRoot,
		getenv:        getenv,
		now:           now,
	}
}

// Snapshot is the JSON wire payload returned by GET /api/v1/runs.
type Snapshot struct {
	Version     int               `json:"version"`
	GeneratedAt string            `json:"generated_at"`
	Telemetry   TelemetrySnapshot `json:"telemetry"`
	Receipts    ReceiptLedger     `json:"receipts"`
	Display     RunsDisplay       `json:"display"`
}

// Snapshot collects Run Telemetry, current-workspace Mutation Receipts, Ops
// cold-load correlation, and Go-composed display summaries.
func (r *Reader) Snapshot(ctx context.Context, ops opsview.Snapshot) Snapshot {
	now := r.now().UTC()
	tel := r.readTelemetry()
	correlateOpsLoads(&tel, ops)
	receipts := r.readReceipts(ctx)
	display := BuildRunsDisplay(tel, receipts, now)
	return Snapshot{
		Version:     SnapshotVersion,
		GeneratedAt: now.Format(time.RFC3339),
		Telemetry:   tel,
		Receipts:    receipts,
		Display:     display,
	}
}

// TelemetrySnapshot holds bounded recent runs parsed from telemetry.jsonl.
type TelemetrySnapshot struct {
	State             string       `json:"state"`
	ScopeNotice       string       `json:"scope_notice"`
	TailTruncated     bool         `json:"tail_truncated"`
	RunsTruncated     bool         `json:"runs_truncated"`
	MalformedLines    int          `json:"malformed_lines"`
	TotalRunsObserved int          `json:"total_runs_observed"`
	Runs              []RunSummary `json:"runs"`
}

// RunSummary is one content-light run projected from telemetry.jsonl spans.
type RunSummary struct {
	RunID              string          `json:"run_id"`
	Status             string          `json:"status"`
	StopReason         string          `json:"stop_reason,omitempty"`
	StartedAt          *string         `json:"started_at"`
	DurationMS         float64         `json:"duration_ms"`
	Steps              int             `json:"steps"`
	TimingSource       string          `json:"timing_source"`
	SpansTruncated     bool            `json:"spans_truncated"`
	PrimaryModel       string          `json:"primary_model,omitempty"`
	Providers          []string        `json:"providers"`
	Models             []string        `json:"models"`
	MaxUsedPct         float64         `json:"max_used_pct"`
	MaxPressureLevel   string          `json:"max_pressure_level"`
	PromptTokens       int             `json:"prompt_tokens"`
	CompletionTokens   int             `json:"completion_tokens"`
	CachedTokens       int             `json:"cached_tokens"`
	CachedReported     bool            `json:"cached_reported"`
	CacheWriteTokens   int             `json:"cache_write_tokens"`
	CacheWriteReported bool            `json:"cache_write_reported"`
	SecretFindings     int             `json:"secret_findings,omitempty"`
	Compactions        int             `json:"compactions,omitempty"`
	FenceRotations     int             `json:"fence_rotations,omitempty"`
	ToolCalls          int             `json:"tool_calls"`
	ToolErrors         int             `json:"tool_errors"`
	ToolDenied         int             `json:"tool_denied"`
	FallbacksUsed      int             `json:"fallbacks_used"`
	ColdLoadEvents     int             `json:"cold_load_events"`
	CorrelationNote    string          `json:"correlation_note,omitempty"`
	Spans              []SpanView      `json:"spans"`
	PressurePoints     []PressurePoint `json:"pressure_points"`

	// CacheMeasuredPromptTokens counts prompt tokens from steps reporting cache use.
	CacheMeasuredPromptTokens int `json:"cache_measured_prompt_tokens"`
}

// SpanView is one child span within a RunSummary waterfall.
type SpanView struct {
	SpanID                 string          `json:"span_id"`
	ParentID               string          `json:"parent_id,omitempty"`
	Kind                   string          `json:"kind"`
	Step                   int             `json:"step"`
	Label                  string          `json:"label"`
	StartedAt              *string         `json:"started_at,omitempty"`
	OffsetMS               float64         `json:"offset_ms"`
	DurationMS             float64         `json:"duration_ms"`
	PointMarker            bool            `json:"point_marker"`
	Model                  string          `json:"model,omitempty"`
	Provider               string          `json:"provider,omitempty"`
	BackendModel           string          `json:"backend_model,omitempty"`
	PlannedModel           string          `json:"planned_model,omitempty"`
	FallbacksUsed          int             `json:"fallbacks_used,omitempty"`
	WasSticky              bool            `json:"was_sticky,omitempty"`
	Usage                  *SpanUsage      `json:"usage,omitempty"`
	Pressure               *SpanPressure   `json:"pressure,omitempty"`
	ToolName               string          `json:"tool_name,omitempty"`
	Effect                 string          `json:"effect,omitempty"`
	Invoked                bool            `json:"invoked,omitempty"`
	Denied                 bool            `json:"denied,omitempty"`
	AutoApproved           bool            `json:"auto_approved,omitempty"`
	ApprovalMode           string          `json:"approval_mode,omitempty"`
	IsError                bool            `json:"is_error,omitempty"`
	Truncated              bool            `json:"truncated,omitempty"`
	ContentBytes           int             `json:"content_bytes,omitempty"`
	DelegatedModel         string          `json:"delegated_model,omitempty"`
	DelegatedPlannedModel  string          `json:"delegated_planned_model,omitempty"`
	DelegatedFallbacksUsed int             `json:"delegated_fallbacks_used,omitempty"`
	Stage                  string          `json:"stage,omitempty"`
	Outcome                string          `json:"outcome,omitempty"`
	UsedPctDelta           float64         `json:"used_pct_delta,omitempty"`
	MaxTokens              int             `json:"max_tokens,omitempty"`
	UsedTokens             int             `json:"used_tokens,omitempty"`
	FreeTokens             int             `json:"free_tokens,omitempty"`
	Subjects               int             `json:"subjects,omitempty"`
	Rendered               int             `json:"rendered,omitempty"`
	Omitted                int             `json:"omitted,omitempty"`
	VerbatimShortfalls     int             `json:"verbatim_shortfalls,omitempty"`
	RenderedBytes          int             `json:"rendered_bytes,omitempty"`
	ByDecision             map[string]int  `json:"by_decision,omitempty"`
	ByOmissionReason       map[string]int  `json:"by_omission_reason,omitempty"`
	CoincidentLoad         *CoincidentLoad `json:"coincident_load,omitempty"`
}

// SpanUsage carries token and prompt-cache metrics for a model_step span.
type SpanUsage struct {
	Prompt             int  `json:"prompt"`
	Completion         int  `json:"completion"`
	Total              int  `json:"total"`
	Cached             int  `json:"cached,omitempty"`
	CachedReported     bool `json:"cached_reported,omitempty"`
	CacheWrite         int  `json:"cache_write,omitempty"`
	CacheWriteReported bool `json:"cache_write_reported,omitempty"`
}

// SpanPressure carries context-pressure telemetry for model_step and runtime_stage spans.
type SpanPressure struct {
	UsedPct         float64 `json:"used_pct"`
	Evicted         int     `json:"evicted,omitempty"`
	Compactions     int     `json:"compactions,omitempty"`
	AnchorOmissions int     `json:"anchor_omissions,omitempty"`
	Level           string  `json:"level"`
	Cause           string  `json:"cause,omitempty"`
	Mitigation      string  `json:"mitigation,omitempty"`
	InputTokens     int     `json:"input_tokens"`
	InputBudget     int     `json:"input_budget"`
}

// CoincidentLoad records an Ops observed transition to "loaded" that overlapped
// a model_step span or run window without asserting causal cold-load duration.
type CoincidentLoad struct {
	Provider     string `json:"provider"`
	BackendModel string `json:"backend_model"`
	Configured   bool   `json:"configured"`
	At           string `json:"at"`
	Notice       string `json:"notice"`
}

// PressurePoint is one X/Y point on the Context Pressure & Prompt Cache chart.
type PressurePoint struct {
	Step           int      `json:"step"`
	OffsetMS       float64  `json:"offset_ms"`
	UsedPct        float64  `json:"used_pct"`
	Level          string   `json:"level"`
	InputTokens    int      `json:"input_tokens"`
	InputBudget    int      `json:"input_budget"`
	CachedRatio    *float64 `json:"cached_ratio"`
	CachedReported bool     `json:"cached_reported"`
	Mitigation     string   `json:"mitigation,omitempty"`
	Compactions    int      `json:"compactions,omitempty"`
}

// ReceiptLedger holds verified recent-window Mutation Receipts for the current
// workspace only (never attached to global Run Telemetry run IDs).
type ReceiptLedger struct {
	State              string         `json:"state"`
	KeyState           string         `json:"key_state"`
	KeyCode            string         `json:"key_code,omitempty"`
	WorkspaceHashShort string         `json:"workspace_hash_short,omitempty"`
	ScopeNotice        string         `json:"scope_notice"`
	WindowLimit        int            `json:"window_limit"`
	Truncated          bool           `json:"truncated"`
	Counts             ReceiptCounts  `json:"counts"`
	Receipts           []ReceiptEntry `json:"receipts"`
}

// ReceiptCounts aggregates receipts across the 5 explicit verification states.
type ReceiptCounts struct {
	Total                    int `json:"total"`
	VerifiedApplied          int `json:"verified_applied"`
	VerifiedIntentOnly       int `json:"verified_intent_only"`
	UnverifiedKeyUnavailable int `json:"unverified_key_unavailable"`
	UnverifiedKeyMismatch    int `json:"unverified_key_mismatch"`
	Invalid                  int `json:"invalid"`
}

// ReceiptEntry is a content-light mutation receipt projection. It intentionally
// omits MutationReceiptBody.Path, checkpoints.goal, and checkpoint_files.prior_content.
type ReceiptEntry struct {
	Sequence        int64  `json:"sequence"`
	MutationID      string `json:"mutation_id"`
	Timestamp       string `json:"timestamp"`
	Status          string `json:"status"`
	Operation       string `json:"operation"`
	UndoOf          string `json:"undo_of,omitempty"`
	AgentIDShort    string `json:"agent_id_short,omitempty"`
	BeforeHashShort string `json:"before_hash_short,omitempty"`
	AfterHashShort  string `json:"after_hash_short,omitempty"`
}

// RunsDisplay is the Go-composed presentation layer for the Runs tab.
type RunsDisplay struct {
	SummaryLine           string       `json:"summary_line"`
	TelemetryScopeNotice  string       `json:"telemetry_scope_notice"`
	ReceiptsScopeNotice   string       `json:"receipts_scope_notice"`
	TracesDisclosure      string       `json:"traces_disclosure"`
	ReceiptsAuditCommand  string       `json:"receipts_audit_command"`
	ReceiptsHeadline      string       `json:"receipts_headline"`
	ReceiptsTone          string       `json:"receipts_tone"`
	ReceiptsSummary       string       `json:"receipts_summary"`
	DefaultMarkdownReport string       `json:"default_markdown_report"`
	Runs                  []RunDisplay `json:"runs"`
}

// RunDisplay holds deterministic Go-composed summaries and Markdown for one run.
type RunDisplay struct {
	RunID           string `json:"run_id"`
	Headline        string `json:"headline"`
	Tone            string `json:"tone"`
	FindingText     string `json:"finding_text"`
	DurationText    string `json:"duration_text"`
	TokensText      string `json:"tokens_text"`
	CacheText       string `json:"cache_text"`
	TimingNotice    string `json:"timing_notice"`
	AskGolemCommand string `json:"ask_golem_command"`
	MarkdownReport  string `json:"markdown_report"`
}
