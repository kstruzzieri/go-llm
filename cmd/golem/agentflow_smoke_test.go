//go:build agentflow_integration

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestAgentflowSmoke drives the full spine over the fixture with the real CLI to
// a verify-proof pass. Honors AGENTFLOW_SRC when set, otherwise uses an installed
// binary or skips. Asserts driver.run returns a non-empty proof path and no error, the
// fixture gate passes, and the proof pack exists on disk.
func TestAgentflowSmoke(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir) // record-file-change shells out to `git status`; the root must be a repo

	runner := agentflowRunnerOrSkip(t, dir)
	client := agentflow.NewClient(runner, dir)

	planBytes, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}

	runStep := func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte("expected\n"), 0o600); err != nil {
			return err
		}
		return client.RecordFileChange(ctx, step.ID, attempt, "src/answer.txt")
	}

	d := &driver{
		af:        client,
		plan:      &plan,
		planPath:  filepath.Join(dir, "plan.json"),
		taskBrief: agentflow.TaskBriefFromPlan(plan, "feature"),
		runStep:   runStep,
		out:       io.Discard,
	}
	proof, err := d.run(context.Background())
	if err != nil {
		t.Fatalf("driver.run: %v", err)
	}
	t.Logf("proof pack: %s", proof)
	if proof == "" {
		t.Fatal("driver.run returned an empty proof path")
	}
	if _, err := os.Stat(proof); err != nil {
		t.Fatalf("proof pack %s not found on disk: %v", proof, err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "src", "answer.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "expected\n" {
		t.Fatalf("src/answer.txt = %q, want %q", got, "expected\n")
	}
}

