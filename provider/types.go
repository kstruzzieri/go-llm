// Package provider defines the provider-agnostic abstraction layer for LLM
// backends. It contains all shared types, interfaces, and capability flags
// that allow consumers to work with different model providers (Ollama, OpenAI,
// Anthropic, etc.) through a single unified API.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Capability bitmask
// ---------------------------------------------------------------------------

// Capability is a bitmask describing what a provider or model supports.
// Use bitwise OR to combine capabilities and the Has method to test them.
type Capability uint32

const (
	// CapChat indicates the provider supports multi-turn chat completions.
	CapChat Capability = 1 << iota
	// CapGenerate indicates the provider supports raw text generation.
	CapGenerate
	// CapInsert indicates the model supports native prompt+suffix insertion.
	CapInsert
	// CapEmbed indicates the provider supports embedding generation.
	CapEmbed
	// CapStream indicates the provider supports streaming responses.
	CapStream
	// CapToolCall indicates the provider supports tool/function calling.
	CapToolCall
	// CapThinking indicates the provider supports extended thinking mode.
	CapThinking
)

// capNames maps each single-bit capability to its string representation.
var capNames = []struct {
	bit  Capability
	name string
}{
	{CapChat, "chat"},
	{CapGenerate, "generate"},
	{CapInsert, "insert"},
	{CapEmbed, "embed"},
	{CapStream, "stream"},
	{CapToolCall, "tool_call"},
	{CapThinking, "thinking"},
}

// Has reports whether c includes every bit in flag.
func (c Capability) Has(flag Capability) bool {
	return c&flag == flag
}

// String returns a human-readable representation such as "chat|stream".
// When no bits are set it returns "none".
func (c Capability) String() string {
	if c == 0 {
		return "none"
	}
	var parts []string
	for _, cn := range capNames {
		if c.Has(cn.bit) {
			parts = append(parts, cn.name)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "|")
}

// Names returns the canonical capability tokens set in c, in String()'s
// order; nil when no bits are set. Derived from String so the two renderings
// can never drift apart.
func (c Capability) Names() []string {
	s := c.String()
	if s == "none" {
		return nil
	}
	return strings.Split(s, "|")
}

// ---------------------------------------------------------------------------
// ModelKey
// ---------------------------------------------------------------------------

// ModelKey uniquely identifies a model by its provider and model name.
type ModelKey struct {
	// Provider is the backend name (e.g. "ollama", "openai").
	Provider string
	// Model is the model identifier (e.g. "qwen3:8b", "gpt-4o").
	Model string
}

// String returns the key in "provider/model" format.
func (k ModelKey) String() string {
	return k.Provider + "/" + k.Model
}

// ---------------------------------------------------------------------------
// Provider interface
// ---------------------------------------------------------------------------

// Provider is the core abstraction for an LLM backend. Every provider must
// implement at minimum Name, Capabilities, Health, and Models. The generation
// methods (Chat, ChatStream, Generate, GenerateStream, Embed) may return
// an error if the corresponding capability is not supported.
type Provider interface {
	// Name returns the provider identifier (e.g. "ollama").
	Name() string

	// Capabilities returns the bitmask of features this provider supports.
	Capabilities() Capability

	// Health checks whether the provider backend is reachable and ready.
	Health(ctx context.Context) error

	// Models returns the list of models available from this provider. A nil
	// slice with a nil error means the response carried no listing at all (the
	// listing key was absent); a listing that is present but empty, or null, is a
	// non-nil empty slice. RefreshInventory treats the former as a failed listing
	// when it publishes.
	Models(ctx context.Context) ([]ModelInfo, error)

	// Chat sends a chat completion request and returns the full response.
	Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error)

	// ChatStream sends a chat completion request and invokes fn for each
	// partial response chunk. The final chunk has Done set to true.
	//
	// fn MUST be called serially in the calling goroutine, never from a
	// separately-spawned goroutine. RoutePlan.ExecuteChatStream wraps fn
	// with closure-captured attempt state that is mutated without
	// synchronization; a Provider that fans callbacks out to goroutines
	// would race against that state. Returning an error from fn must abort
	// the stream and propagate the error from ChatStream's return value.
	ChatStream(ctx context.Context, req ChatRequest, fn func(ChatResponse) error) error

	// Generate sends a raw text generation request and returns the response.
	Generate(ctx context.Context, req GenerateRequest) (*GenerateResponse, error)

	// GenerateStream sends a generation request and invokes fn for each
	// partial response chunk. The final chunk has Done set to true.
	//
	// The fn-invocation contract matches ChatStream's: serial, in the
	// calling goroutine, errors abort and propagate.
	GenerateStream(ctx context.Context, req GenerateRequest, fn func(GenerateResponse) error) error

	// Embed generates vector embeddings for the given input texts.
	Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error)
}

