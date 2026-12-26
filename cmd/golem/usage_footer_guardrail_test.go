package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestPerTurnFooter_FormattingAndDegradationRules(t *testing.T) {
	cachedRate := 0.50
	prices := map[string]*config.ModelPrice{
		"cloud/sonnet": {Input: 3.00, CachedInput: &cachedRate, Output: 15.00},
		"local/qwen":   {Input: 0.0, Output: 0.0},
	}

	step := func(prov, model string, u provider.Usage) agent.StepRecord {
		return agent.StepRecord{
			Response:     provider.ChatResponse{Usage: u},
			RouteOutcome: &provider.RouteOutcome{ActualModel: provider.ModelKey{Provider: prov, Model: model}},
		}
	}

	t.Run("priced turn with cache hit percentage", func(t *testing.T) {
		// 8 steps totaling 324,000 tokens (300k prompt with 234k cached = 78%, 24k output?
		// Check cost: (66k * 3 + 234k * 0.5 + 7k * 15)/1e6 = (0.198 + 0.117 + 0.105) = $0.42
		var steps []agent.StepRecord
		for range 8 {
			steps = append(steps, step("cloud", "sonnet", provider.Usage{
				PromptTokens:               37_500,
				CachedPromptTokens:         29_250,
				CachedPromptTokensReported: true,
				CompletionTokens:           875,
			}))
		}
		var buf bytes.Buffer
		r := newRenderer(&buf, false, 16, func() time.Time { return time.Unix(0, 0) }, false)
		r.finalFooter(agent.Result{
			Answer:     "all good",
			Steps:      steps,
			StopReason: agent.Completed,
		}, 42300*time.Millisecond, prices)
		want := "done · 8 steps · 42.3s · 307k tok · cache 78% · ~$0.42\n"
		if buf.String() != want {
			t.Errorf("footer = %q, want %q", buf.String(), want)
		}
	})

	t.Run("zero-priced local model shows ~$0.00", func(t *testing.T) {
		var buf bytes.Buffer
		r := newRenderer(&buf, false, 16, func() time.Time { return time.Unix(0, 0) }, false)
		r.finalFooter(agent.Result{
			Answer: "ok",
			Steps: []agent.StepRecord{
				step("local", "qwen", provider.Usage{
					PromptTokens:               2000,
					CachedPromptTokens:         1000,
					CachedPromptTokensReported: true,
					CompletionTokens:           500,
				}),
			},
			StopReason: agent.Completed,
		}, 1500*time.Millisecond, prices)
		want := "done · 1 step · 1.5s · 2.5k tok · cache 50% · ~$0.00\n"
		if buf.String() != want {
			t.Errorf("footer = %q, want %q", buf.String(), want)
		}
	})

	t.Run("partial cache reporting, child coverage unknown, partial cost, and unreliable usage", func(t *testing.T) {
		var steps []agent.StepRecord
		for i := range 8 {
			u := provider.Usage{PromptTokens: 10_000, CompletionTokens: 1_000}
			if i < 5 {
				u.CachedPromptTokens = 5_000
				u.CachedPromptTokensReported = true
			}
			if i == 7 {
				// Unreliable: missing prompt tokens on unpriced fallback model.
				steps = append(steps, step("other", "unpriced", provider.Usage{PromptTokens: 0, CompletionTokens: 100}))
				continue
			}
			steps = append(steps, step("cloud", "sonnet", u))
		}
		var buf bytes.Buffer
		r := newRenderer(&buf, false, 16, func() time.Time { return time.Unix(0, 0) }, false)
		r.finalFooter(agent.Result{
			Answer:          "done",
			Steps:           steps,
			DescendantUsage: &provider.Usage{PromptTokens: 5_000, CompletionTokens: 500},
			StopReason:      agent.Completed,
		}, 10*time.Second, prices)
		got := buf.String()
		for _, wantSub := range []string{
			"(5/8 reported)",
			"(child coverage unknown)",
			"(partial)",
			"usage unreliable (1)",
		} {
			if !strings.Contains(got, wantSub) {
				t.Errorf("footer %q missing %q", got, wantSub)
			}
		}
	})

	t.Run("footer stays per-turn while /context keeps cumulative totals", func(t *testing.T) {
		ledger := newUsageLedger(prices)
		turn1 := agent.Result{
			Answer: "first",
			Steps: []agent.StepRecord{
				step("cloud", "sonnet", provider.Usage{PromptTokens: 100_000, CompletionTokens: 10_000}),
			},
		}
		turn2 := agent.Result{
			Answer: "second",
			Steps: []agent.StepRecord{
				step("cloud", "sonnet", provider.Usage{PromptTokens: 50_000, CompletionTokens: 5_000}),
			},
		}
		ledger.addRun(turn1)
		ledger.addRun(turn2)

		var buf bytes.Buffer
		r := newRenderer(&buf, false, 16, func() time.Time { return time.Unix(0, 0) }, false)
		r.finalFooter(turn2, 2*time.Second, prices)
		if !strings.Contains(buf.String(), "55k tok") {
			t.Errorf("turn2 footer should report per-turn 55k tok, got %q", buf.String())
		}
		ctxLines := strings.Join(ledger.render(), "\n")
		if !strings.Contains(ctxLines, "input 150000 tok") {
			t.Errorf("/context should report cumulative 150000 input tok, got:\n%s", ctxLines)
		}
	})
}

