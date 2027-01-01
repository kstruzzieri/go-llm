package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
)

// fakeAgentflowOnPath is defined in agentflow_driver_test.go.

func writeAgentFile(t *testing.T, root, name, body string) {
	t.Helper()
	dir := filepath.Join(root, ".agent")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	v1Lock     = `{"schema_version":"1.0.0","objective":"x","steps":[{"id":"S1"}],"locked":true}`
	v1Contract = `{"schema_version":"1.0.0","plan":".agent/plan.lock.json"}`
	v1Row      = `{"schema_version":"1.0.0","step_id":"S1"}`
	v0Row      = `{"schema_version":"0.3.0","step_id":"S1"}`
)

// nestedRow is a well-formed schema 1.0.0 row whose "x" nests arrays depth
// deep, so only the depth can make it unreadable.
func nestedRow(depth int) string {
	return `{"schema_version":"1.0.0","x":` + strings.Repeat("[", depth) + strings.Repeat("]", depth) + "}"
}

var stateLedgers = []string{"step-runs.jsonl", "command-receipts.jsonl", "file-receipts.jsonl", "verification-runs.jsonl"}

// TestCheckAgentflowStateMajor is U5's table: every retained artifact AgentFlow
// 1.0 version-checks on read, each row independent, plus the trees that pass.
func TestCheckAgentflowStateMajor(t *testing.T) {
	type file struct{ name, body string }
	cases := []struct {
		name  string
		files []file
		dirs  []string // created as directories, so reading them fails
		want  string   // "" means the guard passes
	}{
		{name: "absent .agent"},
		{name: "1.x tree with ledger rows", files: []file{
			{"plan.lock.json", v1Lock}, {"execution.contract.json", v1Contract},
			{"step-runs.jsonl", v1Row + "\r\n  \t\r\n" + v1Row}, {"command-receipts.jsonl", v1Row + "\n"}, // CRLF, whitespace-only line, no final newline
			{"file-receipts.jsonl", v1Row + "\n"}, {"verification-runs.jsonl", v1Row + "\n"},
		}},
		{name: "empty ledgers", files: []file{
			{"plan.lock.json", v1Lock}, {"execution.contract.json", v1Contract},
			{"step-runs.jsonl", ""}, {"command-receipts.jsonl", ""}, {"file-receipts.jsonl", ""}, {"verification-runs.jsonl", ""},
		}},
		{name: "goal handoff: locked 1.x plan, no execution", files: []file{{"plan.lock.json", v1Lock}}},
		{name: "0.x plan lock", files: []file{{"plan.lock.json", `{"schema_version":"0.3.0","locked":true}`}},
			want: `.agent/plan.lock.json schema_version "0.3.0"`},
		{name: "0.x pristine scaffold", files: []file{{"plan.lock.json", `{"schema_version":"0.3.0","objective":"","steps":[],"locked":false}`}},
			want: `.agent/plan.lock.json schema_version "0.3.0"`},
		{name: "0.x execution contract", files: []file{{"plan.lock.json", v1Lock}, {"execution.contract.json", `{"schema_version":"0.3.0"}`}},
			want: `.agent/execution.contract.json schema_version "0.3.0"`},
		{name: "2.x execution contract", files: []file{{"execution.contract.json", `{"schema_version":"2.0.0"}`}},
			want: `.agent/execution.contract.json schema_version "2.0.0"`},
		{name: "malformed plan schema", files: []file{{"plan.lock.json", `{"schema_version":"1.x"}`}},
			want: `.agent/plan.lock.json schema_version "1.x"`},
		{name: "plan lock not JSON", files: []file{{"plan.lock.json", `{not json`}},
			want: ".agent/plan.lock.json unreadable"},
		{name: "contract without schema_version", files: []file{{"execution.contract.json", `{}`}},
			want: ".agent/execution.contract.json unreadable"},
		{name: "empty execution contract", files: []file{{"plan.lock.json", v1Lock}, {"execution.contract.json", ""}},
			want: ".agent/execution.contract.json unreadable"},
		{name: "plan lock is a directory", dirs: []string{"plan.lock.json"},
			want: ".agent/plan.lock.json unreadable"},
		{name: "malformed ledger row", files: []file{{"step-runs.jsonl", "{\n"}},
			want: ".agent/step-runs.jsonl:1 unreadable"},
		// AgentFlow is Python: it persists an unknown non-finite number as
		// NaN/Infinity, which encoding/json rejects. A real 1.0 tree is not
		// "unreadable" for that (#612, found by the real-CLI guard check).
		{name: "1.x lock with Python non-finite constants", files: []file{
			{"plan.lock.json", `{"schema_version":"1.0.0","a":Infinity,"b":-Infinity,"c":NaN}`},
			{"step-runs.jsonl", `{"schema_version":"1.0.0","step_id":"S1","x":NaN}` + "\n"},
		}},
		{name: "0.x lock with Python non-finite constants names the version", files: []file{{"plan.lock.json", `{"schema_version":"0.3.0","future":Infinity}`}},
			want: `.agent/plan.lock.json schema_version "0.3.0"`},
		{name: "duplicate schema_version: last wins (ok)", files: []file{{"plan.lock.json", `{"schema_version":"0.3.0","schema_version":"1.0.0"}`}}},
		{name: "duplicate schema_version: last wins (refused)", files: []file{{"plan.lock.json", `{"schema_version":"1.0.0","schema_version":"0.3.0"}`}},
			want: `.agent/plan.lock.json schema_version "0.3.0"`},
		{name: "numeric schema_version", files: []file{{"plan.lock.json", `{"schema_version":1}`}},
			want: ".agent/plan.lock.json unreadable"},
		{name: "null schema_version", files: []file{{"plan.lock.json", `{"schema_version":null}`}},
			want: ".agent/plan.lock.json unreadable"},
		{name: "top-level array", files: []file{{"plan.lock.json", `[]`}},
			want: ".agent/plan.lock.json unreadable"},
		// One deeply nested row is refused like encoding/json did, not a fatal
		// stack overflow before any AgentFlow call (#612).
		{name: "ledger row nested past the limit", files: []file{{"step-runs.jsonl", nestedRow(10001) + "\n"}},
			want: ".agent/step-runs.jsonl:1 unreadable"},
		{name: "plan lock nested past the limit", files: []file{{"plan.lock.json", nestedRow(10001)}},
			want: ".agent/plan.lock.json unreadable"},
		{name: "ledger row nested well past Python's limit but bounded", files: []file{{"step-runs.jsonl", nestedRow(2000) + "\n"}}},
	}
	for _, ledger := range stateLedgers {
		cases = append(cases, struct {
			name  string
			files []file
			dirs  []string
			want  string
		}{
			name:  "0.x row 3 in " + ledger,
			files: []file{{"plan.lock.json", v1Lock}, {"execution.contract.json", v1Contract}, {ledger, v1Row + "\n\n" + v0Row + "\n"}},
			want:  ".agent/" + ledger + `:3 schema_version "0.3.0"`,
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, f := range tc.files {
				writeAgentFile(t, root, f.name, f.body)
			}
			for _, d := range tc.dirs {
				if err := os.MkdirAll(filepath.Join(root, ".agent", d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			err := checkAgentflowStateMajor(root)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("guard refused a supported tree: %v", err)
				}
				return
			}
			want := "this workspace holds incompatible AgentFlow state (" + tc.want + "); finish that run, or build its proof, with the AgentFlow version that wrote it, then move .agent/ aside before starting an AgentFlow 1.x run"
			if err == nil || err.Error() != want {
				t.Fatalf("err = %v\nwant %s", err, want)
			}
		})
	}
}

// The guard runs before any AgentFlow call on fresh -plan and resume, and
// leaves .agent/ byte-identical.
func TestRunAgentflowTask_RefusesZeroXStateBeforeAgentflow(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "resume"}[resume], func(t *testing.T) {
			root := t.TempDir()
			writeAgentFile(t, root, "plan.lock.json", v1Lock)
			writeAgentFile(t, root, "execution.contract.json", `{"schema_version":"0.3.0"}`)
			before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
			calls := fakeAgentflowOnPath(t, "1.2.0")
			planBytes, err := json.Marshal(agentflow.Compile(validTraceableIR()))
			if err != nil {
				t.Fatal(err)
			}
			planPath := filepath.Join(t.TempDir(), "plan.json")
			if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
			var stdout, stderr bytes.Buffer
			err = runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
				planPath: planPath, approveEdits: true, approveGates: true, agentflowResume: resume,
			}, root)
			if err == nil || !strings.Contains(err.Error(), `incompatible AgentFlow state (.agent/execution.contract.json schema_version "0.3.0")`) {
				t.Fatalf("err = %v", err)
			}
			if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
				got, _ := os.ReadFile(calls)
				t.Fatalf("AgentFlow ran before the guard: %q", got)
			}
			if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
				t.Fatal("guard refusal changed .agent/")
			}
		})
	}
}

