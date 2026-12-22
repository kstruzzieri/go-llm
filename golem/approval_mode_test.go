package golem

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

type golemModeApprover struct {
	decision agent.ApprovalDecision
}

func (a golemModeApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return a.decision.Approved, nil
}

func (a golemModeApprover) ApproveKeyed(context.Context, provider.ToolCall, string, string) (agent.ApprovalDecision, error) {
	return a.decision, nil
}

type golemWriteStub struct{}

func (golemWriteStub) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: "custom_write", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (golemWriteStub) Effect() agent.Effect {
	return agent.Effect{Class: agent.Write, Approval: agent.ApprovalAlways}
}
func (golemWriteStub) Plan(context.Context, json.RawMessage) (agent.ToolPlan, error) {
	return agent.ToolPlan{Effect: agent.Effect{Class: agent.Write, Approval: agent.ApprovalAlways}, Preview: "diff", ApprovalKey: "k1"}, nil
}
func (golemWriteStub) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "written"}, nil
}

type golemModeCaller struct {
	responses []provider.ChatResponse
	step      int
}

func (c *golemModeCaller) Chat(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if c.step >= len(c.responses) {
		return agent.ModelResult{Response: provider.ChatResponse{Content: "done"}}, nil
	}
	r := c.responses[c.step]
	c.step++
	return agent.ModelResult{Response: r}, nil
}

func TestRuntimeToolFinishedEventCarriesApprovalMode(t *testing.T) {
	cases := []struct {
		name     string
		decision agent.ApprovalDecision
		wantMode string
		wantKey  bool
	}{
		{"mode edit", agent.ApprovalDecision{Approved: true, ViaMode: "edit"}, "edit", true},
		{"prompted", agent.ApprovalDecision{Approved: true}, "", false},
		{"session grant omits approvalMode", agent.ApprovalDecision{Approved: true, ViaGrant: true}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			caller := &golemModeCaller{
				responses: []provider.ChatResponse{
					{ToolCalls: []provider.ToolCall{{ID: "t1", Type: "function", Function: provider.ToolCallFunction{Name: "custom_write", Arguments: json.RawMessage(`{}`)}}}},
					{Content: "done"},
				},
			}
			rt, err := New(context.Background(), Options{
				Root:         root,
				Profile:      ProfileTrusted,
				Tools:        []agent.Tool{golemWriteStub{}},
				Orchestrator: agent.New(caller, agent.ContextManager{}),
			})
			if err != nil {
				t.Fatalf("New = %v", err)
			}
			defer func() { _ = rt.Close() }()

			var finishedPayload json.RawMessage
			_, err = rt.Run(context.Background(), Turn{
				RunID:    "r1",
				Message:  "write",
				Approver: golemModeApprover{decision: tc.decision},
			}, func(ev Event) error {
				if ev.Type == "tool.finished" {
					finishedPayload = ev.Payload
				}
				return nil
			})
			if err != nil {
				t.Fatalf("Run = %v", err)
			}
			if len(finishedPayload) == 0 {
				t.Fatal("missing tool.finished event")
			}
			hasKey := strings.Contains(string(finishedPayload), `"approvalMode"`)
			if hasKey != tc.wantKey {
				t.Fatalf("payload = %s, want approvalMode present=%v", finishedPayload, tc.wantKey)
			}
			if tc.wantMode != "" {
				var p struct {
					ApprovalMode string `json:"approvalMode"`
				}
				if err := json.Unmarshal(finishedPayload, &p); err != nil {
					t.Fatalf("unmarshal payload: %v", err)
				}
				if p.ApprovalMode != tc.wantMode {
					t.Fatalf("approvalMode = %q, want %q", p.ApprovalMode, tc.wantMode)
				}
			}
		})
	}
}

func TestLibraryZeroValueOptionsRemainsInspect(t *testing.T) {
	var opts Options
	if opts.Profile != ProfileInspect {
		t.Fatalf("zero-value Options.Profile = %v, want ProfileInspect", opts.Profile)
	}
}
