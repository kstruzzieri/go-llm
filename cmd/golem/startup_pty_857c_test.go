//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review Focus 1 (#857 PR 3): golem started from a folder that holds its
// data directory (a disposable HOME used as the workspace, XDG unset) on a
// real terminal. Every store that tried to use the data directory is one
// entry naming each feature, the capability store a sentence in it, and no
// "disabled:" line prints.
func TestDataDirInsideWorkspaceOneEntryPTY(t *testing.T) {
	cfg, _ := spacingConfig(t)
	home := t.TempDir()
	p := openPTY(t)
	stderr := statusTempFile(t, "")
	// The harness's HOME and XDG folders are undone: the child's data
	// directory is $HOME/.local/share, inside the workspace.
	env := append([]string{"HOME=" + home, "XDG_DATA_HOME=", "XDG_CONFIG_HOME="}, statusEnv...)
	args := []string{"-config", cfg, "-root", home, "-no-probe", "-no-project-context", "-no-git-context",
		"-profile", "trusted", "-agent-memory", "-feedback", "-mcp-stdio", "fs=server"}
	r := startBannerRun(t, p, p.slave, p.slave, stderr, env, args...)
	r.waitFor("the prompt", func() bool { return strings.Contains(r.norm(), promptText) })
	r.send("/exit\r")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nstderr:\n%s\nterminal:\n%q", code, readFile(t, stderr.Name()), r.norm())
	}
	out := readFile(t, stderr.Name())
	want := flat("1  golem's data directory is inside this workspace: ~/.local/share/golem " +
		"Off: saved sessions, memory, agent memory, behavioral feedback, the automatic workspace index, MCP server pins, saved goal history and /edit drafts. " +
		"Capability check results last for this run only. Golem works without them. " +
		"Fix: run golem from a project folder, or set XDG_DATA_HOME to a folder outside it, then restart golem")
	if got := flat(attentionOf(out)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
		t.Errorf("needs attention:\n%s\nwant\n%s\nstderr:\n%s", attentionOf(out), want, out)
	}
	for _, s := range []string{out, r.norm()} {
		if strings.Contains(s, "disabled:") || strings.Contains(s, "pathguard:") {
			t.Errorf("an old store line printed:\n%s", s)
		}
	}
	// Nothing was written inside the workspace's data directory.
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "golem")); !os.IsNotExist(err) {
		t.Errorf("the data directory inside the workspace was created: %v", err)
	}
}
