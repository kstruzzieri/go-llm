package runview

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

func TestCorrelateOpsLoadsWindowNormalizationAndSuppression(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	telPath := filepath.Join(dataDir, "golem", "telemetry.jsonl")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	writeJSONLines(t, telPath, []string{
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "r-ollama",
			"span_id":        "r-ollama-step-0",
			"parent_id":      "r-ollama-run",
			"kind":           "model_step",
			"step":           0,
			"started_at":     t0.Add(100 * time.Millisecond).Format(time.RFC3339Nano),
			"duration_ms":    500, // ends at t0 + 600ms; +2s opsInterval => t0 + 2600ms
			"model":          "ollama/llama3",
			"usage":          map[string]any{"prompt": 100, "completion": 20, "total": 120},
		}),
		mustJSON(t, map[string]any{
			"schema_version":     agenttrace.SchemaVersion,
			"run_id":             "r-ollama",
			"span_id":            "r-ollama-run",
			"kind":               "run",
			"started_at":         t0.Format(time.RFC3339Nano),
			"duration_ms":        700,
			"steps":              1,
			"status":             "completed",
			"stop_reason":        "completed",
			"max_used_pct":       0.2,
			"max_pressure_level": "ok",
		}),
	})

	opsSnap := opsview.Snapshot{
		IntervalMs: 2000,
		Backends: []opsview.Backend{
			{ID: "ollama", Runtime: opsview.Runtime{Kind: "ollama"}},
		},
		Models: []opsview.Model{
			{
				ID:           "ollama/registry.ollama.ai/library/llama3:latest",
				Provider:     "ollama",
				BackendModel: "registry.ollama.ai/library/llama3:latest",
				Configured:   true,
				Loads: &opsview.Loads{
					Count:    1,
					SampleMs: 2000,
					Transitions: []opsview.TransitionView{
						// 1.5s after span end — inside +2s right-edge poll window!
						{To: "loaded", At: t0.Add(2100 * time.Millisecond).Format(time.RFC3339Nano)},
					},
				},
			},
		},
	}

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir, Now: func() time.Time { return t0.Add(time.Minute) }})

	t.Run("matches inside +opsInterval with Ollama normalization", func(t *testing.T) {
		snap := r.Snapshot(context.Background(), opsSnap)
		run := snap.Telemetry.Runs[0]
		if run.ColdLoadEvents != 1 {
			t.Fatalf("ColdLoadEvents = %d, want 1", run.ColdLoadEvents)
		}
		if run.Spans[0].CoincidentLoad == nil {
			t.Fatal("expected CoincidentLoad attached to model_step span")
		}
		if !strings.Contains(run.Spans[0].CoincidentLoad.Notice, "Coincident load observed by Ops") {
			t.Fatalf("unexpected notice wording: %q", run.Spans[0].CoincidentLoad.Notice)
		}
		if !strings.Contains(snap.Display.Runs[0].MarkdownReport, "coincident Ops load") {
			t.Fatalf("Markdown report missing coincident Ops load note:\n%s", snap.Display.Runs[0].MarkdownReport)
		}
	})

	t.Run("does not match before spanStart or past +opsInterval", func(t *testing.T) {
		outside := opsSnap
		outside.Models = []opsview.Model{{
			ID:           "ollama/llama3:latest",
			Provider:     "ollama",
			BackendModel: "llama3:latest",
			Configured:   true,
			Loads: &opsview.Loads{
				Transitions: []opsview.TransitionView{
					{To: "loaded", At: t0.Add(-500 * time.Millisecond).Format(time.RFC3339Nano)},
					{To: "loaded", At: t0.Add(3000 * time.Millisecond).Format(time.RFC3339Nano)},
				},
			},
		}}
		snap := r.Snapshot(context.Background(), outside)
		if snap.Telemetry.Runs[0].ColdLoadEvents != 0 {
			t.Fatalf("outside window matched %d loads, want 0", snap.Telemetry.Runs[0].ColdLoadEvents)
		}
	})

	t.Run("suppressed when ops.TimingUncertain is true", func(t *testing.T) {
		uncertain := opsSnap
		uncertain.TimingUncertain = true
		snap := r.Snapshot(context.Background(), uncertain)
		run := snap.Telemetry.Runs[0]
		if run.ColdLoadEvents != 0 {
			t.Fatalf("TimingUncertain matched %d loads, want 0", run.ColdLoadEvents)
		}
		if !strings.Contains(run.CorrelationNote, "suppressed") {
			t.Fatalf("expected suppression note, got %q", run.CorrelationNote)
		}
	})
}
