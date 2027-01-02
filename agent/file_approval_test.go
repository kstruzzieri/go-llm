package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

type filePlanTool struct {
	name        string
	effect      Effect
	preview     string
	key         string
	prefixGrant *ApprovalCandidate
	fileGrant   *ApprovalCandidate
	invoked     int
}

func (t *filePlanTool) Spec() ToolSpec {
	return ToolSpec{
		Name:       t.name,
		Parameters: json.RawMessage(`{"type":"object"}`),
	}
}

func (t *filePlanTool) Effect() Effect { return t.effect }

func (t *filePlanTool) Plan(context.Context, json.RawMessage) (ToolPlan, error) {
	return ToolPlan{
		Effect:      t.effect,
		Preview:     t.preview,
		ApprovalKey: t.key,
		PrefixGrant: t.prefixGrant,
		FileGrant:   t.fileGrant,
	}, nil
}

func (t *filePlanTool) Invoke(context.Context, json.RawMessage) (ToolResult, error) {
	t.invoked++
	return ToolResult{Content: "ok"}, nil
}

type fileCapturingApprover struct {
	decision      ApprovalDecision
	freshApproved bool
	fileCalls     int
	freshCalls    int
	gotPreview    string
	gotKey        string
	gotFile       *ApprovalCandidate
	gotRisk       RiskReport
}

func (a *fileCapturingApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, nil
}

func (a *fileCapturingApprover) ApproveWithFile(_ context.Context, _ provider.ToolCall, preview, key string, fileGrant *ApprovalCandidate, risk RiskReport) (ApprovalDecision, error) {
	a.fileCalls++
	a.gotPreview = preview
	a.gotKey = key
	if fileGrant != nil {
		cp := *fileGrant
		a.gotFile = &cp
	} else {
		a.gotFile = nil
	}
	a.gotRisk = risk
	return a.decision, nil
}

func (a *fileCapturingApprover) ApproveFresh(_ context.Context, _ provider.ToolCall, _ string, _ bool, _ RiskReport, _ Exposure) (bool, error) {
	a.freshCalls++
	return a.freshApproved, nil
}

type dualCapturingApprover struct {
	decision    ApprovalDecision
	prefixCalls int
	fileCalls   int
	gotPrefix   *ApprovalCandidate
	gotFile     *ApprovalCandidate
}

func (a *dualCapturingApprover) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, nil
}

func (a *dualCapturingApprover) ApproveWithPrefix(_ context.Context, _ provider.ToolCall, _, _ string, prefixGrant *ApprovalCandidate, _ RiskReport) (ApprovalDecision, error) {
	a.prefixCalls++
	if prefixGrant != nil {
		cp := *prefixGrant
		a.gotPrefix = &cp
	} else {
		a.gotPrefix = nil
	}
	return a.decision, nil
}

func (a *dualCapturingApprover) ApproveWithFile(_ context.Context, _ provider.ToolCall, _, _ string, fileGrant *ApprovalCandidate, _ RiskReport) (ApprovalDecision, error) {
	a.fileCalls++
	if fileGrant != nil {
		cp := *fileGrant
		a.gotFile = &cp
	} else {
		a.gotFile = nil
	}
	return a.decision, nil
}

func TestFileApproverReceivesClonedSanitizedCandidate(t *testing.T) {
	rawCandidate := &ApprovalCandidate{
		Key:   "file:v1:opaque-key-\x1b",
		Label: "dir/file\x1b[31m.go\x1b[0m",
	}
	tool := &filePlanTool{
		name:      "write_file",
		effect:    Effect{Class: Write, Approval: ApprovalOnWrite},
		preview:   "new file: a.go\x1b[31m\n",
		key:       "write-class:files",
		fileGrant: rawCandidate,
	}
	ap := &fileCapturingApprover{decision: ApprovalDecision{Approved: true, ViaGrant: true}}
	mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
		{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
	})}
	o := newTestOrchestrator(mc)
	res, err := o.Run(context.Background(), Request{Goal: "write file", Tools: []Tool{tool}, Approver: ap}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ap.fileCalls != 1 || tool.invoked != 1 {
		t.Fatalf("fileCalls=%d invoked=%d, want 1, 1", ap.fileCalls, tool.invoked)
	}
	if ap.gotKey != "write-class:files" {
		t.Fatalf("key = %q, want write-class:files", ap.gotKey)
	}
	if ap.gotFile == nil {
		t.Fatal("gotFile = nil, want candidate")
	}
	if ap.gotFile.Key != rawCandidate.Key {
		t.Fatalf("file key = %q, want %q", ap.gotFile.Key, rawCandidate.Key)
	}
	if strings.Contains(ap.gotFile.Label, "\x1b") || !strings.Contains(ap.gotFile.Label, `\x1b`) {
		t.Fatalf("file label was not sanitized: %q", ap.gotFile.Label)
	}
	if strings.Contains(ap.gotPreview, "\x1b") {
		t.Fatalf("preview was not sanitized: %q", ap.gotPreview)
	}
	if len(res.ToolCalls) != 1 || !res.ToolCalls[0].AutoApproved {
		t.Fatalf("ToolCalls = %+v, want AutoApproved=true", res.ToolCalls)
	}
}

