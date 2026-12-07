package main

import (
	"testing"

	"github.com/kstruzzieri/go-llm/agent/tools"
)

func TestSandboxNoticeNamesReadRootFlag(t *testing.T) {
	const golemLine = "note: a command's error output carries the marker dyld prints when the sandbox blocks a library load; if you confirm which toolchain folder it needs and trust its contents, restart golem with -sandbox-read-root DIR to let commands read and run files there"
	tests := []struct {
		name string
		note string
		want string
	}{
		{"blocked-load note names the flag", tools.SeatbeltLoadBlockedNote, golemLine},
		{"plain note", "workspace cleaned", "note: workspace cleaned"},
		{"control characters and newlines escaped", "line one\nline\ttwo\x1b[31m", `note: line one\nline\ttwo\x1b[31m`},
		{"credential screened as sandboxNoteText screens it", "a " + secretTestValue(), "note: a [REDACTED_SECRET]"},
		{"substring only is not rewritten", "prefix " + tools.SeatbeltLoadBlockedNote, "note: prefix " + tools.SeatbeltLoadBlockedNote},
		{"extra whitespace is not rewritten", tools.SeatbeltLoadBlockedNote + " ", "note: " + tools.SeatbeltLoadBlockedNote + " "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sandboxNoticeLine(tt.note); got != tt.want {
				t.Errorf("sandboxNoticeLine = %q, want %q", got, tt.want)
			}
		})
	}
}
