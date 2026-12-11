package opsview

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CoverageNote is the standing honesty disclosure shown beneath both the
// terminal table and the Golem Workbench Ops board.
const CoverageNote = "stats are llama-swap's retained history (all clients); activity is unknown because llama-swap v235 publishes no reliable in-flight snapshot"

// BoardDisplay is the Go-composed display view-model paired with Snapshot v1
// by GET /api/v1/ops/board and consumed by the terminal table renderer. Every
// honesty rule (unavailable reason selection, null vs measured zero, stale
// retained history, retry-due wording, coverage notes) lives here once.
// Strings interpolate backend- and config-sourced text verbatim; each renderer
// must escape for its own output medium (opsCell for terminal, textContent for
// DOM).
type BoardDisplay struct {
	ConfigRevisionShort string               `json:"config_revision_short"`
	ConfigNotice        *ConfigNoticeDisplay `json:"config_notice,omitempty"`
	BackendSummary      string               `json:"backend_summary"`
	Backends            []BackendDisplay     `json:"backends"`
	Models              []ModelDisplay       `json:"models"`
	Finding             OpsFindingDisplay    `json:"finding"`
	Timeline            TimelineDisplay      `json:"timeline"`
	CoverageNote        string               `json:"coverage_note"`
}

// ConfigNoticeDisplay carries an additive bounded configuration notice (such
// as a live-reload parse failure or duplicate-key read-only warning) on
// BoardDisplay without mutating frozen opsview.Snapshot v1.
type ConfigNoticeDisplay struct {
	Tone    string `json:"tone"`
	Code    string `json:"code"`
	Subject string `json:"subject,omitempty"`
	Message string `json:"message"`
}

// OpsFindingDisplay holds the deterministic one-line operational finding
// derived purely from Snapshot facts for the Ops board banner.
type OpsFindingDisplay struct {
	Lead string `json:"lead"`
	Tone string `json:"tone"`
	Text string `json:"text"`
}

// TimelineDisplay describes the shared multi-model residency & swap timeline
// aligned on one clock across all local observed models.
type TimelineDisplay struct {
	SpanLabel string         `json:"span_label"`
	Ticks     []TimelineTick `json:"ticks"`
	Lanes     []TimelineLane `json:"lanes"`
	HasError  bool           `json:"has_error"`
}

// TimelineTick is one labeled clock mark along the shared timeline X axis.
type TimelineTick struct {
	Pos   float64 `json:"pos"`
	Label string  `json:"label"`
}

// TimelineLane is one local model's residency row in the shared timeline.
type TimelineLane struct {
	ID           string            `json:"id"`
	Provider     string            `json:"provider"`
	BackendModel string            `json:"backend_model"`
	Configured   bool              `json:"configured"`
	Segments     []TimelineSegment `json:"segments"`
}

// TimelineSegment is one normalized [0, 1] residency interval inside a lane.
type TimelineSegment struct {
	From  float64 `json:"from"`
	To    float64 `json:"to"`
	State string  `json:"state"`
	Note  string  `json:"note"`
}

// BackendDisplay holds formatted display fields for one Backend in
// Snapshot.Backends order.
type BackendDisplay struct {
	ID               string `json:"id"`
	Summary          string `json:"summary"`
	RetryText        string `json:"retry_text"`
	CheckedAgeMs     *int64 `json:"checked_age_ms"`
	SupportLabel     string `json:"support_label"`
	CodeLabel        string `json:"code_label"`
	RuntimeText      string `json:"runtime_text"`
	ReachabilityText string `json:"reachability_text"`
	ReachabilityTone string `json:"reachability_tone"`
	ObservationText  string `json:"observation_text"`
}

// ModelDisplay holds formatted display fields for one Model in Snapshot.Models
// order.
type ModelDisplay struct {
	ID           string               `json:"id"`
	Provider     string               `json:"provider"`
	BackendModel string               `json:"backend_model"`
	Configured   bool                 `json:"configured"`
	Residency    DisplayPart          `json:"residency"`
	Activity     DisplayPart          `json:"activity"`
	UsedByText   string               `json:"used_by_text"`
	UsedByLabels []string             `json:"used_by_labels"`
	LoadsText    string               `json:"loads_text"`
	Stats        []WindowStatsDisplay `json:"stats"`
}

// DisplayPart is one displayable fact: a state word, detail text, source age,
// and staleness flag.
type DisplayPart struct {
	State  string `json:"state"`
	Detail string `json:"detail"`
	AgeMs  *int64 `json:"age_ms"`
	Stale  bool   `json:"stale"`
}

// Text formats p as a single compact string for terminal cells.
func (p DisplayPart) Text() string {
	s := p.State
	if p.Detail != "" {
		s += ": " + p.Detail
	}
	if p.AgeMs != nil {
		s += " (" + FormatAge(*p.AgeMs) + ")"
	}
	return s
}

// LatencySplitDisplay estimates median prefill vs. decode wall-time share for
// a window. Present only when n >= 5 retained samples exist for both prefill
// and decode along with positive token counts.
type LatencySplitDisplay struct {
	PrefillPct int    `json:"prefill_pct"`
	DecodePct  int    `json:"decode_pct"`
	Verdict    string `json:"verdict"`
}

