package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// These cover the remaining local problems (#857 PR 3, rows B12-B18): the
// verifier, git context and recipes. Each names its repair; none prints git,
// SQLite or JSON error text.

// B12: a .golem.json that is not valid, cannot be read, or whose command
// cannot be prepared, is a problem at startup, while the slot's disabled
// reason, which nothing shows, keeps its bytes at startup and after
// /allow-write, where the line is the startup headline (#917). Only an unreadable file has a Detail (the OS error), under
// -v and in /status.
func TestVerifierProblemKeepsDisableText(t *testing.T) {
	var reasons []string
	old := disableVerifierFn
	disableVerifierFn = func(s *agenttools.VerifierSlot, reason string) {
		reasons = append(reasons, reason)
		old(s, reason)
	}
	t.Cleanup(func() { disableVerifierFn = old })
	const missing = `verification disabled: tools: verify command: resolve "definitely-not-on-path-347": executable "definitely-not-on-path-347" not found in PATH`
	for _, tc := range []struct {
		name, body, reason, headline, fix string
		locked                            bool // mode 000: golem cannot read the file
	}{
		{"not valid", `{"verify":`, "verification disabled: .golem.json: invalid JSON: unexpected EOF",
			"post-write verification is off: .golem.json is not valid", "fix .golem.json (see docs/golem.md, post-write verification), then restart golem", false},
		{"command not prepared", `{"verify":{"argv":["definitely-not-on-path-347"]}}`, missing,
			"post-write verification is off: its command could not be prepared", "check the verify command in .golem.json, then restart golem", false},
		{"unreadable", `{"verify":{"argv":["true"]}}`, "",
			"post-write verification is off: .golem.json could not be read", "check .golem.json, then restart golem", true},
	} {
		// setup writes root's .golem.json, locked when tc says, and returns
		// the slot reason and the Detail golem reports for it.
		setup := func(t *testing.T, root string) (reason, detail string) {
			writeGolemJSON(t, root, tc.body)
			if !tc.locked {
				return tc.reason, ""
			}
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("mode 000 does not deny reading here")
			}
			path := filepath.Join(root, verifyConfigName)
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			// Today's bytes: fail("%v", err) on the open error.
			return "verification disabled: .golem.json: open " + path + ": permission denied", "open " + path + ": permission denied"
		}
		for _, view := range []struct {
			name, input string
			extra       []string
		}{{"default", "", nil}, {"-v", "", []string{"-v"}}, {"/status", "/status\n", nil}} {
			t.Run("startup/"+tc.name+"/"+view.name, func(t *testing.T) {
				spacingEnv(t)
				cfg, _ := spacingConfig(t)
				root, err := filepath.EvalSymlinks(t.TempDir()) // the root run names
				if err != nil {
					t.Fatal(err)
				}
				reason, detail := setup(t, root)
				reasons = nil
				stdout, stderr, err := runView(t, view.input, storeHooks(t), append(viewArgs(cfg, root, "-allow-write", "-input-ceiling", "4096"), view.extra...)...)
				if err != nil {
					t.Fatalf("run: %v\n%s", err, stderr)
				}
				if !slices.Equal(reasons, []string{reason}) {
					t.Errorf("slot reasons = %q, want [%q]", reasons, reason)
				}
				want := entryFlat("1  "+tc.headline, "Writes are not verified.", tc.fix)
				if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
					t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
				}
				if strings.Contains(stderr, "verification disabled") || strings.Contains(stderr, "invalid JSON") || strings.Contains(stderr, "not found in PATH") {
					t.Errorf("the raw notice printed:\n%s", stderr)
				}
				shown := flat(attentionOf(stderr))
				if view.input != "" {
					shown = flat(attentionOf(stdout))
				}
				switch {
				case detail == "":
					if strings.Contains(stderr+stdout, "Detail:") {
						t.Errorf("a detail printed:\n%s\n%s", stderr, stdout)
					}
				case strings.Contains(shown, want+" "+flat("Detail: "+detail)) != (view.name != "default"),
					view.input != "" && strings.Contains(stderr, "Detail:"):
					t.Errorf("Detail %q shown wrongly for %s:\nstderr:\n%s\nstdout:\n%s", detail, view.name, stderr, stdout)
				}
			})
		}
		t.Run("/allow-write/"+tc.name, func(t *testing.T) {
			root := t.TempDir()
			reason, _ := setup(t, root)
			sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
			reasons = nil
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
			if !slices.Equal(reasons, []string{reason}) || !strings.Contains(out.String(), "\n"+tc.headline+"\n") ||
				strings.Contains(out.String(), "verification disabled") {
				t.Errorf("slot reasons = %q, out = %q; want [%q] and the headline", reasons, out.String(), reason)
			}
		})
	}
}

