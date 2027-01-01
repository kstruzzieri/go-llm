package agenttrace

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestTelemetrySinkOnInterception_ExactBytes(t *testing.T) {
	var _ agent.InterceptionObserver = (*TelemetrySink)(nil)

	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	started := time.Unix(0, 0).UTC()
	sink, err := NewTelemetrySink(path, "run1", started, func() time.Time { return started })
	if err != nil {
		t.Fatalf("NewTelemetrySink: %v", err)
	}

	ev := agent.InterceptionEvent{
		Step:    0,
		Hook:    agent.HookInput,
		Verdict: agent.VerdictTag,
		Findings: []agent.Finding{{
			Interceptor: "zero_width",
			Rule:        "zero_width",
			Verdict:     agent.VerdictTag,
			Risk:        30,
			Detail:      "SECRET-detail-must-not-leak: 1 zero-width code point(s), first U+200B",
			Origin:      agent.OriginWorkspace,
			Hook:        agent.HookInput,
			Step:        0,
			Target:      agent.TargetMessage,
			StateIndex:  2,
			ToolCallID:  "call-1",
			Group:       -1,
			Alternative: -1,
		}},
		Risk:       agent.RiskReport{Score: 30},
		ToolCallID: "call-1",
	}
	if err := sink.OnInterception(context.Background(), ev); err != nil {
		t.Fatalf("OnInterception: %v", err)
	}
	if err := sink.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	const want = `{"schema_version":2,"run_id":"run1","span_id":"run1-interception-0-0","parent_id":"run1-run","kind":"interception","step":0,"started_at":"1970-01-01T00:00:00Z","hook":"input","verdict":"tag","risk_contribution":30,"tool_call_id":"call-1","findings":[{"interceptor":"zero_width","rule":"zero_width","verdict":"tag","risk":30,"target":"message","tool_call_id":"call-1"}]}` + "\n"
	if string(raw) != want {
		t.Fatalf("interception span =\n%s\nwant\n%s", raw, want)
	}
}

