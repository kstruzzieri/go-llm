package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

// #947. Written out rather than read from stepCapSoftLandPrompt so wording
// drift fails here.
const wantSoftLandPrompt = "Step limit reached. Do not call tools. Concisely summarize what you completed, verified, and any remaining blockers or next steps."

// cancelTool invokes a cancel func inside Invoke so tests can simulate
// cancellation landing right as the final step's tool call completes.
type cancelTool struct {
	invoked *int
	cancel  context.CancelFunc
}

func (cancelTool) Spec() ToolSpec { return ToolSpec{Name: "spy", Parameters: json.RawMessage(`{}`)} }
func (cancelTool) Effect() Effect { return Effect{Class: Read, Approval: ApprovalNever} }
func (c cancelTool) Invoke(context.Context, json.RawMessage) (ToolResult, error) {
	*c.invoked++
	if c.cancel != nil {
		c.cancel()
	}
	return ToolResult{Content: "spy-result"}, nil
}

// nestedStepCapTool runs a child Orchestrator.Run on the parent's ctx without
// opting into soft landing or OnStepCap, proving neither is inherited (#947).
type nestedStepCapTool struct {
	childCalls *int
	childRes   *Result
}

func (nestedStepCapTool) Spec() ToolSpec {
	return ToolSpec{Name: "nested", Parameters: json.RawMessage(`{}`)}
}
func (nestedStepCapTool) Effect() Effect { return Effect{Class: Read, Approval: ApprovalNever} }
func (n nestedStepCapTool) Invoke(ctx context.Context, _ json.RawMessage) (ToolResult, error) {
	invoked := 0
	childCaller := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("should not run")}}
	childOrch := New(childCaller, ContextManager{})
	res, err := childOrch.Run(ctx, Request{
		Goal:     "child goal",
		Tools:    []Tool{spyTool{invoked: &invoked}},
		MaxSteps: 1,
	}, nil)
	*n.childCalls = len(childCaller.reqs)
	*n.childRes = res
	if err != nil {
		return ToolResult{Content: err.Error(), IsError: true}, nil
	}
	return ToolResult{Content: "child stop=" + res.StopReason.String()}, nil
}

