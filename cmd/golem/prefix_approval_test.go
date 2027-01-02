package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

func goTestCall(argv []string) provider.ToolCall {
	raw, _ := json.Marshal(map[string]any{"argv": argv})
	return provider.ToolCall{
		ID:   "c1",
		Type: "function",
		Function: provider.ToolCallFunction{
			Name:      "run_command",
			Arguments: raw,
		},
	}
}

func TestReplApprover_PrefixPromptUXAndExactAlias(t *testing.T) {
	cand := &agent.ApprovalCandidate{
		Key:   "exec-prefix:v1:abc123",
		Label: "go test",
	}
	call1 := goTestCall([]string{"go", "test", "./agent"})
	call2 := goTestCall([]string{"go", "test", "-v", "./cmd/golem"})

	t.Run("interactive TTY offers [y/s/p/N] and p grants prefix for distinct matching args", func(t *testing.T) {
		var out strings.Builder
		g := newApprovalGrants()
		ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
		ap.grants = g
		ap.allowPrefixGrants = true

		d, err := ap.ApproveWithPrefix(context.Background(), call1, "run command:\n  argv: go test ./agent\n", "exec:v3:exact1", cand, agent.RiskReport{})
		if err != nil || !d.Approved || d.ViaGrant {
			t.Fatalf("p answer: d=%+v err=%v, want Approved=true ViaGrant=false", d, err)
		}
		if !strings.Contains(out.String(), "Run this command? [y/s/p/N] (y=once, s=exact session, p=prefix: go test — runs changed workspace test code this session) ") {
			t.Fatalf("expected [y/s/p/N] prompt, got:\n%s", out.String())
		}
		if !g.granted(grantScopeExecPrefix, cand.Key) {
			t.Fatal("p must store grant under exec-prefix scope")
		}
		if g.granted(grantScopeExec, "exec:v3:exact1") {
			t.Fatal("p must not also store an exact grant")
		}

		// Second distinct go test invocation with same PrefixGrant key auto-approves without prompting.
		out.Reset()
		ap2 := newReplApprover(&promptFatalSource{t: t}, &out, false)
		ap2.grants = g
		ap2.allowPrefixGrants = true
		d2, err := ap2.ApproveWithPrefix(context.Background(), call2, "run command:\n  argv: go test -v ./cmd/golem\n", "exec:v3:exact2", cand, agent.RiskReport{})
		if err != nil || !d2.Approved || !d2.ViaGrant {
			t.Fatalf("second matching prefix call: d=%+v err=%v, want Approved=true ViaGrant=true", d2, err)
		}
		if !strings.Contains(out.String(), "auto-approved (session prefix grant: go test)") {
			t.Fatalf("expected prefix auto-approve notice:\n%s", out.String())
		}
	})

	t.Run("a and always stay exact-session alias and never widen to prefix", func(t *testing.T) {
		for _, ans := range []string{"a\n", "always\n", "s\n", "session\n"} {
			var out strings.Builder
			g := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader(ans), &out), &out, false)
			ap.grants = g
			ap.allowPrefixGrants = true

			d, err := ap.ApproveWithPrefix(context.Background(), call1, "preview", "exec:v3:exact1", cand, agent.RiskReport{})
			if err != nil || !d.Approved || d.ViaGrant {
				t.Fatalf("ans=%q: d=%+v err=%v", ans, d, err)
			}
			if !g.granted(grantScopeExec, "exec:v3:exact1") {
				t.Fatalf("ans=%q must store exact exec grant", ans)
			}
			if g.granted(grantScopeExecPrefix, cand.Key) {
				t.Fatalf("ans=%q must NEVER store prefix grant", ans)
			}
		}
	})

	t.Run("y approves once without creating any grant", func(t *testing.T) {
		var out strings.Builder
		g := newApprovalGrants()
		ap := newReplApprover(newScannerSource(strings.NewReader("y\n"), &out), &out, false)
		ap.grants = g
		ap.allowPrefixGrants = true

		d, err := ap.ApproveWithPrefix(context.Background(), call1, "preview", "exec:v3:exact1", cand, agent.RiskReport{})
		if err != nil || !d.Approved || d.ViaGrant || g.count() != 0 {
			t.Fatalf("y answer: d=%+v err=%v count=%d", d, err, g.count())
		}
	})

	t.Run("non-TTY fails closed on p and keeps exact prompt", func(t *testing.T) {
		var out strings.Builder
		g := newApprovalGrants()
		// Even if a prefix grant already exists in the store, non-TTY must not consume it.
		g.grantWithLabel(grantScopeExecPrefix, cand.Key, cand.Label)

		ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
		ap.grants = g
		ap.allowPrefixGrants = false // piped / non-TTY

		d, err := ap.ApproveWithPrefix(context.Background(), call1, "preview", "exec:v3:exact1", cand, agent.RiskReport{})
		if err != nil || d.Approved {
			t.Fatalf("non-TTY p must deny: d=%+v err=%v", d, err)
		}
		if !strings.Contains(out.String(), "Run this command? [y/N/a=always this command] ") {
			t.Fatalf("non-TTY must keep exact-only prompt, got:\n%s", out.String())
		}
	})

	t.Run("nil PrefixGrant denies p and keeps exact prompt", func(t *testing.T) {
		var out strings.Builder
		g := newApprovalGrants()
		ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
		ap.grants = g
		ap.allowPrefixGrants = true

		d, err := ap.ApproveWithPrefix(context.Background(), call1, "preview", "exec:v3:exact1", nil, agent.RiskReport{})
		if err != nil || d.Approved || g.count() != 0 {
			t.Fatalf("nil PrefixGrant p must deny: d=%+v err=%v count=%d", d, err, g.count())
		}
		if !strings.Contains(out.String(), "Run this command? [y/N/a=always this command] ") {
			t.Fatalf("nil PrefixGrant must keep exact-only prompt, got:\n%s", out.String())
		}
	})

	t.Run("non-run_command tools never accept or consult prefix grants", func(t *testing.T) {
		for _, toolName := range []string{"start_command", "stop_command", verifyToolName, "promote_artifact", "mcp__fs__run", "write_file", "edit_file"} {
			var out strings.Builder
			g := newApprovalGrants()
			g.grantWithLabel(grantScopeExecPrefix, cand.Key, cand.Label)
			ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
			ap.grants = g
			ap.allowPrefixGrants = true

			call := provider.ToolCall{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: toolName}}
			d, err := ap.ApproveWithPrefix(context.Background(), call, "preview", "exact:k", cand, agent.RiskReport{})
			if err != nil || d.Approved {
				t.Fatalf("tool=%q: p must deny and never use prefix grant: d=%+v err=%v", toolName, d, err)
			}
			if strings.Contains(out.String(), "[y/s/p/N]") {
				t.Fatalf("tool=%q must never show [y/s/p/N]:\n%s", toolName, out.String())
			}
		}
	})

	t.Run("empty ApprovalKey stays ungrantable even with non-nil PrefixGrant", func(t *testing.T) {
		var out strings.Builder
		g := newApprovalGrants()
		g.grantWithLabel(grantScopeExecPrefix, cand.Key, cand.Label)
		ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
		ap.grants = g
		ap.allowPrefixGrants = true

		d, err := ap.ApproveWithPrefix(context.Background(), call1, "preview", "", cand, agent.RiskReport{})
		if err != nil || d.Approved || d.ViaGrant {
			t.Fatalf("empty ApprovalKey must not auto-approve or accept p: d=%+v err=%v", d, err)
		}
		if !strings.Contains(out.String(), "Run this command? [y/N] ") {
			t.Fatalf("empty ApprovalKey must show [y/N]:\n%s", out.String())
		}
	})

	t.Run("ApproveFresh suspends prefix grants and denies p and s", func(t *testing.T) {
		for _, ans := range []string{"p\n", "s\n", "a\n"} {
			var out strings.Builder
			g := newApprovalGrants()
			g.grantWithLabel(grantScopeExecPrefix, cand.Key, cand.Label)
			ap := newReplApprover(newScannerSource(strings.NewReader(ans), &out), &out, false)
			ap.grants = g
			ap.allowPrefixGrants = true

			ok, err := ap.ApproveFresh(context.Background(), call1, "preview", true, agent.RiskReport{}, foreignExposure)
			if err != nil || ok {
				t.Fatalf("ApproveFresh ans=%q must deny: ok=%v err=%v", ans, ok, err)
			}
			if !strings.Contains(out.String(), "Run this command? [y/N] ") {
				t.Fatalf("ApproveFresh must show [y/N]:\n%s", out.String())
			}
		}
	})
}