// ---------------------------------------------------------------------------
// Chat types
// ---------------------------------------------------------------------------

// ChatMessage represents a single message in a multi-turn conversation.
type ChatMessage struct {
	Role       string     `json:"role"` // system, user, assistant, tool
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // present when assistant invokes tools
	ToolName   string     `json:"tool_name,omitempty"`    // set when role="tool"
	ToolCallID string     `json:"tool_call_id,omitempty"` // correlates result with call
}

// Tool defines a tool the model may invoke during chat.
type Tool struct {
	Type     string       `json:"type"` // always "function"
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a callable function available to the model.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema
}

// ToolCall represents a tool invocation returned by the model.
type ToolCall struct {
	ID       string           `json:"id,omitempty"` // unique call ID
	Type     string           `json:"type"`         // "function"
	Function ToolCallFunction `json:"function"`
}

// HasObjectArguments reports whether the arguments form a complete JSON
// object. Adapters may preserve incomplete JSON as a quoted string.
func (c ToolCall) HasObjectArguments() bool {
	args := bytes.TrimSpace(c.Function.Arguments)
	return len(args) > 0 && args[0] == '{' && json.Valid(args)
}

// ToolCallFunction holds the name and parsed arguments of a tool call.
type ToolCallFunction struct {
	Index     int             `json:"index"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// ChatRequest is the provider-agnostic request for a chat completion.
//
// Provider, when non-empty, pins router selection to a specific provider
// *instance*. It is router selection metadata only: Router.Chat / ChatStream
// copy it into RoutingRequest.Provider and do NOT forward it to the
// concrete provider's execution call (the provider already knows its own
// identity by the time it is invoked). Empty preserves today's behavior and
// is omitted from JSON.
type ChatRequest struct {
	Model    string        `json:"model"`
	Provider string        `json:"provider,omitempty"`
	Messages []ChatMessage `json:"messages"`
	Options  ModelOptions  `json:"options,omitempty"`
	Tools    []Tool        `json:"tools,omitempty"`
	// ToolChoice forces the model's tool-use behavior (e.g. "required").
	// Currently honored by the openai-compat provider; empty omits the
	// field from the wire request.
	ToolChoice string `json:"tool_choice,omitempty"`
	Stream     bool   `json:"stream"`
	// ParseThinkMode optionally overrides the provider instance's parser mode
	// for this request. Router-filled from the selected ModelProfile; direct
	// provider callers can leave it nil to use the provider default.
	ParseThinkMode *ThinkMode `json:"-"`
	// ParseThinkTags optionally overrides the provider instance's parser tags
	// for this request. nil uses the provider default tags.
	ParseThinkTags *ThinkTags `json:"-"`
	// SessionID is a stable per-conversation identifier. The openai-compat
	// provider sends it in the form its cache affinity mode selects
	// (openaicompat.WithCacheAffinity): raw as the x-opencode-session header
	// to OpenCode, as a keyed hash to OpenAI and OpenRouter, and not at all to
	// other hosts. Empty sends no session metadata. Leading or trailing spaces
	// and tabs are rejected because HTTP would trim them and change the ID.
	SessionID string `json:"-"`
}

// ChatResponse is the provider-agnostic response from a chat completion.
type ChatResponse struct {
	Model     string     `json:"model"`
	Provider  string     `json:"provider"`
	Content   string     `json:"content"`
	Thinking  string     `json:"thinking,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	Done      bool       `json:"done"`
	Partial   bool       `json:"partial,omitempty"`
	// FinishReason maps finish_reason or done_reason to a known reason or
	// "unknown". Empty when unreported or on a cancelled partial. Use Finish
	// to distinguish those cases from a reported but unknown reason.
	FinishReason string        `json:"finish_reason,omitempty"`
	Usage        Usage         `json:"usage,omitempty"`
	Latency      LatencyInfo   `json:"latency,omitempty"`
	RouteOutcome *RouteOutcome `json:"route_outcome,omitempty"`
}