func TestTelemetrySinkOnInterception_MultipleHooksAndEdgeCases(t *testing.T) {
	t.Run("multiple findings in one hook and sequence across steps", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		started := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		sink, err := NewTelemetrySink(path, "runM", started, func() time.Time { return started })
		if err != nil {
			t.Fatalf("NewTelemetrySink: %v", err)
		}
		ctx := context.Background()

		// Empty findings is a no-op.
		if err := sink.OnInterception(ctx, agent.InterceptionEvent{Step: 0, Hook: agent.HookInput}); err != nil {
			t.Fatalf("empty OnInterception: %v", err)
		}

		// Step 0, invocation 0: HookToolCall with two findings.
		if err := sink.OnInterception(ctx, agent.InterceptionEvent{
			Step:    0,
			Hook:    agent.HookToolCall,
			Verdict: agent.VerdictBlock,
			Findings: []agent.Finding{
				{Interceptor: "invariants", Rule: "credential_path", Verdict: agent.VerdictBlock, Risk: 100, Detail: "SECRET-1", Target: agent.TargetToolCall, ToolCallID: "call-a"},
				{Interceptor: "egress", Rule: "network", Verdict: agent.VerdictTag, Risk: 20, Detail: "SECRET-2", Target: agent.TargetToolCall, ToolCallID: "call-a"},
			},
			ToolCallID: "call-a",
		}); err != nil {
			t.Fatalf("OnInterception 0-0: %v", err)
		}

		// Step 0, invocation 1: HookOutput targeting one tool call (span ToolCallID empty, finding ToolCallID set).
		if err := sink.OnInterception(ctx, agent.InterceptionEvent{
			Step:    0,
			Hook:    agent.HookOutput,
			Verdict: agent.VerdictBlock,
			Findings: []agent.Finding{
				{Interceptor: "secrets", Rule: "sensitive_github_token", Verdict: agent.VerdictBlock, Risk: 100, Detail: "SECRET-3", Target: agent.TargetOutputToolCall, ToolCallID: "call-b"},
			},
		}); err != nil {
			t.Fatalf("OnInterception 0-1: %v", err)
		}

		// Step 1, invocation 0: sequence resets for step 1.
		if err := sink.OnInterception(ctx, agent.InterceptionEvent{
			Step:    1,
			Hook:    agent.HookInput,
			Verdict: agent.VerdictTag,
			Findings: []agent.Finding{
				{Interceptor: "encoding", Rule: "base64", Verdict: agent.VerdictTag, Risk: 35, Detail: "SECRET-4", Target: agent.TargetAlternative, ToolCallID: "call-c"},
			},
			ToolCallID: "call-c",
		}); err != nil {
			t.Fatalf("OnInterception 1-0: %v", err)
		}

		if err := sink.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		for _, leak := range []string{"SECRET-1", "SECRET-2", "SECRET-3", "SECRET-4"} {
			if strings.Contains(string(raw), leak) {
				t.Fatalf("telemetry leaked %q:\n%s", leak, raw)
			}
		}

		spans := readSpans(t, path)
		if len(spans) != 3 {
			t.Fatalf("got %d spans, want 3: %+v", len(spans), spans)
		}
		if spans[0]["span_id"] != "runM-interception-0-0" || spans[0]["risk_contribution"] != float64(120) || spans[0]["hook"] != "tool_call" || spans[0]["verdict"] != "block" {
			t.Errorf("span 0 = %+v", spans[0])
		}
		if f0, ok := spans[0]["findings"].([]any); !ok || len(f0) != 2 {
			t.Errorf("span 0 findings = %+v, want 2", spans[0]["findings"])
		}
		if spans[1]["span_id"] != "runM-interception-0-1" || spans[1]["hook"] != "output" {
			t.Errorf("span 1 = %+v", spans[1])
		}
		if _, hasCallID := spans[1]["tool_call_id"]; hasCallID {
			t.Errorf("span 1 should omit empty span tool_call_id: %+v", spans[1])
		}
		f1 := spans[1]["findings"].([]any)[0].(map[string]any)
		if f1["target"] != "output_tool_call" || f1["tool_call_id"] != "call-b" {
			t.Errorf("span 1 finding = %+v", f1)
		}
		if spans[2]["span_id"] != "runM-interception-1-0" || spans[2]["step"] != float64(1) {
			t.Errorf("span 2 = %+v", spans[2])
		}
		f2 := spans[2]["findings"].([]any)[0].(map[string]any)
		if f2["target"] != "alternative" {
			t.Errorf("span 2 finding target = %v, want alternative", f2["target"])
		}
	})

	t.Run("zero clock omits started_at", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		sink, err := NewTelemetrySink(path, "runZ", time.Unix(0, 0), func() time.Time { return time.Time{} })
		if err != nil {
			t.Fatalf("NewTelemetrySink: %v", err)
		}
		_ = sink.OnInterception(context.Background(), agent.InterceptionEvent{
			Step:    0,
			Hook:    agent.HookInput,
			Verdict: agent.VerdictTag,
			Findings: []agent.Finding{
				{Interceptor: "zero_width", Rule: "zero_width", Verdict: agent.VerdictTag, Risk: 30, Target: agent.TargetMessage},
			},
		})
		_ = sink.Close()
		raw, _ := os.ReadFile(path)
		if strings.Contains(string(raw), `"started_at"`) {
			t.Fatalf("zero clock must omit started_at:\n%s", raw)
		}
	})

	t.Run("write error is swallowed and retained on Finish", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		sink, err := NewTelemetrySink(path, "runErr", time.Unix(0, 0), time.Now)
		if err != nil {
			t.Fatalf("NewTelemetrySink: %v", err)
		}
		_ = sink.Close()
		if err := sink.OnInterception(context.Background(), agent.InterceptionEvent{
			Step:    0,
			Hook:    agent.HookInput,
			Verdict: agent.VerdictTag,
			Findings: []agent.Finding{
				{Interceptor: "zero_width", Rule: "zero_width", Verdict: agent.VerdictTag, Risk: 30, Target: agent.TargetMessage},
			},
		}); err != nil {
			t.Fatalf("OnInterception returned %v, want nil (best-effort)", err)
		}
		if err := sink.Finish(agent.Result{}, "completed"); err == nil {
			t.Fatal("Finish returned nil after write failure, want retained error")
		}
	})
}

