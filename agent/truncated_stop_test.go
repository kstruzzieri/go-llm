package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

func TestOrchestrator_TruncatedFinalReplyStopsAsTruncated(t *testing.T) {
	tests := []struct {
		name         string
		finishReason string
		wantStop     StopReason
		wantString   string
	}{
		{"length stops as Truncated", "length", Truncated, "truncated"},
		{"stop completes", "stop", Completed, "completed"},
		{"unreported completes", "", Completed, "completed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mc := &recoveryCaller{
				script: []recoveryStep{{
					result: ModelResult{Response: provider.ChatResponse{
						Content:      "partial answer",
						Done:         true,
						FinishReason: tt.finishReason,
					}},
				}},
			}
			o := newTestOrchestrator(mc)
			res, err := o.Run(context.Background(), Request{Goal: "summarize"}, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.StopReason != tt.wantStop || res.StopReason.String() != tt.wantString {
				t.Fatalf("StopReason = %v (%q), want %v (%q)", res.StopReason, res.StopReason.String(), tt.wantStop, tt.wantString)
			}
			if res.Answer != "partial answer" {
				t.Errorf("Answer = %q, want %q", res.Answer, "partial answer")
			}
			if len(res.Steps) != 1 {
				t.Fatalf("steps = %d, want 1", len(res.Steps))
			}
			if res.Steps[0].Response.FinishReason != tt.finishReason {
				t.Errorf("Steps[0].Response.FinishReason = %q, want %q", res.Steps[0].Response.FinishReason, tt.finishReason)
			}
		})
	}
}

func TestOrchestrator_TruncatedRecoveryStepStopsAsTruncated(t *testing.T) {
	t.Run("recovery step cut at length stops as Truncated", func(t *testing.T) {
		mc := &recoveryCaller{
			script: []recoveryStep{
				{result: ModelResult{Response: provider.ChatResponse{Thinking: "reasoning hit limit", Done: true, FinishReason: "length"}}},
				{result: ModelResult{Response: provider.ChatResponse{Content: "cut off", Done: true, FinishReason: "length"}}},
			},
		}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:                      "answer",
			MaxSteps:                  4,
			RecoverThinkingOnlyAnswer: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != Truncated {
			t.Fatalf("StopReason = %v, want Truncated", res.StopReason)
		}
		if res.Answer != "cut off" {
			t.Errorf("Answer = %q, want %q", res.Answer, "cut off")
		}
		if len(res.Steps) != 2 || res.Steps[0].Response.FinishReason != "length" || res.Steps[1].Response.FinishReason != "length" {
			t.Errorf("step finish reasons = %+v, want both length", res.Steps)
		}
	})

	t.Run("thinking-only length step still recovers when retry completes", func(t *testing.T) {
		mc := &recoveryCaller{
			script: []recoveryStep{
				{result: ModelResult{Response: provider.ChatResponse{Thinking: "reasoning hit limit", Done: true, FinishReason: "length"}}},
				{result: ModelResult{Response: provider.ChatResponse{Content: "PELICAN", Done: true, FinishReason: "stop"}}},
			},
		}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:                      "answer",
			MaxSteps:                  4,
			RecoverThinkingOnlyAnswer: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != Completed || res.Answer != "PELICAN" {
			t.Fatalf("StopReason = %v, Answer = %q; want Completed, PELICAN", res.StopReason, res.Answer)
		}
	})
}

func TestOrchestrator_IntermediateLengthWithToolCallContinues(t *testing.T) {
	invoked := 0
	tool := spyTool{invoked: &invoked}
	mc := &recoveryCaller{
		script: []recoveryStep{
			{result: ModelResult{Response: provider.ChatResponse{
				ToolCalls:    []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "spy", Arguments: json.RawMessage(`{}`)}}},
				Done:         true,
				FinishReason: "length",
			}}},
			{result: ModelResult{Response: provider.ChatResponse{
				Content:      "all done",
				Done:         true,
				FinishReason: "stop",
			}}},
		},
	}
	o := newTestOrchestrator(mc)
	res, err := o.Run(context.Background(), Request{Goal: "run tool", Tools: []Tool{tool}}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != Completed || res.Answer != "all done" || invoked != 1 {
		t.Fatalf("StopReason = %v, Answer = %q, invocations = %d; want Completed, all done, 1", res.StopReason, res.Answer, invoked)
	}
	if len(res.Steps) != 2 || res.Steps[0].Response.FinishReason != "length" || res.Steps[1].Response.FinishReason != "stop" {
		t.Errorf("step finish reasons unexpected: %+v", res.Steps)
	}
}