// ---------------------------------------------------------------------------
// Generate types
// ---------------------------------------------------------------------------

// GenerateRequest is the provider-agnostic request for raw text generation.
//
// Provider, when non-empty, pins router selection to a specific provider
// *instance*. Router selection metadata only — see ChatRequest.Provider for
// the contract; behavior is identical for Generate / GenerateStream.
type GenerateRequest struct {
	Model    string       `json:"model"`
	Provider string       `json:"provider,omitempty"`
	Prompt   string       `json:"prompt"`
	System   string       `json:"system,omitempty"`
	Suffix   string       `json:"suffix,omitempty"` // presence triggers FIM mode
	Options  ModelOptions `json:"options,omitempty"`
	Stream   bool         `json:"stream"`
}

// GenerateResponse is the provider-agnostic response from text generation.
type GenerateResponse struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Response string `json:"response"`
	Done     bool   `json:"done"`
	Partial  bool   `json:"partial,omitempty"`
	// FinishReason has the same mapping as ChatResponse.FinishReason.
	// Use Finish for the classification and reporting flag.
	FinishReason string                `json:"finish_reason,omitempty"`
	Usage        Usage                 `json:"usage,omitempty"`
	Latency      LatencyInfo           `json:"latency,omitempty"`
	Confidence   *CompletionConfidence `json:"confidence,omitempty"`
	RouteOutcome *RouteOutcome         `json:"route_outcome,omitempty"`
}

// ---------------------------------------------------------------------------
// Embed types
// ---------------------------------------------------------------------------

// EmbedRequest is the provider-agnostic request for embedding generation.
//
// Provider, when non-empty, pins router selection to a specific provider
// *instance*. Router selection metadata only — see ChatRequest.Provider.
type EmbedRequest struct {
	Model    string   `json:"model"`
	Provider string   `json:"provider,omitempty"`
	Input    []string `json:"input"`
}

// EmbedResponse is the provider-agnostic response from embedding generation.
type EmbedResponse struct {
	Model        string        `json:"model"`
	Provider     string        `json:"provider"`
	Embeddings   [][]float64   `json:"embeddings"`
	Usage        Usage         `json:"usage,omitempty"`
	RouteOutcome *RouteOutcome `json:"route_outcome,omitempty"`
}

// ---------------------------------------------------------------------------
// Model configuration
// ---------------------------------------------------------------------------

