package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	feedbackpkg "github.com/kstruzzieri/go-llm/feedback"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/signing"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type tokenThenErrorCaller struct{}

func (tokenThenErrorCaller) Chat(_ context.Context, _ provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if err := onToken(provider.ChatResponse{Content: "```go\npart"}); err != nil {
		return agent.ModelResult{}, err
	}
	return agent.ModelResult{}, errors.New("provider boom")
}

type interleavedCancelCaller struct {
	calls    int
	streamed chan struct{}
	toolCall provider.ToolCall
}

func (c *interleavedCancelCaller) Chat(ctx context.Context, _ provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls++
	if c.calls == 1 {
		resp := provider.ChatResponse{Content: "```go\npart", ToolCalls: []provider.ToolCall{c.toolCall}}
		if err := onToken(resp); err != nil {
			return agent.ModelResult{}, err
		}
		return agent.ModelResult{Response: resp}, nil
	}
	resp := provider.ChatResponse{Content: "continued"}
	if err := onToken(resp); err != nil {
		return agent.ModelResult{}, err
	}
	close(c.streamed)
	<-ctx.Done()
	return agent.ModelResult{}, ctx.Err()
}

// scriptCaller returns queued responses in order; each Chat call pops one.
type scriptCaller struct {
	responses   []agent.ModelResult
	i           int
	block       chan struct{}        // when non-nil, Chat waits on ctx or this before responding
	lastRequest provider.ChatRequest // the most recent request, for wire assertions
}

type attributedRetrieve struct{}

func (attributedRetrieve) Spec() agent.ToolSpec { return agent.ToolSpec{Name: "retrieve"} }
func (attributedRetrieve) Effect() agent.Effect { return agent.Effect{Class: agent.Read} }
func (attributedRetrieve) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "chunk", Attrib: &agent.RetrievalAttribution{Sources: []agent.RetrievedSource{{StableKey: "key-a", Source: "a.go"}}}}, nil
}

type nestedDispatch struct{ child agent.Tool }

func (nestedDispatch) Spec() agent.ToolSpec { return agent.ToolSpec{Name: "dispatch"} }
func (nestedDispatch) Effect() agent.Effect { return agent.Effect{Class: agent.Read} }
func (d nestedDispatch) Invoke(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	return d.child.Invoke(ctx, args)
}

type retrieveThenStopCaller struct {
	calls   int
	err     error
	entered chan struct{}
}

func (c *retrieveThenStopCaller) Chat(ctx context.Context, _ provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls++
	if c.calls == 1 {
		resp := provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "retrieve-1", Type: "function", Function: provider.ToolCallFunction{Name: "retrieve", Arguments: json.RawMessage(`{"query":"a"}`)}}}}
		return agent.ModelResult{Response: resp}, onToken(resp)
	}
	if c.entered != nil {
		close(c.entered)
		<-ctx.Done()
		return agent.ModelResult{}, ctx.Err()
	}
	return agent.ModelResult{}, c.err
}

func (s *scriptCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	s.lastRequest = req
	if s.block != nil {
		select {
		case <-ctx.Done():
			return agent.ModelResult{}, ctx.Err()
		case <-s.block:
		}
	}
	if s.i >= len(s.responses) {
		return agent.ModelResult{Response: provider.ChatResponse{Content: "done"}}, nil
	}
	r := s.responses[s.i]
	s.i++
	if onToken != nil {
		_ = onToken(r.Response)
	}
	return r, nil
}

func newTestSession(t *testing.T, caller agent.ModelCaller, root string) *replSession {
	t.Helper()
	tools, err := buildTools(root, nil)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	system := buildSystemPrompt(false, false)
	orch := agent.New(caller, agent.ContextManager{})
	return &replSession{
		orch:       orch,
		runtime:    newTestRuntime(t, root, system, orch, nil),
		tools:      tools,
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
		grants:     newApprovalGrants(), // mirror the production default (main.go)
	}
}

func newTestRuntime(t *testing.T, root, system string, orch *agent.Orchestrator, tools []agent.Tool) *golemruntime.Runtime {
	t.Helper()
	return newTestRuntimeWithStore(t, root, system, orch, tools, nil)
}

func newTestRuntimeWithStore(t *testing.T, root, system string, orch *agent.Orchestrator, tools []agent.Tool, store conversation.Store) *golemruntime.Runtime {
	t.Helper()
	runtime, err := golemruntime.New(context.Background(), golemruntime.Options{
		Root:           root,
		System:         system,
		Profile:        golemruntime.ProfileTrusted,
		Tools:          tools,
		MaxSteps:       16,
		Orchestrator:   orch,
		SessionStore:   store,
		FailureMessage: runFailureMessage,
	})
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestRunOnceDelegatesThroughConsumerRuntime(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{{
		Response: provider.ChatResponse{Content: "runtime answer"},
	}}}
	system := buildSystemPrompt(false, false)
	sess := &replSession{
		runtime:    newTestRuntime(t, root, system, agent.New(caller, agent.ContextManager{}), nil),
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
	}
	var out strings.Builder
	result, err := runOnce(context.Background(), &out, nil, sess, "answer this", nil)
	if err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if result.Answer != "runtime answer" {
		t.Fatalf("answer = %q, want runtime answer", result.Answer)
	}
}

func TestRunOnce_ComposesFeedbackWithoutTelemetryAndFinishesRun(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "retrieve-1", Type: "function", Function: provider.ToolCallFunction{Name: "retrieve", Arguments: json.RawMessage(`{"query":"a"}`)}}}}},
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "read-1", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}}}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	release := make(chan struct{})
	close(release)
	store := &feedbackBlockingStore{started: make(chan struct{}), release: release}
	svc := feedbackServiceForStore(root, store, feedbackTestWarn(t))
	system := buildSystemPrompt(false, false)
	orch := agent.New(caller, agent.ContextManager{})
	sess := &replSession{
		runtime: newTestRuntime(t, root, system, orch, []agent.Tool{attributedRetrieve{}}),
		tools:   []agent.Tool{attributedRetrieve{}}, baseSystem: system, maxSteps: 16,
		clock: func() time.Time { return time.Unix(0, 0) }, feedback: svc,
	}
	var out strings.Builder
	if _, err := runOnce(context.Background(), &out, nil, sess, "find a", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	report, err := svc.close()
	if err != nil {
		t.Fatal(err)
	}
	if got := feedbackKindCount(store, feedbackpkg.SignalFileOpened); got != 1 {
		t.Fatalf("file-opened signals = %d, want 1; report=%+v", got, report)
	}
	if report.attempted != report.completed || report.dropped != 0 {
		t.Fatalf("feedback report = %+v", report)
	}
}

func TestRunOnce_ComposesFeedbackWithTelemetry(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	obs, err := newObserv(func(k string) string {
		if k == "XDG_DATA_HOME" {
			return dataDir
		}
		return ""
	}, root, false, true, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "retrieve-1", Type: "function", Function: provider.ToolCallFunction{Name: "retrieve", Arguments: json.RawMessage(`{"query":"a"}`)}}}}},
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "read-1", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}}}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	release := make(chan struct{})
	close(release)
	store := &feedbackBlockingStore{started: make(chan struct{}), release: release}
	svc := feedbackServiceForStore(root, store, feedbackTestWarn(t))
	system := buildSystemPrompt(false, false)
	sess := &replSession{
		runtime: newTestRuntime(t, root, system, agent.New(caller, agent.ContextManager{}), []agent.Tool{attributedRetrieve{}}),
		tools:   []agent.Tool{attributedRetrieve{}}, baseSystem: system, maxSteps: 16,
		clock: func() time.Time { return time.Unix(0, 0) }, obs: obs, feedback: svc,
	}
	var out strings.Builder
	if _, err := runOnce(context.Background(), &out, nil, sess, "find a", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	report, err := svc.close()
	if err != nil {
		t.Fatal(err)
	}
	telemetry, err := os.ReadFile(obs.telemetryPath)
	if err != nil || len(telemetry) == 0 {
		t.Fatalf("telemetry = %q, %v", telemetry, err)
	}
	if got := feedbackKindCount(store, feedbackpkg.SignalFileOpened); got != 1 || report.dropped != 0 {
		t.Fatalf("file-opened signals=%d report=%+v", got, report)
	}
}

func TestRunOnce_NestedDispatchRetrievalIsInvisibleToFeedback(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "dispatch-1", Type: "function", Function: provider.ToolCallFunction{Name: "dispatch", Arguments: json.RawMessage(`{"query":"a"}`)}}}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	release := make(chan struct{})
	close(release)
	store := &feedbackBlockingStore{started: make(chan struct{}), release: release}
	svc := feedbackServiceForStore(root, store, feedbackTestWarn(t))
	tool := nestedDispatch{child: attributedRetrieve{}}
	system := buildSystemPrompt(false, false)
	sess := &replSession{
		runtime: newTestRuntime(t, root, system, agent.New(caller, agent.ContextManager{}), []agent.Tool{tool}),
		tools:   []agent.Tool{tool}, baseSystem: system, maxSteps: 16,
		clock: func() time.Time { return time.Unix(0, 0) }, feedback: svc,
	}
	var out strings.Builder
	if _, err := runOnce(context.Background(), &out, nil, sess, "dispatch", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	report, err := svc.close()
	if err != nil {
		t.Fatal(err)
	}
	if report.attempted != 0 || report.completed != 0 || store.signals.Load() != 0 {
		t.Fatalf("nested dispatch leaked into feedback: report=%+v signals=%d", report, store.signals.Load())
	}
}

func TestRunOnce_FinishesFeedbackRunOnErrorAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller *retrieveThenStopCaller
		cancel bool
	}{
		{name: "error", caller: &retrieveThenStopCaller{err: errors.New("provider stopped")}},
		{name: "cancel", caller: &retrieveThenStopCaller{entered: make(chan struct{})}, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(t.TempDir(), "feedback.db")
			svc, err := openFeedbackServiceAt(context.Background(), root, dbPath, feedbackTestWarn(t))
			if err != nil {
				t.Fatal(err)
			}
			fixed := time.Unix(1719600000, 0)
			obs := &observ{clock: func() time.Time { return fixed }}
			system := buildSystemPrompt(false, false)
			retrieve, _ := newCountingRetrieveTool("chunk")
			sess := &replSession{
				runtime: newTestRuntime(t, root, system, agent.New(tc.caller, agent.ContextManager{}), []agent.Tool{retrieve}),
				tools:   []agent.Tool{retrieve}, baseSystem: system, maxSteps: 16,
				clock: func() time.Time { return time.Unix(0, 0) }, obs: obs, feedback: svc,
			}
			var interrupts chan struct{}
			if tc.cancel {
				interrupts = make(chan struct{}, 1)
				go func() { <-tc.caller.entered; interrupts <- struct{}{} }()
			}
			var out strings.Builder
			if _, err := runOnce(context.Background(), &out, interrupts, sess, "find a", nil); err == nil {
				t.Fatal("runOnce returned nil error")
			}
			runID := fmt.Sprintf("%d-%d-1", fixed.UnixMilli(), os.Getpid())
			svc.admit(feedbackEvent{kind: feedbackPresentation, counted: true, at: time.Now(), runID: runID, step: 2, callID: "retrieve-1", sources: []agent.RetrievedSource{{StableKey: "key-a", Source: "a.go"}}}, true)
			if _, err := svc.close(); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", sqlitetest.FileURI(t, dbPath, ""))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var retrievals int
			if err := db.QueryRow(`SELECT COUNT(*) FROM feedback_retrievals`).Scan(&retrievals); err != nil || retrievals != 0 {
				t.Fatalf("retrievals=%d err=%v; finishRun did not clear %s run", retrievals, err, tc.name)
			}
		})
	}
}

func TestRunOneShot_ComposesFeedbackAndCloseDrainsSignal(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "retrieve-1", Type: "function", Function: provider.ToolCallFunction{Name: "retrieve", Arguments: json.RawMessage(`{"query":"a"}`)}}}}},
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "read-1", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}}}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	release := make(chan struct{})
	close(release)
	store := &feedbackBlockingStore{started: make(chan struct{}), release: release}
	svc := feedbackServiceForStore(root, store, feedbackTestWarn(t))
	system := buildSystemPrompt(false, false)
	sess := &replSession{
		runtime: newTestRuntime(t, root, system, agent.New(caller, agent.ContextManager{}), []agent.Tool{attributedRetrieve{}}),
		tools:   []agent.Tool{attributedRetrieve{}}, baseSystem: system, maxSteps: 16,
		clock: func() time.Time { return time.Unix(0, 0) }, feedback: svc,
	}
	var stdout, stderr strings.Builder
	if err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "find a"); err != nil {
		t.Fatalf("runOneShot: %v; stderr=%q", err, stderr.String())
	}
	report, err := svc.close()
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "done\n" || feedbackKindCount(store, feedbackpkg.SignalFileOpened) != 1 {
		t.Fatalf("stdout=%q report=%+v signals=%d", stdout.String(), report, store.signals.Load())
	}
}

