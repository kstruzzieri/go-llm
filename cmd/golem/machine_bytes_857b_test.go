package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/agentflow"
)

// These pins finish what machine_bytes_857_test.go started: the stdout a
// script reads from the AgentFlow, plan-approval and trust-rejection surfaces,
// frozen on the tree before #857's startup view moves any human text. Every
// expectation is a literal written from the output of the unmodified tree and
// read line by line. Only values a case first verifies are substituted (the
// resolved temp root and the two approved -goal brief and handoff file names);
// the trust digest is a literal. Each case runs twice with fresh roots, homes
// and servers and must give the same bytes both times.

// seen857b is what a case's check can inspect after the run.
type seen857b struct {
	root, state    string
	exit           int
	stdout, stderr string
}

// case857b is one pinned invocation. setup builds the fresh workspace and
// returns its resolved root and the arguments; check proves the case reached
// its intended stage (and returns the substitutions it verified) before any
// byte is compared.
type case857b struct {
	name     string
	stdin    string
	setup    func(t *testing.T, state string) (root string, args []string)
	check    func(t *testing.T, e seen857b) map[string]string
	wantExit int
	want     string // normalized stdout, byte for byte
}

// root857b returns a fresh temp root with symlinks resolved, so the path the
// child canonicalizes matches the <ROOT> substitution on macOS.
func root857b(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// common857b is the flag set that skips every optional subsystem except the
// ones the case pins, and approves the fixture's environment names.
func common857b(cfg, root string) []string {
	return []string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-git-context", "-no-rag", "-no-auto-index", "-no-session", "-no-memory",
		"-agentflow-env", "GOLEM_TRUST_TEST_BINARY", "-agentflow-env", "GOLEM_TRUST_AF_PROCESS", "-agentflow-env", "GOLEM_TRUST_AF_STATE"}
}

// twoStepPlan857b is the plan the AgentFlow fixture's next-step counter
// walks: steps P1 and P2.
func twoStepPlan857b() *agentflow.Plan {
	plan := agentflow.Compile(validTraceableIR())
	plan.Steps[0].ID = "P1"
	next := plan.Steps[0]
	next.ID = "P2"
	plan.Steps = append(plan.Steps, next)
	return &plan
}

// answerer857b is a loopback openai-compat server. A chat turn gets the
// planner's submit_plan call first when plan is set, then plain text.
type answerer857b struct {
	*httptest.Server
	turns atomic.Int64
}

