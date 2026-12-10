package opsview

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/opsbackend"
)

func TestBuildBoardDisplayGolden(t *testing.T) {
	b := healthyLlamaSwap()
	b.Surfaces = []opsbackend.Surface{{Name: "running", LastSuccess: now}, {Name: "models", LastError: opsbackend.CodeMalformed}}
	b.Models[0].Transitions = []opsbackend.Transition{{To: StateLoaded, At: now.Add(-14 * time.Minute)}}
	s := Build(input(ModeServe, b, remote()))
	d := BuildBoardDisplay(s, 0)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(d); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "display.golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v\ngot:\n%s", err, buf.String())
	}
	if !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("golden mismatch; run go test ./internal/opsview -run TestBuildBoardDisplayGolden -update\ngot:\n%s", buf.String())
	}
}

func TestBoardUsedByRoleLabels(t *testing.T) {
	snapshot := Snapshot{Models: []Model{{
		Configured: true,
		UsedBy: []UsedBy{
			{UseCase: "chat", Role: "chat"},
			{UseCase: "embedding", Role: "embed"},
			{UseCase: "review", Role: "coding", IsFallback: true},
		},
	}}}
	model := BuildBoardDisplay(snapshot, 0).Models[0]
	if want := []string{"chat", "embedding (role: embed)", "review (role: coding) (fallback)"}; !slices.Equal(model.UsedByLabels, want) {
		t.Errorf("workbench binding labels = %q, want %q", model.UsedByLabels, want)
	}
	if want := "chat, embedding, review (fallback)"; model.UsedByText != want {
		t.Errorf("terminal used-by column = %q, want %q", model.UsedByText, want)
	}
}