func TestRunOnce_FeedbackObserverChainWeightsOnlySuccessfulRead(t *testing.T) {
	for _, tc := range []struct {
		name, readPath string
		wantWeight     bool
	}{
		{name: "successful read", readPath: "a.go", wantWeight: true},
		{name: "failed read", readPath: "missing.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(t.TempDir(), "feedback.db")
			svc, err := openFeedbackServiceAt(context.Background(), root, dbPath, feedbackTestWarn(t))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.writer.Exec(`INSERT INTO feedback_retrievals(retrieval_id,query,chunk_keys,created_at) VALUES('seed','q','key-a',1)`); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < feedbackpkg.DefaultConfig().WarmupSignals-1; i++ {
				if _, err := svc.writer.Exec(`INSERT INTO feedback_signals(retrieval_id,chunk_key,signal_kind,strength,created_at) VALUES('seed','seed-key','file_opened',0.3,1)`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.writer.Exec(`INSERT INTO feedback_aggregates(chunk_key,retrieval_count,weighted_score) VALUES('key-a',?,0.7)`, feedbackpkg.DefaultConfig().MinRetrievals-1); err != nil {
				t.Fatal(err)
			}

			caller := &scriptCaller{responses: []agent.ModelResult{
				{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "retrieve-1", Type: "function", Function: provider.ToolCallFunction{Name: "retrieve", Arguments: json.RawMessage(`{"query":"a"}`)}}}}},
				{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{ID: "read-1", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{"path":"` + tc.readPath + `"}`)}}}}},
				{Response: provider.ChatResponse{Content: "done"}},
			}}
			system := buildSystemPrompt(false, false)
			sess := &replSession{
				runtime: newTestRuntime(t, root, system, agent.New(caller, agent.ContextManager{}), []agent.Tool{attributedRetrieve{}}),
				tools:   []agent.Tool{attributedRetrieve{}}, baseSystem: system, maxSteps: 16,
				clock: func() time.Time { return time.Unix(0, 0) }, feedback: svc,
			}
			var out strings.Builder
			if _, err := runOnce(context.Background(), &out, nil, sess, "find a", nil); err != nil {
				t.Fatalf("runOnce: %v", err)
			}
			if _, err := svc.close(); err != nil {
				t.Fatal(err)
			}
			reader, err := feedbackpkg.NewSQLiteWeightReader(context.Background(), dbPath, feedbackpkg.DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()
			weights, err := reader.WeightsBatch(context.Background(), []string{"key-a"})
			if err != nil {
				t.Fatal(err)
			}
			if (weights["key-a"] != 0) != tc.wantWeight {
				t.Fatalf("weights=%v, want non-neutral=%v; output=%q", weights, tc.wantWeight, out.String())
			}
		})
	}
}

func TestRunOnceFlushesMarkdownBeforeProviderError(t *testing.T) {
	root := t.TempDir()
	sess := newTestSession(t, tokenThenErrorCaller{}, root)
	sess.color = true
	var out strings.Builder

	if _, err := runOnce(context.Background(), &out, nil, sess, "answer this", nil); err == nil {
		t.Fatal("runOnce must return the provider error")
	}

	got := out.String()
	if !strings.Contains(got, "\x1b[36mpart\x1b[0m\nerror: the run failed\n") {
		t.Fatalf("provider error inherited Markdown style or preceded pending bytes: %q", got)
	}
	if plain := ansiSGR.ReplaceAllString(got, ""); !strings.Contains(plain, "```go\npart\nerror: the run failed\n") {
		t.Fatalf("plain output order changed: %q", plain)
	}
}

// runOnce deliberately does not put sess.startupModelOptions on an agent.Request of
// its own: golem.Runtime owns model options (golem.Options.ModelOptions) and
// stamps them onto every turn's request. This pins that the -think options
// still reach the model through that path, so the REPL-side field is
// genuinely redundant rather than silently dropped.
func TestRunOnceAppliesRuntimeModelOptions(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "answer"}
	system := buildSystemPrompt(false, false)
	thinkOpts := thinkModelOptions("high") // exactly what -think=high produces
	runtime, err := golemruntime.New(context.Background(), golemruntime.Options{
		Root:         root,
		System:       system,
		MaxSteps:     16,
		ModelOptions: thinkOpts,
		Orchestrator: agent.New(caller, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })

	// main.go sets both golem.Options.ModelOptions and replSession.startupModelOptions
	// from the same -think value; mirror that so the test proves which one
	// actually carries the options to the model.
	sess := &replSession{
		runtime:             runtime,
		baseSystem:          system,
		maxSteps:            16,
		clock:               func() time.Time { return time.Unix(0, 0) },
		startupModelOptions: thinkOpts,
	}
	var out strings.Builder
	if _, err := runOnce(context.Background(), &out, nil, sess, "think hard about this", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.options.Think == nil || !*caller.options.Think {
		t.Fatalf("model options Think = %v, want true", caller.options.Think)
	}
	if caller.options.ThinkEffort != "high" {
		t.Fatalf("model options ThinkEffort = %q, want high", caller.options.ThinkEffort)
	}
}

func TestREPL_EndToEndReadOnly(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi there"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Turn 1: model asks to read hello.txt. Turn 2: model gives the final answer.
	toolCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "c1", Type: "function",
			Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{"path":"hello.txt"}`)},
		}},
	}
	finalAns := provider.ChatResponse{Content: "the file says hi there"}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: toolCall}, {Response: finalAns}}}

	var out strings.Builder
	in := strings.NewReader("read hello.txt\n")
	sess := newTestSession(t, caller, root)

	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, `> read_file {"path":"hello.txt"}`) {
		t.Errorf("missing tool-call line in:\n%s", got)
	}
	if !strings.Contains(got, "the file says hi there") {
		t.Errorf("missing final answer in:\n%s", got)
	}
	if !strings.Contains(got, "< 1 line") {
		t.Errorf("missing tool-result summary line in:\n%s", got)
	}
	if !strings.Contains(got, "done · 2 steps") {
		t.Errorf("missing/incorrect final footer in:\n%s", got)
	}
}

func TestREPL_SlashCommands(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{}
	var out strings.Builder
	in := strings.NewReader("/help\n/tools\n/model\n/clear\n/new\n/undo\n/bogus\n/exit\n")
	sess := newTestSession(t, caller, root)

	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	for _, want := range []string{"read_file", "(read)", "not yet routed", "session disabled (--no-session)", "unknown command", "writes disabled"} {
		if !strings.Contains(got, want) {
			t.Errorf("slash output missing %q in:\n%s", want, got)
		}
	}
	if caller.i != 0 {
		t.Errorf("model called %d times for slash-only input, want 0", caller.i)
	}
}

func TestREPL_CtrlCCancelsRunKeepsREPL(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{block: make(chan struct{})} // never unblocked => Chat waits on ctx
	var out strings.Builder
	in := strings.NewReader("long running\n")
	interrupts := make(chan struct{}, 1)
	sess := newTestSession(t, caller, root)

	go func() {
		time.Sleep(20 * time.Millisecond)
		interrupts <- struct{}{}
	}()

	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, interrupts, sess); err != nil {
		t.Fatalf("runREPL should not error on cancel: %v", err)
	}
	if !strings.Contains(out.String(), "canceled") {
		t.Errorf("expected a cancel notice, got:\n%s", out.String())
	}
}

// captureCaller records the full message list and model options of the first
// request it serves, then returns a final answer.
type captureCaller struct {
	messages []provider.ChatMessage
	system   string
	tools    []string // provider-received tool names, first request
	options  provider.ModelOptions
	answer   string
}

func (c *captureCaller) Chat(_ context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if c.messages == nil {
		c.messages = append([]provider.ChatMessage(nil), req.Messages...)
		c.options = req.Options
		for _, tool := range req.Tools {
			c.tools = append(c.tools, tool.Function.Name)
		}
		for _, m := range req.Messages {
			if m.Role == "system" {
				// system is the APPLICATION prompt the session composed: agent.Run
				// appends the #430 base contract to every effective prompt, and
				// that constant suffix is asserted raw through c.messages (see
				// TestREPL_HistoryReachesModelAsRealRoles), not here.
				c.system = strings.TrimSuffix(m.Content, "\n\n"+agent.ToolTrustContract)
				break
			}
		}
	}
	resp := provider.ChatResponse{Content: c.answer}
	if onToken != nil {
		_ = onToken(resp)
	}
	return agent.ModelResult{Response: resp}, nil
}

func testDataHomeGetenv(dataDir string) func(string) string {
	return func(k string) string {
		if k == "XDG_DATA_HOME" {
			return dataDir
		}
		return os.Getenv(k)
	}
}

func newSessionedTestSession(t *testing.T, caller agent.ModelCaller, root, id string) *replSession {
	t.Helper()
	tools, err := buildTools(root, nil)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "golem", "sessions.db")
	s, _, err := openSession(context.Background(), dbPath, id)
	if err != nil {
		t.Fatalf("openSession: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	system := buildSystemPrompt(false, false)
	orch := agent.New(caller, agent.ContextManager{})
	rt := newTestRuntimeWithStore(t, root, system, orch, nil, s.store)
	return &replSession{
		orch:       orch,
		runtime:    rt,
		tools:      tools,
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
		session:    s,
		getenv:     testDataHomeGetenv(dataDir),
	}
}

func TestREPL_HistoryReachesModelAsRealRoles(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "second answer"}
	sess := newSessionedTestSession(t, caller, root, "workspace:repl")

	// Seed a prior turn so it is fed as History on the next prompt.
	if err := sess.session.record(context.Background(), "earlier question", "earlier answer"); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	in := strings.NewReader("new question\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}

	// The system prompt is exactly the base prompt — history is sent as real messages, not appended.
	if caller.system != buildSystemPrompt(false, false) {
		t.Errorf("system must equal baseSystem (history is sent as real messages, not appended), got:\n%s", caller.system)
	}
	// Prior turn reaches the model as real user/assistant messages, ahead of the
	// current goal: system, user(prior), assistant(prior), user(goal).
	wantRoles := []string{"system", "user", "assistant", "user"}
	wantContent := []string{buildSystemPrompt(false, false) + "\n\n" + agent.ToolTrustContract, "earlier question", "earlier answer", "new question"}
	if len(caller.messages) != len(wantRoles) {
		t.Fatalf("messages = %+v, want %d entries", caller.messages, len(wantRoles))
	}
	for i := range wantRoles {
		if caller.messages[i].Role != wantRoles[i] || caller.messages[i].Content != wantContent[i] {
			t.Errorf("message %d = {%q,%q}, want {%q,%q}",
				i, caller.messages[i].Role, caller.messages[i].Content, wantRoles[i], wantContent[i])
		}
	}
	// The successful turn must still be persisted: 2 seeded + 2 new = 4.
	if len(sess.session.msgs) != 4 || sess.session.msgs[3].Content != "second answer" {
		t.Errorf("turn not persisted: %+v", sess.session.msgs)
	}
}

func TestREPL_PersistsToolTranscriptButResumesPlainHistory(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	toolCall := provider.ChatResponse{ToolCalls: []provider.ToolCall{{
		ID: "c1", Type: "function",
		Function: provider.ToolCallFunction{
			Name:      "read_file",
			Arguments: json.RawMessage(`{"path":"hello.txt"}`),
		},
	}}}
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: toolCall},
		{Response: provider.ChatResponse{Content: "it says hi"}},
	}}
	sess := newSessionedTestSession(t, caller, root, "workspace:toolhist")

	var out strings.Builder
	if err := runREPL(context.Background(), newScannerSource(strings.NewReader("read it\n"), &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if len(sess.session.msgs) != 4 {
		t.Fatalf("persisted messages = %+v, want user/tool-call/tool/final transcript", sess.session.msgs)
	}
	if sess.session.msgs[1].Role != "assistant" || len(sess.session.msgs[1].ToolCalls) == 0 {
		t.Fatalf("assistant tool call not persisted: %+v", sess.session.msgs[1])
	}
	if sess.session.msgs[2].Role != "tool" || sess.session.msgs[2].ToolName != "read_file" ||
		sess.session.msgs[2].ToolCallID != "c1" || sess.session.msgs[2].Content != "hi" {
		t.Fatalf("tool result not persisted: %+v", sess.session.msgs[2])
	}

	resume := &captureCaller{answer: "second"}
	sess.orch = agent.New(resume, agent.ContextManager{})
	sess.runtime = newTestRuntimeWithStore(t, root, sess.baseSystem, sess.orch, nil, sess.session.store)
	if err := runREPL(context.Background(), newScannerSource(strings.NewReader("again\n"), &out), &out, nil, sess); err != nil {
		t.Fatalf("second runREPL: %v", err)
	}
	roles := make([]string, len(resume.messages))
	for i, m := range resume.messages {
		roles[i] = m.Role
		if len(m.ToolCalls) != 0 || m.ToolName != "" || m.ToolCallID != "" {
			t.Fatalf("history message %d leaked tool metadata: %+v", i, m)
		}
	}
	wantRoles := []string{"system", "user", "assistant", "user"}
	if strings.Join(roles, ",") != strings.Join(wantRoles, ",") {
		t.Fatalf("resume roles = %v, want %v", roles, wantRoles)
	}
}

func TestRunOnceUnansweredFreshSessionDoesNotRefreshMissingRow(t *testing.T) {
	root := t.TempDir()
	sess := newSessionedTestSession(t, &scriptCaller{responses: []agent.ModelResult{{
		Response: provider.ChatResponse{},
	}}}, root, "workspace:unanswered")

	var out strings.Builder
	result, err := runOnce(context.Background(), &out, nil, sess, "question", nil)
	if err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if result.Answer != "" {
		t.Fatalf("answer = %q, want empty", result.Answer)
	}
	if strings.Contains(out.String(), "session state not refreshed") {
		t.Fatalf("unexpected refresh warning:\n%s", out.String())
	}
}

// failConversationSave makes every conversation insert fail with a plain
// SQLite error: neither a lost CAS nor a lock timeout, so runOnce demotes an
// answered turn to a success carrying a "session not saved" warning.
func failConversationSave(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `
		CREATE TRIGGER fail_conversation_save
		BEFORE INSERT ON conversations
		BEGIN
			SELECT RAISE(FAIL, 'forced save failure');
		END`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}
}

func TestRunOnceKeepsAnswerWhenSessionSaveFails(t *testing.T) {
	root := t.TempDir()
	sess := newSessionedTestSession(t, &scriptCaller{responses: []agent.ModelResult{{
		Response: provider.ChatResponse{Content: "completed answer"},
	}}}, root, "workspace:save-failure")
	failConversationSave(t, sess.session.db)

	var out strings.Builder
	result, err := runOnce(context.Background(), &out, nil, sess, "question", nil)
	if err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if result.Answer != "completed answer" {
		t.Fatalf("answer = %q, want completed answer", result.Answer)
	}
	if got := out.String(); !strings.Contains(got, "warning: the session could not be saved") ||
		!strings.Contains(got, "done ·") || strings.Contains(got, "\nerror:") {
		t.Fatalf("save failure did not preserve successful CLI output:\n%s", got)
	}
	if len(sess.session.msgs) != 0 {
		t.Fatalf("failed save changed cached session: %+v", sess.session.msgs)
	}
}

func TestREPL_DoesNotPersistCanceledRun(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{block: make(chan struct{})} // never unblocked
	sess := newSessionedTestSession(t, caller, root, "workspace:cancel")

	var out strings.Builder
	in := strings.NewReader("long running\n")
	interrupts := make(chan struct{}, 1)
	go func() {
		time.Sleep(20 * time.Millisecond)
		interrupts <- struct{}{}
	}()
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, interrupts, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if len(sess.session.msgs) != 0 {
		t.Errorf("canceled run must not persist, got %+v", sess.session.msgs)
	}
}

func TestREPL_ReadOnlyDeniesWriteAttempt(t *testing.T) {
	root := t.TempDir()
	// Model attempts a write in a read-only session, then answers.
	writeCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "write_file",
				Arguments: json.RawMessage(`{"path":"out.txt","content":"x\n"}`),
			},
		}},
	}
	finalAns := provider.ChatResponse{Content: "could not write"}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: writeCall}, {Response: finalAns}}}
	sess := newTestSession(t, caller, root) // read-only: no write tools, nil approver
	var out strings.Builder
	in := strings.NewReader("please write out.txt\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if strings.Contains(out.String(), "Apply this change?") {
		t.Fatalf("read-only session must not show an approval prompt:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "out.txt")); !os.IsNotExist(err) {
		t.Fatal("read-only session must not create a file")
	}
}

func TestREPL_AllowWriteApprovedWriteApplies(t *testing.T) {
	root := t.TempDir()
	writeCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "write_file",
				Arguments: json.RawMessage(`{"path":"out.txt","content":"hello\n"}`),
			},
		}},
	}
	finalAns := provider.ChatResponse{Content: "wrote it"}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: writeCall}, {Response: finalAns}}}
	sess := newWriteEnabledTestSession(t, caller, root)

	var out strings.Builder
	in := strings.NewReader("write out.txt\ny\n") // goal, then approve the write
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "out.txt"))
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("approved write not applied: got %q err %v\nout:\n%s", got, err, out.String())
	}
	if !strings.Contains(out.String(), "Apply this change?") {
		t.Fatalf("approval prompt missing:\n%s", out.String())
	}
}

func TestRunOncePreservesMarkdownAcrossApprovalToolAndCancel(t *testing.T) {
	root := t.TempDir()
	caller := &interleavedCancelCaller{
		streamed: make(chan struct{}),
		toolCall: provider.ToolCall{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "write_file",
				Arguments: json.RawMessage(`{"path":"out.txt","content":"hello\n"}`),
			},
		},
	}
	sess := newWriteEnabledTestSession(t, caller, root)
	sess.color = true
	interrupts := make(chan struct{}, 1)
	go func() {
		<-caller.streamed
		interrupts <- struct{}{}
	}()

	var out strings.Builder
	_, err := runOnce(context.Background(), &out, interrupts, sess, "write out.txt", newScannerSource(strings.NewReader("y\n"), &out))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runOnce error = %v, want context canceled", err)
	}

	plain := ansiSGR.ReplaceAllString(out.String(), "")
	position := 0
	for _, want := range []string{
		"```go\npart\n",
		"step 1/16\n",
		"new file: out.txt\n+hello\n",
		"Apply this change? [y/N] ",
		`> write_file {"path":"out.txt","content":"hello\n"}`,
		"< write out.txt\n",
		"continued\n",
		"canceled\n",
	} {
		i := strings.Index(plain[position:], want)
		if i < 0 {
			t.Fatalf("output missing %q after byte %d:\n%s", want, position, plain)
		}
		position += i + len(want)
	}
	if strings.Count(plain, "```") != 1 {
		t.Fatalf("renderer changed model Markdown fence bytes:\n%s", plain)
	}
	if sgrActive(out.String()) {
		t.Fatalf("terminal style remained active after cancellation: %q", out.String())
	}
}

func TestREPL_AllowWriteDeniedWriteSkips(t *testing.T) {
	root := t.TempDir()
	writeCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "write_file",
				Arguments: json.RawMessage(`{"path":"out.txt","content":"hello\n"}`),
			},
		}},
	}
	finalAns := provider.ChatResponse{Content: "ok, skipped"}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: writeCall}, {Response: finalAns}}}
	sess := newWriteEnabledTestSession(t, caller, root)

	var out strings.Builder
	in := strings.NewReader("write out.txt\nn\n") // goal, then deny the write
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "out.txt")); !os.IsNotExist(err) {
		t.Fatal("denied write must not create the file")
	}
}

