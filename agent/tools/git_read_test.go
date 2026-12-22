package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/hostgit"
)

func initGitReadTestRepo(t *testing.T) (string, *Workspace) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, root, "-c", "init.defaultBranch=main", "init", "-q")
	runGitFixture(t, root, "config", "user.name", "Test User")
	runGitFixture(t, root, "config", "user.email", "test@example.com")
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, ws
}

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	devNull := "/dev/null"
	if runtime.GOOS == "windows" {
		devNull = "NUL"
	}
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + devNull,
		"LC_ALL=C",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func commitGitFixtureFile(t *testing.T, root, rel, content, msg string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, root, "add", "--", rel)
	runGitFixture(t, root, "commit", "-q", "-m", msg)
}

func TestGitStatusFiltersCredentialsAndScopesWorkspace(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "app.go", "package app\n", "init")
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n// mod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env.example"), []byte("API_KEY=placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ssh", "id_rsa"), []byte("dummy\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := NewGitStatus(ws).Invoke(context.Background(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("Invoke error: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Content)
	}
	if !strings.Contains(res.Content, "## main") || !strings.Contains(res.Content, " M app.go") {
		t.Fatalf("missing expected branch/file status:\n%s", res.Content)
	}
	if !strings.Contains(res.Content, ".env.example") {
		t.Fatalf("expected .env.example template to stay visible:\n%s", res.Content)
	}
	if strings.Contains(res.Content, "?? .env\n") || strings.Contains(res.Content, ".ssh") || strings.Contains(res.Content, "id_rsa") {
		t.Fatalf("credential path leaked in git_status:\n%s", res.Content)
	}
	if !strings.Contains(res.Content, "[2 credential paths withheld]") {
		t.Fatalf("expected withheld summary:\n%s", res.Content)
	}
}