func TestBuildBoardDisplayStatsHonesty(t *testing.T) {
	unconfirmed := ReasonUnconfirmed
	noValues := ReasonNoValues
	tooFew := ReasonTooFewSamples
	zero := 0
	calls := 12
	errs := 1
	p50 := 41.3
	age := int64(3000)

	s := Snapshot{
		Version:     1,
		Mode:        ModeServe,
		GeneratedAt: "2026-10-05T10:00:00.000Z",
		Backends:    []Backend{},
		Models: []Model{
			{
				ID: "llamacpp/alias", Provider: "llamacpp", BackendModel: "alias", Configured: true,
				UsedBy: []UsedBy{},
				Stats: []Stats{{
					Window:     "1h",
					DurationMs: Dist{Reason: &unconfirmed},
					Coverage:   Coverage{RetainedRows: 4, State: CoverageUnknown, Reason: CovRetentionStartUnknown},
				}},
			},
			{
				ID: "llamacpp/empty-ring", Provider: "llamacpp", BackendModel: "empty-ring", Configured: true,
				UsedBy: []UsedBy{},
				Stats: []Stats{{
					Window:     "1h",
					DurationMs: Dist{Reason: &noValues},
					Coverage:   Coverage{State: CoverageUnknown, Reason: CovEmpty},
				}},
			},
			{
				ID: "llamacpp/measured-zero", Provider: "llamacpp", BackendModel: "measured-zero", Configured: true,
				UsedBy: []UsedBy{},
				Stats: []Stats{{
					Window:     "1h",
					Calls:      &zero,
					Errors:     &zero,
					DurationMs: Dist{Reason: &tooFew},
					Coverage:   Coverage{RetainedRows: 5, State: CoverageUnknown, Reason: CovWithinRetained},
				}},
			},
			{
				ID: "llamacpp/stale-stats", Provider: "llamacpp", BackendModel: "stale-stats", Configured: true,
				UsedBy: []UsedBy{},
				Stats: []Stats{{
					Window:    "1h",
					Envelope:  Envelope{Source: "llama-swap /api/metrics", Stale: true, AgeMs: &age},
					Calls:     &calls,
					Errors:    &errs,
					DecodeTPS: Dist{P50: &p50, N: 10, Reason: &tooFew},
					Coverage:  Coverage{RetainedRows: 40, State: CoverageIncomplete, Reason: CovEvicted},
				}},
			},
		},
		Attention: []Attention{},
	}

	d := BuildBoardDisplay(s, 0)
	if len(d.Models) != 4 {
		t.Fatalf("len(Models) = %d, want 4", len(d.Models))
	}

	// Alias: null calls/errors uses DurationMs.Reason (unconfirmed_model_id), NOT ring's coverage reason.
	aliasSt := d.Models[0].Stats[0]
	if aliasSt.Available {
		t.Fatal("alias stats marked Available = true, want false")
	}
	if aliasSt.Summary != "n/a (not confirmed as a llama-swap model ID)" {
		t.Fatalf("alias summary = %q", aliasSt.Summary)
	}
	if strings.Contains(aliasSt.Summary, "retention start unknown") {
		t.Fatalf("alias summary leaked ring coverage reason: %q", aliasSt.Summary)
	}
	if aliasSt.CallsText != "n/a" || aliasSt.ErrorsText != "n/a" {
		t.Fatalf("alias calls/errors = (%q, %q), want (n/a, n/a)", aliasSt.CallsText, aliasSt.ErrorsText)
	}

	// Empty ring: no_available_values defers to coverage reason (empty_ring).
	emptySt := d.Models[1].Stats[0]
	if emptySt.Available {
		t.Fatal("empty-ring stats marked Available = true, want false")
	}
	if emptySt.Summary != "n/a (no retained rows)" {
		t.Fatalf("empty-ring summary = %q", emptySt.Summary)
	}

	// Measured zero: distinct from null unavailable!
	zeroSt := d.Models[2].Stats[0]
	if !zeroSt.Available {
		t.Fatal("measured-zero stats marked Available = false, want true")
	}
	if zeroSt.CallsText != "0" || zeroSt.ErrorsText != "0" {
		t.Fatalf("measured-zero calls/errors = (%q, %q), want (0, 0)", zeroSt.CallsText, zeroSt.ErrorsText)
	}
	if !strings.HasPrefix(zeroSt.Summary, "0 calls, 0 errors;") {
		t.Fatalf("measured-zero summary = %q", zeroSt.Summary)
	}

	// Stale retained history: clearly flagged stale in both Summary and CoverageText.
	staleSt := d.Models[3].Stats[0]
	if !staleSt.Stale {
		t.Fatal("stale stats Stale = false, want true")
	}
	if !strings.Contains(staleSt.Summary, "12 calls, 1 errors; decode p50 41.3 tok/s (n=10); retained history incomplete (stale)") {
		t.Fatalf("stale summary = %q", staleSt.Summary)
	}
	if staleSt.DecodeTPSText != "p50 41.3 tok/s (n=10) (p95: too few samples)" {
		t.Fatalf("stale DecodeTPSText = %q", staleSt.DecodeTPSText)
	}
	if !strings.Contains(staleSt.CoverageText, "(stale)") {
		t.Fatalf("stale coverage text = %q, want (stale)", staleSt.CoverageText)
	}
}

