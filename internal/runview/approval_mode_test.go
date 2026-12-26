package runview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTelemetryProjectionPreservesApprovalMode(t *testing.T) {
	base := t.TempDir()
	golemDir := filepath.Join(base, "golem")
	if err := os.MkdirAll(golemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	telPath := filepath.Join(golemDir, "telemetry.jsonl")
	lines := strings.Join([]string{
		`{"schema_version":2,"run_id":"r-mode","span_id":"r-mode-tool-1-0","parent_id":"r-mode-step-1","kind":"tool_call","step":1,"started_at":"2026-12-22T12:00:00Z","name":"edit_file","effect":"write","invoked":true,"denied":false,"approval_mode":"edit","is_error":false,"truncated":false,"content_bytes":12,"duration_ms":5}`,
		`{"schema_version":2,"run_id":"r-mode","span_id":"r-mode-run","kind":"run","started_at":"2026-12-22T12:00:00Z","duration_ms":10,"steps":1,"status":"completed","stop_reason":"completed","max_used_pct":10,"max_pressure_level":"ok"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(telPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	r := NewReader(Options{DataDirBase: base, WorkspaceRoot: t.TempDir(), Now: func() time.Time { return time.Date(2026, 12, 22, 12, 1, 0, 0, time.UTC) }})
	tel := r.readTelemetry()
	if len(tel.Runs) != 1 || len(tel.Runs[0].Spans) != 1 {
		t.Fatalf("runs=%d spans=%d, want 1/1", len(tel.Runs), len(tel.Runs[0].Spans))
	}
	sp := tel.Runs[0].Spans[0]
	if sp.AutoApproved || sp.ApprovalMode != "edit" {
		t.Fatalf("span = (AutoApproved=%v, ApprovalMode=%q), want (false, edit)", sp.AutoApproved, sp.ApprovalMode)
	}
	md := buildRunMarkdown(tel.Runs[0], ReceiptLedger{}, "headline", "finding", "notice", "10ms", "0 tok", "none", time.Date(2026, 12, 22, 12, 1, 0, 0, time.UTC))
	if !strings.Contains(md, "mode: edit") || strings.Contains(md, "auto-approved") {
		t.Fatalf("markdown report should record mode: edit without grant auto-approved:\n%s", md)
	}
}
