package main

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestFailedToolLineShowsNoText pins K4 (#917): a failed tool's human line is
// "< error" and carries no tool text; the model's result is unchanged.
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
				if !reflect.DeepEqual(ev.Result, res) {
					t.Errorf("event Result changed: %+v", ev.Result)
				}
			})
		}
	}
}
