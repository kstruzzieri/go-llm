package agenttrace

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

var (
	_ agent.Observer                = (*TelemetrySink)(nil)
	_ agent.ToolResultObserver      = (*TelemetrySink)(nil)
	_ agent.PressureObserver        = (*TelemetrySink)(nil)
	_ agent.ContextAssemblyObserver = (*TelemetrySink)(nil)
	_ agent.InterceptionObserver    = (*TelemetrySink)(nil)
)

const (
	maxInterceptionNameBytes = 64
	maxInterceptionRuleBytes = 64
	maxToolCallIDBytes       = 128
	maxSecretSuffixScanBytes = 256
)

// TelemetrySink is a content-light agent.Observer (+ ToolResultObserver +
// PressureObserver + ContextAssemblyObserver + InterceptionObserver). It emits
// a model_step span per OnStep, a tool_call span per OnToolResult, a
// runtime_stage span per OnPressure, a context_assembly span per
// OnContextAssembly, an interception span per OnInterception hook invocation
// with findings, then a root run span on Finish (callbacks do not know final
// status/duration). It is best-effort: write/encode errors are retained on the
// sink and every callback returns nil so telemetry never aborts a run or
// changes observer semantics.
//
// It serializes only content-light fields: identity, counts, sizes, durations,
// interception metadata, and the denied/error/truncated/invoked bools. It never
// reads or writes prompt, assistant, tool-argument, tool-output, finding-detail,
// or raw-error text.
type TelemetrySink struct {
	w       *jsonlWriter
	runID   string
	started time.Time
	now     func() time.Time

	lastErr           error
	lastStep          int
	toolSeq           int
	lastInterceptStep int
	interceptSeq      int

	prevUsedPct float64
	havePrev    bool
	maxUsedPct  float64
	maxLevel    agent.PressureLevel
}

// NewTelemetrySink opens path for append and returns a sink for one run. started
// is the run's start instant (for the run-span duration); now supplies the end.
func NewTelemetrySink(path, runID string, started time.Time, now func() time.Time) (*TelemetrySink, error) {
	w, err := openJSONL(path)
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	return &TelemetrySink{w: w, runID: runID, started: started, now: now, lastStep: -1, lastInterceptStep: -1}, nil
}

func (s *TelemetrySink) record(v any) {
	if err := s.w.write(v); err != nil {
		s.lastErr = err
	}
}

func formatStartedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (s *TelemetrySink) OnStep(_ context.Context, e agent.StepEvent) error {
	span := modelStepSpan{
		SchemaVersion: SchemaVersion,
		RunID:         s.runID,
		SpanID:        fmt.Sprintf("%s-step-%d", s.runID, e.Index),
		ParentID:      s.runID + "-run",
		Kind:          "model_step",
		Step:          e.Index,
		StartedAt:     formatStartedAt(e.StartedAt),
		DurationMS:    ms(e.Latency),
		Usage: usageLite{
			Prompt:     e.Response.Usage.PromptTokens,
			Completion: e.Response.Usage.CompletionTokens,
			Total:      e.Response.Usage.TotalTokens,

			Cached:             e.Response.Usage.CachedPromptTokens,
			CachedReported:     e.Response.Usage.CachedPromptTokensReported,
			CacheWrite:         e.Response.Usage.CacheWriteTokens,
			CacheWriteReported: e.Response.Usage.CacheWriteTokensReported,
		},
		Pressure: pressureLite{
			UsedPct:         e.Pressure.UsedPct,
			Evicted:         e.Pressure.Evicted,
			Compactions:     e.Pressure.Compactions,
			AnchorOmissions: e.Pressure.AnchorOmissions,
			Level:           e.Pressure.Level.String(),
			Cause:           e.Pressure.Cause.String(),
			Mitigation:      e.Pressure.Mitigation.String(),
			InputTokens:     e.Pressure.InputTokens,
			InputBudget:     e.Pressure.InputBudget,
		},
	}
	if e.RouteOutcome != nil {
		span.Model = e.RouteOutcome.ActualModel.String()
		span.PlannedModel = e.RouteOutcome.PlannedModel.String()
		span.FallbacksUsed = e.RouteOutcome.FallbacksUsed
		span.WasSticky = e.RouteOutcome.WasSticky
	}
	s.record(span)
	return nil
}