// WindowStatsDisplay holds formatted honesty strings for one stats window
// ("15m" or "1h").
type WindowStatsDisplay struct {
	Window              string               `json:"window"`
	Available           bool                 `json:"available"`
	Summary             string               `json:"summary"`
	UnavailableReason   string               `json:"unavailable_reason"`
	CallsText           string               `json:"calls_text"`
	CallsShort          string               `json:"calls_short"`
	HasErrors           bool                 `json:"has_errors"`
	ErrorsText          string               `json:"errors_text"`
	PromptProcessedText string               `json:"prompt_processed_text"`
	PromptUsageText     string               `json:"prompt_usage_text"`
	OutputTokensText    string               `json:"output_tokens_text"`
	PrefillTPSText      string               `json:"prefill_tps_text"`
	DecodeTPSText       string               `json:"decode_tps_text"`
	DecodeShort         string               `json:"decode_short"`
	DurationText        string               `json:"duration_text"`
	DurationShort       string               `json:"duration_short"`
	LatencySplit        *LatencySplitDisplay `json:"latency_split"`
	CoverageText        string               `json:"coverage_text"`
	Stale               bool                 `json:"stale"`
	AgeMs               *int64               `json:"age_ms"`
}

// FormatAge renders a millisecond age compactly. Negative durations clamp to 0s.
func FormatAge(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// AgedMs returns the envelope's age advanced by renderer elapsed time, or nil
// when the envelope carries no age.
func AgedMs(e Envelope, elapsed time.Duration) *int64 {
	if e.AgeMs == nil {
		return nil
	}
	v := *e.AgeMs + elapsed.Milliseconds()
	return &v
}

func reasonLabel(r *string) string {
	if r == nil {
		return ""
	}
	return Label(*r)
}

// ResidencyDisplay formats a model's residency fact against generatedAt and
// renderer elapsed time.
func ResidencyDisplay(m Model, generatedAt time.Time, elapsed time.Duration) DisplayPart {
	r := m.Residency
	var details []string
	if t := reasonLabel(r.Reason); t != "" {
		details = append(details, t)
	}
	if r.LastState != nil {
		details = append(details, "last: "+*r.LastState)
	}
	if r.FirstObserved != nil {
		if t, err := time.Parse(time.RFC3339, *r.FirstObserved); err == nil {
			details = append(details, "first observed "+FormatAge(generatedAt.Sub(t).Milliseconds()+elapsed.Milliseconds())+" ago")
		}
	}
	if r.ExpiresAt != nil {
		details = append(details, "expires "+*r.ExpiresAt)
	}
	details = append(details, r.Source)
	return DisplayPart{
		State:  r.State,
		Detail: strings.Join(details, "; "),
		AgeMs:  AgedMs(r.Envelope, elapsed),
		Stale:  r.Stale,
	}
}

// ActivityDisplay formats a model's activity fact (always unknown or
// not_observed in Phases 0-1).
func ActivityDisplay(m Model, elapsed time.Duration) DisplayPart {
	a := m.Activity
	detail := reasonLabel(a.Reason)
	if a.LastCompletedAt != nil {
		if detail != "" {
			detail += "; "
		}
		detail += "last completed " + *a.LastCompletedAt
	}
	return DisplayPart{
		State:  a.State,
		Detail: detail,
		AgeMs:  AgedMs(a.Envelope, elapsed),
		Stale:  a.Stale,
	}
}

// usedByDisplay returns the compact terminal text and a board label for each
// binding. The terminal retains its original use-case column.
func usedByDisplay(m Model) (string, []string) {
	labels := make([]string, 0, len(m.UsedBy))
	if !m.Configured {
		return "not in models.json", labels
	}
	if len(m.UsedBy) == 0 {
		return "-", labels
	}
	var parts []string
	for _, u := range m.UsedBy {
		compact, label := u.UseCase, u.UseCase
		if u.Role != "" && u.Role != u.UseCase {
			label += " (role: " + u.Role + ")"
		}
		if u.IsFallback {
			compact += " (fallback)"
			label += " (fallback)"
		}
		parts = append(parts, compact)
		labels = append(labels, label)
	}
	return strings.Join(parts, ", "), labels
}

// LoadsText summarizes observed loads; "-" when none are reported (once mode
// or an unobserved backend).
func LoadsText(m Model) string {
	l := m.Loads
	if l == nil {
		return "-"
	}
	text := fmt.Sprintf("%d observed loads (sampled every %ds", l.Count, l.SampleMs/1000)
	if l.Gaps > 0 {
		text += fmt.Sprintf(", %d gaps", l.Gaps)
	}
	text += ")"
	if n := len(l.Transitions); n > 0 {
		last := l.Transitions[n-1]
		text += "; last " + last.To + " at " + last.At
	}
	return text
}

// RetryText formats a backend's scheduled retry countdown. withRetry is false
// in once mode, which exits before any retry.
func RetryText(b Backend, elapsed time.Duration, withRetry bool) string {
	r := b.Reachability.RetryInMs
	if r == nil || !withRetry {
		return ""
	}
	// retry_in_ms sits at 0 until the collector's retry is published
	// (up to 13 s later), so a due retry never reads "in 0s".
	if left := *r - elapsed.Milliseconds(); left > 0 {
		return "next check in " + FormatAge(left+999) // round up
	}
	return "retry due"
}

// BackendText summarizes one backend. withRetry is false in once mode, which
// exits before any retry.
func BackendText(b Backend, elapsed time.Duration, withRetry bool) string {
	if b.Reachability.State == StateNotObserved {
		// Remote, invalid configuration, unsupported or unrecognized: the
		// code says why; kind is "none" and nothing below was observed. The
		// remote label already says "not observed".
		why := strings.TrimSuffix(reasonLabel(b.Reachability.Code), ", not observed")
		if b.Runtime.Version != nil {
			why += " (" + *b.Runtime.Version + ")"
		}
		return why + "; not observed"
	}
	rt := b.Runtime.Kind
	if b.Runtime.Version != nil {
		rt += " " + *b.Runtime.Version
	}
	text := rt + " " + Label(b.Runtime.Support) + "; " + b.Reachability.State
	if b.Reachability.Code != nil {
		text += " (" + Label(*b.Reachability.Code) + ")"
	}
	if age := AgedMs(b.Reachability.Envelope, elapsed); age != nil {
		text += ", checked " + FormatAge(*age) + " ago"
	}
	if retry := RetryText(b, elapsed, withRetry); retry != "" {
		text += ", " + retry
	}
	if b.Observation.Since != nil {
		text += "; observed since " + *b.Observation.Since
	}
	text += fmt.Sprintf(", %d gaps", b.Observation.Gaps)
	return text
}

// StatsUnavailableReason returns the human label explaining why a stats window
// has null counts. The values' own reason takes precedence (an alias reads
// unconfirmed_model_id beside a ring whose coverage reason is about retention);
// "no_available_values" defers to the coverage reason (such as empty_ring).
func StatsUnavailableReason(s Stats) string {
	reason := s.Coverage.Reason
	if r := s.DurationMs.Reason; r != nil && *r != ReasonNoValues {
		reason = *r
	}
	return Label(reason)
}

// FormatWindowStats builds the full WindowStatsDisplay for one Stats entry.
func FormatWindowStats(s Stats, elapsed time.Duration) WindowStatsDisplay {
	wd := WindowStatsDisplay{
		Window:       s.Window,
		CoverageText: formatCoverageText(s),
		Stale:        s.Stale,
		AgeMs:        AgedMs(s.Envelope, elapsed),
	}
	if s.Calls == nil || s.Errors == nil {
		why := StatsUnavailableReason(s)
		wd.Available = false
		wd.UnavailableReason = why
		wd.Summary = "n/a (" + why + ")"
		wd.CallsText = "n/a"
		wd.CallsShort = "n/a"
		wd.ErrorsText = "n/a"
		wd.PromptProcessedText = "n/a"
		wd.PromptUsageText = "n/a"
		wd.OutputTokensText = "n/a"
		wd.PrefillTPSText = "n/a"
		wd.DecodeTPSText = "n/a"
		wd.DecodeShort = "n/a"
		wd.DurationText = "n/a"
		wd.DurationShort = "n/a"
		return wd
	}
	wd.Available = true
	wd.CallsText = strconv.Itoa(*s.Calls)
	wd.ErrorsText = strconv.Itoa(*s.Errors)
	wd.HasErrors = *s.Errors > 0
	if wd.HasErrors {
		wd.CallsShort = fmt.Sprintf("%d (%d err)", *s.Calls, *s.Errors)
	} else {
		wd.CallsShort = wd.CallsText
	}
	wd.PromptProcessedText = formatTokenSum(s.PromptTokensProcessed)
	wd.PromptUsageText = formatTokenSum(s.PromptTokensUsage)
	wd.OutputTokensText = formatTokenSum(s.OutputTokens)
	wd.PrefillTPSText = formatDist(s.PrefillTPS, "tok/s", 1)
	wd.DecodeTPSText = formatDist(s.DecodeTPS, "tok/s", 1)
	if s.DecodeTPS.P50 != nil {
		wd.DecodeShort = fmt.Sprintf("%.1f tok/s", *s.DecodeTPS.P50)
	} else {
		wd.DecodeShort = "n/a"
	}
	wd.DurationText = formatDist(s.DurationMs, "ms", 0)
	if s.DurationMs.P50 != nil {
		wd.DurationShort = formatCompactDuration(*s.DurationMs.P50)
	} else {
		wd.DurationShort = "n/a"
	}
	wd.LatencySplit = computeLatencySplit(s)

	text := fmt.Sprintf("%d calls, %d errors", *s.Calls, *s.Errors)
	if s.DecodeTPS.P50 != nil {
		text += fmt.Sprintf("; decode p50 %.1f tok/s (n=%d)", *s.DecodeTPS.P50, s.DecodeTPS.N)
	} else if s.DecodeTPS.N > 0 {
		text += fmt.Sprintf("; decode n=%d (%s)", s.DecodeTPS.N, reasonLabel(s.DecodeTPS.Reason))
	}
	text += "; retained history " + s.Coverage.State
	if s.Stale {
		text += " (stale)"
	}
	wd.Summary = text
	return wd
}

// StatsText summarizes one window for a model; returns "n/a" when the window
// is absent. It reads no coverage bounds: they are null beside retained rows
// when a stamp falls outside years 0..9999.
func StatsText(m Model, window string) string {
	for _, s := range m.Stats {
		if s.Window == window {
			return FormatWindowStats(s, 0).Summary
		}
	}
	return "n/a"
}

func formatTokenSum(ts TokenSum) string {
	if ts.Sum == nil {
		if why := reasonLabel(ts.Reason); why != "" {
			return "n/a (" + why + ")"
		}
		return "n/a"
	}
	if ts.Unavailable > 0 {
		return fmt.Sprintf("%d (n=%d, %d unavailable)", *ts.Sum, ts.N, ts.Unavailable)
	}
	return fmt.Sprintf("%d (n=%d)", *ts.Sum, ts.N)
}

func formatDist(d Dist, unit string, decimals int) string {
	fmtVal := func(v float64) string {
		if decimals == 0 {
			return fmt.Sprintf("%.0f", v)
		}
		return fmt.Sprintf("%.1f", v)
	}
	if d.P50 != nil && d.P95 != nil {
		prov := ""
		if d.Provisional {
			prov = " provisional"
		}
		return fmt.Sprintf("p50 %s / p95 %s%s %s (n=%d)", fmtVal(*d.P50), fmtVal(*d.P95), prov, unit, d.N)
	}
	if d.P50 != nil {
		out := fmt.Sprintf("p50 %s %s (n=%d)", fmtVal(*d.P50), unit, d.N)
		if why := reasonLabel(d.Reason); why != "" {
			out += " (p95: " + why + ")"
		}
		return out
	}
	if d.N > 0 {
		if why := reasonLabel(d.Reason); why != "" {
			return fmt.Sprintf("n/a (%s, n=%d)", why, d.N)
		}
		return fmt.Sprintf("n/a (n=%d)", d.N)
	}
	if why := reasonLabel(d.Reason); why != "" {
		return "n/a (" + why + ")"
	}
	return "n/a"
}

func formatCoverageText(s Stats) string {
	out := "retained history " + s.Coverage.State
	if s.Coverage.Reason != "" {
		out += ": " + Label(s.Coverage.Reason)
	}
	if s.Coverage.RetainedRows > 0 {
		out += fmt.Sprintf(" (%d retained rows)", s.Coverage.RetainedRows)
	}
	if s.Stale {
		out += " (stale)"
	}
	return out
}

func summarizeBackends(backends []Backend) string {
	if len(backends) == 0 {
		return "no backends configured"
	}
	var okN, unreachN, pendingN, staleN, unknownN, notObsN int
	for _, b := range backends {
		switch b.Reachability.State {
		case ReachOK:
			okN++
		case ReachUnreachable:
			unreachN++
		case StateNotObserved:
			notObsN++
		default:
			switch {
			case b.Reachability.Code != nil && *b.Reachability.Code == ReasonNoSample:
				pendingN++
			case b.Reachability.Stale || (b.Reachability.Code != nil && *b.Reachability.Code == ReasonStale):
				staleN++
			default:
				unknownN++
			}
		}
	}
	var parts []string
	if okN > 0 {
		parts = append(parts, fmt.Sprintf("%d ok", okN))
	}
	if unreachN > 0 {
		parts = append(parts, fmt.Sprintf("%d unreachable", unreachN))
	}
	if staleN > 0 {
		parts = append(parts, fmt.Sprintf("%d stale", staleN))
	}
	if pendingN > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", pendingN))
	}
	if unknownN > 0 {
		parts = append(parts, fmt.Sprintf("%d unknown", unknownN))
	}
	if notObsN > 0 {
		parts = append(parts, fmt.Sprintf("%d not observed", notObsN))
	}
	return strings.Join(parts, ", ")
}