func TestTelemetrySinkOnInterception_SanitizesSensitiveValues(t *testing.T) {
	openAIKey := "sk-" + strings.Repeat("a8Bc7De9", 3)
	githubKey := "ghp_" + strings.Repeat("Xy92Zk10", 5)
	githubPAT := "github_pat_" + strings.Repeat("Qr71Mn48", 3)
	gitlabKey := "glpat-" + strings.Repeat("Kj83Lp29", 3)
	slackKey := "xoxb-" + strings.Repeat("91827364", 2)
	assignSecret := "Ab3Cd5Ef7Gh9Ij1Kl3Mn5Op7"
	configuredSecret := "CUSTOM-CFG-SECRET-9876543210"
	detailSecret := "DETAIL-PAYLOAD-SHOULD-NEVER-APPEAR"

	path := filepath.Join(t.TempDir(), "telemetry.jsonl")
	started := time.Unix(0, 0).UTC()
	sink, err := NewTelemetrySink(path, "runSec", started, func() time.Time { return started })
	if err != nil {
		t.Fatalf("NewTelemetrySink: %v", err)
	}
	ctx := context.Background()

	// Direct unnormalized call with secrets in ToolCallID, Rule, Interceptor, and Detail.
	_ = sink.OnInterception(ctx, agent.InterceptionEvent{
		Step:    0,
		Hook:    agent.HookInput,
		Verdict: agent.VerdictBlock,
		Findings: []agent.Finding{
			{
				Interceptor: "secrets",
				Rule:        "sensitive_" + openAIKey,
				Verdict:     agent.VerdictBlock,
				Risk:        999,
				Detail:      detailSecret + " " + githubKey,
				Target:      agent.TargetMessage,
				ToolCallID:  openAIKey,
			},
			{
				Interceptor: "",
				Rule:        "\n\t",
				Verdict:     agent.VerdictTag,
				Risk:        -15,
				Detail:      detailSecret,
				Target:      agent.TargetNone,
				ToolCallID:  githubKey,
			},
			{
				Interceptor: "custom",
				Rule:        "prefix_" + githubKey,
				Verdict:     agent.VerdictTag,
				Risk:        10,
				Detail:      detailSecret,
				Target:      agent.TargetToolCall,
				ToolCallID:  "prose with spaces\nand newlines " + strings.Repeat("x", 200),
			},
			{
				// Hyphen-prefixed tokens must not hide behind '-' word boundaries.
				Interceptor: "rule-" + openAIKey,
				Rule:        "call-" + gitlabKey,
				Verdict:     agent.VerdictTag,
				Risk:        15,
				Target:      agent.TargetToolCall,
				ToolCallID:  "call-" + openAIKey,
			},
			{
				Interceptor: "custom",
				Rule:        "call-" + slackKey,
				Verdict:     agent.VerdictTag,
				Risk:        15,
				Target:      agent.TargetToolCall,
				ToolCallID:  "call-" + gitlabKey,
			},
			{
				Interceptor: "custom",
				Rule:        "call-token=" + assignSecret,
				Verdict:     agent.VerdictTag,
				Risk:        15,
				Target:      agent.TargetToolCall,
				ToolCallID:  "call-token=" + assignSecret,
			},
			{
				// Oversized (>maxSecretSuffixScanBytes) unnormalized rule where a
				// delimited secret straddles the 64-byte truncation boundary.
				Interceptor: "custom",
				Rule:        "rule_prefix_1234567890_1234567890_1234567_" + githubPAT + strings.Repeat("z", 260),
				Verdict:     agent.VerdictTag,
				Risk:        15,
				Target:      agent.TargetMessage,
				ToolCallID:  "call-" + slackKey,
			},
		},
		ToolCallID: "call-" + openAIKey,
	})

	// ConfiguredSecrets block must suppress even non-pattern-matched ToolCallIDs.
	_ = sink.OnInterception(ctx, agent.InterceptionEvent{
		Step:    1,
		Hook:    agent.HookToolCall,
		Verdict: agent.VerdictBlock,
		Findings: []agent.Finding{
			{
				Interceptor: "configured_secrets",
				Rule:        "configured_secret",
				Verdict:     agent.VerdictBlock,
				Risk:        100,
				Detail:      configuredSecret,
				Target:      agent.TargetToolCall,
				ToolCallID:  configuredSecret,
			},
		},
		ToolCallID: configuredSecret,
	})
	_ = sink.Close()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, secret := range []string{openAIKey, githubKey, githubPAT, "github_pat_Qr71", gitlabKey, slackKey, assignSecret, configuredSecret, detailSecret} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("telemetry leaked %q:\n%s", secret, raw)
		}
	}

	spans := readSpans(t, path)
	if len(spans) != 2 {
		t.Fatalf("got %d spans, want 2", len(spans))
	}
	f0 := spans[0]["findings"].([]any)
	first := f0[0].(map[string]any)
	second := f0[1].(map[string]any)
	third := f0[2].(map[string]any)
	fourth := f0[3].(map[string]any)
	fifth := f0[4].(map[string]any)
	sixth := f0[5].(map[string]any)
	seventh := f0[6].(map[string]any)
	if first["rule"] != "redacted" || first["risk"] != float64(100) {
		t.Errorf("first finding = %+v, want redacted rule and clamped risk 100", first)
	}
	if _, hasID := first["tool_call_id"]; hasID {
		t.Errorf("secret tool_call_id should be omitted: %+v", first)
	}
	if second["interceptor"] != "unknown" || second["rule"] != "unspecified" || second["risk"] != float64(0) {
		t.Errorf("second finding = %+v, want unknown/unspecified/0", second)
	}
	if third["rule"] != "redacted" {
		t.Errorf("third finding = %+v, want redacted rule", third)
	}
	if _, hasID := third["tool_call_id"]; hasID {
		t.Errorf("oversized/whitespace tool_call_id should be omitted: %+v", third)
	}
	if fourth["interceptor"] != "redacted" || fourth["rule"] != "redacted" {
		t.Errorf("fourth finding = %+v, want redacted interceptor and rule", fourth)
	}
	if _, hasID := fourth["tool_call_id"]; hasID {
		t.Errorf("hyphen-prefixed OpenAI tool_call_id should be omitted: %+v", fourth)
	}
	if fifth["rule"] != "redacted" {
		t.Errorf("fifth finding = %+v, want redacted rule", fifth)
	}
	if _, hasID := fifth["tool_call_id"]; hasID {
		t.Errorf("hyphen-prefixed GitLab tool_call_id should be omitted: %+v", fifth)
	}
	if sixth["rule"] != "redacted" {
		t.Errorf("sixth finding = %+v, want redacted rule", sixth)
	}
	if _, hasID := sixth["tool_call_id"]; hasID {
		t.Errorf("hyphen-prefixed assignment tool_call_id should be omitted: %+v", sixth)
	}
	if seventh["rule"] != "redacted" {
		t.Errorf("seventh finding = %+v, want redacted rule", seventh)
	}
	if _, hasID := seventh["tool_call_id"]; hasID {
		t.Errorf("hyphen-prefixed Slack tool_call_id should be omitted: %+v", seventh)
	}
	if _, hasID := spans[0]["tool_call_id"]; hasID {
		t.Errorf("span 0 secret tool_call_id should be omitted: %+v", spans[0])
	}
	if _, hasID := spans[1]["tool_call_id"]; hasID {
		t.Errorf("span 1 configured_secrets tool_call_id should be omitted: %+v", spans[1])
	}
}