// An unfinished object arrives as a valid JSON string after the OpenAI
// adapter assembles it. Exercise that boundary through the real router.
func TestOrchestrator_TruncatedStreamToolCalls(t *testing.T) {
	const partial = `{"index":0,"id":"cut","type":"function","function":{"name":"spy","arguments":"{\"q\":"}}`
	const complete = `{"index":1,"id":"good","type":"function","function":{"name":"spy","arguments":"{}"}}`
	for _, tc := range []struct {
		name, calls string
		wantStop    StopReason
		wantInvoked int
	}{
		{"unfinished object", partial, Truncated, 0},
		{"missing arguments", `{"index":0,"id":"cut","function":{"name":"spy"}}`, Truncated, 0},
		{"missing name", `{"index":0,"id":"cut","function":{"arguments":"{}"}}`, Truncated, 0},
		{"non-object", `{"index":0,"id":"cut","function":{"name":"spy","arguments":"[]"}}`, Truncated, 0},
		{"mixed", partial + "," + complete, Completed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					_, _ = fmt.Fprintln(w, `{"data":[{"id":"qwen3:8b"}]}`)
				case "/v1/chat/completions":
					w.Header().Set("Content-Type", "text/event-stream")
					delta, reason := `{"content":"done"}`, "stop"
					if requests.Add(1) == 1 {
						delta, reason = `{"content":"part","tool_calls":[`+tc.calls+`]}`, "length"
					}
					_, _ = fmt.Fprintf(w, `data: {"choices":[{"delta":%s}]}

data: {"choices":[{"delta":{},"finish_reason":%q}],"usage":{"completion_tokens":1}}

data: [DONE]

`, delta, reason)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			p := openaicompat.NewProvider(openaicompat.NewClient(srv.URL))
			reg := provider.NewRegistry()
			if err := reg.Register(p); err != nil {
				t.Fatal(err)
			}
			if err := reg.RefreshModels(t.Context(), p.Name()); err != nil {
				t.Fatal(err)
			}
			models, err := provider.NewModelRegistry(reg, nil)
			if err != nil {
				t.Fatal(err)
			}
			models.SetCapabilityOverride(func(provider.ModelKey) []string { return []string{"chat", "stream", "tool_call"} })
			router := provider.NewRouter(models, reg, provider.WithAvailableRAM(256))
			defer func() { _ = router.Close() }()
			orch := New(NewRouterModelCallerWithChain(router, []string{p.Name() + "/qwen3:8b"}), ContextManager{})
			invoked := 0
			res, err := orch.Run(t.Context(), Request{Goal: "run", Tools: []Tool{spyTool{invoked: &invoked}}, MaxSteps: 2}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.StopReason != tc.wantStop || invoked != tc.wantInvoked || len(res.ToolCalls) != tc.wantInvoked || int(requests.Load()) != 1+tc.wantInvoked {
				t.Fatalf("stop=%v, invoked=%d, recorded=%d, requests=%d", res.StopReason, invoked, len(res.ToolCalls), requests.Load())
			}
			if len(res.Steps) != 1+tc.wantInvoked {
				t.Fatalf("steps = %d, want %d", len(res.Steps), 1+tc.wantInvoked)
			}
			first := res.Steps[0].Response
			if len(first.ToolCalls) != 1+tc.wantInvoked || first.ToolCalls[0].ID != "cut" || first.FinishReason != "length" {
				t.Fatalf("original step changed: %+v", first)
			}
			if tc.wantStop == Truncated && res.Answer != "part" {
				t.Fatalf("lost partial answer: %q", res.Answer)
			}
			kept := 0
			for _, msg := range res.Messages {
				for _, c := range msg.ToolCalls {
					kept++
					if c.ID != "good" {
						t.Errorf("incomplete call in history: %+v", c)
					}
				}
			}
			if kept != tc.wantInvoked {
				t.Errorf("history contains %d tool calls, want %d", kept, tc.wantInvoked)
			}
		})
	}
}