// A 0.x LOCKED plan gets the upgrade guidance, not the "already locked; reset
// the run" advice: AgentFlow has no reset command and 1.0 cannot touch 0.x state.
func TestRunAgentflowAuthor_ZeroXLockedPlanGetsUpgradeGuidance(t *testing.T) {
	root := t.TempDir()
	writeAgentFile(t, root, "plan.lock.json", `{"schema_version":"0.3.0","objective":"x","steps":[{"id":"S1"}],"locked":true}`)
	before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
	caller := &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}
	sess := newTestSession(t, caller, root)
	client := &stubLocker{}
	err := runAgentflowAuthorWithClient(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, sess, flags{goal: "x", goalSet: true}, root, client, nil)
	if err == nil || !strings.Contains(err.Error(), `incompatible AgentFlow state (.agent/plan.lock.json schema_version "0.3.0")`) {
		t.Fatalf("err = %v", err)
	}
	if client.probes != 0 || caller.i != 0 || client.inits != 0 {
		t.Fatalf("guard refusal reached probe=%d model=%d init=%d", client.probes, caller.i, client.inits)
	}
	if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
		t.Fatal("guard refusal changed .agent/")
	}
}

// -goal refuses a 0.x pristine scaffold before probing or calling the model.
func TestRunAgentflowAuthor_RefusesZeroXScaffoldBeforeProbe(t *testing.T) {
	root := t.TempDir()
	writeAgentFile(t, root, "plan.lock.json", `{"schema_version":"0.3.0","objective":"","steps":[],"locked":false}`)
	before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
	// One queued response: scriptCaller only advances i when it pops one, so an
	// empty caller would read 0 even after a model call.
	caller := &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}
	sess := newTestSession(t, caller, root)
	client := &stubLocker{}
	err := runAgentflowAuthorWithClient(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, sess, flags{goal: "x", goalSet: true}, root, client, nil)
	if err == nil || !strings.Contains(err.Error(), `incompatible AgentFlow state (.agent/plan.lock.json schema_version "0.3.0")`) {
		t.Fatalf("err = %v", err)
	}
	if client.probes != 0 || caller.i != 0 || client.inits != 0 {
		t.Fatalf("guard refusal reached probe=%d model=%d init=%d", client.probes, caller.i, client.inits)
	}
	if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
		t.Fatal("guard refusal changed .agent/")
	}
}

// pristineScaffoldLock is the unlocked plan.lock.json AgentFlow 1.0's init
// writes (artifacts.py initial_files); writePristineScaffold adds the rest of
// that file list. None of it is execution history (#643 F3).
const pristineScaffoldLock = `{"allowed_files":[],"blocked_files":[],"evidence_ids":[],"invariants":[],"locked":false,"locked_at":null,"non_goals":[],"objective":"","risk_level":"low","rollback_plan":"","schema_version":"1.0.0","scope":[],"steps":[],"validation_gates":[]}`

func writePristineScaffold(t *testing.T, root string) {
	t.Helper()
	writeAgentFile(t, root, "plan.lock.json", pristineScaffoldLock)
	writeAgentFile(t, root, "drift-report.json", `{"status":"not_run"}`)
	writeAgentFile(t, root, "proof-pack.md", "# Proof Pack\n")
	writeAgentFile(t, root, "assumptions.json", `{"assumptions":[],"schema_version":"0.2.0"}`)
	for _, name := range []string{"amendments.jsonl", "capability-receipts.jsonl", "context-receipts.jsonl", "evidence.jsonl", "failures.jsonl", "review-runs.jsonl", "runtime-snapshots.jsonl"} {
		writeAgentFile(t, root, name, "")
	}
}

