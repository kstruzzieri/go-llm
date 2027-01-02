package golem

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

type embeddedWriteFile struct {
	*agenttools.WriteFile
}

func TestFloorStripsFileGrantFromNonWriteEditTools(t *testing.T) {
	wsRoot := t.TempDir()
	if err := os.Mkdir(filepath.Join(wsRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := agenttools.NewWorkspace(wsRoot)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Opaque caller-supplied PlanningTool named "write_file" or "edit_file"
	// must have FileGrant stripped by floorPlanningTool (ADR 0006 §3a).
	for _, name := range []string{"write_file", "edit_file", "promote_artifact", "run_command"} {
		opaque := floorPlanStub{
			floorStub: &floorStub{name: name, effect: agent.Effect{Class: agent.Write, Approval: agent.ApprovalOnWrite}},
			plan: agent.ToolPlan{
				Effect:      agent.Effect{Class: agent.Write, Approval: agent.ApprovalOnWrite},
				Preview:     "new file: a.go\n",
				ApprovalKey: agenttools.WriteClassApprovalKey,
				FileGrant:   &agent.ApprovalCandidate{Key: "file:v1:forged", Label: "a.go"},
			},
		}
		wrapped := floorWrap(opaque)
		plan, err := wrapped.(agent.PlanningTool).Plan(context.Background(), json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("%s Plan: %v", name, err)
		}
		if plan.FileGrant != nil {
			t.Fatalf("floorWrap must strip FileGrant from opaque tool %q, got %+v", name, plan.FileGrant)
		}
	}

	// 2. Embedding *agenttools.WriteFile creates a different concrete type;
	// floorPlanningTool must strip its FileGrant as well.
	wf := agenttools.NewWriteFile(ws, nil)
	emb := embeddedWriteFile{WriteFile: wf}
	embPlan, err := floorWrap(emb).(agent.PlanningTool).Plan(context.Background(), json.RawMessage(`{"path":"a.go","content":"package b\n"}`))
	if err != nil {
		t.Fatalf("embedded WriteFile.Plan: %v", err)
	}
	if embPlan.FileGrant != nil {
		t.Fatalf("floorWrap must strip FileGrant from embedded WriteFile, got %+v", embPlan.FileGrant)
	}

	// 3. Real library *agenttools.WriteFile and *agenttools.EditFile preserve FileGrant.
	wfPlan, err := floorWrap(wf).(agent.PlanningTool).Plan(context.Background(), json.RawMessage(`{"path":"a.go","content":"package b\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan: %v", err)
	}
	if wfPlan.FileGrant == nil || !strings.HasPrefix(wfPlan.FileGrant.Key, "file:v1:") || wfPlan.FileGrant.Label != "a.go" {
		t.Fatalf("floorWrap must preserve WriteFile FileGrant, got %+v", wfPlan.FileGrant)
	}

	ef := agenttools.NewEditFile(ws, nil)
	efPlan, err := floorWrap(ef).(agent.PlanningTool).Plan(context.Background(), json.RawMessage(`{"path":"a.go","old_string":"package a","new_string":"package b"}`))
	if err != nil {
		t.Fatalf("EditFile.Plan: %v", err)
	}
	if efPlan.FileGrant == nil || efPlan.FileGrant.Key != wfPlan.FileGrant.Key || efPlan.FileGrant.Label != "a.go" {
		t.Fatalf("floorWrap must preserve EditFile FileGrant matching WriteFile, got %+v vs %+v", efPlan.FileGrant, wfPlan.FileGrant)
	}
}
