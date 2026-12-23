package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

type prefixPlanTool struct {
	name        string
	effect      Effect
	preview     string
	key         string
	prefixGrant *ApprovalCandidate
	invoked     int
}

func (t *prefixPlanTool) Spec() ToolSpec {
	return ToolSpec{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object"}`),
	}
}

func (t *prefixPlanTool) Effect() Effect { return t.effect }

func (t *prefixPlanTool) Plan(context.Context, json.RawMessage) (ToolPlan, error) {
	return ToolPlan{
		Effect:      t.effect,
		Preview:     t.preview,
		ApprovalKey: t.key,
		PrefixGrant: t.prefixGrant,
	}, nil
}

func (t *prefixPlanTool) Invoke(context.Context, json.RawMessage) (ToolResult, error) {
	t.invoked++
	return ToolResult{Content: "ok"}, nil
}

type prefixCapturingApprover struct {
	decision      ApprovalDecision
	freshApproved bool
	prefixCalls   int
	freshCalls    int
	gotPreview    string
	gotKey        string
	gotPrefix     *ApprovalCandidate
	gotRisk       RiskReport
}

func (a *prefixCapturingApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, nil
}

func (a *prefixCapturingApprover) ApproveWithPrefix(_ context.Context, _ provider.ToolCall, preview, key string, prefixGrant *ApprovalCandidate, risk RiskReport) (ApprovalDecision, error) {
	a.prefixCalls++
	a.gotPreview = preview
	a.gotKey = key
	if prefixGrant != nil {
		cp := *prefixGrant
		a.gotPrefix = &cp
	} else {
		a.gotPrefix = nil
	}
	a.gotRisk = risk
	return a.decision, nil
}

func (a *prefixCapturingApprover) ApproveFresh(_ context.Context, _ provider.ToolCall, _ string, _ bool, _ RiskReport, _ Exposure) (bool, error) {
	a.freshCalls++
	return a.freshApproved, nil
}

func TestPrefixApproverReceivesClonedSanitizedCandidate(t *testing.T) {
	rawCandidate := &ApprovalCandidate{
		Key:   "exec-prefix:v1:opaque-key-\x1b",
		Label: "go test\x1b[31mred\x1b[0m",
	}
	tool := &prefixPlanTool{
		name:        "run_command",
		effect:      Effect{Class: Exec, Approval: ApprovalAlways},
		preview:     "run command:\x1b[31m\n",
		key:         "exec:v3:exact-key",
		prefixGrant: rawCandidate,
	}
	ap := &prefixCapturingApprover{decision: ApprovalDecision{Approved: true, ViaGrant: true}}
	mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
		{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
	})}
	o := newTestOrchestrator(mc)
	res, err := o.Run(context.Background(), Request{Goal: "run tests", Tools: []Tool{tool}, Approver: ap}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ap.prefixCalls != 1 || tool.invoked != 1 {
		t.Fatalf("prefixCalls=%d invoked=%d, want 1, 1", ap.prefixCalls, tool.invoked)
	}
	if ap.gotKey != "exec:v3:exact-key" {
		t.Fatalf("exact key = %q, want exec:v3:exact-key", ap.gotKey)
	}
	if ap.gotPrefix == nil {
		t.Fatal("gotPrefix = nil, want candidate")
	}
	// Key passes through byte-identical (opaque); Label is sanitized.
	if ap.gotPrefix.Key != rawCandidate.Key {
		t.Fatalf("prefix key = %q, want %q", ap.gotPrefix.Key, rawCandidate.Key)
	}
	if strings.Contains(ap.gotPrefix.Label, "\x1b") || !strings.Contains(ap.gotPrefix.Label, `\x1b`) {
		t.Fatalf("prefix label was not sanitized: %q", ap.gotPrefix.Label)
	}
	if strings.Contains(ap.gotPreview, "\x1b") {
		t.Fatalf("preview was not sanitized: %q", ap.gotPreview)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].AutoApproved {
		t.Fatalf("ToolCalls = %+v, want AutoApproved=true", res.ToolCalls)
	}
}