// BuildBoardDisplay composes the complete BoardDisplay view-model from a v1
// Snapshot and renderer elapsed duration.
func BuildBoardDisplay(s Snapshot, elapsed time.Duration) BoardDisplay {
	generatedAt, _ := time.Parse(time.RFC3339, s.GeneratedAt)
	withRetry := s.Mode != ModeOnce

	rev := "-"
	if s.Config.Revision != nil && *s.Config.Revision != "" {
		rev = *s.Config.Revision
		if len(rev) > 8 {
			rev = rev[:8]
		}
	}

	out := BoardDisplay{
		ConfigRevisionShort: rev,
		BackendSummary:      summarizeBackends(s.Backends),
		Backends:            make([]BackendDisplay, 0, len(s.Backends)),
		Models:              make([]ModelDisplay, 0, len(s.Models)),
		CoverageNote:        CoverageNote,
	}
	for _, b := range s.Backends {
		retryText := RetryText(b, elapsed, withRetry)
		out.Backends = append(out.Backends, BackendDisplay{
			ID:               b.ID,
			Summary:          BackendText(b, elapsed, withRetry),
			RetryText:        retryText,
			CheckedAgeMs:     AgedMs(b.Reachability.Envelope, elapsed),
			SupportLabel:     Label(b.Runtime.Support),
			CodeLabel:        reasonLabel(b.Reachability.Code),
			RuntimeText:      backendRuntimeText(b),
			ReachabilityText: backendReachabilityText(b, retryText),
			ReachabilityTone: backendReachabilityTone(b),
			ObservationText:  backendObservationText(b, generatedAt, elapsed),
		})
	}
	for _, m := range s.Models {
		usedByText, usedByLabels := usedByDisplay(m)
		md := ModelDisplay{
			ID:           m.ID,
			Provider:     m.Provider,
			BackendModel: m.BackendModel,
			Configured:   m.Configured,
			Residency:    ResidencyDisplay(m, generatedAt, elapsed),
			Activity:     ActivityDisplay(m, elapsed),
			UsedByText:   usedByText,
			UsedByLabels: usedByLabels,
			LoadsText:    LoadsText(m),
			Stats:        make([]WindowStatsDisplay, 0, len(m.Stats)),
		}
		for _, st := range m.Stats {
			md.Stats = append(md.Stats, FormatWindowStats(st, elapsed))
		}
		out.Models = append(out.Models, md)
	}
	out.Timeline = buildTimeline(s, generatedAt, elapsed)
	out.Finding = buildOpsFinding(s, out.Timeline)
	return out
}

