package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/provider"
)

type escalateReviewFixture struct {
	sess         *replSession
	primary, esc *scriptedEscalateServer
	root         string
}

// newEscalateReviewFixture starts a real session on user/primary whose
// escalation profile is user/cloud. escModel is spliced into the cloud model.
func newEscalateReviewFixture(t *testing.T, primary func(int, string, http.ResponseWriter, *http.Request), escModel string) *escalateReviewFixture {
	t.Helper()
	storeRoot := withIsolatedProfileStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	f := &escalateReviewFixture{root: t.TempDir()}
	f.primary = newScriptedEscalateServer(t, "primary-m", primary)
	f.esc = newScriptedEscalateServer(t, "cloud-m", nil)
	writeUserProfileFile(t, storeRoot, "primary", `{
		"providers": {"local": {"base_url": "`+f.primary.srv.URL+`", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`)
	writeUserProfileFile(t, storeRoot, "cloud", `{
		"providers": {"cloud": {"base_url": "`+f.esc.srv.URL+`", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", `+escModel+`"capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`)
	f.sess = buildEscalationTestSession(t, f.root, "user/primary", false, false)
	return f
}

func (f *escalateReviewFixture) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.root
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, b)
	}
}

func (f *escalateReviewFixture) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// escalate runs one /escalate line and returns its output and the request body
// it sent, "" when it sent none.
func (f *escalateReviewFixture) escalate(t *testing.T, line string) (out, body string) {
	t.Helper()
	before := len(f.esc.requestBodies())
	var buf bytes.Buffer
	handleEscalate(t.Context(), &buf, f.sess, line)
	if reqs := f.esc.requestBodies(); len(reqs) > before {
		body = reqs[len(reqs)-1]
	}
	return buf.String(), body
}

func failOn(marker string) func(int, string, http.ResponseWriter, *http.Request) {
	return func(_ int, body string, w http.ResponseWriter, _ *http.Request) {
		if strings.Contains(body, marker) {
			http.Error(w, "synthetic", http.StatusInternalServerError)
			return
		}
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	}
}

// A bare /escalate continues the latest goal, whether or not its turn was
// saved: a failed goal never reaches the stored history.
func TestREPLEscalateBareUsesLatestGoal(t *testing.T) {
	f := newEscalateReviewFixture(t, failOn("TASK-B"), `"context_window": 32768, `)
	turn := func(goal string) error {
		_, err := runOnce(t.Context(), &bytes.Buffer{}, nil, f.sess, goal, nil)
		return err
	}
	const heading = `Current user goal:\n`

	if err := turn("TASK-A first"); err != nil {
		t.Fatal(err)
	}
	if err := turn("TASK-B second"); err == nil {
		t.Fatal("TASK-B should fail")
	}
	if _, body := f.escalate(t, "/escalate"); !strings.Contains(body, heading+"TASK-B second") {
		t.Fatalf("bare /escalate after a failed goal did not send it:\n%s", body)
	}
	// That escalation is saved. A second one repeats the goal, not the preamble.
	if _, body := f.escalate(t, "/escalate"); !strings.Contains(body, heading+"TASK-B second") || strings.Contains(body, heading+"Continue and resolve") {
		t.Fatalf("second bare /escalate nested its preamble:\n%s", body)
	}
	// An explicit escalation prompt is the newest goal.
	f.escalate(t, "/escalate TASK-C third")
	if _, body := f.escalate(t, "/escalate"); !strings.Contains(body, heading+"TASK-C third") {
		t.Fatalf("bare /escalate after an explicit prompt did not continue it:\n%s", body)
	}
	// A resumed session has only its saved history to go by.
	f.sess.lastGoal = ""
	if _, body := f.escalate(t, "/escalate"); !strings.Contains(body, heading+"TASK-C third") {
		t.Fatalf("bare /escalate from saved history:\n%s", body)
	}
	if forced, exit := dispatchSlash(t.Context(), &bytes.Buffer{}, f.sess, "/new"); forced != "" || exit {
		t.Fatal("/new")
	}
	if _, body := f.escalate(t, "/escalate"); strings.Contains(body, "TASK-") {
		t.Fatalf("/new kept the earlier goal:\n%s", body)
	}
}

