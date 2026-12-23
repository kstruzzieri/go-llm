package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

type modeDecisionApprover struct {
	decision ApprovalDecision
	freshOK  bool
	freshHit int
}

func (a *modeDecisionApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return a.decision.Approved, nil
}

func (a *modeDecisionApprover) ApproveKeyed(context.Context, provider.ToolCall, string, string) (ApprovalDecision, error) {
	return a.decision, nil
}

func (a *modeDecisionApprover) ApproveFresh(context.Context, provider.ToolCall, string, bool, RiskReport, Exposure) (bool, error) {
	a.freshHit++
	return a.freshOK, nil
}

type captureToolResultObserver struct {
	nopObserver
	events []ToolResultEvent
}

func (o *captureToolResultObserver) OnToolResult(_ context.Context, e ToolResultEvent) error {
	o.events = append(o.events, e)
	return nil
}

type mutatingPlanStub struct {
	name string
	key  string
}

func (t *mutatingPlanStub) Spec() ToolSpec {
	return ToolSpec{Name: t.name, Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (t *mutatingPlanStub) Effect() Effect {
	return Effect{Class: Write, Approval: ApprovalAlways}
}
func (t *mutatingPlanStub) Plan(context.Context, json.RawMessage) (ToolPlan, error) {
	return ToolPlan{Effect: t.Effect(), Preview: "diff", ApprovalKey: t.key}, nil
}
func (t *mutatingPlanStub) Invoke(context.Context, json.RawMessage) (ToolResult, error) {
	return ToolResult{Content: "ok"}, nil
}

func TestApprovalModeProvenanceDistinctFromGrant(t *testing.T) {
	cases := []struct {
		name         string
		decision     ApprovalDecision
		wantGrant    bool
		wantMode     string
		wantJSONMode bool
	}{
		{
			name:         "mode edit keeps ViaGrant false",
			decision:     ApprovalDecision{Approved: true, ViaMode: "edit"},
			wantGrant:    false,
			wantMode:     "edit",
			wantJSONMode: true,
		},
		{
			name:         "mode auto keeps ViaGrant false",
			decision:     ApprovalDecision{Approved: true, ViaMode: "auto"},
			wantGrant:    false,
			wantMode:     "auto",
			wantJSONMode: true,
		},
		{
			name:         "session grant keeps ApprovalMode empty",
			decision:     ApprovalDecision{Approved: true, ViaGrant: true},
			wantGrant:    true,
			wantMode:     "",
			wantJSONMode: false,
		},
		{
			name:         "both set prefers grant and never conflates",
			decision:     ApprovalDecision{Approved: true, ViaGrant: true, ViaMode: "edit"},
			wantGrant:    true,
			wantMode:     "",
			wantJSONMode: false,
		},
		{
			name:         "prompted approval sets neither",
			decision:     ApprovalDecision{Approved: true},
			wantGrant:    false,
			wantMode:     "",
			wantJSONMode: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caller := &scriptedCaller{
				responses: []ModelResult{
					{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}}}}},
					{Response: provider.ChatResponse{Content: "done"}},
				},
			}
			orch := New(caller, ContextManager{})
			obs := &captureToolResultObserver{}
			ap := &modeDecisionApprover{decision: tc.decision}
			res, err := orch.Run(context.Background(), Request{
				Goal:     "write",
				Tools:    []Tool{&mutatingPlanStub{name: "write_file", key: "write:class"}},
				Approver: ap,
			}, obs)
			if err != nil {
				t.Fatalf("Run = %v", err)
			}
			if len(res.ToolCalls) != 1 || len(obs.events) != 1 {
				t.Fatalf("records=%d events=%d, want 1 each", len(res.ToolCalls), len(obs.events))
			}
			rec := res.ToolCalls[0]
			ev := obs.events[0]
			if rec.AutoApproved != tc.wantGrant || rec.ApprovalMode != tc.wantMode {
				t.Fatalf("record = (AutoApproved=%v, ApprovalMode=%q), want (%v, %q)", rec.AutoApproved, rec.ApprovalMode, tc.wantGrant, tc.wantMode)
			}
			if ev.AutoApproved != tc.wantGrant || ev.ApprovalMode != tc.wantMode {
				t.Fatalf("event = (AutoApproved=%v, ApprovalMode=%q), want (%v, %q)", ev.AutoApproved, ev.ApprovalMode, tc.wantGrant, tc.wantMode)
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatalf("marshal record: %v", err)
			}
			hasField := strings.Contains(string(raw), `"ApprovalMode"`)
			if hasField != tc.wantJSONMode {
				t.Fatalf("marshaled record = %s, want ApprovalMode present=%v", raw, tc.wantJSONMode)
			}
		})
	}
}

func TestStrictExposedNeverUsesModeProvenance(t *testing.T) {
	caller := &scriptedCaller{
		responses: []ModelResult{
			{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}}}}},
			{Response: provider.ChatResponse{Content: "done"}},
		},
	}
	orch := New(caller, ContextManager{})
	ap := &modeDecisionApprover{
		decision: ApprovalDecision{Approved: true, ViaMode: "auto"},
		freshOK:  true,
	}
	obs := &captureToolResultObserver{}
	res, err := orch.Run(context.Background(), Request{
		Goal:            "write",
		Tools:           []Tool{&mutatingPlanStub{name: "write_file", key: "write:class"}},
		Approver:        ap,
		StrictApproval:  true,
		ForeignExposure: "mention:pr",
	}, obs)
	if err != nil {
		t.Fatalf("Run = %v", err)
	}
	if ap.freshHit != 1 {
		t.Fatalf("ApproveFresh calls = %d, want 1", ap.freshHit)
	}
	if rec := res.ToolCalls[0]; rec.AutoApproved || rec.ApprovalMode != "" {
		t.Fatalf("exposed strict call recorded AutoApproved=%v ApprovalMode=%q, want false/empty", rec.AutoApproved, rec.ApprovalMode)
	}
	if ev := obs.events[0]; ev.AutoApproved || ev.ApprovalMode != "" {
		t.Fatalf("exposed strict event recorded AutoApproved=%v ApprovalMode=%q, want false/empty", ev.AutoApproved, ev.ApprovalMode)
	}
}
