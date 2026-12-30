// Package golemmeta holds shared Golem CLI metadata consumed by both cmd/golem
// and read-only projection packages such as internal/configproj so built-in
// command collision lists and standard config paths cannot drift.
package golemmeta

import (
	"path/filepath"
	"slices"
	"strings"
)

// reservedSlashCommands is the canonical list of built-in Golem REPL slash
// commands. Keep this list in agreement with cmd/golem's dispatchSlash switch.
var reservedSlashCommands = []string{
	"/exit", "/quit", "/trust", "/help", "/recipes", "/context", "/clear", "/new",
	"/sessions", "/search-sessions", "/resume", "/rewind", "/consult", "/model", "/mode", "/undo",
	"/checkpoints", "/changes", "/jobs", "/remember", "/forget", "/memories", "/records",
	"/tools", "/auto-edits", "/grants", "/edit", "/allow-write", "/allow-exec",
	"/git-context", "/structure", "/compact", "/think", "/status", "/use", "/profile", "/destinations", "/decisions", "/escalate", "/review",
}

// ReservedSlashCommands returns a defensive copy of Golem's built-in slash
// command names (including leading "/").
func ReservedSlashCommands() []string {
	return slices.Clone(reservedSlashCommands)
}

// IsReservedSlashCommand reports whether name (with or without leading "/")
// collides with a built-in Golem slash command.
func IsReservedSlashCommand(name string) bool {
	if name == "" {
		return false
	}
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return slices.Contains(reservedSlashCommands, name)
}

// CommandsDir resolves Golem's slash-recipe directory from an os.UserConfigDir
// base path. It returns "" when userConfigDir is empty.
func CommandsDir(userConfigDir string) string {
	if userConfigDir == "" {
		return ""
	}
	return filepath.Join(userConfigDir, "go-llm", "commands")
}