func TestGuardrailPrecedenceAndFlagValidation(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	floatPtr := func(v float64) *float64 { return &v }

	t.Run("built-in defaults when neither CLI nor profile set", func(t *testing.T) {
		tok, cost := resolveUsageGuardrails(flags{}, nil)
		if tok != 1_000_000 || cost != 2.00 {
			t.Fatalf("got (%d, %.2f), want (1000000, 2.00)", tok, cost)
		}
	})

	t.Run("profile defaults override built-in including 0 disable", func(t *testing.T) {
		cfg := &config.Config{Golem: &config.GolemDefaults{
			WarnTokens:  intPtr(500_000),
			WarnCostUSD: floatPtr(0),
		}}
		tok, cost := resolveUsageGuardrails(flags{}, cfg)
		if tok != 500_000 || cost != 0 {
			t.Fatalf("got (%d, %.2f), want (500000, 0.00)", tok, cost)
		}
	})

	t.Run("explicit CLI overrides profile defaults including 0 disable", func(t *testing.T) {
		cfg := &config.Config{Golem: &config.GolemDefaults{
			WarnTokens:  intPtr(500_000),
			WarnCostUSD: floatPtr(5.00),
		}}
		cli := flags{warnTokens: 0, warnTokensSet: true, warnCostUSD: 1.25, warnCostSet: true}
		tok, cost := resolveUsageGuardrails(cli, cfg)
		if tok != 0 || cost != 1.25 {
			t.Fatalf("got (%d, %.2f), want (0, 1.25)", tok, cost)
		}
	})

	t.Run("flag parsing and negative/NaN validation", func(t *testing.T) {
		f, err := parseFlags([]string{"-warn-tokens", "250000", "-warn-cost", "0.75"})
		if err != nil {
			t.Fatalf("parseFlags: %v", err)
		}
		if !f.warnTokensSet || f.warnTokens != 250_000 || !f.warnCostSet || f.warnCostUSD != 0.75 {
			t.Fatalf("parsed flags = %+v", f)
		}
		if err := validateFlags(f); err != nil {
			t.Fatalf("validateFlags valid: %v", err)
		}
		if err := validateFlags(flags{warnTokens: -1, warnTokensSet: true}); err == nil {
			t.Error("expected error for negative -warn-tokens")
		}
		if err := validateFlags(flags{warnCostUSD: -0.5, warnCostSet: true}); err == nil {
			t.Error("expected error for negative -warn-cost")
		}
		if err := validateFlags(flags{warnCostUSD: math.NaN(), warnCostSet: true}); err == nil {
			t.Error("expected error for NaN -warn-cost")
		}
		if err := validateFlags(flags{warnCostUSD: math.Inf(1), warnCostSet: true}); err == nil {
			t.Error("expected error for Inf -warn-cost")
		}
	})
}