// A tool approval whose question cannot be printed ends the REPL (exit 1):
// the write does not run, the "y" typed for it stays unread, and no later
// goal is read. The approver's error reaches runREPL through the real agent
// runtime with its chain intact.
func TestREPL_ApprovalQuestionWriteFailureEndsTheREPL(t *testing.T) {
	root := t.TempDir()
	writeCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "w1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "write_file",
				Arguments: json.RawMessage(`{"path":"out.txt","content":"hello\n"}`),
			},
		}},
	}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: writeCall}, {Response: provider.ChatResponse{Content: "wrote it"}}}}
	sess := newWriteEnabledTestSession(t, caller, root)

	// The scanner prints both prompts to a writer that fails: a goal read
	// ignores that, an answer read cannot.
	src := &countingModelSource{inner: newScannerSource(strings.NewReader("write out.txt\ny\nnext goal\n"), failWriter{})}
	var out strings.Builder
	err := runREPL(context.Background(), src, &out, nil, sess)
	checkREPLEndedUnshown(t, err, src, 1, "y")
	if _, err := os.Stat(filepath.Join(root, "out.txt")); !os.IsNotExist(err) {
		t.Error("the write ran without an approval anyone saw")
	}
	if caller.i != 1 {
		t.Errorf("model calls = %d, want 1: the run ends at the approval", caller.i)
	}
}

// After /grants clear the next goal re-runs admission. When its section
// cannot be shown, the REPL ends (exit 1) before the goal runs, reading no
// answer and no further goal, and nothing is installed, local included.
func TestREPL_ReadmissionSectionWriteFailureEndsTheREPL(t *testing.T) {
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, &fakePrompt{answer: true})
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: provider.ChatResponse{Content: "ran"}}}}
	sess := newTestSession(t, caller, t.TempDir())
	sess.destAdmission = adm
	slash(t, sess, "/grants clear")
	adm.setReplOut(failWriter{})
	src := newCountingSource(sess, "test prompt\nyes\nnext goal\n")

	var out strings.Builder
	err := runREPL(context.Background(), src, &out, nil, sess)
	checkREPLEndedUnshown(t, err, src, 0, "yes")
	if !errors.Is(err, provider.ErrDestinationDenied) {
		t.Errorf("err = %v, want ErrDestinationDenied as well", err)
	}
	if caller.i != 0 || len(src.goals()) != 0 {
		t.Errorf("goal ran after the failure: model calls %d, recorded %q", caller.i, src.goals())
	}
	if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); !errors.Is(err, provider.ErrDestinationDenied) {
		t.Errorf("gate installed after the refused re-admission: Bind = %v", err)
	}
}

func newWriteEnabledTestSession(t *testing.T, caller agent.ModelCaller, root string) *replSession {
	t.Helper()
	readTools, err := buildTools(root, nil)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	store := openTestStore(t, root)
	writeTools, journal, err := buildWriteTools(root, store, testStoreGetenv(store), nil)
	if err != nil {
		t.Fatalf("buildWriteTools: %v", err)
	}
	system := buildSystemPrompt(true, false)
	orch := agent.New(caller, agent.ContextManager{})
	return &replSession{
		orch:       orch,
		runtime:    newTestRuntime(t, root, system, orch, writeTools),
		tools:      append(readTools, writeTools...),
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
		journal:    journal,
		allowWrite: true,
	}
}

func newExecOnlyTestSession(t *testing.T, caller agent.ModelCaller, root string) *replSession {
	t.Helper()
	readTools, err := buildTools(root, nil)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	bg := tools.NewBackgroundManager()
	t.Cleanup(bg.Shutdown)
	execTools, err := buildExecTools(root, bg, tools.ExecToolsOptions{})
	if err != nil {
		t.Fatalf("buildExecTools: %v", err)
	}
	system := buildSystemPrompt(false, true)
	orch := agent.New(caller, agent.ContextManager{})
	return &replSession{
		orch:       orch,
		runtime:    newTestRuntime(t, root, system, orch, execTools),
		tools:      append(readTools, execTools...),
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
		allowExec:  true,
		bgManager:  bg,
	}
}

// TestRunOnceExecOnlyWiresApprover verifies that -allow-exec alone (no -allow-write)
// wires the approval gate. The model emits a run_command call; the user denies it with
// "n"; the test asserts the "Run this command?" prompt was shown and no file was
// written (i.e. the approver was actually invoked).
func TestRunOnceExecOnlyWiresApprover(t *testing.T) {
	root := t.TempDir()
	execCall := provider.ChatResponse{
		ToolCalls: []provider.ToolCall{{
			ID: "e1", Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "run_command",
				Arguments: json.RawMessage(`{"argv":["echo","hello"]}`),
			},
		}},
	}
	finalAns := provider.ChatResponse{Content: "ok, skipped"}
	caller := &scriptCaller{responses: []agent.ModelResult{{Response: execCall}, {Response: finalAns}}}
	sess := newExecOnlyTestSession(t, caller, root)

	var out strings.Builder
	in := strings.NewReader("run something\nn\n") // goal, then deny the exec
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if !strings.Contains(out.String(), "Run this command?") {
		t.Errorf("exec-only session must show 'Run this command?' approval prompt:\n%s", out.String())
	}
}

func TestREPL_ClearAndNew(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{}
	sess := newSessionedTestSession(t, caller, root, "workspace:cn")
	if err := sess.session.record(context.Background(), "q", "a"); err != nil {
		t.Fatal(err)
	}
	oldID := sess.session.id

	var out strings.Builder
	in := strings.NewReader("/clear\n/new\n/exit\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "session cleared") {
		t.Errorf("/clear output missing in:\n%s", got)
	}
	if !strings.Contains(got, "session: golem:") {
		t.Errorf("/new must announce a new golem: id in:\n%s", got)
	}
	if sess.session.id == oldID || !strings.HasPrefix(sess.session.id, "golem:") {
		t.Errorf("/new did not switch session id: %q", sess.session.id)
	}
}

