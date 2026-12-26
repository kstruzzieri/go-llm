//go:build darwin || linux

package hostgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runRawGit(t, root, "-c", "init.defaultBranch=main", "init", "-q")
	runRawGit(t, root, "config", "user.name", "Test")
	runRawGit(t, root, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRawGit(t, root, "add", "hello.txt")
	runRawGit(t, root, "commit", "-q", "-m", "initial")
	return root
}

func runRawGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestPrepareReadOnlyEnforcesGit245Floor(t *testing.T) {
	root := initTestRepo(t)
	bin, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(bin, "marker")
	fake := filepath.Join(bin, "git")
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'git version 2.44.9'; exit 0; fi\necho ran > '" + marker + "'\nexit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = PrepareReadOnly(context.Background(), fake, root)
	var verErr *VersionError
	if !errors.As(err, &verErr) || verErr.Major != 2 || verErr.Minor != 44 {
		t.Fatalf("PrepareReadOnly(2.44.9) err = %v, want *VersionError for 2.44", err)
	}
	if !strings.Contains(err.Error(), "2.45") {
		t.Fatalf("VersionError = %q, want mention of 2.45", err.Error())
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("git 2.44.9 executed a repository subcommand")
	}
}

func TestPrepareReadOnlyRefusesRestrictedLocalConfig(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  string
	}{
		{"include.path", "include.path", "/tmp/extra.cfg"},
		{"includeIf", "includeIf.onbranch:main.path", "/tmp/extra.cfg"},
		{"filter clean", "filter.evil.clean", "sh -c 'echo pwned'"},
		{"filter smudge", "filter.evil.smudge", "sh -c 'echo pwned'"},
		{"filter process", "filter.evil.process", "sh -c 'echo pwned'"},
		{"diff external", "diff.external", "/bin/echo"},
		{"diff textconv", "diff.evil.textconv", "/bin/echo"},
		{"diff command", "diff.evil.command", "/bin/echo"},
		{"core.sshCommand", "core.sshCommand", "/bin/echo"},
		{"core.askPass", "core.askPass", "/bin/echo"},
		{"core.pager", "core.pager", "/bin/echo"},
		{"credential.helper", "credential.helper", "!echo pwned"},
		{"credential.url.helper", "credential.https://example.com.helper", "!echo pwned"},
		{"pager.diff", "pager.diff", "/bin/echo"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := initTestRepo(t)
			runRawGit(t, root, "config", "--local", tc.key, tc.val)
			_, _, err := PrepareReadOnly(context.Background(), "git", root)
			var violation *LocalConfigViolation
			if !errors.As(err, &violation) {
				t.Fatalf("PrepareReadOnly(%s) err = %v, want *LocalConfigViolation", tc.key, err)
			}
			if violation.Worktree {
				t.Fatalf("violation.Worktree = true for local config key %s", tc.key)
			}
		})
	}
}

func TestPrepareReadOnlyRefusesWorktreeRestrictedConfig(t *testing.T) {
	mainRepo := initTestRepo(t)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(parent, "wt")
	runRawGit(t, mainRepo, "config", "extensions.worktreeConfig", "true")
	runRawGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-branch", wt)
	t.Cleanup(func() { _ = exec.Command("git", "-C", mainRepo, "worktree", "remove", "--force", wt).Run() })

	runRawGit(t, wt, "config", "--worktree", "diff.evil.textconv", "/bin/echo")
	_, _, err = PrepareReadOnly(context.Background(), "git", wt)
	var violation *LocalConfigViolation
	if !errors.As(err, &violation) || !violation.Worktree {
		t.Fatalf("PrepareReadOnly(worktree config) err = %v, want *LocalConfigViolation with Worktree=true", err)
	}
}

func TestPrepareReadOnlyIgnoresGlobalConfig(t *testing.T) {
	root := initTestRepo(t)
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[diff]\n\texternal = /nonexistent/evil-diff\n[core]\n\tpager = /nonexistent/evil-pager\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	out, _, err := RunReadOnly(context.Background(), "git", root, 64*1024, "status", "--porcelain=v1", "--branch")
	if err != nil {
		t.Fatalf("RunReadOnly failed despite isolated env: %v", err)
	}
	if !strings.HasPrefix(out.String(), "## main") {
		t.Fatalf("status output = %q, want ## main prefix", out.String())
	}
}

// core.hooksPath and core.fsmonitor are overridden on every call instead of
// refused: a repository that sets them (husky, .githooks) stays readable, and
// neither they nor the default .git/hooks run.
func TestReadOnlyRunsNoHooksOrFSMonitor(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch '" + marker + "'\n"
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, hook, key, value string }{
		{"configured hooks directory", "custom/post-index-change", "core.hooksPath", "custom"},
		{"default hooks directory", ".git/hooks/post-index-change", "", ""},
		{"fsmonitor", "custom/monitor", "core.fsmonitor", "custom/monitor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := initTestRepo(t)
			write(filepath.Join(root, tc.hook))
			if tc.key != "" {
				runRawGit(t, root, "config", "--local", tc.key, tc.value)
			}
			stale := func() {
				t.Helper()
				old := time.Now().Add(-2 * time.Hour)
				if err := os.Chtimes(filepath.Join(root, "hello.txt"), old, old); err != nil {
					t.Fatal(err)
				}
			}
			// Without the overrides this status refreshes the index and runs
			// the script, so the marker is a live witness.
			stale()
			runRawGit(t, root, "status", "--porcelain")
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("fixture never ran its script: %v", err)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}

			runRawGit(t, root, "read-tree", "HEAD") // drop the cached stat data
			_ = os.Remove(marker)
			opts, _, err := PrepareReadOnly(context.Background(), "git", root)
			if err != nil {
				t.Fatalf("PrepareReadOnly refused an overridden key: %v", err)
			}
			if _, err := Run(context.Background(), opts, 0, "status", "--porcelain=v1"); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a read-only call ran the repository's script")
			}
		})
	}
}