func TestGrantsListingSanitizedLabelsAndSingleRevoke(t *testing.T) {
	sess := autoEditsSession()
	suppressed := &atomic.Bool{}
	sess.tofuSuppressed = suppressed
	sess.sessionRemoteGrants = map[remoteGrantKey]bool{
		{}: true,
	}

	// Seed an exact exec grant, a prefix grant with hostile control bytes, and an exact edit grant.
	exactID := sess.grants.grantWithLabel(grantScopeExec, "exec:v3:111", "run_command: curl")
	prefixID := sess.grants.grantWithLabel(grantScopeExecPrefix, "exec-prefix:v1:222", "go test\x1b[31m\nfake line")
	filesID := sess.grants.grantWithLabel(grantScopeFiles, tools.WriteClassApprovalKey, "")

	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants")
	got := out.String()
	if !strings.Contains(got, "session grants: 3\n") {
		t.Fatalf("expected 3 grants:\n%s", got)
	}
	if !strings.Contains(got, "  "+exactID+"  exact        run_command: curl\n") {
		t.Fatalf("missing exact grant line:\n%s", got)
	}
	if !strings.Contains(got, "  "+prefixID+"  exec-prefix  go test") {
		t.Fatalf("missing prefix grant line:\n%s", got)
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "\nfake line") {
		t.Fatalf("/grants leaked raw control byte or newline:\n%q", got)
	}
	if !strings.Contains(got, "  "+filesID+"  all-edits    workspace edits\n") {
		t.Fatalf("missing files grant line:\n%s", got)
	}

	// Revoke ONLY the prefix grant by ID: exact grants remain intact AND TOFU suppression is NOT triggered.
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants revoke "+prefixID)
	if !strings.Contains(out.String(), "revoked session grant "+prefixID+" (exec-prefix:") {
		t.Fatalf("unexpected revoke output:\n%s", out.String())
	}
	if sess.grants.granted(grantScopeExecPrefix, "exec-prefix:v1:222") {
		t.Fatal("revoked prefix grant must no longer be granted")
	}
	if !sess.grants.granted(grantScopeExec, "exec:v3:111") || !sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		t.Fatal("revoking one grant must leave other grants intact")
	}
	if suppressed.Load() {
		t.Fatal("/grants revoke <id> must NOT set tofuSuppressed")
	}
	if len(sess.sessionRemoteGrants) != 1 {
		t.Fatal("/grants revoke <id> must NOT revoke remote destination grants")
	}

	// Revoking an unknown or already-revoked ID fails cleanly without side effects.
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants revoke "+prefixID)
	if !strings.Contains(out.String(), "session grant not found") {
		t.Fatalf("expected not found message, got:\n%s", out.String())
	}
	if suppressed.Load() {
		t.Fatal("failed /grants revoke must not suppress TOFU")
	}

	// /grants clear still clears everything AND triggers TOFU suppression.
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants clear")
	if sess.grants.count() != 0 {
		t.Fatalf("/grants clear must drop remaining grants, got %d", sess.grants.count())
	}
	if !suppressed.Load() {
		t.Fatal("/grants clear must preserve process-local TOFU suppression")
	}
}