// gitProblemRun runs a REPL in repo with git context on and returns stderr.
func gitProblemRun(t *testing.T, repo string, verbose bool) string {
	t.Helper()
	cfg, _ := spacingConfig(t)
	args := dropFlags(viewArgs(cfg, repo, "-input-ceiling", "4096"), "-no-git-context")
	if verbose {
		args = append(args, "-v")
	}
	_, stderr, err := runView(t, "", storeHooks(t), args...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	return stderr
}

// B13: a repository-local config include refuses git context; the entry
// says which config holds it, names the key, and says how to remove it,
// never with git's text.
func TestGitConfigRefusedProblem(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run(fmt.Sprintf("v=%t", verbose), func(t *testing.T) {
			spacingEnv(t)
			repo := gitContextTestRepo(t)
			gitContextTestCommit(t, repo, "a.go", "package a\n", "base")
			gitContextTestRun(t, repo, "config", "include.path", "extra.cfg")
			stderr := gitProblemRun(t, repo, verbose)
			want := flat("1  git context is off: the repository's local config includes another file It sets include.path. " +
				"Golem works without git status in its prompt. Fix: run git config --local -e and remove the setting, or pass -no-git-context")
			if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
				t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
			}
			// A git failure has no safe text: no Detail line, even under -v.
			if strings.Contains(stderr, "Detail:") || strings.Contains(stderr, "git context disabled") || strings.Contains(stderr, "extra.cfg") {
				t.Errorf("git text, a detail or the old line printed:\n%s", stderr)
			}
		})
	}
}

// A linked checkout stores both configs outside its .git file. The repair
// opens the config in the scope where Git actually found the setting.
func TestGitWorktreeConfigRefusedProblem(t *testing.T) {
	spacingEnv(t)
	repo := gitContextTestRepo(t)
	gitContextTestCommit(t, repo, "a.go", "package a\n", "base")
	gitContextTestRun(t, repo, "config", "extensions.worktreeConfig", "true")
	linked := filepath.Join(t.TempDir(), "linked")
	gitContextTestRun(t, repo, "worktree", "add", "--detach", linked)
	for _, tc := range []struct{ scope, label string }{
		{"--local", "the repository's local config"},
		{"--worktree", "the worktree's config"},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			gitContextTestRun(t, linked, "config", tc.scope, "include.path", "extra.cfg")
			t.Cleanup(func() { gitContextTestRun(t, linked, "config", tc.scope, "--unset", "include.path") })
			stderr := gitProblemRun(t, linked, false)
			want := flat("1  git context is off: " + tc.label + " includes another file It sets include.path. " +
				"Golem works without git status in its prompt. Fix: run git config " + tc.scope + " -e and remove the setting, or pass -no-git-context")
			if got := flat(attentionOf(stderr)); !strings.Contains(got, want) {
				t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
			}
		})
	}
}

