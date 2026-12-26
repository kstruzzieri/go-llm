package runview

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
)

type rawTelemetrySpan struct {
	SchemaVersion int     `json:"schema_version"`
	RunID         string  `json:"run_id"`
	SpanID        string  `json:"span_id"`
	ParentID      string  `json:"parent_id"`
	Kind          string  `json:"kind"`
	Step          int     `json:"step"`
	StartedAt     string  `json:"started_at"`
	DurationMS    float64 `json:"duration_ms"`

	// run span fields
	Steps            int     `json:"steps"`
	Status           string  `json:"status"`
	StopReason       string  `json:"stop_reason"`
	MaxUsedPct       float64 `json:"max_used_pct"`
	MaxPressureLevel string  `json:"max_pressure_level"`
	SecretFindings   int     `json:"secret_findings"`
	Compactions      int     `json:"compactions"`
	FenceRotations   int     `json:"fence_rotations"`

	// model_step fields
	Model         string        `json:"model"`
	PlannedModel  string        `json:"planned_model"`
	FallbacksUsed int           `json:"fallbacks_used"`
	WasSticky     bool          `json:"was_sticky"`
	Usage         *SpanUsage    `json:"usage"`
	Pressure      *SpanPressure `json:"pressure"`

	// tool_call fields
	Name                   string `json:"name"`
	Effect                 string `json:"effect"`
	Invoked                bool   `json:"invoked"`
	Denied                 bool   `json:"denied"`
	AutoApproved           bool   `json:"auto_approved"`
	ApprovalMode           string `json:"approval_mode"`
	IsError                bool   `json:"is_error"`
	Truncated              bool   `json:"truncated"`
	ContentBytes           int    `json:"content_bytes"`
	DelegatedModel         string `json:"delegated_model"`
	DelegatedPlannedModel  string `json:"delegated_planned_model"`
	DelegatedFallbacksUsed int    `json:"delegated_fallbacks_used"`

	// runtime_stage fields
	Stage           string  `json:"stage"`
	Level           string  `json:"level"`
	Cause           string  `json:"cause"`
	Mitigation      string  `json:"mitigation"`
	Outcome         string  `json:"outcome"`
	UsedPct         float64 `json:"used_pct"`
	UsedPctDelta    float64 `json:"used_pct_delta"`
	InputTokens     int     `json:"input_tokens"`
	InputBudget     int     `json:"input_budget"`
	Evicted         int     `json:"evicted"`
	AnchorOmissions int     `json:"anchor_omissions"`

	// context_assembly fields
	MaxTokens          int            `json:"max_tokens"`
	UsedTokens         int            `json:"used_tokens"`
	FreeTokens         int            `json:"free_tokens"`
	Subjects           int            `json:"subjects"`
	Rendered           int            `json:"rendered"`
	Omitted            int            `json:"omitted"`
	VerbatimShortfalls int            `json:"verbatim_shortfalls"`
	RenderedBytes      int            `json:"rendered_bytes"`
	ByDecision         map[string]int `json:"by_decision"`
	ByOmissionReason   map[string]int `json:"by_omission_reason"`
}

type runAccumulator struct {
	runID         string
	lastLineIndex int
	runSpan       *rawTelemetrySpan
	children      []rawTelemetrySpan
	spansDropped  bool
	earliestChild time.Time
}

func (r *Reader) resolveDataDirBase() (string, error) {
	if r.dataDirBase != "" {
		return r.dataDirBase, nil
	}
	return datadir.Base(r.getenv)
}

func (r *Reader) canonicalWorkspace() (string, error) {
	if r.workspaceRoot == "" {
		return "", errors.New("workspace root unavailable")
	}
	return agenttools.CanonicalWorkspaceRoot(r.workspaceRoot)
}

