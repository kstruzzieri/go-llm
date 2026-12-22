//go:build darwin || linux

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// nestedRepoFixture is a repository holding a populated gitlink ("sub") whose
// own config names a command, and marker, the file that command appends to
// when git runs it. The outer repository's config stays clean, so the
// filter-driver precheck passes.
func nestedRepoFixture(t *testing.T, attributes, configKey string) (repo, sub, marker string) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not available")
	}
	repo = gitContextTestRepo(t)
	gitContextTestCommit(t, repo, "a.txt", "hi\n", "initial")
	sub = filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	gitContextTestRun(t, sub, "-c", "init.defaultBranch=main", "init", "-q")
	gitContextTestCommit(t, sub, ".gitattributes", attributes, "attributes")
	gitContextTestCommit(t, sub, "f.txt", "one\n", "one")
	gitContextTestRun(t, repo, "add", "--", "sub")
	gitContextTestRun(t, repo, "commit", "-q", "-m", "gitlink")
	marker = filepath.Join(t.TempDir(), "ran")
	gitContextTestRun(t, sub, "config", configKey, `sh -c 'echo ran >> "`+marker+`"; cat "$@"' --`)
	return repo, sub, marker
}

// A populated gitlink is a second repository whose config the precheck never
// reads. Neither mention may start a git command inside it: not the status
// call plain diff uses to look for dirt (clean filters run there), and not
// the inline diff a user-level diff.submodule=diff asks for (textconv runs
// there). Both fixtures run their command on the unhardened argv.
func TestGitDiffMentionsNeverRunNestedRepositoryCommands(t *testing.T) {
	t.Run("clean filter of a dirty nested repository", func(t *testing.T) {
		repo, sub, marker := nestedRepoFixture(t, "f.txt filter=nested\n", "filter.nested.clean")
		// A stale stat with the size unchanged, as after unpacking an archive:
		// status must read the file through its filter to compare it.
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(filepath.Join(sub, "f.txt"), old, old); err != nil {
			t.Fatal(err)
		}
		for _, prompt := range []string{"Review @diff", "Review @staged"} {
			if _, err := expandMentions(t.Context(), io.Discard, newMentionTestSession(t, repo), prompt); err != nil {
				t.Fatalf("expandMentions(%q): %v", prompt, err)
			}
		}
		if data, err := os.ReadFile(marker); err == nil {
			t.Fatalf("a mention ran the nested repository's clean filter %d time(s)", strings.Count(string(data), "ran"))
		}
	})

	t.Run("textconv of a nested repository under diff.submodule=diff", func(t *testing.T) {
		global := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(global, []byte("[diff]\n\tsubmodule = diff\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		repo, sub, marker := nestedRepoFixture(t, "f.txt diff=nested\n", "diff.nested.textconv")
		// Move the nested HEAD: unstaged for @diff, then staged for @staged.
		gitContextTestCommit(t, sub, "f.txt", "two\n", "two")
		sess := newMentionTestSession(t, repo)
		for _, step := range []struct{ prompt, stage string }{
			{"Review @diff", ""},
			{"Review @staged", "sub"},
		} {
			if step.stage != "" {
				gitContextTestRun(t, repo, "add", "--", step.stage)
			}
			exp, err := expandMentions(t.Context(), io.Discard, sess, step.prompt)
			if err != nil {
				t.Fatalf("expandMentions(%q): %v", step.prompt, err)
			}
			// The moved commit is still reported, in git's short form.
			if !strings.Contains(exp.Prompt, "diff --git a/sub b/sub") || !strings.Contains(exp.Prompt, "+Subproject commit ") {
				t.Errorf("%s dropped the moved submodule commit:\n%s", step.prompt, exp.Prompt)
			}
			if strings.Contains(exp.Prompt, "f.txt") {
				t.Errorf("%s rendered the nested repository's own diff:\n%s", step.prompt, exp.Prompt)
			}
		}
		if data, err := os.ReadFile(marker); err == nil {
			t.Fatalf("a mention ran the nested repository's textconv %d time(s)", strings.Count(string(data), "ran"))
		}
	})
}

// A mention reads: a stat-only mismatch must not make git rewrite the index
// (and take index.lock under the user's own git commands).
func TestGitDiffMentionLeavesIndexUntouched(t *testing.T) {
	repo := gitContextTestRepo(t)
	gitContextTestCommit(t, repo, "a.txt", "one\n", "initial")
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(repo, "a.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	index := func() [sha256.Size]byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(data)
	}
	before := index()
	exp, err := expandMentions(t.Context(), io.Discard, newMentionTestSession(t, repo), "Review @diff")
	if err != nil {
		t.Fatalf("expandMentions: %v", err)
	}
	if !strings.Contains(exp.Prompt, "(no unstaged changes)") {
		t.Errorf("a stat-only mismatch was rendered as a change:\n%s", exp.Prompt)
	}
	if index() != before {
		t.Error("@diff rewrote .git/index")
	}
}

// A failed git or gh step is named in golem's words. The tool's own output
// and the launcher's error text never reach the line the REPL prints (#917).
func TestMentionFailuresNeverShowToolOutput(t *testing.T) {
	const leak = "SYNTHETIC_TOOL_STDERR_945"
	line := func(err error) string {
		return describeFailure(err).line("inline mention could not be expanded")
	}

	t.Run("git exits with its own message", func(t *testing.T) {
		// argv[5] is --version for the old-git question, after the host
		// prefix; fakeGitOnPath answers the host-git probe's argv[1] itself.
		fakeGitOnPath(t, `if [ "$5" = "--version" ]; then echo 'git version 2.56.0'; exit 0; fi`+"\n"+
			"printf '"+leak+"\\n' >&2\nexit 128\n")
		_, err := expandMentions(t.Context(), io.Discard, newMentionTestSession(t, fakeGitRoot(t)), "Review @diff")
		want := "@diff failed: git rev-parse --show-toplevel did not succeed; run it in the workspace to see why"
		if got := line(err); got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
		if err == nil || strings.Contains(err.Error(), leak) {
			t.Errorf("error carries git's stderr: %v", err)
		}
	})

	t.Run("git older than the lazy-fetch floor is named", func(t *testing.T) {
		fakeGitOnPath(t, `if [ "$5" = "--version" ]; then echo 'git version 2.44.0'; exit 0; fi`+"\n"+
			"printf 'unknown option: --no-lazy-fetch\\n' >&2\nexit 129\n")
		_, err := expandMentions(t.Context(), io.Discard, newMentionTestSession(t, fakeGitRoot(t)), "Review @staged")
		if got, want := line(err), "@staged failed: Git 2.44 is older than 2.45"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})

	gh := func(run func(context.Context, ...string) ([]byte, bool, error)) error {
		sess := newMentionTestSession(t, t.TempDir())
		sess.mentionRunGH = run
		_, err := expandMentions(t.Context(), io.Discard, sess, "Review @pr:12")
		return err
	}
	for _, tc := range []struct {
		name string
		run  func(context.Context, ...string) ([]byte, bool, error)
		want string
	}{
		{
			name: "gh exits with its own message",
			run: func(context.Context, ...string) ([]byte, bool, error) {
				return nil, false, errors.New("gh pr view failed: " + leak)
			},
			want: "@pr:12 failed: gh pr view 12 did not succeed; run it in the workspace to see why",
		},
		{
			name: "gh diff fails after the metadata loads",
			run: func(_ context.Context, args ...string) ([]byte, bool, error) {
				if args[1] == "view" {
					return []byte(`{"title":"t"}`), false, nil
				}
				return nil, false, errors.New("gh pr diff failed: " + leak)
			},
			want: "@pr:12 failed: gh pr diff 12 did not succeed; run it in the workspace to see why",
		},
		{
			name: "gh is not installed",
			run: func(context.Context, ...string) ([]byte, bool, error) {
				return nil, false, &exec.Error{Name: "gh", Err: exec.ErrNotFound}
			},
			want: "@pr:12 failed: gh is unavailable",
		},
		{
			name: "gh inside the workspace",
			run: func(context.Context, ...string) ([]byte, bool, error) {
				return nil, false, errGHInsideWorkspace
			},
			want: "@pr:12 refused: the gh executable is inside the workspace",
		},
		{
			name: "metadata cut at the cap is not called malformed",
			run: func(context.Context, ...string) ([]byte, bool, error) {
				return []byte(`{"title":"t","body":"` + leak), true, nil
			},
			want: "@pr:12 failed: PR metadata exceeds 524288 bytes",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := gh(tc.run)
			if got := line(err); got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
			if err == nil || strings.Contains(err.Error(), leak) {
				t.Errorf("error carries gh's output: %v", err)
			}
		})
	}

	t.Run("an expired gh deadline is an interruption, not a gh failure", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		sess := newMentionTestSession(t, t.TempDir())
		sess.mentionRunGH = func(ctx context.Context, _ ...string) ([]byte, bool, error) {
			<-ctx.Done()
			return nil, false, ctx.Err()
		}
		_, err := expandMentions(ctx, io.Discard, sess, "Review @pr:12")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the deadline in its chain", err)
		}
	})
}