// The goal is kept even when the primary server is down, so the turn stops at
// the provider before anything is sent or saved.
func TestREPLEscalateBareAfterPrimaryUnreachable(t *testing.T) {
	f := newEscalateReviewFixture(t, nil, `"context_window": 32768, `)
	f.primary.srv.Close()
	if _, err := runOnce(t.Context(), &bytes.Buffer{}, nil, f.sess, "TASK-DOWN fix it", nil); err == nil {
		t.Fatal("the primary turn should fail")
	}
	if out, body := f.escalate(t, "/escalate"); !strings.Contains(body, "TASK-DOWN fix it") {
		t.Fatalf("goal missing from the handoff: %s\n%s", out, body)
	}
}

// A goal that carries a configured credential is refused at the handoff, never
// replaced by an older goal.
func TestREPLEscalateBareRefusesGoalWithConfiguredSecret(t *testing.T) {
	f := newEscalateReviewFixture(t, nil, `"context_window": 32768, `)
	f.sess.secretMatcher = func(s string) bool { return strings.Contains(s, "syn-goal-secret") }
	f.sess.lastGoal = "deploy with syn-goal-secret"
	if out, body := f.escalate(t, "/escalate"); body != "" || !strings.Contains(out, "current goal refused") {
		t.Fatalf("out %q body %q", out, body)
	}
}

// A command that ran and failed is failure evidence. run_command reports a
// non-zero exit as a normal result, so this drives the real tool.
func TestREPLEscalateSendsFailedCommandOutput(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	calls := map[string]string{
		"RUN-CUT":     `{"argv":["sh","-c","head -c 400000 /dev/zero | tr '\\0' x; exit 4"]}`,
		"RUN-FAILING": `{"argv":["sh","-c","echo FAILED-CMD-SENTINEL; exit 3"]}`,
		"RUN-PASSING": `{"argv":["sh","-c","echo PASSED-CMD-SENTINEL"]}`,
	}
	primary := newScriptedEscalateServer(t, "primary-m", func(_ int, body string, w http.ResponseWriter, _ *http.Request) {
		if !strings.Contains(body, `"role":"tool"`) {
			for goal, args := range calls {
				if strings.Contains(body, goal) {
					writeEscalateToolCall(w, "primary-m", "c1", "run_command", args, 10, 4)
					return
				}
			}
		}
		writeEscalateChatReply(w, "primary-m", "seen", 10, 4)
	})
	esc := newScriptedEscalateServer(t, "cloud-m", nil)
	writeUserProfileFile(t, storeRoot, "primary", `{
		"providers": {"local": {"base_url": "`+primary.srv.URL+`", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}, "golem": {"escalation_profile": "user/cloud"}}`)
	writeUserProfileFile(t, storeRoot, "cloud", `{
		"providers": {"cloud": {"base_url": "`+esc.srv.URL+`", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}}`)

	out := runEscalateScript(t, []string{"-allow-exec"},
		"RUN-PASSING", "y", "/new", "/escalate one", "RUN-FAILING", "y", "/escalate two",
		"/new", "RUN-CUT", "y", "/escalate three")
	reqs := esc.requestBodies()
	if len(reqs) != 3 {
		t.Fatalf("escalation requests = %d, want 3\n%s", len(reqs), out)
	}
	if strings.Contains(reqs[0], "failure evidence") {
		t.Errorf("a passing command was sent as failure evidence:\n%s", reqs[0])
	}
	for _, want := range []string{"tool run_command failed: ", "exit code: 3", "stdout ---\\\\nFAILED-CMD-SENTINEL"} {
		if !strings.Contains(reqs[1], want) {
			t.Errorf("failure evidence lacks %q:\n%s\n%s", want, reqs[1], out)
		}
	}
	// The real tool cut this output, so its end must stay out (boundFailureSnippet).
	if !strings.Contains(reqs[2], "exit code: 4") || strings.Contains(reqs[2], "[...]") {
		t.Errorf("evidence for output the tool cut:\n%s", reqs[2])
	}
}

