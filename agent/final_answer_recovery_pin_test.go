package agent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

// pinTestProvider is a configurable in-process provider.Provider used to wire
// real provider.Router + provider.ModelRegistry + agent.NewRouterModelCallerWithChain
// + agent.Orchestrator without live models (#832).
type pinTestProvider struct {
	name      string
	caps      provider.Capability
	mu        sync.Mutex
	models    []provider.ModelInfo
	modelsErr error
	reqs      []provider.ChatRequest
	handle    func(ctx context.Context, call int, req provider.ChatRequest, fn func(provider.ChatResponse) error) error
}

func (p *pinTestProvider) Name() string                      { return p.name }
func (p *pinTestProvider) Capabilities() provider.Capability { return p.caps }
func (p *pinTestProvider) Health(context.Context) error      { return nil }
func (p *pinTestProvider) Models(context.Context) ([]provider.ModelInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.modelsErr != nil {
		return nil, p.modelsErr
	}
	return slices.Clone(p.models), nil
}
func (p *pinTestProvider) Chat(context.Context, provider.ChatRequest) (*provider.ChatResponse, error) {
	return nil, errors.New("chat unsupported")
}
func (p *pinTestProvider) ChatStream(ctx context.Context, req provider.ChatRequest, fn func(provider.ChatResponse) error) error {
	p.mu.Lock()
	reqCopy := req
	reqCopy.Messages = slices.Clone(req.Messages)
	reqCopy.Tools = slices.Clone(req.Tools)
	p.reqs = append(p.reqs, reqCopy)
	call := len(p.reqs) - 1
	h := p.handle
	p.mu.Unlock()
	if h == nil {
		return errors.New("pinTestProvider: nil handler")
	}
	return h(ctx, call, reqCopy, fn)
}
func (p *pinTestProvider) Generate(context.Context, provider.GenerateRequest) (*provider.GenerateResponse, error) {
	return nil, errors.New("generate unsupported")
}
func (p *pinTestProvider) GenerateStream(context.Context, provider.GenerateRequest, func(provider.GenerateResponse) error) error {
	return errors.New("generate stream unsupported")
}
func (p *pinTestProvider) Embed(context.Context, provider.EmbedRequest) (*provider.EmbedResponse, error) {
	return nil, errors.New("embed unsupported")
}

func (p *pinTestProvider) requests() []provider.ChatRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

func (p *pinTestProvider) setModels(models []provider.ModelInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.models = slices.Clone(models)
}

func (p *pinTestProvider) setModelsErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modelsErr = err
}

type pinTestObserver struct {
	onStep     func(context.Context, StepEvent) error
	onThinking func(context.Context, ThinkingEvent) error
	onToken    func(context.Context, TokenEvent) error
}

func (o *pinTestObserver) OnStep(ctx context.Context, e StepEvent) error {
	if o.onStep != nil {
		return o.onStep(ctx, e)
	}
	return nil
}
func (o *pinTestObserver) OnToolCall(context.Context, ToolCallEvent) error { return nil }
func (o *pinTestObserver) OnToken(ctx context.Context, e TokenEvent) error {
	if o.onToken != nil {
		return o.onToken(ctx, e)
	}
	return nil
}
func (o *pinTestObserver) OnThinking(ctx context.Context, e ThinkingEvent) error {
	if o.onThinking != nil {
		return o.onThinking(ctx, e)
	}
	return nil
}