func formatCompactDuration(ms float64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", ms/1000)
	}
	return fmt.Sprintf("%.0fms", ms)
}

func computeLatencySplit(s Stats) *LatencySplitDisplay {
	if s.Calls == nil || s.Errors == nil {
		return nil
	}
	if s.PrefillTPS.P50 == nil || *s.PrefillTPS.P50 <= 0 || s.PrefillTPS.N < 5 {
		return nil
	}
	if s.DecodeTPS.P50 == nil || *s.DecodeTPS.P50 <= 0 || s.DecodeTPS.N < 5 {
		return nil
	}
	if s.PromptTokensProcessed.Sum == nil || *s.PromptTokensProcessed.Sum <= 0 || s.PromptTokensProcessed.N < 5 {
		return nil
	}
	if s.OutputTokens.Sum == nil || *s.OutputTokens.Sum <= 0 || s.OutputTokens.N < 5 {
		return nil
	}
	avgPrompt := float64(*s.PromptTokensProcessed.Sum) / float64(s.PromptTokensProcessed.N)
	avgOut := float64(*s.OutputTokens.Sum) / float64(s.OutputTokens.N)
	prefillSec := avgPrompt / *s.PrefillTPS.P50
	decodeSec := avgOut / *s.DecodeTPS.P50
	total := prefillSec + decodeSec
	if total <= 0 || math.IsNaN(total) || math.IsInf(total, 0) {
		return nil
	}
	prefillPct := int(math.Round(100 * prefillSec / total))
	if prefillPct < 1 {
		prefillPct = 1
	}
	if prefillPct > 99 {
		prefillPct = 99
	}
	decodePct := 100 - prefillPct
	var verdict string
	switch {
	case decodePct >= 60:
		verdict = fmt.Sprintf("Output-bound (%d%% decode): faster decode or shorter answers cut latency most.", decodePct)
	case prefillPct >= 60:
		verdict = fmt.Sprintf("Prompt-bound (%d%% prefill): KV caching or smaller prompts help most.", prefillPct)
	default:
		verdict = fmt.Sprintf("Balanced split (%d%% prefill / %d%% decode).", prefillPct, decodePct)
	}
	return &LatencySplitDisplay{
		PrefillPct: prefillPct,
		DecodePct:  decodePct,
		Verdict:    verdict,
	}
}

