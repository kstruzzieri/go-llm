package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

// A model that says only "done" must not suppress the operator's recovery
// instructions. Match the actual held name on disk in both output channels.
func TestBwrapREPLShowsRecoveryWithoutModelRelay(t *testing.T) {
	root := canonicalDir(t, t.TempDir())
	policy := nativePolicyForTest(t, root)
	execTools, err := tools.NewSandboxedExecToolsWithOptions(root, policy, tools.ExecToolsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	call := provider.ToolCall{ID: "create", Type: "function", Function: provider.ToolCallFunction{
		Name: "run_command", Arguments: json.RawMessage(`{"argv":["mkdir","-p","example/.git"]}`),
	}}
	caller := &scriptCaller{responses: []agent.ModelResult{
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call}}},
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	orch := agent.New(caller, agent.ContextManager{})
	var notices []string
	sess := &replSession{
		runtime:   newTestRuntime(t, root, buildSystemPrompt(false, true), orch, execTools),
		allowExec: true, sandbox: policy, maxSteps: 4, clock: time.Now,
		notice: func(line string) { notices = append(notices, line) },
	}
	var out strings.Builder
	res, err := runOnce(context.Background(), &out, nil, sess, "create a fixture", newScannerSource(strings.NewReader("y\n"), &out))
	if err != nil || res.Answer != "done" {
		t.Fatalf("answer %q, err %v, terminal %s", res.Answer, err, out.String())
	}
	entries, err := os.ReadDir(filepath.Join(root, "example"))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".git.golem-held-") {
		t.Fatalf("held entries %v, err %v", entries, err)
	}
	want := "note: held back new git metadata: example/.git → example/" + entries[0].Name() + " (rename it back to restore)"
	if len(notices) != 1 || notices[0] != want {
		t.Fatalf("operator notices %q, want %q", notices, want)
	}
	for _, msg := range caller.lastRequest.Messages {
		if msg.Role == "tool" && strings.Contains(msg.Content, want) {
			return
		}
	}
	t.Fatal("model did not receive the recovery note")
}

// The operator's copy of a post-run note names the workspace item (#917 K9):
// an allowed name prints cleaned once, a credential-shaped span in a bare name
// prints as secretscan's redaction, and the model's copy keeps the tools
// package's bytes. The tools package quotes a name holding whitespace or a
// non-graphic rune (strconv.QuoteToGraphic), so a tab, newline or escape
// before the credential reaches golem as a backslash sequence whose letter
// joins it; the operator's copy then withholds both quoted names, the held
// one keeping golem's suffix.
func TestSandboxNoteNames(t *testing.T) {
	secret := secretTestValue()
	for _, tc := range []struct {
		name, dir, shown string
		quoted           bool
	}{
		// A combining-mark flood draws over the lines around it.
		{"allowed", "e\u0301\u0302\u0303", `e` + "\u0301\u0302" + `\u0303`, false},
		{"credential-shaped", secret, "[REDACTED_SECRET]", false},
		{"credential after a tab", "a\t" + secret, `"[REDACTED_SECRET]"`, true},
		{"credential after a newline", "a\n" + secret, `"[REDACTED_SECRET]"`, true},
		{"credential after an escape", "a\x1b" + secret, `"[REDACTED_SECRET]"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := canonicalDir(t, t.TempDir())
			policy := nativePolicyForTest(t, root)
			execTools, err := tools.NewSandboxedExecToolsWithOptions(root, policy, tools.ExecToolsOptions{})
			if err != nil {
				t.Fatal(err)
			}
			args, err := json.Marshal(map[string][]string{"argv": {"mkdir", "-p", tc.dir + "/.git"}})
			if err != nil {
				t.Fatal(err)
			}
			call := provider.ToolCall{ID: "create", Type: "function", Function: provider.ToolCallFunction{Name: "run_command", Arguments: args}}
			caller := &scriptCaller{responses: []agent.ModelResult{
				{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call}}},
				{Response: provider.ChatResponse{Content: "done"}},
			}}
			orch := agent.New(caller, agent.ContextManager{})
			var notices []string
			sess := &replSession{
				runtime:   newTestRuntime(t, root, buildSystemPrompt(false, true), orch, execTools),
				allowExec: true, sandbox: policy, maxSteps: 4, clock: time.Now,
				notice: func(line string) { notices = append(notices, line) },
			}
			var out strings.Builder
			if _, err := runOnce(context.Background(), &out, nil, sess, "create a fixture", newScannerSource(strings.NewReader("y\n"), &out)); err != nil {
				t.Fatalf("run: %v, terminal %s", err, out.String())
			}
			entries, err := os.ReadDir(filepath.Join(root, tc.dir))
			if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".git.golem-held-") {
				t.Fatalf("held entries %v, err %v", entries, err)
			}
			held := entries[0].Name()
			// spell is the tools package's spelling of a name (noteName).
			spell := func(name string) string {
				if tc.quoted {
					return strconv.QuoteToGraphic(name)
				}
				return name
			}
			shownFrom, shownHeld := tc.shown+"/.git", tc.shown+"/"+held
			if tc.quoted {
				// A quoted name in a suspect note is withheld whole; the held
				// one keeps the real suffix renameAside gave it.
				shownFrom = tc.shown
				shownHeld = strings.TrimSuffix(tc.shown, `"`) + strings.TrimPrefix(held, ".git") + `"`
			}
			want := "note: held back new git metadata: " + shownFrom + " → " + shownHeld + " (rename it back to restore)"
			if len(notices) != 1 || notices[0] != want {
				t.Fatalf("operator notices %q, want %q", notices, want)
			}
			// The placeholder stands for the whole span: no part of the
			// credential reaches the operator's line (#917 K9).
			if strings.Contains(strings.Join(notices, "\n"), secret[3:]) {
				t.Fatalf("operator notices %q carry the credential-shaped name", notices)
			}
			model := "held back new git metadata: " + spell(tc.dir+"/.git") + " → " + spell(tc.dir+"/"+held) + " (rename it back to restore)"
			for _, msg := range caller.lastRequest.Messages {
				if msg.Role == "tool" && strings.Contains(msg.Content, model) {
					return
				}
			}
			t.Fatalf("model did not receive the tools package's note %q", model)
		})
	}
}