func newTwoModelPinHarness(t *testing.T, reasonerHandle, fastHandle func(ctx context.Context, call int, req provider.ChatRequest, fn func(provider.ChatResponse) error) error) (
	*provider.Router, *provider.ModelRegistry, *pinTestProvider, *pinTestProvider, ModelCaller,
) {
	t.Helper()
	fast := &pinTestProvider{
		name: "fast",
		caps: provider.CapChat | provider.CapStream,
		models: []provider.ModelInfo{{
			Name:          "chat-only",
			Capabilities:  []string{"chat", "stream"},
			ContextWindow: 32768,
		}},
		handle: fastHandle,
	}
	reasoner := &pinTestProvider{
		name: "reasoner",
		caps: provider.CapChat | provider.CapStream | provider.CapToolCall,
		models: []provider.ModelInfo{{
			Name:          "tool-model",
			Capabilities:  []string{"chat", "stream", "tool_call"},
			ContextWindow: 32768,
		}},
		handle: reasonerHandle,
	}

	providers := provider.NewRegistry()
	for _, p := range []*pinTestProvider{fast, reasoner} {
		if err := providers.Register(p); err != nil {
			t.Fatalf("Register(%s): %v", p.Name(), err)
		}
		if err := providers.RefreshModels(context.Background(), p.Name()); err != nil {
			t.Fatalf("RefreshModels(%s): %v", p.Name(), err)
		}
	}
	models, err := provider.NewModelRegistry(providers, nil)
	if err != nil {
		t.Fatalf("NewModelRegistry: %v", err)
	}
	router := provider.NewRouter(models, providers)
	t.Cleanup(func() { _ = router.Close() })

	// PreferredChain lists the chat-only model FIRST so any unpinned tool-free
	// call routes to fast/chat-only while tool-bearing calls route to
	// reasoner/tool-model.
	chain := []string{"fast/chat-only", "reasoner/tool-model"}
	caller := NewRouterModelCallerWithChain(router, chain)
	return router, models, reasoner, fast, caller
}

func streamThinkingOnly(thinking, finishReason string) func(context.Context, int, provider.ChatRequest, func(provider.ChatResponse) error) error {
	return func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
		if err := fn(provider.ChatResponse{Thinking: thinking}); err != nil {
			return err
		}
		return fn(provider.ChatResponse{Done: true, FinishReason: finishReason})
	}
}

