package golem

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

type bncTestCaller func(context.Context, provider.ChatRequest, func(provider.ChatResponse) error) (agent.ModelResult, error)

func (f bncTestCaller) Chat(ctx context.Context, req provider.ChatRequest, onTok func(provider.ChatResponse) error) (agent.ModelResult, error) {
	return f(ctx, req, onTok)
}

func TestRuntime_ThreadsOnBeforeNextCall(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := 0
	caller := bncTestCaller(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
		calls++
		return agent.ModelResult{
			Response: provider.ChatResponse{
				ToolCalls: []provider.ToolCall{{
					ID:   "c1",
					Type: "function",
					Function: provider.ToolCallFunction{
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"note.txt"}`),
					},
				}},
				Done:  true,
				Usage: provider.Usage{PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200},
			},
		}, nil
	})
	rt, err := New(context.Background(), Options{
		Root:         root,
		System:       "test",
		Profile:      ProfileInspect,
		MaxSteps:     4,
		Orchestrator: agent.New(caller, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	var sawEvent *agent.BeforeNextCallEvent
	res, err := rt.Run(context.Background(), Turn{
		RunID:   "test-run-1",
		Message: "read note.txt",
		OnBeforeNextCall: func(_ context.Context, ev agent.BeforeNextCallEvent) (agent.BeforeNextCallDecision, error) {
			cp := ev
			sawEvent = &cp
			return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallStop}, nil
		},
	}, func(Event) error { return nil })
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if sawEvent == nil || sawEvent.StepsUsed != 1 {
		t.Fatalf("OnBeforeNextCall event = %+v, want StepsUsed=1", sawEvent)
	}
	if res.StopReason != agent.UsageLimitReached {
		t.Fatalf("StopReason = %v, want UsageLimitReached", res.StopReason)
	}
	if calls != 1 {
		t.Fatalf("model calls = %d, want 1", calls)
	}
}
