package runview

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

func writeJSONLines(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadTelemetryRecordedAndEstimatedTimings(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	telPath := filepath.Join(dataDir, "golem", "telemetry.jsonl")

	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	lines := []string{
		// Legacy v2 run (no child started_at)
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "legacy-1",
			"span_id":        "legacy-1-stage-assemble-0",
			"parent_id":      "legacy-1-run",
			"kind":           "runtime_stage",
			"stage":          "assemble",
			"step":           0,
			"level":          "ok",
			"cause":          "history",
			"mitigation":     "none",
			"outcome":        "ok",
			"used_pct":       0.25,
			"input_tokens":   250,
			"input_budget":   1000,
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "legacy-1",
			"span_id":        "legacy-1-step-0",
			"parent_id":      "legacy-1-run",
			"kind":           "model_step",
			"step":           0,
			"duration_ms":    400,
			"model":          "local/qwen3:8b",
			"usage":          map[string]any{"prompt": 250, "completion": 50, "total": 300},
			"pressure":       map[string]any{"used_pct": 0.25, "level": "ok", "input_tokens": 250, "input_budget": 1000},
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "legacy-1",
			"span_id":        "legacy-1-tool-0-0",
			"parent_id":      "legacy-1-step-0",
			"kind":           "tool_call",
			"step":           0,
			"name":           "read_file",
			"effect":         "read",
			"invoked":        true,
			"duration_ms":    100,
			"content_bytes":  512,
		}),
		mustJSON(t, map[string]any{
			"schema_version":     agenttrace.SchemaVersion,
			"run_id":             "legacy-1",
			"span_id":            "legacy-1-run",
			"kind":               "run",
			"started_at":         t0.Format(time.RFC3339Nano),
			"duration_ms":        500,
			"steps":              1,
			"status":             "completed",
			"stop_reason":        "completed",
			"max_used_pct":       0.25,
			"max_pressure_level": "ok",
		}),

		// Recorded v2 run with parallel tool overlap
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "rec-2",
			"span_id":        "rec-2-stage-assemble-0",
			"parent_id":      "rec-2-run",
			"kind":           "runtime_stage",
			"stage":          "assemble",
			"step":           0,
			"started_at":     t0.Add(10 * time.Second).Format(time.RFC3339Nano),
			"level":          "ok",
			"cause":          "history",
			"mitigation":     "none",
			"outcome":        "ok",
			"used_pct":       0.40,
			"input_tokens":   400,
			"input_budget":   1000,
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "rec-2",
			"span_id":        "rec-2-step-0",
			"parent_id":      "rec-2-run",
			"kind":           "model_step",
			"step":           0,
			"started_at":     t0.Add(10*time.Second + 10*time.Millisecond).Format(time.RFC3339Nano),
			"duration_ms":    300,
			"model":          "local/qwen3:8b",
			"usage": map[string]any{
				"prompt":          400,
				"completion":      80,
				"total":           480,
				"cached":          300,
				"cached_reported": true,
			},
			"pressure": map[string]any{"used_pct": 0.40, "level": "ok", "input_tokens": 400, "input_budget": 1000},
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "rec-2",
			"span_id":        "rec-2-tool-0-0",
			"parent_id":      "rec-2-step-0",
			"kind":           "tool_call",
			"step":           0,
			"started_at":     t0.Add(10*time.Second + 320*time.Millisecond).Format(time.RFC3339Nano),
			"name":           "read_a",
			"effect":         "read",
			"invoked":        true,
			"duration_ms":    50,
			"content_bytes":  100,
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "rec-2",
			"span_id":        "rec-2-tool-0-1",
			"parent_id":      "rec-2-step-0",
			"kind":           "tool_call",
			"step":           0,
			"started_at":     t0.Add(10*time.Second + 325*time.Millisecond).Format(time.RFC3339Nano),
			"name":           "read_b",
			"effect":         "read",
			"invoked":        true,
			"duration_ms":    200,
			"content_bytes":  200,
		}),
		mustJSON(t, map[string]any{
			"schema_version":     agenttrace.SchemaVersion,
			"run_id":             "rec-2",
			"span_id":            "rec-2-run",
			"kind":               "run",
			"started_at":         t0.Add(10 * time.Second).Format(time.RFC3339Nano),
			"duration_ms":        600,
			"steps":              1,
			"status":             "completed",
			"stop_reason":        "completed",
			"max_used_pct":       0.40,
			"max_pressure_level": "ok",
		}),
	}
	writeJSONLines(t, telPath, lines)

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir, Now: func() time.Time { return t0.Add(time.Minute) }})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})
	if snap.Telemetry.State != TelemetryStateOK {
		t.Fatalf("Telemetry.State = %q, want ok", snap.Telemetry.State)
	}
	if len(snap.Telemetry.Runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(snap.Telemetry.Runs))
	}
	// Newest first: rec-2 then legacy-1.
	rec := snap.Telemetry.Runs[0]
	leg := snap.Telemetry.Runs[1]
	if rec.RunID != "rec-2" || rec.TimingSource != TimingRecorded {
		t.Fatalf("first run = %s (%s), want rec-2 (recorded)", rec.RunID, rec.TimingSource)
	}
	if leg.RunID != "legacy-1" || leg.TimingSource != TimingEstimated {
		t.Fatalf("second run = %s (%s), want legacy-1 (estimated_from_durations)", leg.RunID, leg.TimingSource)
	}
	// Verify parallel tool offsets reflect actual recorded overlap (~320ms and ~325ms).
	var toolA, toolB SpanView
	for _, sp := range rec.Spans {
		if sp.ToolName == "read_a" {
			toolA = sp
		}
		if sp.ToolName == "read_b" {
			toolB = sp
		}
		if sp.Kind == "runtime_stage" && !sp.PointMarker {
			t.Errorf("runtime_stage span must be marked PointMarker=true")
		}
	}
	if toolA.OffsetMS < 319 || toolA.OffsetMS > 321 || toolB.OffsetMS < 324 || toolB.OffsetMS > 326 {
		t.Fatalf("parallel offsets = (%.1f, %.1f), want (~320, ~325)", toolA.OffsetMS, toolB.OffsetMS)
	}
	// Legacy run lays out sequentially: model_step at 0..400, tool_call at 400..500.
	var legTool SpanView
	for _, sp := range leg.Spans {
		if sp.Kind == "tool_call" {
			legTool = sp
		}
	}
	if legTool.OffsetMS != 400 {
		t.Fatalf("legacy tool offset = %.1f, want 400", legTool.OffsetMS)
	}
}