func TestAgentflowResumeStatusAndProof_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	runner := agentflowRunnerOrSkip(t, dir)
	client := agentflow.NewOwnedClient(runner, dir, "golem")
	ctx := context.Background()
	planBytes, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	plan.Objective = "resume café <>& 😀"
	planBytes, err = json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var extendedPlan map[string]any
	if err := json.Unmarshal(planBytes, &extendedPlan); err != nil {
		t.Fatal(err)
	}
	extendedPlan["future_numeric"] = json.RawMessage(`1e400`)
	planBytes, err = json.Marshal(extendedPlan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), planBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	recommendation, err := client.RecommendWorkflow(ctx, agentflow.TaskBriefFromPlan(plan, "feature"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.LockPlan(ctx, filepath.Join(dir, "plan.json")); err != nil {
		t.Fatal(err)
	}
	if err := client.MaterializeWorkflowContract(ctx, recommendation); err != nil {
		t.Fatal(err)
	}
	if err := client.InitExecution(ctx); err != nil {
		t.Fatal(err)
	}
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte("expected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.RecordFileChange(ctx, "P1", attempt, "src/answer.txt"); err != nil {
		t.Fatal(err)
	}

	state, err := client.NextAction(ctx)
	if err != nil || state.State != "validation_missing" {
		t.Fatalf("state=%q err=%v", state.State, err)
	}
	wantPlanDigest, err := canonicalPlanJSONSHA256(planBytes)
	if err != nil {
		t.Fatal(err)
	}
	if state.Resumability == nil || state.Resumability.Contract == nil || state.Resumability.Contract.PlanSHA256 != wantPlanDigest {
		t.Fatalf("plan binding = %+v, want %s", state.Resumability, wantPlanDigest)
	}
	executionBytes, err := os.ReadFile(filepath.Join(dir, ".agent", "execution.contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(executionBytes)); state.Resumability.Contract.ExecutionContractSHA256 != want {
		t.Fatalf("execution binding = %s, want %s", state.Resumability.Contract.ExecutionContractSHA256, want)
	}

	before := snapshotSmokeAgentTree(t, dir)
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("status error = %v", statusErr)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("read-only status mutated .agent")
	}
	if !strings.Contains(status.String(), "state: validation_missing") || !strings.Contains(status.String(), "advisory (display only):") {
		t.Fatalf("status output = %s", status.String())
	}

	d := &driver{
		af: client, plan: &plan,
		runStep: func(context.Context, agentflow.Step, string, string) error {
			return errors.New("resume reran an already-started model step")
		},
	}
	final, err := d.resume(ctx, dir, planBytes, nil)
	if err != nil || final.State != "complete" {
		t.Fatalf("resume state=%q err=%v", final.State, err)
	}
	summary, err := client.ProofSummary(ctx)
	if err != nil || summary.Total == 0 || summary.Failed != 0 {
		t.Fatalf("proof summary = %+v, err=%v", summary, err)
	}
	out, errOut, exitCode, runErr := runner.Run(ctx, []string{"verify-proof", "--root", dir}, nil)
	if runErr != nil || exitCode != 0 {
		t.Fatalf("verify-proof: exit=%d err=%v stdout=%s stderr=%s", exitCode, runErr, out, errOut)
	}

	if n := commandReceiptCount(t, dir); n != 1 {
		t.Fatalf("command receipts = %d, want exactly one", n)
	}
	stepRuns, err := os.ReadFile(filepath.Join(dir, ".agent", "step-runs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	claims := 0
	for _, line := range strings.Split(strings.TrimSpace(string(stepRuns)), "\n") {
		var event struct {
			Event string `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "claimed" {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("claim events = %d, want exactly one", claims)
	}
	// R5 must accept the ledger rows a real AgentFlow 1.0 run leaves behind.
	if err := checkAgentflowStateMajor(dir); err != nil {
		t.Fatalf("guard refused a real AgentFlow 1.0 tree: %v", err)
	}
}

// #651, #731: a fresh -plan over a workspace whose only step holds an open
// attempt must not report success. Plain next-step skipped the open step and a
// non-strict finish-run would pass (agentflow#58), so before #651 this printed
// a proof pack recording steps_completed 0 of 1. next-step --explain now
// reports the open attempt and the serial loop refuses there; R4
// (TestAgentflowResumeGuardsAmendmentOpenedAfterExplain_RealCLI) keeps real-CLI
// coverage of the post-loop guard.
func TestAgentflowFreshPlanRefusesOpenStepWork_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)
	client := agentflow.NewClient(runner, dir)
	ctx := context.Background()
	planPath := filepath.Join(dir, "plan.json")
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}

	// Run 1 opens the attempt by hand and runs no gate: a fresh run's failed
	// gate now blocks its attempt (#642), so an open attempt stands for a
	// block failure or crash.
	recommendation, err := client.RecommendWorkflow(ctx, agentflow.TaskBriefFromPlan(plan, "feature"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.LockPlan(ctx, planPath); err != nil {
		t.Fatal(err)
	}
	if err := client.MaterializeWorkflowContract(ctx, recommendation); err != nil {
		t.Fatal(err)
	}
	if err := client.InitExecution(ctx); err != nil {
		t.Fatal(err)
	}
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte("wrong\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.RecordFileChange(ctx, "P1", attempt, "src/answer.txt"); err != nil {
		t.Fatal(err)
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "validation_missing" {
		t.Fatalf("after run 1: state=%q err=%v, want an open attempt in validation_missing", state.State, err)
	}

	// Run 2: a fresh driver over the same tree. The production entry now
	// refuses this tree before any AgentFlow call (#643), so the driver is
	// called directly to keep proving the refusal against real AgentFlow.
	steps := 0
	second := &driver{
		af: client, plan: &plan, planPath: planPath,
		taskBrief: agentflow.TaskBriefFromPlan(plan, "feature"), out: io.Discard,
		runStep: func(context.Context, agentflow.Step, string, string) error {
			steps++
			return nil
		},
	}
	proof, err := second.run(ctx)
	if err == nil || proof != "" {
		t.Fatalf("run 2 proof=%q err=%v, want a refusal", proof, err)
	}
	if steps != 0 {
		t.Fatalf("run 2 ran %d steps", steps)
	}
	// The refusal must not claim resume can recover: this unowned query cannot
	// tell. Status reports that verdict.
	if want := `agentflow reports no eligible step while step work remains: reason_code "open_attempts" (step P1 has open attempt A1 (owner golem)); no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it`; err.Error() != want {
		t.Fatalf("run 2 refusal %q\nwant %s", err, want)
	}
	if !strings.HasSuffix(err.Error(), "; run -agentflow-status to see whether -agentflow-resume can recover it") {
		t.Fatalf("run 2 refusal %q, want it to defer the resume verdict to -agentflow-status", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agent", "proof-pack.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("proof-pack.json stat err = %v, want it never built", err)
	}
}

// #643 T6: a real run to a verified proof, then a second fresh -plan over the
// same tree, is refused before any AgentFlow call and leaves .agent/
// byte-identical. Run 1 starts from AgentFlow's real pristine init scaffold,
// which the guard must accept.
func TestAgentflowFreshPlanRefusesExecutionHistory_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)
	ctx := context.Background()
	if out, errOut, exit, err := runner.Run(ctx, []string{"init", "--root", dir}, nil); err != nil || exit != 0 {
		t.Fatalf("agentflow init: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	planPath := filepath.Join(dir, "plan.json")
	taskFlags := flags{planPath: planPath, approveEdits: true, approveGates: true, agentflowSrc: os.Getenv("AGENTFLOW_SRC")}

	write := provider.ChatResponse{ToolCalls: []provider.ToolCall{{
		ID: "write-1", Type: "function",
		Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(`{"path":"src/answer.txt","content":"expected\n"}`)},
	}}}
	first := &replSession{orch: agent.New(&scriptCaller{responses: []agent.ModelResult{
		{Response: write},
		{Response: provider.ChatResponse{Content: "done"}},
	}}, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
	var stdout, stderr bytes.Buffer
	if err := runAgentflowTask(ctx, &stdout, &stderr, nil, first, taskFlags, dir); err != nil {
		t.Fatalf("run 1: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "proof pack:") {
		t.Fatalf("run 1 did not finish:\n%s", stdout.String())
	}
	if state, err := agentflow.NewClient(runner, dir).NextAction(ctx); err != nil || state.State != "complete" {
		t.Fatalf("after run 1: state=%q err=%v, want complete", state.State, err)
	}

	before := snapshotSmokeAgentTree(t, dir)
	caller := &recordingCaller{next: &scriptCaller{}}
	second := &replSession{orch: agent.New(caller, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
	stdout.Reset()
	stderr.Reset()
	err := runAgentflowTask(ctx, &stdout, &stderr, nil, second, taskFlags, dir)
	want := "refusing a fresh -plan run: .agent/ holds AgentFlow execution history (.agent/execution.contract.json); run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over"
	if err == nil || err.Error() != want {
		t.Fatalf("run 2 err = %v\nwant %s", err, want)
	}
	if len(caller.reqs) != 0 || strings.Contains(stdout.String(), "proof pack:") {
		t.Fatalf("run 2 reached the model (%d requests) or reported success:\n%s", len(caller.reqs), stdout.String())
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("run 2 changed .agent/")
	}

	// Run 3: the documented post-run review round, -plan with the same plan
	// and a review manifest, still proceeds over the history (the #643 review
	// exemption). The manifest has no findings, so no amendment and no model
	// call; the run re-runs finish-run to a proof.
	reviewFlags := taskFlags
	reviewFlags.reviewManifest = writeNoFindingsReviewManifest(t, dir)
	reviewCaller := &recordingCaller{next: &scriptCaller{}}
	third := &replSession{orch: agent.New(reviewCaller, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
	stdout.Reset()
	stderr.Reset()
	if err := runAgentflowTask(ctx, &stdout, &stderr, nil, third, reviewFlags, dir); err != nil {
		t.Fatalf("run 3 (review round over the same plan): %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "review RR-20261010T120000Z-643a643b") || !strings.Contains(stdout.String(), "proof pack:") || len(reviewCaller.reqs) != 0 {
		t.Fatalf("run 3 did not record the review and finish (model requests %d):\n%s", len(reviewCaller.reqs), stdout.String())
	}
	if state, err := agentflow.NewClient(runner, dir).NextAction(ctx); err != nil || state.State != "complete" {
		t.Fatalf("after run 3: state=%q err=%v, want complete", state.State, err)
	}
}

// writeNoFindingsReviewManifest writes a valid review manifest with no
// findings under dir/.agent/review-contract and returns its path.
func writeNoFindingsReviewManifest(t *testing.T, dir string) string {
	t.Helper()
	stateDir := filepath.Join(".agent", "review-contract")
	if err := os.MkdirAll(filepath.Join(dir, stateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateDir, "findings-final.json"), []byte(`{"findings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{
		"schema_version": "1.0.0", "review_run_id": "RR-20261010T120000Z-643a643b",
		"state_dir": stateDir, "gate_status": "pass", "active_blocking": []string{},
		"depth_profile": "none", "amendment_ready": true,
		"findings":  map[string]any{"counts_by_severity": map[string]int{}, "counts_by_status": map[string]int{}, "index": []any{}},
		"artifacts": []map[string]string{{"path": "findings-final.json"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, stateDir, "review-manifest.json")
	if err := os.WriteFile(path, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// #612 R-new: AgentFlow 1.0 rejects a 0.x plan before it looks at execution
// state, and Golem status reports that as state_invalid without touching
// .agent/. Only the early old-plan rejection is covered here; the
// retained-state guard's artifact coverage is U5's job.
func TestAgentflowStatusReportsZeroXState_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	runner := agentflowRunnerOrSkip(t, dir)
	client := agentflow.NewOwnedClient(runner, dir, "golem")
	ctx := context.Background()
	planBytes, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	gitInit(t, dir)
	recommendation, err := client.RecommendWorkflow(ctx, agentflow.TaskBriefFromPlan(plan, "feature"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.LockPlan(ctx, filepath.Join(dir, "plan.json")); err != nil {
		t.Fatal(err)
	}
	if err := client.MaterializeWorkflowContract(ctx, recommendation); err != nil {
		t.Fatal(err)
	}
	if err := client.InitExecution(ctx); err != nil {
		t.Fatal(err)
	}
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte("expected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.RecordFileChange(ctx, "P1", attempt, "src/answer.txt"); err != nil {
		t.Fatal(err)
	}
	for name, version := range map[string]string{"plan.lock.json": "0.4.0", "execution.contract.json": "0.3.0"} {
		path := filepath.Join(dir, ".agent", name)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		doc["schema_version"] = json.RawMessage(strconv.Quote(version))
		if b, err = json.Marshal(doc); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	before := snapshotSmokeAgentTree(t, dir)
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("status error = %v\n%s", statusErr, status.String())
	}
	// AgentFlow's reason stays in -json; the report is golem's words (#917).
	if out := status.String(); !strings.Contains(out, "state: state_invalid\nblocking: true\n") ||
		!strings.Contains(out, "\nresume: blocked by invalid Agentflow state\n") || strings.Contains(out, "incompatible with supported") {
		t.Fatalf("status output = %s", out)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("status mutated a 0.x .agent/ tree")
	}
}

// openEnforcedAttempt claims P1 as golem in a fresh fixture whose contract
// enforces a 1-minute lease with no grace, then writes and records answer, so
// the attempt is an owned validation_missing one under a live finite lease.
func openEnforcedAttempt(t *testing.T, answer string) (string, agentflow.Runner, *agentflow.Client, agentflow.Plan, []byte) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	runner, client, plan, planBytes := startFixtureExecution(t, dir)
	ctx := context.Background()

	contractPath := filepath.Join(dir, ".agent", "execution.contract.json")
	contractBytes, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var contract map[string]any
	if err := json.Unmarshal(contractBytes, &contract); err != nil {
		t.Fatal(err)
	}
	concurrency := contract["concurrency"].(map[string]any)
	concurrency["lease_policy"] = "enforce"
	concurrency["lease_ttl_minutes"] = 1
	concurrency["lease_grace_seconds"] = 0
	contractBytes, err = json.MarshalIndent(contract, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(contractPath, append(contractBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	writeAndRecordAnswer(t, client, dir, attempt, answer)
	return dir, runner, client, plan, planBytes
}

func TestAgentflowResumeRefusesFiniteEnforcedRecovery_RealCLI(t *testing.T) {
	dir, runner, client, plan, planBytes := openEnforcedAttempt(t, "expected\n")
	ctx := context.Background()
	state, err := client.NextAction(ctx)
	if err != nil || state.State != "validation_missing" || state.Resumability == nil || state.Resumability.Lease == nil {
		t.Fatalf("state=%q projection=%+v err=%v", state.State, state.Resumability, err)
	}
	if state.Resumability.Lease.Policy == nil || *state.Resumability.Lease.Policy != "enforce" || state.Resumability.Lease.State != "live" {
		t.Fatalf("lease = %+v, want finite enforced live lease", state.Resumability.Lease)
	}

	beforeRuns, err := os.ReadFile(filepath.Join(dir, ".agent", "step-runs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipts, err := os.ReadFile(filepath.Join(dir, ".agent", "command-receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var statusExit *agentflowStatusExit
	if !errors.As(statusErr, &statusExit) || statusExit.ExitCode() != 3 || !strings.Contains(status.String(), "resume: blocked") {
		t.Fatalf("short enforced lease status = %v\n%s", statusErr, status.String())
	}
	d := &driver{af: client, plan: &plan}
	if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || !strings.Contains(err.Error(), "finite enforced lease") {
		t.Fatalf("resume error = %v, want finite enforced lease refusal", err)
	}
	afterRuns, err := os.ReadFile(filepath.Join(dir, ".agent", "step-runs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	afterReceipts, err := os.ReadFile(filepath.Join(dir, ".agent", "command-receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterRuns, beforeRuns) || !bytes.Equal(afterReceipts, beforeReceipts) || bytes.Contains(afterRuns, []byte(`"event": "lease_renewed"`)) {
		t.Fatalf("resume mutated enforced short-lease state\nstep runs before=%s\nafter=%s\nreceipts before=%s\nafter=%s", beforeRuns, afterRuns, beforeReceipts, afterReceipts)
	}
}

func snapshotSmokeAgentTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := map[string]string{}
	err := filepath.WalkDir(filepath.Join(root, ".agent"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		snapshot[rel] = fmt.Sprintf("%04o:%x", info.Mode().Perm(), sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type parallelSmokeCall struct {
	root          string
	args          []string
	projectedStep string
	promoted      map[string]string
	seq           int
}

type parallelSmokeRecorder struct {
	mu    sync.Mutex
	calls []parallelSmokeCall
}

func (r *parallelSmokeRecorder) add(call parallelSmokeCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	call.seq = len(r.calls)
	r.calls = append(r.calls, call)
}

func (r *parallelSmokeRecorder) snapshot() []parallelSmokeCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]parallelSmokeCall(nil), r.calls...)
}

type parallelSmokeRunner struct {
	root     string
	delegate agentflow.Runner
	recorder *parallelSmokeRecorder
}

func (r *parallelSmokeRunner) Run(ctx context.Context, args []string, stdin []byte) ([]byte, []byte, int, error) {
	call := parallelSmokeCall{root: r.root, args: append([]string(nil), args...)}
	if len(args) > 0 && args[0] == "aggregate-ledgers" && slices.Contains(args, "--input") {
		call.promoted = map[string]string{}
		for _, name := range []string{"parallel-one.txt", "parallel-two.txt"} {
			b, err := os.ReadFile(filepath.Join(r.root, "src", name))
			if err != nil {
				call.promoted[name] = err.Error()
				continue
			}
			call.promoted[name] = string(b)
		}
	}
	out, errb, exit, err := r.delegate.Run(ctx, args, stdin)
	if len(args) > 0 && args[0] == "next-action" && err == nil && exit == 0 {
		var state struct {
			Resumability struct {
				Step *struct {
					ID string `json:"id"`
				} `json:"step"`
			} `json:"resumability"`
		}
		if json.Unmarshal(out, &state) == nil && state.Resumability.Step != nil {
			call.projectedStep = state.Resumability.Step.ID
		}
	}
	r.recorder.add(call)
	return out, errb, exit, err
}

type parallelSmokeBarrier struct {
	mu       sync.Mutex
	arrivals int
	ready    chan struct{}
}

func (b *parallelSmokeBarrier) wait(ctx context.Context) error {
	b.mu.Lock()
	b.arrivals++
	if b.arrivals == 2 {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-b.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *parallelSmokeBarrier) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.arrivals
}

type parallelSmokeCaller struct{ barrier *parallelSmokeBarrier }

func (c parallelSmokeCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	for _, message := range req.Messages {
		if message.Role == "tool" {
			response := provider.ChatResponse{Content: "done"}
			if onToken != nil {
				if err := onToken(response); err != nil {
					return agent.ModelResult{}, err
				}
			}
			return agent.ModelResult{Response: response}, nil
		}
	}
	goal := ""
	for _, message := range req.Messages {
		if message.Role == "user" {
			goal = message.Content
		}
	}
	targets := []struct {
		path    string
		content string
		worker  bool
	}{
		{"src/parallel-one.txt", "worker-one\n", true},
		{"src/parallel-two.txt", "worker-two\n", true},
		{"src/parallel-three.txt", "canonical-three\n", false},
	}
	for _, target := range targets {
		if !strings.Contains(goal, target.path) {
			continue
		}
		if target.worker {
			if err := c.barrier.wait(ctx); err != nil {
				return agent.ModelResult{}, err
			}
		}
		arguments, err := json.Marshal(map[string]string{"path": target.path, "content": target.content})
		if err != nil {
			return agent.ModelResult{}, err
		}
		response := provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID: "write", Type: "function",
			Function: provider.ToolCallFunction{Name: "write_file", Arguments: arguments},
		}}}
		return agent.ModelResult{Response: response}, nil
	}
	return agent.ModelResult{}, fmt.Errorf("parallel smoke caller received unknown goal %q", goal)
}

func TestAgentflowParallelSmoke(t *testing.T) {
	dir, plan, base := writeParallelSmokeFixture(t)

	// Skip before goroutines start when neither a source checkout nor installed
	// CLI is available, then create one real runner per production root.
	_ = agentflowRunnerOrSkip(t, dir)
	src := os.Getenv("AGENTFLOW_SRC")
	recorder := &parallelSmokeRecorder{}
	runnerForRoot := func(root string) agentflow.Runner {
		var runner agentflow.Runner
		if src != "" {
			runner = agentflow.NewSrcExecRunner(root, src)
		} else {
			runner = agentflow.NewExecRunner(root)
		}
		return &parallelSmokeRunner{root: root, delegate: runner, recorder: recorder}
	}
	client := agentflow.NewClient(runnerForRoot(dir), dir)
	barrier := &parallelSmokeBarrier{ready: make(chan struct{})}
	newOrchestrator := func() *agent.Orchestrator {
		return agent.New(parallelSmokeCaller{barrier: barrier}, agent.ContextManager{})
	}
	sess := &replSession{orch: newOrchestrator(), newOrchestrator: newOrchestrator, maxSteps: 4, clock: time.Now}
	runCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runStep, err := newTaskStepRunner(dir, &plan, client, sess.orch, sess, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := newParallelCoordinator(dir, &plan, 2, newAssignedParallelWorker(&plan, sess, true, io.Discard, runnerForRoot))
	coordinator.aggregate = newParallelAggregate(runnerForRoot)
	d := &driver{
		af: client, plan: &plan, planPath: filepath.Join(dir, "plan.json"), taskBrief: agentflow.TaskBriefFromPlan(plan, "feature"),
		runStep: runStep, parallelCohort: func(ctx context.Context) error {
			ran, err := coordinator.runCohort(ctx)
			if err == nil && !ran {
				return fmt.Errorf("parallel cohort fell back to serial")
			}
			return err
		}, out: io.Discard,
	}
	var stderr bytes.Buffer
	proof, err := runTaskDriver(runCtx, d, coordinator, &stderr)
	if err != nil {
		t.Fatalf("parallel driver: %v\n%s", err, stderr.String())
	}

	assertParallelSmokeProof(t, dir, proof, base)
	// Aggregated worker rows are real AgentFlow 1.0 ledger rows too (R5).
	if err := checkAgentflowStateMajor(dir); err != nil {
		t.Fatalf("guard refused a real AgentFlow 1.0 tree: %v", err)
	}

	calls := recorder.snapshot()
	claims := map[string]parallelSmokeCall{}
	projections := map[string]string{}
	var aggregates []parallelSmokeCall
	var finishes []parallelSmokeCall
	for _, call := range calls {
		if len(call.args) == 0 {
			continue
		}
		switch call.args[0] {
		case "claim-step":
			if len(call.args) < 2 {
				t.Fatalf("claim-step argv = %v, want step id", call.args)
			}
			claims[call.args[1]] = call
		case "next-action":
			projections[call.root] = call.projectedStep
		case "aggregate-ledgers":
			if slices.Contains(call.args, "--input") {
				aggregates = append(aggregates, call)
			}
		case "finish-run":
			if slices.Contains(call.args, "--root") {
				finishes = append(finishes, call)
			}
		}
	}
	if claims["P1"].root == "" || claims["P1"].root == claims["P2"].root || claims["P1"].root == dir || claims["P2"].root == dir {
		t.Fatalf("worker claim roots = P1:%q P2:%q canonical:%q", claims["P1"].root, claims["P2"].root, dir)
	}
	if got := barrier.count(); got != 2 {
		t.Fatalf("parallel worker barrier arrivals = %d, want 2", got)
	}
	if len(aggregates) != 2 || !slices.Contains(aggregates[0].args, "--dry-run") || slices.Contains(aggregates[1].args, "--dry-run") {
		t.Fatalf("aggregate calls = %v", aggregates)
	}
	if claims["P3"].root != dir || claims["P3"].seq < aggregates[1].seq {
		t.Fatalf("dependent claim = root:%q seq:%d; aggregates:%v", claims["P3"].root, claims["P3"].seq, aggregates)
	}
	if projections[claims["P2"].root] != "P1" {
		t.Fatalf("P2 worker advisory projection = %q, want P1 while assigned P2", projections[claims["P2"].root])
	}
	for _, aggregate := range aggregates {
		if aggregate.promoted["parallel-one.txt"] != parallelSmokeWant["parallel-one.txt"] || aggregate.promoted["parallel-two.txt"] != parallelSmokeWant["parallel-two.txt"] {
			t.Fatalf("source was not promoted before aggregation: %v", aggregate.promoted)
		}
	}
	if len(finishes) != 1 || finishes[0].root != dir {
		t.Fatalf("finish-run calls = %v", finishes)
	}
	for _, root := range []string{claims["P1"].root, claims["P2"].root} {
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("successful worker root %q was not cleaned: %v", root, err)
		}
	}
	if roots := coordinator.preservedRoots(); len(roots) != 0 {
		t.Fatalf("successful coordinator preserved roots: %v", roots)
	}
}

// parallelSmokeWant is the content each parallel fixture step writes under src/.
var parallelSmokeWant = map[string]string{
	"parallel-one.txt": "worker-one\n", "parallel-two.txt": "worker-two\n", "parallel-three.txt": "canonical-three\n",
}

// writeParallelSmokeFixture builds a committed repo whose plan has two
// independent steps (P1, P2) and a dependent P3, and returns the root, the plan,
// and the baseline commit.
func writeParallelSmokeFixture(t *testing.T) (string, agentflow.Plan, string) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	plan := agentflow.Plan{
		SchemaVersion: "1.0.0", Objective: "prove bounded parallel task execution", Scope: []string{"src"},
		NonGoals: []string{}, Invariants: []string{"only declared files change"}, RiskLevel: "low",
		DriftBudget:  agentflow.DriftBudget{UnrelatedEdits: 0, NewDependencies: 0, FormattingDrift: "minimal", ArchitectureDrift: "requires_approval"},
		AllowedFiles: []string{"src/*", ".agent/"}, BlockedFiles: []string{},
		ValidationGates: []string{"p1", "p2", "p3"}, RollbackPlan: "git checkout -- .", EvidenceIDs: []string{},
		Steps: []agentflow.Step{
			{ID: "P1", Action: "write worker one", Files: []string{"src/parallel-one.txt"}, Preconditions: []string{}, ExpectedDiff: []string{"worker-one"}, Validation: []string{"p1"}, EvidenceIDs: []string{}, Gates: []agentflow.Gate{{Kind: "command", Run: []string{"grep", "-qx", "worker-one", "src/parallel-one.txt"}}}},
			{ID: "P2", Action: "write worker two", Files: []string{"src/parallel-two.txt"}, Preconditions: []string{}, ExpectedDiff: []string{"worker-two"}, Validation: []string{"p2"}, EvidenceIDs: []string{}, Gates: []agentflow.Gate{{Kind: "command", Run: []string{"grep", "-qx", "worker-two", "src/parallel-two.txt"}}}},
			{ID: "P3", Action: "write canonical three", Files: []string{"src/parallel-three.txt"}, Preconditions: []string{}, ExpectedDiff: []string{"canonical-three"}, Validation: []string{"p3"}, EvidenceIDs: []string{}, DependsOn: []string{"P1", "P2"}, Gates: []agentflow.Gate{{Kind: "command", Run: []string{"grep", "-qx", "canonical-three", "src/parallel-three.txt"}}}},
		},
	}
	planBytes, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plan.json"), append(planBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".agent/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"parallel-one.txt", "parallel-two.txt", "parallel-three.txt"} {
		if err := os.WriteFile(filepath.Join(dir, "src", name), []byte("pending\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitInit(t, dir)
	base := strings.TrimSpace(runTestGit(t, dir, "rev-parse", "HEAD"))
	return dir, plan, base
}

// assertParallelSmokeProof checks that every fixture step's bytes landed in dir
// and that the verified proof aggregated exactly the two worker ledgers across
// worktrees, both pinned to base.
func assertParallelSmokeProof(t *testing.T, dir, proof, base string) {
	t.Helper()
	for name, want := range parallelSmokeWant {
		got, err := os.ReadFile(filepath.Join(dir, "src", name))
		if err != nil || string(got) != want {
			t.Fatalf("src/%s = %q, %v; want %q", name, got, err, want)
		}
	}
	proofBytes, err := os.ReadFile(proof)
	if err != nil || len(bytes.TrimSpace(proofBytes)) == 0 {
		t.Fatalf("verified proof %q is empty or missing: %v", proof, err)
	}
	var proofState struct {
		Aggregation *struct {
			SchemaVersion string `json:"schema_version"`
			Mode          string `json:"mode"`
			SourceCount   int    `json:"source_count"`
			Sources       []struct {
				SourceID         string  `json:"source_id"`
				BaseCommit       *string `json:"base_commit"`
				HeadCommit       *string `json:"head_commit"`
				NamespacedPrefix string  `json:"namespaced_prefix"`
			} `json:"sources"`
		} `json:"aggregation"`
	}
	if err := json.Unmarshal(proofBytes, &proofState); err != nil {
		t.Fatal(err)
	}
	if proofState.Aggregation == nil || proofState.Aggregation.SchemaVersion != "0.1.0" || proofState.Aggregation.Mode != "cross_worktree" || proofState.Aggregation.SourceCount != 2 {
		t.Fatalf("aggregation provenance = %#v", proofState.Aggregation)
	}
	provenance := map[string]string{}
	for _, source := range proofState.Aggregation.Sources {
		if source.BaseCommit == nil || source.HeadCommit == nil || *source.BaseCommit != base || *source.HeadCommit != base {
			t.Fatalf("source %s commits = %v/%v, want %s", source.SourceID, source.BaseCommit, source.HeadCommit, base)
		}
		provenance[source.SourceID] = source.NamespacedPrefix
	}
	if provenance["w1"] != "WTw1-" || provenance["w2"] != "WTw2-" || len(provenance) != 2 {
		t.Fatalf("aggregation sources = %v", provenance)
	}
}

// agentflowRunnerOrSkip honors GO_LLM_REQUIRE_AGENTFLOW and the explicit
// AGENTFLOW_SRC checkout, otherwise uses an installed binary or skips. The
// chosen CLI must pass the AgentFlow 1.x version gate: a non-1.x install skips
// (or fails under GO_LLM_REQUIRE_AGENTFLOW) instead of failing on a raw schema
// rejection (#612). Mirrors agentflow.agentflowRunnerForTest, which is
// unexported in another package. CI's agentflow-compat job selects real-CLI
// tests by name, so a new test using this must be named Test*_RealCLI or
// Test*_RealCLI_<scenario>.
func agentflowRunnerOrSkip(t *testing.T, dir string) agentflow.Runner {
	t.Helper()
	mode, src := os.Getenv("GO_LLM_REQUIRE_AGENTFLOW"), os.Getenv("AGENTFLOW_SRC")
	_, lookErr := exec.LookPath("agentflow")
	installed := lookErr == nil
	switch mode {
	case "":
	case "installed":
		if src != "" {
			t.Fatal("GO_LLM_REQUIRE_AGENTFLOW=installed but AGENTFLOW_SRC is set")
		}
		if !installed {
			t.Fatal("GO_LLM_REQUIRE_AGENTFLOW=installed but agentflow is not on PATH")
		}
	case "source":
		if src == "" {
			t.Fatal("GO_LLM_REQUIRE_AGENTFLOW=source but AGENTFLOW_SRC is empty")
		}
	default:
		t.Fatalf("GO_LLM_REQUIRE_AGENTFLOW=%q, want installed or source", mode)
	}
	var runner agentflow.Runner
	switch {
	case src != "":
		runner = agentflow.NewSrcExecRunner(dir, src)
	case installed:
		runner = agentflow.NewExecRunner(dir)
	default:
		t.Skip("agentflow CLI not available (set AGENTFLOW_SRC=<checkout> to run)")
	}
	if err := agentflow.NewClient(runner, dir).CheckVersion(context.Background()); err != nil {
		if mode != "" {
			t.Fatalf("agentflow is not usable for the real-CLI tests: %v", err)
		}
		t.Skipf("agentflow is not AgentFlow 1.x (%v); install AgentFlow 1.x or set AGENTFLOW_SRC=<1.x checkout>", err)
	}
	return runner
}

// gitInit initializes a git repository at dir and commits the fixture as it
// stands. AgentFlow's record-file-change shells out to `git status`
// unconditionally, so the copy needs to be a repo; finish-run's drift audit
// additionally diffs against that baseline commit, so plan.json and the
// fixture's starting files must already be committed or drift audit flags
// them as out-of-scope changes (everything AgentFlow itself writes under
// .agent/ is separately exempted via the plan's own allowed_files entry).
func gitInit(t *testing.T, dir string) {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=agentflow-smoke", "GIT_AUTHOR_EMAIL=agentflow-smoke@example.com",
			"GIT_COMMITTER_NAME=agentflow-smoke", "GIT_COMMITTER_EMAIL=agentflow-smoke@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	run("add", "-A")
	run("commit", "-m", "fixture baseline")
}

// copyTree recursively copies the directory tree rooted at src into dst,
// preserving the subdirectory structure.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// stepRunEvent is the subset of an AgentFlow step-runs.jsonl event the #611
// tests read.
type stepRunEvent struct {
	Event     string `json:"event"`
	AttemptID string `json:"attempt_id"`
	Reason    string `json:"reason"`
}

func readStepRunEvents(t *testing.T, dir string) []stepRunEvent {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".agent", "step-runs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var events []stepRunEvent
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var event stepRunEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func lastStepRunEvent(events []stepRunEvent, attempt string) stepRunEvent {
	var last stepRunEvent
	for _, event := range events {
		if event.AttemptID == attempt {
			last = event
		}
	}
	return last
}

// commandReceiptCount counts the command-receipt ledger's rows. init-execution
// always creates the ledger, so a missing file fails the test instead of
// reading as zero receipts.
func commandReceiptCount(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".agent", "command-receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return 0
	}
	return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
}

// runStoppedSmokeStep drives the smoke fixture's first task run with a model
// that writes the step's file and then hits the step cap (#611). Without the
// fix this run would pass its grep gate and complete the step.
func runStoppedSmokeStep(t *testing.T) (string, agentflow.Runner, agentflow.Plan, []byte) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)
	planBytes, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	client := agentflow.NewClient(runner, dir)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orch := agent.New(&scriptCaller{responses: []agent.ModelResult{
		toolStep("w1", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
	}}, agent.ContextManager{})
	runStep, err := newTaskStepRunner(dir, &plan, client, orch, &replSession{maxSteps: 1}, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{
		af: client, plan: &plan, planPath: filepath.Join(dir, "plan.json"),
		taskBrief: agentflow.TaskBriefFromPlan(plan, "feature"), runStep: runStep, out: io.Discard,
	}
	_, err = d.run(runCtx)
	if want := "step P1 attempt A1: agent run stopped: step_cap_reached; attempt recorded as blocked"; err == nil || err.Error() != want {
		t.Fatalf("first run error = %v, want %q", err, want)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: agent run stopped: step_cap_reached" {
		t.Fatalf("A1 last event = %+v, want blocked with the Golem reason", got)
	}
	if n := commandReceiptCount(t, dir); n != 0 {
		t.Fatalf("command receipts = %d, want 0: a gate ran before the block", n)
	}
	return dir, runner, plan, planBytes
}

func TestAgentflowStoppedStepIsBlockedAndResumes_RealCLI(t *testing.T) {
	dir, runner, plan, planBytes := runStoppedSmokeStep(t)
	ctx := context.Background()

	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 || !strings.Contains(status.String(), "state: step_unclaimed") {
		t.Fatalf("status = %v\n%s", statusErr, status.String())
	}

	client := agentflow.NewOwnedClient(runner, dir, "golem")
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	orch := agent.New(&scriptCaller{responses: []agent.ModelResult{
		toolStep("w2", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}, agent.ContextManager{})
	runStep, err := newTaskStepRunner(dir, &plan, client, orch, &replSession{maxSteps: 4}, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{af: client, plan: &plan, runStep: runStep}
	final, err := d.resume(runCtx, dir, planBytes, nil)
	if err != nil || final.State != "complete" {
		t.Fatalf("resume state=%q err=%v", final.State, err)
	}
	summary, err := client.ProofSummary(ctx)
	if err != nil || summary.Total == 0 || summary.Failed != 0 {
		t.Fatalf("proof summary = %+v, err=%v", summary, err)
	}
	events := readStepRunEvents(t, dir)
	claims := 0
	for _, event := range events {
		if event.Event == "claimed" {
			claims++
		}
	}
	if claims != 2 || lastStepRunEvent(events, "A2").Event != "completed" {
		t.Fatalf("claims=%d A2=%+v, want two claims and A2 completed", claims, lastStepRunEvent(events, "A2"))
	}
	if n := commandReceiptCount(t, dir); n != 1 {
		t.Fatalf("command receipts = %d, want exactly the resumed gate", n)
	}
}

func TestAgentflowStoppedStepPartialEditFailsClosed_RealCLI(t *testing.T) {
	dir, runner, plan, planBytes := runStoppedSmokeStep(t)
	ctx := context.Background()

	client := agentflow.NewOwnedClient(runner, dir, "golem")
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	orch := agent.New(&scriptCaller{responses: []agent.ModelResult{answerStep("already done")}}, agent.ContextManager{})
	runStep, err := newTaskStepRunner(dir, &plan, client, orch, &replSession{maxSteps: 4}, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{af: client, plan: &plan, runStep: runStep}
	_, err = d.resume(runCtx, dir, planBytes, nil)
	if err == nil {
		t.Fatal("resume succeeded on the inherited edit")
	}
	// #774: the refusal names the attempt, the file and both ways out, from what
	// the real AgentFlow reports.
	for _, want := range []string{"step P1 attempt A2 ended without recording", "(unrecorded: src/answer.txt)", "record-file-change", "agentflow block-step"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("resume err = %v, want it to contain %q", err, want)
		}
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A2").Event; got != "claimed" {
		t.Fatalf("A2 last event = %q after the refusal, want claimed: the refused attempt stays open", got)
	}
	if n := commandReceiptCount(t, dir); n != 0 {
		t.Fatalf("command receipts = %d, want no gate after the inherited edit", n)
	}
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 3 || !strings.Contains(status.String(), "state: file_receipts_missing") {
		t.Fatalf("status = %v\n%s", statusErr, status.String())
	}

	// The documented remedy: A2 is still open, so restoring alone would let a
	// resume settle A2 on its gates. Block A2, restore the inherited edit, then
	// resume into a fresh A3.
	if err := client.BlockStep(ctx, "P1", "A2", "operator: discard inherited partial edit"); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, dir, "checkout", "--", "src/answer.txt")
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A2"); got.Event != "blocked" || got.Reason != "operator: discard inherited partial edit" {
		t.Fatalf("A2 last event = %+v, want blocked with the operator reason", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "src", "answer.txt")); err != nil || string(b) != "pending\n" {
		t.Fatalf("src/answer.txt = %q, err=%v after the restore, want the committed %q", b, err, "pending\n")
	}
	orch = agent.New(&scriptCaller{responses: []agent.ModelResult{
		toolStep("w3", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}, agent.ContextManager{})
	runStep, err = newTaskStepRunner(dir, &plan, client, orch, &replSession{maxSteps: 4}, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	d = &driver{af: client, plan: &plan, runStep: runStep}
	final, err := d.resume(runCtx, dir, planBytes, nil)
	if err != nil || final.State != "complete" {
		t.Fatalf("resume after the remedy: state=%q err=%v", final.State, err)
	}
	events := readStepRunEvents(t, dir)
	if got := lastStepRunEvent(events, "A3").Event; got != "completed" {
		t.Fatalf("A3 last event = %q, want completed", got)
	}
	claims := 0
	for _, event := range events {
		if event.Event == "claimed" {
			claims++
		}
	}
	if claims != 3 {
		t.Fatalf("claim events = %d, want three (A1, A2, A3)", claims)
	}
}

// #774: the retry's goal names the file the stopped attempt left right, and an
// edit_file with identical old and new text records it byte for byte, so the
// step completes on its gates without the file being written again.
func TestAgentflowRetryConfirmsInheritedEdit_RealCLI(t *testing.T) {
	dir, runner, plan, planBytes := runStoppedSmokeStep(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	client := agentflow.NewOwnedClient(runner, dir, "golem")
	caller := &scriptCaller{responses: []agent.ModelResult{
		toolStep("e1", "edit_file", `{"path":"src/answer.txt","old_string":"expected","new_string":"expected"}`),
		answerStep("confirmed"),
	}}
	runStep, err := newTaskStepRunner(dir, &plan, client, agent.New(caller, agent.ContextManager{}), &replSession{maxSteps: 4}, true, io.Discard, nil, cancel)
	if err != nil {
		t.Fatal(err)
	}
	d := &driver{af: client, plan: &plan, runStep: runStep}
	final, err := d.resume(ctx, dir, planBytes, nil)
	if err != nil || final.State != "complete" {
		t.Fatalf("resume: state=%q err=%v", final.State, err)
	}
	var sent strings.Builder
	for _, m := range caller.lastRequest.Messages {
		sent.WriteString(m.Content)
	}
	if !strings.Contains(sent.String(), `this attempt has not recorded them: "src/answer.txt".`) {
		t.Fatalf("model was not told about the inherited file:\n%s", sent.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "src", "answer.txt")); err != nil || string(b) != "expected\n" {
		t.Fatalf("src/answer.txt = %q, err=%v, want the inherited bytes unchanged", b, err)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A2").Event; got != "completed" {
		t.Fatalf("A2 last event = %q, want completed", got)
	}
}

// completedFixtureStep completes the fixture's P1 in attempt A1, gates included.
func completedFixtureStep(t *testing.T) (string, agentflow.Runner, *agentflow.Client, agentflow.Plan, []byte) {
	t.Helper()
	dir, runner, client, plan, planBytes := openSettlementAttempt(t, nil, "expected\n")
	ctx := context.Background()
	step, ok := findStep(&plan, "P1")
	if !ok {
		t.Fatal("fixture plan has no P1")
	}
	gates, err := agentflow.ExtractCommandGates(step)
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range gates {
		if err := client.RunGate(ctx, "P1", "A1", gate.Label, gate.Argv); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.FinishStep(ctx, "P1", "A1"); err != nil {
		t.Fatal(err)
	}
	return dir, runner, client, plan, planBytes
}

// agentflow#103: an amendment that recorded an edit and then stopped leaves an
// edit no attempt verified, and AgentFlow leaves its replacement to an operator.
// Status says so and resume changes nothing. Once the operator runs the advised
// commands, resume settles the replacement on its gates. Dropping the edit takes
// the same steps: the latest receipt still holds it, so the restored file counts
// as an edit too.
func TestAgentflowStoppedAmendmentWaitsForOperator_RealCLI(t *testing.T) {
	const edited, restored = "expected\namended\n", "expected\n"
	for _, tt := range []struct{ name, diagnostic, final string }{
		{name: "keep the edit", diagnostic: "diagnostic: unverified edit from blocked attempt A2: src/answer.txt", final: edited},
		{name: "drop the edit", diagnostic: "diagnostic: out-of-band edit after latest file receipt: src/answer.txt", final: restored},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, runner, client, plan, planBytes := completedFixtureStep(t)
			ctx := context.Background()
			stopped, err := client.AmendCompletedStep(ctx, "P1", "test: amendment")
			if err != nil {
				t.Fatal(err)
			}
			writeAndRecordAnswer(t, client, dir, stopped, edited)
			if err := client.BlockStep(ctx, "P1", stopped, "test: stopped"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte(tt.final), 0o600); err != nil {
				t.Fatal(err)
			}

			status := func(wantExit int, want ...string) string {
				t.Helper()
				var out bytes.Buffer
				err := runAgentflowStatusWithRunner(ctx, &out, dir, false, runner)
				var exit *agentflowStatusExit
				if !errors.As(err, &exit) || exit.ExitCode() != wantExit {
					t.Fatalf("status err = %v, want exit %d\n%s", err, wantExit, out.String())
				}
				for _, line := range want {
					if !strings.Contains(out.String(), line) {
						t.Fatalf("status lacks %q:\n%s", line, out.String())
					}
				}
				return out.String()
			}
			modelRuns := 0
			d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
				modelRuns++
				return nil
			}}
			refused := func(want string) {
				t.Helper()
				before := len(readStepRunEvents(t, dir))
				if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("resume err = %v, want %q", err, want)
				}
				if after := len(readStepRunEvents(t, dir)); after != before || modelRuns != 0 || commandReceiptCount(t, dir) != 1 {
					t.Fatalf("refused resume changed the run: events %d -> %d, model runs %d, command receipts %d", before, after, modelRuns, commandReceiptCount(t, dir))
				}
			}
			// The operator runs exactly what next-action advises.
			runAdvised := func(command string) {
				t.Helper()
				state, err := client.NextAction(ctx)
				if err != nil || len(state.Args) == 0 || state.Args[0] != command {
					t.Fatalf("next-action args = %q, err = %v; want %s", state.Args, err, command)
				}
				if out, errOut, code, err := runner.Run(ctx, append(slices.Clone(state.Args), "--root", dir), nil); err != nil || code != 0 {
					t.Fatalf("advised %s: exit=%d err=%v stdout=%s stderr=%s", command, code, err, out, errOut)
				}
			}

			// The fail-closed report counts AgentFlow's diagnostics; it never
			// prints them or the step id (#917).
			if out := status(3, "state: step_amendment_needed", "\nresume: blocked: "+operatorAmendFacts+"\n"); strings.Contains(out, strings.TrimPrefix(tt.diagnostic, "diagnostic: ")) {
				t.Fatalf("status prints AgentFlow's diagnostic:\n%s", out)
			}
			refused("an operator must decide whether to amend step P1")

			runAdvised("amend-step")
			const replacement = "A3"
			if got := lastStepRunEvent(readStepRunEvents(t, dir), replacement).Event; got != "amendment_started" {
				t.Fatalf("%s last event = %q, want amendment_started", replacement, got)
			}

			// The stopped attempt's receipt does not cover its replacement.
			status(3, "state: file_receipts_missing", "resume: blocked by missing file receipts")
			refused("blocked by missing file receipts")

			runAdvised("record-file-change")
			status(2, "state: validation_missing", "resume: settle missing command gates, then continue serially")

			final, err := d.resume(ctx, dir, planBytes, nil)
			if err != nil || final.State != "complete" {
				t.Fatalf("resume state = %q, err = %v", final.State, err)
			}
			if got := lastStepRunEvent(readStepRunEvents(t, dir), replacement).Event; got != "completed" || modelRuns != 0 {
				t.Fatalf("%s last event = %q, model runs = %d; want completed without the model", replacement, got, modelRuns)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "src", "answer.txt")); err != nil || string(b) != tt.final {
				t.Fatalf("src/answer.txt = %q, err = %v; want %q", b, err, tt.final)
			}
			if summary, err := client.ProofSummary(ctx); err != nil || summary.Total == 0 || summary.Failed != 0 {
				t.Fatalf("proof summary = %+v, err = %v", summary, err)
			}
		})
	}
}

// #652 D1 against the real CLI: an amendment without an operator's recorded edit
// would finish on its gates alone, so resume refuses it before any gate runs.
func TestAgentflowOtherAmendmentsStayRefused_RealCLI(t *testing.T) {
	const reason = "agentflow resumability open attempt belongs to a completed step"
	for _, tt := range []struct {
		name, amendReason string
		edit              bool
	}{
		{name: "operator amendment without an edit", amendReason: "operator: look again"},
		{name: "Golem's own amendment with an edit", amendReason: resumeAmendReason, edit: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, _, client, plan, planBytes := completedFixtureStep(t)
			ctx := context.Background()
			attempt, err := client.AmendCompletedStep(ctx, "P1", tt.amendReason)
			if err != nil {
				t.Fatal(err)
			}
			if tt.edit {
				writeAndRecordAnswer(t, client, dir, attempt, "expected\namended\n")
			}
			d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
				t.Error("model ran for a refused amendment")
				return nil
			}}
			if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || err.Error() != reason {
				t.Fatalf("resume err = %v, want %q", err, reason)
			}
			if got := lastStepRunEvent(readStepRunEvents(t, dir), attempt).Event; got != "amendment_started" || commandReceiptCount(t, dir) != 1 {
				t.Fatalf("%s last event = %q, command receipts = %d; want it untouched and no new gate", attempt, got, commandReceiptCount(t, dir))
			}
		})
	}
}

// fixtureTaskFlags are the #643 T6 production-entry flags over dir/plan.json.
func fixtureTaskFlags(dir string) flags {
	return flags{planPath: filepath.Join(dir, "plan.json"), approveEdits: true, approveGates: true, agentflowSrc: os.Getenv("AGENTFLOW_SRC")}
}

// runFixtureTask drives the production task entry over dir with a fresh
// session whose model is caller, and returns its stdout, stderr and error.
func runFixtureTask(t *testing.T, dir string, caller agent.ModelCaller, f flags) (string, string, error) {
	t.Helper()
	sess := &replSession{orch: agent.New(caller, agent.ContextManager{}), maxSteps: 4, clock: time.Now}
	var stdout, stderr bytes.Buffer
	err := runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, f, dir)
	return stdout.String(), stderr.String(), err
}

// commandReceipt is the subset of an AgentFlow command-receipts.jsonl row the
// #642 tests read.
type commandReceipt struct {
	ID        string `json:"id"`
	AttemptID string `json:"attempt_id"`
	Decision  string `json:"decision"`
	TimedOut  bool   `json:"timed_out"`
	ExitCode  *int   `json:"exit_code"`
}

// readCommandReceipts returns the command-receipt ledger's rows, raw and
// parsed.
func readCommandReceipts(t *testing.T, dir string) ([]string, []commandReceipt) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ".agent", "command-receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	var receipts []commandReceipt
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var receipt commandReceipt
		if err := json.Unmarshal([]byte(line), &receipt); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
		receipts = append(receipts, receipt)
	}
	return lines, receipts
}

// failureLine is stderr's "agentflow task failed: " line. The step's model
// transcript renders to the same stream before it.
func failureLine(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "agentflow task failed: ") {
			return line
		}
	}
	return ""
}

func countStepRunEvents(events []stepRunEvent, kind string) int {
	n := 0
	for _, event := range events {
		if event.Event == kind {
			n++
		}
	}
	return n
}

// #642 A1: a failed model run blocks its attempt, so resume runs the model in
// a new attempt. A1's partial write already satisfies the grep gate: before
// the fix, resume settled A1 on that gate without the model.
func TestAgentflowFailedStepRunIsBlockedAndResumes_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)

	write := toolStep("w1", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`)
	failing := &errAfterCaller{inner: &scriptCaller{responses: []agent.ModelResult{write}}, failAt: 1, err: errors.New("provider down")}
	_, stderr, err := runFixtureTask(t, dir, failing, fixtureTaskFlags(dir))
	if line := failureLine(stderr); !errors.Is(err, errAgentflowTaskFailed) || line != "agentflow task failed: the task did not finish; the attempt was recorded as blocked" {
		t.Fatalf("run 1 err = %v\nstderr:\n%s", err, stderr)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: agent run failed" {
		t.Fatalf("A1 last event = %+v, want blocked with the Golem reason", got)
	}
	if n := commandReceiptCount(t, dir); n != 0 {
		t.Fatalf("command receipts = %d, want 0: a gate ran after the failed run", n)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "src", "answer.txt")); err != nil || string(b) != "expected\n" {
		t.Fatalf("src/answer.txt = %q, err=%v; want the partial write %q", b, err, "expected\n")
	}

	resume := fixtureTaskFlags(dir)
	resume.agentflowResume = true
	caller := &recordingCaller{next: &scriptCaller{responses: []agent.ModelResult{
		toolStep("w2", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}}
	stdout, stderr, err := runFixtureTask(t, dir, caller, resume)
	if err != nil || len(caller.reqs) < 1 {
		t.Fatalf("run 2 err = %v, model requests = %d\nstdout:\n%s\nstderr:\n%s", err, len(caller.reqs), stdout, stderr)
	}
	events := readStepRunEvents(t, dir)
	if n := countStepRunEvents(events, "claimed"); n != 2 || lastStepRunEvent(events, "A1").Event != "blocked" || lastStepRunEvent(events, "A2").Event != "completed" {
		t.Fatalf("claims=%d A1=%+v A2=%+v, want two claims, A1 blocked, A2 completed", n, lastStepRunEvent(events, "A1"), lastStepRunEvent(events, "A2"))
	}
	if _, receipts := readCommandReceipts(t, dir); len(receipts) != 1 || receipts[0].AttemptID != "A2" {
		t.Fatalf("command receipts = %+v, want only A2's gate", receipts)
	}
	if state, err := agentflow.NewClient(runner, dir).NextAction(context.Background()); err != nil || state.State != "complete" {
		t.Fatalf("after resume: state=%q err=%v, want complete", state.State, err)
	}
}

// #642 A2: an ordinary failed gate blocks its attempt and keeps its receipt;
// resume runs the model in a new attempt whose own gate receipt passes. This
// is the non-timeout retry contract, not #652's recovery of an open
// failed-gate attempt.
func TestAgentflowFailedGateIsBlockedAndResumes_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)

	_, stderr, err := runFixtureTask(t, dir, &scriptCaller{responses: []agent.ModelResult{
		toolStep("w1", "write_file", `{"path":"src/answer.txt","content":"wrong\n"}`),
		answerStep("done"),
	}}, fixtureTaskFlags(dir))
	// The line names the failed command and its exit code, never the gate's
	// label or output (#917), and no timeout report follows the block.
	if line := failureLine(stderr); !errors.Is(err, errAgentflowTaskFailed) ||
		line != "agentflow task failed: agentflow run exited 1; the attempt was recorded as blocked" {
		t.Fatalf("run 1 err = %v\nstderr:\n%s", err, stderr)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: gate execution failed" {
		t.Fatalf("A1 last event = %+v, want blocked with the gate reason", got)
	}
	lines, receipts := readCommandReceipts(t, dir)
	if len(receipts) != 1 || receipts[0].AttemptID != "A1" || receipts[0].Decision == "timeout" || receipts[0].TimedOut {
		t.Fatalf("command receipts = %+v, want A1's one non-timeout gate receipt", receipts)
	}
	a1Receipt := lines[0]

	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(context.Background(), &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("status before resume = %v, want exit 2\n%s", statusErr, status.String())
	}
	// #731: status shows the block as a current recorded blocker.
	blockerLine := regexp.MustCompile(`(?m)^recorded blocker: P1/A1 blocked at \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?\+00:00 \(owner golem\): golem: gate execution failed$`)
	if !blockerLine.MatchString(status.String()) {
		t.Fatalf("status before resume does not show A1's recorded blocker:\n%s", status.String())
	}

	resume := fixtureTaskFlags(dir)
	resume.agentflowResume = true
	caller := &recordingCaller{next: &scriptCaller{responses: []agent.ModelResult{
		toolStep("w2", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}}
	stdout, stderr, err := runFixtureTask(t, dir, caller, resume)
	if err != nil || len(caller.reqs) < 1 {
		t.Fatalf("run 2 err = %v, model requests = %d\nstdout:\n%s\nstderr:\n%s", err, len(caller.reqs), stdout, stderr)
	}
	events := readStepRunEvents(t, dir)
	if lastStepRunEvent(events, "A1").Event != "blocked" || lastStepRunEvent(events, "A2").Event != "completed" {
		t.Fatalf("A1=%+v A2=%+v, want A1 blocked and A2 completed", lastStepRunEvent(events, "A1"), lastStepRunEvent(events, "A2"))
	}
	if state, err := agentflow.NewClient(runner, dir).NextAction(context.Background()); err != nil || state.State != "complete" {
		t.Fatalf("after resume: state=%q err=%v, want complete", state.State, err)
	}
	// A2's opening superseded A1's blocker, so status shows none.
	status.Reset()
	if err := runAgentflowStatusWithRunner(context.Background(), &status, dir, false, runner); err != nil || strings.Contains(status.String(), "recorded blocker") {
		t.Fatalf("status after resume = %v, want exit 0 and no recorded blocker\n%s", err, status.String())
	}
	lines, receipts = readCommandReceipts(t, dir)
	var a1, a2 []int
	for i, receipt := range receipts {
		switch receipt.AttemptID {
		case "A1":
			a1 = append(a1, i)
		case "A2":
			a2 = append(a2, i)
		}
	}
	if len(receipts) != 2 || len(a1) != 1 || lines[a1[0]] != a1Receipt || len(a2) != 1 ||
		receipts[a2[0]].ExitCode == nil || *receipts[a2[0]].ExitCode != 0 {
		t.Fatalf("command receipts = %q, want A1's original row unchanged plus one passing A2 row", lines)
	}
}

// setSlowGate rewrites dir/plan.json so P1's one validation gate runs argv
// under a gate-level timeout_seconds of 1, which AgentFlow honors.
func setSlowGate(t *testing.T, dir string, argv []string) {
	t.Helper()
	planPath := filepath.Join(dir, "plan.json")
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	step := plan["steps"].([]any)[0].(map[string]any)
	step["validation"] = []string{"slow-gate"}
	step["gates"] = []map[string]any{{"kind": "command", "run": argv, "timeout_seconds": 1}}
	if planBytes, err = json.Marshal(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// markerGate gives the fixture's P1 one gate that outlives its 1-second
// timeout_seconds until marker exists, so a later attempt can pass it. It
// returns marker and the gate's argv.
func markerGate(t *testing.T, dir string) (string, []string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "fast")
	argv := []string{"sh", "-c", "test -e " + marker + " || sleep 5"}
	setSlowGate(t, dir, argv)
	return marker, argv
}

func touchFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// runTimedOutGateFixture drives one task run whose P1 gate times out: the model
// writes the answer, the gate outlives its timeout_seconds (honored by
// AgentFlow), and Golem blocks A1 (#642 A2). It returns the marker that lets a
// later attempt's gate pass.
func runTimedOutGateFixture(t *testing.T) (string, agentflow.Runner, string) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	marker, _ := markerGate(t, dir)
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)

	_, stderr, err := runFixtureTask(t, dir, &scriptCaller{responses: []agent.ModelResult{
		toolStep("w1", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}, fixtureTaskFlags(dir))
	if line := failureLine(stderr); !errors.Is(err, errAgentflowTaskFailed) ||
		line != "agentflow task failed: agentflow run exited 124; the attempt was recorded as blocked" {
		t.Fatalf("run 1 err = %v\nstderr:\n%s", err, stderr)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: gate execution failed" {
		t.Fatalf("A1 last event = %+v, want blocked with the gate reason", got)
	}
	if _, receipts := readCommandReceipts(t, dir); len(receipts) != 1 || receipts[0].ID != "CR1" || (receipts[0].Decision != "timeout" && !receipts[0].TimedOut) {
		t.Fatalf("command receipts = %+v, want the one timed-out receipt CR1", receipts)
	}
	return dir, runner, marker
}

// agentflow#60: a gate timeout leaves a blocked attempt that status offers to
// the serial loop (exit 2). Resume's new attempt supersedes the retained
// receipt, so the run verifies and its proof passes. This replaces #642's
// canary, which pinned AgentFlow 1.0 failing exactly this run.
func TestAgentflowGateTimeoutIsBlockedAndResumes_RealCLI(t *testing.T) {
	dir, runner, marker := runTimedOutGateFixture(t)
	ctx := context.Background()
	timedOut, _ := readCommandReceipts(t, dir)

	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 || !strings.Contains(status.String(), "\nresume: enter the serial step loop\n") {
		t.Fatalf("status = %v, want exit 2 into the serial loop\n%s", statusErr, status.String())
	}

	touchFile(t, marker)
	resume := fixtureTaskFlags(dir)
	resume.agentflowResume = true
	caller := &recordingCaller{next: &scriptCaller{responses: []agent.ModelResult{
		toolStep("w2", "write_file", `{"path":"src/answer.txt","content":"expected again\n"}`),
		answerStep("done"),
	}}}
	stdout, stderr, err := runFixtureTask(t, dir, caller, resume)
	if err != nil || len(caller.reqs) < 1 {
		t.Fatalf("resume err = %v, model requests = %d\nstdout:\n%s\nstderr:\n%s", err, len(caller.reqs), stdout, stderr)
	}
	events := readStepRunEvents(t, dir)
	if lastStepRunEvent(events, "A1").Event != "blocked" || lastStepRunEvent(events, "A2").Event != "completed" {
		t.Fatalf("A1=%+v A2=%+v, want A1 blocked and A2 completed", lastStepRunEvent(events, "A1"), lastStepRunEvent(events, "A2"))
	}
	lines, receipts := readCommandReceipts(t, dir)
	if len(receipts) != 2 || lines[0] != timedOut[0] || receipts[1].AttemptID != "A2" || receipts[1].ExitCode == nil || *receipts[1].ExitCode != 0 {
		t.Fatalf("command receipts = %q, want CR1 unchanged plus one passing A2 row", lines)
	}
	client := agentflow.NewClient(runner, dir)
	if state, err := client.NextAction(ctx); err != nil || state.State != "complete" {
		t.Fatalf("after resume: state = %q, err = %v; want complete", state.State, err)
	}
	if err := client.VerifyProof(ctx); err != nil {
		t.Fatalf("verify-proof: %v", err)
	}
}

// #642 A9: a timed-out receipt in an attempt that completed can never be
// superseded. Only AgentFlow 1.0 recorded that completion (1.1 refuses it,
// agentflow#70), so the row is written by hand, as AgentFlow's own legacy
// fixtures do. Status (exit 3), resume and a same-plan review round all refuse
// before any mutation or model call.
func TestAgentflowUnrecoverableTimeoutIsRefused_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	_, argv := markerGate(t, dir)
	runner, client, _, _ := startFixtureExecution(t, dir)
	ctx := context.Background()
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	writeAndRecordAnswer(t, client, dir, attempt, "expected\n")
	var timedOut *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", attempt, "slow-gate", argv); !errors.As(err, &timedOut) || timedOut.Exit != 124 {
		t.Fatalf("A1 gate err = %v, want an AgentFlow exit-124 timeout", err)
	}
	stepRuns, err := os.OpenFile(filepath.Join(dir, ".agent", "step-runs.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	completed := `{"schema_version":"1.0.0","recorded_at":"` + time.Now().UTC().Format("2006-01-02T15:04:05+00:00") + `","event":"completed","step_id":"P1","attempt_id":"A1"}` + "\n"
	if _, err := stepRuns.WriteString(completed); err != nil {
		t.Fatal(err)
	}
	if err := stepRuns.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, ".agent", "attempts", "P1.current")); err != nil {
		t.Fatal(err)
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "run_unverified" {
		t.Fatalf("setup state = %q, err = %v; want run_unverified", state.State, err)
	}
	report := wantTimeoutReport(dir, "CR1")
	review := fixtureTaskFlags(dir)
	review.reviewManifest = writeNoFindingsReviewManifest(t, dir) // writes under .agent/
	before := snapshotSmokeAgentTree(t, dir)

	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 3 || !strings.Contains(status.String(), "\nresume: blocked: "+timeoutReceiptText(1)+"\n") {
		t.Fatalf("status = %v, want exit 3 with the timeout report\n%s", statusErr, status.String())
	}

	resume := fixtureTaskFlags(dir)
	resume.agentflowResume = true
	caller := &recordingCaller{next: &scriptCaller{}}
	_, stderr, err := runFixtureTask(t, dir, caller, resume)
	if !errors.Is(err, errAgentflowTaskFailed) || !strings.HasPrefix(stderr, "agentflow resume failed: "+timeoutReceiptText(1)+"\n") || len(caller.reqs) != 0 {
		t.Fatalf("resume err = %v, model requests = %d\nstderr:\n%s", err, len(caller.reqs), stderr)
	}

	stdout, _, err := runFixtureTask(t, dir, caller, review)
	if want := "refusing a -review-manifest round: " + report; err == nil || err.Error() != want {
		t.Fatalf("review err = %v\nwant %s", err, want)
	}
	if len(caller.reqs) != 0 || strings.Contains(stdout, "Agentflow workflow route") {
		t.Fatalf("review reached the model (%d requests) or AgentFlow:\n%s", len(caller.reqs), stdout)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("a refusal changed .agent/")
	}
}

// startFixtureExecution commits dir, then locks its plan and initializes
// execution through an owned golem client, as a task run does before its
// first claim.
func startFixtureExecution(t *testing.T, dir string) (agentflow.Runner, *agentflow.Client, agentflow.Plan, []byte) {
	t.Helper()
	gitInit(t, dir)
	runner := agentflowRunnerOrSkip(t, dir)
	client := agentflow.NewOwnedClient(runner, dir, "golem")
	planPath := filepath.Join(dir, "plan.json")
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan agentflow.Plan
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	recommendation, err := client.RecommendWorkflow(ctx, agentflow.TaskBriefFromPlan(plan, "feature"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.LockPlan(ctx, planPath); err != nil {
		t.Fatal(err)
	}
	if err := client.MaterializeWorkflowContract(ctx, recommendation); err != nil {
		t.Fatal(err)
	}
	if err := client.InitExecution(ctx); err != nil {
		t.Fatal(err)
	}
	return runner, client, plan, planBytes
}

// writeAndRecordAnswer writes src/answer.txt and records it against attempt.
func writeAndRecordAnswer(t *testing.T, client *agentflow.Client, dir, attempt, answer string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "src", "answer.txt"), []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.RecordFileChange(context.Background(), "P1", attempt, "src/answer.txt"); err != nil {
		t.Fatal(err)
	}
}

// agentflow#61: an operator's break-glass fail-step closes a live Golem
// attempt, and AgentFlow 1.1 refuses Golem's later block of it (exit 2) and
// appends nothing, so the ledger stays readable and the step claimable.
func TestAgentflowBlockOfAttemptClosedByOperatorIsRefused_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	runner, client, plan, _ := startFixtureExecution(t, dir)
	ctx := context.Background()
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	argv := []string{"fail-step", "P1", "--root", dir, "--attempt", "A1", "--reason", "operator: break-glass", "--agent", "operator"}
	if out, errOut, exit, err := runner.Run(ctx, argv, nil); err != nil || exit != 0 {
		t.Fatalf("fail-step: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	step, _ := findStep(&plan, "P1")
	d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
		return errors.New("provider down")
	}}
	// Errorf, not Fatalf: the ledger outcome below is the evidence that matters.
	err = d.runAttempt(ctx, step, "A1", "goal")
	var refused *agentflow.CommandError
	if err == nil || !strings.HasPrefix(err.Error(), "step P1 attempt A1: provider down; record blocked attempt: ") || !errors.As(err, &refused) || refused.Exit != 2 {
		t.Errorf("runAttempt err = %v, want the run error and AgentFlow's exit-2 block refusal", err)
	}
	events := readStepRunEvents(t, dir)
	if got := lastStepRunEvent(events, "A1"); got.Event != "failed" || countStepRunEvents(events, "blocked") != 0 {
		t.Errorf("A1 last event = %+v, blocked events = %d; want failed and none", got, countStepRunEvents(events, "blocked"))
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "step_unclaimed" {
		t.Fatalf("next-action state = %q, err = %v; want step_unclaimed, not state_invalid", state.State, err)
	}
}

// openSettlementAttempt claims P1 as golem in a fresh fixture (with slowGate
// as P1's gate when set), then writes and records answer, so resume finds an
// owned validation_missing attempt to settle.
func openSettlementAttempt(t *testing.T, slowGate []string, answer string) (string, agentflow.Runner, *agentflow.Client, agentflow.Plan, []byte) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	if slowGate != nil {
		setSlowGate(t, dir, slowGate)
	}
	runner, client, plan, planBytes := startFixtureExecution(t, dir)
	ctx := context.Background()
	attempt, err := client.ClaimStep(ctx, "P1")
	if err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	writeAndRecordAnswer(t, client, dir, attempt, answer)
	if state, err := client.NextAction(ctx); err != nil || state.State != "validation_missing" {
		t.Fatalf("setup state = %q, err = %v; want validation_missing", state.State, err)
	}
	return dir, runner, client, plan, planBytes
}

// #642 A2 (D2): a gate resume's own settlement runs fails, so resume blocks
// that attempt; a second resume runs the model in a new attempt to complete.
func TestAgentflowResumeSettlementGateFailureBlocks_RealCLI(t *testing.T) {
	dir, runner, client, plan, planBytes := openSettlementAttempt(t, nil, "wrong\n")
	ctx := context.Background()
	d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
		return errors.New("settlement ran the model")
	}}
	_, err := d.resume(ctx, dir, planBytes, nil)
	if want := `step P1 attempt A1: gate "unit-tests" failed: agentflow run: exit 1; attempt recorded as blocked`; err == nil || err.Error() != want {
		t.Fatalf("resume 1 err = %v\nwant %s", err, want)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: gate execution failed" {
		t.Fatalf("A1 last event = %+v, want blocked with the gate reason", got)
	}
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("status = %v, want exit 2\n%s", statusErr, status.String())
	}
	models := 0
	d = &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		models++
		writeAndRecordAnswer(t, client, dir, attempt, "expected\n")
		return nil
	}}
	if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" || models != 1 {
		t.Fatalf("resume 2 state = %q, err = %v, model runs = %d; want complete after one", final.State, err, models)
	}
}

// #642 A2: a settlement gate that times out is blocked as a failed one is;
// status then offers the serial loop, and a second resume completes the step
// in a new attempt whose gate passes (agentflow#60).
func TestAgentflowResumeSettlementGateTimeoutBlocks_RealCLI(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "fast")
	dir, runner, client, plan, planBytes := openSettlementAttempt(t, []string{"sh", "-c", "test -e " + marker + " || sleep 5"}, "expected\n")
	ctx := context.Background()
	d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
		return errors.New("settlement ran the model")
	}}
	_, err := d.resume(ctx, dir, planBytes, nil)
	if err == nil || !strings.HasPrefix(err.Error(), `step P1 attempt A1: gate "slow-gate" failed: agentflow run: exit 124: `) ||
		!strings.HasSuffix(err.Error(), "; attempt recorded as blocked") {
		t.Fatalf("resume 1 err = %v", err)
	}
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("status = %v, want exit 2\n%s", statusErr, status.String())
	}
	touchFile(t, marker)
	models := 0
	d = &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		models++
		writeAndRecordAnswer(t, client, dir, attempt, "expected again\n")
		return nil
	}}
	if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" || models != 1 {
		t.Fatalf("resume 2 state = %q, err = %v, model runs = %d; want complete after one", final.State, err, models)
	}
}

// agentflow#70: an attempt left open holding a timed-out receipt (the process
// died before Golem blocked it) is attempt_timed_out. Status offers the block
// (exit 2); resume blocks it, then claims a new attempt and runs the model.
func TestAgentflowResumeBlocksTimedOutAttempt_RealCLI(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "fast")
	argv := []string{"sh", "-c", "test -e " + marker + " || sleep 5"}
	dir, runner, client, plan, planBytes := openSettlementAttempt(t, argv, "expected\n")
	ctx := context.Background()
	var timedOut *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", "A1", "slow-gate", argv); !errors.As(err, &timedOut) || timedOut.Exit != 124 {
		t.Fatalf("A1 gate err = %v, want an AgentFlow exit-124 timeout", err)
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "attempt_timed_out" || state.Resumability == nil ||
		state.Resumability.Attempt == nil || state.Resumability.Attempt.ID != "A1" || !state.Resumability.Attempt.Open {
		t.Fatalf("setup state = %+v, err = %v; want open A1 in attempt_timed_out", state, err)
	}
	before := snapshotSmokeAgentTree(t, dir)
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 ||
		!strings.Contains(status.String(), "\nresume: block the timed-out attempt, then re-run the step serially\n") {
		t.Fatalf("status = %v, want exit 2 with the timed-out disposition\n%s", statusErr, status.String())
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("status changed .agent/")
	}

	touchFile(t, marker)
	models := 0
	d := &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		models++
		writeAndRecordAnswer(t, client, dir, attempt, "expected again\n")
		return nil
	}}
	if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" || models != 1 {
		t.Fatalf("resume state = %q, err = %v, model runs = %d; want complete after one", final.State, err, models)
	}
	events := readStepRunEvents(t, dir)
	if got := lastStepRunEvent(events, "A1"); got.Event != "blocked" || got.Reason != "golem: resume found timed-out gate" {
		t.Fatalf("A1 last event = %+v, want blocked with the timed-out reason", got)
	}
	if lastStepRunEvent(events, "A2").Event != "completed" || countStepRunEvents(events, "claimed") != 2 {
		t.Fatalf("events = %+v, want a second claim (A2) that completed", events)
	}
}

// openTimedOutAmendment completes P1 (A1) behind a marker gate, then opens an
// amendment A2 whose gate times out and leaves it open: attempt_timed_out on a
// completed step. findings nil opens a plain amendment; otherwise a review
// amendment linked to those refs, as Golem's review round opens one.
func openTimedOutAmendment(t *testing.T, findings []string) (string, string, agentflow.Runner, *agentflow.Client, agentflow.Plan, []byte, string) {
	t.Helper()
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	marker, argv := markerGate(t, dir)
	runner, client, plan, planBytes := startFixtureExecution(t, dir)
	ctx := context.Background()
	touchFile(t, marker)
	a1, err := client.ClaimStep(ctx, "P1")
	if err != nil {
		t.Fatal(err)
	}
	writeAndRecordAnswer(t, client, dir, a1, "expected\n")
	if err := client.RunGate(ctx, "P1", a1, "slow-gate", argv); err != nil {
		t.Fatalf("A1 gate: %v", err)
	}
	if err := client.FinishStep(ctx, "P1", a1); err != nil {
		t.Fatalf("A1 finish-step: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	var a2 string
	if findings == nil {
		a2, err = client.AmendCompletedStep(ctx, "P1", "test: amendment")
	} else {
		a2, err = client.AmendStep(ctx, "P1", findings)
	}
	if err != nil {
		t.Fatal(err)
	}
	writeAndRecordAnswer(t, client, dir, a2, "amended\n")
	var timedOut *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", a2, "slow-gate", argv); !errors.As(err, &timedOut) || timedOut.Exit != 124 {
		t.Fatalf("A2 gate err = %v, want an AgentFlow exit-124 timeout", err)
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "attempt_timed_out" || state.Resumability == nil ||
		state.Resumability.Step == nil || state.Resumability.Step.Completed == nil || !*state.Resumability.Step.Completed ||
		state.Resumability.Attempt == nil || state.Resumability.Attempt.ID != a2 {
		t.Fatalf("setup state = %+v, err = %v; want open %s in attempt_timed_out on a completed step", state, err, a2)
	}
	return dir, marker, runner, client, plan, planBytes, a2
}

// A timed-out review amendment is not replaced: resume would rerun the step's
// own goal and drop the findings. Status exits 3 and resume refuses, both
// before any change.
func TestAgentflowResumeRefusesTimedOutReviewAmendment_RealCLI(t *testing.T) {
	dir, marker, runner, client, plan, planBytes, _ := openTimedOutAmendment(t, []string{"RR-20261010T120000Z-643a643b#F1"})
	ctx := context.Background()
	touchFile(t, marker)
	const refusal = "step P1 has an unfinished review amendment; resume would replace it with the step's own goal and drop the review findings, so it changes nothing; block the attempt if it is still open, then address the findings in a new -review-manifest round over the same plan"
	before := snapshotSmokeAgentTree(t, dir)
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 3 || !strings.Contains(status.String(), "\nresume: blocked: "+reviewAmendmentFacts+"\n") {
		t.Fatalf("status = %v, want exit 3 with the review refusal\n%s", statusErr, status.String())
	}
	d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
		t.Fatal("resume ran the model")
		return nil
	}}
	if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || err.Error() != refusal {
		t.Fatalf("resume err = %v\nwant %s", err, refusal)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("a refusal changed .agent/")
	}
}

// agentflow#70: a verified attempt is still open, so a later command in it can
// time out. Resume blocks it like any timed-out attempt, then reruns the step.
func TestAgentflowResumeBlocksTimedOutVerifiedAttempt_RealCLI(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "fast")
	argv := []string{"sh", "-c", "test -e " + marker + " || sleep 5"}
	touchFile(t, marker)
	dir, runner, client, plan, planBytes := openSettlementAttempt(t, argv, "expected\n")
	ctx := context.Background()
	if err := client.RunGate(ctx, "P1", "A1", "slow-gate", argv); err != nil {
		t.Fatalf("A1 gate: %v", err)
	}
	verify := []string{"verify-step", "P1", "--root", dir, "--attempt", "A1", "--agent", "golem", "--json"}
	if out, errOut, exit, err := runner.Run(ctx, verify, nil); err != nil || exit != 0 {
		t.Fatalf("verify-step: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	var timedOut *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", "A1", "slow-gate", argv); !errors.As(err, &timedOut) || timedOut.Exit != 124 {
		t.Fatalf("A1 second gate err = %v, want an AgentFlow exit-124 timeout", err)
	}
	if state, err := client.NextAction(ctx); err != nil || state.State != "attempt_timed_out" || state.Resumability == nil ||
		state.Resumability.Attempt == nil || state.Resumability.Attempt.State != "verified" {
		t.Fatalf("setup state = %+v, err = %v; want a verified A1 in attempt_timed_out", state, err)
	}
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("status = %v, want exit 2\n%s", statusErr, status.String())
	}
	touchFile(t, marker)
	models := 0
	d := &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		models++
		writeAndRecordAnswer(t, client, dir, attempt, "expected again\n")
		return nil
	}}
	if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" || models != 1 {
		t.Fatalf("resume state = %q, err = %v, model runs = %d; want complete after one", final.State, err, models)
	}
	if got := lastStepRunEvent(readStepRunEvents(t, dir), "A1"); got.Event != "blocked" || got.Reason != "golem: resume found timed-out gate" {
		t.Fatalf("A1 last event = %+v, want blocked with the timed-out reason", got)
	}
}

// agentflow#70: a review-style amendment of a completed step whose gate timed
// out is attempt_timed_out on a completed step. Resume blocks it, which leaves
// step_amendment_needed, then amends the step and runs the model for the
// replacement, whose gates run under resume's pre-gate check.
func TestAgentflowResumeAmendsAfterTimedOutAmendment_RealCLI(t *testing.T) {
	dir, marker, runner, client, plan, planBytes, a2 := openTimedOutAmendment(t, nil)
	ctx := context.Background()
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 ||
		!strings.Contains(status.String(), "\nresume: block the timed-out attempt, then re-run the step serially\n") {
		t.Fatalf("status = %v, want exit 2 with the timed-out disposition\n%s", statusErr, status.String())
	}
	touchFile(t, marker)
	var attempts []string
	d := &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
		attempts = append(attempts, attempt)
		writeAndRecordAnswer(t, client, dir, attempt, "amended again\n")
		return nil
	}}
	if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" || len(attempts) != 1 {
		t.Fatalf("resume state = %q, err = %v, model attempts = %v; want complete after one", final.State, err, attempts)
	}
	events := readStepRunEvents(t, dir)
	if got := lastStepRunEvent(events, a2); got.Event != "blocked" || got.Reason != "golem: resume found timed-out gate" {
		t.Fatalf("%s last event = %+v, want blocked with the timed-out reason", a2, got)
	}
	a3 := attempts[0]
	if a3 == a2 || lastStepRunEvent(events, a3).Event != "completed" || countStepRunEvents(events, "amendment_started") != 2 || countStepRunEvents(events, "claimed") != 1 {
		t.Fatalf("events = %+v, want a second amendment (%s) that completed and no new claim", events, a3)
	}
	for _, event := range events {
		if event.AttemptID == a3 && event.Event == "amendment_started" && event.Reason != "golem: resume replaces the step's attempt" {
			t.Fatalf("%s amendment reason = %q", a3, event.Reason)
		}
	}
}

// #652 A6: an attempt left open after its gate failed (opened by hand: Golem
// itself now blocks such an attempt unless the block fails) is offered by
// status and blocked by resume, which then runs the model in a new attempt.
func TestAgentflowResumeBlocksOpenFailedGateAttempt_RealCLI(t *testing.T) {
	dir, runner, client, plan, _ := openSettlementAttempt(t, nil, "wrong\n")
	ctx := context.Background()
	gates, err := agentflow.ExtractCommandGates(plan.Steps[0])
	if err != nil || len(gates) != 1 {
		t.Fatalf("gates = %+v, err = %v; want the fixture's one gate", gates, err)
	}
	var gateErr *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", "A1", gates[0].Label, gates[0].Argv); !errors.As(err, &gateErr) || gateErr.Exit != 1 {
		t.Fatalf("gate = %v, want exit 1", err)
	}
	state, err := client.NextAction(ctx)
	if err != nil || state.State != "validation_missing" || state.Resumability == nil || state.Resumability.Attempt == nil ||
		state.Resumability.Attempt.ID != "A1" || !state.Resumability.Attempt.Open || len(state.Resumability.Gates) != 1 ||
		state.Resumability.Gates[0].Kind != "command" || state.Resumability.Gates[0].Status != "failed" {
		t.Fatalf("setup state = %+v, err = %v; want open A1 in validation_missing with one failed command gate", state, err)
	}
	lines, receipts := readCommandReceipts(t, dir)
	if len(receipts) != 1 || receipts[0].AttemptID != "A1" || receipts[0].ExitCode == nil || *receipts[0].ExitCode != 1 {
		t.Fatalf("command receipts = %+v, want A1's one exit-1 receipt", receipts)
	}
	a1Receipt := lines[0]
	before := snapshotSmokeAgentTree(t, dir)

	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 ||
		!strings.Contains(status.String(), "\nresume: block the attempt whose gate failed, then re-run the step serially\n") {
		t.Fatalf("status = %v, want exit 2 with the failed-gate disposition\n%s", statusErr, status.String())
	}
	owned, err := agentflow.NewOwnedClient(runner, dir, "golem").NextAction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var jsonOut bytes.Buffer
	statusErr = runAgentflowStatusWithRunner(ctx, &jsonOut, dir, true, runner)
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 || exit.diagnostic != "" || !bytes.Equal(jsonOut.Bytes(), owned.RawJSON) {
		t.Fatalf("JSON status = %#v\ngot  %s\nwant %s", statusErr, jsonOut.Bytes(), owned.RawJSON)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("status changed .agent/")
	}

	resume := fixtureTaskFlags(dir)
	resume.agentflowResume = true
	caller := &recordingCaller{next: &scriptCaller{responses: []agent.ModelResult{
		toolStep("w2", "write_file", `{"path":"src/answer.txt","content":"expected\n"}`),
		answerStep("done"),
	}}}
	stdout, stderr, err := runFixtureTask(t, dir, caller, resume)
	if err != nil || len(caller.reqs) < 1 {
		t.Fatalf("resume err = %v, model requests = %d\nstdout:\n%s\nstderr:\n%s", err, len(caller.reqs), stdout, stderr)
	}
	events := readStepRunEvents(t, dir)
	if got := lastStepRunEvent(events, "A1"); got.Event != "blocked" || got.Reason != "golem: resume found failed command gate" {
		t.Fatalf("A1 last event = %+v, want blocked with the resume reason", got)
	}
	if lastStepRunEvent(events, "A2").Event != "completed" || countStepRunEvents(events, "claimed") != 2 {
		t.Fatalf("events = %+v, want a second claim (A2) that completed", events)
	}
	if state, err := agentflow.NewClient(runner, dir).NextAction(ctx); err != nil || state.State != "complete" {
		t.Fatalf("after resume: state = %q, err = %v; want complete", state.State, err)
	}
	lines, receipts = readCommandReceipts(t, dir)
	var a1, a2 []int
	for i, receipt := range receipts {
		switch receipt.AttemptID {
		case "A1":
			a1 = append(a1, i)
		case "A2":
			a2 = append(a2, i)
		}
	}
	if len(receipts) != 2 || len(a1) != 1 || lines[a1[0]] != a1Receipt || len(a2) != 1 ||
		receipts[a2[0]].ExitCode == nil || *receipts[a2[0]].ExitCode != 0 {
		t.Fatalf("command receipts = %q, want A1's original row unchanged plus one passing A2 row", lines)
	}
}

// #652 A6: under a live finite enforced lease, an open attempt whose gate
// failed is not blocked. AgentFlow 1.0 gives every enforced claim a deadline,
// so the existing finite-enforce refusal fires first here; the refusal for an
// enforced lease without a deadline (legacy histories only) is covered by the
// unit rows. Status and resume both refuse and leave the ledgers unchanged.
func TestAgentflowResumeRefusesFailedGateUnderFiniteEnforce_RealCLI(t *testing.T) {
	dir, runner, client, plan, planBytes := openEnforcedAttempt(t, "wrong\n")
	ctx := context.Background()
	gates, err := agentflow.ExtractCommandGates(plan.Steps[0])
	if err != nil || len(gates) != 1 {
		t.Fatalf("gates = %+v, err = %v; want the fixture's one gate", gates, err)
	}
	var gateErr *agentflow.CommandError
	if err := client.RunGate(ctx, "P1", "A1", gates[0].Label, gates[0].Argv); !errors.As(err, &gateErr) || gateErr.Exit != 1 {
		t.Fatalf("gate = %v, want exit 1", err)
	}
	state, err := client.NextAction(ctx)
	if err != nil || state.State != "validation_missing" || state.Resumability == nil || state.Resumability.Lease == nil ||
		state.Resumability.Lease.Policy == nil || *state.Resumability.Lease.Policy != "enforce" || state.Resumability.Lease.State != "live" ||
		len(state.Resumability.Gates) != 1 || state.Resumability.Gates[0].Status != "failed" {
		t.Fatalf("setup state = %+v, err = %v; want a live enforced lease with one failed gate", state, err)
	}
	before := snapshotSmokeAgentTree(t, dir)

	const refusal = "agentflow resume blocks validation_missing under a finite enforced lease because Agentflow cannot guarantee duplicate-free, no-renew recovery"
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 3 ||
		!strings.Contains(status.String(), "\nresume: blocked: "+refusal+"\n") {
		t.Fatalf("status = %v, want exit 3 with the finite-enforce refusal\n%s", statusErr, status.String())
	}
	models := 0
	d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
		models++
		return nil
	}}
	if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || err.Error() != refusal || models != 0 {
		t.Fatalf("resume err = %v, model runs = %d; want %q and none", err, models, refusal)
	}
	if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("status or resume changed .agent/ under an enforced lease")
	}
}

// AgentFlow 1.1 lists the next-action states and recovery actions in
// docs/cli-contract.json value_sets, and a minor release may add values
// (docs/stability.md). Golem fails closed on a state it does not know; this
// pins that it knows every state and action the pinned AgentFlow publishes, so
// moving the pin to a release that adds one fails here first. Source mode
// only: an installed AgentFlow ships no docs.
func TestAgentflowNextActionValueSets_RealCLI(t *testing.T) {
	src := os.Getenv("AGENTFLOW_SRC")
	if src == "" {
		t.Skip("set AGENTFLOW_SRC=<checkout> to read its docs/cli-contract.json")
	}
	b, err := os.ReadFile(filepath.Join(src, "docs", "cli-contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		ValueSets map[string][]string `json:"value_sets"`
	}
	if err := json.Unmarshal(b, &contract); err != nil {
		t.Fatal(err)
	}
	states := contract.ValueSets["next-action.state"]
	actions := contract.ValueSets["next-action.resumability.recovery_actions.action"]
	if len(states) == 0 || len(actions) == 0 {
		t.Fatalf("value_sets = %v, want next-action states and recovery actions", contract.ValueSets)
	}
	unknown := resumeDisposition("not an AgentFlow state")
	for _, state := range states {
		if resumeDisposition(state) == unknown {
			t.Errorf("Golem has no disposition for AgentFlow next-action state %q", state)
		}
	}
	// Golem takes claim, continue, block and amend; it never renews, reclaims
	// or fails an attempt.
	known := []string{"claim", "continue", "renew", "reclaim", "fail", "block", "amend"}
	for _, action := range actions {
		if !slices.Contains(known, action) {
			t.Errorf("AgentFlow recovery action %q is new to Golem", action)
		}
	}
	for _, action := range []string{"claim", "continue", "block", "amend"} {
		if !slices.Contains(actions, action) {
			t.Errorf("AgentFlow no longer publishes recovery action %q, which Golem takes", action)
		}
	}
}

// concurrentClaimAF is a second writer: right after the first FinishStep
// succeeds it claims claimStep, as another Golem process could under an
// advisory lease (#688).
type concurrentClaimAF struct {
	afClient
	claimStep string
	claimed   string
}

func (c *concurrentClaimAF) FinishStep(ctx context.Context, step, attempt string) error {
	if err := c.afClient.FinishStep(ctx, step, attempt); err != nil {
		return err
	}
	if c.claimed == "" {
		claimed, err := c.ClaimStep(ctx, c.claimStep)
		if err != nil {
			return fmt.Errorf("concurrent claim of %s: %w", c.claimStep, err)
		}
		c.claimed = claimed
	}
	return nil
}

// addSecondStep appends step P2, with its own command gate, to the fixture
// plan. It is independent unless dependsOn names steps it waits on.
func addSecondStep(t *testing.T, dir string, dependsOn ...string) {
	t.Helper()
	planPath := filepath.Join(dir, "plan.json")
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	if err := json.Unmarshal(planBytes, &plan); err != nil {
		t.Fatal(err)
	}
	step := map[string]any{
		"id":            "P2",
		"action":        "create src/second.txt",
		"files":         []string{"src/second.txt"},
		"preconditions": []string{},
		"expected_diff": []string{"src/second.txt created"},
		"validation":    []string{"second-exists"},
		"evidence_ids":  []string{},
		"gates":         []map[string]any{{"kind": "command", "run": []string{"test", "-f", "src/second.txt"}}},
	}
	if len(dependsOn) > 0 {
		step["depends_on"] = dependsOn
	}
	plan["steps"] = append(plan["steps"].([]any), step)
	plan["validation_gates"] = []string{"unit-tests", "second-exists"}
	if planBytes, err = json.Marshal(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

// #688, #731: another writer claims P2 between resume's P1 finish-step and its
// next-step, so next-step --explain reports P2's open attempt. Resume refuses
// there, before finish-run, which AgentFlow 1.0 would otherwise pass
// (kstruzzieri/agentflow#58), writing .agent/proof-pack.json over the open
// attempt before resume's final check failed.
func TestAgentflowResumeRefusesFinishRunWhileStepWorkRemains_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	addSecondStep(t, dir)
	runner, client, plan, planBytes := startFixtureExecution(t, dir)
	ctx := context.Background()
	if state, err := client.NextAction(ctx); err != nil || state.State != "step_unclaimed" {
		t.Fatalf("setup state = %q, err = %v; want step_unclaimed", state.State, err)
	}
	af := &concurrentClaimAF{afClient: client, claimStep: "P2"}
	d := &driver{af: af, plan: &plan, runStep: func(_ context.Context, _ agentflow.Step, attempt, _ string) error {
		writeAndRecordAnswer(t, client, dir, attempt, "expected\n")
		return nil
	}}
	_, err := d.resume(ctx, dir, planBytes, nil)
	want := `agentflow reports no eligible step while step work remains: reason_code "open_attempts" (step P2 has open attempt A2 (owner golem)); no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it`
	if err == nil || err.Error() != want || af.claimed != "A2" {
		t.Fatalf("resume err = %v, concurrent claim = %q\nwant error %s and claim A2", err, af.claimed, want)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agent", "proof-pack.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("proof-pack.json stat err = %v, want it never built", err)
	}
	events := readStepRunEvents(t, dir)
	if lastStepRunEvent(events, "A1").Event != "completed" || lastStepRunEvent(events, "A2").Event != "claimed" {
		t.Fatalf("events = %+v, want A1 completed and A2 still open", events)
	}
	state, err := agentflow.NewClient(runner, dir).NextAction(ctx)
	if err != nil || state.State != "validation_missing" || state.StepID == nil || *state.StepID != "P2" {
		t.Fatalf("after resume: state = %+v, err = %v; want validation_missing on P2", state, err)
	}
	// The refusal sends the user to -agentflow-status: it offers resume for
	// the open attempt (exit 2), as for any owned validation_missing attempt.
	var status bytes.Buffer
	statusErr := runAgentflowStatusWithRunner(ctx, &status, dir, false, runner)
	var exit *agentflowStatusExit
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 2 ||
		!strings.Contains(status.String(), "\nresume: settle missing command gates, then continue serially\n") {
		t.Fatalf("status = %v, want exit 2 offering to settle P2's missing gate\n%s", statusErr, status.String())
	}
}

// assertReviewRoundStoppedOnStepWork runs a same-plan -review-manifest round
// over dir and checks that it fails with wantLine on stderr before it records
// the review, calls the model, writes a proof or touches the step-runs ledger
// (#731 R1, R2).
func assertReviewRoundStoppedOnStepWork(t *testing.T, dir, wantLine string) {
	t.Helper()
	review := fixtureTaskFlags(dir)
	review.reviewManifest = writeNoFindingsReviewManifest(t, dir)
	stepRunsPath := filepath.Join(dir, ".agent", "step-runs.jsonl")
	before, err := os.ReadFile(stepRunsPath)
	if err != nil {
		t.Fatal(err)
	}
	caller := &recordingCaller{next: &scriptCaller{}}
	_, stderr, err := runFixtureTask(t, dir, caller, review)
	if !errors.Is(err, errAgentflowTaskFailed) || failureLine(stderr) != wantLine || len(caller.reqs) != 0 {
		t.Fatalf("review round err = %v, model requests = %d\nwant line %s\nstderr:\n%s", err, len(caller.reqs), wantLine, stderr)
	}
	if runs, err := os.ReadFile(filepath.Join(dir, ".agent", "review-runs.jsonl")); err == nil && len(runs) != 0 {
		t.Fatalf("review-runs.jsonl = %q, want the review unrecorded", runs)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agent", "proof-pack.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("proof-pack.json stat err = %v, want it never built", err)
	}
	if after, err := os.ReadFile(stepRunsPath); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("step-runs.jsonl changed during the review round (err %v)", err)
	}
}

// #731 F2: a run died with P1's attempt open (ClaimStep stands in for it), and
// a same-plan review round skips the execution-history refusal. next-step
// --explain stops the round before it records the review.
func TestAgentflowReviewRoundStopsOnOpenAttempt_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	_, client, _, _ := startFixtureExecution(t, dir)
	if attempt, err := client.ClaimStep(context.Background(), "P1"); err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	assertReviewRoundStoppedOnStepWork(t, dir, "agentflow task failed: agentflow reports open attempts and no eligible step; agentflow diagnostics: 1; "+stepWorkRepairText)
}

// #731: as above, with P2 depending on the open P1; AgentFlow reports
// dependencies_unmet, which takes precedence over open_attempts.
func TestAgentflowReviewRoundStopsOnUnmetDependency_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	addSecondStep(t, dir, "P1")
	_, client, _, _ := startFixtureExecution(t, dir)
	if attempt, err := client.ClaimStep(context.Background(), "P1"); err != nil || attempt != "A1" {
		t.Fatalf("claim = %q, %v; want A1", attempt, err)
	}
	assertReviewRoundStoppedOnStepWork(t, dir, "agentflow task failed: agentflow reports unmet step dependencies and no eligible step; agentflow diagnostics: 2; "+stepWorkRepairText)
}

// amendAfterExplainAF opens an amendment of P1 right after next-step --explain
// first reports steps_complete, standing in for a writer that acts between the
// serial loop and finish-run (#731 R4).
type amendAfterExplainAF struct {
	afClient
	amended string
}

func (a *amendAfterExplainAF) ExplainNextStep(ctx context.Context) (agentflow.NextStepExplanation, error) {
	next, err := a.afClient.ExplainNextStep(ctx)
	if err == nil && next.ReasonCode == agentflow.NextStepStepsComplete && a.amended == "" {
		amended, amendErr := a.AmendCompletedStep(ctx, "P1", "test: amendment opened after next-step")
		if amendErr != nil {
			return next, fmt.Errorf("amend P1: %w", amendErr)
		}
		a.amended = amended
	}
	return next, err
}

// #731 A4: steps_complete hands over to requireNoStepWork, which still refuses
// work opened after the loop. Here that is an amendment of P1. AgentFlow counts
// the receipt from P1's completed attempt A1 for the amendment's attempt,
// so it needs no new one and the state is validation_missing.
func TestAgentflowResumeGuardsAmendmentOpenedAfterExplain_RealCLI(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, "../../testdata/agentflow", dir)
	_, client, plan, planBytes := startFixtureExecution(t, dir)
	af := &amendAfterExplainAF{afClient: client}
	d := &driver{af: af, plan: &plan, runStep: func(_ context.Context, _ agentflow.Step, attempt, _ string) error {
		writeAndRecordAnswer(t, client, dir, attempt, "expected\n")
		return nil
	}}
	_, err := d.resume(context.Background(), dir, planBytes, nil)
	want := `agentflow still reports step work before finish-run: state "validation_missing" step "P1"; no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it`
	if err == nil || err.Error() != want || af.amended != "A2" {
		t.Fatalf("resume err = %v, amendment = %q\nwant error %s and amendment A2", err, af.amended, want)
	}
	if _, err := os.Stat(filepath.Join(dir, ".agent", "proof-pack.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("proof-pack.json stat err = %v, want it never built", err)
	}
}

// stageRetainedProof leaves dir as AgentFlow 1.0's non-strict finish-run left
// it over an open attempt: a drift report, a recorded run verification and a
// proof that verify-proof accepts. AgentFlow with kstruzzieri/agentflow#58
// refuses to build that proof but still verifies one, so it is built in a copy
// without the execution contract, where build-proof checks no execution
// ledger for completeness, and hashes the same ledger bytes as dir.
func stageRetainedProof(t *testing.T, runner agentflow.Runner, dir string) {
	t.Helper()
	ctx := context.Background()
	if out, errOut, exit, err := runner.Run(ctx, []string{"audit-drift", "--root", dir}, nil); err != nil || exit != 0 {
		t.Fatalf("audit-drift: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	// verify-run records its verdict either way: a warning before #58 (exit 0)
	// and a failure from #58 on (exit 1). Resume's settlement needs a recorded
	// run verification to reach proof_stale rather than run_unverified.
	if out, errOut, exit, err := runner.Run(ctx, []string{"verify-run", "--root", dir}, nil); err != nil || exit > 1 {
		t.Fatalf("verify-run: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	if runs, err := os.ReadFile(filepath.Join(dir, ".agent", "verification-runs.jsonl")); err != nil || !bytes.Contains(runs, []byte(`"scope": "run"`)) {
		t.Fatalf("verification runs = %s, err = %v; want a recorded run verification", runs, err)
	}
	scratch := t.TempDir()
	copyTree(t, dir, scratch)
	if err := os.Remove(filepath.Join(scratch, ".agent", "execution.contract.json")); err != nil {
		t.Fatal(err)
	}
	if out, errOut, exit, err := runner.Run(ctx, []string{"build-proof", "--root", scratch}, nil); err != nil || exit != 0 {
		t.Fatalf("build-proof without the execution contract: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
	proof, err := os.ReadFile(filepath.Join(scratch, ".agent", "proof-pack.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".agent", "proof-pack.json"), proof, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, errOut, exit, err := runner.Run(ctx, []string{"verify-proof", "--root", dir}, nil); err != nil || exit != 0 {
		t.Fatalf("retained proof verification: exit=%d err=%v stdout=%s stderr=%s", exit, err, out, errOut)
	}
}

// #689: a proof already invalid at entry must be preserved even when
// next-action hides it behind unfinished step work.
func TestAgentflowResumePreservesAlreadyStaleProof_RealCLI(t *testing.T) {
	for _, stale := range []string{"ledger changed", "core checksum changed"} {
		t.Run(stale, func(t *testing.T) {
			dir, runner, client, plan, planBytes := openSettlementAttempt(t, nil, "expected\n")
			ctx := context.Background()
			stageRetainedProof(t, runner, dir)
			if stale == "ledger changed" {
				path := filepath.Join(dir, ".agent", "step-runs.jsonl")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				path := filepath.Join(dir, ".agent", "proof-pack.json")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var proof map[string]any
				if err := json.Unmarshal(data, &proof); err != nil {
					t.Fatal(err)
				}
				proof["core_sha256"] = strings.Repeat("0", 64)
				data, err = json.Marshal(proof)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, exit, err := runner.Run(ctx, []string{"verify-proof", "--root", dir}, nil); err != nil || exit != 1 {
				t.Fatalf("stale proof verification: exit=%d err=%v, want exit 1", exit, err)
			}
			if state, err := client.NextAction(ctx); err != nil || state.State != "validation_missing" {
				t.Fatalf("staged state=%q err=%v, want hidden stale proof", state.State, err)
			}
			before := snapshotSmokeAgentTree(t, dir)
			d := &driver{af: client, plan: &plan, runStep: func(context.Context, agentflow.Step, string, string) error {
				t.Fatal("resume ran the model over an already stale proof")
				return nil
			}}
			if _, err := d.resume(ctx, dir, planBytes, nil); err == nil || !strings.Contains(err.Error(), "verify existing proof before resume") {
				t.Errorf("resume err=%v, want refusal before mutation", err)
			}
			if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
				t.Error("resume changed .agent while preserving an already stale proof")
			}
		})
	}
}

func TestAgentflowResumeProofDisposition_RealCLI(t *testing.T) {
	const newerSchema = `{"schema_version":"99.0.0"}`
	// The refusal's Error() keeps AgentFlow's words; the status line is
	// golem's (#917).
	const proofRefusal = "\nresume: blocked: the existing proof .agent/proof-pack.json did not verify before resume: agentflow verify-proof exited 1; no recovery work was performed; inspect .agent/proof-pack.json and move it out of the workspace before retrying -agentflow-resume\n"
	for _, test := range []struct {
		name, answer string
		failGate     bool
		proof        string // replaces the staged proof when set
		models       int
		retryModels  int
		wantErr      string // in resume's Error()
		wantStatus   string // in the human status
	}{
		{name: "settlement replaces stale", answer: "expected\n"},
		{name: "serial loop replaces stale", answer: "wrong\n", failGate: true, models: 1},
		{name: "settlement preserves newer schema", answer: "expected\n", proof: newerSchema,
			wantErr: "verify existing proof before resume", wantStatus: proofRefusal},
		{name: "serial loop preserves newer schema", answer: "wrong\n", failGate: true, proof: newerSchema, retryModels: 1,
			wantErr: "verify existing proof before resume", wantStatus: proofRefusal},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir, runner, client, plan, planBytes := openSettlementAttempt(t, nil, test.answer)
			ctx := context.Background()
			if test.failGate {
				gates, err := agentflow.ExtractCommandGates(plan.Steps[0])
				if err != nil || len(gates) != 1 {
					t.Fatalf("gates = %+v, err = %v; want the fixture's one gate", gates, err)
				}
				var gateErr *agentflow.CommandError
				if err := client.RunGate(ctx, "P1", "A1", gates[0].Label, gates[0].Argv); !errors.As(err, &gateErr) || gateErr.Exit != 1 {
					t.Fatalf("gate = %v, want exit 1", err)
				}
			}
			stageRetainedProof(t, runner, dir)
			proofPath := filepath.Join(dir, ".agent", "proof-pack.json")
			if test.proof != "" {
				if err := os.WriteFile(proofPath, []byte(test.proof), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			old, err := os.ReadFile(proofPath)
			if err != nil {
				t.Fatal(err)
			}
			if state, err := client.NextAction(ctx); err != nil || state.State != "validation_missing" {
				t.Fatalf("staged state = %q, err = %v; want the proof hidden behind validation_missing", state.State, err)
			}
			before := snapshotSmokeAgentTree(t, dir)
			if test.wantErr != "" {
				for _, jsonOutput := range []bool{false, true} {
					var status bytes.Buffer
					var exit *agentflowStatusExit
					err := runAgentflowStatusWithRunner(ctx, &status, dir, jsonOutput, runner)
					if !errors.As(err, &exit) || exit.ExitCode() != 3 {
						t.Fatalf("status err=%v, want blocked exit 3\n%s", err, status.String())
					}
					if !jsonOutput && !strings.Contains(status.String(), test.wantStatus) {
						t.Fatalf("status omitted proof refusal: %s", status.String())
					}
				}
			}

			models := 0
			d := &driver{af: client, plan: &plan, runStep: func(ctx context.Context, step agentflow.Step, attempt, _ string) error {
				models++
				writeAndRecordAnswer(t, client, dir, attempt, "expected\n")
				return nil
			}}
			final, err := d.resume(ctx, dir, planBytes, nil)
			if models != test.models {
				t.Fatalf("model runs = %d, want %d", models, test.models)
			}
			after, readErr := os.ReadFile(proofPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("resume err = %v\nwant %s", err, test.wantErr)
				}
				if after := snapshotSmokeAgentTree(t, dir); !reflect.DeepEqual(after, before) {
					t.Fatal("status or resume changed .agent before rejecting the existing proof")
				}
				if !bytes.Equal(after, old) {
					t.Fatalf("proof-pack.json changed to %q, want the staged bytes preserved", after)
				}
				// The documented way on: move the preserved proof out of the
				// workspace. Resume then settles or retries the pending step
				// and builds a new proof.
				kept := filepath.Join(t.TempDir(), "proof-pack.json")
				if err := os.Rename(proofPath, kept); err != nil {
					t.Fatal(err)
				}
				if final, err := d.resume(ctx, dir, planBytes, nil); err != nil || final.State != "complete" {
					t.Fatalf("resume after moving the proof out: state = %q, err = %v; want complete", final.State, err)
				}
				if models != test.retryModels {
					t.Fatalf("model runs after moving proof = %d, want %d", models, test.retryModels)
				}
				if moved, err := os.ReadFile(kept); err != nil || !bytes.Equal(moved, old) {
					t.Fatalf("moved proof = %q, err = %v; want the staged bytes", moved, err)
				}
				if out, errOut, exitCode, err := runner.Run(ctx, []string{"verify-proof", "--root", dir}, nil); err != nil || exitCode != 0 {
					t.Fatalf("verify-proof after rebuild: exit=%d err=%v stdout=%s stderr=%s", exitCode, err, out, errOut)
				}
				return
			}
			if err != nil || final.State != "complete" {
				t.Fatalf("resume state = %q, err = %v; want complete", final.State, err)
			}
			if bytes.Equal(after, old) {
				t.Fatal("proof-pack.json is the staged proof, want a replacement")
			}
			if out, errOut, exitCode, err := runner.Run(ctx, []string{"verify-proof", "--root", dir}, nil); err != nil || exitCode != 0 {
				t.Fatalf("verify-proof: exit=%d err=%v stdout=%s stderr=%s", exitCode, err, out, errOut)
			}
			if state, err := agentflow.NewClient(runner, dir).NextAction(ctx); err != nil || state.State != "complete" {
				t.Fatalf("after resume: state = %q, err = %v; want complete", state.State, err)
			}
		})
	}
}
