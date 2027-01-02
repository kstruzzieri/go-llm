package golem

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/provider"
)

type interceptHostObserver struct {
	events []agent.InterceptionEvent
	err    error
}

func (*interceptHostObserver) OnStep(context.Context, agent.StepEvent) error         { return nil }
func (*interceptHostObserver) OnToolCall(context.Context, agent.ToolCallEvent) error { return nil }
func (*interceptHostObserver) OnToken(context.Context, agent.TokenEvent) error       { return nil }
func (h *interceptHostObserver) OnInterception(_ context.Context, e agent.InterceptionEvent) error {
	h.events = append(h.events, e)
	return h.err
}

type plainInterceptionHost struct{ steps int }

func (h *plainInterceptionHost) OnStep(context.Context, agent.StepEvent) error {
	h.steps++
	return nil
}
func (*plainInterceptionHost) OnToolCall(context.Context, agent.ToolCallEvent) error { return nil }
func (*plainInterceptionHost) OnToken(context.Context, agent.TokenEvent) error       { return nil }

func TestEventObserverForwardsOnInterception(t *testing.T) {
	var _ agent.InterceptionObserver = (*eventObserver)(nil)

	newTestCaller := func() agent.ModelCaller {
		calls := 0
		return bncTestCaller(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
			calls++
			if calls == 1 {
				return agent.ModelResult{
					Response: provider.ChatResponse{
						ToolCalls: []provider.ToolCall{{
							ID:   "call-zw-1",
							Type: "function",
							Function: provider.ToolCallFunction{
								Name:      "read_file",
								Arguments: json.RawMessage(`{"path":"tagged.txt"}`),
							},
						}},
						Done: true,
					},
				}, nil
			}
			return agent.ModelResult{
				Response: provider.ChatResponse{Content: "done", Done: true},
			}, nil
		})
	}

	makeRuntime := func(t *testing.T) *Runtime {
		t.Helper()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "tagged.txt"), []byte("normal\u200btext"), 0o644); err != nil {
			t.Fatal(err)
		}
		rt, err := New(context.Background(), Options{
			Root:         root,
			System:       "test",
			Profile:      ProfileInspect,
			MaxSteps:     4,
			Orchestrator: agent.New(newTestCaller(), agent.ContextManager{}, agent.WithInterceptors(interceptor.Defaults()...)),
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt
	}

	t.Run("delivers to opted-in host observer", func(t *testing.T) {
		rt := makeRuntime(t)
		host := &interceptHostObserver{}
		if _, err := rt.Run(context.Background(), Turn{
			RunID:    "run-ic-1",
			Message:  "read tagged.txt",
			Observer: host,
		}, func(Event) error { return nil }); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(host.events) != 1 {
			t.Fatalf("interception events = %d, want 1", len(host.events))
		}
		ev := host.events[0]
		if ev.Hook != agent.HookInput || ev.Verdict != agent.VerdictTag || ev.ToolCallID != "call-zw-1" {
			t.Fatalf("event = %+v", ev)
		}
		if len(ev.Findings) != 1 || ev.Findings[0].Interceptor != "zero_width" || ev.Findings[0].Rule != "zero_width" {
			t.Fatalf("findings = %+v", ev.Findings)
		}
	})

	t.Run("skips plain host observer cleanly", func(t *testing.T) {
		rt := makeRuntime(t)
		plain := &plainInterceptionHost{}
		if _, ok := agent.Observer(plain).(agent.InterceptionObserver); ok {
			t.Fatal("plainInterceptionHost must not implement InterceptionObserver")
		}
		if _, err := rt.Run(context.Background(), Turn{
			RunID:    "run-ic-plain",
			Message:  "read tagged.txt",
			Observer: plain,
		}, func(Event) error { return nil }); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if plain.steps != 2 {
			t.Fatalf("steps = %d, want 2", plain.steps)
		}
	})

	t.Run("wraps host error as observer_failed", func(t *testing.T) {
		rt := makeRuntime(t)
		sentinel := errors.New("host interception failure")
		host := &interceptHostObserver{err: sentinel}
		var failedCode string
		_, err := rt.Run(context.Background(), Turn{
			RunID:    "run-ic-err",
			Message:  "read tagged.txt",
			Observer: host,
		}, func(ev Event) error {
			if ev.Type == "run.failed" {
				var p struct {
					Code string `json:"code"`
				}
				if b, mErr := json.Marshal(ev.Payload); mErr == nil {
					_ = json.Unmarshal(b, &p)
					failedCode = p.Code
				}
			}
			return nil
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want sentinel", err)
		}
		if failedCode != "observer_failed" {
			t.Fatalf("failed code = %q, want observer_failed", failedCode)
		}
	})
}
