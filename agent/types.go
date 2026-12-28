package agent

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/provider"
)

// Tunable defaults. All are overridable via Request fields where exposed.
const (
	defaultMaxSteps     = 16
	defaultToolTimeout  = 30 * time.Second
	defaultOutputCap    = 64 * 1024 // bytes of tool output fed back to the model
	defaultToolErrorCap = 3         // consecutive tool errors / repeats before stop
)

// ErrContextExhausted is returned when the must-fit reservations alone exceed
// the input budget: the pinned segment (system + goal + tool schemas), or — under
// mixed assembly — the durable summary or an unresolved tool chain, none of
// which is droppable. The runtime never silently truncates the goal; selecting a
// bigger-context model is the provider's job.
var ErrContextExhausted = errors.New("agent: context exhausted (pinned segment exceeds budget)")

// StopReason explains why Run returned. A non-Completed reason is still a
// successful (non-error) return; the caller inspects Result.
type StopReason int

const (
	Completed StopReason = iota
	StepCapReached
	BudgetReached
	ToolErrorCapReached
	RepeatLimitReached
	Truncated
	UsageLimitReached
)

func (s StopReason) String() string {
	switch s {
	case Completed:
		return "completed"
	case StepCapReached:
		return "step_cap_reached"
	case BudgetReached:
		return "budget_reached"
	case ToolErrorCapReached:
		return "tool_error_cap_reached"
	case RepeatLimitReached:
		return "repeat_limit_reached"
	case Truncated:
		return "truncated"
	case UsageLimitReached:
		return "usage_limit_reached"
	default:
		return "unknown"
	}
}

// Budget holds run-level token caps the consumer sets. InputCeiling is the
// authoritative per-turn input ceiling (the concrete model is unknown until the
// router selects one). Zero falls back to DefaultInputCeiling. Nested Runs
// intersect input and generation capacities with their enclosing Run.
type Budget struct {
	InputCeiling int
	// OutputReserve reserves room for the model's answer. It is forwarded to the
	// model request as Options.NumPredict when > 0 (capping generation) and is
	// also subtracted from the per-turn input ceiling during assembly.
	OutputReserve int
	// TotalTokens bounds logical admission credits for this Run and descendants.
	// Zero adds no local cap; finite ancestor allowances still apply. Each Chat
	// reserves its assembled prompt estimate plus a fixed generation cap before
	// execution. Unknown or failed usage retains that reservation. Provider
	// overruns are charged, so this is not an exact billing-token guarantee.
	TotalTokens int
	// Pressure tunes the warn/watch/critical bands classified during assembly.
	// The zero value normalizes to conservative defaults. #63.
	Pressure PressureThresholds
}

// ToolInvocationLimit is a zero-value-disabled per-Run tool cap.
// ponytail: one named limit covers dispatch; use a collection only when another
// tool needs an independent per-Run cap.
type ToolInvocationLimit struct {
	Tool string
	Max  int
}