// syntheticKey is a private key block of n body lines, none of them real.
func syntheticKey(n int) string {
	var b strings.Builder
	b.WriteString("-----BEGIN PRIVATE KEY-----\n")
	for i := 0; i < n; i++ {
		b.WriteString("MIIBsyntheticKeyBodyLine0123456789abcdef\n")
	}
	b.WriteString("-----END PRIVATE KEY-----\n")
	return b.String()
}

// A producer that stops at the cap leaves a half-read tail. The scanner
// recognizes only a whole key, so a key cut there would reach the prompt in
// the clear: the tail is dropped instead, and the cut is always announced.
func TestMentionSecretsCrossingACutNeverReachThePrompt(t *testing.T) {
	const keyBody = "syntheticKeyBody"
	// The cap lands inside the key: after its BEGIN line, before its END line.
	limits := mentionLimits{perItemBytes: 400, totalBytes: 4000}
	checkCut := func(t *testing.T, exp mentionExpansion, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("expandMentions: %v", err)
		}
		if strings.Contains(exp.Prompt, keyBody) || strings.Contains(exp.Prompt, "-----BEGIN") {
			t.Errorf("a key cut at the cap reached the prompt:\n%s", exp.Prompt)
		}
		if !strings.Contains(exp.Prompt, "+filler\n") || !strings.Contains(exp.Prompt, mentionProducerCutLine) {
			t.Errorf("want the lines before the key kept and the cut announced:\n%s", exp.Prompt)
		}
	}

	t.Run("git diff output", func(t *testing.T) {
		repo := gitContextTestRepo(t)
		gitContextTestCommit(t, repo, "a.txt", "hi\n", "initial")
		if err := os.WriteFile(filepath.Join(repo, "keys.txt"), []byte("filler\n"+syntheticKey(40)), 0o600); err != nil {
			t.Fatal(err)
		}
		gitContextTestRun(t, repo, "add", "--", "keys.txt")
		exp, err := expandMentionsWithLimits(t.Context(), io.Discard, newMentionTestSession(t, repo), "Review @staged", limits)
		checkCut(t, exp, err)
	})

	keyDiff := "diff --git a/keys.txt b/keys.txt\n--- /dev/null\n+++ b/keys.txt\n@@ -0,0 +1,43 @@\n+filler\n+" +
		strings.ReplaceAll(strings.TrimSuffix(syntheticKey(40), "\n"), "\n", "\n+") + "\n"

	t.Run("gh pr diff output", func(t *testing.T) {
		if _, err := os.Stat("/bin/sh"); err != nil {
			t.Skip("/bin/sh not available")
		}
		// A gh outside the workspace, found on PATH as the real one is: this
		// is runGHCommand's own launch, cap and argv, not the test seam.
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "pr.diff"), []byte(keyDiff), 0o600); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\n" +
			`[ "$1" = pr ] && [ "$3" = 7 ] || exit 2` + "\n" +
			`if [ "$2" = view ]; then printf '%s\n' '{"number":7,"title":"keys"}'; exit 0; fi` + "\n" +
			`[ "$2" = diff ] && [ "$#" = 3 ] || exit 2` + "\n" +
			`cat "` + filepath.Join(bin, "pr.diff") + `"` + "\n"
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		exp, err := expandMentionsWithLimits(t.Context(), io.Discard, newMentionTestSession(t, root), "Review @pr:7", limits)
		checkCut(t, exp, err)
		if exp.ForeignExposure != "mention:pr" || !strings.Contains(exp.Prompt, "PR #7: keys") {
			t.Errorf("the fake gh's pull request was not rendered: exposure %q\n%s", exp.ForeignExposure, exp.Prompt)
		}
	})

	// A withheld credential section shrinks to one line, so text far past the
	// cap moves back under it: reading a margin past the cap would not help.
	t.Run("a withheld section in front of the cut", func(t *testing.T) {
		env := "diff --git a/.env b/.env\n--- a/.env\n+++ b/.env\n@@ -1 +1,200 @@\n" + strings.Repeat("+PADDING=0123456789\n", 200)
		whole := env + keyDiff
		cut := strings.Index(whole, keyBody) + 100 // inside the key
		sess := newMentionTestSession(t, t.TempDir())
		sess.mentionRunGH = func(_ context.Context, args ...string) ([]byte, bool, error) {
			if args[1] == "view" {
				return []byte(`{"title":"t"}`), false, nil
			}
			return []byte(whole[:cut]), true, nil
		}
		exp, err := expandMentions(t.Context(), io.Discard, sess, "Review @pr:7")
		checkCut(t, exp, err)
		if !strings.Contains(exp.Prompt, mentionWithheldDiffLine) || strings.Contains(exp.Prompt, "PADDING") {
			t.Errorf("the credential section was not withheld:\n%s", exp.Prompt)
		}
	})

	t.Run("pull request description", func(t *testing.T) {
		// The description is cut at 4 KiB after it is screened; the key
		// starts just before that mark and is whole when the scanner sees it.
		body, err := json.Marshal(strings.Repeat("x", 4000) + "\n" + syntheticKey(40))
		if err != nil {
			t.Fatal(err)
		}
		var notice strings.Builder
		sess := newMentionTestSession(t, t.TempDir())
		sess.mentionRunGH = func(_ context.Context, args ...string) ([]byte, bool, error) {
			if args[1] == "view" {
				return []byte(`{"title":"t","body":` + string(body) + `}`), false, nil
			}
			return nil, false, nil
		}
		exp, err := expandMentions(t.Context(), &notice, sess, "Review @pr:7")
		if err != nil {
			t.Fatalf("expandMentions: %v", err)
		}
		if strings.Contains(exp.Prompt, keyBody) || !strings.Contains(exp.Prompt, "[REDACTED_SECRET]") {
			t.Errorf("a key crossing the description's cut was not redacted whole:\n%s", exp.Prompt)
		}
		if exp.RedactedSpans != 1 || !strings.Contains(notice.String(), "mentions: redacted 1 secret span") {
			t.Errorf("spans = %d, notice = %q, want the description's redaction counted once", exp.RedactedSpans, notice.String())
		}
	})
}