func (s *TelemetrySink) OnToolResult(_ context.Context, e agent.ToolResultEvent) error {
	if e.Step != s.lastStep {
		s.lastStep, s.toolSeq = e.Step, 0
	}
	span := toolCallSpan{
		SchemaVersion: SchemaVersion,
		RunID:         s.runID,
		SpanID:        fmt.Sprintf("%s-tool-%d-%d", s.runID, e.Step, s.toolSeq),
		ParentID:      fmt.Sprintf("%s-step-%d", s.runID, e.Step),
		Kind:          "tool_call",
		Step:          e.Step,
		StartedAt:     formatStartedAt(e.StartedAt),
		Name:          e.Call.Function.Name,
		Effect:        effectString(e.Effect.Class),
		Invoked:       e.Invoked,
		Denied:        e.Denied,
		AutoApproved:  e.AutoApproved,
		ApprovalMode:  e.ApprovalMode,
		IsError:       e.Result.IsError,
		Truncated:     e.Result.Truncated,
		ContentBytes:  len(e.Result.Content),
		DurationMS:    ms(e.Latency),
	}
	if ro := e.Result.RouteOutcome; ro != nil {
		span.DelegatedModel = ro.ActualModel.String()
		span.DelegatedPlannedModel = ro.PlannedModel.String()
		span.DelegatedFallbacksUsed = ro.FallbacksUsed
	}
	s.toolSeq++
	s.record(span)
	return nil
}

// OnPressure writes a content-light runtime_stage span for the assembly stage and
// updates the per-run pressure aggregates. Best-effort: write errors are retained
// and it returns nil so telemetry never aborts a run.
func (s *TelemetrySink) OnPressure(_ context.Context, e agent.PressureEvent) error {
	p := e.Pressure
	delta := 0.0
	if s.havePrev {
		delta = p.UsedPct - s.prevUsedPct
	}
	s.prevUsedPct, s.havePrev = p.UsedPct, true
	if p.UsedPct > s.maxUsedPct {
		s.maxUsedPct = p.UsedPct
	}
	if p.Level > s.maxLevel {
		s.maxLevel = p.Level
	}
	outcome := "ok"
	if p.Mitigation == agent.MitigationHalt {
		outcome = "exhausted"
	}
	s.record(runtimeStageSpan{
		SchemaVersion:   SchemaVersion,
		RunID:           s.runID,
		SpanID:          fmt.Sprintf("%s-stage-assemble-%d", s.runID, e.Step),
		ParentID:        s.runID + "-run",
		Kind:            "runtime_stage",
		Stage:           "assemble",
		Step:            e.Step,
		StartedAt:       formatStartedAt(e.StartedAt),
		Level:           p.Level.String(),
		Cause:           p.Cause.String(),
		Mitigation:      p.Mitigation.String(),
		Outcome:         outcome,
		UsedPct:         p.UsedPct,
		UsedPctDelta:    delta,
		InputTokens:     p.InputTokens,
		InputBudget:     p.InputBudget,
		Evicted:         p.Evicted,
		Compactions:     p.Compactions,
		AnchorOmissions: p.AnchorOmissions,
	})
	return nil
}

// OnContextAssembly writes one aggregate context_assembly span per MIXED
// assembly. Legacy and no-anchor turns never fire the callback, so a run that
// never enables mixed assembly emits a byte-identical telemetry file to before.
//
// The per-subject rows are deliberately reduced to counts here; see
// contextAssemblySpan for why. Best-effort like every other callback: write
// errors are retained and nil is returned so telemetry never aborts a run.
func (s *TelemetrySink) OnContextAssembly(_ context.Context, e agent.ContextAssemblyEvent) error {
	tr := e.Trace
	span := contextAssemblySpan{
		SchemaVersion:      SchemaVersion,
		RunID:              s.runID,
		SpanID:             fmt.Sprintf("%s-stage-context-%d", s.runID, e.Step),
		ParentID:           s.runID + "-run",
		Kind:               "context_assembly",
		Step:               e.Step,
		StartedAt:          formatStartedAt(e.StartedAt),
		MaxTokens:          tr.MaxTokens,
		UsedTokens:         tr.EstimatedTokensUsed,
		FreeTokens:         tr.EstimatedTokensFree,
		Subjects:           tr.SelectedSubjects,
		Rendered:           tr.RenderedSubjects,
		Omitted:            tr.OmittedSubjects,
		VerbatimShortfalls: tr.VerbatimShortfalls,
	}
	for _, sub := range tr.Subjects {
		if sub.Omitted {
			if span.ByOmissionReason == nil {
				span.ByOmissionReason = map[string]int{}
			}
			span.ByOmissionReason[sub.OmissionReason]++
			continue
		}
		span.RenderedBytes += sub.Bytes
		if span.ByDecision == nil {
			span.ByDecision = map[string]int{}
		}
		span.ByDecision[sub.Decision]++
	}
	s.record(span)
	return nil
}