func TestREPL_SessionsListsStoredSessions(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{}
	sess := newSessionedTestSession(t, caller, root, "workspace:list")
	if err := sess.session.record(context.Background(), "current question", "current answer"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.session.store.Save(context.Background(), conversation.Conversation{
		ID:       "user:other",
		Title:    "other title",
		Messages: []conversation.Message{{Role: "user", Content: "other"}},
	}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	in := strings.NewReader("/sessions\n/exit\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	for _, want := range []string{"sessions:", "workspace:list", "2 messages", "current question", "user:other", "1 message", "other title"} {
		if !strings.Contains(got, want) {
			t.Errorf("/sessions output missing %q in:\n%s", want, got)
		}
	}
}

func TestREPL_ResumeSwitchesActiveSession(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "new answer"}
	sess := newSessionedTestSession(t, caller, root, "workspace:current")
	if err := sess.session.record(context.Background(), "current question", "current answer"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.session.store.Save(context.Background(), conversation.Conversation{
		ID:    "user:other",
		Title: "other question",
		Messages: []conversation.Message{
			{Role: "user", Content: "other question"},
			{Role: "assistant", Content: "other answer"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	in := strings.NewReader("/resume user:other\nfollow up\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if sess.session.id != "user:other" {
		t.Fatalf("active session = %q, want user:other", sess.session.id)
	}
	if !strings.Contains(out.String(), "session: user:other resumed, 2 messages") {
		t.Fatalf("resume output missing in:\n%s", out.String())
	}
	wantRoles := []string{"system", "user", "assistant", "user"}
	wantContent := []string{buildSystemPrompt(false, false) + "\n\n" + agent.ToolTrustContract, "other question", "other answer", "follow up"}
	if len(caller.messages) != len(wantRoles) {
		t.Fatalf("messages = %+v, want %d entries", caller.messages, len(wantRoles))
	}
	for i := range wantRoles {
		if caller.messages[i].Role != wantRoles[i] || caller.messages[i].Content != wantContent[i] {
			t.Errorf("message %d = {%q,%q}, want {%q,%q}",
				i, caller.messages[i].Role, caller.messages[i].Content, wantRoles[i], wantContent[i])
		}
	}
}

func TestREPL_SearchSessions(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{}
	sess := newSessionedTestSession(t, caller, root, "workspace:search")
	if err := sess.session.record(context.Background(), "approval prompts", "writes require approval"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.session.store.Save(context.Background(), conversation.Conversation{
		ID:       "user:other",
		Title:    "other",
		Messages: []conversation.Message{{Role: "user", Content: "quantum notes"}},
	}); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	in := strings.NewReader("/search-sessions approval\n/exit\n")
	if err := runREPL(context.Background(), newScannerSource(in, &out), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "session search:") || !strings.Contains(got, "workspace:search") ||
		!strings.Contains(got, "approval prompts") || strings.Contains(got, "user:other") {
		t.Fatalf("search output wrong:\n%s", got)
	}
}

// barrierCaller signals entry, then blocks until its context is canceled.
type barrierCaller struct {
	started chan struct{}
	once    sync.Once
}

func (b *barrierCaller) Chat(ctx context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return agent.ModelResult{}, ctx.Err()
}

// newTracingSession builds a session whose observ records traces under a temp
// XDG root, returning the session and the trace directory.
func newTracingSession(t *testing.T, caller agent.ModelCaller) (*replSession, string) {
	t.Helper()
	root := t.TempDir()
	base := t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return base
		}
		return ""
	}
	o, err := newObserv(getenv, root, true, false, func() time.Time { return time.Unix(1719600000, 0) })
	if err != nil {
		t.Fatalf("newObserv: %v", err)
	}
	sess := newTestSession(t, caller, root)
	sess.obs = o
	return sess, o.traceDir
}

// recordedTraceStatus reads the single trace file in dir and returns its
// recorded status field.
func recordedTraceStatus(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("trace files = %d, want 1", len(entries))
	}
	b, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var trace struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(b, &trace); err != nil {
		t.Fatalf("parse trace: %v", err)
	}
	return trace.Status
}

func TestRunOnceApproverFirstCancelIsCanceled(t *testing.T) {
	// Approver-first ordering, barrier-forced by construction: Run returns
	// context.Canceled synchronously (an interrupted approval mapped by the
	// approver) and there is NO watcher (interrupts is nil), so only the
	// synchronous normalization in runOnce can make runCtx canceled. Pins both
	// the rendered line and the status recorded to the trace, which is what
	// telemetry consumers see.
	sess, traceDir := newTracingSession(t, errCaller{err: context.Canceled})
	var out strings.Builder
	_, runErr := runOnce(context.Background(), &out, nil, sess, "goal", nil)
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("runErr = %v, want context.Canceled", runErr)
	}
	if !strings.Contains(out.String(), "canceled") || strings.Contains(out.String(), "error:") {
		t.Fatalf("approver-first cancel rendered:\n%s\nwant canceled, never error:", out.String())
	}
	if status := recordedTraceStatus(t, traceDir); status != "canceled" {
		t.Fatalf("recorded trace status = %q, want canceled", status)
	}
}

func TestRunOnceWatcherFirstCancelIsCanceled(t *testing.T) {
	// Watcher-first ordering, barrier-forced: the model blocks until the
	// interrupt watcher cancels runCtx, so runCtx.Err() is already non-nil
	// when Run returns. Must classify identically to approver-first.
	caller := &barrierCaller{started: make(chan struct{})}
	sess, traceDir := newTracingSession(t, caller)
	interrupts := make(chan struct{}, 1)
	go func() {
		<-caller.started
		interrupts <- struct{}{}
	}()
	var out strings.Builder
	_, runErr := runOnce(context.Background(), &out, interrupts, sess, "goal", nil)
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("runErr = %v, want context.Canceled", runErr)
	}
	if !strings.Contains(out.String(), "canceled") || strings.Contains(out.String(), "error:") {
		t.Fatalf("watcher-first cancel rendered:\n%s\nwant canceled, never error:", out.String())
	}
	if status := recordedTraceStatus(t, traceDir); status != "canceled" {
		t.Fatalf("recorded trace status = %q, want canceled", status)
	}
}

// fakeGoalEditor scripts Compose; it records the seeds it was given.
type fakeGoalEditor struct {
	available bool
	text      string
	err       error
	seeds     []string
	composes  int
}

func (f *fakeGoalEditor) Available() bool { return f.available }
func (f *fakeGoalEditor) Compose(_ context.Context, seed string) (string, error) {
	f.composes++
	f.seeds = append(f.seeds, seed)
	return f.text, f.err
}

func TestREPL_EditComposesAForcedGoal(t *testing.T) {
	// /edit seeds the editor and the edited text becomes the goal: recorded,
	// then run against the model. /edit itself is never recorded.
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{{
		Response: provider.ChatResponse{Content: "done"},
	}}}
	sess := newTestSession(t, caller, root)
	ed := &fakeGoalEditor{available: true, text: "edited goal\n"}
	sess.goalEditor = ed

	var out strings.Builder
	src := &recordingSource{scannerSource: newScannerSource(strings.NewReader("/edit fix the bug\n"), &out)}
	if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if len(ed.seeds) != 1 || ed.seeds[0] != "fix the bug" {
		t.Fatalf("seeds = %q, want [\"fix the bug\"]", ed.seeds)
	}
	if len(src.recorded) != 1 || src.recorded[0] != "edited goal" {
		t.Fatalf("recorded goals = %q, want the trimmed edited goal only", src.recorded)
	}
	if caller.i != 1 {
		t.Fatalf("model called %d times, want 1", caller.i)
	}
}

func TestREPL_EditResultStartingWithSlashRunsAsGoal(t *testing.T) {
	// The forced flag bypasses slash dispatch exactly once: an edited goal of
	// "/exit" is a model goal, not a command.
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{{
		Response: provider.ChatResponse{Content: "done"},
	}}}
	sess := newTestSession(t, caller, root)
	sess.goalEditor = &fakeGoalEditor{available: true, text: "/exit"}

	var out strings.Builder
	src := &recordingSource{scannerSource: newScannerSource(strings.NewReader("/edit\n"), &out)}
	if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if caller.i != 1 {
		t.Fatalf("model called %d times, want 1: \"/exit\" must run as a goal", caller.i)
	}
	if len(src.recorded) != 1 || src.recorded[0] != "/exit" {
		t.Fatalf("recorded goals = %q, want [\"/exit\"]", src.recorded)
	}
}

func TestREPL_EditUnavailable(t *testing.T) {
	// nil and Available()==false both refuse before any runner involvement, so
	// a piped script can never spawn an interactive editor.
	for _, tc := range []struct {
		name   string
		editor goalEditor
	}{
		{"nil editor", nil},
		{"unavailable editor", &fakeGoalEditor{available: false, text: "never"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			caller := &scriptCaller{}
			sess := newTestSession(t, caller, root)
			sess.goalEditor = tc.editor

			var out strings.Builder
			src := &recordingSource{scannerSource: newScannerSource(strings.NewReader("/edit\n"), &out)}
			if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			if !strings.Contains(out.String(), "/edit requires an interactive terminal") {
				t.Fatalf("missing unavailable message in:\n%s", out.String())
			}
			if fe, ok := tc.editor.(*fakeGoalEditor); ok && fe.composes != 0 {
				t.Fatalf("Compose invoked %d times on an unavailable editor, want 0", fe.composes)
			}
			if caller.i != 0 || len(src.recorded) != 0 {
				t.Fatalf("model calls=%d goals=%q, want none", caller.i, src.recorded)
			}
		})
	}
}

func TestREPL_EditErrorAndEmptyYieldNoGoal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		editor   *fakeGoalEditor
		wantOut  string
		wantSkip string
	}{
		{"runner error", &fakeGoalEditor{available: true, err: errors.New("exit status 3")}, "edit failed:", ""},
		{"oversized", &fakeGoalEditor{available: true, err: errEditTooLarge}, goalLimitWarning, "edit failed:"},
		{"empty content", &fakeGoalEditor{available: true, text: "  \n "}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			caller := &scriptCaller{}
			sess := newTestSession(t, caller, root)
			sess.goalEditor = tc.editor

			var out strings.Builder
			src := &recordingSource{scannerSource: newScannerSource(strings.NewReader("/edit\n"), &out)}
			if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Fatalf("output missing %q:\n%s", tc.wantOut, out.String())
			}
			if tc.wantSkip != "" && strings.Contains(out.String(), tc.wantSkip) {
				t.Fatalf("output must not contain %q:\n%s", tc.wantSkip, out.String())
			}
			if caller.i != 0 || len(src.recorded) != 0 {
				t.Fatalf("model calls=%d goals=%q, want none", caller.i, src.recorded)
			}
		})
	}
}

// TestREPLIntegrationPartialInputDoubleCtrlCExits is spec 13.1 case 2 driven
// through the production seam rather than the editor in isolation: newInput
// selects the editor, replControl owns the arm/hint policy, withLineSource
// owns Close, and runREPL is the loop.
//
// The invariant it guards is spec 7.4. replControl.enterPrompt clears the arm,
// and runREPL calls it once per loop iteration. If the interrupt cycle ever
// returned from ReadGoal, runREPL would loop, re-enter the prompt, clear the
// arm, and a second Ctrl-C could never quit -- so this cannot be replaced by
// asserting on the editor alone.
func TestREPLIntegrationPartialInputDoubleCtrlCExits(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{}
	sess := newTestSession(t, caller, root)

	stdin, stdout := tempDescriptors(t)
	out := &lockedBuffer{}
	errOut := &lockedBuffer{}
	ops := &fakeTermOps{
		ttys:  map[int]bool{int(stdin.Fd()): true, int(stdout.Fd()): true},
		sizes: [][2]int{{80, 24}},
	}

	replCtx, cancelREPL := context.WithCancel(context.Background())
	defer cancelREPL()
	interrupts := make(chan struct{}, 1)
	ctrl := newReplControl(out, errOut, interrupts, cancelREPL)
	sess.control = ctrl

	// Two presses with typed text before the first and nothing between them.
	// Separate chunks so the second 0x03 cannot be consumed by the same read
	// as the first, which is what makes this two distinct presses.
	in := &chunkReader{chunks: [][]byte{[]byte("partial input\x03"), []byte("\x03")}}
	src := newInput(inputConfig{
		Stdin: stdin, Stdout: stdout, Stderr: errOut,
		In: in, Out: out,
		UseHistory:  false,
		Getenv:      func(string) string { return "" },
		Root:        root,
		Ops:         ops,
		OnInterrupt: ctrl.interrupt,
	})
	if _, isEditor := src.(*editorSource); !isEditor {
		t.Fatalf("newInput selected %T, want the editor: this test must exercise the editor path", src)
	}
	ctrl.setIdleDisplay(src.IdleDisplay)

	done := make(chan error, 1)
	go func() {
		done <- withLineSource(src, func(s lineSource) error {
			return runREPL(replCtx, s, out, interrupts, sess)
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runREPL after a double Ctrl-C = %v, want a clean exit", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runREPL did not exit after two idle Ctrl-C presses")
	}

	if got := strings.Count(out.String(), ctrlCHint); got != 1 {
		t.Fatalf("hint printed %d times, want exactly 1: the first press arms, the second quits", got)
	}
	if caller.i != 0 {
		t.Fatalf("model called %d times, want 0: a discarded partial line is never a goal", caller.i)
	}
	// The "was the discarded line resubmitted" check that used to live here was
	// removed rather than kept: x/term never flushes the echo on the Ctrl-C
	// path, so the substring it looked for could not appear whatever the
	// implementation did, and it would not have noticed the Terminal never
	// being recreated. TestEditorSourceCtrlCDiscardsRetainedBytesAndContinues
	// asserts that property where it is observable -- on the goal the next line
	// produces.
	// Production Close ownership ran: every raw window this REPL opened was
	// closed, so the shell is not left in raw mode.
	makeRaw, restore, _ := ops.counts()
	if makeRaw == 0 || makeRaw != restore {
		t.Fatalf("MakeRaw=%d Restore=%d, want equal and non-zero", makeRaw, restore)
	}
}

func TestSlashNewClearsGrants(t *testing.T) {
	root := t.TempDir()
	sess := newSessionedTestSession(t, &captureCaller{answer: "x"}, root, "workspace:current")
	sess.grants = newApprovalGrants()
	sess.grants.grant(grantScopeExec, "exec:abc")
	var out strings.Builder
	if _, exit := dispatchSlash(context.Background(), &out, sess, "/new"); exit {
		t.Fatal("/new must not exit")
	}
	if sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("/new must clear session grants")
	}
}

func TestSlashNewClearsGrantsWithoutSession(t *testing.T) {
	// --no-session still runs an approver, so grants can exist; /new must
	// clear them even though there is no conversation session to renew (D8).
	sess := &replSession{grants: newApprovalGrants()}
	sess.grants.grant(grantScopeExec, "exec:abc")
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/new")
	if sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("/new must clear grants under --no-session")
	}
}

func TestSlashClearClearsGrants(t *testing.T) {
	root := t.TempDir()
	sess := newSessionedTestSession(t, &captureCaller{answer: "x"}, root, "workspace:current")
	sess.grants = newApprovalGrants()
	sess.grants.grant(grantScopeExec, "exec:abc")
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/clear")
	if sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("/clear must clear session grants")
	}
}

func TestSlashClearClearsGrantsWithoutSession(t *testing.T) {
	sess := &replSession{grants: newApprovalGrants()}
	sess.grants.grant(grantScopeExec, "exec:abc")
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/clear")
	if sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("/clear must clear grants under --no-session")
	}
}