type scriptedCaller struct {
	responses []agent.ModelResult
	i         int
}

func (c *scriptedCaller) Chat(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if c.i >= len(c.responses) {
		return agent.ModelResult{Response: provider.ChatResponse{Content: "done"}}, nil
	}
	r := c.responses[c.i]
	c.i++
	return r, nil
}

type originStubTool struct {
	name    string
	origin  agent.Origin
	content string
}

func (t originStubTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: t.name, Description: "stub", Parameters: json.RawMessage(`{"type":"object"}`)}
}
func (originStubTool) Effect() agent.Effect { return agent.Effect{Class: agent.Read} }
func (t originStubTool) Origin() agent.Origin {
	return t.origin
}
func (t originStubTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: t.content}, nil
}

func TestTelemetrySinkOnInterception_RealOrchestratorIntegration(t *testing.T) {
	fixedClock := func() time.Time { return time.Unix(0, 0).UTC() }

	runWith := func(t *testing.T, ic []agent.Interceptor, toolContent string, toolArgs string, origin agent.Origin) ([]byte, agent.Result, error) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		sink, err := NewTelemetrySink(path, "run-int", fixedClock(), fixedClock)
		if err != nil {
			t.Fatalf("NewTelemetrySink: %v", err)
		}
		caller := &scriptedCaller{responses: []agent.ModelResult{
			{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
				ID: "call-1",
				Function: provider.ToolCallFunction{
					Name:      "read_doc",
					Arguments: json.RawMessage(toolArgs),
				},
			}}}},
			{Response: provider.ChatResponse{Content: "all done"}},
		}}
		var opts []agent.Option
		if len(ic) > 0 {
			opts = append(opts, agent.WithInterceptors(ic...))
		}
		orch := agent.New(caller, agent.ContextManager{}, opts...)
		res, runErr := orch.Run(context.Background(), agent.Request{
			Goal:  "inspect doc",
			Tools: []agent.Tool{originStubTool{name: "read_doc", origin: origin, content: toolContent}},
		}, sink)
		status := "completed"
		if runErr != nil {
			status = "error"
		}
		if err := sink.Finish(res, status); err != nil {
			t.Fatalf("Finish: %v", err)
		}
		if err := sink.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		return raw, res, runErr
	}

	// Normalize non-deterministic timing fields (started_at / duration_ms) emitted
	// by Orchestrator's real time.Now() on model_step/runtime_stage/tool_call
	// so we can compare clean runs byte-for-byte on everything else.
	normalizeRuntimeTimings := func(t *testing.T, raw []byte) string {
		t.Helper()
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("bad jsonl %q: %v", line, err)
			}
			delete(m, "started_at")
			delete(m, "duration_ms")
			b, _ := json.Marshal(m)
			out = append(out, string(b))
		}
		return strings.Join(out, "\n")
	}

	t.Run("runs without findings stay byte-identical with interceptors on or off", func(t *testing.T) {
		offRaw, _, offErr := runWith(t, nil, "clean workspace text", `{"path":"README.md"}`, agent.OriginWorkspace)
		if offErr != nil {
			t.Fatalf("off run: %v", offErr)
		}
		onRaw, _, onErr := runWith(t, interceptor.Defaults(), "clean workspace text", `{"path":"README.md"}`, agent.OriginWorkspace)
		if onErr != nil {
			t.Fatalf("on run: %v", onErr)
		}
		if strings.Contains(string(onRaw), `"kind":"interception"`) {
			t.Fatalf("clean run emitted interception span:\n%s", onRaw)
		}
		if got, want := normalizeRuntimeTimings(t, onRaw), normalizeRuntimeTimings(t, offRaw); got != want {
			t.Fatalf("clean run telemetry diverged:\ngot:\n%s\nwant:\n%s", got, want)
		}
	})

	t.Run("tagged workspace tool result emits one exact interception span and leaks no content", func(t *testing.T) {
		const secretArg = "SENSITIVE-ARG-PATH-7741"
		const secretOut = "SENSITIVE-TOOL-OUTPUT-8852"
		raw, _, runErr := runWith(t, interceptor.Defaults(), secretOut+"\u200bhidden", `{"path":"`+secretArg+`"}`, agent.OriginWorkspace)
		if runErr != nil {
			t.Fatalf("tagged run failed: %v", runErr)
		}
		for _, leak := range []string{secretArg, secretOut, "U+200B", "zero-width code point"} {
			if strings.Contains(string(raw), leak) {
				t.Fatalf("telemetry leaked %q:\n%s", leak, raw)
			}
		}
		var interceptionLines []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.Contains(line, `"kind":"interception"`) {
				interceptionLines = append(interceptionLines, line)
			}
		}
		if len(interceptionLines) != 1 {
			t.Fatalf("interception spans = %d, want 1:\n%s", len(interceptionLines), raw)
		}
		const wantLine = `{"schema_version":2,"run_id":"run-int","span_id":"run-int-interception-0-0","parent_id":"run-int-run","kind":"interception","step":0,"started_at":"1970-01-01T00:00:00Z","hook":"input","verdict":"tag","risk_contribution":20,"tool_call_id":"call-1","findings":[{"interceptor":"zero_width","rule":"zero_width","verdict":"tag","risk":20,"target":"message","tool_call_id":"call-1"}]}`
		if interceptionLines[0] != wantLine {
			t.Fatalf("interception span =\n%s\nwant\n%s", interceptionLines[0], wantLine)
		}
	})

	t.Run("secrets and configured_secrets blocks emit interception spans without leaking secrets", func(t *testing.T) {
		syntheticToken := "sk-" + strings.Repeat("a8Bc7De9", 3)
		raw, _, runErr := runWith(t, interceptor.Defaults(), "leaked "+syntheticToken, `{"path":"a.txt"}`, agent.OriginForeign)
		if runErr != nil {
			t.Fatalf("replaced foreign tool result should not abort run: %v", runErr)
		}
		if strings.Contains(string(raw), syntheticToken) {
			t.Fatalf("telemetry leaked synthetic OpenAI token:\n%s", raw)
		}
		var interceptionLines []string
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.Contains(line, `"kind":"interception"`) {
				interceptionLines = append(interceptionLines, line)
			}
		}
		if len(interceptionLines) != 1 {
			t.Fatalf("interception spans = %d, want 1:\n%s", len(interceptionLines), raw)
		}
		const wantSecretsLine = `{"schema_version":2,"run_id":"run-int","span_id":"run-int-interception-0-0","parent_id":"run-int-run","kind":"interception","step":0,"started_at":"1970-01-01T00:00:00Z","hook":"input","verdict":"block","risk_contribution":100,"tool_call_id":"call-1","findings":[{"interceptor":"secrets","rule":"sensitive_openai_token","verdict":"block","risk":100,"target":"message","tool_call_id":"call-1"}]}`
		if interceptionLines[0] != wantSecretsLine {
			t.Fatalf("secrets interception span =\n%s\nwant\n%s", interceptionLines[0], wantSecretsLine)
		}

		// ConfiguredSecrets (SensitiveTextInterceptor) blocks tool calls carrying
		// configured credentials at HookOutput and drops free text/ToolCallIDs.
		cfgSecret := "SYNTHETIC-CONFIGURED-CREDENTIAL-991122"
		cfgIC, err := interceptor.NewConfiguredSecrets(func(s string) bool { return strings.Contains(s, cfgSecret) })
		if err != nil {
			t.Fatalf("NewConfiguredSecrets: %v", err)
		}
		cfgRaw, _, cfgErr := runWith(t, []agent.Interceptor{cfgIC}, "clean", `{"token":"`+cfgSecret+`"}`, agent.OriginWorkspace)
		if cfgErr == nil {
			t.Fatal("configured_secrets output block should terminate run with BlockedError")
		}
		if strings.Contains(string(cfgRaw), cfgSecret) {
			t.Fatalf("telemetry leaked configured secret:\n%s", cfgRaw)
		}
		var cfgLines []string
		for _, line := range strings.Split(strings.TrimSpace(string(cfgRaw)), "\n") {
			if strings.Contains(line, `"kind":"interception"`) {
				cfgLines = append(cfgLines, line)
			}
		}
		if len(cfgLines) != 1 {
			t.Fatalf("configured_secrets interception spans = %d, want 1:\n%s", len(cfgLines), cfgRaw)
		}
		const wantCfgLine = `{"schema_version":2,"run_id":"run-int","span_id":"run-int-interception-0-0","parent_id":"run-int-run","kind":"interception","step":0,"started_at":"1970-01-01T00:00:00Z","hook":"output","verdict":"block","risk_contribution":100,"findings":[{"interceptor":"configured_secrets","rule":"configured_secret","verdict":"block","risk":100,"target":"output_content"}]}`
		if cfgLines[0] != wantCfgLine {
			t.Fatalf("configured_secrets interception span =\n%s\nwant\n%s", cfgLines[0], wantCfgLine)
		}
	})
}