// OnInterception writes one content-light interception span per hook invocation
// that produced findings (#519). Runs with no findings never call this method
// (and an empty Findings slice is a no-op), so existing telemetry remains
// byte-identical.
//
// It records only bounded metadata (step, hook, verdict, risk contribution,
// sanitized tool-call id, and per-finding interceptor, rule, verdict, risk,
// target, and tool-call id), never Finding.Detail or any inspected text. When a
// configured_secrets block occurred in the hook invocation, tool-call IDs are
// omitted wholesale alongside agent's sensitive-block text suppression, and any
// identifier or tool-call ID matching secretscan is scrubbed/omitted.
// Best-effort like every other callback: write errors are retained and nil is
// returned so telemetry never aborts a run.
func (s *TelemetrySink) OnInterception(_ context.Context, e agent.InterceptionEvent) error {
	if len(e.Findings) == 0 {
		return nil
	}
	if e.Step != s.lastInterceptStep {
		s.lastInterceptStep, s.interceptSeq = e.Step, 0
	}
	suppressCallIDs := false
	for _, f := range e.Findings {
		if f.Verdict >= agent.VerdictBlock && flattenAndCap(f.Interceptor, maxInterceptionNameBytes) == "configured_secrets" {
			suppressCallIDs = true
			break
		}
	}
	findings := make([]interceptionFindingLite, 0, len(e.Findings))
	riskContribution := 0
	for _, f := range e.Findings {
		risk := clampRisk(f.Risk)
		riskContribution = addSaturating(riskContribution, risk)
		var callID string
		if !suppressCallIDs {
			callID = sanitizeToolCallID(f.ToolCallID)
		}
		findings = append(findings, interceptionFindingLite{
			Interceptor: sanitizeInterceptionID(f.Interceptor, maxInterceptionNameBytes, "unknown"),
			Rule:        sanitizeInterceptionID(f.Rule, maxInterceptionRuleBytes, "unspecified"),
			Verdict:     f.Verdict.String(),
			Risk:        risk,
			Target:      f.Target.String(),
			ToolCallID:  callID,
		})
	}
	var spanCallID string
	if !suppressCallIDs {
		spanCallID = sanitizeToolCallID(e.ToolCallID)
	}
	span := interceptionSpan{
		SchemaVersion:    SchemaVersion,
		RunID:            s.runID,
		SpanID:           fmt.Sprintf("%s-interception-%d-%d", s.runID, e.Step, s.interceptSeq),
		ParentID:         s.runID + "-run",
		Kind:             "interception",
		Step:             e.Step,
		StartedAt:        formatStartedAt(s.now()),
		Hook:             e.Hook.String(),
		Verdict:          e.Verdict.String(),
		RiskContribution: riskContribution,
		ToolCallID:       spanCallID,
		Findings:         findings,
	}
	s.interceptSeq++
	s.record(span)
	return nil
}

func clampRisk(r int) int {
	if r < 0 {
		return 0
	}
	if r > 100 {
		return 100
	}
	return r
}

func addSaturating(a, b int) int {
	if b > math.MaxInt-a {
		return math.MaxInt
	}
	return a + b
}

func flattenAndCap(s string, maxBytes int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	lastSpace := false
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
		lastSpace = r == ' '
	}
	return strings.TrimSpace(b.String())
}