func TestBuildBoardDisplayRichFieldsElapsedAndBackendSummary(t *testing.T) {
	rev := "1234567890abcdef"
	noSample := ReasonNoSample
	staleReason := ReasonStale
	lastLoaded := StateLoaded
	firstObs := "2026-10-05T09:50:00.000Z"
	expires := "2026-10-05T10:05:00.000Z"
	age := int64(2000)
	calls, errs := 25, 0
	pSum, uSum, oSum := int64(12000), int64(400), int64(3200)
	p50, p95 := 850.4, 1120.8
	dur50, dur95 := 4100.0, 9200.0

	s := Snapshot{
		Version:     1,
		Mode:        ModeServe,
		GeneratedAt: "2026-10-05T10:00:00.000Z",
		Config:      ConfigView{Source: "file", Ready: true, Revision: &rev, Diagnostics: []Diagnostic{}},
		Backends: []Backend{
			{ID: "a-ok", Hosting: "local", Reachability: Reachability{State: ReachOK, Envelope: Envelope{AgeMs: &age}}},
			{ID: "b-unreach", Hosting: "local", Reachability: Reachability{State: ReachUnreachable}},
			{ID: "c-stale", Hosting: "local", Reachability: Reachability{State: StateUnknown, Code: &staleReason, Envelope: Envelope{Stale: true}}},
			{ID: "d-pending", Hosting: "local", Reachability: Reachability{State: StateUnknown, Code: &noSample}},
			{ID: "e-other", Hosting: "local", Reachability: Reachability{State: StateUnknown}},
			{ID: "f-remote", Hosting: "remote", Reachability: Reachability{State: StateNotObserved}},
		},
		Models: []Model{{
			ID: "a-ok/m1", Provider: "a-ok", BackendModel: "m1", Configured: true,
			Residency: Residency{
				State: StateUnknown, Reason: &staleReason, LastState: &lastLoaded,
				FirstObserved: &firstObs, ExpiresAt: &expires,
				Envelope: Envelope{Source: "ollama /api/ps", Stale: true, AgeMs: &age},
			},
			Activity: Activity{State: StateUnknown, Envelope: Envelope{Source: "ollama /api/ps", AgeMs: &age}},
			Stats: []Stats{{
				Window:                "1h",
				Envelope:              Envelope{Source: "llama-swap /api/metrics", AgeMs: &age},
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 20, Unavailable: 5},
				PromptTokensUsage:     TokenSum{Sum: &uSum, N: 5},
				OutputTokens:          TokenSum{Sum: &oSum, N: 25},
				PrefillTPS:            Dist{P50: &p50, P95: &p95, N: 25, Provisional: true},
				DecodeTPS:             Dist{P50: &p50, P95: &p95, N: 25, Provisional: true},
				DurationMs:            Dist{P50: &dur50, P95: &dur95, N: 25, Provisional: true},
				Coverage:              Coverage{RetainedRows: 25, State: CoverageUnknown, Reason: CovWithinRetained},
			}},
		}},
		Attention: []Attention{},
	}

	d := BuildBoardDisplay(s, 30*time.Second)
	if d.ConfigRevisionShort != "12345678" {
		t.Fatalf("ConfigRevisionShort = %q, want 12345678", d.ConfigRevisionShort)
	}
	wantSum := "1 ok, 1 unreachable, 1 stale, 1 pending, 1 unknown, 1 not observed"
	if d.BackendSummary != wantSum {
		t.Fatalf("BackendSummary = %q, want %q", d.BackendSummary, wantSum)
	}
	if d.Backends[0].CheckedAgeMs == nil || *d.Backends[0].CheckedAgeMs != 32000 {
		t.Fatalf("CheckedAgeMs = %v, want 32000", d.Backends[0].CheckedAgeMs)
	}

	md := d.Models[0]
	if !md.Residency.Stale || md.Residency.AgeMs == nil || *md.Residency.AgeMs != 32000 {
		t.Fatalf("Residency = %+v, want Stale=true AgeMs=32000", md.Residency)
	}
	if !strings.Contains(md.Residency.Detail, "last: loaded") ||
		!strings.Contains(md.Residency.Detail, "first observed 10m ago") ||
		!strings.Contains(md.Residency.Detail, "expires "+expires) {
		t.Fatalf("Residency.Detail = %q", md.Residency.Detail)
	}
	if md.Activity.AgeMs == nil || *md.Activity.AgeMs != 32000 {
		t.Fatalf("Activity.AgeMs = %v, want 32000", md.Activity.AgeMs)
	}

	st := md.Stats[0]
	if st.AgeMs == nil || *st.AgeMs != 32000 {
		t.Fatalf("Stats.AgeMs = %v, want 32000", st.AgeMs)
	}
	if st.PromptProcessedText != "12000 (n=20, 5 unavailable)" {
		t.Fatalf("PromptProcessedText = %q", st.PromptProcessedText)
	}
	if st.PromptUsageText != "400 (n=5)" {
		t.Fatalf("PromptUsageText = %q", st.PromptUsageText)
	}
	if st.OutputTokensText != "3200 (n=25)" {
		t.Fatalf("OutputTokensText = %q", st.OutputTokensText)
	}
	if st.PrefillTPSText != "p50 850.4 / p95 1120.8 provisional tok/s (n=25)" {
		t.Fatalf("PrefillTPSText = %q", st.PrefillTPSText)
	}
	if st.DurationText != "p50 4100 / p95 9200 provisional ms (n=25)" {
		t.Fatalf("DurationText = %q", st.DurationText)
	}
}

