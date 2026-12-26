package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

func TestOrchestrator_OnBeforeNextCall_ContinueAndStop(t *testing.T) {
	echoTool := bncFuncTool{
		spec: ToolSpec{Name: "echo"},
		fn: func(_ context.Context, _ json.RawMessage) (ToolResult, error) {
			return ToolResult{Content: "ok"}, nil
		},
	}

	makeStepCall := func(id string, prompt, comp int) ModelResult {
		return ModelResult{
			Response: provider.ChatResponse{
				ToolCalls: []provider.ToolCall{{
					ID:   id,
					Type: "function",
					Function: provider.ToolCallFunction{
						Name:      "echo",
						Arguments: json.RawMessage(`{}`),
					},
				}},
				Done:  true,
				Usage: provider.Usage{PromptTokens: prompt, CompletionTokens: comp, TotalTokens: prompt + comp},
			},
			RouteOutcome: &provider.RouteOutcome{
				ActualModel: provider.ModelKey{Provider: "local", Model: "m"},
			},
		}
	}

	t.Run("stop returns UsageLimitReached with no further model call", func(t *testing.T) {
		var calls int
		caller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
			calls++
			return makeStepCall("c1", 600_000, 500_000), nil
		})
		orch := New(caller, ContextManager{})

		var seenEvents []BeforeNextCallEvent
		res, err := orch.Run(context.Background(), Request{
			Goal:     "loop",
			Tools:    []Tool{echoTool},
			MaxSteps: 5,
			OnBeforeNextCall: func(_ context.Context, ev BeforeNextCallEvent) (BeforeNextCallDecision, error) {
				seenEvents = append(seenEvents, ev)
				return BeforeNextCallDecision{Action: BeforeNextCallStop}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != UsageLimitReached {
			t.Fatalf("StopReason = %v (%s), want UsageLimitReached", res.StopReason, res.StopReason.String())
		}
		if res.StopReason.String() != "usage_limit_reached" {
			t.Fatalf("StopReason.String() = %q, want usage_limit_reached", res.StopReason.String())
		}
		if calls != 1 {
			t.Fatalf("model calls = %d, want 1", calls)
		}
		if len(seenEvents) != 1 || seenEvents[0].StepsUsed != 1 || len(seenEvents[0].Steps) != 1 {
			t.Fatalf("seenEvents = %+v, want 1 event with 1 step", seenEvents)
		}
		if seenEvents[0].Steps[0].Response.Usage.PromptTokens != 600_000 {
			t.Fatalf("step usage prompt = %d, want 600000", seenEvents[0].Steps[0].Response.Usage.PromptTokens)
		}
	})

	t.Run("continue proceeds then stops on second threshold", func(t *testing.T) {
		var calls int
		caller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
			calls++
			if calls <= 2 {
				return makeStepCall("c", 500_000, 100_000), nil
			}
			return ModelResult{
				Response: provider.ChatResponse{Content: "done", Done: true},
			}, nil
		})
		orch := New(caller, ContextManager{})

		hookCalls := 0
		res, err := orch.Run(context.Background(), Request{
			Goal:     "loop",
			Tools:    []Tool{echoTool},
			MaxSteps: 5,
			OnBeforeNextCall: func(_ context.Context, ev BeforeNextCallEvent) (BeforeNextCallDecision, error) {
				hookCalls++
				if hookCalls == 1 {
					return BeforeNextCallDecision{Action: BeforeNextCallContinue}, nil
				}
				return BeforeNextCallDecision{Action: BeforeNextCallStop}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != UsageLimitReached {
			t.Fatalf("StopReason = %v, want UsageLimitReached", res.StopReason)
		}
		if calls != 2 || hookCalls != 2 {
			t.Fatalf("calls=%d hookCalls=%d, want 2/2", calls, hookCalls)
		}
	})

	t.Run("hook error aborts run", func(t *testing.T) {
		wantErr := errors.New("prompt aborted")
		caller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
			return makeStepCall("c1", 100, 10), nil
		})
		orch := New(caller, ContextManager{})
		_, err := orch.Run(context.Background(), Request{
			Goal:     "loop",
			Tools:    []Tool{echoTool},
			MaxSteps: 3,
			OnBeforeNextCall: func(_ context.Context, _ BeforeNextCallEvent) (BeforeNextCallDecision, error) {
				return BeforeNextCallDecision{}, wantErr
			},
		}, nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("step cap stop does not invoke OnBeforeNextCall", func(t *testing.T) {
		caller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
			return makeStepCall("c1", 100, 10), nil
		})
		orch := New(caller, ContextManager{})
		hookCalled := false
		res, err := orch.Run(context.Background(), Request{
			Goal:     "loop",
			Tools:    []Tool{echoTool},
			MaxSteps: 1,
			OnStepCap: func(_ context.Context, _ StepCapEvent) (StepCapDecision, error) {
				return StepCapDecision{Action: StepCapStop}, nil
			},
			OnBeforeNextCall: func(_ context.Context, _ BeforeNextCallEvent) (BeforeNextCallDecision, error) {
				hookCalled = true
				return BeforeNextCallDecision{Action: BeforeNextCallContinue}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.StopReason != StepCapReached {
			t.Fatalf("StopReason = %v, want StepCapReached", res.StopReason)
		}
		if hookCalled {
			t.Fatal("OnBeforeNextCall must not run when OnStepCap chose StepCapStop")
		}
	})
}

func TestOrchestrator_OnBeforeNextCall_LiveDescendantUsageSnapshot(t *testing.T) {
	childCaller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
		return ModelResult{
			Response: provider.ChatResponse{
				Content: "child done",
				Done:    true,
				Usage:   provider.Usage{PromptTokens: 400_000, CompletionTokens: 100_000, TotalTokens: 500_000},
			},
		}, nil
	})
	// Spawn two concurrent nested Runs inside a tool to verify mutex-protected
	// live DescendantUsage snapshots under -race.
	nestedTool := bncFuncTool{
		spec: ToolSpec{Name: "spawn_children"},
		fn: func(ctx context.Context, _ json.RawMessage) (ToolResult, error) {
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = New(childCaller, ContextManager{}).Run(ctx, Request{Goal: "sub", MaxSteps: 2}, nil)
				}()
			}
			wg.Wait()
			return ToolResult{Content: "children finished"}, nil
		},
	}

	parentCaller := bncCallerFunc(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (ModelResult, error) {
		return ModelResult{
			Response: provider.ChatResponse{
				ToolCalls: []provider.ToolCall{{
					ID:   "c1",
					Type: "function",
					Function: provider.ToolCallFunction{
						Name:      "spawn_children",
						Arguments: json.RawMessage(`{}`),
					},
				}},
				Done:  true,
				Usage: provider.Usage{PromptTokens: 20_000, CompletionTokens: 5_000, TotalTokens: 25_000},
			},
		}, nil
	})

	var snap *provider.Usage
	res, err := New(parentCaller, ContextManager{}).Run(context.Background(), Request{
		Goal:     "parent",
		Tools:    []Tool{nestedTool},
		MaxSteps: 4,
		OnBeforeNextCall: func(_ context.Context, ev BeforeNextCallEvent) (BeforeNextCallDecision, error) {
			snap = ev.DescendantUsage
			return BeforeNextCallDecision{Action: BeforeNextCallStop}, nil
		},
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != UsageLimitReached {
		t.Fatalf("StopReason = %v, want UsageLimitReached", res.StopReason)
	}
	if snap == nil {
		t.Fatal("DescendantUsage snapshot was nil inside OnBeforeNextCall")
	}
	if snap.PromptTokens != 800_000 || snap.CompletionTokens != 200_000 {
		t.Fatalf("DescendantUsage snapshot = %+v, want prompt=800000 completion=200000", *snap)
	}
}

type bncCallerFunc func(context.Context, provider.ChatRequest, func(provider.ChatResponse) error) (ModelResult, error)

func (f bncCallerFunc) Chat(ctx context.Context, req provider.ChatRequest, onTok func(provider.ChatResponse) error) (ModelResult, error) {
	return f(ctx, req, onTok)
}

type bncFuncTool struct {
	spec ToolSpec
	fn   func(context.Context, json.RawMessage) (ToolResult, error)
}

func (f bncFuncTool) Spec() ToolSpec { return f.spec }
func (f bncFuncTool) Effect() Effect { return Effect{Class: Read, Approval: ApprovalNever} }
func (f bncFuncTool) Invoke(ctx context.Context, args json.RawMessage) (ToolResult, error) {
	return f.fn(ctx, args)
}