func backendRuntimeText(b Backend) string {
	if b.Reachability.State == StateNotObserved {
		if b.Runtime.Version != nil && *b.Runtime.Version != "" {
			return fmt.Sprintf("Not observed (%s)", *b.Runtime.Version)
		}
		return "Not observed"
	}
	rt := b.Runtime.Kind
	if rt == "" {
		rt = "unknown"
	}
	if b.Runtime.Version != nil && *b.Runtime.Version != "" {
		rt += " " + *b.Runtime.Version
	}
	if b.Runtime.Support != "" {
		rt += " (" + Label(b.Runtime.Support) + ")"
	}
	return rt
}

func backendReachabilityText(b Backend, retryText string) string {
	switch b.Reachability.State {
	case ReachOK:
		return "OK"
	case ReachUnreachable:
		if retryText != "" {
			return "Unreachable (" + retryText + ")"
		}
		if code := reasonLabel(b.Reachability.Code); code != "" {
			return "Unreachable (" + code + ")"
		}
		return "Unreachable"
	case StateNotObserved:
		return "Not observed"
	default:
		if code := reasonLabel(b.Reachability.Code); code != "" {
			return "Unknown (" + code + ")"
		}
		return "Unknown"
	}
}

func backendReachabilityTone(b Backend) string {
	if b.Reachability.Stale {
		return "warn"
	}
	switch b.Reachability.State {
	case ReachOK:
		return "ok"
	case ReachUnreachable:
		return "err"
	case StateNotObserved:
		return "muted"
	default:
		return "warn"
	}
}