func TestBuildBoardDisplayRetryWordingAndAges(t *testing.T) {
	age := int64(1500)
	for _, tc := range []struct {
		name      string
		mode      Mode
		retryMs   int64
		elapsed   time.Duration
		wantRetry string
		wantInSum string
		forbid    string
	}{
		{"due at zero", ModeServe, 0, 0, "retry due", "retry due", "in 0s"},
		{"due after elapsed", ModeServe, 4000, 5 * time.Second, "retry due", "retry due", "in 0s"},
		{"subsecond rounds up", ModeServe, 4000, 3500 * time.Millisecond, "next check in 1s", "next check in 1s", "in 0s"},
		{"once mode omits retry", ModeOnce, 4000, 0, "", "unreachable", "next check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.retryMs
			s := Snapshot{
				Version:     1,
				Mode:        tc.mode,
				GeneratedAt: "2026-10-05T10:00:00.000Z",
				Backends: []Backend{{
					ID: "llamacpp", Hosting: "local",
					Runtime: Runtime{Kind: "llama-swap", Support: "supported"},
					Reachability: Reachability{
						State: ReachUnreachable, RetryInMs: &r,
						Envelope: Envelope{Source: "llama-swap", AgeMs: &age},
					},
					Surfaces: []SurfaceView{},
				}},
				Models:    []Model{},
				Attention: []Attention{},
			}
			d := BuildBoardDisplay(s, tc.elapsed)
			if len(d.Backends) != 1 {
				t.Fatalf("len(Backends) = %d, want 1", len(d.Backends))
			}
			bd := d.Backends[0]
			if bd.RetryText != tc.wantRetry {
				t.Fatalf("RetryText = %q, want %q", bd.RetryText, tc.wantRetry)
			}
			if !strings.Contains(bd.Summary, tc.wantInSum) {
				t.Fatalf("Summary = %q, want substring %q", bd.Summary, tc.wantInSum)
			}
			if tc.forbid != "" && strings.Contains(bd.Summary, tc.forbid) {
				t.Fatalf("Summary = %q, must not contain %q", bd.Summary, tc.forbid)
			}
		})
	}
}

func TestBuildBoardDisplayEmptyCollectionsAndCoverageNote(t *testing.T) {
	d := BuildBoardDisplay(Snapshot{Version: 1, Mode: ModeServe}, 0)
	if d.Backends == nil || d.Models == nil {
		t.Fatalf("nil slices in empty BoardDisplay: %+v", d)
	}
	if d.CoverageNote != CoverageNote {
		t.Fatalf("CoverageNote = %q, want %q", d.CoverageNote, CoverageNote)
	}
	if d.ConfigRevisionShort != "-" {
		t.Fatalf("ConfigRevisionShort = %q, want -", d.ConfigRevisionShort)
	}
	if d.Timeline.Ticks == nil || d.Timeline.Lanes == nil {
		t.Fatalf("nil slices in empty Timeline: %+v", d.Timeline)
	}
	if d.Finding.Lead != "Finding:" || d.Finding.Text == "" {
		t.Fatalf("empty Finding = %+v", d.Finding)
	}
}

func TestLatencySplitGateAndVerdicts(t *testing.T) {
	calls, errs := 6, 0
	pSum, oSum := int64(12000), int64(1800)
	prefillSlow, decodeFast := 50.0, 200.0
	prefillFast, decodeSlow := 1000.0, 40.0
	prefillBal, decodeBal := 1000.0, 150.0

	cases := []struct {
		name      string
		stats     Stats
		wantNil   bool
		wantBound string
	}{
		{
			name: "n=4 below threshold returns nil",
			stats: Stats{
				Window:                "15m",
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 4},
				OutputTokens:          TokenSum{Sum: &oSum, N: 4},
				PrefillTPS:            Dist{P50: &prefillFast, N: 4},
				DecodeTPS:             Dist{P50: &decodeSlow, N: 4},
			},
			wantNil: true,
		},
		{
			name: "missing decode P50 returns nil",
			stats: Stats{
				Window:                "15m",
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 6},
				OutputTokens:          TokenSum{Sum: &oSum, N: 6},
				PrefillTPS:            Dist{P50: &prefillFast, N: 6},
				DecodeTPS:             Dist{P50: nil, N: 6},
			},
			wantNil: true,
		},
		{
			name: "n=6 output-bound",
			stats: Stats{
				Window:                "15m",
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 6},
				OutputTokens:          TokenSum{Sum: &oSum, N: 6},
				PrefillTPS:            Dist{P50: &prefillFast, N: 6},
				DecodeTPS:             Dist{P50: &decodeSlow, N: 6},
			},
			wantBound: "Output-bound",
		},
		{
			name: "n=6 prompt-bound",
			stats: Stats{
				Window:                "15m",
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 6},
				OutputTokens:          TokenSum{Sum: &oSum, N: 6},
				PrefillTPS:            Dist{P50: &prefillSlow, N: 6},
				DecodeTPS:             Dist{P50: &decodeFast, N: 6},
			},
			wantBound: "Prompt-bound",
		},
		{
			name: "n=6 balanced",
			stats: Stats{
				Window:                "15m",
				Calls:                 &calls,
				Errors:                &errs,
				PromptTokensProcessed: TokenSum{Sum: &pSum, N: 6},
				OutputTokens:          TokenSum{Sum: &oSum, N: 6},
				PrefillTPS:            Dist{P50: &prefillBal, N: 6},
				DecodeTPS:             Dist{P50: &decodeBal, N: 6},
			},
			wantBound: "Balanced split",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wd := FormatWindowStats(tc.stats, 0)
			if tc.wantNil {
				if wd.LatencySplit != nil {
					t.Fatalf("LatencySplit = %+v, want nil", wd.LatencySplit)
				}
				return
			}
			if wd.LatencySplit == nil {
				t.Fatal("LatencySplit = nil, want non-nil")
			}
			if wd.LatencySplit.PrefillPct+wd.LatencySplit.DecodePct != 100 {
				t.Fatalf("split percentages do not sum to 100: %+v", wd.LatencySplit)
			}
			if !strings.HasPrefix(wd.LatencySplit.Verdict, tc.wantBound) {
				t.Fatalf("Verdict = %q, want prefix %q", wd.LatencySplit.Verdict, tc.wantBound)
			}
		})
	}
}