// Request is the unit of work handed to Run.
type Request struct {
	Goal string
	// System is the caller's application prompt. Run appends
	// ToolTrustContract and any interceptor addenda after it (#430), so the
	// effective system prompt the model receives is longer than this text.
	System         string
	HistorySummary string
	History        []provider.ChatMessage // prior non-system turns; runtime marks every entry Elastic
	Tools          []Tool
	MaxSteps       int // 0 => defaultMaxSteps
	Budget         Budget
	Approver       Approver // nil => fail-safe (auto Read, deny Write/Exec)
	// Options carries per-run model options (think controls, temperature,
	// ...) applied to every model call in the run. Zero value keeps provider
	// defaults when no finite total applies. Budget.OutputReserve overrides NumPredict;
	// when OutputReserve is zero, a directly-set NumPredict also seeds the
	// router's ExpectedOutput hint. A finite total allowance supplies the fixed
	// provider.DefaultExpectedOutput("chat") cap when neither setting is positive.
	Options provider.ModelOptions
	// SessionID is a stable per-conversation identifier forwarded to every
	// model call in the run as provider.ChatRequest.SessionID. Callers that
	// keep threads (the golem runtime passes its thread id) get consistent
	// upstream routing and prompt caching; empty preserves prior behavior.
	SessionID string
	// Advisory is an optional host-attributed external judgment for this goal
	// (#382). It is projected onto the wire copy of the goal message only:
	// State, Result.Messages, history and summaries never carry it.
	Advisory *Advisory
	// SystemKeys are the fence keys System frames untrusted text under, such
	// as the promptfence id of a caller-rendered snapshot. Each must be 12 or
	// more characters of [A-Z2-7], and distinct keys cannot contain one
	// another. Run treats each like a tool result's key:
	// when the run's text (history, its summary, the goal and Advisory
	// included) exposes one, every occurrence of it in System is replaced by
	// a fresh key before the next render. Result.SystemKeys reports the keys System ended under.
	SystemKeys []string
	// PriorExposure is the conversation's exposure record from earlier runs.
	// Nil with no History and no HistorySummary is a clean start; nil with
	// either, or a record that is not Recorded, reads as Unknown ("history").
	PriorExposure *Exposure
	// ForeignExposure names outside content already included in this goal.
	// It is a short, content-free label, recorded after prior history and
	// before the first approval decision. Empty adds no exposure.
	ForeignExposure string
	// StrictApproval suspends reusable approvals while the conversation is
	// exposed (#584): every call that needs approval goes to a fresh, one-time
	// approval through FreshApprover, and calls that would skip approval are
	// raised to it, except plain Read and the tools named in StrictExempt. A
	// nested Run on this run's context is strict too, whatever its own value.
	// False, with no strict parent, leaves every approval path unchanged.
	StrictApproval bool
	// StrictExempt names the tools that keep ApprovalNever while approvals
	// are suspended. It applies to this run only: a nested Run does not
	// inherit it. A name left out fails closed.
	StrictExempt []string
	// RecoverThinkingOnlyAnswer gives a run whose final step returns no tool
	// calls, blank content and non-blank reasoning (the collected
	// Response.Thinking) one more step, if one is left, to state its answer
	// (#767). That step offers no tools, and its request alone ends with a
	// fixed placeholder assistant turn and a fixed user nudge. The tail is transient:
	// State, Result.Messages and history never carry it, and it is priced
	// into the step's input like any prompt text. Reasoning that a
	// ModelCaller only streams, without returning it in Response.Thinking, is
	// not recovered. A nested Run does not inherit it. When the reasoning
	// step reports a routed provider and model (RouteOutcome.ActualModel), the
	// follow-up stamps ChatRequest.Provider and ChatRequest.Model so
	// router-backed callers pin it strictly to that model instead of routing
	// to another model in a preferred chain (#832); if that pinned model is
	// unavailable, Run finishes cleanly with an empty Answer and the reasoning
	// step's StopReason rather than falling back to a model that never saw the
	// reasoning, while caller cancellation, observer errors, and policy or auth
	// refusals still return.
	RecoverThinkingOnlyAnswer bool
	// SoftLandOnStepCap gives a run that reaches MaxSteps without a final
	// answer one bounded tool-free wrap-up call to summarize progress,
	// verification, and remaining blockers or next steps (#947). That call
	// offers no tools, drops any tool calls the model emits, and appends a
	// transient wire-only wrap-up user prompt (never kept in State or
	// Result.Messages, priced into the wrap-up step's input). StopReason stays
	// StepCapReached even when the wrap-up produces a summary or ends on
	// finish_reason "length". If the wrap-up does not fit the input budget or
	// token budget, the run ends cleanly at StepCapReached with an empty
	// Answer. A nested Run does not inherit it.
	//
	// When OnStepCap is also set, OnStepCap decides at each step cap whether
	// to continue (+N steps), summarize (soft land), or stop without an extra
	// model call.
	SoftLandOnStepCap bool
	// OnStepCap, when non-nil, is called whenever the run reaches its step cap
	// without emitting a final answer (#947). Returning StepCapContinue with a
	// positive ExtraSteps extends the run's step budget in place without losing
	// state or tool history; StepCapSummarize runs the tool-free soft-landing
	// wrap-up call; StepCapStop ends immediately with StepCapReached and no
	// extra model call. Returning an error aborts the run with that error. A
	// nested Run does not inherit it.
	OnStepCap func(context.Context, StepCapEvent) (StepCapDecision, error)
	// OnBeforeNextCall, when non-nil, is invoked after tool execution finishes
	// and before the next model call is issued (#946). Returning
	// BeforeNextCallStop ends the run cleanly with StopReason
	// UsageLimitReached and no further model call. Returning an error aborts
	// the run with that error. A nested Run does not inherit it.
	OnBeforeNextCall func(context.Context, BeforeNextCallEvent) (BeforeNextCallDecision, error)
}