func TestReadTelemetryRefusesSymlinkAndInsideWorkspace(t *testing.T) {
	t.Run("symlink telemetry.jsonl refused", func(t *testing.T) {
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		realFile := filepath.Join(t.TempDir(), "real.jsonl")
		writeJSONLines(t, realFile, []string{`{"schema_version":2,"run_id":"r1","span_id":"r1-run","kind":"run","started_at":"2026-12-10T12:00:00Z","duration_ms":10,"steps":0,"status":"completed"}`})
		golemDir := filepath.Join(dataDir, "golem")
		if err := os.MkdirAll(golemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realFile, filepath.Join(golemDir, "telemetry.jsonl")); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Telemetry.State != TelemetryStateUnavailable {
			t.Fatalf("symlink telemetry state = %q, want unavailable", snap.Telemetry.State)
		}
		if len(snap.Telemetry.Runs) != 0 {
			t.Fatalf("symlink telemetry should return 0 runs, got %d", len(snap.Telemetry.Runs))
		}
	})

	t.Run("dataDir inside workspace refused", func(t *testing.T) {
		wsDir := t.TempDir()
		insideData := filepath.Join(wsDir, "data")
		writeJSONLines(t, filepath.Join(insideData, "golem", "telemetry.jsonl"), []string{`{"schema_version":2,"run_id":"r1","span_id":"r1-run","kind":"run","started_at":"2026-12-10T12:00:00Z","duration_ms":10,"steps":0,"status":"completed"}`})
		r := NewReader(Options{DataDirBase: insideData, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Telemetry.State != TelemetryStateUnsafePath {
			t.Fatalf("inside-workspace state = %q, want unsafe_path", snap.Telemetry.State)
		}
	})
}

func TestReadTelemetryOversizedLineAndCapsPreserveRunSpan(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	telPath := filepath.Join(dataDir, "golem", "telemetry.jsonl")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var lines []string
	// Oversized line (> 64 KiB) must be drained into malformed_lines without aborting.
	lines = append(lines, `{"junk":"`+strings.Repeat("x", maxTelemetryLineBytes+1024)+`"}`)
	lines = append(lines, `{not valid json`)

	// Emit 505 child spans for "big-run" followed by its terminal "run" span.
	for i := 0; i < maxSpansPerRun+5; i++ {
		lines = append(lines, mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "big-run",
			"span_id":        fmt.Sprintf("big-run-tool-0-%d", i),
			"parent_id":      "big-run-step-0",
			"kind":           "tool_call",
			"step":           0,
			"name":           "read_file",
			"invoked":        true,
			"duration_ms":    1,
		}))
	}
	lines = append(lines, mustJSON(t, map[string]any{
		"schema_version":     agenttrace.SchemaVersion,
		"run_id":             "big-run",
		"span_id":            "big-run-run",
		"kind":               "run",
		"started_at":         t0.Format(time.RFC3339Nano),
		"duration_ms":        999,
		"steps":              1,
		"status":             "completed",
		"stop_reason":        "completed",
		"max_used_pct":       0.5,
		"max_pressure_level": "ok",
	}))
	// Orphan incomplete run (no terminal run span).
	lines = append(lines, mustJSON(t, map[string]any{
		"schema_version": agenttrace.SchemaVersion,
		"run_id":         "orphan-run",
		"span_id":        "orphan-run-step-0",
		"parent_id":      "orphan-run-run",
		"kind":           "model_step",
		"step":           0,
		"started_at":     t0.Add(time.Minute).Format(time.RFC3339Nano),
		"duration_ms":    120,
		"model":          "local/qwen3:8b",
	}))
	writeJSONLines(t, telPath, lines)

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})
	if snap.Telemetry.MalformedLines != 2 {
		t.Fatalf("malformed_lines = %d, want 2", snap.Telemetry.MalformedLines)
	}
	if len(snap.Telemetry.Runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(snap.Telemetry.Runs))
	}
	orphan := snap.Telemetry.Runs[0]
	big := snap.Telemetry.Runs[1]
	if orphan.RunID != "orphan-run" || orphan.Status != "incomplete" || orphan.StartedAt == nil {
		t.Fatalf("orphan run = %+v, want incomplete with started_at from child span", orphan)
	}
	if big.RunID != "big-run" || big.Status != "completed" || big.DurationMS != 999 {
		t.Fatalf("big run lost terminal run span: %+v", big)
	}
	if !big.SpansTruncated || len(big.Spans) != maxSpansPerRun {
		t.Fatalf("big run spans = %d (truncated=%v), want %d (truncated=true)", len(big.Spans), big.SpansTruncated, maxSpansPerRun)
	}
}