func containsSecret(s string) bool {
	if s == "" {
		return false
	}
	if len(secretscan.Scan(s)) > 0 {
		return true
	}
	if strings.ContainsAny(s, "_-") {
		// secretscan treats '_' and '-' as word bytes for several detectors
		// (sk-, glpat-, xox*, github_pat_, Bearer, and key=value assignments).
		// Scan with '_' and '-' separated in linear time, and on bounded strings
		// also scan suffixes after '_' or '-' so tokens whose own prefix carries
		// those characters (e.g. "call-sk-...", "call-glpat-...", "call-xoxb-...",
		// "prefix_github_pat_...") cannot hide behind a delimiter.
		if strings.ContainsRune(s, '_') && len(secretscan.Scan(strings.ReplaceAll(s, "_", " "))) > 0 {
			return true
		}
		if strings.ContainsRune(s, '-') && len(secretscan.Scan(strings.ReplaceAll(s, "-", " "))) > 0 {
			return true
		}
		if len(s) <= maxSecretSuffixScanBytes {
			for i := 0; i < len(s); i++ {
				if (s[i] == '_' || s[i] == '-') && i+1 < len(s) {
					if len(secretscan.Scan(s[i+1:])) > 0 {
						return true
					}
				}
			}
		}
	}
	return false
}

func sanitizeInterceptionID(s string, maxBytes int, fallback string) string {
	if containsSecret(s) {
		return "redacted"
	}
	// Scan a bounded flattened window past maxBytes so a delimited secret
	// straddling the truncation boundary (e.g. "prefix_github_pat_..." or
	// "prefix-sk-..." inside a >maxSecretSuffixScanBytes string) is caught
	// before truncation shortens it below secretscan's minimum token length.
	window := flattenAndCap(s, min(maxBytes+maxToolCallIDBytes, maxSecretSuffixScanBytes))
	if window == "" {
		return fallback
	}
	if containsSecret(window) {
		return "redacted"
	}
	clean := flattenAndCap(s, maxBytes)
	if clean == "" {
		return fallback
	}
	if containsSecret(clean) {
		return "redacted"
	}
	return clean
}

func sanitizeToolCallID(id string) string {
	if id == "" || len(id) > maxToolCallIDBytes {
		return ""
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.IsSpace(r) {
			return ""
		}
	}
	if containsSecret(id) {
		return ""
	}
	return id
}

// OnToolCall is a no-op: tool spans are emitted from OnToolResult, which carries
// effect/latency/invoked even for denied calls (where OnToolCall never fires).
func (s *TelemetrySink) OnToolCall(context.Context, agent.ToolCallEvent) error { return nil }

// OnToken is a no-op: token deltas carry assistant content and are not content-light.
func (s *TelemetrySink) OnToken(context.Context, agent.TokenEvent) error { return nil }

// Finish emits the root run span. Call after Run returns; status is computed by
// the caller. Returns the first retained write error, if any (advisory only).
func (s *TelemetrySink) Finish(res agent.Result, status string) error {
	stopReason := ""
	if status == "completed" {
		stopReason = res.StopReason.String()
	}
	var secretFindings int
	if res.Risk != nil {
		for _, finding := range res.Risk.Findings {
			if finding.Interceptor != "secrets" {
				continue
			}
			// Keep this content-light: count only the fixed rules emitted by
			// Secrets, without serializing any finding metadata or detail.
			switch finding.Rule {
			case "sensitive_openai_token", "sensitive_github_token", "sensitive_gitlab_token",
				"sensitive_slack_token", "sensitive_npm_token", "sensitive_bearer_token",
				"sensitive_secret_assignment", "sensitive_private_key", "sensitive_payment_card":
				secretFindings++
			}
		}
	}
	var compactions, rotations int
	for _, e := range res.Events {
		switch e.Kind {
		case "compaction":
			compactions++
		case "fence_rotation":
			rotations++
		}
	}
	s.record(runSpan{
		SchemaVersion:    SchemaVersion,
		RunID:            s.runID,
		SpanID:           s.runID + "-run",
		Kind:             "run",
		StartedAt:        s.started.UTC().Format(time.RFC3339Nano),
		DurationMS:       ms(s.now().Sub(s.started)),
		Steps:            len(res.Steps),
		Status:           status,
		StopReason:       stopReason,
		MaxUsedPct:       s.maxUsedPct,
		MaxPressureLevel: s.maxLevel.String(),
		SecretFindings:   secretFindings,
		Compactions:      compactions,
		FenceRotations:   rotations,
	})
	return s.lastErr
}

// Close releases the underlying file.
func (s *TelemetrySink) Close() error { return s.w.Close() }