// B13 and B14 per kind: each refusal and failure names its own cause and
// repair. Versions are rebuilt from parsed numbers; a key is cleaned.
func TestGitContextProblemKinds(t *testing.T) {
	const off = "Golem works without git status in its prompt."
	for _, tc := range []struct {
		name                     string
		err                      error
		headline, reason, fixTxt string
	}{
		{"status failed", errors.New("git rev-parse: MARK"), "git context is off: git status failed", "",
			"run git status in the workspace to see why, or pass -no-git-context"},
		{"log failed", &gitContextError{err: errors.New("MARK"), log: true}, "git context is off: git log failed", "",
			"run git log in the workspace to see why, or pass -no-git-context"},
		{"include", &gitContextError{err: errors.New("MARK"), kind: gitRefusedInclude, key: "include.path"},
			"git context is off: the repository's local config includes another file", "It sets include.path.",
			"run git config --local -e and remove the setting, or pass -no-git-context"},
		{"filter in worktree config", &gitContextError{err: errors.New("MARK"), kind: gitRefusedFilter, worktree: true, key: "filter.a b\x1b.clean"},
			"git context is off: the worktree's config defines a content filter driver", `It sets "filter.a b\x1b.clean".`,
			"run git config --worktree -e and remove the setting, or pass -no-git-context"},
		{"core.worktree", &gitContextError{err: errors.New("MARK"), kind: gitRefusedRelocated},
			"git context is off: the repository's config moves the work tree (core.worktree)", "",
			"find the setting with git config --show-origin --get core.worktree and remove it from that config, or pass -no-git-context"},
		{"version", &gitContextError{err: errors.New("MARK"), kind: gitTooOld, major: 2, minor: 39},
			"git context is off: Git 2.39 is older than 2.45", "", "install Git 2.45 or later, or pass -no-git-context"},
		{"timeout", &gitContextError{err: fmt.Errorf("git rev-parse: %w", context.DeadlineExceeded), kind: gitTimedOut},
			"git context is off: git did not answer in time", "", "run golem again, or pass -no-git-context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := gitContextProblem(tc.err)
			got := []string{partsText(e.headline), partsText(e.reason), e.consequence, partsText(e.fix), e.detail}
			if want := []string{tc.headline, tc.reason, off, tc.fixTxt, ""}; !slices.Equal(got, want) {
				t.Errorf("entry\n got %q\nwant %q", got, want)
			}
		})
	}
}

// B14: a failed git log (a missing parent commit) is a problem naming the
// command to run, with no detail.
func TestGitLogFailedProblem(t *testing.T) {
	spacingEnv(t)
	repo := gitContextTestRepo(t)
	gitContextTestCommit(t, repo, "a.go", "package a\n", "base")
	parent := strings.TrimSpace(gitContextTestRun(t, repo, "rev-parse", "HEAD"))
	gitContextTestCommit(t, repo, "b.go", "package a\n", "second")
	if err := os.Remove(filepath.Join(repo, ".git", "objects", parent[:2], parent[2:])); err != nil {
		t.Fatal(err)
	}
	stderr := gitProblemRun(t, repo, true)
	want := entryFlat("1  git context is off: git log failed", "Golem works without git status in its prompt.",
		"run git log in the workspace to see why, or pass -no-git-context")
	if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
		t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
	}
	if strings.Contains(stderr, "Detail:") || strings.Contains(stderr, parent) || strings.Contains(stderr, "fatal:") {
		t.Errorf("git text or a detail printed:\n%s", stderr)
	}
}

