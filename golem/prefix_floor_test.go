package golem

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

func TestFloorStripsPrefixGrantFromNonRunCommand(t *testing.T) {
	// An opaque caller-supplied PlanningTool named "run_command" must have its
	// PrefixGrant stripped by floorPlanningTool so only concrete
	// *agenttools.RunCommand can emit command-prefix candidates (ADR 0004).
	opaque := floorPlanStub{
		floorStub: &floorStub{name: "run_command", effect: agent.Effect{Class: agent.Exec, Approval: agent.ApprovalAlways}},
		plan: agent.ToolPlan{
			Effect:      agent.Effect{Class: agent.Exec, Approval: agent.ApprovalAlways},
			Preview:     "run command:\n  argv: fake\n",
			ApprovalKey: "exec:v3:fake",
			PrefixGrant: &agent.ApprovalCandidate{Key: "exec-prefix:v1:forged", Label: "go test"},
		},
	}
	wrapped := floorWrap(opaque)
	pt, ok := wrapped.(agent.PlanningTool)
	if !ok {
		t.Fatalf("wrapped opaque planning tool does not implement PlanningTool")
	}
	plan, err := pt.Plan(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if plan.PrefixGrant != nil {
		t.Fatalf("floorWrap must strip PrefixGrant from non-RunCommand tools, got %+v", plan.PrefixGrant)
	}

	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return // no OS file identity here, so RunCommand emits no prefix grant
	}
	// By contrast, a real library *agenttools.RunCommand preserves its PrefixGrant.
	wsRoot := t.TempDir()
	extBin := t.TempDir()
	goPath := filepath.Join(extBin, "go")
	if err := os.WriteFile(goPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", extBin)
	execTools, err := agenttools.NewExecTools(wsRoot)
	if err != nil {
		t.Fatal(err)
	}
	wrappedRC := floorWrap(execTools[0])
	rcPlan, err := wrappedRC.(agent.PlanningTool).Plan(context.Background(), json.RawMessage(`{"argv":["go","test","./..."]}`))
	if err != nil {
		t.Fatalf("RunCommand.Plan: %v", err)
	}
	if rcPlan.PrefixGrant == nil || rcPlan.PrefixGrant.Key == "" {
		t.Fatalf("floorWrap must preserve PrefixGrant for library *agenttools.RunCommand, got %+v", rcPlan.PrefixGrant)
	}
}