func newAnswerer857b(t *testing.T, plan json.RawMessage) *answerer857b {
	t.Helper()
	m := &answerer857b{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
		case "/v1/chat/completions":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if m.turns.Add(1) == 1 && plan != nil {
				args, _ := json.Marshal(string(plan))
				_, _ = fmt.Fprintf(w, `data: {"model":"agent-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"submit_plan","arguments":%s}}]}}]}`+"\n\n", args)
				_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+
					`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":6,"total_tokens":46}}`+"\n\ndata: [DONE]\n\n")
				return
			}
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`+"\n\n"+
				`data: {"model":"agent-model","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *answerer857b) config(t *testing.T) string {
	t.Helper()
	return cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
}

func mustWrite857b(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// script857b makes the fixture answer one subcommand with reply.
func script857b(t *testing.T, state, subcommand, reply string) {
	t.Helper()
	mustWrite857b(t, filepath.Join(state, "reply."+subcommand), []byte(reply))
}

// calls857b is the fixture's log of the subcommands it served, one per line.
func calls857b(t *testing.T, state string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(state, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// served857b reports whether the fixture ran subcommand itself; the
// capability probe's "<subcommand> --help" calls do not count.
func served857b(calls []string, subcommand string) bool {
	for _, c := range calls {
		if c == subcommand || (strings.HasPrefix(c, subcommand+" ") && !strings.HasPrefix(c, subcommand+" --help")) {
			return true
		}
	}
	return false
}

// glob857b returns the .agent files matching pattern under root.
func glob857b(t *testing.T, root, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(root, ".agent", pattern))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// goalSubs857b verifies the two files an approved -goal leaves under root (the
// task brief and the workflow handoff match what the approved plan and the
// fixture's recommendation produce) and returns their name substitutions.
func goalSubs857b(t *testing.T, root string) map[string]string {
	t.Helper()
	briefs, handoffs := glob857b(t, root, "golem-task-brief-*.json"), glob857b(t, root, "golem-workflow-handoff-*.json")
	if len(briefs) != 1 || len(handoffs) != 1 {
		t.Fatalf("approved -goal left briefs %v and handoffs %v, want one of each", briefs, handoffs)
	}
	ir := validTraceableIR()
	plan := agentflow.Compile(ir)
	wantBrief, err := json.Marshal(taskBriefFromIR(ir, plan))
	if err != nil {
		t.Fatal(err)
	}
	gotBrief, err := os.ReadFile(briefs[0])
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if err := json.Unmarshal(gotBrief, &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(wantBrief, &b); err != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("task brief %s does not hold the approved plan's brief:\n%s\nwant %s", briefs[0], gotBrief, wantBrief)
	}
	raw, err := os.ReadFile(handoffs[0])
	if err != nil {
		t.Fatal(err)
	}
	var handoff approvedWorkflowHandoff
	if err := json.Unmarshal(raw, &handoff); err != nil {
		t.Fatal(err)
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	planSHA, err := canonicalPlanJSONSHA256(planJSON)
	if err != nil {
		t.Fatal(err)
	}
	if handoff.SchemaVersion != approvedWorkflowHandoffSchemaVersion || handoff.PlanSHA256 != planSHA ||
		handoff.Recommendation.Selected.Profile != "small-bugfix" || handoff.Recommendation.Selected.Pack != "agentflow-default" {
		t.Fatalf("workflow handoff %s is not the approved plan's small-bugfix route: %s", handoffs[0], raw)
	}
	return map[string]string{briefs[0]: "<ROOT>/.agent/<BRIEF>", handoffs[0]: "<ROOT>/.agent/<HANDOFF>"}
}

// execute857b runs one case once and returns the exit code and normalized stdout.
func execute857b(t *testing.T, c case857b) (int, string) {
	t.Helper()
	state := installTrustAgentflow(t)
	root, args := c.setup(t, state)
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	if _, err := stdin.WriteString(c.stdin); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	errOut, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errOut.Close() }()
	exit := runGolemMainFiles(t, stdin, out, errOut, nil, args...)
	raw, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	stderr, _ := os.ReadFile(errOut.Name())
	subs := map[string]string{}
	if c.check != nil {
		subs = c.check(t, seen857b{root: root, state: state, exit: exit, stdout: string(raw), stderr: string(stderr)})
	}
	if t.Failed() {
		t.Fatalf("case did not reach its stage; stdout=%q stderr=%q", raw, stderr)
	}
	subs[root] = "<ROOT>"
	return exit, string(normalize857(raw, subs))
}

func pin857b(t *testing.T, c case857b) {
	t.Helper()
	var outs [2]string
	for i := range outs {
		t.Run(fmt.Sprintf("run%d", i+1), func(t *testing.T) {
			exit, out := execute857b(t, c)
			if exit != c.wantExit {
				t.Fatalf("exit = %d, want %d; stdout=%q", exit, c.wantExit, out)
			}
			outs[i] = out
		})
	}
	if outs[0] != outs[1] {
		t.Fatalf("two runs differ after substitution:\n%q\n%q", outs[0], outs[1])
	}
	if outs[0] != c.want {
		t.Fatalf("stdout drifted from the pin:\n got %q\nwant %q", outs[0], c.want)
	}
}

func TestMachineBytes857b_AgentflowAndPlanOutput(t *testing.T) {
	// recommendation is the fixture's recommend-workflow answer (small-bugfix).
	cases := []case857b{
		{
			// The workspace is uninitialized: next-action's fixed projection is
			// relayed unchanged and the status exits 3 (a setup state).
			name: "agentflow-status json uninitialized",
			setup: func(t *testing.T, state string) (string, []string) {
				root := root857b(t)
				script857b(t, state, "next-action", `{"state":"uninitialized","reason":"workspace not initialized","blocking":true,"diagnostics":[]}`)
				m := newAnswerer857b(t, nil)
				return root, append(common857b(m.config(t), root), "-agentflow-status", "-json")
			},
			check: func(t *testing.T, e seen857b) map[string]string {
				if !strings.Contains(e.stdout, `"state":"uninitialized"`) || !served857b(calls857b(t, e.state), "next-action") {
					t.Errorf("status never relayed the projection: %q", e.stdout)
				}
				return map[string]string{}
			},
			wantExit: 3,
			want:     `{"state":"uninitialized","reason":"workspace not initialized","blocking":true,"diagnostics":[]}`,
		},
		{
			name: "plan approved to a proof pack",
			setup: func(t *testing.T, state string) (string, []string) {
				root := root857b(t)
				mustWrite857b(t, filepath.Join(state, "proof-path"), []byte(filepath.Join(root, ".agent", "proof-pack.json")))
				planJSON, err := json.Marshal(twoStepPlan857b())
				if err != nil {
					t.Fatal(err)
				}
				planPath := filepath.Join(root, "plan.json")
				mustWrite857b(t, planPath, planJSON)
				m := newAnswerer857b(t, nil)
				t.Cleanup(func() {
					if t.Failed() {
						return
					}
					if got := m.turns.Load(); got != 2 {
						t.Errorf("the model ran %d step turns, want 2", got)
					}
				})
				return root, append(common857b(m.config(t), root), "-plan", planPath, "-approve-plan-edits", "-approve-plan-gates")
			},
			check: func(t *testing.T, e seen857b) map[string]string {
				pack, err := os.ReadFile(filepath.Join(e.root, ".agent", "proof-pack.json"))
				if err != nil || !strings.Contains(string(pack), `"checks"`) {
					t.Errorf("proof pack missing or malformed (%v): %s", err, pack)
				}
				if !strings.Contains(e.stdout, "Agentflow workflow route at task startup\n") || !strings.Contains(e.stdout, "proof pack: "+filepath.Join(e.root, ".agent", "proof-pack.json")+"\n") ||
					!served857b(calls857b(t, e.state), "finish-run") {
					t.Errorf("run did not reach the proof pack: %q", e.stdout)
				}
				return map[string]string{}
			},
			wantExit: 0,
			want: "Agentflow workflow route at task startup\n" +
				"Workflow recommendation\n" +
				"\n" +
				"  recommended: \"agentflow-default\" / \"small-bugfix\"\n" +
				"  selected: \"agentflow-default\" / \"small-bugfix\"\n" +
				"  signals: [\"task_type=bugfix\", \"declared_risk=low\"]\n" +
				"  rationale: \"Recommended small-bugfix: bounded low-risk fix.\"\n" +
				"  selection_reason: \"Recommended small-bugfix: bounded low-risk fix.\"\n" +
				"  review_depth: \"light\"\n" +
				"  require_review_run: false\n" +
				"  hunk_attribution: \"enforce\"\n" +
				"  required_capabilities: none\n" +
				"  required_gates: [\"unit-tests\"]\n" +
				"  override: none\n" +
				"  alternatives:\n" +
				"    - none\n" +
				"proof pack: <ROOT>/.agent/proof-pack.json\n",
		},
		{
			// A complete projection whose digests match the files under the root:
			// resume verifies and reports without mutating anything.
			name: "agentflow-resume verified summary",
			setup: func(t *testing.T, state string) (string, []string) {
				fx := newResumeFixtureWithPlan(t, twoStepPlan857b())
				root, err := filepath.EvalSymlinks(fx.root)
				if err != nil {
					t.Fatal(err)
				}
				fx.noAttemptState(t, "complete", false)
				reply, err := json.Marshal(fx.payload)
				if err != nil {
					t.Fatal(err)
				}
				script857b(t, state, "next-action", string(reply))
				planPath := filepath.Join(root, "plan.json")
				mustWrite857b(t, planPath, fx.planJSON)
				mustWrite857b(t, filepath.Join(root, ".agent", "proof-pack.json"),
					[]byte(`{"checks":[{"id":"unit-tests","status":"passed"},{"id":"lint","status":"passed"},{"id":"drift","status":"warning"}]}`))
				m := newAnswerer857b(t, nil)
				return root, append(common857b(m.config(t), root), "-agentflow-resume", "-plan", planPath, "-approve-plan-edits", "-approve-plan-gates")
			},
			check: func(t *testing.T, e seen857b) map[string]string {
				calls := calls857b(t, e.state)
				if !strings.Contains(e.stdout, "proof: verified") || !served857b(calls, "next-action") || served857b(calls, "finish-run") || served857b(calls, "claim-step") {
					t.Errorf("resume did not reach a verified summary without mutating: %q calls=%v", e.stdout, calls)
				}
				return map[string]string{}
			},
			wantExit: 0,
			want: "state: complete\n" +
				"reason: complete\n" +
				"blocking: true\n" +
				"lease: policy=enforce state=not_applicable\n" +
				"resume: report verified proof without mutation\n" +
				"proof: verified\n" +
				"artifact: <ROOT>/.agent/proof-pack.json\n" +
				"checks: passed=2 warning=1 failed=0 not_run=0 skipped=0 not_applicable=0 total=3\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { pin857b(t, c) })
	}
}

// goal857b builds a -goal case: a planner endpoint that submits the fixed plan,
// and the fixture's recommendation as the route.
func goal857b(extra ...string) func(t *testing.T, state string) (string, []string) {
	return func(t *testing.T, _ string) (string, []string) {
		root := root857b(t)
		m := newAnswerer857b(t, validIRJSON(t))
		return root, append(append(common857b(m.config(t), root), "-goal", "fix the thing"), extra...)
	}
}

// goalPreview857b is the plan preview and workflow route every -goal case
// shows before it asks for, or auto-approves, the lock.
const goalPreview857b = "Plan preview\n" +
	"\n" +
	"Objective\n" +
	"  \"obj\"\n" +
	"\n" +
	"Scope\n" +
	"  - \"src\"\n" +
	"\n" +
	"Risk\n" +
	"  \"low\"\n" +
	"\n" +
	"Non-goals\n" +
	"  - none\n" +
	"\n" +
	"Invariants\n" +
	"  - \"x\"\n" +
	"\n" +
	"Allowed files\n" +
	"  - \"src/*\"\n" +
	"  - \".agent/\"\n" +
	"\n" +
	"Blocked files\n" +
	"  - none\n" +
	"\n" +
	"Rollback\n" +
	"  \"git checkout -- .\"\n" +
	"\n" +
	"Schema\n" +
	"  \"1.0.0\"\n" +
	"\n" +
	"Drift budget\n" +
	"  unrelated_edits: 0\n" +
	"  new_dependencies: 0\n" +
	"  formatting_drift: \"minimal\"\n" +
	"  architecture_drift: \"requires_approval\"\n" +
	"\n" +
	"Requirements\n" +
	"  \"REQ-1\": \"add the requested behavior\"\n" +
	"    \"AC-1\": \"the focused validation passes\"\n" +
	"\n" +
	"Steps\n" +
	"  \"S1\": \"do\"\n" +
	"    files: [\"src/a.go\"]\n" +
	"    depends_on: none\n" +
	"    criteria: [\"AC-1\"]\n" +
	"    expected_diff: [\"x\"]\n" +
	"    validation:\n" +
	"      - \"true\"\n" +
	"        argv: [\"true\"]\n" +
	"        criteria: [\"AC-1\"]\n" +
	"\n" +
	"Workflow recommendation\n" +
	"\n" +
	"  recommended: \"agentflow-default\" / \"small-bugfix\"\n" +
	"  selected: \"agentflow-default\" / \"small-bugfix\"\n" +
	"  signals: [\"task_type=bugfix\", \"declared_risk=low\"]\n" +
	"  rationale: \"Recommended small-bugfix: bounded low-risk fix.\"\n" +
	"  selection_reason: \"Recommended small-bugfix: bounded low-risk fix.\"\n" +
	"  review_depth: \"light\"\n" +
	"  require_review_run: false\n" +
	"  hunk_attribution: \"enforce\"\n" +
	"  required_capabilities: none\n" +
	"  required_gates: [\"unit-tests\"]\n" +
	"  override: none\n" +
	"  alternatives:\n" +
	"    - none\n"

// goalHandoff857b is what an approved -goal prints after the lock: where the
// plan is locked and the exact command that executes it.
const goalHandoff857b = "locked approved plan: <ROOT>/.agent/plan.lock.json\n" +
	"execute separately:\n" +
	"  golem -plan '<ROOT>/.agent/plan.lock.json' -root '<ROOT>' -task-brief '<ROOT>/.agent/<BRIEF>' -workflow-handoff '<ROOT>/.agent/<HANDOFF>' -agentflow-env 'GOLEM_TRUST_TEST_BINARY' -agentflow-env 'GOLEM_TRUST_AF_PROCESS' -agentflow-env 'GOLEM_TRUST_AF_STATE' -approve-plan-edits -approve-plan-gates\n"

func TestMachineBytes857b_GoalApproval(t *testing.T) {
	approved := func(t *testing.T, e seen857b) map[string]string {
		calls := calls857b(t, e.state)
		if !strings.Contains(e.stdout, "Plan preview\n") || !strings.Contains(e.stdout, "locked approved plan: "+filepath.Join(e.root, ".agent", "plan.lock.json")+"\n") ||
			!served857b(calls, "lock-plan") || !served857b(calls, "workflow-contract") {
			t.Errorf("-goal did not reach the locked plan: %q calls=%v", e.stdout, calls)
		}
		return goalSubs857b(t, e.root)
	}
	denied := func(t *testing.T, e seen857b) map[string]string {
		calls := calls857b(t, e.state)
		if !strings.Contains(e.stdout, "Plan preview\n") || !strings.Contains(e.stdout, "Workflow recommendation\n") ||
			strings.Contains(e.stdout, "locked approved plan") || strings.Contains(e.stdout, "execute separately") || strings.Contains(e.stdout, "golem -plan") {
			t.Errorf("denial did not stop at the preview, or handed off execution: %q", e.stdout)
		}
		if served857b(calls, "init") || served857b(calls, "init-execution") || served857b(calls, "lock-plan") || served857b(calls, "workflow-contract") {
			t.Errorf("denial still changed AgentFlow state: calls=%v", calls)
		}
		if briefs, handoffs := glob857b(t, e.root, "golem-task-brief-*.json"), glob857b(t, e.root, "golem-workflow-handoff-*.json"); len(briefs)+len(handoffs) != 0 {
			t.Errorf("denial left handoff files: %v %v", briefs, handoffs)
		}
		return map[string]string{}
	}
	cases := []case857b{
		{name: "goal approve-plan-lock", setup: goal857b("-approve-plan-lock"), check: approved, wantExit: 0,
			want: goalPreview857b + "plan lock auto-approved via -approve-plan-lock\n" + goalHandoff857b},
		{name: "goal interactive yes", stdin: "y\n", setup: goal857b(), check: approved, wantExit: 0,
			want: goalPreview857b + "Lock this plan? [y/N] " + goalHandoff857b},
		{name: "goal interactive denial", stdin: "n\n", setup: goal857b(), check: denied, wantExit: 1,
			want: goalPreview857b + "Lock this plan? [y/N] \n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { pin857b(t, c) })
	}
}

// TestMachineBytes857b_TrustMismatchPreRun pins -p with a -trust-project-context
// digest that does not match the workspace's AGENTS.md: the rejection comes
// before the config is read, so no model server is needed. json and
// stream-json write one project_context_untrusted record; text writes nothing
// to stdout (the exit code and the stderr digests show it was rejected).
// projectcontext_cli_test.go pins the mid-run change in all three formats.
func TestMachineBytes857b_TrustMismatchPreRun(t *testing.T) {
	required := "sha256:" + strings.Repeat("0", 64)
	for _, format := range []string{"json", "stream-json", "text"} {
		t.Run(format, func(t *testing.T) {
			var want string
			if format != "text" {
				want = trustRecord857b
			}
			pin857b(t, case857b{
				name: format,
				setup: func(t *testing.T, _ string) (string, []string) {
					root := root857b(t)
					writeTrustDocument(t, root, "unapproved")
					return root, []string{"-root", root, "-config", newAnswerer857b(t, nil).config(t), "-p", "hello", "-output-format", format, "-trust-project-context", required}
				},
				check: func(t *testing.T, e seen857b) map[string]string {
					if !strings.Contains(e.stderr, required) || !strings.Contains(e.stderr, trustDigest857b) || !strings.Contains(e.stderr, "not injected") {
						t.Errorf("run was not rejected for the digest mismatch: stderr=%q", e.stderr)
					}
					if format == "text" {
						return map[string]string{}
					}
					var rec struct {
						Schema string `json:"schema"`
						Error  struct {
							Code string `json:"code"`
						} `json:"error"`
					}
					if err := json.Unmarshal([]byte(strings.TrimSuffix(e.stdout, "\n")), &rec); err != nil || rec.Schema != "golem.result.v1" || rec.Error.Code != "project_context_untrusted" {
						t.Errorf("stdout is not one project_context_untrusted record (%v): %q", err, e.stdout)
					}
					return map[string]string{}
				},
				wantExit: 1,
				want:     want,
			})
		})
	}
}

// trustDigest857b is the digest of the unapproved AGENTS.md. It is a literal:
// it hashes only the document's source, base name and content, so it is the
// same under every fresh root.
const trustDigest857b = "sha256:e94a084da5c97c9fdc61c9d48136084e31a763d44769f0b8f7c60614f3e96b1a"

// trustRecord857b is the one record both machine formats write on rejection.
const trustRecord857b = `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"project_context_untrusted","message":"project context untrusted: expected sha256:0000000000000000000000000000000000000000000000000000000000000000; actual sha256:e94a084da5c97c9fdc61c9d48136084e31a763d44769f0b8f7c60614f3e96b1a (local approval required)"},"grounding":null}` + "\n"