func TestSlashResumeClearsGrantsOnlyOnSuccess(t *testing.T) {
	root := t.TempDir()
	sess := newSessionedTestSession(t, &captureCaller{answer: "x"}, root, "workspace:current")
	sess.grants = newApprovalGrants()
	if _, err := sess.session.store.Save(context.Background(), conversation.Conversation{
		ID:    "user:other",
		Title: "other question",
		Messages: []conversation.Message{
			{Role: "user", Content: "other question"},
			{Role: "assistant", Content: "other answer"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Failure first: an unknown id must NOT clear grants.
	sess.grants.grant(grantScopeExec, "exec:abc")
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/resume does-not-exist")
	if !sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("failed /resume must keep grants")
	}
	// Success: switching to the saved session clears.
	_, _ = dispatchSlash(context.Background(), &out, sess, "/resume user:other")
	if sess.grants.granted(grantScopeExec, "exec:abc") {
		t.Fatal("successful /resume must clear grants")
	}
}

func autoEditsSession() *replSession {
	return &replSession{allowWrite: true, grants: newApprovalGrants()}
}

func TestAutoEditsToggleAndStatus(t *testing.T) {
	sess := autoEditsSession()
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits")
	if !strings.Contains(out.String(), "auto-edits: off") {
		t.Fatalf("default state must report off:\n%s", out.String())
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits on")
	if !strings.Contains(out.String(), "auto-edits: on") {
		t.Fatalf("on must confirm:\n%s", out.String())
	}
	if !sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		t.Fatal("/auto-edits on must grant the write-class key under the files scope")
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits off")
	if sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		t.Fatal("/auto-edits off must revoke the write-class key")
	}
}

func TestAutoEditsReflectsApproverGrant(t *testing.T) {
	// "a" on a write prompt and /auto-edits are one state: granting via the
	// store must flip the reported status to on.
	sess := autoEditsSession()
	sess.grants.grant(grantScopeFiles, tools.WriteClassApprovalKey)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits")
	if !strings.Contains(out.String(), "auto-edits: on") {
		t.Fatalf("status must reflect an approver-set class grant:\n%s", out.String())
	}
}

func TestAutoEditsLazyInitStoresForReal(t *testing.T) {
	// D9 (REV 3): a nil store must never produce a lying "on". The command
	// lazily initializes the store, so "on" always means stored.
	sess := &replSession{allowWrite: true} // grants nil
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits on")
	if !strings.Contains(out.String(), "auto-edits: on") {
		t.Fatalf("on must confirm:\n%s", out.String())
	}
	if sess.grants == nil || !sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		t.Fatal("reported on must be backed by a real stored grant")
	}
}

func TestAutoEditsRequiresAllowWrite(t *testing.T) {
	// The in-session /allow-write hint is the Trusted text (#387); the Inspect
	// and Preview variants are pinned in TestCapabilityHintsFollowProfile.
	sess := &replSession{profile: golemruntime.ProfileTrusted, allowWrite: false, grants: newApprovalGrants()}
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits on")
	if !strings.Contains(out.String(), "writes disabled; run /allow-write or start with -allow-write") {
		t.Fatalf("must mirror /undo's gate:\n%s", out.String())
	}
	if sess.grants.granted(grantScopeFiles, tools.WriteClassApprovalKey) {
		t.Fatal("gated toggle must not grant")
	}
}

func TestAutoEditsBadArgUsage(t *testing.T) {
	sess := autoEditsSession()
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits maybe")
	if !strings.Contains(out.String(), "usage: /auto-edits [on|off]") {
		t.Fatalf("bad arg must print usage:\n%s", out.String())
	}
}

func TestToolsListsAutoEditState(t *testing.T) {
	sess := autoEditsSession()
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/tools")
	if !strings.Contains(out.String(), "auto-edits: off") {
		t.Fatalf("/tools must surface auto-edit state when writes are enabled:\n%s", out.String())
	}
}

func TestGrantsCommandCountAndClear(t *testing.T) {
	sess := autoEditsSession()
	sess.grants.grant(grantScopeExec, "exec:abc")
	sess.grants.grant(grantScopeFiles, tools.WriteClassApprovalKey)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants")
	if !strings.Contains(out.String(), "session grants: 2") {
		t.Fatalf("/grants must report the count:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "auto-edits: on") {
		t.Fatalf("/grants must surface auto-edit state when writes are enabled:\n%s", out.String())
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants clear")
	if !strings.Contains(out.String(), "session grants cleared") {
		t.Fatalf("/grants clear must confirm:\n%s", out.String())
	}
	if sess.grants.count() != 0 {
		t.Fatal("/grants clear must revoke everything")
	}
	// Revoking everything includes the write-class grant: auto-edits reads off.
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/auto-edits")
	if !strings.Contains(out.String(), "auto-edits: off") {
		t.Fatalf("auto-edits must read off after /grants clear:\n%s", out.String())
	}
}

func TestGrantsCommandBadArgUsage(t *testing.T) {
	sess := autoEditsSession()
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/grants nonsense")
	if !strings.Contains(out.String(), "usage: /grants [revoke <id> | clear]") {
		t.Fatalf("bad arg must print usage:\n%s", out.String())
	}
}

// --- /jobs (#346): pull-based visibility and user-direct stop ---

func TestJobsDisabledWithoutManager(t *testing.T) {
	// The in-session /allow-exec hint is the Trusted text (#387); the Inspect
	// and Preview variants are pinned in TestCapabilityHintsFollowProfile.
	sess := &replSession{profile: golemruntime.ProfileTrusted}
	var out strings.Builder
	if _, exit := dispatchSlash(context.Background(), &out, sess, "/jobs"); exit {
		t.Fatal("/jobs must not exit")
	}
	if !strings.Contains(out.String(), "exec disabled; run /allow-exec or start with -allow-exec") {
		t.Fatalf("nil manager must report background exec disabled:\n%s", out.String())
	}
}

func TestJobsEmptyListUsageAndUnknownHandle(t *testing.T) {
	sess := &replSession{bgManager: tools.NewBackgroundManager()}
	t.Cleanup(sess.bgManager.Shutdown)

	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/jobs")
	if !strings.Contains(out.String(), "no background jobs") {
		t.Fatalf("empty manager must report no jobs:\n%s", out.String())
	}

	for _, bad := range []string{"/jobs stop", "/jobs bogus", "/jobs stop h extra"} {
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, bad)
		if got := out.String(); !strings.Contains(got, "usage: /jobs [stop <handle>]") {
			t.Fatalf("%q must print the exact usage line:\n%s", bad, got)
		}
	}

	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/jobs stop bg-nope")
	if got, want := out.String(), "stop failed: job \"bg-nope\" could not be stopped; /jobs lists the handles\n"; got != want {
		t.Fatalf("unknown handle = %q, want %q", got, want)
	}
}

func TestRenderJobStopResultCanceled(t *testing.T) {
	var out strings.Builder
	renderJobStopResult(&out, "bg-1", tools.JobStatus{Handle: "bg-1", State: "running"}, context.Canceled)
	if got, want := out.String(), "stop requested for bg-1; still reaping\n"; got != want {
		t.Errorf("renderJobStopResult(canceled) = %q, want %q", got, want)
	}
}

func TestRenderJobLineNeutralizesTerminalControls(t *testing.T) {
	// Every listed control class: newline/CR (C0), ESC, C1 CSI U+009B, bidi
	// controls. The argv goes through the dedicated one-line renderer; raw
	// control bytes must never reach the terminal.
	st := tools.JobStatus{
		Handle: "bg-1",
		State:  "running",
		PID:    42,
		Argv:   []string{"echo", "\x1b[2J", "\u009b", "a\nb", "c\rd", "\u202evil", "\u2066x\u2069"},
	}
	line := renderJobLine(st)
	if strings.ContainsAny(line, "\n\r") {
		t.Fatalf("job line must be one line: %q", line)
	}
	for _, raw := range []string{"\x1b", "\u009b", "\u202e", "\u2066", "\u2069"} {
		if strings.Contains(line, raw) {
			t.Fatalf("job line retained control %q: %q", raw, line)
		}
	}
	for _, escaped := range []string{`\x1b`, `\u009b`, `\n`, `\r`, `\u202e`, `\u2066`, `\u2069`} {
		if !strings.Contains(line, escaped) {
			t.Fatalf("job line omitted visible escape %q: %q", escaped, line)
		}
	}
	for _, want := range []string{"bg-1", "running", "pid=42"} {
		if !strings.Contains(line, want) {
			t.Fatalf("job line missing %q: %q", want, line)
		}
	}
}

func TestRenderJobLineShowsExitCodeWhenKnown(t *testing.T) {
	st := tools.JobStatus{Handle: "bg-2", State: "exited", PID: 7, ExitCode: 3, ExitKnown: true,
		Argv: []string{"true"}}
	line := renderJobLine(st)
	for _, want := range []string{"bg-2", "exited", "exit=3", "pid=7", "true"} {
		if !strings.Contains(line, want) {
			t.Fatalf("finished job line missing %q: %q", want, line)
		}
	}
}

// TestRenderJobNotes pins backend notes (#576) in the human /jobs views: a
// refused sandbox cleanup is a security signal, so the listing entry and both
// final stop results show it, one indented line per note. Without notes the
// renderings are unchanged.
func TestRenderJobNotes(t *testing.T) {
	notes := []string{"sandbox temp cleanup: replaced", "second"}
	st := tools.JobStatus{Handle: "bg-3", State: "exited", PID: 9, ExitCode: 0, ExitKnown: true,
		Argv: []string{"true"}, Notes: notes}
	if got, want := renderJobLine(st),
		"bg-3  exited exit=0  pid=9  true\n  note: sandbox temp cleanup: replaced\n  note: second"; got != want {
		t.Errorf("renderJobLine = %q, want %q", got, want)
	}
	st.Notes = nil
	if got, want := renderJobLine(st), "bg-3  exited exit=0  pid=9  true"; got != want {
		t.Errorf("renderJobLine without notes = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		st   tools.JobStatus
		want string
	}{
		{tools.JobStatus{Handle: "bg-4", State: "killed", ExitCode: -1, ExitKnown: true, Notes: notes},
			"stopped bg-4 (killed)\n  note: sandbox temp cleanup: replaced\n  note: second\n"},
		{tools.JobStatus{Handle: "bg-5", State: "exited", ExitCode: 5, ExitKnown: true, Notes: notes},
			"already finished: bg-5 (exit 5)\n  note: sandbox temp cleanup: replaced\n  note: second\n"},
		{tools.JobStatus{Handle: "bg-6", State: "exited", ExitCode: 5, ExitKnown: true},
			"already finished: bg-6 (exit 5)\n"},
	} {
		var out strings.Builder
		renderJobStopResult(&out, tc.st.Handle, tc.st, nil)
		if got := out.String(); got != tc.want {
			t.Errorf("renderJobStopResult(%s) = %q, want %q", tc.st.Handle, got, tc.want)
		}
	}
}

func TestRenderJobMultiLineNotesAndEscaping(t *testing.T) {
	secret := secretTestValue()
	multi := []string{
		"held back new git metadata: a/.git → a/.git.golem-held-11111111\n" +
			"held back new git metadata: b/.git → b/.git.golem-held-11111111\n" +
			"ctrl\t\r\x1b[31m\u202e\n" +
			"leaked " + secret + "\n" +
			tools.SeatbeltLoadBlockedNote,
	}
	wantSuffix := "\n  note: held back new git metadata: a/.git → a/.git.golem-held-11111111" +
		"\n  note: held back new git metadata: b/.git → b/.git.golem-held-11111111" +
		"\n  note: " + `ctrl\t\r\x1b[31m\u202e` +
		"\n  note: leaked [REDACTED_SECRET]" +
		"\n  " + sandboxNoticeLine(tools.SeatbeltLoadBlockedNote)

	st := tools.JobStatus{
		Handle: "bg-7", State: "exited", PID: 12, ExitCode: 0, ExitKnown: true,
		Argv: []string{"sh", "-c", "true"}, Notes: multi,
	}
	gotLine := renderJobLine(st)
	wantLine := "bg-7  exited exit=0  pid=12  sh -c true" + wantSuffix
	if gotLine != wantLine {
		t.Fatalf("renderJobLine =\n%q\nwant:\n%q", gotLine, wantLine)
	}
	if strings.Contains(gotLine, secret) || strings.Contains(gotLine, "\x1b") || strings.Contains(gotLine, "\u202e") {
		t.Fatalf("renderJobLine leaked secret or raw control:\n%q", gotLine)
	}

	var stopOut strings.Builder
	renderJobStopResult(&stopOut, st.Handle, tools.JobStatus{
		Handle: "bg-7", State: "killed", ExitCode: -1, ExitKnown: true, Notes: multi,
	}, nil)
	wantStop := "stopped bg-7 (killed)" + wantSuffix + "\n"
	if stopOut.String() != wantStop {
		t.Fatalf("renderJobStopResult =\n%q\nwant:\n%q", stopOut.String(), wantStop)
	}
}

func TestRenderJobArgvTruncatesRuneSafely(t *testing.T) {
	// Multibyte runes at the cut boundary must never be split.
	for _, r := range []string{"界", "\U0001F680"} { // CJK, emoji
		long := strings.Repeat(r, jobArgvDisplayCap+10)
		got := renderJobArgv([]string{long})
		if !utf8.ValidString(got) {
			t.Fatalf("truncation split a rune: %q", got)
		}
		if !strings.HasSuffix(got, "...") {
			t.Fatalf("truncated argv must end in ellipsis: %q", got)
		}
		body := strings.TrimSuffix(got, "...")
		if n := utf8.RuneCountInString(body); n != jobArgvDisplayCap {
			t.Fatalf("truncated to %d runes, want %d: %q", n, jobArgvDisplayCap, got)
		}
		if body != strings.Repeat(r, jobArgvDisplayCap) {
			t.Fatalf("truncation altered content: %q", got)
		}
	}
	// Short argv passes through whole.
	if got := renderJobArgv([]string{"sleep", "30"}); got != "sleep 30" {
		t.Fatalf("short argv = %q, want %q", got, "sleep 30")
	}
}

// TestCapabilityHintsFollowProfile pins the "capability not mounted" hints per
// profile with literal expectations (#387). Only Trusted can mount the
// capability in-session; /allow-write and /allow-exec refuse in every other
// profile, so those hints must name a restart, not the refusing command. The
// zero profile is Inspect, and Preview (unconstructible, but a fail-closed
// value) must restart as well.
func TestCapabilityHintsFollowProfile(t *testing.T) {
	const (
		trustedWrite = "writes disabled; run /allow-write or start with -allow-write"
		trustedExec  = "exec disabled; run /allow-exec or start with -allow-exec"
	)
	commands := []struct {
		name string
		line string
		kind string // "write" or "exec"
	}{
		{"undo", "/undo", "write"},
		{"checkpoints", "/checkpoints", "write"},
		{"auto-edits", "/auto-edits on", "write"},
		{"jobs", "/jobs", "exec"},
	}
	profiles := []struct {
		name        string
		profile     golemruntime.Profile
		write, exec string
	}{
		{"trusted", golemruntime.ProfileTrusted, trustedWrite, trustedExec},
		{"inspect", golemruntime.ProfileInspect,
			"writes disabled in profile inspect: restart with -runtime-profile trusted -allow-write",
			"exec disabled in profile inspect: restart with -runtime-profile trusted -allow-exec"},
		{"preview", golemruntime.ProfilePreview,
			"writes disabled in profile preview: restart with -runtime-profile trusted -allow-write",
			"exec disabled in profile preview: restart with -runtime-profile trusted -allow-exec"},
	}
	for _, p := range profiles {
		for _, c := range commands {
			t.Run(p.name+"/"+c.name, func(t *testing.T) {
				sess := &replSession{profile: p.profile, grants: newApprovalGrants()}
				want := p.write
				if c.kind == "exec" {
					want = p.exec
				}
				var out strings.Builder
				_, _ = dispatchSlash(context.Background(), &out, sess, c.line)
				if got := strings.TrimSpace(out.String()); got != want {
					t.Fatalf("%s under %s printed %q, want %q", c.line, p.name, got, want)
				}
			})
		}
	}
	t.Run("zero-value session is Inspect", func(t *testing.T) {
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, &replSession{}, "/undo")
		want := "writes disabled in profile inspect: restart with -runtime-profile trusted -allow-write"
		if got := strings.TrimSpace(out.String()); got != want {
			t.Fatalf("/undo on a zero-value session printed %q, want %q", got, want)
		}
	})
}

// TestHelpMarksAllowCommandsTrustedOnly pins that /help does not offer the
// in-session mounts unconditionally: they refuse outside Trusted (#387).
func TestHelpMarksAllowCommandsTrustedOnly(t *testing.T) {
	for _, line := range []string{
		"/allow-write   enable the approval-gated write_file/edit_file tools for the rest of this session (Trusted profile only)",
		"/allow-exec    enable the approval-gated command tools for the rest of this session (Trusted profile only)",
	} {
		if !strings.Contains(golemHelp, line) {
			t.Errorf("help must carry %q", line)
		}
	}
}

func TestHelpListsJobs(t *testing.T) {
	if !strings.Contains(golemHelp, "/jobs [stop <handle>]") {
		t.Fatalf("help must document /jobs:\n%s", golemHelp)
	}
}

func TestDispatchUndoAndCheckpoints(t *testing.T) {
	t.Run("nil journal capability messages", func(t *testing.T) {
		// The in-session /allow-write hint is the Trusted text (#387); the
		// Inspect and Preview variants are pinned in TestCapabilityHintsFollowProfile.
		sess := &replSession{profile: golemruntime.ProfileTrusted}
		for _, line := range []string{"/undo", "/undo 3", "/checkpoints", "/checkpoints list"} {
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, line)
			if !strings.Contains(out.String(), "writes disabled; run /allow-write or start with -allow-write") {
				t.Errorf("%s -> %q, want capability message", line, out.String())
			}
		}
	})

	j, tools, root := newJournalFixture(t)
	sess := &replSession{journal: j}

	t.Run("undo argument validation", func(t *testing.T) {
		for _, line := range []string{"/undo x", "/undo 0", "/undo -1", "/undo 1 2"} {
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, line)
			if !strings.Contains(out.String(), "usage: /undo [n]") {
				t.Errorf("%s -> %q, want usage", line, out.String())
			}
		}
	})

	t.Run("checkpoints argument validation", func(t *testing.T) {
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints prune")
		if !strings.Contains(out.String(), "usage: /checkpoints [list]") {
			t.Errorf("output = %q", out.String())
		}
	})

	t.Run("empty store", func(t *testing.T) {
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
		if !strings.Contains(out.String(), "no checkpoints") {
			t.Errorf("output = %q", out.String())
		}
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/undo")
		if !strings.Contains(out.String(), "nothing to undo") {
			t.Errorf("output = %q", out.String())
		}
	})

	t.Run("list and undo a real turn", func(t *testing.T) {
		_, _ = beginTestTurn(t, j, "hostile\ngoal\x1b[31m")
		applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"})
		mustSealTurn(t, j)

		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints list")
		listing := out.String()
		if lines := strings.Count(strings.TrimRight(listing, "\n"), "\n") + 1; lines != 1 {
			t.Errorf("listing = %q, want exactly one row (hostile goal must not forge rows)", listing)
		}
		if !strings.Contains(listing, "1 file") || !strings.Contains(listing, "hostile goal[31m") {
			t.Errorf("listing = %q", listing)
		}
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/undo 1")
		if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
			t.Errorf("a.txt survives /undo 1: %v; output %q", err, out.String())
		}
	})
}

