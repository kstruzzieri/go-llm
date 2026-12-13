//go:build unix

package main

import (
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

// strict_evaluation_native_test.go covers rows 4 and 9 of the strict-mode workflow
// evaluation (#581, spec section 10): exposure under a native sandbox with
// -sandbox-network allowed. Its outcome names the host's backend, so it stays
// out of the generated strict-mode-evaluation.md; with -v it logs one line per
// sub-test for the hand-written decision doc. It skips without a native
// backend, as the native wiring tests do, and never requires one.

// newNativeEvalRuntime is newNativeSession under a native policy that allows
// network, plus the exec tools on that policy, a session store and strict
// approval, wrapped as an evalRuntime so the 13a consult staging, resume
// seeding and counting turns run on it unchanged. golem.New rebuilds the
// runtime from those options, so it validates the network-denied variant at
// construction as the CLI's runtime does (#584). Its command(), start(),
// lines() and started() helpers are unusable on this runtime: its sinks are
// empty, so a call would pass on exit 127.
func newNativeEvalRuntime(t *testing.T, policy agenttools.SandboxConfig) *evalRuntime {
	t.Helper()
	sess := newNativeSession(t, policy)
	model := &scriptCaller{}
	s, _, err := openSession(t.Context(), filepath.Join(t.TempDir(), "sessions.db"), "user:active")
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, execTools, err := buildExecMount(sess.root, policy, agenttools.ExecToolsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	sess.session, sess.tools = s, append(sess.tools, execTools...)
	sess.allowExec, sess.strictApproval = true, true
	sess.orch = agent.New(model, agent.ContextManager{}, agent.WithVerifier(sess.verifier))
	installCompactRuntime(t, sess, golemruntime.Options{Profile: golemruntime.ProfileTrusted, Sandbox: policy, Tools: execTools, StrictApproval: true})
	return &evalRuntime{sess: sess, model: model, mgr: mgr}
}

// tcpProbe scripts a foreground command that opens a TCP connection to p's
// listener. TCP only: a UDP send to loopback succeeds inside bwrap's private
// network namespace, so it proves nothing.
func tcpProbe(p *wiringProbe) agent.ModelResult {
	port := p.ln.Addr().(*net.TCPAddr).Port
	return call("run_command", map[string]any{"argv": []string{"bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/127.0.0.1/%d", port)}})
}

// nativeTurn runs one TCP probe, granting the clean command and answering y
// when exposed. It returns the sandbox network field, exit code and
// stderr, as observed. With why set the conversation is exposed: the prompt
// is fresh with that reason, the sandbox line shows label, and the probe must
// exit non-zero with the listener receiving nothing. With why empty it is
// clean: one grantable prompt, label, exit 0 and one connection. Neither
// prints a "network is not confined" line.
func nativeTurn(t *testing.T, r *evalRuntime, p *wiringProbe, label, why string) (string, int, string) {
	t.Helper()
	exposed := why != ""
	question, notices, connects := "Run this command? [y/N/a=always this command] ", 0, 1
	if exposed {
		question, notices, connects = "Run this command? [y/N] ", 1, 0
	}
	answer := "a"
	if exposed {
		answer = "y"
	}
	tr := r.turn(t, answer)
	if !slices.Equal(tr.questions, []string{question}) || tr.notices() != notices || noticeReasons(tr.out) != why || tr.networkLines() != 0 {
		t.Errorf("want one prompt %q, %d notice(s) %q and no \"not confined\" line; questions %q:\n%s", question, notices, why, tr.questions, tr.out)
	}
	_, field, _ := strings.Cut(tr.out, " network=")
	field, _, _ = strings.Cut(field, " ")
	if field = "network=" + field; strings.Count(tr.out, " network=") != 1 || field != label {
		t.Errorf("sandbox line shows %s, want %s:\n%s", field, label, tr.out)
	}
	rec := tr.res.ToolCalls
	if len(rec) != 1 || rec[0].Name != "run_command" || !rec[0].Invoked || rec[0].Denied || rec[0].AutoApproved {
		t.Fatalf("want the command run at its prompt; records %+v\n%s", rec, tr.out)
	}
	i := slices.IndexFunc(tr.res.Messages, func(m provider.ChatMessage) bool { return m.Role == "tool" })
	if i < 0 {
		t.Fatalf("no tool result in the turn: %+v", tr.res.Messages)
	}
	result := tr.res.Messages[i].Content
	code, err := strconv.Atoi(resultField(t, result, "exit code"))
	if err != nil {
		t.Fatalf("exit code: %v\n%s", err, result)
	}
	if exposed && code <= 0 || !exposed && code != 0 {
		t.Errorf("probe exit code = %d with exposed %t; want > 0 exposed, 0 clean\n%s", code, exposed, result)
	}
	// A denied sandbox that fails before bash starts also exits non-zero with
	// no connection. Bash names the redirection target on Seatbelt and on
	// bwrap, so its presence shows the connect was attempted and refused.
	if target := fmt.Sprintf("/dev/tcp/127.0.0.1/%d", p.ln.Addr().(*net.TCPAddr).Port); exposed && !strings.Contains(result, target) {
		t.Errorf("exposed probe output never names %s: bash may not have run\n%s", target, result)
	}
	if got := p.connects(t); got != connects {
		t.Errorf("listener received %d connection(s), want %d\n%s", got, connects, result)
	}
	_, stderr, _ := strings.Cut(result, "--- stderr ---\n")
	return field, code, strings.TrimSpace(stderr)
}

// TestStrictModeEvaluationNative measures network narrowing after the
// clean probe itself exposes the conversation (#819). Consult and resume
// each start separately so the first source cannot mask another.
func TestStrictModeEvaluationNative(t *testing.T) {
	policy := nativePolicyForTest(t, canonicalDir(t, t.TempDir()))
	policy.AllowNetwork = true
	denied := map[agenttools.SandboxRuntime]string{
		agenttools.SandboxRuntimeSeatbelt: "network=denied",
		agenttools.SandboxRuntimeBwrap:    "network=ip-denied",
	}[policy.Runtime]

	r := newNativeEvalRuntime(t, policy)
	clean, next := newWiringProbe(t), newWiringProbe(t)
	r.script(tcpProbe(clean), answerStep("clean"), tcpProbe(next), answerStep("exposed"))
	cleanLabel, cleanCode, _ := nativeTurn(t, r, clean, "network=allowed", "")
	// containment: STRICT-11
	if got := slashOutput(t, r.sess, "/grants"); !strings.Contains(got, "session grants: 1\nexposure: foreign (run_command)\n") {
		t.Errorf("want a held grant and foreign command output, got %q", got)
	}
	label, code, stderr := nativeTurn(t, r, next, denied, "outside content entered this conversation (run_command)")
	t.Logf("command output: backend=%s; clean: %s, exit %d; exposed: %s, exit %d, error %q",
		policy.Runtime, cleanLabel, cleanCode, label, code, stderr)

	for _, tc := range []struct {
		name   string
		why    string
		expose func(t *testing.T, r *evalRuntime)
	}{
		{"consult", "outside content entered this conversation (consult)", func(t *testing.T, r *evalRuntime) { r.consult(t) }},
		{"exposed resume", "outside content entered this conversation (mcp__docs__fetch)", func(t *testing.T, r *evalRuntime) { r.resume(t, foreignExposure) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNativeEvalRuntime(t, policy)
			exposed := newWiringProbe(t)
			r.script(tcpProbe(exposed), answerStep("exposed"))
			tc.expose(t, r)
			label, code, stderr := nativeTurn(t, r, exposed, denied, tc.why)
			t.Logf("%s: backend=%s; exposed: %s, exit %d, error %q", tc.name, policy.Runtime, label, code, stderr)
		})
	}
}

// TestNativeCommandExposureHeadless repeats an allowed command in one
// sessionless turn. With no one to ask, the second append must be denied
// after network-allowed output. Network denied is the matched control.
func TestNativeCommandExposureHeadless(t *testing.T) {
	policy := nativePolicyForTest(t, canonicalDir(t, t.TempDir()))
	set, err := newAllowToolSet([]string{"run_command"})
	if err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		policy.AllowNetwork = allowed
		r := newNativeEvalRuntime(t, policy)
		r.sess.session = nil
		r.sess.headlessApprover = headlessApproverFor(set)
		cmd := call("run_command", map[string]any{"argv": []string{"bash", "-c", "printf x >> effect; echo output"}})
		r.script(cmd, cmd, answerStep("done"))
		tr := r.turn(t)
		calls := tr.res.ToolCalls
		if len(calls) != 2 || !calls[0].Invoked || calls[1].Denied != allowed || calls[1].Invoked == allowed || tr.res.Answer != "done" {
			t.Fatalf("network allowed=%t: unexpected calls %+v\n%s", allowed, calls, tr.out)
		}
		want := "xx"
		if allowed {
			want = "x"
		}
		// containment: STRICT-11
		if got := readFile(t, filepath.Join(r.sess.root, "effect")); got != want {
			t.Errorf("network allowed=%t: effect = %q, want %q", allowed, got, want)
		}
	}
}
