package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

// recordingScriptCaller records every wire request and pops scripted responses.
type recordingScriptCaller struct {
	responses []agent.ModelResult
	reqs      []provider.ChatRequest
}

func (c *recordingScriptCaller) Chat(_ context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	i := len(c.reqs)
	req.Messages = append([]provider.ChatMessage(nil), req.Messages...)
	req.Tools = append([]provider.Tool(nil), req.Tools...)
	c.reqs = append(c.reqs, req)
	if i >= len(c.responses) {
		return agent.ModelResult{}, errors.New("recordingScriptCaller: unscripted call")
	}
	mr := c.responses[i]
	if mr.Response.Content != "" {
		if err := onToken(provider.ChatResponse{Content: mr.Response.Content}); err != nil {
			return agent.ModelResult{}, err
		}
	}
	return mr, nil
}

func readFileStep(id, path string) agent.ModelResult {
	return agent.ModelResult{
		Response: provider.ChatResponse{
			ToolCalls: []provider.ToolCall{{
				ID:   id,
				Type: "function",
				Function: provider.ToolCallFunction{
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"` + path + `"}`),
				},
			}},
			Done: true,
		},
		RouteOutcome: &provider.RouteOutcome{
			ActualModel: provider.ModelKey{Provider: "local", Model: "agent-model"},
		},
	}
}

func textAnswerStep(content string) agent.ModelResult {
	return agent.ModelResult{
		Response: provider.ChatResponse{
			Content: content,
			Done:    true,
			Usage:   provider.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
		},
		RouteOutcome: &provider.RouteOutcome{
			ActualModel: provider.ModelKey{Provider: "local", Model: "agent-model"},
		},
	}
}

func newStepCapTestSession(t *testing.T, caller agent.ModelCaller, root string, maxSteps int) *replSession {
	t.Helper()
	orch := agent.New(caller, agent.ContextManager{})
	system := buildSystemPrompt(false, false)
	rt, err := golemruntime.New(context.Background(), golemruntime.Options{
		Root:           root,
		System:         system,
		Profile:        golemruntime.ProfileTrusted,
		MaxSteps:       maxSteps,
		Orchestrator:   orch,
		FailureMessage: runFailureMessage,
	})
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	return &replSession{
		orch:          orch,
		runtime:       rt,
		baseSystem:    system,
		maxSteps:      maxSteps,
		stdinTerminal: true,
		clock:         func() time.Time { return time.Unix(0, 0) },
		grants:        newApprovalGrants(),
	}
}

func TestOneShot_StepCapSoftLandTextAndMachine(t *testing.T) {
	const wrapUpText = "Completed reading hello.txt. Remaining: edit file."

	t.Run("text mode soft-lands with summary and stopped footer", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			readFileStep("c1", "hello.txt"),
			textAnswerStep(wrapUpText),
		}}
		sess := newStepCapTestSession(t, caller, root, 1)
		var stdout, stderr strings.Builder
		if err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "inspect hello.txt"); err != nil {
			t.Fatalf("runOneShot: %v\nstderr:\n%s", err, stderr.String())
		}
		if stdout.String() != wrapUpText+"\n" {
			t.Errorf("stdout = %q, want %q", stdout.String(), wrapUpText+"\n")
		}
		if len(caller.reqs) != 2 {
			t.Fatalf("model calls = %d, want 2", len(caller.reqs))
		}
		if len(caller.reqs[0].Tools) == 0 {
			t.Errorf("step 0 offered no tools")
		}
		if len(caller.reqs[1].Tools) != 0 {
			t.Errorf("wrap-up offered %d tools, want 0", len(caller.reqs[1].Tools))
		}
		if !strings.Contains(stderr.String(), "stopped: step_cap_reached") {
			t.Errorf("stderr missing stopped: step_cap_reached:\n%s", stderr.String())
		}
		if !strings.Contains(stderr.String(), "wrap-up") {
			t.Errorf("stderr missing wrap-up step label:\n%s", stderr.String())
		}
		if strings.Contains(stderr.String(), "Reached step limit") {
			t.Errorf("-p must never emit interactive continuation prompt:\n%s", stderr.String())
		}
	})

	for _, format := range []outputFormat{outputJSON, outputStreamJSON} {
		t.Run("machine "+string(format)+" preserves stopReason step_cap_reached with answer", func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello"), 0o644); err != nil {
				t.Fatal(err)
			}
			caller := &recordingScriptCaller{responses: []agent.ModelResult{
				readFileStep("c1", "hello.txt"),
				textAnswerStep(wrapUpText),
			}}
			sess := newStepCapTestSession(t, caller, root, 1)
			var stdout, stderr strings.Builder
			sess.machine = newMachineWriter(&stdout, format)
			if err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "inspect hello.txt"); err != nil {
				t.Fatalf("runOneShot: %v\nstderr:\n%s", err, stderr.String())
			}
			events, results := splitMachineLines(t, stdout.String())
			if len(results) != 1 {
				t.Fatalf("result records = %d, want 1", len(results))
			}
			rec := results[0]
			var status, answer, stop string
			_ = json.Unmarshal(rec["status"], &status)
			_ = json.Unmarshal(rec["answer"], &answer)
			_ = json.Unmarshal(rec["stopReason"], &stop)
			if status != "completed" || answer != wrapUpText || stop != "step_cap_reached" {
				t.Errorf("record status=%q answer=%q stopReason=%q, want completed / %q / step_cap_reached", status, answer, stop, wrapUpText)
			}
			if format == outputStreamJSON {
				if len(events) == 0 || events[len(events)-1].Type != "run.finished" {
					t.Fatalf("events = %+v, want terminal run.finished", events)
				}
				var fin struct {
					StopReason string `json:"stopReason"`
				}
				if err := json.Unmarshal(events[len(events)-1].Payload, &fin); err != nil {
					t.Fatal(err)
				}
				if fin.StopReason != "step_cap_reached" {
					t.Errorf("run.finished stopReason = %q, want step_cap_reached", fin.StopReason)
				}
			}
		})
	}

	t.Run("blank wrap-up in -p stays empty-answer error", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			readFileStep("c1", "hello.txt"),
			textAnswerStep("   \n"),
		}}
		sess := newStepCapTestSession(t, caller, root, 1)
		var stdout, stderr strings.Builder
		err := runOneShot(context.Background(), &stdout, &stderr, nil, sess, "inspect hello.txt")
		if err == nil || !strings.Contains(err.Error(), "no final answer") {
			t.Fatalf("err = %v, want no final answer", err)
		}
		if stdout.String() != "" {
			t.Errorf("stdout = %q, want empty", stdout.String())
		}
		if !strings.Contains(stderr.String(), "no answer ·") || !strings.Contains(stderr.String(), "stopped: step_cap_reached") {
			t.Errorf("stderr = %q, want no answer + stopped: step_cap_reached", stderr.String())
		}
	})
}

func TestREPL_StepCapInteractiveContinuation(t *testing.T) {
	t.Run("continue on c, C, and empty Enter extends +10 steps without losing tool history", func(t *testing.T) {
		for _, reply := range []string{"c\n", "C\n", "\n"} {
			t.Run("reply="+strings.TrimSpace(reply), func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
					t.Fatal(err)
				}
				caller := &recordingScriptCaller{responses: []agent.ModelResult{
					readFileStep("c1", "a.txt"),
					readFileStep("c2", "a.txt"),
					textAnswerStep("All done after continuing!"),
				}}
				sess := newStepCapTestSession(t, caller, root, 1)
				var out strings.Builder
				src := newScannerSource(strings.NewReader("inspect a.txt\n"+reply), &out)
				if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
					t.Fatalf("runREPL: %v", err)
				}
				output := out.String()
				wantPrompt := "Reached step limit (1/1). Continue for +10 steps, or summarize now? [C]ontinue / [s]ummarize / [q]uit "
				if !strings.Contains(output, wantPrompt) {
					t.Errorf("output missing prompt %q:\n%s", wantPrompt, output)
				}
				if !strings.Contains(output, "All done after continuing!") {
					t.Errorf("output missing final answer:\n%s", output)
				}
				if !strings.Contains(output, "step 2/11") || !strings.Contains(output, "step 3/11") {
					t.Errorf("output did not update step denominator to /11:\n%s", output)
				}
				if strings.Contains(output, "stopped: step_cap_reached") {
					t.Errorf("completed continuation should not print stopped: step_cap_reached:\n%s", output)
				}
				if len(caller.reqs) != 3 {
					t.Fatalf("model calls = %d, want 3", len(caller.reqs))
				}
				// Verify post-continue call kept tools and step-0 tool result.
				if len(caller.reqs[1].Tools) == 0 {
					t.Errorf("post-continue call lost tools")
				}
				sawToolResult := false
				for _, m := range caller.reqs[1].Messages {
					if m.Role == "tool" && strings.Contains(m.Content, "alpha") {
						sawToolResult = true
					}
				}
				if !sawToolResult {
					t.Errorf("post-continue call lost prior tool history: %+v", caller.reqs[1].Messages)
				}
			})
		}
	})

	t.Run("summarize on s and S runs tool-free wrap-up and reports stopped step_cap_reached", func(t *testing.T) {
		for _, reply := range []string{"s\n", "S\n"} {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
				t.Fatal(err)
			}
			caller := &recordingScriptCaller{responses: []agent.ModelResult{
				readFileStep("c1", "a.txt"),
				textAnswerStep("Read a.txt; nothing else run."),
			}}
			sess := newStepCapTestSession(t, caller, root, 1)
			var out strings.Builder
			src := newScannerSource(strings.NewReader("inspect a.txt\n"+reply), &out)
			if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			output := out.String()
			if !strings.Contains(output, "Read a.txt; nothing else run.") {
				t.Errorf("output missing wrap-up summary:\n%s", output)
			}
			if !strings.Contains(output, "done · 2 steps") || !strings.Contains(output, "stopped: step_cap_reached") {
				t.Errorf("output missing done footer with stopped: step_cap_reached:\n%s", output)
			}
			if len(caller.reqs) != 2 || len(caller.reqs[1].Tools) != 0 {
				t.Errorf("wrap-up calls=%d tools=%d, want 2 calls with 0 tools on wrap-up", len(caller.reqs), len(caller.reqs[1].Tools))
			}
		}
	})

	t.Run("quit on q, Q, or EOF stops without extra model call", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			input string
		}{
			{"q", "inspect a.txt\nq\n"},
			{"Q", "inspect a.txt\nQ\n"},
			{"EOF", "inspect a.txt\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
					t.Fatal(err)
				}
				caller := &recordingScriptCaller{responses: []agent.ModelResult{
					readFileStep("c1", "a.txt"),
					textAnswerStep("must not be called"),
				}}
				sess := newStepCapTestSession(t, caller, root, 1)
				var out strings.Builder
				src := newScannerSource(strings.NewReader(tc.input), &out)
				if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
					t.Fatalf("runREPL: %v", err)
				}
				if len(caller.reqs) != 1 {
					t.Errorf("model calls = %d, want 1 (no extra wrap-up call)", len(caller.reqs))
				}
				output := out.String()
				if !strings.Contains(output, "no answer · 1 step") || !strings.Contains(output, "stopped: step_cap_reached") {
					t.Errorf("output = %q, want no answer footer with stopped: step_cap_reached", output)
				}
			})
		}
	})

	t.Run("Ctrl-C at continuation prompt cancels turn without exiting REPL", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
			t.Fatal(err)
		}
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			readFileStep("c1", "a.txt"),
			textAnswerStep("second goal answered"),
		}}
		sess := newStepCapTestSession(t, caller, root, 1)
		var out strings.Builder
		src := &interruptOnAnswerSource{
			scannerSource: newScannerSource(strings.NewReader("first goal\nsecond goal\n"), &out),
		}
		if err := runREPL(context.Background(), src, &out, nil, sess); err != nil {
			t.Fatalf("runREPL: %v", err)
		}
		output := out.String()
		if !strings.Contains(output, "canceled") {
			t.Errorf("output missing canceled notice:\n%s", output)
		}
		if !strings.Contains(output, "second goal answered") {
			t.Errorf("REPL did not continue to second goal after Ctrl-C:\n%s", output)
		}
	})

	t.Run("prompt write failure stops REPL with errConsentNotShown", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
			t.Fatal(err)
		}
		caller := &recordingScriptCaller{responses: []agent.ModelResult{
			readFileStep("c1", "a.txt"),
		}}
		sess := newStepCapTestSession(t, caller, root, 1)
		var out strings.Builder
		src := &failAnswerSource{
			scannerSource: newScannerSource(strings.NewReader("first goal\n"), &out),
			err:           questionNotShown(errors.New("broken pipe")),
		}
		err := runREPL(context.Background(), src, &out, nil, sess)
		if !errors.Is(err, errConsentNotShown) {
			t.Fatalf("runREPL err = %v, want errConsentNotShown", err)
		}
	})
}

type interruptOnAnswerSource struct {
	*scannerSource
}

func (s *interruptOnAnswerSource) ReadAnswer(_ context.Context, _ string) (string, bool, error) {
	return "", false, errInterrupted
}

type failAnswerSource struct {
	*scannerSource
	err error
}

func (s *failAnswerSource) ReadAnswer(_ context.Context, _ string) (string, bool, error) {
	return "", false, s.err
}
