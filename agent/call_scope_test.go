package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

type scopeRecorderTool struct {
	mu           sync.Mutex
	planScopes   []string
	invokeScopes []string
}

func (*scopeRecorderTool) Spec() ToolSpec {
	return ToolSpec{Name: "scope_rec", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (*scopeRecorderTool) Effect() Effect {
	return Effect{Class: Write, Approval: ApprovalAlways}
}
func (t *scopeRecorderTool) Plan(ctx context.Context, _ json.RawMessage) (ToolPlan, error) {
	t.mu.Lock()
	t.planScopes = append(t.planScopes, ToolCallScope(ctx))
	t.mu.Unlock()
	return ToolPlan{Effect: t.Effect(), Preview: "rec"}, nil
}
func (t *scopeRecorderTool) Invoke(ctx context.Context, _ json.RawMessage) (ToolResult, error) {
	t.mu.Lock()
	t.invokeScopes = append(t.invokeScopes, ToolCallScope(ctx))
	t.mu.Unlock()
	return ToolResult{Content: "ok"}, nil
}

func TestToolCallScope_OutsideDispatchIsEmpty(t *testing.T) {
	if got := ToolCallScope(nil); got != "" { //nolint:staticcheck // testing nil ctx contract
		t.Fatalf("ToolCallScope(nil) = %q, want empty", got)
	}
	if got := ToolCallScope(context.Background()); got != "" {
		t.Fatalf("ToolCallScope(Background) = %q, want empty", got)
	}
}

type allowAllApprover struct{}

func (allowAllApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return true, nil
}

func TestToolCallScope_SharedAcrossPlanAndInvokeUniquePerCall(t *testing.T) {
	tool := &scopeRecorderTool{}
	call := func(id string) provider.ToolCall {
		return provider.ToolCall{
			ID:       id,
			Type:     "function",
			Function: provider.ToolCallFunction{Name: "scope_rec", Arguments: json.RawMessage(`{}`)},
		}
	}
	mc := &scriptedCaller{responses: []ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call("c1"), call("c2")}}},
		{Response: provider.ChatResponse{Content: "done", Done: true}},
	}}
	o := newTestOrchestrator(mc)
	res, err := o.Run(context.Background(), Request{
		Goal:     "two calls",
		Tools:    []Tool{tool},
		Approver: allowAllApprover{},
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.StopReason != Completed {
		t.Fatalf("StopReason = %v, want Completed", res.StopReason)
	}
	if len(tool.planScopes) != 2 || len(tool.invokeScopes) != 2 {
		t.Fatalf("planScopes=%v invokeScopes=%v, want 2 each", tool.planScopes, tool.invokeScopes)
	}
	for i := range 2 {
		if tool.planScopes[i] == "" {
			t.Fatalf("call %d plan scope is empty", i)
		}
		if tool.planScopes[i] != tool.invokeScopes[i] {
			t.Fatalf("call %d plan scope %q != invoke scope %q", i, tool.planScopes[i], tool.invokeScopes[i])
		}
	}
	if tool.planScopes[0] == tool.planScopes[1] {
		t.Fatalf("distinct calls shared scope %q", tool.planScopes[0])
	}
}