func TestPrefixGrantsClearedOnLifecycleBoundaries(t *testing.T) {
	for _, cmd := range []string{"/new", "/clear", "/grants clear"} {
		t.Run(cmd, func(t *testing.T) {
			sess := autoEditsSession()
			sess.grants.grantWithLabel(grantScopeExec, "exec:v3:111", "run_command: go test")
			sess.grants.grantWithLabel(grantScopeExecPrefix, "exec-prefix:v1:222", "go test")
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, cmd)
			if sess.grants.count() != 0 {
				t.Fatalf("%s left %d grants active", cmd, sess.grants.count())
			}
			if sess.grants.granted(grantScopeExecPrefix, "exec-prefix:v1:222") {
				t.Fatalf("%s left prefix grant active", cmd)
			}
		})
	}

	t.Run("successful /resume clears exact and prefix grants; failed /resume preserves them", func(t *testing.T) {
		sess := newExposureSession(t)
		seedActive(t, sess)
		savedID := sess.session.id
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/new")
		sess.grants.grantWithLabel(grantScopeExec, "exec:v3:111", "run_command: go test")
		sess.grants.grantWithLabel(grantScopeExecPrefix, "exec-prefix:v1:222", "go test")

		// Failed /resume leaves active session and grants untouched.
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/resume nonexistent-session-id")
		if sess.grants.count() != 2 || !sess.grants.granted(grantScopeExecPrefix, "exec-prefix:v1:222") {
			t.Fatalf("failed /resume must preserve grants, got count=%d", sess.grants.count())
		}

		// Successful /resume discards both exact and exec-prefix grants.
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/resume "+savedID)
		if sess.session.id != savedID {
			t.Fatalf("expected /resume to switch to %q, output:\n%s", savedID, out.String())
		}
		if sess.grants.count() != 0 || sess.grants.granted(grantScopeExecPrefix, "exec-prefix:v1:222") {
			t.Fatalf("successful /resume must clear all grants, got count=%d", sess.grants.count())
		}
	})
}