func TestPrefixApproverEmptyKeyNormalizesToNil(t *testing.T) {
	tool := &prefixPlanTool{
		name:        "run_command",
		effect:      Effect{Class: Exec, Approval: ApprovalAlways},
		preview:     "preview",
		key:         "exec:v3:exact",
		prefixGrant: &ApprovalCandidate{Key: "", Label: "go test"},
	}
	ap := &prefixCapturingApprover{decision: ApprovalDecision{Approved: true}}
	mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
		{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
	})}
	o := newTestOrchestrator(mc)
	if _, err := o.Run(context.Background(), Request{Goal: "run", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ap.prefixCalls != 1 || ap.gotPrefix != nil {
		t.Fatalf("prefixCalls=%d gotPrefix=%+v, want 1 and nil", ap.prefixCalls, ap.gotPrefix)
	}
}

type fallbackRiskApprover struct {
	calls   int
	lastKey string
}

func (a *fallbackRiskApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, nil
}

func (a *fallbackRiskApprover) ApproveWithRisk(_ context.Context, _ provider.ToolCall, _, key string, _ RiskReport) (ApprovalDecision, error) {
	a.calls++
	a.lastKey = key
	return ApprovalDecision{Approved: true}, nil
}

type fallbackKeyedApprover struct {
	calls   int
	lastKey string
}

func (a *fallbackKeyedApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, nil
}

func (a *fallbackKeyedApprover) ApproveKeyed(_ context.Context, _ provider.ToolCall, _, key string) (ApprovalDecision, error) {
	a.calls++
	a.lastKey = key
	return ApprovalDecision{Approved: true}, nil
}

func TestPrefixApproverBackwardCompatibleFallbacks(t *testing.T) {
	tool := &prefixPlanTool{
		name:        "run_command",
		effect:      Effect{Class: Exec, Approval: ApprovalAlways},
		preview:     "preview",
		key:         "exec:v3:exact",
		prefixGrant: &ApprovalCandidate{Key: "exec-prefix:v1:abc", Label: "go test"},
	}
	t.Run("RiskApprover still called when PrefixApprover not implemented", func(t *testing.T) {
		ap := &fallbackRiskApprover{}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "run", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.calls != 1 || ap.lastKey != "exec:v3:exact" {
			t.Fatalf("RiskApprover calls=%d key=%q, want 1 and exact key", ap.calls, ap.lastKey)
		}
	})
	t.Run("KeyedApprover still called when neither Prefix nor Risk implemented", func(t *testing.T) {
		ap := &fallbackKeyedApprover{}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "run", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.calls != 1 || ap.lastKey != "exec:v3:exact" {
			t.Fatalf("KeyedApprover calls=%d key=%q, want 1 and exact key", ap.calls, ap.lastKey)
		}
	})
}

func TestStrictApproverSuspendsPrefixGrantsWhenExposed(t *testing.T) {
	tool := &prefixPlanTool{
		name:        "run_command",
		effect:      Effect{Class: Exec, Approval: ApprovalAlways},
		preview:     "preview",
		key:         "exec:v3:exact",
		prefixGrant: &ApprovalCandidate{Key: "exec-prefix:v1:abc", Label: "go test"},
	}

	t.Run("clean strict run forwards PrefixGrant", func(t *testing.T) {
		ap := &prefixCapturingApprover{decision: ApprovalDecision{Approved: true, ViaGrant: true}}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:           "run",
			Tools:          []Tool{tool},
			Approver:       ap,
			StrictApproval: true,
			PriorExposure:  &Exposure{Recorded: true},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.prefixCalls != 1 || ap.freshCalls != 0 || ap.gotPrefix == nil || ap.gotPrefix.Key != "exec-prefix:v1:abc" {
			t.Fatalf("clean run: prefixCalls=%d freshCalls=%d gotPrefix=%+v", ap.prefixCalls, ap.freshCalls, ap.gotPrefix)
		}
		if len(res.ToolCalls) != 1 || !res.ToolCalls[0].AutoApproved {
			t.Fatalf("clean run ToolCalls = %+v, want AutoApproved=true", res.ToolCalls)
		}
	})

	t.Run("exposed strict run routes to ApproveFresh and clears ViaGrant", func(t *testing.T) {
		ap := &prefixCapturingApprover{
			decision:      ApprovalDecision{Approved: true, ViaGrant: true},
			freshApproved: true,
		}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:           "run",
			Tools:          []Tool{tool},
			Approver:       ap,
			StrictApproval: true,
			PriorExposure:  &Exposure{Recorded: true, Foreign: true, First: "tool:mcp__docs__fetch"},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.prefixCalls != 0 || ap.freshCalls != 1 {
			t.Fatalf("exposed run: prefixCalls=%d freshCalls=%d, want 0, 1", ap.prefixCalls, ap.freshCalls)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].AutoApproved || !res.ToolCalls[0].Invoked {
			t.Fatalf("exposed run ToolCalls = %+v, want Invoked=true AutoApproved=false", res.ToolCalls)
		}
	})
}