func TestTimelineAndFindingHonesty(t *testing.T) {
	since := "2026-10-05T09:18:00.000Z"
	t1 := "2026-10-05T09:30:00.000Z"
	t2 := "2026-10-05T09:45:00.000Z"
	ollamaAbsent := ReasonOllamaAbsent

	// 1. Multi-model swap contention on llama-swap + Ollama honest unknown prior state + remote excluded.
	snap := Snapshot{
		Version:     1,
		Mode:        ModeServe,
		GeneratedAt: "2026-10-05T10:00:00.000Z",
		Backends: []Backend{
			{
				ID: "llamacpp", Hosting: "local",
				Runtime:      Runtime{Kind: "llama-swap", Support: "supported"},
				Reachability: Reachability{State: ReachOK},
				Observation:  Observation{Since: &since, Gaps: 0},
			},
			{
				ID: "ollama", Hosting: "local",
				Runtime:      Runtime{Kind: "ollama", Support: "supported"},
				Reachability: Reachability{State: ReachOK},
				Observation:  Observation{Since: &since, Gaps: 0},
			},
			{
				ID: "opencode", Hosting: "remote",
				Reachability: Reachability{State: StateNotObserved},
			},
		},
		Models: []Model{
			{
				ID: "llamacpp/gemma4:31b", Provider: "llamacpp", BackendModel: "gemma4:31b", Configured: true,
				Residency: Residency{State: StateLoaded},
				Loads: &Loads{
					Count: 2, Since: &since, SampleMs: 2000,
					Transitions: []TransitionView{{To: StateLoaded, At: t1}, {To: StateUnloaded, At: t2}, {To: StateLoaded, At: "2026-10-05T09:50:00.000Z"}},
				},
			},
			{
				ID: "llamacpp/qwen3.6:35b", Provider: "llamacpp", BackendModel: "qwen3.6:35b", Configured: true,
				Residency: Residency{State: StateUnloaded},
				Loads: &Loads{
					Count: 3, Since: &since, SampleMs: 2000,
					Transitions: []TransitionView{{To: StateLoaded, At: t2}, {To: StateUnloaded, At: "2026-10-05T09:50:00.000Z"}},
				},
			},
			{
				ID: "ollama/qwen3-embedding:8b", Provider: "ollama", BackendModel: "qwen3-embedding:8b", Configured: true,
				Residency: Residency{State: StateUnknown, Reason: &ollamaAbsent},
				Loads: &Loads{
					Count: 1, Since: &since, SampleMs: 2000,
					Transitions: []TransitionView{{To: StateLoaded, At: t1}, {To: StateUnknown, At: t2}},
				},
			},
			{
				ID: "opencode/glm-5.1", Provider: "opencode", BackendModel: "glm-5.1", Configured: true,
				Residency: Residency{State: StateNotObserved},
			},
		},
		Attention: []Attention{},
	}

	d := BuildBoardDisplay(snap, 0)
	if len(d.Timeline.Lanes) != 3 {
		t.Fatalf("len(Timeline.Lanes) = %d, want 3 (remote model excluded)", len(d.Timeline.Lanes))
	}
	if d.Timeline.SpanLabel != "42m" {
		t.Fatalf("SpanLabel = %q, want 42m", d.Timeline.SpanLabel)
	}
	// Ollama lane must never guess prior state as unloaded.
	ollamaLane := d.Timeline.Lanes[2]
	if ollamaLane.Segments[0].State != StateUnknown {
		t.Fatalf("Ollama initial segment = %q, want unknown (never guessed unloaded)", ollamaLane.Segments[0].State)
	}
	// Finding detects VRAM contention alternation.
	if d.Finding.Tone != "warn" || !strings.Contains(d.Finding.Text, "alternated 5 observed loads on llamacpp") {
		t.Fatalf("Finding = %+v, want warn with swap alternation", d.Finding)
	}

	// 2. Unreachable backend escalates Finding to err and marks Timeline.HasError.
	snap.Backends[1].Reachability.State = ReachUnreachable
	d2 := BuildBoardDisplay(snap, 0)
	if !d2.Timeline.HasError {
		t.Fatal("Timeline.HasError = false when local backend unreachable")
	}
	if d2.Finding.Tone != "err" || !strings.Contains(d2.Finding.Text, "ollama is unreachable") {
		t.Fatalf("unreachable Finding = %+v, want err naming ollama", d2.Finding)
	}
}

