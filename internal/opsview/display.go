package opsview

import (
	"fmt"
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
	ConfigRevisionShort string           `json:"config_revision_short"`
	BackendSummary      string           `json:"backend_summary"`
	Backends            []BackendDisplay `json:"backends"`
	Models              []ModelDisplay   `json:"models"`
	CoverageNote        string           `json:"coverage_note"`
}

// BackendDisplay holds formatted display fields for one Backend in
// Snapshot.Backends order.
type BackendDisplay struct {
	ID           string `json:"id"`
	Summary      string `json:"summary"`
	RetryText    string `json:"retry_text"`
	CheckedAgeMs *int64 `json:"checked_age_ms"`
	SupportLabel string `json:"support_label"`
	CodeLabel    string `json:"code_label"`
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

// WindowStatsDisplay holds formatted honesty strings for one stats window
// ("15m" or "1h").
type WindowStatsDisplay struct {
	Window              string `json:"window"`
	Available           bool   `json:"available"`
	Summary             string `json:"summary"`
	UnavailableReason   string `json:"unavailable_reason"`
	CallsText           string `json:"calls_text"`
	ErrorsText          string `json:"errors_text"`
	PromptProcessedText string `json:"prompt_processed_text"`
	PromptUsageText     string `json:"prompt_usage_text"`
	OutputTokensText    string `json:"output_tokens_text"`
	PrefillTPSText      string `json:"prefill_tps_text"`
	DecodeTPSText       string `json:"decode_tps_text"`
	DurationText        string `json:"duration_text"`
	CoverageText        string `json:"coverage_text"`
	Stale               bool   `json:"stale"`
	AgeMs               *int64 `json:"age_ms"`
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
		wd.ErrorsText = "n/a"
		wd.PromptProcessedText = "n/a"
		wd.PromptUsageText = "n/a"
		wd.OutputTokensText = "n/a"
		wd.PrefillTPSText = "n/a"
		wd.DecodeTPSText = "n/a"
		wd.DurationText = "n/a"
		return wd
	}
	wd.Available = true
	wd.CallsText = strconv.Itoa(*s.Calls)
	wd.ErrorsText = strconv.Itoa(*s.Errors)
	wd.PromptProcessedText = formatTokenSum(s.PromptTokensProcessed)
	wd.PromptUsageText = formatTokenSum(s.PromptTokensUsage)
	wd.OutputTokensText = formatTokenSum(s.OutputTokens)
	wd.PrefillTPSText = formatDist(s.PrefillTPS, "tok/s", 1)
	wd.DecodeTPSText = formatDist(s.DecodeTPS, "tok/s", 1)
	wd.DurationText = formatDist(s.DurationMs, "ms", 0)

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
		out.Backends = append(out.Backends, BackendDisplay{
			ID:           b.ID,
			Summary:      BackendText(b, elapsed, withRetry),
			RetryText:    RetryText(b, elapsed, withRetry),
			CheckedAgeMs: AgedMs(b.Reachability.Envelope, elapsed),
			SupportLabel: Label(b.Runtime.Support),
			CodeLabel:    reasonLabel(b.Reachability.Code),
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
	return out
}