// runEscalateScript runs a piped REPL on user/primary and returns its stdout.
func runEscalateScript(t *testing.T, flags []string, lines ...string) string {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdinR.Close(); _ = stdoutF.Close(); _ = stderrF.Close() })
	go func() {
		_, _ = stdinW.WriteString(strings.Join(append(lines, "/exit"), "\n") + "\n")
		_ = stdinW.Close()
	}()
	args := append([]string{
		"-root", t.TempDir(), "-profile", "trusted", "-use", "user/primary",
		"-no-rag", "-no-auto-index", "-no-memory", "-no-git-context",
		"-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe",
	}, flags...)
	if err := run(args, stdinR, stdoutF, stderrF, runHooks{}); err != nil {
		b, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run: %v\n%s", err, b)
	}
	b, err := os.ReadFile(stdoutF.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Long output keeps its end, where test runners print the failure, unless the
// tool already cut it: the text beside that cut can be half a credential.
func TestRecordTurnFailureEvidenceKeepsOutputTail(t *testing.T) {
	record := func(content string) string {
		sess := &replSession{}
		sess.recordTurnFailureEvidence(agent.Result{
			ToolCalls: []agent.ToolCallRecord{{Name: "run_command", Invoked: true}},
			Messages:  []provider.ChatMessage{{Role: "tool", ToolName: "run_command", Content: content}},
		}, nil)
		if len(sess.recentFailures) != 1 {
			t.Fatalf("recentFailures = %d, want 1", len(sess.recentFailures))
		}
		return sess.recentFailures[0].summary
	}
	long := "exit code: 1\n--- stdout ---\n" + strings.Repeat("ok  pkg é\n", 400)
	got := record(long + "--- FAIL: TestWidget")
	if !strings.Contains(got, "exit code: 1") || !strings.Contains(got, "--- FAIL: TestWidget") || len(got) > escalateMaxFailureSnippetBytes+64 {
		t.Errorf("snippet (%d bytes) = %q", len(got), got)
	}
	if got := record(long + "HALF-KEY\n… [truncated]"); strings.Contains(got, "HALF-KEY") {
		t.Errorf("text beside the tool's own cut was kept: %q", got)
	}
}

// Only a command that still fails is evidence: a later pass of the same command
// clears it, in the same turn or a later one. -scratch adds a line before the
// exit code.
func TestRecordTurnFailureEvidenceDropsResolvedCommands(t *testing.T) {
	const testCmd, lintCmd = `{"argv":["go","test"]}`, `{"argv":["golint"]}`
	turn := func(pairs ...string) agent.Result {
		var res agent.Result
		for i := 0; i < len(pairs); i += 2 {
			res.ToolCalls = append(res.ToolCalls, agent.ToolCallRecord{Name: "run_command", Invoked: true})
			res.Messages = append(res.Messages,
				provider.ChatMessage{Role: "assistant", ToolCalls: []provider.ToolCall{{Function: provider.ToolCallFunction{Name: "run_command", Arguments: []byte(pairs[i])}}}},
				provider.ChatMessage{Role: "tool", ToolName: "run_command", Content: pairs[i+1]})
		}
		return res
	}
	const red, green = "exit code: 1\n--- stdout ---\nRED", "exit code: 0\n--- stdout ---\nok"
	for _, tc := range []struct {
		name  string
		turns []agent.Result
		want  []string // one substring per remaining entry
	}{
		{"red", []agent.Result{turn(testCmd, red)}, []string{testCmd + "\nexit code: 1"}},
		{"red in scratch", []agent.Result{turn(testCmd, "scratch: id=a changes=0 promotable=0\n"+red)}, []string{"RED"}},
		{"green in scratch", []agent.Result{turn(testCmd, "scratch: id=a changes=0 promotable=0\n"+green)}, nil},
		{"red then green", []agent.Result{turn(testCmd, red, testCmd, green)}, nil},
		{"green then red", []agent.Result{turn(testCmd, green, testCmd, red)}, []string{"RED"}},
		{"green in a later turn", []agent.Result{turn(testCmd, red), turn(testCmd, green)}, nil},
		{"another command green", []agent.Result{turn(testCmd, red), turn(lintCmd, green)}, []string{testCmd}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &replSession{}
			for _, res := range tc.turns {
				sess.recordTurnFailureEvidence(res, nil)
			}
			if len(sess.recentFailures) != len(tc.want) {
				t.Fatalf("entries = %+v, want %d", sess.recentFailures, len(tc.want))
			}
			for i, want := range tc.want {
				if !strings.Contains(sess.recentFailures[i].summary, want) {
					t.Errorf("entry %q lacks %q", sess.recentFailures[i].summary, want)
				}
			}
		})
	}
}