// errAfterCaller forwards to a scripted caller until failAt calls have been
// made, then returns err from every later call.
type errAfterCaller struct {
	inner  *scriptCaller
	failAt int
	calls  int
	err    error
}

func (c *errAfterCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls++
	if c.calls > c.failAt {
		return agent.ModelResult{}, c.err
	}
	return c.inner.Chat(ctx, req, onToken)
}

// newCheckpointWriteSession builds a write-enabled session whose journal is
// returned for direct assertions, with the write-class grant pre-granted so
// scripted writes auto-approve.
func newCheckpointWriteSession(t *testing.T, caller agent.ModelCaller, root string) (*replSession, *checkpointJournal) {
	t.Helper()
	store := openTestStore(t, root)
	writeTools, journal, err := buildWriteTools(root, store, testStoreGetenv(store), nil)
	if err != nil {
		t.Fatalf("buildWriteTools: %v", err)
	}
	system := buildSystemPrompt(true, false)
	orch := agent.New(caller, agent.ContextManager{})
	grants := newApprovalGrants()
	grants.grant(grantScopeFiles, tools.WriteClassApprovalKey)
	return &replSession{
		orch:       orch,
		runtime:    newTestRuntime(t, root, system, orch, writeTools),
		tools:      writeTools,
		baseSystem: system,
		maxSteps:   16,
		clock:      func() time.Time { return time.Unix(0, 0) },
		journal:    journal,
		allowWrite: true,
		grants:     grants,
	}, journal
}

func writeToolCallResponse(id, path, content string) agent.ModelResult {
	args, _ := json.Marshal(map[string]string{"path": path, "content": content})
	return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
		ID: id, Type: "function",
		Function: provider.ToolCallFunction{Name: "write_file", Arguments: json.RawMessage(args)},
	}}}}
}