// ModelOptions controls generation parameters. Pointer fields are optional;
// nil means "use the provider's default". Use the Ptr helper to set values.
// New reference-bearing fields require updates to Clone and its isolation tests.
type ModelOptions struct {
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"top_p,omitempty"`
	TopK          *int     `json:"top_k,omitempty"`
	NumPredict    int      `json:"num_predict,omitempty"`
	NumCtx        int      `json:"num_ctx,omitempty"`
	Stop          []string `json:"stop,omitempty"`
	RepeatPenalty *float64 `json:"repeat_penalty,omitempty"`
	Think         *bool    `json:"think,omitempty"` // only used when ThinkMode is ThinkToggle
	// ThinkEffort is an optional reasoning-effort hint: "low", "medium", or
	// "high". Empty means no hint. A non-empty effort with Think == nil
	// implies thinking on. Providers ignore it when Think is explicitly
	// false. Values are not validated here; the CLI boundary validates and
	// openai-compat servers reject unknown efforts themselves.
	ThinkEffort string `json:"think_effort,omitempty"`
}

// Clone returns an independent copy of the options.
func (o ModelOptions) Clone() ModelOptions {
	if o.Temperature != nil {
		o.Temperature = Ptr(*o.Temperature)
	}
	if o.TopP != nil {
		o.TopP = Ptr(*o.TopP)
	}
	if o.TopK != nil {
		o.TopK = Ptr(*o.TopK)
	}
	if o.RepeatPenalty != nil {
		o.RepeatPenalty = Ptr(*o.RepeatPenalty)
	}
	if o.Think != nil {
		o.Think = Ptr(*o.Think)
	}
	o.Stop = slices.Clone(o.Stop)
	return o
}

// SamplingDefaults contains the generation values that may be filled when a
// request leaves the matching ModelOptions field unset.
type SamplingDefaults struct {
	Temperature *float64
	TopP        *float64
	TopK        *int
}

// ModelInfo holds metadata about a model available from a provider.
type ModelInfo struct {
	Name          string   `json:"name"`
	Family        string   `json:"family,omitempty"`
	ParameterSize string   `json:"parameter_size,omitempty"`
	QuantLevel    string   `json:"quantization_level,omitempty"`
	Template      string   `json:"template,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	Digest        string   `json:"digest,omitempty"`
	OwnedBy       string   `json:"owned_by,omitempty"` // OpenAI-compat owned_by; empty when not reported
}

// ---------------------------------------------------------------------------
// Usage and latency
// ---------------------------------------------------------------------------

// Usage reports token consumption for a request.
//
// ReasoningTokens is the count of tokens a reasoning model spent on its
// (discarded) chain-of-thought, when the backend reports it. The Ollama path
// folds reasoning into CompletionTokens and leaves this zero; OpenAI-compatible
// backends that emit usage.completion_tokens_details.reasoning_tokens populate
// it so downstream consumers can isolate thinking-token cost.
//
// ReasoningTokensReported is true when the backend explicitly reported the
// reasoning-token field. It distinguishes a measured zero from a backend that
// does not report isolated reasoning tokens.
//
// CachedPromptTokens is the part of PromptTokens served from the backend's
// prompt cache, and CacheWriteTokens is the part written to it, when the
// backend reports them. PromptTokens includes cached tokens; the Reported
// flags distinguish a measured zero from a backend that does not report.
type Usage struct {
	PromptTokens               int  `json:"prompt_tokens"`
	CompletionTokens           int  `json:"completion_tokens"`
	TotalTokens                int  `json:"total_tokens"`
	ReasoningTokens            int  `json:"reasoning_tokens,omitempty"`
	ReasoningTokensReported    bool `json:"reasoning_tokens_reported,omitempty"`
	CachedPromptTokens         int  `json:"cached_prompt_tokens,omitempty"`
	CachedPromptTokensReported bool `json:"cached_prompt_tokens_reported,omitempty"`
	CacheWriteTokens           int  `json:"cache_write_tokens,omitempty"`
	CacheWriteTokensReported   bool `json:"cache_write_tokens_reported,omitempty"`
}

// LatencyInfo captures timing breakdowns from the provider backend.
type LatencyInfo struct {
	LoadDuration       time.Duration `json:"load_duration"`
	PromptEvalDuration time.Duration `json:"prompt_eval_duration"`
	GenerationDuration time.Duration `json:"generation_duration"`
}

// ---------------------------------------------------------------------------
// Thinking / extended reasoning
// ---------------------------------------------------------------------------

// ThinkMode controls whether the model uses extended thinking (chain-of-thought).
type ThinkMode int

const (
	// ThinkNone disables thinking entirely.
	ThinkNone ThinkMode = iota
	// ThinkAlways forces thinking on every request.
	ThinkAlways
	// ThinkToggle lets the caller explicitly enable/disable per request.
	ThinkToggle
	// ThinkAuto lets the provider decide based on query complexity.
	ThinkAuto
)