// The automatic diffs are extra context: one that cannot be read safely is
// left out and named. A diff the prompt asks for still refuses the turn.
func TestREPLEscalateOmitsUnreadableAutomaticDiff(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	f := newEscalateReviewFixture(t, nil, `"context_window": 32768, `)
	f.git(t, "init")
	f.write(t, "a.txt", "one\n")
	f.git(t, "add", ".")
	f.git(t, "commit", "-m", "init")
	f.write(t, "a.txt", "WORKTREE-SENTINEL\n")
	f.git(t, "config", "filter.demo.clean", "cat")

	out, body := f.escalate(t, "/escalate explain this")
	if body == "" || strings.Contains(body, "WORKTREE-SENTINEL") {
		t.Fatalf("want a turn without the diff; body %q\n%s", body, out)
	}
	for _, label := range []string{"@diff", "@staged"} {
		if !strings.Contains(out, "escalate: "+label+" refused: repository config defines restricted key") {
			t.Errorf("no notice for %s:\n%s", label, out)
		}
	}
	if out, body := f.escalate(t, "/escalate explain @diff"); body != "" || !strings.Contains(out, "escalation failed") {
		t.Fatalf("explicit @diff must refuse: body %q\n%s", body, out)
	}
}

// A small context window holds less than the automatic context's own caps. The
// largest item goes, and the turn runs.
func TestREPLEscalateDropsContextOverInputCeiling(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	f := newEscalateReviewFixture(t, nil, `"context_window": 10240, `)
	f.git(t, "init")
	f.write(t, "big.txt", "x\n")
	f.git(t, "add", ".")
	f.git(t, "commit", "-m", "init")
	f.write(t, "staged.txt", "STAGED-SENTINEL\n")
	f.git(t, "add", "staged.txt")
	f.write(t, "big.txt", strings.Repeat("BIG-SENTINEL lorem ipsum dolor\n", 900))

	out, body := f.escalate(t, "/escalate explain this")
	if !strings.Contains(out, "escalate: omitting @diff") || !strings.Contains(out, "input ceiling") {
		t.Errorf("no notice for the dropped diff:\n%s", out)
	}
	if strings.Contains(body, "BIG-SENTINEL") || !strings.Contains(body, "STAGED-SENTINEL") {
		t.Errorf("want the small @staged item and not the large @diff:\n%s\n%s", out, body)
	}
	// The prompt is pinned too, so a long one leaves less room.
	if out, body := f.escalate(t, "/escalate "+strings.Repeat("word ", 3400)); body == "" || strings.Contains(body, "STAGED-SENTINEL") {
		t.Errorf("want a turn without @staged beside a long prompt:\n%s", out)
	}
}

// /context prices the whole process, escalations included, while the primary
// profile's own price table (its cost guardrail) stays as it was.
func TestREPLEscalateCostReachesContext(t *testing.T) {
	f := newEscalateReviewFixture(t, nil, `"context_window": 32768, "price": {"input": 1000, "output": 1000}, `)
	f.escalate(t, "/escalate hello")
	var out bytes.Buffer
	handleContext(&out, f.sess, []string{"/context"})
	if !strings.Contains(out.String(), "est. cost: $0.0150") {
		t.Errorf("escalation cost missing:\n%s", out.String())
	}
	if len(f.sess.usage.rates()) != 0 {
		t.Errorf("primary prices changed: %v", f.sess.usage.rates())
	}
}

// A failed escalation reloads the session; a reload that fails is reported.
func TestREPLEscalateReportsFailedSessionRefresh(t *testing.T) {
	f := newEscalateReviewFixture(t, nil, `"context_window": 32768, `)
	f.esc.handler = func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "synthetic", http.StatusInternalServerError)
	}
	f.sess.session.store = brokenLoadStore{Store: f.sess.session.store}
	if out, _ := f.escalate(t, "/escalate hello"); !strings.Contains(out, turnSessionRefreshLine.lead) {
		t.Fatalf("refresh failure not reported:\n%s", out)
	}
}

type brokenLoadStore struct{ conversation.Store }

func (brokenLoadStore) Load(context.Context, string) (*conversation.Conversation, error) {
	return nil, errors.New("synthetic load failure")
}