// The launch itself, not the seam: with no gh on PATH the line says so.
func TestPRMentionWithoutGHIsNamed(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = expandMentions(t.Context(), io.Discard, newMentionTestSession(t, root), "Review @pr:12")
	if got, want := describeFailure(err).line("inline mention could not be expanded"), "@pr:12 failed: gh is unavailable"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
}

// Only content filters and includes stop a mention. Ordinary local settings,
// such as the core.hooksPath docs/local-ci.md asks contributors to set, do not.
func TestGitDiffMentionAcceptsOrdinaryLocalConfig(t *testing.T) {
	for _, kv := range [][2]string{
		{"core.hooksPath", ".githooks"}, {"core.sshCommand", "ssh -i key"},
		{"credential.helper", "store"}, {"core.editor", "vi"}, {"core.fsmonitor", "true"},
		{"diff.srcPrefix", "old:"},
	} {
		t.Run(kv[0], func(t *testing.T) {
			repo := gitContextTestRepo(t)
			gitContextTestCommit(t, repo, "a.txt", "one\n", "initial")
			gitContextTestCommit(t, repo, ".netrc", "machine x password one\n", "netrc")
			gitContextTestRun(t, repo, "config", "--local", kv[0], kv[1])
			if kv[0] == "diff.srcPrefix" { // both sides respelled: no a/ or b/ header is left
				gitContextTestRun(t, repo, "config", "--local", "diff.dstPrefix", "new:")
			}
			for name, content := range map[string]string{"a.txt": "two\n", ".netrc": "machine x password hunter2\n"} {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			exp, err := expandMentions(t.Context(), io.Discard, newMentionTestSession(t, repo), "Review @diff")
			if err != nil {
				t.Fatalf("expandMentions: %v", err)
			}
			if !strings.Contains(exp.Prompt, "+two") || strings.Contains(exp.Prompt, "hunter2") {
				t.Errorf("unexpected @diff prompt:\n%s", exp.Prompt)
			}
		})
	}
}
