package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
	"github.com/kstruzzieri/go-llm/provider"
)

type workspaceTaggedTool struct {
	name    string
	content string
}

func (t workspaceTaggedTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        t.name,
		Description: "read a synthetic workspace fixture",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}
}
func (workspaceTaggedTool) Effect() agent.Effect { return agent.Effect{Class: agent.Read} }
func (workspaceTaggedTool) Origin() agent.Origin { return agent.OriginWorkspace }
func (t workspaceTaggedTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: t.content}, nil
}

type singleToolCallCaller struct {
	callID string
	name   string
	args   string
	done   bool
}

func (c *singleToolCallCaller) Chat(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if !c.done {
		c.done = true
		return agent.ModelResult{Response: provider.ChatResponse{
			ToolCalls: []provider.ToolCall{{
				ID:   c.callID,
				Type: "function",
				Function: provider.ToolCallFunction{
					Name:      c.name,
					Arguments: json.RawMessage(c.args),
				},
			}},
			Done: true,
		}}, nil
	}
	return agent.ModelResult{Response: provider.ChatResponse{Content: "finished", Done: true}}, nil
}

func TestObserveInterception_EndToEndTelemetryPipeline(t *testing.T) {
	fixedClock := func() time.Time { return time.Unix(0, 0).UTC() }

	runEndToEnd := func(t *testing.T, interceptors bool, tool agent.Tool, callID, args, goal string) (raw []byte, runID string, dataDir, rootDir string, runErr error) {
		t.Helper()
		rootDir, dataDir = t.TempDir(), t.TempDir()
		caller := &singleToolCallCaller{callID: callID, name: tool.Spec().Name, args: args}
		sess := newTestSession(t, caller, rootDir)
		sess.orch = newOrchestratorFactory(caller, flags{interceptors: interceptors}, nil, testCanaryBinding(t))()
		sess.runtime = newTestRuntime(t, rootDir, sess.baseSystem, sess.orch, []agent.Tool{tool})
		obs, err := newObserv(func(key string) string {
			if key == "XDG_DATA_HOME" {
				return dataDir
			}
			return ""
		}, rootDir, false, true, fixedClock)
		if err != nil {
			t.Fatalf("newObserv: %v", err)
		}
		sess.obs = obs
		var out strings.Builder
		_, runErr = runOnce(context.Background(), &out, nil, sess, goal, nil)
		raw, err = os.ReadFile(obs.telemetryPath)
		if err != nil {
			t.Fatalf("read telemetry.jsonl: %v", err)
		}
		runID = fmt.Sprintf("%d-%d-1", fixedClock().UnixMilli(), os.Getpid())
		return raw, runID, dataDir, rootDir, runErr
	}

	t.Run("tagged tool result produces one exact interception span and leaks no content", func(t *testing.T) {
		const secretPrompt = "PRIVATE-USER-PROMPT-4411"
		const secretArg = "PRIVATE-TOOL-ARG-5522"
		const secretOutput = "PRIVATE-TOOL-OUTPUT-6633"
		tool := workspaceTaggedTool{name: "read_fixture", content: secretOutput + "\u200bhidden"}
		raw, runID, dataDir, rootDir, err := runEndToEnd(t, true, tool, "call-zw-7", `{"path":"`+secretArg+`"}`, secretPrompt)
		if err != nil {
			t.Fatalf("runOnce: %v", err)
		}

		for _, leak := range []string{secretPrompt, secretArg, secretOutput, "U+200B", "zero-width code point"} {
			if strings.Contains(string(raw), leak) {
				t.Fatalf("telemetry.jsonl leaked %q:\n%s", leak, raw)
			}
		}

		var interceptionLines []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.Contains(line, `"kind":"interception"`) {
				interceptionLines = append(interceptionLines, line)
			}
		}
		if len(interceptionLines) != 1 {
			t.Fatalf("interception span count = %d, want 1:\n%s", len(interceptionLines), raw)
		}
		want := fmt.Sprintf(
			`{"schema_version":2,"run_id":%q,"span_id":"%s-interception-0-0","parent_id":"%s-run","kind":"interception","step":0,"started_at":"1970-01-01T00:00:00Z","hook":"input","verdict":"tag","risk_contribution":20,"tool_call_id":"call-zw-7","findings":[{"interceptor":"zero_width","rule":"zero_width","verdict":"tag","risk":20,"target":"message","tool_call_id":"call-zw-7"}]}`,
			runID, runID, runID,
		)
		if interceptionLines[0] != want {
			t.Fatalf("interception span =\n%s\nwant\n%s", interceptionLines[0], want)
		}

		// Verify runview parses the telemetry cleanly and keeps TimingRecorded.
		snap := runview.NewReader(runview.Options{
			DataDirBase:   dataDir,
			WorkspaceRoot: rootDir,
		}).Snapshot(context.Background(), opsview.Snapshot{}).Telemetry
		if snap.State != runview.TelemetryStateOK || snap.MalformedLines != 0 || len(snap.Runs) != 1 {
			t.Fatalf("runview snapshot = %+v", snap)
		}
		if snap.Runs[0].TimingSource != runview.TimingRecorded {
			t.Errorf("TimingSource = %q, want %q", snap.Runs[0].TimingSource, runview.TimingRecorded)
		}
	})

	t.Run("runs without findings produce identical telemetry with interceptors on or off", func(t *testing.T) {
		cleanTool := workspaceTaggedTool{name: "read_fixture", content: "ordinary clean file"}
		offRaw, _, _, _, offErr := runEndToEnd(t, false, cleanTool, "call-clean-1", `{"path":"README.md"}`, "read README")
		if offErr != nil {
			t.Fatalf("interceptors-off runOnce: %v", offErr)
		}
		onRaw, _, _, _, onErr := runEndToEnd(t, true, cleanTool, "call-clean-1", `{"path":"README.md"}`, "read README")
		if onErr != nil {
			t.Fatalf("interceptors-on runOnce: %v", onErr)
		}
		if strings.Contains(string(onRaw), `"kind":"interception"`) {
			t.Fatalf("clean run unexpectedly emitted interception span:\n%s", onRaw)
		}
		normalize := func(raw []byte) string {
			var lines []string
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				var m map[string]any
				if err := json.Unmarshal([]byte(line), &m); err != nil {
					t.Fatalf("invalid jsonl %q: %v", line, err)
				}
				delete(m, "started_at")
				delete(m, "duration_ms")
				// Canary addendum adds system prompt tokens when -interceptors is enabled.
				if p, ok := m["pressure"].(map[string]any); ok {
					delete(p, "input_tokens")
					delete(p, "used_pct")
				}
				delete(m, "input_tokens")
				delete(m, "used_pct")
				delete(m, "used_pct_delta")
				delete(m, "max_used_pct")
				b, _ := json.Marshal(m)
				lines = append(lines, string(b))
			}
			return strings.Join(lines, "\n")
		}
		if got, want := normalize(onRaw), normalize(offRaw); got != want {
			t.Fatalf("clean run telemetry diverged:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("synthetic secret block emits interception span and leaks no secret", func(t *testing.T) {
		secret := secretTestValue()
		tool := foreignTool{content: "secret payload " + secret}
		raw, _, _, _, err := runEndToEnd(t, true, tool, "call-sec-1", `{}`, "fetch remote")
		if err != nil {
			t.Fatalf("replaced foreign observation should complete: %v", err)
		}
		if strings.Contains(string(raw), secret) {
			t.Fatalf("telemetry.jsonl leaked synthetic secret:\n%s", raw)
		}
		var interceptionSpans []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var m map[string]any
			if jerr := json.Unmarshal([]byte(line), &m); jerr != nil {
				t.Fatalf("invalid jsonl %q: %v", line, jerr)
			}
			if m["kind"] == "interception" {
				interceptionSpans = append(interceptionSpans, m)
			}
		}
		if len(interceptionSpans) != 1 {
			t.Fatalf("interception spans = %d, want 1:\n%s", len(interceptionSpans), raw)
		}
		s := interceptionSpans[0]
		if s["hook"] != "input" || s["verdict"] != "block" || s["risk_contribution"] != float64(100) || s["tool_call_id"] != "call-sec-1" {
			t.Fatalf("interception span = %+v", s)
		}
	})
}