// B18 and decision 7: recipe problems are counted REPL problems; a
// successful /recipes reload replaces them (a fixed recipe leaves /status),
// a failed one keeps the catalog and the problems.
func TestRecipeProblemsReplacedOnReload(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	dir := filepath.Join(t.TempDir(), "commands")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.recipe.json")
	if err := os.WriteFile(bad, []byte(`{"version":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := reviewRecipe()
	r.Name = "dupe"
	writeRecipe(t, dir, "d1.recipe.json", r)
	writeRecipe(t, dir, "d2.recipe.json", r)
	live := startLiveREPL(t, runHooks{afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}, viewArgs(cfg, t.TempDir())...)
	invalid := entryFlat("recipe bad.recipe.json was not loaded: it is not a valid recipe", "Golem works without it.", "fix "+bad+", then /recipes reload")
	dupe := func(file string) string {
		return entryFlat("recipe "+file+" was not loaded: another recipe is named /dupe", "Golem works without it.",
			"fix "+filepath.Join(dir, file)+", then /recipes reload")
	}
	startup := flat(attentionOf(readRunTestFile(t, live.err)))
	for _, want := range []string{flat("── 3 need attention"), invalid, dupe("d1.recipe.json"), dupe("d2.recipe.json")} {
		if !strings.Contains(startup, want) {
			t.Errorf("startup lacks %q:\n%s", want, readRunTestFile(t, live.err))
		}
	}
	if stderr := readRunTestFile(t, live.err); strings.Contains(stderr, "recipes: ") || strings.Contains(stderr, "decode:") {
		t.Errorf("a recipes: line or a decode error printed at startup:\n%s", stderr)
	}
	// Fix the invalid one: the reload drops it from /status.
	writeRecipe(t, dir, "bad.recipe.json", reviewRecipe())
	live.cmd("/recipes reload")
	if out := flat(attentionOf(live.cmd("/status"))); !strings.HasPrefix(out, flat("── 2 need attention")) || strings.Contains(out, invalid) ||
		!strings.Contains(out, dupe("d1.recipe.json")) {
		t.Errorf("after fixing and reloading:\n%s", out)
	}
	// A failed reload keeps the catalog and the problems.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := live.cmd("/recipes reload"); !strings.Contains(got, "reload failed") {
		t.Fatalf("setup: the reload did not fail: %q", got)
	}
	if out := flat(attentionOf(live.cmd("/status"))); !strings.HasPrefix(out, flat("── 2 need attention")) || !strings.Contains(out, dupe("d2.recipe.json")) {
		t.Errorf("a failed reload changed the problems:\n%s", out)
	}
	if got := live.cmd("/recipes"); !strings.Contains(got, "/review-change") {
		t.Errorf("a failed reload changed the catalog:\n%s", got)
	}
	live.close()
}

// readDirError is the OS's own "<op> <path>: <errno words>" for reading p
// as a folder, as safeCause words it, so the expectation holds on every OS.
func readDirError(t *testing.T, p string) string {
	t.Helper()
	_, err := os.ReadDir(p)
	pe := (*fs.PathError)(nil)
	if !errors.As(err, &pe) {
		t.Fatalf("os.ReadDir(%q) = %v, want a path error", p, err)
	}
	return pe.Op + " " + pe.Path + ": " + pe.Err.Error()
}

// B16's repair names the variable os.UserConfigDir reads on each OS: unset,
// the folder cannot be found; set to an absolute path, it can.
func TestRecipeLocationFixNamesWhatResolutionReads(t *testing.T) {
	for goos, want := range map[string]string{
		"windows": "set AppData to an absolute path, then run golem again",
		"darwin":  "set HOME (or XDG_CONFIG_HOME on Linux) to an absolute path, then run golem again",
		"linux":   "set HOME (or XDG_CONFIG_HOME on Linux) to an absolute path, then run golem again",
	} {
		if got := partsText(recipeLocationFix(goos)); got != want {
			t.Errorf("%s: fix %q, want %q", goos, got, want)
		}
	}
	variable := recipeLocationFix(runtime.GOOS)[1]
	if !variable.keep {
		t.Fatalf("the fix's variable is not a kept part: %+v", recipeLocationFix(runtime.GOOS))
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv(variable.s, "")
	if dir, err := os.UserConfigDir(); err == nil {
		t.Fatalf("%s unset: os.UserConfigDir = %q; the fix names a variable it does not need", variable.s, dir)
	}
	t.Setenv(variable.s, t.TempDir())
	if _, err := os.UserConfigDir(); err != nil {
		t.Fatalf("%s set: os.UserConfigDir: %v; the fix does not repair it", variable.s, err)
	}
}

// B16 and B17: with no config folder recipes are off until a restart; an
// unreadable folder is off until a /recipes reload, its detail the OS error
// under -v only.
func TestRecipesLocationUnavailable(t *testing.T) {
	t.Run("no config folder", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		_, stderr, err := runView(t, "", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
			s.commandsDir = ""
			return nil
		}}, viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096")...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		want := entryFlat("1  recipes are off: golem could not find its config folder", "Golem works without recipes.",
			partsText(recipeLocationFix(runtime.GOOS))) // each OS's text: TestRecipeLocationFixNamesWhatResolutionReads
		if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
			t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
		}
		if strings.Contains(stderr, "recipes: ") {
			t.Errorf("the old line printed:\n%s", stderr)
		}
	})
	t.Run("unreadable folder", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		file := filepath.Join(t.TempDir(), "commands")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, verbose := range []bool{false, true} {
			args := viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096")
			if verbose {
				args = append(args, "-v")
			}
			_, stderr, err := runView(t, "", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
				s.commandsDir = file
				return nil
			}}, args...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			want := entryFlat("1  recipes are off: "+file+" could not be read", "Golem works without recipes.", "check "+file+", then /recipes reload")
			if got := flat(attentionOf(stderr)); !strings.Contains(got, want) {
				t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
			}
			if detail := strings.Contains(flat(stderr), flat("Detail: "+readDirError(t, file))); detail != verbose {
				t.Errorf("-v=%t: Detail shown = %t:\n%s", verbose, detail, stderr)
			}
		}
	})
}

// B18: a recipe file golem cannot read is unreadable, its Detail the OS
// error under -v only; one that does not decode is invalid, with no Detail.
func TestRecipeUnreadableIsNotInvalid(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	if runtime.GOOS == "windows" {
		t.Skip("a zero mode does not make a file unreadable on Windows")
	}
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	dir := filepath.Join(t.TempDir(), "commands")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.recipe.json")
	if err := os.WriteFile(bad, []byte(`{"version":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeRecipe(t, dir, "locked.recipe.json", reviewRecipe())
	locked := filepath.Join(dir, "locked.recipe.json")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
	invalid := entryFlat("1  recipe bad.recipe.json was not loaded: it is not a valid recipe", "Golem works without it.", "fix "+bad+", then /recipes reload")
	unreadable := entryFlat("2  recipe locked.recipe.json was not loaded: it could not be read", "Golem works without it.",
		"fix "+locked+", then /recipes reload")
	detail := flat("Detail: open " + locked + ": permission denied")
	for _, verbose := range []bool{false, true} {
		t.Run(fmt.Sprintf("v=%t", verbose), func(t *testing.T) {
			args := viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096")
			if verbose {
				args = append(args, "-v")
			}
			_, stderr, err := runView(t, "", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
				s.commandsDir = dir
				return nil
			}}, args...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			got := flat(attentionOf(stderr))
			if !strings.HasPrefix(got, flat("── 2 need attention")) || !strings.Contains(got, invalid) || !strings.Contains(got, unreadable) ||
				strings.Contains(got, unreadable+" "+detail) != verbose {
				t.Errorf("needs attention:\n%s\nwant\n%s\n%s (Detail %q under -v only)", attentionOf(stderr), invalid, unreadable, detail)
			}
			if n, wantN := strings.Count(stderr, "Detail:"), map[bool]int{false: 0, true: 1}[verbose]; n != wantN {
				t.Errorf("%d Detail lines, want %d (the invalid recipe has none):\n%s", n, wantN, stderr)
			}
		})
	}
}