func TestStepCapSoftLand(t *testing.T) {
	cm := ContextManager{Estimate: runeEstimator, frameToolResults: true}
	const gen = 16
	callerErr := errors.New("wrap-up stream failed")
	isBlocked := func(err error) bool {
		var b *BlockedError
		return errors.As(err, &b)
	}

	// Build a key whose folded form appears in wantSoftLandPrompt ("STEPLIMITREA").
	const wrapUpKey = "STEPLIMITREA"

	type check func(t *testing.T, res Result, c *recoveryCaller, obs *recoveryObs, invoked int)
	rows := []struct {
		name         string
		flagOff      bool
		recoverThink bool
		maxSteps     int
		budget       Budget
		system       string
		systemKeys   []string
		compactor    Compactor
		interceptors []Interceptor
		script       []recoveryStep
		wantCalls    int
		wantInvoked  int
		wantAnswer   string
		wantStop     StopReason
		wantSoftLand int
		wantErr      func(error) bool
		check        check
	}{
		{
			name:         "synthesizes tool-free summary and preserves StepCapReached",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), {result: ModelResult{Response: provider.ChatResponse{Content: "Completed inspection; remaining: apply fix.", Usage: provider.Usage{PromptTokens: 10, CompletionTokens: 8, TotalTokens: 18}, Done: true}}}},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "Completed inspection; remaining: apply fix.",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, c *recoveryCaller, _ *recoveryObs, _ int) {
				if len(c.reqs[0].Tools) != 1 {
					t.Errorf("step 0 tools = %d, want 1", len(c.reqs[0].Tools))
				}
				if len(c.reqs[1].Tools) != 0 {
					t.Errorf("wrap-up tools = %d, want 0", len(c.reqs[1].Tools))
				}
				msgs := c.reqs[1].Messages
				if len(msgs) == 0 || msgs[len(msgs)-1].Role != "user" || msgs[len(msgs)-1].Content != wantSoftLandPrompt {
					t.Errorf("wrap-up tail = %+v, want user prompt %q", msgs[len(msgs)-1], wantSoftLandPrompt)
				}
				for _, m := range res.Messages {
					if m.Content == wantSoftLandPrompt {
						t.Errorf("Result.Messages leaked transient wrap-up prompt: %+v", res.Messages)
					}
				}
				last := res.Messages[len(res.Messages)-1]
				if last.Role != "assistant" || last.Content != "Completed inspection; remaining: apply fix." || len(last.ToolCalls) != 0 {
					t.Errorf("last Result.Message = %+v, want assistant summary without tool calls", last)
				}
				if res.Usage.TotalTokens != 18 {
					t.Errorf("Usage.TotalTokens = %d, want 18", res.Usage.TotalTokens)
				}
				if got, want := eventLog(res.Events), "step(0),tool_call(0),tool_result(0),step_cap_soft_land(1),token(1),step(1),stop(1)"; got != want {
					t.Errorf("events = %s, want %s", got, want)
				}
			},
		},
		{
			name:         "default off preserves exact StepCapReached without wrap-up",
			flagOff:      true,
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), answerStep("should not run")},
			wantCalls:    1,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 0,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if got, want := eventLog(res.Events), "step(0),tool_call(0),tool_result(0),stop(0)"; got != want {
					t.Errorf("events = %s, want %s", got, want)
				}
			},
		},
		{
			name:         "model emits tool call during wrap-up with text: dropped undispatched",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), spyStep("Summary despite tool call.")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "Summary despite tool call.",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if len(res.ToolCalls) != 1 {
					t.Errorf("ToolCalls = %d, want only pre-cap call", len(res.ToolCalls))
				}
				last := res.Messages[len(res.Messages)-1]
				if last.Role != "assistant" || last.Content != "Summary despite tool call." || len(last.ToolCalls) != 0 {
					t.Errorf("last message = %+v, want assistant text with ToolCalls stripped", last)
				}
			},
		},
		{
			name:         "model emits tool-only during wrap-up: dropped and answer stays empty",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), spyStep("")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if len(res.Messages) != 3 {
					t.Errorf("Result.Messages = %+v, want goal + tool call + tool result only (no empty assistant)", res.Messages)
				}
			},
		},
		{
			name:         "blank whitespace wrap-up leaves Answer empty and persists nothing",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), answerStep("  \n\t ")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if len(res.Messages) != 3 {
					t.Errorf("Result.Messages = %+v, want no blank assistant message", res.Messages)
				}
			},
		},
		{
			name:         "thinking-only wrap-up does not chain into #767 recovery",
			maxSteps:     1,
			recoverThink: true,
			script:       []recoveryStep{spyStep(""), thinkingOnlyStep("still thinking"), answerStep("never")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if n := countKind(res.Events, "final_answer_retry"); n != 0 {
					t.Errorf("final_answer_retry = %d, want 0", n)
				}
			},
		},
		{
			name:     "finish_reason length on wrap-up still preserves StepCapReached",
			maxSteps: 1,
			script: []recoveryStep{
				spyStep(""),
				{result: ModelResult{Response: provider.ChatResponse{Content: "Partial wrap-up", FinishReason: "length", Done: true}}},
			},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "Partial wrap-up",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
		},
		{
			name:         "wrap-up model error returns error without misreporting Completed",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), {err: callerErr}},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			wantErr:      func(err error) bool { return errors.Is(err, callerErr) },
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if !errors.Is(res.ModelError, callerErr) {
					t.Errorf("ModelError = %v, want %v", res.ModelError, callerErr)
				}
			},
		},
		{
			name:     "wrap-up blocked by output interceptor preserves StepCapReached",
			maxSteps: 1,
			interceptors: []Interceptor{&stubInterceptor{name: "guard", output: func(out OutputInspection) []Finding {
				if strings.Contains(out.Content, "SECRET") {
					return []Finding{{Rule: "secret", Verdict: VerdictBlock, Risk: 90}}
				}
				return nil
			}}},
			script:       []recoveryStep{spyStep(""), answerStep("leaked SECRET")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			wantErr:      isBlocked,
			check: func(t *testing.T, res Result, _ *recoveryCaller, _ *recoveryObs, _ int) {
				if len(res.Steps) != 2 || res.Steps[1].Response.Content != "" {
					t.Errorf("wrap-up step record was not redacted: %+v", res.Steps)
				}
			},
		},
		{
			name:         "caller cancels during wrap-up and returns success",
			maxSteps:     1,
			script:       []recoveryStep{spyStep(""), {result: ModelResult{Response: provider.ChatResponse{Content: "Summary", Done: true}}, cancel: true}},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			wantErr:      func(err error) bool { return errors.Is(err, context.Canceled) },
		},
		{
			name:         "fence key in wrap-up prompt rotates System key",
			maxSteps:     1,
			system:       "Snapshot fenced by " + wrapUpKey + ".",
			systemKeys:   []string{wrapUpKey},
			script:       []recoveryStep{spyStep(""), answerStep("Summary")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "Summary",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, c *recoveryCaller, _ *recoveryObs, _ int) {
				if countKind(res.Events, "fence_rotation") != 1 {
					t.Errorf("expected 1 fence_rotation event, got %s", eventLog(res.Events))
				}
				afterSys := c.reqs[1].Messages[0].Content
				if strings.Contains(afterSys, wrapUpKey) || !strings.Contains(afterSys, res.SystemKeys[0]) {
					t.Errorf("wrap-up system prompt did not rotate key: %q", afterSys)
				}
			},
		},
		{
			name:         "prefix-aliasing compactor preserves canonical State",
			maxSteps:     1,
			compactor:    prefixCompactor{},
			script:       []recoveryStep{spyStep(""), answerStep("Compacted summary")},
			wantCalls:    2,
			wantInvoked:  1,
			wantAnswer:   "Compacted summary",
			wantStop:     StepCapReached,
			wantSoftLand: 1,
			check: func(t *testing.T, res Result, c *recoveryCaller, _ *recoveryObs, _ int) {
				if len(res.Messages) != 4 {
					t.Fatalf("Result.Messages = %+v, want goal, tool call, tool result, summary", res.Messages)
				}
				if got := c.reqs[1].Messages[len(c.reqs[1].Messages)-1].Content; got != wantSoftLandPrompt {
					t.Errorf("wrap-up request tail = %q, want %q", got, wantSoftLandPrompt)
				}
			},
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c := &recoveryCaller{script: row.script, cancel: cancel}
			cmgr := ContextManager{Compactor: RecencyCompactor{Estimate: runeEstimator}, Estimate: runeEstimator}
			if row.compactor != nil {
				cmgr.Compactor = row.compactor
			}
			var opts []Option
			if len(row.interceptors) > 0 {
				opts = append(opts, WithInterceptors(row.interceptors...))
			}
			o := New(c, cmgr, opts...)
			obs := newRecoveryObs()
			invoked := 0
			res, err := o.Run(ctx, Request{
				Goal:                      "inspect repo",
				System:                    row.system,
				SystemKeys:                row.systemKeys,
				Tools:                     []Tool{spyTool{invoked: &invoked}},
				MaxSteps:                  row.maxSteps,
				Budget:                    row.budget,
				RecoverThinkingOnlyAnswer: row.recoverThink,
				SoftLandOnStepCap:         !row.flagOff,
			}, obs)
			if row.wantErr == nil && err != nil {
				t.Fatalf("Run: %v", err)
			}
			if row.wantErr != nil && !row.wantErr(err) {
				t.Fatalf("Run error = %v, not expected", err)
			}
			if len(c.reqs) != row.wantCalls {
				t.Errorf("calls = %d, want %d", len(c.reqs), row.wantCalls)
			}
			if invoked != row.wantInvoked {
				t.Errorf("invoked = %d, want %d", invoked, row.wantInvoked)
			}
			if res.Answer != row.wantAnswer {
				t.Errorf("Answer = %q, want %q", res.Answer, row.wantAnswer)
			}
			if res.StopReason != row.wantStop {
				t.Errorf("StopReason = %v, want %v", res.StopReason, row.wantStop)
			}
			if n := countKind(res.Events, "step_cap_soft_land"); n != row.wantSoftLand {
				t.Errorf("step_cap_soft_land events = %d, want %d (%s)", n, row.wantSoftLand, eventLog(res.Events))
			}
			if row.check != nil && len(c.reqs) == row.wantCalls {
				row.check(t, res, c, obs, invoked)
			}
		})
	}

	// Context exhaustion on wrap-up: enough room for step 0 (sys + goal + schema),
	// too small for wrap-up (sys + goal + soft-land prompt).
	t.Run("context exhaustion on wrap-up falls back gracefully to StepCapReached", func(t *testing.T) {
		sys := cm.estimate(withToolTrustContract(""))
		goalCost := cm.messageCost(Message{ChatMessage: provider.ChatMessage{Role: "user", Content: "inspect"}, Segment: Pinned})
		schema := cm.estimate(toolSchemaString([]provider.Tool{{Type: "function", Function: provider.ToolFunction{Name: "spy", Parameters: json.RawMessage(`{}`)}}}))
		tailCost := cm.messageCost(Message{ChatMessage: provider.ChatMessage{Role: "user", Content: wantSoftLandPrompt}})
		if tailCost <= schema {
			t.Fatalf("test assumption violated: tailCost %d <= schema %d", tailCost, schema)
		}
		ceiling := sys + goalCost + schema // fits step 0, cannot fit wrap-up tail
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("unreachable")}}
		o := New(c, ContextManager{Compactor: RecencyCompactor{Estimate: runeEstimator}, Estimate: runeEstimator})
		res, err := o.Run(context.Background(), Request{
			Goal:              "inspect",
			Tools:             []Tool{spyTool{invoked: &invoked}},
			MaxSteps:          1,
			Budget:            Budget{InputCeiling: ceiling},
			SoftLandOnStepCap: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v, want graceful nil error", err)
		}
		if len(c.reqs) != 1 {
			t.Errorf("calls = %d, want 1 (wrap-up skipped on exhaustion)", len(c.reqs))
		}
		if res.StopReason != StepCapReached {
			t.Errorf("StopReason = %v, want StepCapReached", res.StopReason)
		}
		if res.Answer != "" {
			t.Errorf("Answer = %q, want empty", res.Answer)
		}
	})

	// Token budget refuses wrap-up call or is exhausted by wrap-up call:
	// StopReason stays StepCapReached either way.
	t.Run("token budget refuses wrap-up preserves StepCapReached", func(t *testing.T) {
		sys := cm.estimate(withToolTrustContract(""))
		goalCost := cm.messageCost(Message{ChatMessage: provider.ChatMessage{Role: "user", Content: "inspect"}, Segment: Pinned})
		schema := cm.estimate(toolSchemaString([]provider.Tool{{Type: "function", Function: provider.ToolFunction{Name: "spy", Parameters: json.RawMessage(`{}`)}}}))
		step0Tokens := sys + goalCost + schema + gen
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("unreachable")}}
		o := New(c, ContextManager{Compactor: RecencyCompactor{Estimate: runeEstimator}, Estimate: runeEstimator})
		res, err := o.Run(context.Background(), Request{
			Goal:              "inspect",
			Tools:             []Tool{spyTool{invoked: &invoked}},
			MaxSteps:          1,
			Budget:            Budget{OutputReserve: gen, TotalTokens: step0Tokens + 1}, // enough for step 0, not enough for wrap-up
			SoftLandOnStepCap: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if len(c.reqs) != 1 {
			t.Errorf("calls = %d, want 1", len(c.reqs))
		}
		if res.StopReason != StepCapReached {
			t.Errorf("StopReason = %v, want StepCapReached", res.StopReason)
		}
		if res.Answer != "" {
			t.Errorf("Answer = %q, want empty", res.Answer)
		}
	})

	t.Run("context cancelled during last tool skips wrap-up and propagates cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("unreachable")}}
		o := New(c, ContextManager{})
		_, err := o.Run(ctx, Request{
			Goal:              "inspect",
			Tools:             []Tool{cancelTool{invoked: &invoked, cancel: cancel}},
			MaxSteps:          1,
			SoftLandOnStepCap: true,
		}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if len(c.reqs) != 1 {
			t.Errorf("calls = %d, want 1 (no wrap-up after cancel)", len(c.reqs))
		}
	})
}