func TestUsageGuardrail_InteractiveTTY_HeadlessAndPipedREPL(t *testing.T) {
	makeToolStep := func(id string, prompt, comp int) agent.ModelResult {
		return agent.ModelResult{
			Response: provider.ChatResponse{
				ToolCalls: []provider.ToolCall{{
					ID:   id,
					Type: "function",
					Function: provider.ToolCallFunction{
						Name:      "read_file",
						Arguments: json.RawMessage(`{"path":"a.txt"}`),
					},
				}},
				Done:  true,
				Usage: provider.Usage{PromptTokens: prompt, CompletionTokens: comp, TotalTokens: prompt + comp},
			},
			RouteOutcome: &provider.RouteOutcome{
				ActualModel: provider.ModelKey{Provider: "cloud", Model: "expensive"},
			},
		}
	}
	prices := map[string]*config.ModelPrice{
		"cloud/expensive": {Input: 10.0, Output: 20.0},
	}

	t.Run("interactive TTY y advances +1x and N stops with usage_limit_reached", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Step 1: 110k tokens -> crosses 100k limit -> user says y -> limit advances to 200k.
		// Step 2: +100k = 210k tokens -> crosses 200k limit -> user says n -> stops with usage_limit_reached.
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			makeToolStep("c1", 100_000, 10_000),
			makeToolStep("c2", 90_000, 10_000),
			textAnswerStep("should not run"),
		}}
		sess := newStepCapTestSession(t, caller, root, 5)
		sess.stdinTerminal = true
		sess.warnTokens = 100_000
		sess.warnCostUSD = 0
		sess.usage = newUsageLedger(prices)

		var out, stderr strings.Builder
		sess.stderr = &stderr
		src := newScannerSource(strings.NewReader("go\ny\nn\n"), &out)
		if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
			t.Fatalf("runREPL: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "(limit 100k) — continue? [y/N]") {
			t.Errorf("missing first 100k prompt:\n%s", got)
		}
		if !strings.Contains(got, "(limit 200k) — continue? [y/N]") {
			t.Errorf("missing +1x advanced 200k prompt:\n%s", got)
		}
		if !strings.Contains(got, "stopped: usage_limit_reached") {
			t.Errorf("missing stopped: usage_limit_reached:\n%s", got)
		}
		if len(caller.reqs) != 2 {
			t.Errorf("model calls = %d, want 2", len(caller.reqs))
		}
	})

	t.Run("interactive TTY cost threshold advances +1x on y and stops on Enter", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 200k prompt @ $10/1M = $2.00 per step.
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			makeToolStep("c1", 200_000, 0),
			makeToolStep("c2", 200_000, 0),
			textAnswerStep("should not run"),
		}}
		sess := newStepCapTestSession(t, caller, root, 5)
		sess.stdinTerminal = true
		sess.warnTokens = 0
		sess.warnCostUSD = 2.00
		sess.usage = newUsageLedger(prices)

		var out strings.Builder
		src := newScannerSource(strings.NewReader("go\ny\n\n"), &out)
		if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
			t.Fatalf("runREPL: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "(limit $2.00) — continue? [y/N]") {
			t.Errorf("missing $2.00 prompt:\n%s", got)
		}
		if !strings.Contains(got, "(limit $4.00) — continue? [y/N]") {
			t.Errorf("missing +1x $4.00 prompt:\n%s", got)
		}
		if !strings.Contains(got, "stopped: usage_limit_reached") {
			t.Errorf("missing stopped: usage_limit_reached:\n%s", got)
		}
		if len(caller.reqs) != 2 {
			t.Errorf("model calls = %d, want 2", len(caller.reqs))
		}
	})

	t.Run("piped REPL (!stdinTerminal) emits one advisory stderr warning and continues without prompting (and tightens #947)", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 2 tool steps + soft-land summary at maxSteps=2; crosses both token and cost limits on step 1.
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			makeToolStep("c1", 200_000, 0),
			makeToolStep("c2", 200_000, 0),
			textAnswerStep("piped summary"),
		}}
		sess := newStepCapTestSession(t, caller, root, 2)
		sess.stdinTerminal = false // piped REPL!
		sess.warnTokens = 100_000
		sess.warnCostUSD = 1.50
		sess.usage = newUsageLedger(prices)

		var out, stderr strings.Builder
		sess.stderr = &stderr
		src := newScannerSource(strings.NewReader("go\n"), &out)
		if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
			t.Fatalf("runREPL: %v", err)
		}
		if strings.Contains(out.String(), "continue? [y/N]") {
			t.Errorf("piped REPL must never prompt interactively for usage guardrail:\n%s", out.String())
		}
		if strings.Contains(out.String(), "Reached step limit") {
			t.Errorf("piped REPL must never prompt interactively for #947 step cap:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "piped summary") {
			t.Errorf("piped REPL did not complete turn cleanly:\n%s", out.String())
		}
		errText := stderr.String()
		if strings.Count(errText, "soft limit 100k") != 1 {
			t.Errorf("expected exactly 1 token warning on stderr, got:\n%s", errText)
		}
		if strings.Count(errText, "soft limit $1.50") != 1 {
			t.Errorf("expected exactly 1 cost warning on stderr, got:\n%s", errText)
		}
	})

	t.Run("headless -p emits one advisory stderr warning per threshold and continues", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0o644); err != nil {
			t.Fatal(err)
		}
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			makeToolStep("c1", 200_000, 0),
			makeToolStep("c2", 200_000, 0),
			textAnswerStep("headless final answer"),
		}}
		sess := newStepCapTestSession(t, caller, root, 5)
		sess.stdinTerminal = false
		sess.warnTokens = 100_000
		sess.warnCostUSD = 1.50
		sess.usage = newUsageLedger(prices)

		var stdout, stderr strings.Builder
		sess.stderr = &stderr
		if err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "go"); err != nil {
			t.Fatalf("runOneShot: %v\nstderr:\n%s", err, stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "headless final answer" {
			t.Errorf("stdout = %q, want headless final answer", stdout.String())
		}
		errText := stderr.String()
		if strings.Count(errText, "soft limit 100k") != 1 {
			t.Errorf("expected exactly 1 token warning on stderr, got:\n%s", errText)
		}
		if strings.Count(errText, "soft limit $1.50") != 1 {
			t.Errorf("expected exactly 1 cost warning on stderr, got:\n%s", errText)
		}
	})

	t.Run("unpriced or unreliable usage never triggers cost guardrail", func(t *testing.T) {
		ev := agent.BeforeNextCallEvent{
			StepsUsed: 1,
			Steps: []agent.StepRecord{
				{
					// Unreliable: negative completion tokens on priced model
					Response:     provider.ChatResponse{Usage: provider.Usage{PromptTokens: 500_000, CompletionTokens: -1}},
					RouteOutcome: &provider.RouteOutcome{ActualModel: provider.ModelKey{Provider: "cloud", Model: "expensive"}},
				},
				{
					// Unpriced model
					Response:     provider.ChatResponse{Usage: provider.Usage{PromptTokens: 500_000, CompletionTokens: 100_000}},
					RouteOutcome: &provider.RouteOutcome{ActualModel: provider.ModelKey{Provider: "other", Model: "free"}},
				},
			},
			DescendantUsage: &provider.Usage{PromptTokens: 100_000, CompletionTokens: 50_000},
		}
		tokens, cost, hasPriced := evaluateTurnGuardrailUsage(ev, prices)
		if tokens != 1_250_000 {
			t.Errorf("clamped tokens = %d, want 1250000", tokens)
		}
		if hasPriced || cost != 0 {
			t.Errorf("reliable priced cost = (%.4f, %v), want (0, false)", cost, hasPriced)
		}
	})
}

