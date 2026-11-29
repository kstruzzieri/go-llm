package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

// failFirst fails every write while fail is set.
type failFirst struct{ fail bool }

func (f *failFirst) Write(p []byte) (int, error) {
	if f.fail {
		return 0, errors.New("write failed")
	}
	return len(p), nil
}

func TestBlockSpacer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		spacer *blockSpacer
		blocks []string
		want   string
	}{
		{"blank block is skipped", &blockSpacer{}, []string{"a\n", "", "b\n"}, "a\n\nb\n"},
		{"first block has no leading blank", &blockSpacer{}, []string{"a\n"}, "a\n"},
		{"nil spacer never separates", nil, []string{"a\n", "b\n"}, "a\nb\n"},
		{"three blocks", &blockSpacer{}, []string{"a\n", "b\n", "c\n"}, "a\n\nb\n\nc\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			for _, b := range tc.blocks {
				if err := tc.spacer.writeBlock(&out, b); err != nil {
					t.Fatal(err)
				}
			}
			if out.String() != tc.want {
				t.Errorf("got %q, want %q", out.String(), tc.want)
			}
		})
	}

	t.Run("failed write is not counted", func(t *testing.T) {
		s := &blockSpacer{}
		if err := s.writeBlock(&failFirst{fail: true}, "a\n"); err == nil {
			t.Fatal("writeBlock on a failing writer returned nil")
		}
		if s.wrote {
			t.Fatal("a failed write set wrote")
		}
		var out strings.Builder
		_ = s.writeBlock(&out, "b\n")
		if out.String() != "b\n" {
			t.Errorf("block after a failed write = %q, want no separator", out.String())
		}
	})

	t.Run("separate", func(t *testing.T) {
		var out strings.Builder
		s := &blockSpacer{}
		s.separate(&out)
		_ = s.writeBlock(&out, "a\n")
		s.separate(&out)
		s.separate(&out)
		(*blockSpacer)(nil).separate(&out)
		if out.String() != "a\n\n" {
			t.Errorf("got %q, want one separator after the block", out.String())
		}
	})
}