func TestTimelineGapAndBoundaryHonesty(t *testing.T) {
	t.Run("post-gap residency divergence reconciles terminal state", func(t *testing.T) {
		firstSince := "2026-10-05T09:00:00.000Z"
		postGapSince := "2026-10-05T09:30:00.000Z"
		snap := Snapshot{
			Version:     1,
			Mode:        ModeServe,
			GeneratedAt: "2026-10-05T10:00:00.000Z",
			Backends: []Backend{{
				ID: "llamacpp", Hosting: "local",
				Runtime:      Runtime{Kind: "llama-swap", Support: "supported"},
				Reachability: Reachability{State: ReachOK},
				Observation:  Observation{Since: &postGapSince, Periods: 2, Gaps: 1},
			}},
			Models: []Model{{
				ID: "llamacpp/gemma4:31b", Provider: "llamacpp", BackendModel: "gemma4:31b", Configured: true,
				Residency: Residency{State: StateUnloaded},
				Loads: &Loads{
					Count: 1, Since: &firstSince, Gaps: 1, SampleMs: 2000,
					Transitions: []TransitionView{{To: StateLoaded, At: "2026-10-05T09:15:00.000Z"}},
				},
			}},
		}
		d := BuildBoardDisplay(snap, 0)
		segs := d.Timeline.Lanes[0].Segments
		if len(segs) != 3 {
			t.Fatalf("len(Segments) = %d, want 3 (prior unknown, gap unknown, post-gap unloaded): %+v", len(segs), segs)
		}
		if segs[0].State != StateUnknown || segs[1].State != StateUnknown || segs[2].State != StateUnloaded {
			t.Fatalf("segment states = [%s, %s, %s], want [unknown, unknown, unloaded]", segs[0].State, segs[1].State, segs[2].State)
		}
	})

	t.Run("staggered backend observation start keeps pre-observation interval unknown", func(t *testing.T) {
		earlySince := "2026-10-05T09:00:00.000Z"
		lateSince := "2026-10-05T09:30:00.000Z"
		snap := Snapshot{
			Version:     1,
			Mode:        ModeServe,
			GeneratedAt: "2026-10-05T10:00:00.000Z",
			Backends: []Backend{
				{
					ID: "ollama", Hosting: "local",
					Runtime:      Runtime{Kind: "ollama", Support: "supported"},
					Reachability: Reachability{State: ReachOK},
					Observation:  Observation{Since: &earlySince, Gaps: 0},
				},
				{
					ID: "llamacpp", Hosting: "local",
					Runtime:      Runtime{Kind: "llama-swap", Support: "supported"},
					Reachability: Reachability{State: ReachOK},
					Observation:  Observation{Since: &lateSince, Gaps: 0},
				},
			},
			Models: []Model{
				{
					ID: "ollama/embed", Provider: "ollama", BackendModel: "embed", Configured: true,
					Residency: Residency{State: StateUnknown},
				},
				{
					ID: "llamacpp/gemma4:31b", Provider: "llamacpp", BackendModel: "gemma4:31b", Configured: true,
					Residency: Residency{State: StateLoaded},
					Loads: &Loads{
						Count: 1, Since: &lateSince, Gaps: 0, SampleMs: 2000,
						Transitions: []TransitionView{{To: StateLoaded, At: "2026-10-05T09:45:00.000Z"}},
					},
				},
			},
		}
		d := BuildBoardDisplay(snap, 0)
		segs := d.Timeline.Lanes[1].Segments
		if len(segs) != 3 {
			t.Fatalf("len(Segments) = %d, want 3 (pre-obs unknown, confirmed unloaded, loaded): %+v", len(segs), segs)
		}
		if segs[0].State != StateUnknown || segs[1].State != StateUnloaded || segs[2].State != StateLoaded {
			t.Fatalf("segment states = [%s, %s, %s], want [unknown, unloaded, loaded]", segs[0].State, segs[1].State, segs[2].State)
		}
	})

	t.Run("backend gap prevents confirming unloaded before first transition even when model gaps is 0", func(t *testing.T) {
		earlySince := "2026-10-05T09:00:00.000Z"
		postGapSince := "2026-10-05T09:20:00.000Z"
		snap := Snapshot{
			Version:     1,
			Mode:        ModeServe,
			GeneratedAt: "2026-10-05T10:00:00.000Z",
			Backends: []Backend{{
				ID: "llamacpp", Hosting: "local",
				Runtime:      Runtime{Kind: "llama-swap", Support: "supported"},
				Reachability: Reachability{State: ReachOK},
				Observation:  Observation{Since: &postGapSince, Periods: 2, Gaps: 1},
			}},
			Models: []Model{
				{
					ID: "llamacpp/older", Provider: "llamacpp", BackendModel: "older", Configured: true,
					Residency: Residency{State: StateUnloaded},
					Loads:     &Loads{Count: 0, Since: &earlySince, Gaps: 1, SampleMs: 2000},
				},
				{
					ID: "llamacpp/newer", Provider: "llamacpp", BackendModel: "newer", Configured: true,
					Residency: Residency{State: StateLoaded},
					Loads: &Loads{
						Count: 1, Since: &postGapSince, Gaps: 0, SampleMs: 2000,
						Transitions: []TransitionView{{To: StateLoaded, At: "2026-10-05T09:40:00.000Z"}},
					},
				},
			},
		}
		d := BuildBoardDisplay(snap, 0)
		segs := d.Timeline.Lanes[1].Segments
		if len(segs) != 2 || segs[0].State != StateUnknown || segs[1].State != StateLoaded {
			t.Fatalf("newer lane segments = %+v, want [unknown, loaded]", segs)
		}
	})

	t.Run("very recent final transition is not dropped", func(t *testing.T) {
		since := "2026-10-05T09:00:00.000Z"
		snap := Snapshot{
			Version:     1,
			Mode:        ModeServe,
			GeneratedAt: "2026-10-05T10:00:00.000Z",
			Backends: []Backend{{
				ID: "llamacpp", Hosting: "local",
				Runtime:      Runtime{Kind: "llama-swap", Support: "supported"},
				Reachability: Reachability{State: ReachOK},
				Observation:  Observation{Since: &since, Gaps: 0},
			}},
			Models: []Model{{
				ID: "llamacpp/gemma4:31b", Provider: "llamacpp", BackendModel: "gemma4:31b", Configured: true,
				Residency: Residency{State: StateLoaded},
				Loads: &Loads{
					Count: 1, Since: &since, Gaps: 0, SampleMs: 2000,
					Transitions: []TransitionView{{To: StateLoaded, At: "2026-10-05T09:59:59.000Z"}},
				},
			}},
		}
		d := BuildBoardDisplay(snap, 0)
		segs := d.Timeline.Lanes[0].Segments
		if len(segs) != 2 || segs[1].State != StateLoaded {
			t.Fatalf("recent transition segments = %+v, want trailing loaded segment preserved", segs)
		}
	})
}