// StepCapAction is the decision returned by Request.OnStepCap when a run
// reaches its step limit without producing a final answer (#947).
type StepCapAction int

const (
	// StepCapStop ends the run immediately with StopReason StepCapReached and
	// no wrap-up model call.
	StepCapStop StepCapAction = iota
	// StepCapSummarize runs one bounded tool-free wrap-up synthesis call and
	// still finishes with StopReason StepCapReached.
	StepCapSummarize
	// StepCapContinue extends the current run's step cap by ExtraSteps (> 0)
	// and resumes the loop without losing state or tool history.
	StepCapContinue
)

// StepCapDecision is returned by Request.OnStepCap (#947).
type StepCapDecision struct {
	Action StepCapAction
	// ExtraSteps is the positive number of additional steps to grant when
	// Action == StepCapContinue. Non-positive values are treated as StepCapStop.
	ExtraSteps int
}

// StepCapEvent describes the step cap reached before finalizing or extending
// a run (#947).
type StepCapEvent struct {
	StepsUsed int
	MaxSteps  int
}

// BeforeNextCallAction chooses how the orchestrator proceeds when
// Request.OnBeforeNextCall fires after tool execution and before the next
// model call (#946).
type BeforeNextCallAction int

const (
	// BeforeNextCallContinue proceeds with the next model call.
	BeforeNextCallContinue BeforeNextCallAction = iota
	// BeforeNextCallStop ends the run immediately with StopReason
	// UsageLimitReached and no further model call.
	BeforeNextCallStop
)

// BeforeNextCallEvent carries a live, read-only usage snapshot gathered after
// tool execution and before the next model call (#946).
type BeforeNextCallEvent struct {
	// StepsUsed is the number of completed model steps so far in this run.
	StepsUsed int
	// Steps is a read-only copy of completed parent step records so callers
	// can compute per-model usage and reliable priced cost.
	Steps []StepRecord
	// DescendantUsage is a mutex-protected live snapshot of descendant token
	// usage (for example dispatch children), or nil when none was recorded.
	DescendantUsage *provider.Usage
}

// BeforeNextCallDecision is returned by Request.OnBeforeNextCall (#946).
type BeforeNextCallDecision struct {
	Action BeforeNextCallAction
}

// Segment tags a message as always-present (Pinned) or compactable (Elastic).
type Segment int

const (
	Elastic Segment = iota
	Pinned
)

// Message wraps a provider chat message with runtime-only metadata.
type Message struct {
	provider.ChatMessage
	Segment Segment
	Attrib  *RetrievalAttribution
	// Context and OutputCap are runtime-only assembly metadata — never
	// provider-visible, and unlike Segment/Attrib also excluded from JSON so
	// they are never persisted. Context is the deep-copied structured payload
	// of a tool-result anchor; OutputCap is the normalized Effect.OutputCap the
	// anchor was dispatched under (mixed assembly enforces the same byte
	// boundary capOutput enforces on fallback Content); 0 for anchors that
	// never resolved an effect (unknown tool, malformed arguments, plan
	// failure — all three return before prepareCall normalizes).
	Context   *ContextSet `json:"-"`
	OutputCap int         `json:"-"`
	// fence is the key a role "tool" message is framed under on the wire
	// (#430), minted once by mintFenceKeys and reused on every later render
	// so earlier request bytes never change. Runtime-only: unexported, so it
	// is never serialized and is not readable outside the package except by
	// reflection. Zero means unkeyed.
	fence promptfence.Fence
	// idx is the message's canonical State.Messages index plus one, set only
	// on the assembly-input copies a low-water Run builds (visibleState), so
	// the Run can tell which messages a compacting step dropped. Zero means
	// untagged. Runtime-only like fence: canonical State never carries it.
	idx int
}