func backendObservationText(b Backend, generatedAt time.Time, elapsed time.Duration) string {
	if b.Reachability.State == StateNotObserved {
		why := strings.TrimSuffix(reasonLabel(b.Reachability.Code), ", not observed")
		if why == "" {
			return "not observed"
		}
		return why
	}
	gaps := fmt.Sprintf("%d gaps", b.Observation.Gaps)
	if b.Observation.Gaps == 1 {
		gaps = "1 gap"
	}
	if b.Observation.Since != nil {
		if t, err := time.Parse(time.RFC3339, *b.Observation.Since); err == nil && !generatedAt.IsZero() {
			return fmt.Sprintf("since %s · %s", FormatAge(generatedAt.Sub(t).Milliseconds()+elapsed.Milliseconds()), gaps)
		}
		return fmt.Sprintf("since %s · %s", *b.Observation.Since, gaps)
	}
	return gaps
}

func buildTimeline(s Snapshot, generatedAt time.Time, elapsed time.Duration) TimelineDisplay {
	out := TimelineDisplay{
		Ticks: []TimelineTick{},
		Lanes: []TimelineLane{},
	}
	backendByID := make(map[string]Backend, len(s.Backends))
	for _, b := range s.Backends {
		backendByID[b.ID] = b
	}

	var localModels []Model
	for _, m := range s.Models {
		if m.Residency.State == StateNotObserved {
			continue
		}
		localModels = append(localModels, m)
	}
	if len(localModels) == 0 {
		return out
	}

	var endTime, startTime time.Time
	if !generatedAt.IsZero() {
		endTime = generatedAt.Add(elapsed)
	}
	considerStart := func(raw *string) {
		if raw == nil || *raw == "" {
			return
		}
		t, err := time.Parse(time.RFC3339, *raw)
		if err != nil {
			return
		}
		if !endTime.IsZero() && t.After(endTime) {
			return
		}
		if startTime.IsZero() || t.Before(startTime) {
			startTime = t
		}
	}
	for _, m := range localModels {
		if b, ok := backendByID[m.Provider]; ok {
			considerStart(b.Observation.Since)
		}
		considerStart(m.Residency.FirstObserved)
		if m.Loads != nil {
			considerStart(m.Loads.Since)
			for _, tr := range m.Loads.Transitions {
				at := tr.At
				considerStart(&at)
			}
		}
	}

	span := time.Duration(0)
	if !startTime.IsZero() && !endTime.IsZero() && endTime.After(startTime) {
		span = endTime.Sub(startTime)
		out.SpanLabel = FormatAge(span.Milliseconds())
		clockFmt := "15:04"
		if span < 2*time.Minute {
			clockFmt = "15:04:05"
		}
		for i := 0; i <= 4; i++ {
			pos := float64(i) / 4.0
			tkTime := startTime.Add(time.Duration(float64(span) * pos)).UTC()
			lbl := tkTime.Format(clockFmt)
			switch i {
			case 0:
				lbl += " (start)"
			case 4:
				lbl += " (now)"
			}
			out.Ticks = append(out.Ticks, TimelineTick{Pos: pos, Label: lbl})
		}
	} else {
		out.SpanLabel = "since start"
		out.Ticks = []TimelineTick{
			{Pos: 0, Label: "start"},
			{Pos: 1, Label: "now"},
		}
	}

	for _, m := range localModels {
		b := backendByID[m.Provider]
		backendDown := b.Reachability.State == ReachUnreachable
		if backendDown {
			out.HasError = true
		}
		lane := TimelineLane{
			ID:           m.ID,
			Provider:     m.Provider,
			BackendModel: m.BackendModel,
			Configured:   m.Configured,
			Segments:     buildLaneSegments(m, b, backendDown, startTime, endTime, span),
		}
		out.Lanes = append(out.Lanes, lane)
	}
	return out
}

