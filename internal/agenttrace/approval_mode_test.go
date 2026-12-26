package agenttrace

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestTelemetryAndTracePreserveApprovalModeDistinctFromGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	sink, err := NewTelemetrySink(path, "run-mode", now, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewTelemetrySink = %v", err)
	}
	if err := sink.OnToolResult(context.Background(), agent.ToolResultEvent{
		Step:         1,
		Call:         provider.ToolCall{ID: "c1", Function: provider.ToolCallFunction{Name: "write_file"}},
		Effect:       agent.Effect{Class: agent.Write},
		Invoked:      true,
		AutoApproved: false,
		ApprovalMode: "edit",
	}); err != nil {
		t.Fatalf("OnToolResult(mode): %v", err)
	}
	if err := sink.OnToolResult(context.Background(), agent.ToolResultEvent{
		Step:         1,
		Call:         provider.ToolCall{ID: "c2", Function: provider.ToolCallFunction{Name: "read_file"}},
		Effect:       agent.Effect{Class: agent.Read},
		Invoked:      true,
		AutoApproved: false,
		ApprovalMode: "",
	}); err != nil {
		t.Fatalf("OnToolResult(plain): %v", err)
	}
	if err := sink.Finish(agent.Result{}, "completed"); err != nil {
		t.Fatalf("Finish = %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile = %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d telemetry lines, want 3:\n%s", len(lines), raw)
	}
	if !strings.Contains(lines[0], `"approval_mode":"edit"`) || strings.Contains(lines[0], `"auto_approved":true`) {
		t.Fatalf("mode span = %s, want approval_mode=edit without auto_approved=true", lines[0])
	}
	if strings.Contains(lines[1], `"approval_mode"`) {
		t.Fatalf("plain span must omit approval_mode, got %s", lines[1])
	}

	rec := BuildTrace(TraceMeta{Goal: "edit"}, agent.Result{
		ToolCalls: []agent.ToolCallRecord{{Step: 1, Name: "write_file", Invoked: true, ApprovalMode: "auto"}},
	}, "completed", false, nil)
	traceJSON, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal trace: %v", err)
	}
	if !strings.Contains(string(traceJSON), `"ApprovalMode":"auto"`) || strings.Contains(string(traceJSON), `"AutoApproved":true`) {
		t.Fatalf("trace JSON = %s, want ApprovalMode=auto without AutoApproved", traceJSON)
	}
}