func TestGitDiffModesScreeningAndFlagInjectionRefusal(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "main.go", "package main\n", "init")
	commitGitFixtureFile(t, root, ".env", "OLD=1\n", "add env")

	syntheticToken := "sk-" + "diff1234567890abcdef123456"
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n// token="+syntheticToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("NEW=SUPER_SENSITIVE_VALUE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	diffTool := NewGitDiff(ws)

	t.Run("unstaged strips credential section and redacts secrets", func(t *testing.T) {
		res, err := diffTool.Invoke(context.Background(), json.RawMessage(`{}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = (%+v, %v)", res, err)
		}
		if strings.Contains(res.Content, "SUPER_SENSITIVE_VALUE") {
			t.Fatalf(".env diff content leaked:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "[withheld: diff for credential path]") {
			t.Fatalf("expected withheld notice:\n%s", res.Content)
		}
		if strings.Contains(res.Content, syntheticToken) {
			t.Fatalf("synthetic token leaked:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "[REDACTED_SECRET]") {
			t.Fatalf("expected secret redaction:\n%s", res.Content)
		}
	})

	t.Run("stat_only withholds credential path lines", func(t *testing.T) {
		res, err := diffTool.Invoke(context.Background(), json.RawMessage(`{"stat_only":true}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = (%+v, %v)", res, err)
		}
		if strings.Contains(res.Content, ".env") {
			t.Fatalf(".env leaked in --stat:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "main.go") || !strings.Contains(res.Content, "[1 credential path withheld]") {
			t.Fatalf("unexpected stat output:\n%s", res.Content)
		}
	})

	t.Run("staged diff and base/ref diff", func(t *testing.T) {
		runGitFixture(t, root, "add", "main.go")
		res, err := diffTool.Invoke(context.Background(), json.RawMessage(`{"staged":true,"paths":["main.go"]}`))
		if err != nil || res.IsError {
			t.Fatalf("staged Invoke = (%+v, %v)", res, err)
		}
		if !strings.Contains(res.Content, "diff --git a/main.go b/main.go") || strings.Contains(res.Content, syntheticToken) {
			t.Fatalf("unexpected staged diff:\n%s", res.Content)
		}

		runGitFixture(t, root, "commit", "-q", "-m", "second")
		res, err = diffTool.Invoke(context.Background(), json.RawMessage(`{"base":"HEAD~1","ref":"HEAD","paths":["main.go"]}`))
		if err != nil || res.IsError {
			t.Fatalf("base/ref Invoke = (%+v, %v)", res, err)
		}
		if !strings.Contains(res.Content, "diff --git a/main.go b/main.go") {
			t.Fatalf("unexpected base/ref diff:\n%s", res.Content)
		}
	})

	t.Run("rejects flag injection, pathspec magic, escapes, and credential paths", func(t *testing.T) {
		badArgs := []string{
			`{"base":"--output=/tmp/pwn"}`,
			`{"base":"HEAD","ref":"--stat"}`,
			`{"base":"HEAD~1..HEAD"}`,
			`{"base":"HEAD:.env"}`,
			`{"ref":"HEAD"}`,
			`{"staged":true,"base":"HEAD~1","ref":"HEAD"}`,
			`{"paths":["--output=/tmp/pwn"]}`,
			`{"paths":[":(top)main.go"]}`,
			`{"paths":["./:(top)main.go"]}`,
			`{"paths":["a/../:(glob)**/.env"]}`,
			`{"paths":["./-u"]}`,
			`{"paths":["../outside.go"]}`,
			`{"paths":["/etc/passwd"]}`,
			`{"paths":[".env"]}`,
			`{"paths":[".ssh/id_rsa"]}`,
			`{"unknown_flag":true}`,
		}
		for _, raw := range badArgs {
			res, err := diffTool.Invoke(context.Background(), json.RawMessage(raw))
			if err != nil {
				t.Fatalf("args %s returned Go error %v, want ToolResult{IsError:true}", raw, err)
			}
			if !res.IsError {
				t.Errorf("args %s succeeded unexpectedly: %s", raw, res.Content)
			}
		}
	})
}

func TestGitDiffLeavesIndexUntouchedAndCapsAt64KiB(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "big.txt", "start\n", "init")

	// Stale stat cache must not rewrite .git/index.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, "big.txt"), old, old); err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(root, ".git", "index")
	beforeBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeHash := sha256.Sum256(beforeBytes)

	res, err := NewGitDiff(ws).Invoke(context.Background(), json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("Invoke = (%+v, %v)", res, err)
	}
	if res.Content != "(no unstaged changes)" {
		t.Fatalf("content = %q, want (no unstaged changes)", res.Content)
	}
	afterBytes, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(afterBytes) != beforeHash {
		t.Fatal("git_diff modified .git/index")
	}

	// Write a >80 KiB diff containing a synthetic PEM key straddling the 64 KiB boundary.
	var payload strings.Builder
	for i := 0; i < 1600; i++ {
		payload.WriteString("0123456789abcdef0123456789abcdef0123456789\n")
	}
	payload.WriteString("-----BEGIN PRIVATE KEY-----\n")
	for i := 0; i < 60; i++ {
		payload.WriteString("MIIBsyntheticKeyBodyLine0123456789abcdef\n")
	}
	payload.WriteString("-----END PRIVATE KEY-----\n")
	if err := os.WriteFile(filepath.Join(root, "big.txt"), []byte(payload.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err = NewGitDiff(ws).Invoke(context.Background(), json.RawMessage(`{}`))
	if err != nil || res.IsError {
		t.Fatalf("large Invoke = (%+v, %v)", res, err)
	}
	if !res.Truncated {
		t.Fatal("expected Truncated=true on >64 KiB diff")
	}
	if len(res.Content) > gitToolMaxBytes {
		t.Fatalf("len(Content) = %d, want <= %d", len(res.Content), gitToolMaxBytes)
	}
	if !strings.Contains(res.Content, "[truncated at 65536 bytes]") {
		t.Fatalf("missing truncation disclosure:\n%s", res.Content[max(0, len(res.Content)-200):])
	}
	if strings.Contains(res.Content, "MIIBsyntheticKeyBody") {
		t.Fatal("synthetic PEM private key leaked across truncation boundary")
	}
}

func TestGitLogModesValidationAndUnbornRepo(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	logTool := NewGitLog(ws)

	// Unborn repo returns clean message.
	res, err := logTool.Invoke(context.Background(), json.RawMessage(`{}`))
	if err != nil || res.IsError || res.Content != "(no commits yet)" {
		t.Fatalf("unborn git_log = (%+v, %v), want (no commits yet)", res, err)
	}

	syntheticToken := "ghp_" + "1234567890abcdef1234567890"
	commitGitFixtureFile(t, root, "a.go", "package a\n", "first commit with "+syntheticToken)
	commitGitFixtureFile(t, root, ".env", "SECRET=1\n", "env commit")
	commitGitFixtureFile(t, root, "b.go", "package b\n", "second commit")

	// Literal pathspecs ensure glob metacharacters cannot probe credential history.
	res, err = logTool.Invoke(context.Background(), json.RawMessage(`{"paths":[".e[n]v"]}`))
	if err != nil || res.IsError {
		t.Fatalf("literal glob log = (%+v, %v)", res, err)
	}
	if strings.Contains(res.Content, "env commit") {
		t.Fatalf("glob wildcard probed .env commit history:\n%s", res.Content)
	}

	res, err = logTool.Invoke(context.Background(), json.RawMessage(`{"limit":1,"format":"oneline"}`))
	if err != nil || res.IsError {
		t.Fatalf("oneline = (%+v, %v)", res, err)
	}
	if !strings.Contains(res.Content, "second commit") || strings.Contains(res.Content, "first commit") {
		t.Fatalf("unexpected limit=1 output:\n%s", res.Content)
	}

	res, err = logTool.Invoke(context.Background(), json.RawMessage(`{"limit":5,"format":"medium"}`))
	if err != nil || res.IsError {
		t.Fatalf("medium = (%+v, %v)", res, err)
	}
	if strings.Contains(res.Content, syntheticToken) {
		t.Fatalf("synthetic token in commit message leaked:\n%s", res.Content)
	}
	if !strings.Contains(res.Content, "[REDACTED_SECRET]") {
		t.Fatalf("expected secret redaction in commit message:\n%s", res.Content)
	}

	for _, bad := range []string{
		`{"format":"%x00--exec"}`,
		`{"limit":101}`,
		`{"limit":-1}`,
		`{"ref":"--all"}`,
		`{"ref":"HEAD~1..HEAD"}`,
		`{"paths":[".env"]}`,
	} {
		res, err := logTool.Invoke(context.Background(), json.RawMessage(bad))
		if err != nil || !res.IsError {
			t.Errorf("bad args %s = (%+v, %v), want IsError=true", bad, res, err)
		}
	}
}

func TestGitShowRefusesBlobsTreesRangesAndScreensCredentials(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	syntheticToken := "sk-" + "show1234567890abcdef123456"
	commitGitFixtureFile(t, root, "code.go", "package code\n// "+syntheticToken+"\n", "add code")
	commitGitFixtureFile(t, root, ".env", "DB_PASS=TOP_SECRET_ENV_VALUE\n", "add env")
	runGitFixture(t, root, "tag", "-a", "v1.0.0", "-m", "release v1")

	envBlobOID := strings.TrimSpace(runGitFixture(t, root, "rev-parse", "HEAD:.env"))
	treeOID := strings.TrimSpace(runGitFixture(t, root, "rev-parse", "HEAD^{tree}"))
	runGitFixture(t, root, "tag", "-a", "blob-tag", envBlobOID, "-m", "tag to blob")

	showTool := NewGitShow(ws)

	t.Run("commit patch withholds credential diff section", func(t *testing.T) {
		res, err := showTool.Invoke(context.Background(), json.RawMessage(`{"ref":"HEAD"}`))
		if err != nil || res.IsError {
			t.Fatalf("HEAD show = (%+v, %v)", res, err)
		}
		if strings.Contains(res.Content, "TOP_SECRET_ENV_VALUE") {
			t.Fatalf("committed .env content leaked:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "[withheld: diff for credential path]") {
			t.Fatalf("expected withheld diff notice:\n%s", res.Content)
		}
	})

	t.Run("commit patch redacts secrets in non-credential file", func(t *testing.T) {
		res, err := showTool.Invoke(context.Background(), json.RawMessage(`{"ref":"HEAD~1"}`))
		if err != nil || res.IsError {
			t.Fatalf("HEAD~1 show = (%+v, %v)", res, err)
		}
		if strings.Contains(res.Content, syntheticToken) {
			t.Fatalf("synthetic token leaked:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "[REDACTED_SECRET]") {
			t.Fatalf("expected redaction:\n%s", res.Content)
		}
	})

	t.Run("annotated commit tag works", func(t *testing.T) {
		res, err := showTool.Invoke(context.Background(), json.RawMessage(`{"ref":"v1.0.0","stat_only":true}`))
		if err != nil || res.IsError {
			t.Fatalf("v1.0.0 show = (%+v, %v)", res, err)
		}
		if strings.Contains(res.Content, ".env") {
			t.Fatalf(".env leaked in tag stat_only:\n%s", res.Content)
		}
		if !strings.Contains(res.Content, "release v1") {
			t.Fatalf("expected tag message:\n%s", res.Content)
		}
	})

	t.Run("refuses blobs, trees, tag-to-blob, ranges, and flag injection", func(t *testing.T) {
		badArgs := []string{
			`{}`,
			`{"ref":"--stat"}`,
			`{"ref":"HEAD~1..HEAD"}`,
			`{"ref":"HEAD:.env"}`,
			`{"ref":"` + envBlobOID + `"}`,
			`{"ref":"` + treeOID + `"}`,
			`{"ref":"blob-tag"}`,
			`{"ref":"HEAD","paths":[".env"]}`,
			`{"ref":"HEAD","paths":[":(top)code.go"]}`,
		}
		for _, raw := range badArgs {
			res, err := showTool.Invoke(context.Background(), json.RawMessage(raw))
			if err != nil {
				t.Fatalf("args %s returned Go error %v, want ToolResult{IsError:true}", raw, err)
			}
			if !res.IsError {
				t.Errorf("args %s succeeded unexpectedly:\n%s", raw, res.Content)
			}
		}
	})
}

func TestGitToolsRefuseRestrictedLocalConfig(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "a.go", "package a\n", "init")
	syntheticToken := "sk-" + "cfgsecret1234567890abcdef"
	runGitFixture(t, root, "config", "--local", "credential.https://user:"+syntheticToken+"@example.invalid.helper", "!echo pwned")

	for _, tool := range NewGitReadTools(ws) {
		raw := json.RawMessage(`{}`)
		if tool.Spec().Name == "git_show" {
			raw = json.RawMessage(`{"ref":"HEAD"}`)
		}
		res, err := tool.Invoke(context.Background(), raw)
		if err != nil {
			t.Fatalf("%s returned Go error %v, want ToolResult{IsError:true}", tool.Spec().Name, err)
		}
		if !res.IsError || !strings.Contains(res.Content, "restricted key credential.<redacted>.helper") {
			t.Errorf("%s = %+v, want redacted restricted key refusal", tool.Spec().Name, res)
		}
		if strings.Contains(res.Content, syntheticToken) {
			t.Errorf("%s leaked credential subsection token: %s", tool.Spec().Name, res.Content)
		}
	}
}

func TestGitToolsNonRepoReturnsCleanError(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range NewGitReadTools(ws) {
		raw := json.RawMessage(`{}`)
		if tool.Spec().Name == "git_show" {
			raw = json.RawMessage(`{"ref":"HEAD"}`)
		}
		res, err := tool.Invoke(context.Background(), raw)
		if err != nil {
			t.Fatalf("%s returned Go error %v", tool.Spec().Name, err)
		}
		if !res.IsError || !strings.Contains(res.Content, "not a git repository") {
			t.Errorf("%s = %+v, want not a git repository", tool.Spec().Name, res)
		}
	}
}

func invokeGitTool(t *testing.T, tool agent.Tool, raw string) string {
	t.Helper()
	res, err := tool.Invoke(context.Background(), json.RawMessage(raw))
	if err != nil || res.IsError {
		t.Fatalf("%s %s = (%+v, %v)", tool.Spec().Name, raw, res, err)
	}
	return res.Content
}

// A path one git tool prints must name the same file when it is passed back,
// or to read_file: a workspace below the repository root is the case that
// tells workspace-relative from repository-relative.
func TestGitReadToolsNamePathsFromTheWorkspace(t *testing.T) {
	root, _ := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "svc/app.go", "package svc\n", "init")
	if err := os.WriteFile(filepath.Join(root, "svc", "app.go"), []byte("package svc\n// edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := NewWorkspace(filepath.Join(root, "svc"))
	if err != nil {
		t.Fatal(err)
	}
	if got := invokeGitTool(t, NewGitStatus(ws), `{}`); !strings.Contains(got, "\n M app.go\n") {
		t.Errorf("git_status did not name app.go from the workspace:\n%s", got)
	}
	for _, raw := range []string{`{}`, `{"stat_only":true}`, `{"paths":["app.go"]}`} {
		got := invokeGitTool(t, NewGitDiff(ws), raw)
		if !strings.Contains(got, "app.go") || strings.Contains(got, "svc/app.go") {
			t.Errorf("git_diff %s did not name app.go from the workspace:\n%s", raw, got)
		}
	}
	if got := invokeGitTool(t, NewGitShow(ws), `{"ref":"HEAD"}`); !strings.Contains(got, "diff --git a/app.go b/app.go") {
		t.Errorf("git_show did not name app.go from the workspace:\n%s", got)
	}
}

func TestGitLogAndShowKeepMergeAndEmptyCommits(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	commitGitFixtureFile(t, root, "a.go", "package a\n", "init")
	runGitFixture(t, root, "checkout", "-q", "-b", "feat")
	commitGitFixtureFile(t, root, "b.go", "package a\n", "feature work")
	runGitFixture(t, root, "checkout", "-q", "main")
	runGitFixture(t, root, "merge", "-q", "--no-ff", "-m", "merge feature", "feat")
	runGitFixture(t, root, "commit", "-q", "--allow-empty", "-m", "empty commit")
	for _, raw := range []string{`{}`, `{"paths":["."]}`, `{"ref":"HEAD"}`} {
		got := invokeGitTool(t, NewGitLog(ws), raw)
		for _, subject := range []string{"empty commit", "merge feature", "feature work", "init"} {
			if !strings.Contains(got, subject) {
				t.Errorf("git_log %s lost %q:\n%s", raw, subject, got)
			}
		}
	}
	if got := invokeGitTool(t, NewGitLog(ws), `{"paths":["b.go"]}`); strings.Contains(got, "init") {
		t.Errorf("git_log ignored its path filter:\n%s", got)
	}

	if err := os.Mkdir(filepath.Join(root, "svc"), 0o700); err != nil {
		t.Fatal(err)
	}
	below, err := NewWorkspace(filepath.Join(root, "svc"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ws         *Workspace
		raw        string
		want, deny string
	}{
		{ws, `{"ref":"HEAD"}`, "empty commit", "diff --git"},
		{ws, `{"ref":"HEAD~1","stat_only":true}`, "merge feature", ""},
		{ws, `{"ref":"HEAD~1","stat_only":true}`, "b.go", ""},
		{ws, `{"ref":"feat","paths":["a.go"]}`, "feature work", "b.go"},
		{below, `{"ref":"feat"}`, "feature work", "b.go"},
	} {
		got := invokeGitTool(t, NewGitShow(tc.ws), tc.raw)
		if !strings.Contains(got, tc.want) || tc.deny != "" && strings.Contains(got, tc.deny) {
			t.Errorf("git_show %s = %q, want %q and not %q", tc.raw, got, tc.want, tc.deny)
		}
	}
}

// A merge prints one marker column per parent, so a line removed from both
// starts "--".
func TestGitReadToolsScreenMergeDiffs(t *testing.T) {
	root, ws := initGitReadTestRepo(t)
	secret := "Xk9" + "vQ2mL7pR4tW8zN3b"
	keyed := "API_KEY=" + secret + "Q\n"
	commitGitFixtureFile(t, root, "c.txt", "base\n"+keyed+"end\n", "init")
	runGitFixture(t, root, "checkout", "-q", "-b", "feat")
	commitGitFixtureFile(t, root, "c.txt", "base\n"+keyed+"feat\n", "feat")
	runGitFixture(t, root, "checkout", "-q", "main")
	commitGitFixtureFile(t, root, "c.txt", "base\n"+keyed+"main\n", "main")
	merge := exec.Command("git", "-C", root, "merge", "feat")
	merge.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	if out, err := merge.CombinedOutput(); err == nil {
		t.Fatalf("fixture merge did not conflict:\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(root, "c.txt"), []byte("base\nresolved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(name, got string) {
		t.Helper()
		if !strings.Contains(got, "diff --cc c.txt") || !strings.Contains(got, "[REDACTED_SECRET]") || strings.Contains(got, secret) {
			t.Errorf("%s did not redact the combined diff:\n%s", name, got)
		}
	}
	check("git_diff", invokeGitTool(t, NewGitDiff(ws), `{}`))
	runGitFixture(t, root, "add", "c.txt")
	runGitFixture(t, root, "commit", "-q", "-m", "merge")
	check("git_show", invokeGitTool(t, NewGitShow(ws), `{"ref":"HEAD"}`))
}

// The credential-path screen reads patch headers, so repository config must
// not be able to respell them.
func TestGitReadToolsPinPatchHeaders(t *testing.T) {
	for _, cfg := range [][][2]string{
		{{"diff.srcPrefix", "old:"}, {"diff.dstPrefix", "new:"}},
		{{"diff.noprefix", "true"}},
		{{"diff.mnemonicPrefix", "true"}},
		{{"color.ui", "always"}, {"color.status", "always"}, {"color.diff", "always"}},
	} {
		t.Run(cfg[0][0], func(t *testing.T) {
			root, ws := initGitReadTestRepo(t)
			commitGitFixtureFile(t, root, ".netrc", "machine x password one\n", "init")
			for _, kv := range cfg {
				runGitFixture(t, root, "config", "--local", kv[0], kv[1])
			}
			commitGitFixtureFile(t, root, ".netrc", "machine x password hunter2\n", "second")
			if got := invokeGitTool(t, NewGitShow(ws), `{"ref":"HEAD"}`); strings.Contains(got, "hunter2") || !strings.Contains(got, "[withheld: diff for credential path]") {
				t.Errorf("git_show exposed a credential path:\n%s", got)
			}
			if err := os.WriteFile(filepath.Join(root, ".netrc"), []byte("machine x password hunter3\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := invokeGitTool(t, NewGitDiff(ws), `{}`); strings.Contains(got, "hunter3") || !strings.Contains(got, "[withheld: diff for credential path]") {
				t.Errorf("git_diff exposed a credential path:\n%s", got)
			}
			if got := invokeGitTool(t, NewGitStatus(ws), `{}`); strings.Contains(got, ".netrc") || strings.Contains(got, "\x1b") {
				t.Errorf("git_status exposed a credential path or color codes:\n%q", got)
			}
		})
	}
}

func TestGitToolsExplainDubiousOwnership(t *testing.T) {
	err := &hostgit.ExitError{Code: 128, Stderr: "fatal: detected dubious ownership in repository at '/synthetic'"}
	res, goErr := handleGitToolError(context.Background(), context.Background(), "git_status", err)
	if goErr != nil || !res.IsError || !strings.Contains(res.Content, "safe.directory") || strings.Contains(res.Content, "/synthetic") {
		t.Fatalf("handleGitToolError = (%+v, %v), want a safe.directory explanation without git's text", res, goErr)
	}
}