func TestReadTelemetryTail4MiBCutAnd50RunCap(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	telPath := filepath.Join(dataDir, "golem", "telemetry.jsonl")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var b strings.Builder
	// Write > 4 MiB of padding runs first so tail cut triggers, then 55 recent runs.
	padLine := mustJSON(t, map[string]any{
		"schema_version": agenttrace.SchemaVersion,
		"run_id":         "pad-run",
		"span_id":        "pad-tool",
		"kind":           "tool_call",
		"name":           strings.Repeat("a", 4000),
	}) + "\n"
	for b.Len() < maxTelemetryTailBytes+64*1024 {
		b.WriteString(padLine)
	}
	for i := 0; i < maxRetainedRuns+5; i++ {
		b.WriteString(mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         fmt.Sprintf("run-%03d", i),
			"span_id":        fmt.Sprintf("run-%03d-run", i),
			"kind":           "run",
			"started_at":     t0.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			"duration_ms":    10,
			"steps":          0,
			"status":         "completed",
		}) + "\n")
	}
	if err := os.MkdirAll(filepath.Dir(telPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(telPath, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})
	if !snap.Telemetry.TailTruncated {
		t.Fatal("expected TailTruncated=true for >4MiB file")
	}
	if !snap.Telemetry.RunsTruncated {
		t.Fatal("expected RunsTruncated=true for >50 runs")
	}
	if len(snap.Telemetry.Runs) != maxRetainedRuns {
		t.Fatalf("retained runs = %d, want %d", len(snap.Telemetry.Runs), maxRetainedRuns)
	}
	if snap.Telemetry.Runs[0].RunID != "run-054" {
		t.Fatalf("newest run = %q, want run-054", snap.Telemetry.Runs[0].RunID)
	}
}