func buildLaneSegments(m Model, b Backend, backendDown bool, startTime, endTime time.Time, span time.Duration) []TimelineSegment {
	termState := m.Residency.State
	if backendDown {
		termState = "error"
	} else if m.Residency.Stale {
		termState = StateUnknown
	}
	if termState == "" {
		termState = StateUnknown
	}

	type parsedTr struct {
		to  string
		at  time.Time
		pos float64
	}
	var trs []parsedTr
	if m.Loads != nil && span > 0 && !startTime.IsZero() {
		for _, tr := range m.Loads.Transitions {
			t, err := time.Parse(time.RFC3339, tr.At)
			if err != nil {
				continue
			}
			if t.Before(startTime) {
				t = startTime
			}
			if !endTime.IsZero() && t.After(endTime) {
				t = endTime
			}
			pos := float64(t.Sub(startTime)) / float64(span)
			if pos < 0 {
				pos = 0
			}
			if pos > 1 {
				pos = 1
			}
			trs = append(trs, parsedTr{to: tr.To, at: t.UTC(), pos: pos})
		}
		slices.SortFunc(trs, func(a, c parsedTr) int {
			if a.at.Before(c.at) {
				return -1
			}
			if a.at.After(c.at) {
				return 1
			}
			return 0
		})
	}

	var bSince time.Time
	var bSincePos float64
	hasBSince := false
	if b.Observation.Since != nil && *b.Observation.Since != "" && span > 0 && !startTime.IsZero() {
		if t, err := time.Parse(time.RFC3339, *b.Observation.Since); err == nil {
			bSince = t.UTC()
			hasBSince = true
			if bSince.After(startTime) {
				clamped := bSince
				if !endTime.IsZero() && clamped.After(endTime) {
					clamped = endTime
				}
				bSincePos = float64(clamped.Sub(startTime)) / float64(span)
				if bSincePos < 0 {
					bSincePos = 0
				}
				if bSincePos > 1 {
					bSincePos = 1
				}
			}
		}
	}

	clockFmt := "15:04"
	if span > 0 && span < 2*time.Minute {
		clockFmt = "15:04:05"
	}

	if len(trs) == 0 {
		if hasBSince && b.Observation.Gaps == 0 && bSincePos > 0.001 && bSincePos < 0.999 &&
			termState != StateUnknown && termState != "error" {
			return []TimelineSegment{
				{
					From:  0,
					To:    bSincePos,
					State: StateUnknown,
					Note:  "Prior state unknown (before " + bSince.Format(clockFmt) + ")",
				},
				{
					From:  bSincePos,
					To:    1,
					State: termState,
					Note:  laneNote(m, termState),
				},
			}
		}
		return []TimelineSegment{{
			From:  0,
			To:    1,
			State: termState,
			Note:  laneNote(m, termState),
		}}
	}

	var segs []TimelineSegment
	if trs[0].pos > 0.001 {
		canConfirmPriorUnloaded := b.Runtime.Kind == "llama-swap" &&
			b.Observation.Gaps == 0 &&
			m.Loads != nil && m.Loads.Gaps == 0 && len(m.Loads.Transitions) < 20 &&
			m.Residency.Reason == nil &&
			(trs[0].to == StateLoaded || trs[0].to == StateLoading)
		if canConfirmPriorUnloaded && hasBSince && bSincePos > 0.001 {
			if bSincePos < trs[0].pos-0.001 {
				segs = append(segs, TimelineSegment{
					From:  0,
					To:    bSincePos,
					State: StateUnknown,
					Note:  "Prior state unknown (before " + bSince.Format(clockFmt) + ")",
				})
				segs = append(segs, TimelineSegment{
					From:  bSincePos,
					To:    trs[0].pos,
					State: StateUnloaded,
					Note:  "Confirmed unloaded before " + trs[0].at.Format(clockFmt),
				})
			} else {
				segs = append(segs, TimelineSegment{
					From:  0,
					To:    trs[0].pos,
					State: StateUnknown,
					Note:  "Prior state unknown",
				})
			}
		} else {
			initState := StateUnknown
			initNote := "Prior state unknown"
			if canConfirmPriorUnloaded {
				initState = StateUnloaded
				initNote = "Confirmed unloaded before " + trs[0].at.Format(clockFmt)
			}
			segs = append(segs, TimelineSegment{
				From:  0,
				To:    trs[0].pos,
				State: initState,
				Note:  initNote,
			})
		}
	}

	for i, tr := range trs {
		isLast := i == len(trs)-1
		nextPos := 1.0
		var note string
		if !isLast {
			nextPos = trs[i+1].pos
			note = fmt.Sprintf("%s %s → %s", tr.to, tr.at.Format(clockFmt), trs[i+1].at.Format(clockFmt))
		} else {
			note = fmt.Sprintf("%s since %s", tr.to, tr.at.Format(clockFmt))
		}
		if !isLast && nextPos-tr.pos < 0.001 {
			continue
		}
		segState := tr.to
		if isLast {
			if backendDown || m.Residency.Stale {
				segState = termState
				note = laneNote(m, termState)
			} else if segState != termState {
				// Current residency diverged from the last recorded transition
				// (for example across a collector breakPeriod() observation gap).
				// Mark the gap interval unknown when a post-gap observation
				// baseline timestamp is available, then show current termState.
				if hasBSince && bSincePos > tr.pos+0.001 && bSincePos < 0.999 {
					segs = append(segs, TimelineSegment{
						From:  tr.pos,
						To:    bSincePos,
						State: StateUnknown,
						Note:  "State unknown across observation gap",
					})
					segs = append(segs, TimelineSegment{
						From:  bSincePos,
						To:    1.0,
						State: termState,
						Note:  laneNote(m, termState),
					})
					continue
				}
				segState = termState
				note = laneNote(m, termState)
			}
		}
		segs = append(segs, TimelineSegment{
			From:  tr.pos,
			To:    nextPos,
			State: segState,
			Note:  note,
		})
	}

	if len(segs) == 0 {
		return []TimelineSegment{{
			From:  0,
			To:    1,
			State: termState,
			Note:  laneNote(m, termState),
		}}
	}
	return segs
}