// String returns the human-readable name of the think mode.
func (m ThinkMode) String() string {
	switch m {
	case ThinkNone:
		return "none"
	case ThinkAlways:
		return "always"
	case ThinkToggle:
		return "toggle"
	case ThinkAuto:
		return "auto"
	default:
		return "unknown"
	}
}

// ParseThinkModeStrict parses a user-supplied think-mode string. Unlike the
// catalog's lenient parser (trusted embedded data, defaults to none), user
// config fails loud on unknown values.
func ParseThinkModeStrict(s string) (ThinkMode, error) {
	switch strings.ToLower(s) {
	case "none":
		return ThinkNone, nil
	case "always":
		return ThinkAlways, nil
	case "toggle":
		return ThinkToggle, nil
	case "auto":
		return ThinkAuto, nil
	default:
		return ThinkNone, fmt.Errorf("unknown think_mode %q (want none, always, toggle, or auto)", s)
	}
}

// ThinkTags defines the delimiters used to wrap thinking blocks in model output.
type ThinkTags struct {
	Open  string
	Close string
}

// DefaultThinkTags returns the standard thinking delimiters used by most models.
func DefaultThinkTags() ThinkTags {
	return ThinkTags{Open: "<think>", Close: "</think>"}
}

// ThinkBudgetAction specifies what to do when a thinking budget is exceeded.
type ThinkBudgetAction int

const (
	// ThinkBudgetSkip silently omits the thinking content when the budget is exceeded.
	ThinkBudgetSkip ThinkBudgetAction = iota
	// ThinkBudgetCancel cancels the entire request when the budget is exceeded.
	ThinkBudgetCancel
)

// ThinkBudget constrains the resources spent on extended thinking.
type ThinkBudget struct {
	MaxTokens  int               `json:"max_tokens,omitempty"`
	MaxTime    time.Duration     `json:"max_time,omitempty"`
	OnExceeded ThinkBudgetAction `json:"on_exceeded,omitempty"`
}

// ThinkMetrics captures statistics about a thinking/reasoning response.
type ThinkMetrics struct {
	ThinkingTokens int           `json:"thinking_tokens"`
	ContentTokens  int           `json:"content_tokens"`
	ThinkRatio     float64       `json:"think_ratio"`
	ThinkDuration  time.Duration `json:"think_duration"`
}

// ---------------------------------------------------------------------------
// FIM (Fill-in-the-Middle)
// ---------------------------------------------------------------------------

// FIMConfig holds local completion policy for Fill-in-the-Middle requests.
// StopTokens and PrefixBudgetPct remain active. Prefix/Suffix/Middle are
// deprecated compatibility fields from the old client-side prompt assembly path.
type FIMConfig struct {
	Prefix          string   `json:"prefix,omitempty"` // Deprecated: native insert uses the model template.
	Suffix          string   `json:"suffix,omitempty"` // Deprecated: native insert uses the model template.
	Middle          string   `json:"middle,omitempty"` // Deprecated: native insert uses the model template.
	StopTokens      []string `json:"stop_tokens,omitempty"`
	PrefixBudgetPct int      `json:"prefix_budget_pct,omitempty"`
}

