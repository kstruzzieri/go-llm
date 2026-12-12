package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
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
			if len(res.Steps) != 1 || res.Steps[0].Response.FinishReason != tt.finishReason {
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
	tool := echoTool{name: "spy"}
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
	if res.StopReason != Completed || res.Answer != "all done" {
		t.Fatalf("StopReason = %v, Answer = %q; want Completed, all done", res.StopReason, res.Answer)
	}
	if len(res.Steps) != 2 || res.Steps[0].Response.FinishReason != "length" || res.Steps[1].Response.FinishReason != "stop" {
		t.Errorf("step finish reasons unexpected: %+v", res.Steps)
	}
}