func TestPrefixApprovalEndToEndWithRealRunCommand(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("prefix grants need OS file identity (Linux and macOS)")
	}
	wsRoot := t.TempDir()
	for _, d := range []string{"pkg1", "pkg2"} {
		if err := os.MkdirAll(filepath.Join(wsRoot, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	extBin := t.TempDir()
	goPath := filepath.Join(extBin, "go")
	if err := os.WriteFile(goPath, []byte("#!/bin/sh\necho \"ran:$*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", extBin)

	execTools, err := tools.NewExecTools(wsRoot)
	if err != nil {
		t.Fatal(err)
	}

	g := newApprovalGrants()
	var out strings.Builder
	// Only ONE answer ("p\n") supplied; the second call MUST auto-approve via prefix grant.
	ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
	ap.grants = g
	ap.allowPrefixGrants = true

	call1 := goTestCall([]string{"go", "test", "./pkg1"})
	call2 := goTestCall([]string{"go", "test", "-v", "./pkg2"})
	call2.ID = "c2"

	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call1}}},
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call2}}},
		answerStep("all tests passed"),
	}}
	orch := agent.New(caller, agent.ContextManager{})
	res, err := orch.Run(context.Background(), agent.Request{
		Goal:     "run tests across packages",
		Tools:    execTools,
		Approver: ap,
		MaxSteps: 5,
	}, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("ToolCalls = %d, want 2: %+v", len(res.ToolCalls), res.ToolCalls)
	}
	if !res.ToolCalls[0].Invoked || res.ToolCalls[0].AutoApproved {
		t.Fatalf("first call must be prompted & invoked: %+v", res.ToolCalls[0])
	}
	if !res.ToolCalls[1].Invoked || !res.ToolCalls[1].AutoApproved {
		t.Fatalf("second call must be auto-approved via prefix grant & invoked: %+v", res.ToolCalls[1])
	}
	if !strings.Contains(out.String(), "[y/s/p/N]") || !strings.Contains(out.String(), "auto-approved (session prefix grant: go test)") {
		t.Fatalf("unexpected approval transcript:\n%s", out.String())
	}
}

// The session decides whether a turn may offer a prefix grant, so this runs
// whole turns on one session and changes only whether stdin is a terminal.
func TestPrefixGrantOfferedOnlyWhenStdinIsTerminal(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("prefix grants need OS file identity (Linux and macOS)")
	}
	root, extBin := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(extBin, "go"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", extBin)
	execTools, err := tools.NewExecTools(root)
	if err != nil {
		t.Fatal(err)
	}
	call := goTestCall([]string{"go", "test", "./..."})
	caller := &scriptCaller{}
	rt, err := golemruntime.New(context.Background(), golemruntime.Options{
		Root:         root,
		Profile:      golemruntime.ProfileTrusted,
		Tools:        execTools,
		Orchestrator: agent.New(caller, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	sess := &replSession{
		profile:   golemruntime.ProfileTrusted,
		mode:      modeAsk,
		runtime:   rt,
		tools:     execTools,
		root:      root,
		allowExec: true,
		grants:    newApprovalGrants(),
		maxSteps:  4,
	}
	turn := func(terminal bool) (agent.Result, string) {
		t.Helper()
		sess.stdinTerminal = terminal
		caller.responses = append(caller.responses,
			agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call}}}, answerStep("done"))
		var out strings.Builder
		res, err := runOnce(context.Background(), &out, nil, sess, "test it", newScannerSource(strings.NewReader("p\n"), &out))
		if err != nil {
			t.Fatalf("terminal=%v: %v", terminal, err)
		}
		if len(res.ToolCalls) != 1 {
			t.Fatalf("terminal=%v: ToolCalls = %+v", terminal, res.ToolCalls)
		}
		return res, out.String()
	}

	for _, pass := range []string{"before", "after"} {
		res, out := turn(false)
		if !res.ToolCalls[0].Denied || !strings.Contains(out, "[y/N/a=always this command]") {
			t.Fatalf("piped stdin %s a prefix grant exists: record=%+v\n%s", pass, res.ToolCalls[0], out)
		}
		if pass == "after" {
			break
		}
		res, out = turn(true)
		if !res.ToolCalls[0].Invoked || !strings.Contains(out, "[y/s/p/N]") {
			t.Fatalf("terminal stdin: record=%+v\n%s", res.ToolCalls[0], out)
		}
		if got := sess.grants.list(); len(got) != 1 || got[0].scope != grantScopeExecPrefix {
			t.Fatalf("terminal stdin stored %+v, want one exec-prefix grant", got)
		}
	}
}