func laneNote(m Model, state string) string {
	switch state {
	case "error":
		if m.Residency.LastState != nil {
			return fmt.Sprintf("Backend unreachable — degraded to unknown (last: %s)", *m.Residency.LastState)
		}
		return "Backend unreachable — degraded to unknown"
	case StateLoaded:
		return "Currently observed loaded"
	case StateUnloaded:
		return "Confirmed unloaded"
	case StateLoading:
		return "Currently loading"
	case StateUnloading:
		return "Currently unloading"
	default:
		if why := reasonLabel(m.Residency.Reason); why != "" {
			return "Unknown — " + why
		}
		return "Residency unknown (never guessed as unloaded)"
	}
}

func buildOpsFinding(s Snapshot, tl TimelineDisplay) OpsFindingDisplay {
	// Collect multi-model swap evidence on local providers.
	type provSwaps struct {
		provider string
		models   []string
		loads    int
	}
	byProv := map[string]*provSwaps{}
	var provOrder []string
	var loadedCount, reachableLocal int
	var unreachableIDs []string

	for _, b := range s.Backends {
		if b.Hosting != "local" {
			continue
		}
		switch b.Reachability.State {
		case ReachOK:
			reachableLocal++
		case ReachUnreachable:
			unreachableIDs = append(unreachableIDs, b.ID)
		}
	}

	totalLoads := 0
	for _, m := range s.Models {
		if m.Residency.State == StateLoaded {
			loadedCount++
		}
		if m.Loads != nil && m.Loads.Count > 0 {
			totalLoads += m.Loads.Count
			ps, ok := byProv[m.Provider]
			if !ok {
				ps = &provSwaps{provider: m.Provider}
				byProv[m.Provider] = ps
				provOrder = append(provOrder, m.Provider)
			}
			ps.models = append(ps.models, m.BackendModel)
			ps.loads += m.Loads.Count
		}
	}

	var topSwap *provSwaps
	for _, p := range provOrder {
		ps := byProv[p]
		if len(ps.models) >= 2 && ps.loads >= 3 {
			if topSwap == nil || ps.loads > topSwap.loads {
				topSwap = ps
			}
		}
	}

	spanSuffix := ""
	if tl.SpanLabel != "" && tl.SpanLabel != "since start" {
		spanSuffix = " in " + tl.SpanLabel
	}

	if len(unreachableIDs) > 0 {
		msg := fmt.Sprintf("Local backend %s is unreachable — affected models degraded to unknown (never guessed as unloaded).", strings.Join(unreachableIDs, ", "))
		if topSwap != nil {
			msg += fmt.Sprintf(" On %s, %s alternated %d observed loads%s.", topSwap.provider, strings.Join(topSwap.models, " and "), topSwap.loads, spanSuffix)
		}
		return OpsFindingDisplay{Lead: "Finding:", Tone: "err", Text: msg}
	}

	for _, a := range s.Attention {
		if a.Severity == SevCritical || a.Severity == SevSerious {
			return OpsFindingDisplay{
				Lead: "Finding:",
				Tone: "err",
				Text: fmt.Sprintf("%s: %s", a.Subject, a.Text),
			}
		}
	}

	if topSwap != nil {
		return OpsFindingDisplay{
			Lead: "Finding:",
			Tone: "warn",
			Text: fmt.Sprintf("%s alternated %d observed loads on %s%s — possible VRAM contention between roles. Click any lane to inspect a model.",
				strings.Join(topSwap.models, " and "), topSwap.loads, topSwap.provider, spanSuffix),
		}
	}

	for _, a := range s.Attention {
		if a.Severity == SevWarning {
			return OpsFindingDisplay{
				Lead: "Finding:",
				Tone: "warn",
				Text: fmt.Sprintf("%s: %s", a.Subject, a.Text),
			}
		}
	}

	if loadedCount > 0 {
		modelWord := "models"
		if loadedCount == 1 {
			modelWord = "model"
		}
		backendWord := "backends"
		if reachableLocal == 1 {
			backendWord = "backend"
		}
		return OpsFindingDisplay{
			Lead: "Finding:",
			Tone: "",
			Text: fmt.Sprintf("%d local %s currently loaded across %d reachable %s (%d observed loads%s). Click any lane or row to inspect provenance and latency.",
				loadedCount, modelWord, reachableLocal, backendWord, totalLoads, spanSuffix),
		}
	}

	if reachableLocal > 0 {
		backendWord := "backends"
		if reachableLocal == 1 {
			backendWord = "backend"
		}
		return OpsFindingDisplay{
			Lead: "Finding:",
			Tone: "",
			Text: fmt.Sprintf("%d local %s reachable; no models currently observed loaded. Click any row to inspect provenance and statistics.", reachableLocal, backendWord),
		}
	}

	return OpsFindingDisplay{
		Lead: "Finding:",
		Tone: "",
		Text: "Waiting for initial observations from configured local backends. Remote endpoints are never contacted.",
	}
}