func TestIncompleteRunMaxPressureLevelAndCompactionAggregation(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	telPath := filepath.Join(dataDir, "golem", "telemetry.jsonl")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// Multi-step incomplete run (no terminal "run" span):
	// step 0 starts at "ok", step 1 reaches "warn" with 1 compaction (both runtime_stage and model_step),
	// step 2 runtime_stage reaches "critical", step 3 drops back to "ok" after another compaction.
	lines := []string{
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "inc-pressure",
			"span_id":        "inc-pressure-step-0",
			"parent_id":      "inc-pressure-run",
			"kind":           "model_step",
			"step":           0,
			"started_at":     t0.Format(time.RFC3339Nano),
			"duration_ms":    100,
			"model":          "local/qwen3:8b",
			"pressure":       map[string]any{"used_pct": 0.20, "level": "ok", "input_tokens": 200, "input_budget": 1000},
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "inc-pressure",
			"span_id":        "inc-pressure-stage-1",
			"parent_id":      "inc-pressure-run",
			"kind":           "runtime_stage",
			"stage":          "assemble",
			"step":           1,
			"started_at":     t0.Add(200 * time.Millisecond).Format(time.RFC3339Nano),
			"level":          "warn",
			"used_pct":       0.82,
			"compactions":    1,
			"input_tokens":   820,
			"input_budget":   1000,
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "inc-pressure",
			"span_id":        "inc-pressure-step-1",
			"parent_id":      "inc-pressure-run",
			"kind":           "model_step",
			"step":           1,
			"started_at":     t0.Add(210 * time.Millisecond).Format(time.RFC3339Nano),
			"duration_ms":    100,
			"model":          "local/qwen3:8b",
			"pressure":       map[string]any{"used_pct": 0.82, "level": "warn", "compactions": 1, "input_tokens": 820, "input_budget": 1000},
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "inc-pressure",
			"span_id":        "inc-pressure-stage-2",
			"parent_id":      "inc-pressure-run",
			"kind":           "runtime_stage",
			"stage":          "assemble",
			"step":           2,
			"started_at":     t0.Add(400 * time.Millisecond).Format(time.RFC3339Nano),
			"level":          "critical",
			"used_pct":       0.96,
			"input_tokens":   960,
			"input_budget":   1000,
		}),
		mustJSON(t, map[string]any{
			"schema_version": agenttrace.SchemaVersion,
			"run_id":         "inc-pressure",
			"span_id":        "inc-pressure-step-3",
			"parent_id":      "inc-pressure-run",
			"kind":           "model_step",
			"step":           3,
			"started_at":     t0.Add(500 * time.Millisecond).Format(time.RFC3339Nano),
			"duration_ms":    80,
			"model":          "local/qwen3:8b",
			"pressure":       map[string]any{"used_pct": 0.35, "level": "ok", "compactions": 1, "input_tokens": 350, "input_budget": 1000},
		}),
	}
	writeJSONLines(t, telPath, lines)

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})
	if len(snap.Telemetry.Runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(snap.Telemetry.Runs))
	}
	run := snap.Telemetry.Runs[0]
	if run.Status != "incomplete" {
		t.Fatalf("Status = %q, want incomplete", run.Status)
	}
	if run.MaxUsedPct != 0.96 {
		t.Fatalf("MaxUsedPct = %v, want 0.96", run.MaxUsedPct)
	}
	if run.MaxPressureLevel != "critical" {
		t.Fatalf("MaxPressureLevel = %q, want critical (must not stick at step 0 ok)", run.MaxPressureLevel)
	}
	if run.Compactions != 2 {
		t.Fatalf("Compactions = %d, want 2 (deduplicated per step across runtime_stage and model_step)", run.Compactions)
	}
	if !strings.Contains(snap.Display.Runs[0].FindingText, "peak context 96% (critical)") {
		t.Fatalf("FindingText = %q, want peak context 96%% (critical)", snap.Display.Runs[0].FindingText)
	}
}