// TestAgentflowExecutionHistory pins #643 S1: AgentFlow's canonical execution
// artifacts are history; the scaffold, a locked plan, the workflow contract,
// evidence, and empty or blank-only ledgers are not.
func TestAgentflowExecutionHistory(t *testing.T) {
	type file struct{ name, body string }
	for _, tt := range []struct {
		name     string
		scaffold bool
		files    []file
		want     string
	}{
		{name: "no .agent"},
		{name: "pristine scaffold", scaffold: true},
		{name: "goal handoff", files: []file{{"plan.lock.json", v1Lock}, {"workflow.contract.json", `{"workflow_profile":"standard"}`}, {"evidence.jsonl", ""}}},
		{name: "empty ledgers", files: []file{{"step-runs.jsonl", ""}, {"command-receipts.jsonl", ""}, {"file-receipts.jsonl", ""}, {"verification-runs.jsonl", ""}}},
		{name: "blank-only ledgers", files: []file{{"step-runs.jsonl", "\n \n\r\n"}, {"command-receipts.jsonl", "\n"}, {"file-receipts.jsonl", " "}, {"verification-runs.jsonl", "\r\n"}}},
		{name: "contract only", files: []file{{"execution.contract.json", v1Contract}}, want: ".agent/execution.contract.json"},
		{name: "step runs", files: []file{{"step-runs.jsonl", v1Row + "\n"}}, want: ".agent/step-runs.jsonl has 1 entries"},
		{name: "command receipts", files: []file{{"command-receipts.jsonl", v1Row + "\n"}}, want: ".agent/command-receipts.jsonl has 1 entries"},
		{name: "file receipts", files: []file{{"file-receipts.jsonl", v1Row + "\n"}}, want: ".agent/file-receipts.jsonl has 1 entries"},
		{name: "verification runs", files: []file{{"verification-runs.jsonl", v1Row + "\n"}}, want: ".agent/verification-runs.jsonl has 1 entries"},
		{name: "count skips blanks, CRLF and no final newline", files: []file{{"step-runs.jsonl", v1Row + "\r\n\n" + v1Row + "\n \n" + v1Row}}, want: ".agent/step-runs.jsonl has 3 entries"},
		{name: "contract before ledgers", files: []file{{"step-runs.jsonl", v1Row + "\n"}, {"execution.contract.json", v1Contract}}, want: ".agent/execution.contract.json"},
		{name: "first ledger in order", files: []file{{"verification-runs.jsonl", v1Row + "\n"}, {"command-receipts.jsonl", v1Row + "\n" + v1Row + "\n"}}, want: ".agent/command-receipts.jsonl has 2 entries"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.scaffold {
				writePristineScaffold(t, root)
			}
			for _, f := range tt.files {
				writeAgentFile(t, root, f.name, f.body)
			}
			got, err := agentflowExecutionHistory(root)
			if err != nil || got != tt.want {
				t.Fatalf("agentflowExecutionHistory = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// runFreshTaskOverFixture runs task mode against root with a fake AgentFlow on
// PATH and returns the error and the fake's call log path.
func runFreshTaskOverFixture(t *testing.T, root string, f flags) (calls string, err error) {
	t.Helper()
	calls = fakeAgentflowOnPath(t, "1.2.0")
	if f.planPath == "" {
		planBytes, err := json.Marshal(agentflow.Compile(validTraceableIR()))
		if err != nil {
			t.Fatal(err)
		}
		f.planPath = filepath.Join(t.TempDir(), "plan.json")
		if err := os.WriteFile(f.planPath, planBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.approveEdits, f.approveGates = true, true
	sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
	var stdout, stderr bytes.Buffer
	return calls, runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, f, root)
}

// #643 T2: a fresh -plan refuses retained execution history before any
// AgentFlow call and leaves .agent/ byte-identical; R5's incompatible-state
// refusal keeps precedence; a missing .agent/ and the pristine scaffold still
// reach AgentFlow.
func TestRunAgentflowTask_FreshPlanRefusesExecutionHistory(t *testing.T) {
	const r5 = "this workspace holds incompatible AgentFlow state (%s unreadable); finish that run, or build its proof, with the AgentFlow version that wrote it, then move .agent/ aside before starting an AgentFlow 1.x run"
	const history = "refusing a fresh -plan run: .agent/ holds AgentFlow execution history (%s); run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over"
	type file struct{ name, body string }
	for _, tt := range []struct {
		name     string
		scaffold bool
		files    []file
		dirs     []string
		want     string // "" means the run must reach AgentFlow
	}{
		{name: "history: contract", files: []file{{"plan.lock.json", v1Lock}, {"execution.contract.json", v1Contract}},
			want: fmt.Sprintf(history, ".agent/execution.contract.json")},
		{name: "history: step runs", files: []file{{"plan.lock.json", v1Lock}, {"step-runs.jsonl", v1Row + "\n"}},
			want: fmt.Sprintf(history, ".agent/step-runs.jsonl has 1 entries")},
		{name: "precedence: empty contract", files: []file{{"plan.lock.json", v1Lock}, {"execution.contract.json", ""}},
			want: fmt.Sprintf(r5, ".agent/execution.contract.json")},
		{name: "precedence: malformed row", files: []file{{"step-runs.jsonl", "{\n"}},
			want: fmt.Sprintf(r5, ".agent/step-runs.jsonl:1")},
		{name: "precedence: contract is a directory", dirs: []string{"execution.contract.json"},
			want: fmt.Sprintf(r5, ".agent/execution.contract.json")},
		{name: "proceeds: no .agent"},
		{name: "proceeds: pristine scaffold", scaffold: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.scaffold {
				writePristineScaffold(t, root)
			}
			for _, f := range tt.files {
				writeAgentFile(t, root, f.name, f.body)
			}
			for _, d := range tt.dirs {
				if err := os.MkdirAll(filepath.Join(root, ".agent", d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			var before map[string]auditFixtureEntry
			if tt.scaffold || len(tt.files)+len(tt.dirs) > 0 {
				before = snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
			}
			calls, err := runFreshTaskOverFixture(t, root, flags{})
			if tt.want == "" {
				if err != nil && strings.Contains(err.Error(), "execution history") {
					t.Fatalf("history guard refused a fresh workspace: %v", err)
				}
				if _, statErr := os.Stat(calls); statErr != nil {
					t.Fatalf("run never reached AgentFlow (err=%v)", err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err = %v\nwant %s", err, tt.want)
			}
			if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
				got, _ := os.ReadFile(calls)
				t.Fatalf("AgentFlow ran before the guard: %q", got)
			}
			if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
				t.Fatal("refusal changed .agent/")
			}
		})
	}
}

// #643 T3: the -goal handoff state (locked plan, materialized workflow
// contract, saved task brief, no execution contract) passes the handoff
// bindings and the history guard when run the way -goal's "execute
// separately" line prints it: -plan .agent/plan.lock.json with -task-brief
// and -workflow-handoff (agentflow_author.go, the lockedPath branch).
func TestRunAgentflowTask_HandoffStatePassesHistoryGuard(t *testing.T) {
	root := t.TempDir()
	plan := agentflow.Compile(validTraceableIR())
	brief := agentflow.TaskBriefFromPlan(plan, "feature")
	recommendation := defaultWorkflowRecommendation()
	handoffPath, err := saveApprovedWorkflowHandoff(root, plan, brief, recommendation)
	if err != nil {
		t.Fatal(err)
	}
	briefPath, err := saveApprovedTaskBrief(root, brief)
	if err != nil {
		t.Fatal(err)
	}
	contract, err := json.Marshal(recommendation.Contract)
	if err != nil {
		t.Fatal(err)
	}
	writeAgentFile(t, root, "workflow.contract.json", string(contract))
	planBytes, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var locked map[string]any
	if err := json.Unmarshal(planBytes, &locked); err != nil {
		t.Fatal(err)
	}
	locked["locked"] = true
	locked["locked_at"] = "2026-10-10T00:00:00+00:00"
	lockBytes, err := json.Marshal(locked)
	if err != nil {
		t.Fatal(err)
	}
	writeAgentFile(t, root, "plan.lock.json", string(lockBytes))
	writeAgentFile(t, root, "evidence.jsonl", "")

	calls, err := runFreshTaskOverFixture(t, root, flags{
		planPath: filepath.Join(root, ".agent", "plan.lock.json"), taskBriefPath: briefPath, workflowHandoffPath: handoffPath,
	})
	if err != nil && (strings.Contains(err.Error(), "execution history") || strings.Contains(err.Error(), "handoff") || strings.Contains(err.Error(), "task brief")) {
		t.Fatalf("handoff state was refused before AgentFlow: %v", err)
	}
	if _, statErr := os.Stat(calls); statErr != nil {
		t.Fatalf("handoff run never reached AgentFlow (err=%v)", err)
	}
}

// #643 T4: resume is the recovery path, so the fresh-run history guard must
// not refuse it.
func TestRunAgentflowTask_ResumeIsNotRefusedByHistoryGuard(t *testing.T) {
	root := t.TempDir()
	writeAgentFile(t, root, "plan.lock.json", v1Lock)
	writeAgentFile(t, root, "execution.contract.json", v1Contract)
	writeAgentFile(t, root, "step-runs.jsonl", v1Row+"\n")
	calls, err := runFreshTaskOverFixture(t, root, flags{agentflowResume: true})
	if err != nil && strings.Contains(err.Error(), "execution history") {
		t.Fatalf("resume was refused by the fresh-run guard: %v", err)
	}
	got, readErr := os.ReadFile(calls)
	if readErr != nil || !strings.Contains(string(got), "--version") {
		t.Fatalf("resume never reached the AgentFlow version probe: calls=%q err=%v runErr=%v", got, readErr, err)
	}
}

// #643 T5: -goal refuses retained execution history before any probe, model
// call or .agent/ write, whether the plan lock is absent or the pristine
// scaffold (both pass guardExistingPlan today). A locked plan without history
// keeps guardExistingPlan's own refusal.
func TestRunAgentflowAuthor_RefusesExecutionHistory(t *testing.T) {
	const history = "refusing to plan: .agent/ holds AgentFlow execution history (%s); run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over"
	for _, tt := range []struct {
		name     string
		scaffold bool
		lock     string
		ledger   [2]string // file, body
		want     string
	}{
		{name: "no lock, contract", ledger: [2]string{"execution.contract.json", v1Contract}, want: fmt.Sprintf(history, ".agent/execution.contract.json")},
		{name: "no lock, step runs", ledger: [2]string{"step-runs.jsonl", v1Row + "\n"}, want: fmt.Sprintf(history, ".agent/step-runs.jsonl has 1 entries")},
		{name: "scaffold, contract", scaffold: true, ledger: [2]string{"execution.contract.json", v1Contract}, want: fmt.Sprintf(history, ".agent/execution.contract.json")},
		{name: "scaffold, step runs", scaffold: true, ledger: [2]string{"step-runs.jsonl", v1Row + "\n"}, want: fmt.Sprintf(history, ".agent/step-runs.jsonl has 1 entries")},
		{name: "locked plan, history", lock: v1Lock, ledger: [2]string{"step-runs.jsonl", v1Row + "\n"}, want: fmt.Sprintf(history, ".agent/step-runs.jsonl has 1 entries")},
		{name: "0.x contract keeps R5", ledger: [2]string{"execution.contract.json", `{"schema_version":"0.3.0"}`}, want: "r5"},
		{name: "locked plan, no history", lock: v1Lock, want: "already locked"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.scaffold {
				writePristineScaffold(t, root)
			}
			if tt.lock != "" {
				writeAgentFile(t, root, "plan.lock.json", tt.lock)
			}
			if tt.ledger[0] != "" {
				writeAgentFile(t, root, tt.ledger[0], tt.ledger[1])
			}
			before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
			// One queued response: scriptCaller only advances i when it pops one.
			caller := &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}
			client := &stubLocker{}
			err := runAgentflowAuthorWithClient(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, newTestSession(t, caller, root), flags{goal: "x", goalSet: true}, root, client, nil)
			switch tt.want {
			case "already locked":
				if err == nil || !strings.Contains(err.Error(), "is already locked") {
					t.Fatalf("err = %v, want the locked-plan refusal", err)
				}
			case "r5":
				if err == nil || !strings.HasPrefix(err.Error(), `this workspace holds incompatible AgentFlow state (.agent/execution.contract.json schema_version "0.3.0")`) {
					t.Fatalf("err = %v, want R5's incompatible-state refusal", err)
				}
			default:
				if err == nil || err.Error() != tt.want {
					t.Fatalf("err = %v\nwant %s", err, tt.want)
				}
			}
			if client.probes+client.workflowProbes+client.recommendations+client.inits+client.locks+client.materializations != 0 || len(client.sequence) != 0 || caller.i != 0 {
				t.Fatalf("refusal reached AgentFlow or the model: client=%+v model=%d", client, caller.i)
			}
			if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
				t.Fatal("refusal changed .agent/")
			}
		})
	}
}

// #643 T7: on a case-insensitive filesystem an .AGENT directory is the same
// directory, so its history must be refused too (the #209 case-fold lesson).
func TestAgentflowExecutionHistory_CaseFoldedAgentDir(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "PROBE")); err != nil {
		t.Skip("case-sensitive filesystem")
	}
	if err := os.MkdirAll(filepath.Join(root, ".AGENT"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".AGENT", "execution.contract.json"), []byte(v1Contract), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := agentflowExecutionHistory(root); err != nil || got != ".agent/execution.contract.json" {
		t.Fatalf("agentflowExecutionHistory = %q, %v; want the case-folded contract", got, err)
	}
}

// #643 review exemption (Keith, 2026-10-10): the documented post-run review
// flow is a fresh -plan -review-manifest over the finished workspace (resume
// rejects review manifests). It may proceed over history only when the
// supplied plan canonically equals the locked plan, so the relock rewrites an
// identical plan; a different plan, or no manifest, is still refused.
func TestRunAgentflowTask_ReviewRoundOverSameLockedPlan(t *testing.T) {
	const history = "refusing a fresh -plan run: .agent/ holds AgentFlow execution history (.agent/execution.contract.json); run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over"
	const reviewHint = "; a -review-manifest round over this history needs the same plan as .agent/plan.lock.json"
	plan := agentflow.Compile(validTraceableIR())
	other := plan
	other.Objective = "a different plan"
	for _, tt := range []struct {
		name     string
		supplied agentflow.Plan
		manifest bool
		noLock   bool
		receipts string // command-receipts.jsonl body, if any
		stepRuns string // step-runs.jsonl body; "" means v1Row
		timeout  bool   // want the #642 A9 refusal for CR1 in root
		want     string // "" means the review round proceeds
	}{
		{name: "review over the same plan proceeds", supplied: plan, manifest: true},
		{name: "review refusal escapes attempt terminal controls", supplied: plan, manifest: true,
			receipts: strings.ReplaceAll(timeoutReceiptCR1, "A1", `A1\u001b[2J\nFORGED`),
			stepRuns: `{"schema_version":"1.0.0","step_id":"P1","attempt_id":"A1\u001b[2J\nFORGED","event":"cancelled"}`,
			want:     `refusing a -review-manifest round: attempt "A1\x1b[2J\nFORGED" has an event this Golem does not know ("cancelled")`},
		{name: "review refusal escapes attempt direction controls", supplied: plan, manifest: true,
			receipts: strings.ReplaceAll(timeoutReceiptCR1, "A1", `A1\u202eFORGED`),
			stepRuns: `{"schema_version":"1.0.0","step_id":"P1","attempt_id":"A1\u202eFORGED","event":"cancelled"}`,
			want:     `refusing a -review-manifest round: attempt "A1\u202eFORGED" has an event this Golem does not know ("cancelled")`},
		// #642 D8: this exception skips the history guard, so it must not
		// mutate a ledger that can never verify; an ordinary failed gate
		// receipt, or a timeout a later attempt can supersede, does not stop it.
		{name: "review over an unrecoverable timeout is refused", supplied: plan, manifest: true, receipts: timeoutReceiptCR1 + "\n", timeout: true},
		{name: "review over a recoverable timeout proceeds", supplied: plan, manifest: true, receipts: timeoutReceiptCR1 + "\n", stepRuns: blockedA1Rows},
		{name: "review over a timeout in an attempt closed twice is refused", supplied: plan, manifest: true, receipts: timeoutReceiptCR1 + "\n", timeout: true,
			stepRuns: blockedA1Rows + `{"schema_version":"1.0.0","step_id":"P1","attempt_id":"A1","event":"failed"}` + "\n"},
		{name: "review over an exit-1 receipt proceeds", supplied: plan, manifest: true, receipts: exitOneReceiptCR1 + "\n"},
		{name: "review over a different plan is refused", supplied: other, manifest: true, want: history + reviewHint},
		{name: "review with no locked plan is refused", supplied: plan, manifest: true, noLock: true, want: history + reviewHint},
		{name: "same plan without a review is refused", supplied: plan, want: history},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			planBytes, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			var locked map[string]any
			if err := json.Unmarshal(planBytes, &locked); err != nil {
				t.Fatal(err)
			}
			locked["locked"] = true
			locked["locked_at"] = "2026-10-10T00:00:00+00:00"
			lockBytes, err := json.Marshal(locked)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.noLock {
				writeAgentFile(t, root, "plan.lock.json", string(lockBytes))
			}
			writeAgentFile(t, root, "execution.contract.json", v1Contract)
			stepRuns := v1Row + "\n"
			if tt.stepRuns != "" {
				stepRuns = tt.stepRuns
			}
			writeAgentFile(t, root, "step-runs.jsonl", stepRuns)
			if tt.receipts != "" {
				writeAgentFile(t, root, "command-receipts.jsonl", tt.receipts)
			}
			before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
			want := tt.want
			if tt.timeout {
				want = "refusing a -review-manifest round: " + wantTimeoutReport(root, "CR1")
			}

			suppliedBytes, err := json.Marshal(tt.supplied)
			if err != nil {
				t.Fatal(err)
			}
			f := flags{planPath: filepath.Join(t.TempDir(), "plan.json")}
			if err := os.WriteFile(f.planPath, suppliedBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.manifest {
				f.reviewManifest = filepath.Join(t.TempDir(), "review-manifest.json")
				if err := os.WriteFile(f.reviewManifest, []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			calls, err := runFreshTaskOverFixture(t, root, f)
			if want != "" {
				if err == nil || err.Error() != want {
					t.Fatalf("err = %v\nwant %s", err, want)
				}
				if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
					t.Fatal("AgentFlow ran before the refusal")
				}
				if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
					t.Fatal("refusal changed .agent/")
				}
				return
			}
			if err != nil && strings.Contains(err.Error(), "execution history") {
				t.Fatalf("review round over the same plan was refused: %v", err)
			}
			if _, statErr := os.Stat(calls); statErr != nil {
				t.Fatalf("review round never reached AgentFlow (err=%v)", err)
			}
		})
	}

	// #679: a same-plan -review-manifest round over retained execution history
	// must verify the complete existing .agent/workflow.contract.json before
	// any AgentFlow mutation, refuse missing/malformed/mismatched contracts
	// fail-closed, skip rematerialization on match, and preserve
	// -workflow-handoff.
	t.Run("workflow contract preservation", func(t *testing.T) {
		baseRec := defaultWorkflowRecommendation()
		baseContractBytes, err := json.Marshal(baseRec.Contract)
		if err != nil {
			t.Fatal(err)
		}
		contractWith := func(mutate func(*agentflow.WorkflowContract)) string {
			c := baseRec.Contract
			c.RequiredCapabilities = append([]agentflow.WorkflowCapability(nil), c.RequiredCapabilities...)
			c.ValidationPolicy.RequiredGates = append([]string(nil), c.ValidationPolicy.RequiredGates...)
			mutate(&c)
			b, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}

		setupHistoryRoot := func(t *testing.T) (string, string, string) {
			t.Helper()
			root := t.TempDir()
			planBytes, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			var locked map[string]any
			if err := json.Unmarshal(planBytes, &locked); err != nil {
				t.Fatal(err)
			}
			locked["locked"] = true
			locked["locked_at"] = "2026-10-10T00:00:00+00:00"
			lockBytes, err := json.Marshal(locked)
			if err != nil {
				t.Fatal(err)
			}
			writeAgentFile(t, root, "plan.lock.json", string(lockBytes))
			writeAgentFile(t, root, "execution.contract.json", v1Contract)
			writeAgentFile(t, root, "step-runs.jsonl", v1Row+"\n")
			planPath := filepath.Join(t.TempDir(), "plan.json")
			if err := os.WriteFile(planPath, planBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			manifestPath := filepath.Join(t.TempDir(), "review-manifest.json")
			if err := os.WriteFile(manifestPath, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			return root, planPath, manifestPath
		}

		refusalCases := []struct {
			name        string
			contract    *string // nil means absent
			contractDir bool
			wantStderr  string
		}{
			{
				name:       "missing workflow contract is refused before mutation",
				wantStderr: "golem could not read the existing workflow contract .agent/workflow.contract.json before the -review-manifest round",
			},
			{
				name:        "directory workflow contract is refused before mutation",
				contractDir: true,
				wantStderr:  "golem could not read the existing workflow contract .agent/workflow.contract.json before the -review-manifest round",
			},
			{
				name:       "malformed JSON workflow contract is refused before mutation",
				contract:   new(`{not valid json`),
				wantStderr: "the existing workflow contract .agent/workflow.contract.json is malformed and cannot be preserved for this -review-manifest round",
			},
			{
				name:       "schema-incomplete workflow contract is refused before mutation",
				contract:   new(`{"schema_version":"0.1.0","workflow_profile":"medium-feature"}`),
				wantStderr: "the existing workflow contract .agent/workflow.contract.json is malformed and cannot be preserved for this -review-manifest round",
			},
			{
				name: "mismatched workflow profile is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.WorkflowProfile = "high-risk"
					c.ReviewDepth = "deep"
					c.ProofPolicy.RequireReviewRun = true
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
			{
				name: "same profile with mismatched proof_policy is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.ProofPolicy.RequireReviewRun = !c.ProofPolicy.RequireReviewRun
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
			{
				name: "same profile with mismatched hunk_attribution is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.ProofPolicy.HunkAttribution = "enforce"
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
			{
				name: "same profile with mismatched review_depth is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.ReviewDepth = "deep"
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
			{
				name: "same profile with mismatched required_capabilities is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.RequiredCapabilities = append(c.RequiredCapabilities, agentflow.WorkflowCapability{ID: "security-review", Required: true})
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
			{
				name: "same profile with mismatched validation_policy is refused before mutation",
				contract: new(contractWith(func(c *agentflow.WorkflowContract) {
					c.ValidationPolicy.RequiredGates = append(c.ValidationPolicy.RequiredGates, "security")
				})),
				wantStderr: "the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			},
		}

		for _, tc := range refusalCases {
			t.Run(tc.name, func(t *testing.T) {
				root, planPath, manifestPath := setupHistoryRoot(t)
				if tc.contractDir {
					if err := os.MkdirAll(filepath.Join(root, ".agent", "workflow.contract.json"), 0o700); err != nil {
						t.Fatal(err)
					}
				} else if tc.contract != nil {
					writeAgentFile(t, root, "workflow.contract.json", *tc.contract)
				}
				before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
				calls := fakeReviewAgentflowOnPath(t, baseRec)

				sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
				var stdout, stderr bytes.Buffer
				err := runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
					planPath: planPath, reviewManifest: manifestPath,
					approveEdits: true, approveGates: true,
				}, root)
				if !errors.Is(err, errAgentflowTaskFailed) {
					t.Fatalf("err = %v, want errAgentflowTaskFailed\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
				}
				if !strings.Contains(stderr.String(), tc.wantStderr) {
					t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
				}
				assertOnlyReadOnlyAgentflowCalls(t, calls, true)
				if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
					t.Fatal("refusal mutated .agent/")
				}
			})
		}

		t.Run("same-contract review round skips rematerialization and ingests review", func(t *testing.T) {
			root, planPath, manifestPath := setupHistoryRoot(t)
			writeAgentFile(t, root, "workflow.contract.json", string(baseContractBytes))
			calls := fakeReviewAgentflowOnPath(t, baseRec)

			sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
			var stdout, stderr bytes.Buffer
			err := runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
				planPath: planPath, reviewManifest: manifestPath,
				approveEdits: true, approveGates: true,
			}, root)
			if err != nil {
				t.Fatalf("err = %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "review RR-20261010T120000Z-643a643b") || !strings.Contains(stdout.String(), "proof pack:") {
				t.Fatalf("stdout did not record review and finish:\n%s", stdout.String())
			}
			cmds := recordedAgentflowSubcommands(t, calls)
			if !slices.Contains(cmds, "recommend-workflow") {
				t.Fatalf("expected read-only recommend-workflow call, got %v", cmds)
			}
			if slices.Contains(cmds, "workflow-contract") {
				t.Fatalf("review round rematerialized workflow contract: %v", cmds)
			}
			if !slices.Contains(cmds, "record-review") || !slices.Contains(cmds, "finish-run") {
				t.Fatalf("expected record-review and finish-run, got %v", cmds)
			}
			gotContract, err := os.ReadFile(filepath.Join(root, ".agent", "workflow.contract.json"))
			if err != nil || !bytes.Equal(gotContract, baseContractBytes) {
				t.Fatalf("workflow.contract.json changed: err=%v got=%q", err, gotContract)
			}
		})

		// The guard is for retained execution history only: a same-plan review
		// round over a locked plan that never executed has no finished work to
		// protect, so it still materializes the route and needs no contract.
		t.Run("same-plan review round without execution history still materializes the route", func(t *testing.T) {
			root, planPath, manifestPath := setupHistoryRoot(t)
			for _, name := range []string{"execution.contract.json", "step-runs.jsonl"} {
				if err := os.Remove(filepath.Join(root, ".agent", name)); err != nil {
					t.Fatal(err)
				}
			}
			calls := fakeReviewAgentflowOnPath(t, baseRec)

			sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
			var stdout, stderr bytes.Buffer
			err := runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
				planPath: planPath, reviewManifest: manifestPath,
				approveEdits: true, approveGates: true,
			}, root)
			if err != nil {
				t.Fatalf("err = %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			if cmds := recordedAgentflowSubcommands(t, calls); !slices.Contains(cmds, "workflow-contract") {
				t.Fatalf("review round without execution history did not materialize the route: %v", cmds)
			}
		})

		t.Run("workflow-handoff path preserved on review round", func(t *testing.T) {
			root, planPath, manifestPath := setupHistoryRoot(t)
			writeAgentFile(t, root, "workflow.contract.json", string(baseContractBytes))
			brief := agentflow.TaskBriefFromPlan(plan, "feature")
			briefPath, err := saveApprovedTaskBrief(root, brief)
			if err != nil {
				t.Fatal(err)
			}
			handoffPath, err := saveApprovedWorkflowHandoff(root, plan, brief, baseRec)
			if err != nil {
				t.Fatal(err)
			}
			calls := fakeReviewAgentflowOnPath(t, baseRec)

			sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
			var stdout, stderr bytes.Buffer
			err = runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
				planPath: planPath, reviewManifest: manifestPath,
				taskBriefPath: briefPath, workflowHandoffPath: handoffPath,
				approveEdits: true, approveGates: true,
			}, root)
			if err != nil {
				t.Fatalf("err = %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
			}
			cmds := recordedAgentflowSubcommands(t, calls)
			if slices.Contains(cmds, "recommend-workflow") || slices.Contains(cmds, "workflow-contract") {
				t.Fatalf("handoff review round must skip recommend-workflow and workflow-contract, got %v", cmds)
			}
			if !slices.Contains(cmds, "record-review") || !slices.Contains(cmds, "finish-run") {
				t.Fatalf("expected record-review and finish-run, got %v", cmds)
			}
		})

		t.Run("workflow-handoff still enforces stronger brief binding before any AgentFlow call", func(t *testing.T) {
			root, planPath, manifestPath := setupHistoryRoot(t)
			writeAgentFile(t, root, "workflow.contract.json", string(baseContractBytes))
			brief := agentflow.TaskBriefFromPlan(plan, "feature")
			handoffPath, err := saveApprovedWorkflowHandoff(root, plan, brief, baseRec)
			if err != nil {
				t.Fatal(err)
			}
			differentBrief := agentflow.TaskBriefFromPlan(plan, "bugfix")
			differentBriefPath, err := saveApprovedTaskBrief(root, differentBrief)
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))
			calls := fakeReviewAgentflowOnPath(t, baseRec)

			sess := &replSession{orch: agent.New(&scriptCaller{}, agent.ContextManager{})}
			var stdout, stderr bytes.Buffer
			err = runAgentflowTask(context.Background(), &stdout, &stderr, nil, sess, flags{
				planPath: planPath, reviewManifest: manifestPath,
				taskBriefPath: differentBriefPath, workflowHandoffPath: handoffPath,
				approveEdits: true, approveGates: true,
			}, root)
			if err == nil || !strings.Contains(err.Error(), "task brief does not match approved workflow handoff") {
				t.Fatalf("err = %v, want handoff brief mismatch", err)
			}
			if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) {
				got, _ := os.ReadFile(calls)
				t.Fatalf("AgentFlow ran before handoff refusal: %q", got)
			}
			if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
				t.Fatal("handoff refusal mutated .agent/")
			}
		})
	})
}

// fakeReviewAgentflowOnPath puts an AgentFlow 1.3.0 script first on PATH that
// satisfies all probes, returns rec for recommend-workflow, reports
// steps_complete for next-step, records a clean review for record-review, and
// finishes cleanly. Every invocation is appended to the returned call-log path.
func fakeReviewAgentflowOnPath(t *testing.T, rec agentflow.WorkflowRecommendation) string {
	t.Helper()
	recBytes, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	recPath := filepath.Join(dir, "recommend.json")
	if err := os.WriteFile(recPath, recBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "calls")
	helpText := "init init-execution lock-plan record-file-change run finish-step finish-run next-step next-action doctor status claim-step block-step recommend-workflow workflow-contract record-review amend-step --root --from-json --json --agent --step --attempt --path --gate --confirm-risk --stdin --selected-profile --reason --reason-code --finding --manifest --explain"
	reviewJSON := `{"review_run_id":"RR-20261010T120000Z-643a643b","gate_status":"pass","active_blocking":[],"amendment_ready":true,"findings":{"index":[]}}`
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + shellQuote(logPath) + "\n" +
		"if [ \"$1\" = --version ]; then printf 'agentflow 1.3.0\\n'; exit 0; fi\n" +
		"if [ \"$1\" = --help ] || [ \"$2\" = --help ]; then printf '%s\\n' " + shellQuote(helpText) + "; exit 0; fi\n" +
		"case \"$1\" in\n" +
		"  recommend-workflow) cat " + shellQuote(recPath) + "; exit 0 ;;\n" +
		"  next-step) printf '{\"diagnostics\":[],\"reason_code\":\"steps_complete\",\"step\":null}\\n'; exit 0 ;;\n" +
		"  record-review) printf '%s\\n' " + shellQuote(reviewJSON) + "; exit 0 ;;\n" +
		"  next-action) printf '{\"state\":\"run_unverified\"}\\n'; exit 0 ;;\n" +
		"  finish-run) printf '{\"ok\":true}\\n'; exit 0 ;;\n" +
		"  status) printf 'status ok\\n'; exit 0 ;;\n" +
		"  *) printf '{}\\n'; exit 0 ;;\n" +
		"esac\n"
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "agentflow"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func recordedAgentflowSubcommands(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read AgentFlow call log: %v", err)
	}
	var cmds []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) > 1 && fields[1] == "--help" {
			cmds = append(cmds, fields[0]+" --help")
			continue
		}
		cmds = append(cmds, fields[0])
	}
	return cmds
}