// Validate checks that stop tokens are non-empty and PrefixBudgetPct is within
// a valid range when set. Token marker fields are ignored.
func (c *FIMConfig) Validate() error {
	for i, tok := range c.StopTokens {
		if tok == "" {
			return fmt.Errorf("fim: stop_tokens[%d] is empty", i)
		}
	}
	if c.PrefixBudgetPct != 0 && (c.PrefixBudgetPct < 1 || c.PrefixBudgetPct > 99) {
		return fmt.Errorf("fim: prefix_budget_pct must be 1-99, got %d", c.PrefixBudgetPct)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Completion confidence
// ---------------------------------------------------------------------------

// CompletionConfidence scores how confident the model is in a generation result.
type CompletionConfidence struct {
	Score      float64 `json:"score"`
	AvgLogProb float64 `json:"avg_log_prob"`
	MinLogProb float64 `json:"min_log_prob"`
	DropOffIdx int     `json:"drop_off_idx"`
}

// ---------------------------------------------------------------------------
// Route outcome
// ---------------------------------------------------------------------------

// AttemptStatus encodes the outcome of a single execution attempt within a
// RoutePlan. AttemptStatusUnknown (the zero value) signals "no information"
// and is treated by the RoutingFeedback seam as a no-op rather than as a
// failure. AttemptStatus values out of range serialize as "unknown" but are
// rejected by the seam's validation.
//
// JSON decoding reads the tags MarshalJSON writes. An unrecognized tag (for
// example one written by a newer version) decodes as AttemptStatusUnknown. A
// non-string value is an error, a change from earlier readers, which accepted
// a number. null leaves the value unchanged.
type AttemptStatus int

const (
	AttemptStatusUnknown   AttemptStatus = iota // zero value: no info; skipped by feedback seam
	AttemptStatusSucceeded                      // attempt completed without error
	AttemptStatusFailed                         // attempt failed; see RouteAttempt.ErrorClass
)

// String returns the lowercase tag for this status. Out-of-range values
// stringify as "unknown" so accidental logging is harmless; seam-level
// validation still rejects them.
func (s AttemptStatus) String() string {
	switch s {
	case AttemptStatusSucceeded:
		return "succeeded"
	case AttemptStatusFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// MarshalJSON encodes AttemptStatus as its String() tag for human-readable
// diagnostics in serialized RouteOutcome.Attempts.
func (s AttemptStatus) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// UnmarshalJSON decodes the tags MarshalJSON writes. Tags are matched exactly;
// any other string decodes as AttemptStatusUnknown, a non-string is an error,
// and null leaves *s unchanged.
func (s *AttemptStatus) UnmarshalJSON(b []byte) error {
	if string(bytes.Trim(b, " \t\r\n")) == "null" {
		return nil
	}
	var tag string
	if err := json.Unmarshal(b, &tag); err != nil {
		return fmt.Errorf("provider: attempt status: %w", err)
	}
	switch tag {
	case AttemptStatusSucceeded.String():
		*s = AttemptStatusSucceeded
	case AttemptStatusFailed.String():
		*s = AttemptStatusFailed
	default:
		*s = AttemptStatusUnknown
	}
	return nil
}

// RouteAttempt records one execution attempt against a specific
// provider/model. PR2's RoutePlan.handleResult populates these per attempt;
// PR1 only declares the type.
type RouteAttempt struct {
	Key        ModelKey      `json:"key"`
	Status     AttemptStatus `json:"status"`
	LatencyMs  int64         `json:"latency_ms,omitempty"`
	ErrorClass string        `json:"error_class,omitempty"`
}

// ScoreBreakdown exposes the routing-feedback scoring inputs that fed into
// the Router's candidate selection decision. Populated on RouteOutcome
// only when feedback scoring is in Shadow or Enforce mode at the time
// the plan was built; nil on Off mode.
//
// The breakdown describes the *planned/root* winning candidate. It is
// NOT rewritten when execution falls back to a sibling — use Attempts
// and ActualModel for the execution trace. Read-time snapshot only: the
// FeedbackScore, FeedbackAdjustedScore, sample counts, and UpdatedAt
// reflect the store state at plan-build, not at attempt completion.
//
// Note on JSON tags: numeric and time fields do NOT use omitempty —
// a zero score, count, or updated_at is meaningful (e.g., FeedbackScore
// = 0.0 means "perfectly bad"; FeedbackSampleCount = 0 means "no
// samples yet"). The pointer field on RouteOutcome already controls
// whether the breakdown appears in JSON at all.
type ScoreBreakdown struct {
	// FeedbackMode is the operator-facing label for the FeedbackScoringMode
	// in effect when the plan was built. Equals FeedbackScoringMode.String()
	// for one of the three mode constants ("off", "shadow", "enforce").
	FeedbackMode string `json:"feedback_mode"`

	// FeedbackSnapshotStatus reports why the snapshot was active or
	// inactive. Stable closed set — compare against the
	// FeedbackSnapshotStatus* string constants below. Lets operators
	// distinguish a configuration issue from a transient store failure
	// without parsing logs.
	FeedbackSnapshotStatus string `json:"feedback_snapshot_status"`

	// FeedbackApplied reports whether feedback participated in route
	// selection for the *winning planned candidate*. True iff mode ==
	// "enforce" AND the snapshot was active AND the candidate's key was
	// in the snapshot. False with mode == "enforce" + snapshot active
	// means the winning candidate's key was absent from the snapshot
	// (cross-check via FeedbackSampleCount == 0).
	FeedbackApplied bool `json:"feedback_applied"`

	// FeedbackScore is the Aggregate.Score observed at plan-build,
	// sanitized to a finite [0,1] value before crossing the JSON boundary.
	// Zero when feedback was inactive for this candidate (or when the
	// sanitized raw score really is 0.0). Disambiguate via
	// FeedbackSnapshotStatus and FeedbackSampleCount.
	FeedbackScore float64 `json:"feedback_score"`

	// FeedbackAdjustedScore is the value actually fed into weighted
	// scoring after confidence gating: 0.5 when below the sample floor,
	// otherwise shrunk toward 0.5 by the package's prior weight.
	FeedbackAdjustedScore float64 `json:"feedback_adjusted_score"`

	// FeedbackSampleCount is the total sample count from the snapshot.
	FeedbackSampleCount int `json:"feedback_sample_count"`

	// FeedbackScoredCount is the score-bearing subset of SampleCount.
	FeedbackScoredCount int `json:"feedback_scored_count"`

	// FeedbackUpdatedAt is the most recent signal timestamp in the
	// aggregate, or nil when feedback was inactive for this candidate.
	// Pointer + omitempty so JSON omits the field entirely rather than
	// emitting Go's zero time ("0001-01-01T00:00:00Z"), which an
	// operator dashboard might confuse with a real timestamp.
	FeedbackUpdatedAt *time.Time `json:"feedback_updated_at,omitempty"`

	// ScoreWithoutFeedback and ScoreWithFeedback are the two weighted
	// scores computed once per candidate. ScoreWithoutFeedback preserves
	// the pre-PR3 neutral feedbackScore=0.5 denominator; it does not remove
	// the feedback weight from normalization. Off mode selects using
	// ScoreWithoutFeedback; Shadow mode selects using ScoreWithoutFeedback
	// but still computes ScoreWithFeedback for the delta; Enforce mode
	// selects using ScoreWithFeedback when feedback is active. Both are
	// always populated so operators can inspect the delta without re-running
	// scoring. When the snapshot fail-opens
	// (FeedbackSnapshotStatus == "read_error"), the two scores are equal
	// because ScoreWithFeedback also uses the neutral baseline.
	ScoreWithoutFeedback float64 `json:"score_without_feedback"`
	ScoreWithFeedback    float64 `json:"score_with_feedback"`
}

// FeedbackSnapshotStatus* are the stable string values that
// ScoreBreakdown.FeedbackSnapshotStatus can hold. Exported as plain
// string constants (no new public type) so JSON consumers and
// downstream parsers can compare against a named contract instead of
// hardcoding literals.
const (
	// FeedbackSnapshotStatusOff indicates the FeedbackScoringMode was
	// FeedbackScoringOff at plan-build — no feedback reads, no breakdown.
	// (Note: in Off mode the public ScoreBreakdown is nil entirely;
	// this value is supplied only to operators reading the unexported
	// snapshot status, e.g., via test fixtures.)
	FeedbackSnapshotStatusOff = "off"
	// FeedbackSnapshotStatusNoStore indicates Shadow/Enforce mode but
	// no RoutingFeedback was configured (WithRoutingFeedback never
	// called, or called with nil).
	FeedbackSnapshotStatusNoStore = "no_store"
	// FeedbackSnapshotStatusEmptyUseCase indicates the route had an
	// empty RoutingRequest.UseCase, which cannot form a FeedbackKey.
	FeedbackSnapshotStatusEmptyUseCase = "empty_use_case"
	// FeedbackSnapshotStatusReadError indicates the store returned a
	// non-nil error during snapshot construction (or extension during
	// chain routing); fail-open disabled feedback for the entire route.
	FeedbackSnapshotStatusReadError = "read_error"
	// FeedbackSnapshotStatusActive indicates the snapshot read every
	// requested candidate key successfully and feedback was in effect
	// for the route.
	FeedbackSnapshotStatusActive = "active"
)

// RouteOutcome captures the Router's decision metadata for a request.
// Provider responses copy a pointer to a RouteOutcome onto Chat/Generate/
// Embed responses so callers can observe planned vs actual model, sticky
// state, score, fallback usage, the per-attempt trace, and a route-scoped
// correlation ID.
type RouteOutcome struct {
	// PlannedModel is the model the Router selected at plan time. Stable
	// across the request: never updated by fallback execution.
	PlannedModel ModelKey `json:"planned_model"`

	// ActualModel is the model whose response served the request — the
	// last attempt's key when it succeeded. When no attempt succeeded
	// (every provider in the chain failed, was cancelled, or the request
	// errored before any provider call), ActualModel equals PlannedModel
	// as a defensive default; consumers should consult Attempts to learn
	// what actually happened. Pre-PR2 semantics derived this field from
	// FallbacksUsed alone, which produced inconsistent values between
	// non-streaming and streaming Execute methods; PR2 derives it from
	// the per-attempt trace for consistency.
	ActualModel ModelKey `json:"actual_model"`

	// FallbacksUsed counts the fallbacks promoted to "selected" before
	// success. 0 means the primary served (or every attempt failed); 1
	// means Fallbacks[0] served, and so on. Use len(Attempts) - 1 to
	// learn how many fallbacks were tried (vs. how many served).
	FallbacksUsed int `json:"fallbacks_used"`

	WasSticky bool    `json:"was_sticky"`
	Score     float64 `json:"score"`
	Reason    string  `json:"reason"`

	// UseCase is the RoutingRequest.UseCase that asked for this route (#476).
	// Provenance only: never load-bearing for routing.
	//
	// This is the REQUESTED key, which is what identifies the phase that
	// produced a route. Which use-case key actually SUPPLIED the role is
	// config-layer knowledge (Config.RoleForUseCase walks a fallback table);
	// the Router does not know about that table and must not learn, so the
	// resolved-via hop is deliberately absent here.
	//
	// omitempty keeps outcomes that carry no use case byte-identical to their
	// pre-#476 JSON shape.
	UseCase string `json:"use_case,omitempty"`

	// Attempts is the ordered list of execution attempts (primary first).
	// Nil/empty pre-PR2 because nothing populates it yet; the
	// RoutingFeedback seam treats nil as "no per-attempt data" and is a
	// no-op. Post-PR2, len(Attempts) >= 1 on every executed plan.
	Attempts []RouteAttempt `json:"attempts,omitempty"`

	// RouteID is an opaque correlation ID generated at plan execution. The
	// RoutingFeedback seam copies it into FeedbackSignal.RouteID; the
	// future /v1/completions/feedback endpoint may attach a distinct
	// client-visible CompletionID without conflating the two.
	RouteID string `json:"route_id,omitempty"`

	// ScoreBreakdown carries the routing-feedback scoring inputs that
	// fed into plan-build's candidate selection. Non-nil only in
	// Shadow / Enforce modes. See ScoreBreakdown's docs for read-time
	// semantics.
	ScoreBreakdown *ScoreBreakdown `json:"score_breakdown,omitempty"`

	// SelfReview reports whether the model that served the request (or the
	// planned model when no attempt succeeded) matched an authoring model in
	// RoutingRequest.AuthorModels (#847).
	SelfReview bool `json:"self_review,omitempty"`
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// Ptr returns a pointer to v. It is a convenience for setting optional pointer
// fields in ModelOptions and similar structs.
func Ptr[T any](v T) *T {
	return &v
}

// estimateTokens provides a rough token count estimate using the len/4 heuristic.
// This is intentionally imprecise and suitable only for budget estimation.
func estimateTokens(s string) int {
	n := len(s) / 4
	if n == 0 && len(s) > 0 {
		return 1
	}
	return n
}