func TestCheckpointRunOnceSealsEveryReturnPath(t *testing.T) {
	cases := []struct {
		name   string
		caller func() agent.ModelCaller
	}{
		{"success", func() agent.ModelCaller {
			return &scriptCaller{responses: []agent.ModelResult{
				writeToolCallResponse("w1", "w.txt", "W\n"),
				{Response: provider.ChatResponse{Content: "done"}},
			}}
		}},
		{"provider error", func() agent.ModelCaller {
			return &errAfterCaller{
				inner:  &scriptCaller{responses: []agent.ModelResult{writeToolCallResponse("w1", "w.txt", "W\n")}},
				failAt: 1, err: errors.New("provider exploded"),
			}
		}},
		{"canceled", func() agent.ModelCaller {
			return &errAfterCaller{
				inner:  &scriptCaller{responses: []agent.ModelResult{writeToolCallResponse("w1", "w.txt", "W\n")}},
				failAt: 1, err: context.Canceled,
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			sess, j := newCheckpointWriteSession(t, c.caller(), root)
			var out strings.Builder
			src := &stubAnswerSource{line: "y", ok: true}
			_, _ = runOnce(context.Background(), &out, nil, sess, "write w", src)

			if got, err := os.ReadFile(filepath.Join(root, "w.txt")); err != nil || string(got) != "W\n" {
				t.Fatalf("w.txt = %q,%v — the scripted write must land first", got, err)
			}
			infos, err := j.store.list(context.Background())
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if len(infos) != 1 || infos[0].state != checkpointCompleted || infos[0].files != 1 {
				t.Fatalf("infos = %+v — runOnce must seal on the %s path", infos, c.name)
			}
		})
	}
}

func TestCheckpointInterruptedUndoBlocksRunOnce(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{
		writeToolCallResponse("w1", "w.txt", "W\n"),
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	sess, j := newCheckpointWriteSession(t, caller, root)
	src := &stubAnswerSource{line: "y", ok: true}

	// Stage an interrupted undo.
	var out strings.Builder
	_, _ = runOnce(context.Background(), &out, nil, sess, "write w", src)
	groups, err := j.store.newestCompleted(context.Background(), 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v", err)
	}
	if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}

	callsBefore := caller.i
	out.Reset()
	_, rerr := runOnce(context.Background(), &out, nil, sess, "another goal", src)
	if !errors.Is(rerr, errInterruptedUndoPending) {
		t.Fatalf("runOnce = %v, want errInterruptedUndoPending", rerr)
	}
	if caller.i != callsBefore {
		t.Fatal("the model was called despite the interrupted-undo gate")
	}
	if !strings.Contains(out.String(), "interrupted undo") {
		t.Errorf("output = %q, want the gate explained", out.String())
	}

	// Resume, then a new model goal is allowed again.
	out.Reset()
	j.undo(context.Background(), &out, 1)
	if !strings.Contains(out.String(), "resumed interrupted undo") {
		t.Fatalf("resume output = %q", out.String())
	}
	out.Reset()
	if _, err := runOnce(context.Background(), &out, nil, sess, "write w again", src); err != nil {
		t.Fatalf("runOnce after resume: %v", err)
	}
}

func TestCheckpointCommandEvidenceLabels(t *testing.T) {
	for _, fault := range []string{"verified", "live-drift", "prior-blob", "unsigned", "unconfirmed", "invalid-path", "invalid-mode", "dangling", "empty-reference", "uncertain-inverse", "completed-retry", "invalid-inverse", "mixed-unsigned", "mixed-invalid", "open", "undoing", "restored-without-inverse"} {
		t.Run(fault, func(t *testing.T) {
			j, mutators, root := newJournalFixture(t)
			beginTestTurn(t, j, "hostile\ngoal\x1b[31m")
			for _, path := range []string{"a.txt", "b.txt"} {
				applyTool(t, mutators, "write_file", map[string]any{"path": path, "content": "x"})
			}
			mustSealTurn(t, j)
			groups, _ := j.store.newestCompleted(context.Background(), 1)
			f := groups[0].files[0]
			older := groups[0].files[1]
			want := "[receipts verified]"
			marker := ""
			switch fault {
			case "live-drift":
				if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("user"), 0600); err != nil {
					t.Fatal(err)
				}
			case "prior-blob":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET prior_content=? WHERE id=?`, []byte("not read by listing"), f.id)
			case "unsigned":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id=NULL WHERE id=?`, f.id)
				want = "[unsigned]"
			case "unconfirmed":
				checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET applied_json=NULL WHERE mutation_id=?`, f.forwardMutationID.String)
				want = "[unconfirmed]"
			case "invalid-path":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET path='forged.txt' WHERE id=?`, f.id)
				want = "[invalid receipts]"
			case "invalid-mode":
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET after_mode=4294967296 WHERE id=?`, f.id)
				want = "[invalid receipts]"
			case "dangling", "empty-reference":
				id := "missing"
				if fault == "empty-reference" {
					id = ""
				}
				checkpointSQL(t, j.store.db, `PRAGMA foreign_keys=OFF`)
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id=? WHERE id=?`, id, f.id)
				want = "[invalid receipts]"
			case "mixed-unsigned", "mixed-invalid":
				checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET applied_json=NULL WHERE mutation_id=?`, f.forwardMutationID.String)
				checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET forward_mutation_id=NULL WHERE id=?`, older.id)
				want = "[unsigned]"
				if fault == "mixed-invalid" {
					checkpointSQL(t, j.store.db, `UPDATE checkpoint_files SET path='forged.txt' WHERE id=?`, f.id)
					want = "[invalid receipts]"
				}
			case "uncertain-inverse", "completed-retry", "invalid-inverse":
				if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
					t.Fatal(err)
				}
				entry, _ := j.store.loadReceipt(context.Background(), f.forwardMutationID.String)
				body := storeInverse(mustDecodeCrashReceipt(t, entry.intentJSON).Body, strings.Repeat("U", 26))
				if err := j.store.prepareInverseIntent(context.Background(), f.id, storeReceiptJSON(t, body)); err != nil {
					t.Fatal(err)
				}
				if fault == "completed-retry" {
					if err := j.store.testCommitInverse(context.Background(), f.id); err != nil {
						t.Fatal(err)
					}
				}
				want = "[unconfirmed]"
				marker = "[interrupted undo]"
				if fault == "invalid-inverse" {
					body.Path = "forged.txt"
					checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET intent_json=? WHERE mutation_id=?`, string(storeReceiptJSON(t, body)), body.MutationID)
					want = "[invalid receipts]"
				}
			case "open":
				checkpointSQL(t, j.store.db, `UPDATE checkpoints SET state='open'`)
				marker = "[in progress]"
			case "undoing":
				if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
					t.Fatal(err)
				}
				marker = "[interrupted undo]"
			case "restored-without-inverse":
				if err := j.store.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(root, f.path)); err != nil {
					t.Fatal(err)
				}
				if err := j.store.recoverRestored(context.Background(), f.id); err != nil {
					t.Fatal(err)
				}
				marker = "[interrupted undo]"
				want = "[unconfirmed]"
			}
			before, err := j.store.scanReceipts(context.Background(), 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			j.signer = journalTestSigner{Signer: j.signer, sign: func(context.Context, tools.MutationReceiptBody) error { t.Fatal("listing signed"); return nil }}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, &replSession{journal: j}, "/checkpoints")
			text := out.String()
			if !strings.Contains(text, want) || !strings.Contains(text, marker) || !strings.HasPrefix(text, "  1  ") || !strings.Contains(text, "hostile goal[31m") || strings.Count(text, "\n") != 1 {
				t.Fatalf("listing = %q; want %s %s", text, marker, want)
			}
			after, err := j.store.scanReceipts(context.Background(), 0, 100)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("listing rewrote evidence")
			}
			if fault == "live-drift" {
				out := runUndo(t, j, 1)
				if !strings.Contains(out, "cannot undo") {
					t.Fatalf("verified receipts bypassed live drift: %s", out)
				}
			}
		})
	}
}

func TestCheckpointCommandUnverifiableHistory(t *testing.T) {
	for _, outside := range []bool{false, true} {
		t.Run(fmt.Sprint(outside), func(t *testing.T) {
			j, mutators, _ := newJournalFixture(t)
			beginTestTurn(t, j, "hidden on failure")
			applyTool(t, mutators, "write_file", map[string]any{"path": "a.txt", "content": "x"})
			mustSealTurn(t, j)
			entries, _ := j.store.scanReceipts(context.Background(), 0, 10)
			receipt := mustDecodeCrashReceipt(t, entries[0].intentJSON)
			if outside {
				addUnreferencedReceiptPage(t, j, receipt.Body)
				receipt.Body.MutationID = strings.Repeat("H", 26)
			}
			receipt.Signature.Bytes[0] ^= 1
			raw, err := signing.MarshalCanonical(receipt)
			if err != nil {
				t.Fatal(err)
			}
			if outside {
				checkpointSQL(t, j.store.db, `INSERT INTO mutation_receipts(mutation_id,intent_json)VALUES(?,?)`, receipt.Body.MutationID, string(raw))
			} else {
				checkpointSQL(t, j.store.db, `UPDATE mutation_receipts SET intent_json=?,applied_json=NULL`, string(raw))
			}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, &replSession{journal: j}, "/checkpoints")
			if out.String() != "receipt history unverifiable; evidence labels unavailable\n" {
				t.Fatalf("unverifiable history labeled: %q", out.String())
			}
		})
	}
}

func TestCheckpointHelpEvidenceLegend(t *testing.T) {
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, &replSession{}, "/help")
	for _, want := range []string{"list turn checkpoints", "receipts verified: authentic receipts, not live files", "unconfirmed: missing applied evidence", "unsigned: undo unavailable", "invalid receipts: invalid evidence or metadata"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help missing %q", want)
		}
	}
	if strings.Contains(out.String(), "list undoable turn checkpoints") {
		t.Fatal("help calls unsigned history undoable")
	}
}

// newConflictTestSession pairs a persisted session with a runtime store that
// refuses every save. The one-shot cases below pin runOneShot's contract for a
// sessioned run; -p implies -no-session today, so the CLI never builds this
// configuration itself.
func newConflictTestSession(t *testing.T) *replSession {
	t.Helper()
	root := t.TempDir()
	sess := newSessionedTestSession(t, &captureCaller{answer: "completed answer"}, root, "user:conflict")
	sess.root = root
	store := &compactTestStore{Store: sess.session.store, save: func(_ context.Context, c conversation.Conversation) (int64, error) {
		return 0, &conversation.ConflictError{ID: c.ID, ExpectedRevision: c.Revision}
	}}
	installCompactRuntime(t, sess, golemruntime.Options{SessionStore: store})
	return sess
}

func TestRunOnceSessionConflictIsError(t *testing.T) {
	sess := newConflictTestSession(t)
	var out strings.Builder
	result, err := runOnce(context.Background(), &out, nil, sess, "question", nil)
	var conflict *conversation.ConflictError
	if result.Answer != "completed answer" || !errors.Is(err, conversation.ErrConflict) || !errors.Is(err, golemruntime.ErrSessionPersistence) || !errors.As(err, &conflict) {
		t.Fatalf("runOnce = %+v, %v; want completed answer and typed persistence conflict", result, err)
	}
	if got := out.String(); !strings.Contains(got, "\nerror: the session could not be saved\n") || strings.Contains(got, "warning: the session could not be saved") || strings.Contains(got, "done ·") {
		t.Fatalf("conflict output = %q; want error notice", got)
	}
	if len(sess.session.msgs) != 0 {
		t.Fatalf("conflict updated cache: %+v", sess.session.msgs)
	}
}

func TestREPLSessionConflictContinuesPrompt(t *testing.T) {
	sess := newConflictTestSession(t)
	var out strings.Builder
	if err := runREPL(context.Background(), newScannerSource(strings.NewReader("question\n/help\n"), &out), &out, nil, sess); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "\nerror: the session could not be saved\n") || !strings.Contains(got, "The next turn uses the latest saved history, without this unsaved turn. Use /new for a separate session.") || !strings.Contains(got, golemHelp) {
		t.Fatalf("interactive conflict = %q; want notice then help at next prompt", got)
	}
}

func TestOneShotTextSessionConflictIsError(t *testing.T) {
	sess := newConflictTestSession(t)
	var stdout, stderr strings.Builder
	if err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "question"); !errors.Is(err, errOneShotFailed) {
		t.Fatalf("one shot = %v; want failure", err)
	}
	if got := stdout.String() + stderr.String(); !strings.Contains(got, "\nerror: the session could not be saved\n") || strings.Contains(got, "done ·") {
		t.Fatalf("one shot output = %q; want conflict notice", got)
	}
}

// newBusyTestSession returns a session whose runtime store times out on the
// write lock the returned transaction holds until it is rolled back, plus the
// snapshot persisted before the lock was taken.
func newBusyTestSession(t *testing.T) (*replSession, *sql.Tx, *conversation.Conversation) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	sess := newSessionedTestSession(t, &captureCaller{answer: "completed answer"}, root, "user:busy")
	sess.root = root
	if err := sess.session.record(ctx, "saved question", "saved answer"); err != nil {
		t.Fatal(err)
	}
	before, err := sess.session.store.Load(ctx, sess.session.id)
	if err != nil {
		t.Fatal(err)
	}
	writer, _, err := openSession(ctx, sess.session.dbPath, sess.session.id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if _, err := writer.db.ExecContext(ctx, "PRAGMA busy_timeout=1"); err != nil {
		t.Fatal(err)
	}
	installCompactRuntime(t, sess, golemruntime.Options{SessionStore: writer.store})
	tx, err := sess.session.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	if _, err := tx.ExecContext(ctx, "UPDATE conversations SET title = 'held lock' WHERE id = ?", sess.session.id); err != nil {
		t.Fatal(err)
	}
	return sess, tx, before
}

func TestSessionBusyRemainsAnError(t *testing.T) {
	const notice = "The next turn uses the latest saved history, without this unsaved turn. Use /new for a separate session."
	for _, mode := range []string{"run", "one-shot", "repl"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			sess, tx, before := newBusyTestSession(t)
			var stdout, stderr strings.Builder
			switch mode {
			case "run":
				result, err := runOnce(ctx, &stderr, nil, sess, "new question", nil)
				var busy *sqlite.Error
				if result.Answer != "completed answer" || !errors.Is(err, golemruntime.ErrSessionPersistence) || !errors.As(err, &busy) || busy.Code()&0xff != sqlite3.SQLITE_BUSY || errors.Is(err, conversation.ErrConflict) {
					t.Fatalf("runOnce = %+v, %v; want answer and original SQLITE_BUSY persistence error", result, err)
				}
			case "one-shot":
				if err := runOneShot(ctx, &stdout, &stderr, nil, sess, "new question"); !errors.Is(err, errOneShotFailed) || stdout.Len() != 0 {
					t.Fatalf("one-shot = %v, stdout %q; want error and no success answer", err, stdout.String())
				}
			case "repl":
				// A lock timeout is a refused write like a lost CAS: the REPL explains
				// the unsaved turn the same way and keeps prompting.
				if err := runREPL(ctx, newScannerSource(strings.NewReader("new question\n/help\n"), &stderr), &stderr, nil, sess); err != nil {
					t.Fatal(err)
				}
				if got := stderr.String(); !strings.Contains(got, notice) || !strings.Contains(got, golemHelp) {
					t.Fatalf("interactive busy = %q; want notice then help at next prompt", got)
				}
			}
			if got := stderr.String(); !strings.Contains(got, "error:") || strings.Contains(got, "warning: the session could not be saved") || (mode != "repl" && strings.Contains(got, notice)) {
				t.Fatalf("busy output = %q; want error notice", got)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			after, err := sess.session.store.Load(ctx, sess.session.id)
			if err != nil || !reflect.DeepEqual(after, before) || sess.session.revision != before.Revision || !reflect.DeepEqual(sess.session.msgs, before.Messages) {
				t.Fatalf("failed busy save changed storage/cache: after=%+v, err=%v, cache=%+v", after, err, sess.session)
			}
		})
	}
}

// outcomeLines are out's lines that report a turn's failure or warning, in
// order: the lines #917 rewords, without the turn's progress around them.
func outcomeLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		for _, lead := range []string{"checkpoint: ", "error: ", "warning: ", "canceled"} {
			if strings.HasPrefix(l, lead) {
				lines = append(lines, l)
				break
			}
		}
	}
	return lines
}

// TestSealLinesKeepStructure: a turn whose checkpoint fails to seal prints
// today's lines, in today's order, each in golem's words: checkpoint: names
// the seal's failure, then error: (or canceled) the joined one. The returned
// error keeps every cause.
func TestSealLinesKeepStructure(t *testing.T) {
	hostileSeal := errors.New(hostileText)
	latchSeal := func(j **checkpointJournal) func() {
		return func() { (*j).mu.Lock(); (*j).fatal = hostileSeal; (*j).mu.Unlock() }
	}
	t.Run("ordinary seal failure", func(t *testing.T) {
		var journal *checkpointJournal
		sess, j := newCheckpointWriteSession(t, secretPartialCaller{content: "ok", before: latchSeal(&journal)}, t.TempDir())
		journal = j
		var out strings.Builder
		_, err := runOnce(t.Context(), &out, nil, sess, "goal", nil)
		assertNoHostile(t, out.String())
		if got, want := outcomeLines(out.String()), []string{
			"checkpoint: this turn's checkpoint could not be sealed",
			"error: the run failed",
		}; !slices.Equal(got, want) {
			t.Errorf("lines = %q, want %q\nout:\n%s", got, want, out.String())
		}
		if !errors.Is(err, hostileSeal) {
			t.Errorf("err = %v, want the seal failure", err)
		}
	})
	t.Run("quota cancellation", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(strings.Repeat("x", 200)), 0o600); err != nil {
			t.Fatal(err)
		}
		sess, j := newCheckpointWriteSession(t, &scriptCaller{responses: []agent.ModelResult{
			writeToolCallResponse("w1", "big.txt", "new\n"),
			{Response: provider.ChatResponse{Content: "done"}},
		}}, root)
		j.store.maxPriorBytes = 100
		var out strings.Builder
		_, err := runOnce(t.Context(), &out, nil, sess, "write big", &stubAnswerSource{line: "y", ok: true})
		assertNoHostile(t, out.String())
		if got, want := outcomeLines(out.String()), []string{
			"checkpoint: the write's 200 bytes of prior content do not fit the checkpoint prior-content quota (100 bytes, 0 held by unfinished checkpoints), so it was refused",
			"canceled",
		}; !slices.Equal(got, want) {
			t.Errorf("lines = %q, want %q\nout:\n%s", got, want, out.String())
		}
		if !errors.Is(err, errCheckpointQuota) || !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want the quota refusal and the cancellation", err)
		}
	})
	t.Run("seal and session save failure", func(t *testing.T) {
		root := t.TempDir()
		var journal *checkpointJournal
		sess := newSessionedTestSession(t, secretPartialCaller{content: "completed answer", before: latchSeal(&journal)}, root, "user:seal-conflict")
		sess.root = root
		store := &compactTestStore{Store: sess.session.store, save: func(_ context.Context, c conversation.Conversation) (int64, error) {
			return 0, &conversation.ConflictError{ID: c.ID, ExpectedRevision: c.Revision}
		}}
		installCompactRuntime(t, sess, golemruntime.Options{SessionStore: store})
		journal, _, _ = newJournalFixture(t)
		sess.journal = journal
		var out strings.Builder
		_, err := runOnce(t.Context(), &out, nil, sess, "question", nil)
		assertNoHostile(t, out.String())
		if got, want := outcomeLines(out.String()), []string{
			"checkpoint: this turn's checkpoint could not be sealed",
			"error: the session could not be saved",
		}; !slices.Equal(got, want) {
			t.Errorf("lines = %q, want %q\nout:\n%s", got, want, out.String())
		}
		if !errors.Is(err, hostileSeal) || !errors.Is(err, conversation.ErrConflict) {
			t.Errorf("err = %v, want the seal failure and the session conflict", err)
		}
	})
}

// TestTurnLinesCorpus: every failure line a turn prints, through its builder,
// is golem's lead and the failure view, or the line's fallback when golem
// can name nothing; never the hostile text beside it.
func TestTurnLinesCorpus(t *testing.T) {
	// Each line's lead and fallback are written out here, not read from the
	// turnLine under test, so a changed sentence fails (#917).
	for _, tc := range []struct {
		line           turnLine
		lead, fallback string
	}{
		{turnAdmissionLine, "destination admission: ", "the model server destinations could not be checked"},
		{turnMachineOutputLine, "golem: machine output incomplete: ", "the result record could not be written"},
		{turnCheckpointBeginLine, "checkpoint: ", "the checkpoint journal stopped after a failure, so the goal did not run"},
		{turnCheckpointSealLine, "checkpoint: ", "this turn's checkpoint could not be sealed"},
		{turnRenderFlushLine, "warning: render flush incomplete: ", "the last output could not be written"},
		{turnTelemetryOffLine, "warning: telemetry disabled: ", "the telemetry file could not be opened"},
		{turnSnapshotKeyLine, "warning: snapshot key not carried forward: ", "the runtime could not take the new key"},
		{turnTelemetryWriteLine, "warning: telemetry write incomplete: ", "the telemetry file could not be written"},
		{turnTraceLine, "warning: trace not written: ", "the trace file could not be written"},
		{turnErrorLine, "error: ", "the run failed"},
		{turnSessionNotSavedLine, "warning: ", "the session could not be saved"},
		{turnAuthorSaveLine, "warning: ", "session authors could not be saved"},
		{turnSessionRefreshLine, "warning: session state not refreshed: ", "the saved session could not be reloaded"},
	} {
		for _, c := range hostileCorpus() {
			t.Run(tc.lead+c.name, func(t *testing.T) {
				got := tc.line.failureText(c.err)
				assertNoHostile(t, got)
				want := c.want
				if want == "x" || strings.HasPrefix(want, "x; ") {
					want = tc.fallback + strings.TrimPrefix(want, "x")
				}
				if got != tc.lead+want {
					t.Errorf("line = %q, want %q", got, tc.lead+want)
				}
			})
		}
	}
	if got := turnErrorLine.failureText(errors.New(hostileText)); got != "error: "+runFailureText(errors.New(hostileText)) {
		t.Errorf("error line = %q, want runFailureText's words", got)
	}
}

// hostileConversationStore fails every read and the delete with text a
// database might choose (#917).
type hostileConversationStore struct{ conversation.Store }

func (hostileConversationStore) Load(context.Context, string) (*conversation.Conversation, error) {
	return nil, errors.New(hostileText)
}

func (hostileConversationStore) List(context.Context) ([]conversation.Summary, error) {
	return nil, errors.New(hostileText)
}

func (hostileConversationStore) Search(context.Context, string, conversation.SearchOptions) ([]conversation.SearchResult, error) {
	return nil, errors.New(hostileText)
}

func (hostileConversationStore) Delete(context.Context, string) error { return errors.New(hostileText) }

// hostileReader fails every read with hostile text.
type hostileReader struct{}

func (hostileReader) Read([]byte) (int, error) { return 0, errors.New(hostileText) }

// closedMemorySession is a REPL session whose memory and record stores sit
// on a database that is already closed, so every memory command fails with
// database/sql's own text.
func closedMemorySession(t *testing.T) *replSession {
	t.Helper()
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // an inherited limit is not under test
	ctx := context.Background()
	db, path, err := openMemoryDB(ctx, filepath.Join(t.TempDir(), "memories.db"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := memory.NewStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	records, err := memory.NewMemoryRecordStore(ctx, db, memory.RecordStoreConfig{KeyDir: path + ".keys", Writer: memory.WriterGolem})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return &replSession{memory: store, records: records, memoryDBPath: path, workspaceID: "workspace:aaa", session: &session{id: "workspace:aaa"}}
}

// closedJournalSession is a REPL session whose checkpoint store's database is
// already closed.
func closedJournalSession(t *testing.T) *replSession {
	t.Helper()
	j, _, _ := newJournalFixture(t)
	if err := j.store.db.Close(); err != nil {
		t.Fatal(err)
	}
	return &replSession{journal: j}
}

// TestSlashFailureLines: every slash command's failure prints the command's
// own sentence and the failure view, or the sentence's fallback, on one line
// of the REPL's stdout: never the text a server, database, subprocess or
// store chose (#917).
func TestSlashFailureLines(t *testing.T) {
	sessioned := func(t *testing.T) *replSession {
		sess := newSessionedTestSession(t, &captureCaller{answer: "ok"}, t.TempDir(), "user:slash")
		sess.session.store = hostileConversationStore{sess.session.store}
		return sess
	}
	okSummary := func(context.Context, string, []conversation.Message) (string, error) { return "SUM", nil }
	for _, tc := range []struct {
		name     string
		line     string
		canceled bool // run the command on a cancelled context
		sess     func(t *testing.T) *replSession
		want     string
	}{
		{"clear", "/clear", false, sessioned, "clear failed: the session could not be cleared"},
		{"new", "/new", false, func(t *testing.T) *replSession {
			sess := newCanarySession(t, &captureCaller{answer: "ok"})
			sess.canary.entropy = hostileReader{}
			return sess
		}, "new failed: a new session could not be started"},
		{"sessions", "/sessions", false, sessioned, "sessions failed: the saved sessions could not be listed"},
		{"search", "/search-sessions needle", false, sessioned, "session search failed: the saved sessions could not be searched"},
		{"resume load", "/resume user:other", false, sessioned, "resume failed: the session could not be loaded"},
		{"resume canary", "/resume user:other", false, func(t *testing.T) *replSession {
			sess := newCanarySession(t, &captureCaller{answer: "ok"})
			if _, err := sess.session.store.Save(t.Context(), conversation.Conversation{ID: "user:other"}); err != nil {
				t.Fatal(err)
			}
			sess.canary.entropy = hostileReader{}
			return sess
		}, "resume failed: the session could not be resumed"},
		// The session loads, then the canary's renewal meets a closed
		// runtime: the phase leads and the recognized cause follows it.
		{"resume on a closed runtime", "/resume user:other", false, func(t *testing.T) *replSession {
			sess := newCanarySession(t, &captureCaller{answer: "ok"})
			if _, err := sess.session.store.Save(t.Context(), conversation.Conversation{ID: "user:other"}); err != nil {
				t.Fatal(err)
			}
			if err := sess.runtime.Close(); err != nil {
				t.Fatal(err)
			}
			return sess
		}, "resume failed: the session could not be resumed: golem's runtime has already shut down"},
		{"resume id", "/resume bad!a\u0301\u0302\u0303\x1b[31m", false, sessioned,
			`resume failed: "bad!a` + "\u0301\u0302" + `\u0303\x1b[31m" is not a valid session id; use a printed golem:, workspace:, or user: id, or a bare name using A-Z a-z 0-9 . _ -`},
		{"resume id capped", "/resume " + strings.Repeat("a", 300) + "!", false, sessioned,
			`resume failed: "` + strings.Repeat("a", fieldCapRunes-1) + fieldEllipsis + `" is not a valid session id; use a printed golem:, workspace:, or user: id, or a bare name using A-Z a-z 0-9 . _ -`},
		{"edit", "/edit", false, func(t *testing.T) *replSession {
			return &replSession{goalEditor: &fakeGoalEditor{available: true, err: errors.New(hostileText)}}
		}, "edit failed: the goal could not be composed in the editor"},
		{"think", "/think high", true, func(t *testing.T) *replSession {
			sess, _ := newThinkSession(t, &captureCaller{answer: "ok"}, provider.ModelOptions{}, nil)
			return sess
		}, "think: interrupted"},
		{"remember", "/remember a note", false, closedMemorySession, "remember failed: the memory could not be saved"},
		{"forget", "/forget abc", false, closedMemorySession, "forget failed: the memory could not be forgotten"},
		{"memories", "/memories", false, closedMemorySession, "memories failed: the memories could not be listed"},
		{"memories promote", "/memories --promote abc", false, closedMemorySession, "failed: the memory's scope could not be changed"},
		{"records", "/records", false, closedMemorySession, "records failed: the records could not be listed"},
		{"records forget", "/records --forget abc", false, closedMemorySession, "forget failed: the record could not be forgotten"},
		{"records promote", "/records --promote abc semantic", false, closedMemorySession, "promote failed: the record could not be promoted"},
		{"records promote kind", "/records --promote abc bogus", false, closedMemorySession, "promote failed: the promotion target must be semantic or episodic"},
		{"undo", "/undo", false, closedJournalSession, "undo failed: the checkpoints could not be read"},
		{"checkpoints", "/checkpoints", false, closedJournalSession, "checkpoints failed: the checkpoints could not be listed"},
		{"compact", "/compact", false, func(t *testing.T) *replSession {
			sess, _ := newCompactSession(t, 5, func(context.Context, string, []conversation.Message) (string, error) {
				return "", errors.New(hostileText)
			})
			return sess
		}, "compact failed: the summary could not be written"},
		{"compact question", "/compact", false, func(t *testing.T) *replSession {
			sess, _ := newCompactSession(t, 5, okSummary)
			sess.destAdmission, _ = newTestAdmission(t, admEdges(t), nil, true, &fakePrompt{err: errors.New(hostileText)})
			return sess
		}, "compact failed: the model server destinations could not be checked"},
		{"compact refresh", "/compact", false, func(t *testing.T) *replSession {
			sess, _ := newCompactSession(t, 5, okSummary)
			sess.session.store = hostileConversationStore{sess.session.store}
			return sess
		}, "compact: history token estimate 100 -> 121 (changed)\nwarning: session state not refreshed: the saved session could not be reloaded"},
		{"model set", "/model set nope", false, func(t *testing.T) *replSession {
			sess := newTestSession(t, &captureCaller{answer: "ok"}, t.TempDir())
			eff, err := providerbootstrap.Materialize(&config.Config{Providers: map[string]config.ProviderConfig{
				"p": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"},
				"q": {BaseURL: "http://127.0.0.1:2", APIFormat: "openai-compat"},
			}}, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			sess.selection.effective = eff
			return sess
		}, `model unchanged: "nope" is ambiguous with 2 providers configured (p, q); use provider/model`},
		{"jobs stop", "/jobs stop bg-\x1b[31m", false, func(t *testing.T) *replSession {
			sess := &replSession{bgManager: tools.NewBackgroundManager()}
			t.Cleanup(sess.bgManager.Shutdown)
			return sess
		}, `stop failed: job "bg-\x1b[31m" could not be stopped; /jobs lists the handles`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := tc.sess(t)
			ctx := t.Context()
			if tc.canceled {
				c, cancel := context.WithCancel(ctx)
				cancel()
				ctx = c
			}
			var stdout strings.Builder
			if forced, exit := dispatchSlash(ctx, &stdout, sess, tc.line); forced != "" || exit {
				t.Fatalf("%q returned forced=%q exit=%v", tc.line, forced, exit)
			}
			assertNoHostile(t, stdout.String())
			if got, want := stdout.String(), tc.want+"\n"; got != want {
				t.Errorf("%s =\n%q\nwant\n%q", tc.line, got, want)
			}
		})
	}
}

// TestCheckpointQuotaKeepsCounts: a refused checkpoint admission names the
// write's prior-content bytes, the quota and what unfinished checkpoints
// hold, true whether or not anything is held (#917).
func TestCheckpointQuotaKeepsCounts(t *testing.T) {
	for _, tc := range []struct {
		name string
		max  int64
		held int // prior bytes an open checkpoint holds before the refused write
		want string
	}{
		{"nothing held", 50, 0,
			"the write's 100 bytes of prior content do not fit the checkpoint prior-content quota (50 bytes, 0 held by unfinished checkpoints), so it was refused"},
		{"held by an open checkpoint", 150, 100,
			"the write's 100 bytes of prior content do not fit the checkpoint prior-content quota (150 bytes, 100 held by unfinished checkpoints), so it was refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTestStore(t, t.TempDir())
			s.maxPriorBytes = tc.max
			if tc.held > 0 {
				mustPrepare(t, s, "live turn", testRec("live.txt", strings.Repeat("y", tc.held), true))
			}
			_, _, err := s.testPrepareIntent(t.Context(), "refused", testNow, testRec("big.txt", strings.Repeat("x", 100), true))
			var quota *checkpointQuotaError
			if !errors.As(err, &quota) || !checkpointQuotaOnly(err) {
				t.Fatalf("err = %v, want a quota refusal alone", err)
			}
			old := fmt.Errorf("%w: %d prior bytes held by active records, intent needs %d of %d", errCheckpointQuota, tc.held, 100, tc.max)
			if quota.Error() != old.Error() {
				t.Errorf("Error() = %q, want %q", quota.Error(), old.Error())
			}
			if got := describeFailure(err).line("x"); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
			if got := turnCheckpointSealLine.failureText(errors.Join(err, context.Canceled)); got != "checkpoint: "+tc.want {
				t.Errorf("seal line = %q, want the counts", got)
			}
		})
	}
}