// State is the canonical transcript the Orchestrator owns.
type State struct {
	System         string
	DurableSummary string
	Messages       []Message
	// systemKeys are the keys System frames untrusted text under
	// (Request.SystemKeys), rotated in place by refreshFenceKeys.
	// Runtime-only, like Message.fence.
	systemKeys []string
}

// RetrievalAttribution credits the sources a retrieval-style tool returned.
type RetrievalAttribution struct {
	Sources []RetrievedSource
}

// RetrievedSource identifies one retrieved chunk for downstream feedback.
type RetrievedSource struct {
	StableKey string
	Source    string
	StartLine int
	EndLine   int
	Score     float64
}

// Pressure is the per-turn context-budget telemetry (#63 seam). UsedPct,
// Evicted, Compactions are the original v1 fields; the rest enrich them.
type Pressure struct {
	UsedPct float64
	// Evicted counts whole GROUPS the assembler dropped: a conversation span or
	// a completed tool chain under legacy compaction and under mixed assembly
	// alike. It never counts a partial trim inside a retained group — see
	// AnchorOmissions. Under ContextManager.CompactionLowWater, groups an
	// earlier step of the Run dropped are no longer assembled, so a later
	// step does not count them again.
	Evicted int
	// Compactions is 1 when the assembler shed anything this turn and 0
	// otherwise, and is what the orchestrator's "compaction" EventRecord keys
	// on. Under mixed assembly "anything" includes an AnchorOmissions-only turn,
	// where no whole group was evicted but a retained anchor still lost content.
	Compactions int
	// AnchorOmissions counts subjects mixed assembly dropped from a RETAINED
	// structured anchor — content the model never sees while the carrier
	// message, its chain and the token budget all look nominal. It is always 0
	// on the legacy (ContextManager.Mixed off) path, which has no subjects.
	//
	// Disjoint from Evicted: subjects under an evicted chain are counted there,
	// once, as one group. It is also NOT
	// ContextAssemblyTrace.OmittedSubjects, which counts every omitted trace
	// row including evicted spans and evicted chains' subjects.
	//
	// The dominant cause is a full anchor byte cap (Message.OutputCap), which a
	// large retrieval hits routinely: a 20-source projection is megabytes of
	// alternatives against a 64 KB cap. Level deliberately does NOT react to it
	// — Level bands measure TOKEN-budget usage, and a byte-cap omission is
	// orthogonal to that (the reviewer's probe shed a quarter of its sources at
	// 8% of budget). Promoting Level would make the bands mean two different
	// things and corrupt every level histogram already collected. Mitigation and
	// Compactions carry the "content was shed" fact; this field carries how much.
	AnchorOmissions int
	InputTokens     int
	InputBudget     int
	Level           PressureLevel
	// Cause is NOT comparable across the legacy and mixed assembly arms for the
	// same transcript. dominantCause attributes a message to CauseRetrieval when
	// Message.Attrib is set, and mixed assembly correctly drops an anchor's
	// fallback attribution when no chosen alternative carries any (#331 spec
	// 4.2) — so the same anchor can be counted as retrieval under
	// ContextManager.Mixed off and tool_output under Mixed on. Aggregate cause
	// histograms within one arm; do not diff them between arms.
	Cause      PressureCause
	Mitigation PressureMitigation
	// Buckets describes the complete assembled input when accounting is valid.
	// Early exhaustion and arithmetic failures leave it unavailable. It is
	// excluded from JSON to preserve existing telemetry and result encodings.
	Buckets PressureBuckets `json:"-"`
}

// StepRecord is the durable per-turn truth. RouteOutcome is captured
// separately because provider.Collect does not copy it.
type StepRecord struct {
	Index        int
	Response     provider.ChatResponse
	RouteOutcome *provider.RouteOutcome
	Pressure     Pressure
	Latency      time.Duration // wall time of the ModelCaller.Chat call for this step
}