func TestStepCapOnStepCapHook(t *testing.T) {
	t.Run("continue extends budget without losing tool history and completes", func(t *testing.T) {
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{
			spyStep(""),
			spyStep(""),
			answerStep("Finished after continuing!"),
		}}
		o := New(c, ContextManager{})
		var seen []StepCapEvent
		res, err := o.Run(context.Background(), Request{
			Goal:              "multi-step work",
			Tools:             []Tool{spyTool{invoked: &invoked}},
			MaxSteps:          1,
			SoftLandOnStepCap: true,
			OnStepCap: func(_ context.Context, ev StepCapEvent) (StepCapDecision, error) {
				seen = append(seen, ev)
				return StepCapDecision{Action: StepCapContinue, ExtraSteps: 2}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !slices.Equal(seen, []StepCapEvent{{StepsUsed: 1, MaxSteps: 1}}) {
			t.Errorf("OnStepCap events = %+v, want [{1 1}]", seen)
		}
		if res.StopReason != Completed {
			t.Errorf("StopReason = %v, want Completed", res.StopReason)
		}
		if res.Answer != "Finished after continuing!" {
			t.Errorf("Answer = %q, want finished answer", res.Answer)
		}
		if invoked != 2 {
			t.Errorf("invoked = %d, want 2", invoked)
		}
		if len(c.reqs) != 3 {
			t.Fatalf("calls = %d, want 3", len(c.reqs))
		}
		// Step 1 (after continue) still has tools and still sees step 0's tool result.
		if len(c.reqs[1].Tools) != 1 {
			t.Errorf("post-continue request tools = %d, want 1", len(c.reqs[1].Tools))
		}
		hasToolMsg := false
		for _, m := range c.reqs[1].Messages {
			if m.Role == "tool" {
				hasToolMsg = true
			}
		}
		if !hasToolMsg {
			t.Errorf("post-continue request lost prior tool history: %+v", c.reqs[1].Messages)
		}
		if countKind(res.Events, "step_cap_soft_land") != 0 {
			t.Errorf("unexpected soft-land event when user continued and completed")
		}
	})

	t.Run("continue then hit cap again then summarize", func(t *testing.T) {
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{
			spyStep(""),
			spyStep(""),
			answerStep("Wrap-up after second cap"),
		}}
		o := New(c, ContextManager{})
		var seen []StepCapEvent
		res, err := o.Run(context.Background(), Request{
			Goal:              "long work",
			Tools:             []Tool{spyTool{invoked: &invoked}},
			MaxSteps:          1,
			SoftLandOnStepCap: true,
			OnStepCap: func(_ context.Context, ev StepCapEvent) (StepCapDecision, error) {
				seen = append(seen, ev)
				if len(seen) == 1 {
					return StepCapDecision{Action: StepCapContinue, ExtraSteps: 1}, nil
				}
				return StepCapDecision{Action: StepCapSummarize}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		wantSeen := []StepCapEvent{{StepsUsed: 1, MaxSteps: 1}, {StepsUsed: 2, MaxSteps: 2}}
		if !slices.Equal(seen, wantSeen) {
			t.Errorf("OnStepCap events = %+v, want %+v", seen, wantSeen)
		}
		if res.StopReason != StepCapReached {
			t.Errorf("StopReason = %v, want StepCapReached", res.StopReason)
		}
		if res.Answer != "Wrap-up after second cap" {
			t.Errorf("Answer = %q, want wrap-up", res.Answer)
		}
		if len(c.reqs[2].Tools) != 0 {
			t.Errorf("wrap-up offered %d tools, want 0", len(c.reqs[2].Tools))
		}
	})

	t.Run("stop skips wrap-up even when SoftLandOnStepCap is true", func(t *testing.T) {
		for _, dec := range []StepCapDecision{
			{Action: StepCapStop},
			{Action: StepCapContinue, ExtraSteps: 0},
			{Action: StepCapContinue, ExtraSteps: -5},
		} {
			invoked := 0
			c := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("unreachable")}}
			o := New(c, ContextManager{})
			res, err := o.Run(context.Background(), Request{
				Goal:              "stop me",
				Tools:             []Tool{spyTool{invoked: &invoked}},
				MaxSteps:          1,
				SoftLandOnStepCap: true,
				OnStepCap: func(context.Context, StepCapEvent) (StepCapDecision, error) {
					return dec, nil
				},
			}, nil)
			if err != nil {
				t.Fatalf("decision %+v: Run: %v", dec, err)
			}
			if len(c.reqs) != 1 {
				t.Errorf("decision %+v: calls = %d, want 1", dec, len(c.reqs))
			}
			if res.StopReason != StepCapReached || res.Answer != "" {
				t.Errorf("decision %+v: stop=%v answer=%q, want StepCapReached empty", dec, res.StopReason, res.Answer)
			}
		}
	})

	t.Run("hook error aborts run cleanly with StepCapReached", func(t *testing.T) {
		hookErr := errors.New("prompt failed")
		invoked := 0
		c := &recoveryCaller{script: []recoveryStep{spyStep(""), answerStep("unreachable")}}
		o := New(c, ContextManager{})
		res, err := o.Run(context.Background(), Request{
			Goal:              "err",
			Tools:             []Tool{spyTool{invoked: &invoked}},
			MaxSteps:          1,
			SoftLandOnStepCap: true,
			OnStepCap: func(context.Context, StepCapEvent) (StepCapDecision, error) {
				return StepCapDecision{}, hookErr
			},
		}, nil)
		if !errors.Is(err, hookErr) {
			t.Fatalf("err = %v, want %v", err, hookErr)
		}
		if len(c.reqs) != 1 {
			t.Errorf("calls = %d, want 1", len(c.reqs))
		}
		if res.StopReason != StepCapReached {
			t.Errorf("StopReason = %v, want StepCapReached", res.StopReason)
		}
		if len(res.Messages) != 3 {
			t.Errorf("Result.Messages = %+v, want goal + tool call + tool result", res.Messages)
		}
	})

	t.Run("context cancelled before hook skips hook", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		invoked := 0
		hookCalled := false
		c := &recoveryCaller{script: []recoveryStep{spyStep("")}}
		o := New(c, ContextManager{})
		_, err := o.Run(ctx, Request{
			Goal:              "cancel",
			Tools:             []Tool{cancelTool{invoked: &invoked, cancel: cancel}},
			MaxSteps:          1,
			SoftLandOnStepCap: true,
			OnStepCap: func(context.Context, StepCapEvent) (StepCapDecision, error) {
				hookCalled = true
				return StepCapDecision{Action: StepCapSummarize}, nil
			},
		}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if hookCalled {
			t.Errorf("OnStepCap was called after ctx cancellation")
		}
	})

	t.Run("nested Run does not inherit SoftLandOnStepCap or OnStepCap", func(t *testing.T) {
		var childCalls int
		var childRes Result
		nestedCall := provider.ToolCall{
			ID: "n1", Type: "function",
			Function: provider.ToolCallFunction{Name: "nested", Arguments: json.RawMessage(`{}`)},
		}
		parentCaller := &recoveryCaller{script: []recoveryStep{
			{result: ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{nestedCall}, Done: true}}},
			answerStep("parent done"),
		}}
		parentHookCalled := false
		o := New(parentCaller, ContextManager{})
		res, err := o.Run(context.Background(), Request{
			Goal:              "parent",
			Tools:             []Tool{nestedStepCapTool{childCalls: &childCalls, childRes: &childRes}},
			MaxSteps:          3,
			SoftLandOnStepCap: true,
			OnStepCap: func(context.Context, StepCapEvent) (StepCapDecision, error) {
				parentHookCalled = true
				return StepCapDecision{Action: StepCapSummarize}, nil
			},
		}, nil)
		if err != nil {
			t.Fatalf("parent Run: %v", err)
		}
		if res.StopReason != Completed {
			t.Errorf("parent StopReason = %v, want Completed", res.StopReason)
		}
		if parentHookCalled {
			t.Errorf("parent OnStepCap should not be invoked by child run")
		}
		if childCalls != 1 {
			t.Errorf("child calls = %d, want 1 (no inherited soft landing)", childCalls)
		}
		if childRes.StopReason != StepCapReached || childRes.Answer != "" {
			t.Errorf("child result = %+v, want unanswered StepCapReached", childRes)
		}
	})
}