func assertOnlyReadOnlyAgentflowCalls(t *testing.T, logPath string, wantRecommend bool) {
	t.Helper()
	cmds := recordedAgentflowSubcommands(t, logPath)
	sawRecommend := false
	for _, cmd := range cmds {
		if cmd == "recommend-workflow" {
			sawRecommend = true
			continue
		}
		if cmd == "--version" || cmd == "--help" || strings.HasSuffix(cmd, " --help") ||
			cmd == "next-action" || cmd == "status" || cmd == "doctor" || cmd == "verify-proof" {
			continue
		}
		t.Fatalf("refusal executed mutating or unexpected AgentFlow command %q (all calls: %v)", cmd, cmds)
	}
	if wantRecommend && !sawRecommend {
		t.Fatalf("expected read-only recommend-workflow before refusal, got %v", cmds)
	}
}

func TestDriver_PreservesWorkflowContractOnReviewRound(t *testing.T) {
	baseRec := defaultWorkflowRecommendation()
	baseContractBytes, err := json.Marshal(baseRec.Contract)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("refuses mismatch before any mutating driver call including init and evidence", func(t *testing.T) {
		root := t.TempDir()
		different := baseRec.Contract
		different.ProofPolicy.RequireReviewRun = true
		b, err := json.Marshal(different)
		if err != nil {
			t.Fatal(err)
		}
		writeAgentFile(t, root, "workflow.contract.json", string(b))
		before := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent"))

		af := &fakeAF{recommendation: baseRec, review: reviewRun(false)}
		d := &driver{
			af: af, root: root, plan: reviewPlan(), planPath: "plan.json",
			reviewManifest: "review.json", preserveWorkflowContract: true,
			evidence: []agentflow.EvidenceEntry{{ID: "E1", Claim: "c", Source: "s"}},
			runStep:  func(context.Context, agentflow.Step, string, string) error { return nil },
		}
		if _, err := d.run(context.Background()); err == nil || !strings.Contains(err.Error(), "does not match existing .agent/workflow.contract.json") {
			t.Fatalf("err = %v", err)
		}
		wantSeq := []string{"probe", "probe-workflow", "recommend"}
		if !equalSeq(af.seq, wantSeq) {
			t.Fatalf("seq = %v, want %v", af.seq, wantSeq)
		}
		if after := snapshotAuditFixtureTree(t, filepath.Join(root, ".agent")); !reflect.DeepEqual(after, before) {
			t.Fatal("refusal mutated .agent/")
		}
	})

	t.Run("skips rematerialization when existing contract matches", func(t *testing.T) {
		root := t.TempDir()
		writeAgentFile(t, root, "workflow.contract.json", string(baseContractBytes))

		af := &fakeAF{recommendation: baseRec, review: reviewRun(false)}
		d := &driver{
			af: af, root: root, plan: reviewPlan(), planPath: "plan.json",
			reviewManifest: "review.json", preserveWorkflowContract: true,
			runStep: func(context.Context, agentflow.Step, string, string) error { return nil },
		}
		if _, err := d.run(context.Background()); err != nil {
			t.Fatalf("err = %v", err)
		}
		wantSeq := []string{
			"probe", "probe-workflow", "recommend", "probe-review",
			"init", "lock:plan.json", "init-exec", "doctor",
			"next-step", "record-review:review.json", "next-action", "finish-run",
		}
		if !equalSeq(af.seq, wantSeq) {
			t.Fatalf("seq = %v, want %v", af.seq, wantSeq)
		}
		if len(af.materializedRoutes) != 0 {
			t.Fatalf("materialized routes = %v, want none", af.materializedRoutes)
		}
	})

	t.Run("refuses empty root when preserving workflow contract", func(t *testing.T) {
		af := &fakeAF{recommendation: baseRec, review: reviewRun(false)}
		d := &driver{
			af: af, plan: reviewPlan(), planPath: "plan.json",
			reviewManifest: "review.json", preserveWorkflowContract: true,
			runStep: func(context.Context, agentflow.Step, string, string) error { return nil },
		}
		if _, err := d.run(context.Background()); err == nil || !strings.Contains(err.Error(), "read existing Agentflow workflow contract") {
			t.Fatalf("err = %v", err)
		}
		wantSeq := []string{"probe", "probe-workflow", "recommend"}
		if !equalSeq(af.seq, wantSeq) {
			t.Fatalf("seq = %v, want %v", af.seq, wantSeq)
		}
	})
}