// spacingConfig is a local-only config; it is the same shape the machine pins
// use, so a startup run succeeds against the mock.
func spacingConfig(t *testing.T) (cfg string, m *mock857) {
	t.Helper()
	m = newMock857(t, "agent-model")
	return cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`), m
}

// spacingEnv isolates the config and data dirs of an in-process run.
func spacingEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
}

// runSpacing runs golem in process and returns stdout, stderr and the error.
func runSpacing(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	in, out, errf := runTestFiles(t)
	err = run(args, in, out, errf)
	return readRunTestFile(t, out), readRunTestFile(t, errf), err
}

// remoteDeniedArgs starts a REPL run whose manifest holds an uncovered remote
// (admissionHarness's analysis role), so startup refuses after the section.
func remoteDeniedArgs(configPath, root string) []string {
	return []string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe",
		"-no-memory", "-no-rag", "-no-git-context", "-no-auto-index", "-no-session"}
}

func TestStartupTrustBlockThenModelServers(t *testing.T) {
	spacingEnv(t)
	configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
	writeTrustDocument(t, root, "guidance")
	_, stderr, err := runSpacing(t, remoteDeniedArgs(configPath, root)...)
	if err == nil {
		t.Fatalf("run succeeded:\n%s", stderr)
	}
	if !regexp.MustCompile(`approve with: /trust sha256:[0-9a-f]{64}\n\n── model servers`).MatchString(stderr) {
		t.Errorf("trust block does not run one blank line into the model servers rule:\n%q", stderr)
	}
	if strings.Contains(stderr, "\n\n\n") {
		t.Errorf("stderr holds two blank lines in a row:\n%q", stderr)
	}
}

func TestStartupNoTrustBlockNoLeadingBlank(t *testing.T) {
	spacingEnv(t)
	configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
	_, stderr, _ := runSpacing(t, admissionArgs(configPath, root)...)
	if !strings.HasPrefix(stderr, "── model servers") {
		t.Errorf("stderr does not start with the rule:\n%q", stderr)
	}
}

// An empty manifest writes nothing, so the next block gets exactly one blank
// line, not two.
func TestStartupEmptyManifestNoSeparator(t *testing.T) {
	var out strings.Builder
	spacer := &blockSpacer{}
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate: provider.NewDestinationGate(), Out: &out, Spacer: spacer,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := spacer.writeBlock(&out, "first\n"); err != nil {
		t.Fatal(err)
	}
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := spacer.writeBlock(&out, "next\n"); err != nil {
		t.Fatal(err)
	}
	if want := "first\n\nnext\n"; out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

func TestStartupAskingManifestWriteFailureStillFailsClosed(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate: provider.NewDestinationGate(), Edges: admEdges(t),
		Interactive: true, PromptYN: p.ask, Out: failWriter{}, Spacer: &blockSpacer{},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = adm.ensure(context.Background())
	if !errors.Is(err, errConsentNotShown) {
		t.Fatalf("ensure = %v, want an error wrapping errConsentNotShown", err)
	}
	if p.calls != 0 {
		t.Errorf("%d reads after the manifest failed to print, want 0", p.calls)
	}
}

func TestPostPublicationReceiptSpacing(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	digest := trustFixtureDigest(t, root)
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-no-session", "-trust-project-context", digest)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	approved := "project context approved: " + digest + "\n"
	end := strings.Index(stderr, approved)
	if end < 0 {
		t.Fatalf("no receipt line:\n%q", stderr)
	}
	start := strings.LastIndex(stderr[:end], "project context: ")
	receipt := stderr[start : end+len(approved)]
	if strings.Contains(receipt, "\n\n") {
		t.Errorf("receipt is not one block: %q", receipt)
	}
	if got := stderr[start-2 : start]; got != "\n\n" || stderr[start-3] == '\n' {
		t.Errorf("bytes before the receipt manifest = %q after %q, want exactly one blank line", got, stderr[start-3:start-2])
	}
	if !strings.HasSuffix(receipt, "\n"+approved) || !strings.Contains(receipt, "retained") {
		t.Errorf("receipt is not the re-rendered manifest then the approved line: %q", receipt)
	}
}

func TestHeadlessSpacingWithWarning(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	// A session store that cannot open puts "session disabled" in the batch.
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", data)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-p", "say done", "-trust-project-context", trustFixtureDigest(t, root))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	i := strings.Index(stderr, "workspace: ")
	if i < 3 || stderr[i-2:i] != "\n\n" || stderr[i-3] == '\n' {
		t.Fatalf("batch is not one blank line below the previous block:\n%q", stderr)
	}
	batch, _, _ := strings.Cut(stderr[i:], "\n\nproject context")
	if !strings.Contains(batch, "warning: ") {
		t.Fatalf("the batch carries no warning, so the test does not cover one:\n%q", batch)
	}
	if strings.Contains(batch, "\n\n") {
		t.Errorf("the batch is not one block:\n%q", batch)
	}
}

func TestFatalLineSeparatedFromLastBlock(t *testing.T) {
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	dir := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	errf, err := os.Create(filepath.Join(dir, "err"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errf.Close() }()
	exit := runGolemMainFiles(t, in, out, errf, nil, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe",
		"-no-session", "-no-memory", "-no-rag", "-base-url", "not a url")
	if exit == 0 {
		t.Fatal("exit 0 for a malformed -base-url")
	}
	b, err := os.ReadFile(errf.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`approve with: /trust sha256:[0-9a-f]{64}\n\ngolem: `).Match(b) {
		t.Errorf("fatal line is not one blank line below the trust block:\n%q", b)
	}
}

func TestTrustCommandUnspaced(t *testing.T) {
	spacingEnv(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	docs, err := loadProjectContextDocs(t.Context(), root, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	state := newProjectContextState(root, docs, false, nil)
	sess := &replSession{root: root, projectContext: &state, grants: newApprovalGrants()}
	var out strings.Builder
	handleTrust(t.Context(), &out, sess, []string{"/trust"})
	if want := projectContextManifest(docs, state.digest, nil, false); out.String() != want {
		t.Errorf("/trust wrote %q, want exactly the manifest %q", out.String(), want)
	}
}

func TestNoticeBatchIsOneBlock(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-no-session", "-no-project-context", "-p", "say done")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	i := strings.Index(stderr, "workspace: ")
	if !regexp.MustCompile(`[^\n]\n\z`).MatchString(stderr[:i-1]) && !strings.HasPrefix(stderr, "── model servers") {
		t.Fatalf("unexpected stderr:\n%q", stderr)
	}
	if stderr[i-2:i] != "\n\n" || stderr[i-3] == '\n' {
		t.Errorf("not exactly one blank line before workspace:\n%q", stderr)
	}
	if strings.Contains(stderr[i:], "\n\n") {
		t.Errorf("the batch is split by a blank line:\n%q", stderr[i:])
	}
}

// With stdout a file and stderr a file, every separator is on stderr and the
// stdout bytes are the answer alone.
func TestSpacingStderrOnly(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	stdout, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-no-session", "-p", "say done", "-trust-project-context", trustFixtureDigest(t, root))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if stdout != "done\n" {
		t.Errorf("stdout = %q, want %q", stdout, "done\n")
	}
	if !strings.Contains(stderr, "\n\n") {
		t.Errorf("stderr carries no separator:\n%q", stderr)
	}
}