func TestAgentFlow_LeavesOnBeforeNextCallUnset(t *testing.T) {
	// Verify AgentFlow author and task step runner sources never wire
	// OnBeforeNextCall (Design Lock #946 item 3).
	for _, file := range []string{"agentflow_author.go", "agentflow_driver.go", "agentflow_parallel.go"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if strings.Contains(string(b), "OnBeforeNextCall") {
			t.Errorf("%s references OnBeforeNextCall; AgentFlow must leave the hook unset", file)
		}
	}
}

func TestFormatCompactTokens_BoundaryRounding(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{0, "0"},
		{999, "999"},
		{1_000, "1k"},
		{1_500, "1.5k"},
		{9_999, "10k"},
		{324_000, "324k"},
		{999_999, "1M"},
		{1_000_000, "1M"},
		{1_250_000, "1.2M"},
	}
	for _, tc := range cases {
		if got := formatCompactTokens(tc.in); got != tc.want {
			t.Errorf("formatCompactTokens(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUseReevaluatesUsageGuardrails(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "chat-a"), newUseServer(t, "chat-b")
	withWarn := func(tok int, cost float64) func(map[string]any) {
		return func(m map[string]any) {
			m["golem"] = map[string]any{"warn_tokens": tok, "warn_cost_usd": cost}
		}
	}
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", withWarn(250_000, 0.50)))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", withWarn(0, 5.00)))
	_, _, sess := runUseSession(t, root, []string{"-use", "user/alpha", "-no-session"},
		useStep{line: "/use user/beta"},
		useStep{line: "/exit"},
	)
	if sess.warnTokens != 0 || sess.warnCostUSD != 5.00 {
		t.Fatalf("after /use beta: warnTokens=%d warnCostUSD=%.2f, want 0 / 5.00", sess.warnTokens, sess.warnCostUSD)
	}
	// Explicit CLI overrides survive /use switches.
	_, _, sessCLI := runUseSession(t, root, []string{"-use", "user/alpha", "-no-session", "-warn-tokens", "123456", "-warn-cost", "0"},
		useStep{line: "/use user/beta"},
		useStep{line: "/exit"},
	)
	if sessCLI.warnTokens != 123456 || sessCLI.warnCostUSD != 0 {
		t.Fatalf("explicit CLI after /use beta: warnTokens=%d warnCostUSD=%.2f, want 123456 / 0.00", sessCLI.warnTokens, sessCLI.warnCostUSD)
	}
}
