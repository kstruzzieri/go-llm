package main

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestFailedToolLineShowsNoText pins K4 (#917): a failed tool's human line is
// "< error" and carries no tool text. TestFailedToolResultReachesModel proves
// the model's bytes through a real turn.
func TestFailedToolLineShowsNoText(t *testing.T) {
	cases := map[string]agent.ToolResult{
		"preview and content": {IsError: true, Preview: hostileMarker + hostileEscape, Content: hostileMarker + hostileEscape},
		"content only":        {IsError: true, Content: hostileMarker + hostileEscape},
	}
	for name, res := range cases {
		for _, terminal := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				var buf bytes.Buffer
				r := newRenderer(&buf, false, 16, func() time.Time { return time.Unix(0, 0) }, false)
				r.terminal = terminal
				ev := agent.ToolResultEvent{
					Call:   provider.ToolCall{Function: provider.ToolCallFunction{Name: "read_file"}},
					Result: res,
				}
				if err := r.OnToolResult(context.Background(), ev); err != nil {
					t.Fatalf("OnToolResult: %v", err)
				}
				got := buf.String()
				assertNoHostile(t, got)
				if got != "< error\n" {
					t.Errorf("terminal=%v line = %q, want %q", terminal, got, "< error\n")
				}
			})
		}
	}
}

// failingProbeTool is a read-only host tool whose result is an error carrying
// hostile text, for the model to read and the human line to withhold. Its
// preview and content differ, so a test can tell which one reached the model.
type failingProbeTool struct{}

const (
	failingProbePreview = "preview " + hostileText
	failingProbeContent = "content " + hostileText
)

func (failingProbeTool) Spec() agent.ToolSpec { return agent.ToolSpec{Name: "probe_917"} }
func (failingProbeTool) Effect() agent.Effect { return agent.Effect{Class: agent.Read} }
func (failingProbeTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{IsError: true, Preview: failingProbePreview, Content: failingProbeContent}, nil
}

// TestFailedToolResultReachesModel runs a REPL turn whose tool fails: the
// human output says "< error" and nothing of the tool's text, while the next
// model request carries the tool's content, byte for byte, in its frame (K4).
func TestFailedToolResultReachesModel(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	caller := &recordingCaller{next: &scriptCaller{responses: []agent.ModelResult{
		toolStep("c1", "probe_917", `{}`),
		{Response: provider.ChatResponse{Content: "done"}},
	}}}
	sess := newMountSession(t, caller, root, failingProbeTool{})
	var out bytes.Buffer
	if _, err := runOnce(t.Context(), &out, nil, sess, "probe", nil); err != nil {
		t.Fatalf("runOnce: %v\n%s", err, out.String())
	}
	assertNoHostile(t, out.String())
	if !strings.Contains(out.String(), "< error\n") {
		t.Errorf("output = %q, want the bare error line", out.String())
	}
	if len(caller.reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(caller.reqs))
	}
	var tool []string
	for _, m := range caller.reqs[1].Messages {
		if m.Role == "tool" {
			tool = append(tool, m.Content)
		}
	}
	if len(tool) != 1 || tool[0] != framedToolResult(toolFrameKey(t, tool[0]), failingProbeContent) {
		t.Errorf("tool messages = %q, want the tool's content framed unchanged", tool)
	}
}