// EventRecord is a lightweight ordered log entry for replay/eval.
type EventRecord struct {
	Step int
	Kind string // "token" | "step" | "tool_call" | "tool_result" | "compaction" | "fence_rotation" | "fence_scan_limit" | "final_answer_retry" | "step_cap_soft_land" | "blocked" | "stop"
}

// ToolCallRecord captures one dispatched tool call and its outcome.
type ToolCallRecord struct {
	Step    int
	Name    string
	IsError bool
	Denied  bool
	Invoked bool          // false for synthetic pre-invoke outcomes (no Invoke ran)
	Latency time.Duration // wall time of Invoke only; zero when !Invoked
	// Provenance is optional opaque structured evidence retained from an
	// accepted tool result. It is omitted for rejected observations.
	Provenance json.RawMessage `json:"Provenance,omitempty"`
	// AutoApproved is true when the approval decision came from a session
	// grant (KeyedApprover ViaGrant) rather than an explicit per-call answer.
	// Decision provenance only: it can be true with Invoked=false when the
	// invocation budget blocks a grant-approved call. omitempty keeps
	// pre-#341 run traces byte-identical.
	AutoApproved bool `json:"AutoApproved,omitempty"`
	// ApprovalMode names the Permission Mode (e.g. "edit", "auto") that
	// auto-approved this call without a prompt or session grant (ADR 0003).
	// Distinct from AutoApproved (which tracks session grants via ViaGrant).
	// omitempty keeps run traces without mode approvals byte-identical.
	ApprovalMode string `json:"ApprovalMode,omitempty"`
	// Blocked is true when an interceptor refused this call (#436): with
	// Invoked=false the call was blocked before Plan and approval and never
	// ran; with Invoked=true the tool ran and its observation was replaced
	// at ingress. omitempty keeps pre-#436 run traces byte-identical.
	Blocked bool `json:"Blocked,omitempty"`
	// RouteOutcome names the model a delegating tool routed to; nil for ordinary
	// tools. Omitted from marshaled records when nil, so non-delegated run
	// traces are byte-identical to before.
	RouteOutcome *provider.RouteOutcome `json:"RouteOutcome,omitempty"`
}

// Result is the canonical final state of a run.
type Result struct {
	Answer   string
	Messages []provider.ChatMessage
	Steps    []StepRecord
	Events   []EventRecord
	Usage    provider.Usage
	// DescendantUsage is a copied snapshot of validated raw descendant P/C/T
	// and cache-counter reports, including known failed-call usage. Usage
	// remains local to recorded Steps. Neither field includes estimated or
	// unknown-usage admission charges. A successful descendant call with no
	// usable counters still produces a non-nil, possibly zero snapshot, so
	// consumers can distinguish unavailable usage from no descendant calls.
	DescendantUsage *provider.Usage `json:"DescendantUsage,omitempty"`
	ToolCalls       []ToolCallRecord
	StopReason      StopReason
	// Risk is the run's cumulative interceptor report (#436): nil when no
	// interceptor produced a finding, so pre-#436 traces stay byte-identical.
	Risk *RiskReport `json:"Risk,omitempty"`
	// SystemKeys is Request.SystemKeys with each rotated key replaced by its
	// successor; nil when the Run refused the request. A caller that replays
	// System in a later Run should swap each old key for its successor first,
	// so that Run starts from the bytes this one last sent. Runtime-only.
	SystemKeys []string `json:"-"`
	// Exposure is the conversation's exposure after this run, set on every
	// return path. Runtime-only, so run traces stay byte-identical.
	Exposure Exposure `json:"-"`
	// ModelError is the error this Run's model caller returned for the
	// request that ended the run, and the error Run returned with it. It is
	// nil when one of this Run's own stream callbacks failed (a host OnToken
	// or OnThinking error), when an output block was joined with it, and on
	// every other failure. What it covers is the caller's to say: a caller
	// that routes may return a routing error, not only a provider's reply.
	// When handling a failed Run, hosts can inspect ModelError directly
	// with errors.As. Runtime-only.
	ModelError error `json:"-"`
}