func (r *Reader) readTelemetry() TelemetrySnapshot {
	out := TelemetrySnapshot{
		State:       TelemetryStateNotPresent,
		ScopeNotice: TelemetryScopeNotice,
		Runs:        []RunSummary{},
	}

	base, err := r.resolveDataDirBase()
	if err != nil {
		out.State = TelemetryStateUnavailable
		return out
	}
	golemDir := filepath.Join(base, "golem")
	if strings.HasPrefix(golemDir, "//") || strings.HasPrefix(golemDir, `\\`) {
		out.State = TelemetryStateUnsafePath
		return out
	}
	if ws, wsErr := r.canonicalWorkspace(); wsErr == nil {
		if pathguard.ValidateOutside(golemDir, ws) != nil {
			out.State = TelemetryStateUnsafePath
			return out
		}
	}

	root, err := os.OpenRoot(golemDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.State = TelemetryStateNotPresent
			return out
		}
		out.State = TelemetryStateUnavailable
		return out
	}
	defer func() { _ = root.Close() }()

	lstatInfo, err := root.Lstat("telemetry.jsonl")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.State = TelemetryStateNotPresent
			return out
		}
		out.State = TelemetryStateUnavailable
		return out
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		out.State = TelemetryStateUnavailable
		return out
	}

	f, err := root.Open("telemetry.jsonl")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.State = TelemetryStateNotPresent
			return out
		}
		out.State = TelemetryStateUnavailable
		return out
	}
	defer func() { _ = f.Close() }()

	fstatInfo, err := f.Stat()
	if err != nil || !fstatInfo.Mode().IsRegular() || !os.SameFile(lstatInfo, fstatInfo) {
		out.State = TelemetryStateUnavailable
		return out
	}

	size := fstatInfo.Size()
	if size == 0 {
		out.State = TelemetryStateEmpty
		return out
	}

	if size > maxTelemetryTailBytes {
		if _, err := f.Seek(size-maxTelemetryTailBytes, io.SeekStart); err != nil {
			out.State = TelemetryStateUnavailable
			return out
		}
		out.TailTruncated = true
	}

	br := bufio.NewReaderSize(f, maxTelemetryLineBytes)
	if out.TailTruncated {
		// Discard partial first line after seeking past byte 0.
		if _, err := discardLine(br); err != nil && !errors.Is(err, io.EOF) {
			out.State = TelemetryStateUnavailable
			return out
		}
	}

	accum := make(map[string]*runAccumulator)
	lineIdx := 0
	for {
		line, oversized, err := readBoundedLine(br, maxTelemetryLineBytes)
		if err != nil && !errors.Is(err, io.EOF) {
			out.State = TelemetryStateUnavailable
			return out
		}
		if oversized {
			out.MalformedLines++
		} else if trimmed := strings.TrimSpace(line); trimmed != "" {
			lineIdx++
			var raw rawTelemetrySpan
			if jerr := json.Unmarshal([]byte(trimmed), &raw); jerr != nil || raw.RunID == "" || raw.Kind == "" || raw.SchemaVersion != agenttrace.SchemaVersion {
				out.MalformedLines++
			} else {
				acc := accum[raw.RunID]
				if acc == nil {
					acc = &runAccumulator{runID: raw.RunID}
					accum[raw.RunID] = acc
				}
				acc.lastLineIndex = lineIdx
				if raw.Kind == "run" {
					cp := raw
					acc.runSpan = &cp
				} else {
					if raw.StartedAt != "" {
						if ts, perr := time.Parse(time.RFC3339Nano, raw.StartedAt); perr == nil {
							if acc.earliestChild.IsZero() || ts.Before(acc.earliestChild) {
								acc.earliestChild = ts
							}
						}
					}
					if len(acc.children) < maxSpansPerRun {
						acc.children = append(acc.children, raw)
					} else {
						acc.spansDropped = true
					}
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}

	out.TotalRunsObserved = len(accum)
	if len(accum) == 0 {
		out.State = TelemetryStateEmpty
		return out
	}

	type sortableRun struct {
		summary   RunSummary
		sortTime  time.Time
		lineIndex int
	}
	runs := make([]sortableRun, 0, len(accum))
	for _, acc := range accum {
		summary, sortTime := buildRunSummary(acc, out.TailTruncated)
		runs = append(runs, sortableRun{
			summary:   summary,
			sortTime:  sortTime,
			lineIndex: acc.lastLineIndex,
		})
	}
	slices.SortFunc(runs, func(a, b sortableRun) int {
		if !a.sortTime.IsZero() && !b.sortTime.IsZero() {
			if c := b.sortTime.Compare(a.sortTime); c != 0 {
				return c
			}
		} else if !a.sortTime.IsZero() {
			return -1
		} else if !b.sortTime.IsZero() {
			return 1
		}
		if c := cmp.Compare(b.lineIndex, a.lineIndex); c != 0 {
			return c
		}
		return cmp.Compare(b.summary.RunID, a.summary.RunID)
	})
	if len(runs) > maxRetainedRuns {
		runs = runs[:maxRetainedRuns]
		out.RunsTruncated = true
	}

	out.Runs = make([]RunSummary, 0, len(runs))
	for _, sr := range runs {
		out.Runs = append(out.Runs, sr.summary)
	}
	out.State = TelemetryStateOK
	return out
}

func discardLine(br *bufio.Reader) (int, error) {
	n := 0
	for {
		frag, err := br.ReadSlice('\n')
		n += len(frag)
		if err == nil {
			return n, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return n, err
	}
}

// readBoundedLine reads one newline-terminated line with bufio.Reader, capping
// retained bytes at maxBytes and cleanly draining oversized lines without
// aborting the stream.
func readBoundedLine(br *bufio.Reader, maxBytes int) (string, bool, error) {
	var b strings.Builder
	oversized := false
	for {
		frag, err := br.ReadSlice('\n')
		if !oversized {
			if b.Len()+len(frag) > maxBytes {
				oversized = true
				b.Reset()
			} else {
				b.Write(frag)
			}
		}
		if err == nil {
			if oversized {
				return "", true, nil
			}
			return b.String(), false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if oversized {
				return "", true, io.EOF
			}
			return b.String(), false, io.EOF
		}
		return "", oversized, err
	}
}

func spanKindOrder(kind string) int {
	switch kind {
	case "runtime_stage":
		return 0
	case "context_assembly":
		return 1
	case "model_step":
		return 2
	case "tool_call":
		return 3
	default:
		return 4
	}
}

func buildRunSummary(acc *runAccumulator, tailTruncated bool) (RunSummary, time.Time) {
	sum := RunSummary{
		RunID:          acc.runID,
		Status:         "incomplete",
		TimingSource:   TimingEstimated,
		SpansTruncated: acc.spansDropped,
		Providers:      []string{},
		Models:         []string{},
		Spans:          []SpanView{},
		PressurePoints: []PressurePoint{},
	}

	var runStart time.Time
	if rs := acc.runSpan; rs != nil {
		sum.Status = rs.Status
		if sum.Status == "" {
			sum.Status = "completed"
		}
		sum.StopReason = rs.StopReason
		sum.DurationMS = max(0, rs.DurationMS)
		sum.Steps = rs.Steps
		sum.MaxUsedPct = rs.MaxUsedPct
		sum.MaxPressureLevel = rs.MaxPressureLevel
		sum.SecretFindings = rs.SecretFindings
		sum.Compactions = rs.Compactions
		sum.FenceRotations = rs.FenceRotations
		if ts, err := time.Parse(time.RFC3339Nano, rs.StartedAt); err == nil {
			runStart = ts.UTC()
			s := runStart.Format(time.RFC3339Nano)
			sum.StartedAt = &s
		}
	} else if !acc.earliestChild.IsZero() {
		runStart = acc.earliestChild.UTC()
		s := runStart.Format(time.RFC3339Nano)
		sum.StartedAt = &s
	}

	// Detect whether child spans carry valid recorded started_at timestamps.
	recordedCount := 0
	for _, ch := range acc.children {
		if ch.StartedAt != "" {
			if _, err := time.Parse(time.RFC3339Nano, ch.StartedAt); err == nil {
				recordedCount++
			}
		}
	}
	useRecorded := len(acc.children) > 0 && recordedCount == len(acc.children) && !runStart.IsZero()
	if useRecorded {
		sum.TimingSource = TimingRecorded
	}

	providerSet := map[string]bool{}
	modelSet := map[string]bool{}
	compactionsByStep := map[int]int{}
	deriveMaxPressureLevel := acc.runSpan == nil || acc.runSpan.MaxPressureLevel == ""
	modelStepCount := 0
	spans := make([]SpanView, 0, len(acc.children))
	cursorMS := 0.0

	// For estimated timing, sort children deterministically by (step, kindOrder, original index).
	type indexedChild struct {
		idx   int
		raw   rawTelemetrySpan
		start time.Time
	}
	ordered := make([]indexedChild, len(acc.children))
	for i, ch := range acc.children {
		var st time.Time
		if ch.StartedAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, ch.StartedAt); err == nil {
				st = ts.UTC()
			}
		}
		ordered[i] = indexedChild{idx: i, raw: ch, start: st}
	}
	if useRecorded {
		slices.SortFunc(ordered, func(a, b indexedChild) int {
			if c := a.start.Compare(b.start); c != 0 {
				return c
			}
			if c := cmp.Compare(a.raw.Step, b.raw.Step); c != 0 {
				return c
			}
			if c := cmp.Compare(spanKindOrder(a.raw.Kind), spanKindOrder(b.raw.Kind)); c != 0 {
				return c
			}
			return cmp.Compare(a.idx, b.idx)
		})
	} else {
		slices.SortFunc(ordered, func(a, b indexedChild) int {
			if c := cmp.Compare(a.raw.Step, b.raw.Step); c != 0 {
				return c
			}
			if c := cmp.Compare(spanKindOrder(a.raw.Kind), spanKindOrder(b.raw.Kind)); c != 0 {
				return c
			}
			return cmp.Compare(a.idx, b.idx)
		})
	}

	for _, item := range ordered {
		ch := item.raw
		sv := SpanView{
			SpanID:      ch.SpanID,
			ParentID:    ch.ParentID,
			Kind:        ch.Kind,
			Step:        ch.Step,
			DurationMS:  max(0, ch.DurationMS),
			PointMarker: ch.Kind == "runtime_stage" || ch.Kind == "context_assembly",
		}
		if !item.start.IsZero() {
			s := item.start.Format(time.RFC3339Nano)
			sv.StartedAt = &s
		}
		if useRecorded {
			offset := float64(item.start.Sub(runStart)) / float64(time.Millisecond)
			if offset < 0 {
				offset = 0
			}
			sv.OffsetMS = offset
		} else {
			sv.OffsetMS = cursorMS
			if !sv.PointMarker {
				cursorMS += sv.DurationMS
			}
		}

		switch ch.Kind {
		case "model_step":
			modelStepCount++
			ch.Model = workbenchfmt.Selector(ch.Model)
			sv.Model = ch.Model
			sv.PlannedModel = workbenchfmt.Selector(ch.PlannedModel)
			sv.FallbacksUsed = ch.FallbacksUsed
			sv.WasSticky = ch.WasSticky
			sum.FallbacksUsed += ch.FallbacksUsed
			if prov, bm, ok := splitModelSelector(ch.Model); ok {
				sv.Provider = prov
				sv.BackendModel = bm
				providerSet[prov] = true
			}
			if ch.Model != "" {
				modelSet[ch.Model] = true
				if sum.PrimaryModel == "" {
					sum.PrimaryModel = ch.Model
				}
				sv.Label = ch.Model
			} else {
				sv.Label = "model step"
			}
			if ch.Usage != nil {
				u := *ch.Usage
				sv.Usage = &u
				sum.PromptTokens += u.Prompt
				sum.CompletionTokens += u.Completion
				if u.CachedReported {
					sum.CachedReported = true
					sum.CachedTokens += u.Cached
					sum.CacheMeasuredPromptTokens += u.Prompt
				}
				if u.CacheWriteReported {
					sum.CacheWriteReported = true
					sum.CacheWriteTokens += u.CacheWrite
				}
			}
			if ch.Pressure != nil {
				p := *ch.Pressure
				sv.Pressure = &p
				if p.UsedPct > sum.MaxUsedPct {
					sum.MaxUsedPct = p.UsedPct
				}
				if deriveMaxPressureLevel {
					raisePressureLevel(&sum.MaxPressureLevel, p.Level)
				}
				if p.Compactions > compactionsByStep[ch.Step] {
					compactionsByStep[ch.Step] = p.Compactions
				}
			}
			// Append pressure & cache point for model_step chart.
			pt := PressurePoint{
				Step:     ch.Step,
				OffsetMS: sv.OffsetMS,
			}
			if ch.Pressure != nil {
				pt.UsedPct = ch.Pressure.UsedPct
				pt.Level = ch.Pressure.Level
				pt.InputTokens = ch.Pressure.InputTokens
				pt.InputBudget = ch.Pressure.InputBudget
				pt.Mitigation = ch.Pressure.Mitigation
				pt.Compactions = ch.Pressure.Compactions
			}
			if ch.Usage != nil && ch.Usage.CachedReported {
				pt.CachedReported = true
				if ch.Usage.Prompt > 0 {
					ratio := float64(ch.Usage.Cached) / float64(ch.Usage.Prompt)
					if ratio > 1 {
						ratio = 1
					}
					if ratio < 0 {
						ratio = 0
					}
					pt.CachedRatio = &ratio
				} else {
					zero := 0.0
					pt.CachedRatio = &zero
				}
			}
			sum.PressurePoints = append(sum.PressurePoints, pt)

		case "tool_call":
			sum.ToolCalls++
			if ch.IsError {
				sum.ToolErrors++
			}
			if ch.Denied {
				sum.ToolDenied++
			}
			sv.ToolName = ch.Name
			sv.Label = ch.Name
			if sv.Label == "" {
				sv.Label = "tool_call"
			}
			sv.Effect = ch.Effect
			sv.Invoked = ch.Invoked
			sv.Denied = ch.Denied
			sv.AutoApproved = ch.AutoApproved
			sv.ApprovalMode = ch.ApprovalMode
			sv.IsError = ch.IsError
			sv.Truncated = ch.Truncated
			sv.ContentBytes = ch.ContentBytes
			ch.DelegatedModel = workbenchfmt.Selector(ch.DelegatedModel)
			sv.DelegatedModel = ch.DelegatedModel
			sv.DelegatedPlannedModel = workbenchfmt.Selector(ch.DelegatedPlannedModel)
			sv.DelegatedFallbacksUsed = ch.DelegatedFallbacksUsed
			sum.FallbacksUsed += ch.DelegatedFallbacksUsed
			if ch.DelegatedModel != "" {
				modelSet[ch.DelegatedModel] = true
				if prov, _, ok := splitModelSelector(ch.DelegatedModel); ok {
					providerSet[prov] = true
				}
			}

		case "runtime_stage":
			sv.Stage = ch.Stage
			sv.Label = ch.Stage
			if sv.Label == "" {
				sv.Label = "runtime_stage"
			}
			sv.Outcome = ch.Outcome
			sv.UsedPctDelta = ch.UsedPctDelta
			sv.DurationMS = 0
			sv.Pressure = &SpanPressure{
				UsedPct:         ch.UsedPct,
				Evicted:         ch.Evicted,
				Compactions:     ch.Compactions,
				AnchorOmissions: ch.AnchorOmissions,
				Level:           ch.Level,
				Cause:           ch.Cause,
				Mitigation:      ch.Mitigation,
				InputTokens:     ch.InputTokens,
				InputBudget:     ch.InputBudget,
			}
			if ch.UsedPct > sum.MaxUsedPct {
				sum.MaxUsedPct = ch.UsedPct
			}
			if deriveMaxPressureLevel {
				raisePressureLevel(&sum.MaxPressureLevel, ch.Level)
			}
			if ch.Compactions > compactionsByStep[ch.Step] {
				compactionsByStep[ch.Step] = ch.Compactions
			}

		case "context_assembly":
			sv.Label = "context_assembly"
			sv.DurationMS = 0
			sv.MaxTokens = ch.MaxTokens
			sv.UsedTokens = ch.UsedTokens
			sv.FreeTokens = ch.FreeTokens
			sv.Subjects = ch.Subjects
			sv.Rendered = ch.Rendered
			sv.Omitted = ch.Omitted
			sv.VerbatimShortfalls = ch.VerbatimShortfalls
			sv.RenderedBytes = ch.RenderedBytes
			if len(ch.ByDecision) > 0 {
				sv.ByDecision = ch.ByDecision
			}
			if len(ch.ByOmissionReason) > 0 {
				sv.ByOmissionReason = ch.ByOmissionReason
			}

		default:
			sv.Label = ch.Kind
		}

		spans = append(spans, sv)
	}

	if acc.runSpan == nil {
		sum.Steps = modelStepCount
		for _, c := range compactionsByStep {
			sum.Compactions += c
		}
		maxEnd := 0.0
		for _, sp := range spans {
			if end := sp.OffsetMS + sp.DurationMS; end > maxEnd {
				maxEnd = end
			}
		}
		sum.DurationMS = maxEnd
	} else {
		if acc.runSpan.Steps > modelStepCount {
			sum.SpansTruncated = true
		}
		if tailTruncated && len(spans) == 0 && acc.runSpan.Steps > 0 {
			sum.SpansTruncated = true
		}
	}

	if sum.MaxPressureLevel == "" {
		sum.MaxPressureLevel = "ok"
	}
	for p := range providerSet {
		sum.Providers = append(sum.Providers, p)
	}
	slices.Sort(sum.Providers)
	for m := range modelSet {
		sum.Models = append(sum.Models, m)
	}
	slices.Sort(sum.Models)
	sum.Spans = spans
	return sum, runStart
}

func splitModelSelector(selector string) (provider, backendModel string, ok bool) {
	prov, rest, found := strings.Cut(selector, "/")
	if !found || prov == "" || rest == "" {
		return "", "", false
	}
	return prov, rest, true
}

func pressureLevelRank(level string) int {
	switch level {
	case "ok":
		return 1
	case "watch":
		return 2
	case "warn":
		return 3
	case "critical":
		return 4
	default:
		return 0
	}
}

func raisePressureLevel(dst *string, candidate string) {
	if candidate == "" {
		return
	}
	if *dst == "" || pressureLevelRank(candidate) > pressureLevelRank(*dst) {
		*dst = candidate
	}
}