// wantTimeoutReport is the #642 A9 report, written out so a test never derives
// its expectation from the code under test.
func wantTimeoutReport(root, id string) string {
	return "retained timeout receipt " + id + " in " + root + " cannot be superseded by a later attempt, so this root's ledger cannot pass AgentFlow run verification; preserve the complete .agent/ directory by archiving it outside the working tree, then initialize and validate a new run; do not delete individual receipts"
}

// Real AgentFlow 1.x receipt rows (execution_coverage.py reads decision and
// timed_out; schema_version keeps R5 quiet where it runs first). With no
// step-run ledger, CR1's attempt is unknown, so its timeout is unrecoverable.
const (
	timeoutReceiptCR1  = `{"schema_version":"1.0.0","id":"CR1","step_id":"P1","attempt_id":"A1","decision":"timeout","timed_out":true,"exit_code":null,"timeout_seconds":1}`
	exitOneReceiptCR1  = `{"schema_version":"1.0.0","id":"CR1","step_id":"P1","attempt_id":"A1","decision":"allowed","timed_out":false,"exit_code":1}`
	incompatibleLedger = "this workspace holds incompatible AgentFlow state (.agent/command-receipts.jsonl:1 unreadable); finish that run, or build its proof, with the AgentFlow version that wrote it, then move .agent/ aside before starting an AgentFlow 1.x run"
	// blockedA1Rows close CR1's attempt as blocked, so a later attempt can
	// supersede its timeout (agentflow#60).
	blockedA1Rows = `{"schema_version":"1.0.0","step_id":"P1","attempt_id":"A1","event":"claimed"}` + "\n" +
		`{"schema_version":"1.0.0","step_id":"P1","attempt_id":"A1","event":"blocked"}` + "\n"
)

