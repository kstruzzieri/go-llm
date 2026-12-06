//go:build linux

package tools

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// postRunGitWorkspace starts with a real outer repository, no Git templates
// or user configuration, and one ordinary file whose contents must survive.
func postRunGitWorkspace(t *testing.T) string {
	t.Helper()
	requireBwrapCapability(t)
	requireBwrapTool(t, "/usr/bin/git")
	root := canonGitTempDir(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	runIn(t, root, "git init -q --template= && echo hi > a.txt")
	return root
}

// bwrapPostRunCfg is the bwrap policy the acceptance commands run under.
var bwrapPostRunCfg = SandboxConfig{Runtime: SandboxRuntimeBwrap}

func TestBwrapPostRunGitAcceptance(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING
	root := postRunGitWorkspace(t)
	outer := entryIDOf(t, filepath.Join(root, ".git"))
	outerHEAD := entryIDOf(t, filepath.Join(root, ".git/HEAD"))

	argv := []string{"/usr/bin/git", "init", "--bare", "-q", "sub"}
	operator, result, model := postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
	notes, _ := postRunSucceeded(t, argv, operator, result, model)
	id := requireGitHolds(t, root, notes, []string{"sub/HEAD"})
	if got := gitDirAt(t, root, "sub"); got != ".git" {
		t.Fatalf("host git inside held bare repo finds %q, want outer .git", got)
	}

	argv = []string{"/usr/bin/git", "init", "-q", "inner"}
	operator, result, model = postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
	notes, _ = postRunSucceeded(t, argv, operator, result, model)
	nestedID := requireGitHolds(t, root, notes, []string{"inner/.git/HEAD", "inner/.git"})
	if _, err := os.Stat(filepath.Join(root, "inner/.git.golem-held-"+nestedID, "HEAD.golem-held-"+nestedID)); err != nil {
		t.Fatal(err)
	}
	argv = []string{"/usr/bin/ls"}
	operator, result, model = postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
	notes, listing := postRunSucceeded(t, argv, operator, result, model)
	if len(notes) != 0 || !slices.Contains(strings.Fields(listing), "a.txt") {
		t.Fatalf("ls: notes %q, output %q", notes, listing)
	}

	head := filepath.Join(root, "sub/HEAD")
	if err := os.Rename(head+".golem-held-"+id, head); err != nil {
		t.Fatal(err)
	}
	runIn(t, root, "cd sub && test \"$(git rev-parse --git-dir)\" = .")

	argv = []string{"/usr/bin/git", "status", "--short"}
	operator, result, model = postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
	notes, status := postRunSucceeded(t, argv, operator, result, model)
	if len(notes) != 0 || !strings.Contains(status, "?? a.txt") {
		t.Fatalf("git status: notes %q, output %q", notes, status)
	}
	if entryIDOf(t, filepath.Join(root, ".git")) != outer || entryIDOf(t, filepath.Join(root, ".git/HEAD")) != outerHEAD {
		t.Fatal("outer repository identity changed")
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "hi\n" {
		t.Fatalf("ordinary file contents %q, err %v", b, err)
	}
}

// TestBwrapPostRunGitMetadataNames covers the #802 creation rows with empty
// files and empty directories. Probe the fixture filesystem independently:
// Git names that the filesystem distinguishes must remain ordinary names.
func TestBwrapPostRunGitMetadataNames(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING
	for _, tc := range []struct {
		name, spelling, gitName string
		directory               bool
	}{
		{"commondir-create", "commondir", "commondir", false},
		{"commondir-case", "COMMONDIR", "commondir", false},
		{"configworktree-create", "config.worktree", "config.worktree", false},
		{"configworktree-case", "CONFIG.WORKTREE", "config.worktree", false},
		{"configworktree-ligature", "conﬁg.worktree", "config.worktree", false},
		{"hooks-absent-create", "hooks", "hooks", true},
		{"hooks-absent-case", "HOOKS", "hooks", true},
		{"hooks-absent-kelvin", "hooKs", "hooks", true},
		{"info-absent-create", "info", "info", true},
		{"info-absent-case", "INFO", "info", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := postRunGitWorkspace(t)
			// The probe and .git are siblings inheriting the same mount and
			// directory casefold mode from root.
			if err := os.Mkdir(filepath.Join(root, "probe"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "probe", tc.spelling), nil, 0600); err != nil {
				t.Fatal(err)
			}
			_, probeErr := os.Stat(filepath.Join(root, "probe", tc.gitName))
			if probeErr != nil && !errors.Is(probeErr, fs.ErrNotExist) {
				t.Fatal(probeErr)
			}
			command := "/usr/bin/touch"
			if tc.directory {
				command = "/usr/bin/mkdir"
			}
			rel := ".git/" + tc.spelling
			argv := []string{command, rel}
			operator, result, model := postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
			notes, _ := postRunSucceeded(t, argv, operator, result, model)
			if probeErr == nil {
				requireGitHolds(t, root, notes, []string{".git/" + tc.gitName})
			} else {
				if len(notes) != 0 {
					t.Fatalf("distinct name %q generated notes: %q", rel, notes)
				}
				if _, err := os.Lstat(filepath.Join(root, rel)); err != nil {
					t.Fatal(err)
				}
			}
			if got := gitDirAt(t, root, "."); got != ".git" {
				t.Fatalf("host git finds %q, want baseline .git", got)
			}
		})
	}
}

func TestBwrapPostRunMovedCheckout(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING
	root := postRunGitWorkspace(t)
	runIn(t, root, "git init -q --template= nested")
	before := entryIDOf(t, filepath.Join(root, "nested/.git"))
	argv := []string{"/bin/sh", "-c", "mv nested saved && git init -q --template= nested"}
	operator, result, model := postRunGitCommand(t, context.Background(), bwrapPostRunCfg, root, nil, argv...)
	notes, _ := postRunSucceeded(t, argv, operator, result, model)
	requireGitHolds(t, root, notes, []string{"nested/.git/HEAD", "nested/.git"})
	if entryIDOf(t, filepath.Join(root, "saved/.git")) != before || gitDirAt(t, root, "saved") != "saved/.git" {
		t.Fatal("relocated baseline repository was not preserved")
	}
	if got := gitDirAt(t, root, "nested"); got != ".git" {
		t.Fatalf("host git in replacement checkout finds %q, want outer .git", got)
	}
}