// Every reusable answer on one session, listed the way the user reads it to
// pick an ID to revoke.
func TestGrantsListingTellsExactGrantsApart(t *testing.T) {
	secret := "Zq7Kp2Xw9Lm4" + "Rt8Vb3Nc6Hd1" // synthetic
	long := strings.Repeat("x", 120)
	execCall := func(tool, args string) provider.ToolCall {
		return provider.ToolCall{Type: "function", Function: provider.ToolCallFunction{Name: tool, Arguments: json.RawMessage(args)}}
	}
	sess := autoEditsSession()
	var out strings.Builder
	want := []string{}
	for i, tc := range []struct {
		tool, args, line string
	}{
		{"run_command", `{"argv":["go","test","./agent"]}`, "exact        run_command: go test ./agent"},
		{"run_command", `{"argv":["go","test","./golem"]}`, "exact        run_command: go test ./golem"},
		{"run_command", `{"argv":["go","test","./golem"],"timeout_seconds":30,"dir":"sub"}`, "exact        run_command (timeout: 30s, dir: sub): go test ./golem"},
		{"run_command", `{"argv":["echo","` + long + `1"]}`, "exact        run_command: echo " + long + "1"},
		{"run_command", `{"argv":["echo","` + long + `2"]}`, "exact        run_command: echo " + long + "2"},
		{"run_command", `{"argv":["tool","--token","` + secret + `","\u001b[31m"]}`, `exact        run_command: tool --token [REDACTED_SECRET] "\x1b[31m"`},
		{"start_command", `{"argv":["npm","run","dev"]}`, "exact        start_command: npm run dev"},
		{"write_file", `{"path":"a.txt"}`, "all-edits    workspace edits"},
	} {
		ap := newReplApprover(newScannerSource(strings.NewReader("a\n"), &out), &out, false)
		ap.grants = sess.grants
		d, err := ap.ApproveWithRisk(context.Background(), execCall(tc.tool, tc.args), "preview", fmt.Sprintf("key-%d", i), agent.RiskReport{})
		if err != nil || !d.Approved {
			t.Fatalf("%s: d=%+v err=%v", tc.line, d, err)
		}
		want = append(want, fmt.Sprintf("  g%d  %s\n", i+1, tc.line))
	}
	got := slashOutput(t, sess, "/grants")
	if !strings.HasSuffix(got, strings.Join(want, "")) {
		t.Fatalf("/grants =\n%s\nwant the lines\n%s", got, strings.Join(want, ""))
	}
	if got := slashOutput(t, sess, "/grants revoke g8"); got != "revoked session grant g8 (all-edits: workspace edits)\n" {
		t.Fatalf("revoke g8 = %q", got)
	}
	if got := slashOutput(t, sess, "/grants revoke g2"); got != "revoked session grant g2 (exact: run_command: go test ./golem)\n" {
		t.Fatalf("revoke g2 = %q", got)
	}
}

// The question must stay short enough to read, but the listing must not cut
// the part that tells two grants apart.
func TestLongPrefixLabelIsCutOnlyInThePrompt(t *testing.T) {
	label := "go test (dir: " + strings.Repeat("d", 120) + "/end)"
	cand := &agent.ApprovalCandidate{Key: "exec-prefix:v1:long", Label: label}
	var out strings.Builder
	sess := autoEditsSession()
	ap := newReplApprover(newScannerSource(strings.NewReader("p\n"), &out), &out, false)
	ap.grants, ap.allowPrefixGrants = sess.grants, true
	d, err := ap.ApproveWithPrefix(context.Background(), goTestCall([]string{"go", "test", "."}), "preview", "exec:v3:1", cand, agent.RiskReport{})
	if err != nil || !d.Approved {
		t.Fatalf("d=%+v err=%v", d, err)
	}
	if strings.Contains(out.String(), "/end)") || !strings.Contains(out.String(), "ddd... — runs changed workspace test code this session) ") {
		t.Fatalf("prompt must cut a long label:\n%s", out.String())
	}
	if got := slashOutput(t, sess, "/grants"); !strings.Contains(got, "exec-prefix  "+label+"\n") {
		t.Fatalf("/grants must list the whole label:\n%s", got)
	}
}