// #642 A9: unrecoverableTimedOutReceipt applies AgentFlow's exact timeout
// predicate (decision == "timeout" or timed_out is True) to every ledger row,
// the way read_jsonl reads them, and reports a row's own id only when it is
// AgentFlow-style ASCII. No row here names an attempt the (absent) step-run
// ledger records, so every timeout is unrecoverable.
func TestUnrecoverableTimedOutReceipt(t *testing.T) {
	const line1, line2 = ".agent/command-receipts.jsonl:1", ".agent/command-receipts.jsonl:2"
	for _, tt := range []struct {
		name    string
		ledger  *string // nil: no .agent/ at all
		dir     bool    // command-receipts.jsonl is a directory
		want    string
		line    int // the receipt's physical line; 0: 1, or 2 for line2
		wantErr string
	}{
		{name: "no .agent"},
		{name: "empty file", ledger: new("")},
		{name: "allowed exit 1", ledger: new(`{"id":"CR1","decision":"allowed","timed_out":false,"exit_code":1}`)},
		{name: "decision only", ledger: new(`{"id":"CR1","decision":"timeout","timed_out":false}`), want: "CR1"},
		{name: "flag only", ledger: new(`{"id":"CR1","decision":"allowed","timed_out":true}`), want: "CR1"},
		{name: "string flag is not True", ledger: new(`{"id":"CR1","timed_out":"true"}`)},
		{name: "decision is case-sensitive", ledger: new(`{"id":"CR1","decision":"Timeout"}`)},
		{name: "duplicate decision: last wins", ledger: new(`{"id":"CR1","decision":"timeout","decision":"allowed"}`)},
		{name: "Python NaN", ledger: new(`{"id":"CR1","decision":"timeout","timeout_seconds":NaN}`), want: "CR1"},
		{name: "first timeout; blank and CRLF lines skipped", ledger: new(`{"id":"CR1","decision":"allowed"}` + "\r\n\n" + `{"id":"CR2","decision":"timeout"}` + "\n" + `{"id":"CR3","decision":"timeout"}`), want: "CR2", line: 3},
		{name: "numeric id falls back to the line", ledger: new("\n" + `{"id":7,"decision":"timeout"}`), want: line2},
		{name: "empty id falls back to the line", ledger: new(`{"id":"","decision":"timeout"}`), want: line1},
		{name: "missing id falls back to the line", ledger: new(`{"decision":"timeout"}`), want: line1},
		{name: "an earlier row's id is not carried over", ledger: new(`{"id":"CR1","decision":"allowed"}` + "\n" + `{"decision":"timeout"}` + "\n"), want: line2},
		{name: "keys are case-sensitive", ledger: new(`{"id":"CR1","Decision":"timeout","Timed_Out":true}`)},
		// AgentFlow's own id forms: CR<n> (receipts.py) and the aggregate.py
		// namespaced WT<source>-CR<n>.
		{name: "CR id is reported", ledger: new(`{"id":"CR12","decision":"timeout"}`), want: "CR12"},
		{name: "aggregated id is reported", ledger: new(`{"id":"WTw2-CR3","decision":"timeout"}`), want: "WTw2-CR3"},
		// A cloned repo can carry .agent/, so an id that would reach the
		// terminal raw, unbounded, or as ledger-chosen words falls back to the
		// line.
		{name: "id with spaces falls back to the line", ledger: new(`{"id":"CR1 run init-execution --force","decision":"timeout"}`), want: line1},
		{name: "Cyrillic homoglyph id falls back to the line", ledger: new(`{"id":"\u0421R1","decision":"timeout"}`), want: line1},
		{name: "combining-mark id falls back to the line", ledger: new(`{"id":"CR1\u0336","decision":"timeout"}`), want: line1},
		{name: "escape-sequence id falls back to the line", ledger: new(`{"id":"CR1\u001b[2J","decision":"timeout"}`), want: line1},
		{name: "carriage-return id falls back to the line", ledger: new(`{"id":"CR1\rCR9","decision":"timeout"}`), want: line1},
		{name: "bidi-override id falls back to the line", ledger: new(`{"id":"CR1\u202e9RC","decision":"timeout"}`), want: line1},
		{name: "129-character id falls back to the line", ledger: new(`{"id":"` + strings.Repeat("A", 129) + `","decision":"timeout"}`), want: line1},
		{name: "128-character id is reported", ledger: new(`{"id":"` + strings.Repeat("A", 128) + `","decision":"timeout"}`), want: strings.Repeat("A", 128)},
		{name: "numeric flag is not True", ledger: new(`{"id":"CR1","timed_out":1}`)},
		{name: "duplicate flag: last wins", ledger: new(`{"id":"CR1","timed_out":true,"timed_out":false}`)},
		{name: "top-level null", ledger: new("null"), wantErr: incompatibleLedger},
		{name: "top-level array", ledger: new("[]"), wantErr: incompatibleLedger},
		{name: "top-level true", ledger: new("true"), wantErr: incompatibleLedger},
		{name: "malformed row", ledger: new("{"), wantErr: incompatibleLedger},
		{name: "ledger is a directory", dir: true, wantErr: "(.agent/command-receipts.jsonl unreadable)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if tt.ledger != nil {
				writeAgentFile(t, root, "command-receipts.jsonl", *tt.ledger)
			}
			if tt.dir {
				if err := os.MkdirAll(filepath.Join(root, ".agent", "command-receipts.jsonl"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			got, line, err := unrecoverableTimedOutReceipt(root)
			wantLine := tt.line
			switch {
			case tt.want == "":
			case wantLine == 0 && tt.want == line2:
				wantLine = 2
			case wantLine == 0:
				wantLine = 1
			}
			switch {
			case tt.dir:
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
			case tt.wantErr != "":
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v\nwant %s", err, tt.wantErr)
				}
			default:
				if err != nil || got != tt.want || line != wantLine {
					t.Fatalf("unrecoverableTimedOutReceipt = %q, line %d, %v; want %q, line %d", got, line, err, tt.want, wantLine)
				}
			}
		})
	}
}

