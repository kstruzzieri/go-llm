package golemmeta

import (
	"path/filepath"
	"slices"
	"testing"
)

func TestReservedSlashCommandsContainsCoreBuiltins(t *testing.T) {
	cmds := ReservedSlashCommands()
	for _, want := range []string{"/exit", "/quit", "/help", "/recipes", "/consult", "/status", "/structure", "/rewind", "/use", "/profile", "/destinations", "/escalate", "/mode", "/review"} {
		if !slices.Contains(cmds, want) {
			t.Errorf("ReservedSlashCommands() missing %q", want)
		}
	}
	// Returned slice must be defensive copy so callers cannot mutate shared state.
	cmds[0] = "/mutated"
	if ReservedSlashCommands()[0] == "/mutated" {
		t.Fatal("ReservedSlashCommands() exposed mutable backing array")
	}
}

func TestIsReservedSlashCommand(t *testing.T) {
	if !IsReservedSlashCommand("status") || !IsReservedSlashCommand("/status") {
		t.Fatal("expected status and /status to be reserved")
	}
	if !IsReservedSlashCommand("review") || !IsReservedSlashCommand("/review") {
		t.Fatal("expected review and /review to be reserved")
	}
	if IsReservedSlashCommand("custom-recipe") {
		t.Fatal("unexpectedly marked custom-recipe as reserved")
	}
}

func TestCommandsDir(t *testing.T) {
	if got := CommandsDir(""); got != "" {
		t.Fatalf("CommandsDir(\"\") = %q, want empty", got)
	}
	want := filepath.Join("/cfg", "go-llm", "commands")
	if got := CommandsDir("/cfg"); got != want {
		t.Fatalf("CommandsDir(\"/cfg\") = %q, want %q", got, want)
	}
}