func TestFileApproverEmptyKeyNormalizesToNil(t *testing.T) {
	tool := &filePlanTool{
		name:      "write_file",
		effect:    Effect{Class: Write, Approval: ApprovalOnWrite},
		preview:   "preview",
		key:       "write-class:files",
		fileGrant: &ApprovalCandidate{Key: "", Label: "a.go"},
	}
	ap := &fileCapturingApprover{decision: ApprovalDecision{Approved: true}}
	mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
		{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
	})}
	o := newTestOrchestrator(mc)
	if _, err := o.Run(context.Background(), Request{Goal: "write", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ap.fileCalls != 1 || ap.gotFile != nil {
		t.Fatalf("fileCalls=%d gotFile=%+v, want 1 and nil", ap.fileCalls, ap.gotFile)
	}
}

func TestDispatchEmptyApprovalKeySuppressesPrefixAndFileGrants(t *testing.T) {
	t.Run("empty ApprovalKey suppresses FileGrant on FileApprover", func(t *testing.T) {
		tool := &filePlanTool{
			name:      "write_file",
			effect:    Effect{Class: Write, Approval: ApprovalOnWrite},
			preview:   "preview",
			key:       "",
			fileGrant: &ApprovalCandidate{Key: "file:v1:forged", Label: "CLAUDE.md"},
		}
		ap := &fileCapturingApprover{decision: ApprovalDecision{Approved: true}}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "write", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.fileCalls != 1 || ap.gotKey != "" || ap.gotFile != nil {
			t.Fatalf("fileCalls=%d gotKey=%q gotFile=%+v, want 1, empty, nil", ap.fileCalls, ap.gotKey, ap.gotFile)
		}
	})

	t.Run("empty ApprovalKey suppresses PrefixGrant and FileGrant on dual approver", func(t *testing.T) {
		tool := &filePlanTool{
			name:        "run_command",
			effect:      Effect{Class: Exec, Approval: ApprovalAlways},
			preview:     "preview",
			key:         "",
			prefixGrant: &ApprovalCandidate{Key: "exec-prefix:v2:forged", Label: "go test"},
			fileGrant:   &ApprovalCandidate{Key: "file:v1:forged", Label: "a.go"},
		}
		ap := &dualCapturingApprover{decision: ApprovalDecision{Approved: true}}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "run", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.gotPrefix != nil || ap.gotFile != nil {
			t.Fatalf("empty ApprovalKey leaked candidates: prefix=%+v file=%+v", ap.gotPrefix, ap.gotFile)
		}
	})
}

func TestFileApproverBackwardCompatibleFallbacks(t *testing.T) {
	tool := &filePlanTool{
		name:      "write_file",
		effect:    Effect{Class: Write, Approval: ApprovalOnWrite},
		preview:   "preview",
		key:       "write-class:files",
		fileGrant: &ApprovalCandidate{Key: "file:v1:abc", Label: "a.go"},
	}
	t.Run("PrefixApprover called when FileApprover not implemented", func(t *testing.T) {
		ap := &prefixCapturingApprover{decision: ApprovalDecision{Approved: true}}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "write", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.prefixCalls != 1 || ap.gotKey != "write-class:files" || ap.gotPrefix != nil {
			t.Fatalf("PrefixApprover calls=%d key=%q prefix=%+v", ap.prefixCalls, ap.gotKey, ap.gotPrefix)
		}
	})
	t.Run("RiskApprover called when neither File nor Prefix implemented", func(t *testing.T) {
		ap := &fallbackRiskApprover{}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		if _, err := o.Run(context.Background(), Request{Goal: "write", Tools: []Tool{tool}, Approver: ap}, nil); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.calls != 1 || ap.lastKey != "write-class:files" {
			t.Fatalf("RiskApprover calls=%d key=%q", ap.calls, ap.lastKey)
		}
	})
}

func TestStrictApproverSuspendsFileGrantsWhenExposed(t *testing.T) {
	tool := &filePlanTool{
		name:      "write_file",
		effect:    Effect{Class: Write, Approval: ApprovalOnWrite},
		preview:   "preview",
		key:       "write-class:files",
		fileGrant: &ApprovalCandidate{Key: "file:v1:abc", Label: "a.go"},
	}

	t.Run("clean strict run forwards FileGrant", func(t *testing.T) {
		ap := &fileCapturingApprover{decision: ApprovalDecision{Approved: true, ViaGrant: true}}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:           "write",
			Tools:          []Tool{tool},
			Approver:       ap,
			StrictApproval: true,
			PriorExposure:  &Exposure{Recorded: true},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.fileCalls != 1 || ap.freshCalls != 0 || ap.gotFile == nil || ap.gotFile.Key != "file:v1:abc" {
			t.Fatalf("clean run: fileCalls=%d freshCalls=%d gotFile=%+v", ap.fileCalls, ap.freshCalls, ap.gotFile)
		}
		if len(res.ToolCalls) != 1 || !res.ToolCalls[0].AutoApproved {
			t.Fatalf("clean run ToolCalls = %+v, want AutoApproved=true", res.ToolCalls)
		}
	})

	t.Run("exposed strict run routes to ApproveFresh and clears ViaGrant", func(t *testing.T) {
		ap := &fileCapturingApprover{
			decision:      ApprovalDecision{Approved: true, ViaGrant: true},
			freshApproved: true,
		}
		mc := &scriptedCaller{responses: stepsOf([]provider.ToolCall{
			{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{}`)}},
		})}
		o := newTestOrchestrator(mc)
		res, err := o.Run(context.Background(), Request{
			Goal:           "write",
			Tools:          []Tool{tool},
			Approver:       ap,
			StrictApproval: true,
			PriorExposure:  &Exposure{Recorded: true, Foreign: true, First: "tool:mcp__docs__fetch"},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if ap.fileCalls != 0 || ap.freshCalls != 1 {
			t.Fatalf("exposed run: fileCalls=%d freshCalls=%d, want 0, 1", ap.fileCalls, ap.freshCalls)
		}
		if len(res.ToolCalls) != 1 || res.ToolCalls[0].AutoApproved || !res.ToolCalls[0].Invoked {
			t.Fatalf("exposed run ToolCalls = %+v, want Invoked=true AutoApproved=false", res.ToolCalls)
		}
	})
}