func TestFinalAnswerRecoveryPinsReasoningModelAcrossPreferredChain(t *testing.T) {
	t.Run("baseline unpinned tool-free call picks model 2", func(t *testing.T) {
		_, _, reasoner, fast, caller := newTwoModelPinHarness(
			t,
			func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
				if err := fn(provider.ChatResponse{Content: "FROM_REASONER"}); err != nil {
					return err
				}
				return fn(provider.ChatResponse{Done: true})
			},
			func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
				if err := fn(provider.ChatResponse{Content: "FROM_FAST"}); err != nil {
					return err
				}
				return fn(provider.ChatResponse{Done: true})
			},
		)
		res, err := caller.Chat(context.Background(), provider.ChatRequest{
			Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
		}, nil)
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if res.Response.Content != "FROM_FAST" {
			t.Fatalf("Content = %q, want FROM_FAST", res.Response.Content)
		}
		if got := len(fast.requests()); got != 1 {
			t.Errorf("fast calls = %d, want 1", got)
		}
		if got := len(reasoner.requests()); got != 0 {
			t.Errorf("reasoner calls = %d, want 0", got)
		}
	})

	for _, tc := range []struct {
		name          string
		withoutDone   bool
		observerRoute func(StepEvent) *provider.RouteOutcome
	}{
		{name: "recovery pins to reasoning model 1 with zero tools"},
		{name: "reasoning stream ends without Done", withoutDone: true},
		{name: "observer clears step route", observerRoute: func(e StepEvent) *provider.RouteOutcome { return e.RouteOutcome }},
		{name: "observer clears response route", observerRoute: func(e StepEvent) *provider.RouteOutcome { return e.Response.RouteOutcome }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, reasoner, fast, caller := newTwoModelPinHarness(
				t,
				func(_ context.Context, call int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
					if call == 0 {
						if err := fn(provider.ChatResponse{Thinking: "The code word is PELICAN."}); err != nil || tc.withoutDone {
							return err
						}
						return fn(provider.ChatResponse{Done: true})
					}
					if err := fn(provider.ChatResponse{Content: "PELICAN"}); err != nil {
						return err
					}
					return fn(provider.ChatResponse{Done: true})
				},
				func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
					if err := fn(provider.ChatResponse{Content: "WRONG_MODEL"}); err != nil {
						return err
					}
					return fn(provider.ChatResponse{Done: true})
				},
			)
			var obs Observer
			if tc.observerRoute != nil {
				obs = &pinTestObserver{onStep: func(_ context.Context, e StepEvent) error {
					if e.Index == 0 {
						route := tc.observerRoute(e)
						if route == nil || len(route.Attempts) != 1 {
							t.Fatalf("missing reasoning route or attempt: %+v", route)
						}
						route.ActualModel = provider.ModelKey{}
						route.Attempts[0].Key = provider.ModelKey{}
					}
					return nil
				}}
			}
			invoked := 0
			o := New(caller, ContextManager{})
			res, err := o.Run(context.Background(), Request{
				Goal:                      recoveryGoal,
				Tools:                     []Tool{spyTool{invoked: &invoked}},
				MaxSteps:                  5,
				RecoverThinkingOnlyAnswer: true,
			}, obs)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Answer != "PELICAN" || res.StopReason != Completed {
				t.Fatalf("Answer=%q StopReason=%v, want PELICAN / completed", res.Answer, res.StopReason)
			}
			if len(res.Steps) != 2 {
				t.Fatalf("steps = %d, want 2", len(res.Steps))
			}
			first := res.Steps[0]
			want := provider.ModelKey{Provider: "reasoner", Model: "tool-model"}
			for _, route := range []*provider.RouteOutcome{first.RouteOutcome, first.Response.RouteOutcome} {
				if route == nil || route.ActualModel != want || len(route.Attempts) != 1 || route.Attempts[0].Key != want {
					t.Errorf("recorded reasoning route = %+v, want one attempt by %v", route, want)
				}
			}
			if got := len(fast.requests()); got != 0 {
				t.Fatalf("fast/chat-only received %d calls, want 0", got)
			}
			reqs := reasoner.requests()
			if len(reqs) != 2 {
				t.Fatalf("reasoner calls = %d, want 2", len(reqs))
			}
			if len(reqs[0].Tools) != 1 {
				t.Errorf("step 0 tools = %d, want 1", len(reqs[0].Tools))
			}
			if len(reqs[1].Tools) != 0 {
				t.Errorf("recovery step tools = %d, want 0", len(reqs[1].Tools))
			}
			if n := len(reqs[1].Messages); n < 2 ||
				reqs[1].Messages[n-2].Role != "assistant" || reqs[1].Messages[n-2].Content != recoveryPlaceholder ||
				reqs[1].Messages[n-1].Role != "user" || reqs[1].Messages[n-1].Content != recoveryNudge {
				t.Errorf("recovery messages missing placeholder/nudge tail: %+v", reqs[1].Messages)
			}
		})
	}

	t.Run("open circuit breaker on model 1 terminates cleanly without contacting model 2", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			finishReason string
			wantStop     StopReason
		}{
			{name: "completed", finishReason: "stop", wantStop: Completed},
			{name: "truncated", finishReason: "length", wantStop: Truncated},
		} {
			t.Run(tc.name, func(t *testing.T) {
				router, _, reasoner, fast, caller := newTwoModelPinHarness(
					t,
					streamThinkingOnly("The code word is PELICAN.", tc.finishReason),
					func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
					},
				)
				obs := &pinTestObserver{
					onStep: func(_ context.Context, e StepEvent) error {
						if e.Index == 0 {
							key := provider.ModelKey{Provider: "reasoner", Model: "tool-model"}
							infraErr := &provider.HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
							for range 10 {
								router.RecordFailure(key, infraErr)
							}
						}
						return nil
					},
				}
				invoked := 0
				o := New(caller, ContextManager{})
				res, err := o.Run(context.Background(), Request{
					Goal:                      recoveryGoal,
					Tools:                     []Tool{spyTool{invoked: &invoked}},
					MaxSteps:                  5,
					RecoverThinkingOnlyAnswer: true,
				}, obs)
				if err != nil {
					t.Fatalf("Run error = %v, want clean empty-answer termination", err)
				}
				if res.Answer != "" || res.StopReason != tc.wantStop {
					t.Errorf("Answer=%q StopReason=%v, want empty / %v", res.Answer, res.StopReason, tc.wantStop)
				}
				if res.ModelError != nil {
					t.Errorf("ModelError = %v, want nil", res.ModelError)
				}
				if got := len(fast.requests()); got != 0 {
					t.Errorf("fast/chat-only calls = %d, want 0", got)
				}
				if got := len(reasoner.requests()); got != 1 {
					t.Errorf("reasoner calls = %d, want 1 (step 1 blocked by breaker)", got)
				}
				if len(res.Messages) != 2 || res.Messages[0].Role != "user" || res.Messages[0].Content != recoveryGoal ||
					res.Messages[1].Role != "assistant" || res.Messages[1].Content != "" {
					t.Errorf("Result.Messages = %+v, want [user(goal), assistant(\"\")]", res.Messages)
				}
				if got, want := eventLog(res.Events), "step(0),final_answer_retry(1),stop(1)"; got != want {
					t.Errorf("events = %s, want %s", got, want)
				}
			})
		}
	})

	t.Run("slot refusal HTTP 503 terminates cleanly without contacting model 2", func(t *testing.T) {
		_, _, reasoner, fast, caller := newTwoModelPinHarness(
			t,
			func(_ context.Context, call int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
				if call == 0 {
					if err := fn(provider.ChatResponse{Thinking: "The code word is PELICAN."}); err != nil {
						return err
					}
					return fn(provider.ChatResponse{Done: true})
				}
				return &provider.HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
			},
			func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
				return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
			},
		)
		invoked := 0
		o := New(caller, ContextManager{})
		res, err := o.Run(context.Background(), Request{
			Goal:                      recoveryGoal,
			Tools:                     []Tool{spyTool{invoked: &invoked}},
			MaxSteps:                  5,
			RecoverThinkingOnlyAnswer: true,
		}, nil)
		if err != nil {
			t.Fatalf("Run error = %v, want clean empty-answer termination", err)
		}
		if res.Answer != "" || res.StopReason != Completed {
			t.Errorf("Answer=%q StopReason=%v, want empty / completed", res.Answer, res.StopReason)
		}
		if res.ModelError != nil {
			t.Errorf("ModelError = %v, want nil", res.ModelError)
		}
		if got := len(fast.requests()); got != 0 {
			t.Errorf("fast/chat-only calls = %d, want 0", got)
		}
		if got := len(reasoner.requests()); got != 2 {
			t.Errorf("reasoner calls = %d, want 2", got)
		}
		if len(res.Messages) != 2 || res.Messages[0].Content != recoveryGoal ||
			res.Messages[1].Role != "assistant" || res.Messages[1].Content != "" {
			t.Errorf("Result.Messages = %+v, want [user(goal), assistant(\"\")]", res.Messages)
		}
	})

	t.Run("ErrNoViableCandidate when model 1 disappears terminates cleanly without contacting model 2", func(t *testing.T) {
		_, models, reasoner, fast, caller := newTwoModelPinHarness(
			t,
			streamThinkingOnly("The code word is PELICAN.", "stop"),
			func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
				return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
			},
		)
		obs := &pinTestObserver{
			onStep: func(ctx context.Context, e StepEvent) error {
				if e.Index == 0 {
					reasoner.setModels([]provider.ModelInfo{})
					_, _ = models.Refresh(ctx, provider.ModelKey{Provider: "reasoner", Model: "tool-model"})
				}
				return nil
			},
		}
		invoked := 0
		o := New(caller, ContextManager{})
		res, err := o.Run(context.Background(), Request{
			Goal:                      recoveryGoal,
			Tools:                     []Tool{spyTool{invoked: &invoked}},
			MaxSteps:                  5,
			RecoverThinkingOnlyAnswer: true,
		}, obs)
		if err != nil {
			t.Fatalf("Run error = %v, want clean empty-answer termination", err)
		}
		if res.Answer != "" || res.StopReason != Completed {
			t.Errorf("Answer=%q StopReason=%v, want empty / completed", res.Answer, res.StopReason)
		}
		if got := len(fast.requests()); got != 0 {
			t.Errorf("fast/chat-only calls = %d, want 0", got)
		}
		if got := len(reasoner.requests()); got != 1 {
			t.Errorf("reasoner calls = %d, want 1 (step 1 failed lookup before dispatch)", got)
		}
		if len(res.Messages) != 2 || res.Messages[1].Role != "assistant" || res.Messages[1].Content != "" {
			t.Errorf("Result.Messages = %+v, want [user(goal), assistant(\"\")]", res.Messages)
		}
		if got, want := eventLog(res.Events), "step(0),final_answer_retry(1),stop(1)"; got != want {
			t.Errorf("events = %s, want %s", got, want)
		}
	})

	t.Run("caller context cancellation propagates ctx.Err()", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			return503 bool
		}{
			{name: "provider returns ctx.Err()"},
			{name: "ctx cancels concurrently with 503", return503: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				_, _, _, fast, caller := newTwoModelPinHarness(
					t,
					func(callCtx context.Context, call int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						if call == 0 {
							if err := fn(provider.ChatResponse{Thinking: "The code word is PELICAN."}); err != nil {
								return err
							}
							return fn(provider.ChatResponse{Done: true})
						}
						cancel()
						if tc.return503 {
							return &provider.HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
						}
						return callCtx.Err()
					},
					func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
					},
				)
				invoked := 0
				o := New(caller, ContextManager{})
				_, err := o.Run(ctx, Request{
					Goal:                      recoveryGoal,
					Tools:                     []Tool{spyTool{invoked: &invoked}},
					MaxSteps:                  5,
					RecoverThinkingOnlyAnswer: true,
				}, nil)
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Run error = %v, want context.Canceled", err)
				}
				if got := len(fast.requests()); got != 0 {
					t.Errorf("fast/chat-only calls = %d, want 0", got)
				}
			})
		}
	})

	t.Run("observer errors on recovery propagate raw", func(t *testing.T) {
		sentinel := errors.New("observer failed")
		for _, tc := range []struct {
			name         string
			failThinking bool
		}{
			{name: "OnThinking error", failThinking: true},
			{name: "OnToken error", failThinking: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, _, fast, caller := newTwoModelPinHarness(
					t,
					func(_ context.Context, call int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						if call == 0 {
							if err := fn(provider.ChatResponse{Thinking: "The code word is PELICAN."}); err != nil {
								return err
							}
							return fn(provider.ChatResponse{Done: true})
						}
						if tc.failThinking {
							if err := fn(provider.ChatResponse{Thinking: "still thinking"}); err != nil {
								return err
							}
						} else {
							if err := fn(provider.ChatResponse{Content: "PELICAN"}); err != nil {
								return err
							}
						}
						return fn(provider.ChatResponse{Done: true})
					},
					func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
					},
				)
				obs := &pinTestObserver{
					onThinking: func(_ context.Context, e ThinkingEvent) error {
						if tc.failThinking && e.Step == 1 {
							return sentinel
						}
						return nil
					},
					onToken: func(_ context.Context, e TokenEvent) error {
						if !tc.failThinking && e.Step == 1 {
							return sentinel
						}
						return nil
					},
				}
				invoked := 0
				o := New(caller, ContextManager{})
				res, err := o.Run(context.Background(), Request{
					Goal:                      recoveryGoal,
					Tools:                     []Tool{spyTool{invoked: &invoked}},
					MaxSteps:                  5,
					RecoverThinkingOnlyAnswer: true,
				}, obs)
				if !errors.Is(err, sentinel) {
					t.Fatalf("Run error = %v, want %v", err, sentinel)
				}
				if res.ModelError != nil {
					t.Errorf("ModelError = %v, want nil on observer error", res.ModelError)
				}
				if got := len(fast.requests()); got != 0 {
					t.Errorf("fast/chat-only calls = %d, want 0", got)
				}
			})
		}
	})

	t.Run("non-availability errors propagate raw", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "HTTP 400", err: &provider.HTTPStatusError{StatusCode: 400, Status: "400 Bad Request"}},
			{name: "ErrContentDenied", err: provider.ErrContentDenied},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, _, fast, caller := newTwoModelPinHarness(
					t,
					func(_ context.Context, call int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						if call == 0 {
							if err := fn(provider.ChatResponse{Thinking: "The code word is PELICAN."}); err != nil {
								return err
							}
							return fn(provider.ChatResponse{Done: true})
						}
						return tc.err
					},
					func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
					},
				)
				invoked := 0
				o := New(caller, ContextManager{})
				_, err := o.Run(context.Background(), Request{
					Goal:                      recoveryGoal,
					Tools:                     []Tool{spyTool{invoked: &invoked}},
					MaxSteps:                  5,
					RecoverThinkingOnlyAnswer: true,
				}, nil)
				if !errors.Is(err, tc.err) {
					t.Fatalf("Run error = %v, want %v", err, tc.err)
				}
				if got := len(fast.requests()); got != 0 {
					t.Errorf("fast/chat-only calls = %d, want 0", got)
				}
			})
		}
	})

	t.Run("policy and auth refusals inside ChainExhaustedError propagate raw", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			lookupErr error
		}{
			{name: "ErrDestinationDenied", lookupErr: provider.ErrDestinationDenied},
			{name: "ErrRedirectRefused", lookupErr: provider.ErrRedirectRefused},
			{name: "HTTP 401 unauthorized", lookupErr: &provider.HTTPStatusError{StatusCode: 401, Status: "401 Unauthorized"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, models, reasoner, fast, caller := newTwoModelPinHarness(
					t,
					streamThinkingOnly("The code word is PELICAN.", "stop"),
					func(_ context.Context, _ int, _ provider.ChatRequest, fn func(provider.ChatResponse) error) error {
						return fn(provider.ChatResponse{Content: "WRONG_MODEL", Done: true})
					},
				)
				obs := &pinTestObserver{
					onStep: func(ctx context.Context, e StepEvent) error {
						if e.Index == 0 {
							reasoner.setModelsErr(tc.lookupErr)
							_, _ = models.Refresh(ctx, provider.ModelKey{Provider: "reasoner", Model: "tool-model"})
						}
						return nil
					},
				}
				invoked := 0
				o := New(caller, ContextManager{})
				_, err := o.Run(context.Background(), Request{
					Goal:                      recoveryGoal,
					Tools:                     []Tool{spyTool{invoked: &invoked}},
					MaxSteps:                  5,
					RecoverThinkingOnlyAnswer: true,
				}, obs)
				if err == nil {
					t.Fatalf("Run succeeded, want %v failure propagated", tc.lookupErr)
				}
				var ce *provider.ChainExhaustedError
				if !errors.As(err, &ce) {
					t.Fatalf("Run error = %v, want *provider.ChainExhaustedError", err)
				}
				if !slices.ContainsFunc(ce.Causes(), func(c error) bool { return errors.Is(c, tc.lookupErr) }) {
					t.Fatalf("ChainExhaustedError causes = %v, want %v", ce.Causes(), tc.lookupErr)
				}
				if got := len(fast.requests()); got != 0 {
					t.Errorf("fast/chat-only calls = %d, want 0", got)
				}
			})
		}
	})
}