// AgentFlow 1.1 (agentflow#60, #70) verifies a timed-out receipt a later
// completed attempt supersedes and leads a closed or still-open attempt to its
// replacement, so only a receipt whose attempt completed, or that the step-run
// ledger does not record under the receipt's step, stays unrecoverable
// (execution_coverage.py _classify_timeout_receipt).
func TestUnrecoverableTimedOutReceiptClassifiesAttempts(t *testing.T) {
	row := func(step, attempt, event string) string {
		return `{"schema_version":"1.0.0","step_id":"` + step + `","attempt_id":"` + attempt + `","event":"` + event + `"}` + "\n"
	}
	cr := func(id, attempt string) string {
		return `{"schema_version":"1.0.0","id":"` + id + `","step_id":"P1","attempt_id":"` + attempt + `","decision":"timeout","timed_out":true}` + "\n"
	}
	for _, tt := range []struct {
		name, receipts, stepRuns string
		want, wantErr            string
	}{
		{name: "completed attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "completed"), want: "CR1"},
		{name: "blocked attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "blocked")},
		{name: "failed attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "failed")},
		{name: "abandoned attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "abandoned")},
		{name: "superseded by a later attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "blocked") + row("P1", "A2", "claimed") + row("P1", "A2", "completed")},
		{name: "open claimed attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed")},
		{name: "open amendment", receipts: cr("CR1", "A2"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "completed") + row("P1", "A2", "amendment_started")},
		{name: "open verified attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "verified")},
		{name: "open in_progress attempt", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "in_progress")},
		{name: "lease renewal is not the last event", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "completed") + row("P1", "A1", "lease_renewed"), want: "CR1"},
		{name: "attempt the ledger does not record", receipts: cr("CR1", "A9"), stepRuns: row("P1", "A1", "claimed"), want: "CR1"},
		{name: "attempt recorded under another step", receipts: cr("CR1", "A1"), stepRuns: row("P2", "A1", "claimed") + row("P2", "A1", "blocked"), want: "CR1"},
		// execution_coverage.py _ledger_attempts: an attempt id two steps name,
		// or one closed twice (possible before agentflow#61), is inconsistent.
		{name: "attempt also recorded under another step", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P2", "A1", "claimed") + row("P1", "A1", "blocked"), want: "CR1"},
		{name: "attempt closed twice", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "blocked") + row("P1", "A1", "failed"), want: "CR1"},
		{name: "first unrecoverable after a recoverable one", receipts: cr("CR1", "A1") + cr("CR2", "A2"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "blocked") + row("P1", "A2", "claimed") + row("P1", "A2", "completed"), want: "CR2"},
		{name: "unknown event fails closed", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", "cancelled"), wantErr: `attempt "A1" has an event this Golem does not know ("cancelled")`},
		{name: "unknown event is escaped", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + row("P1", "A1", `x\u001b[2J`), wantErr: `attempt "A1" has an event this Golem does not know ("x\x1b[2J")`},
		{name: "malformed step-run row", receipts: cr("CR1", "A1"), stepRuns: row("P1", "A1", "claimed") + "{\n", wantErr: "this workspace holds incompatible AgentFlow state (.agent/step-runs.jsonl:2 unreadable); finish that run, or build its proof, with the AgentFlow version that wrote it, then move .agent/ aside before starting an AgentFlow 1.x run"},
		{name: "no timeout leaves the step-run ledger unread", receipts: exitOneReceiptCR1 + "\n", stepRuns: "{\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			writeAgentFile(t, root, "command-receipts.jsonl", tt.receipts)
			writeAgentFile(t, root, "step-runs.jsonl", tt.stepRuns)
			got, _, err := unrecoverableTimedOutReceipt(root)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v\nwant %s", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("unrecoverableTimedOutReceipt = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestRefuseUnrecoverableTimeout(t *testing.T) {
	root := t.TempDir()
	writeAgentFile(t, root, "command-receipts.jsonl", `{"id":"CR1","decision":"allowed"}`+"\r\n\n"+`{"id":"CR2","decision":"timeout"}`+"\n"+`{"id":"CR3","decision":"timeout"}`)
	err := refuseUnrecoverableTimeout(root)
	if err == nil || err.Error() != wantTimeoutReport(root, "CR2") {
		t.Fatalf("err = %v\nwant %s", err, wantTimeoutReport(root, "CR2"))
	}
	// #917: the human words name CR2's physical line, counting the CRLF row
	// and the blank line before it, never the id or root.
	if got, want := describeFailure(err).line(""), timeoutReceiptText(3); got != want {
		t.Fatalf("human = %q\nwant %q", got, want)
	}
	for name, receipts := range map[string]string{
		"exit-1 receipt":      exitOneReceiptCR1,
		"recoverable timeout": timeoutReceiptCR1,
	} {
		clean := t.TempDir()
		writeAgentFile(t, clean, "command-receipts.jsonl", receipts+"\n")
		writeAgentFile(t, clean, "step-runs.jsonl", blockedA1Rows)
		if err := refuseUnrecoverableTimeout(clean); err != nil {
			t.Fatalf("%s refused: %v", name, err)
		}
	}
}
