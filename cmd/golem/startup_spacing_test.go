package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
	// The expected block is written from the fixture: AGENTS.md holds
	// "guidance", so its size and hash are known without the code under test.
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("guidance"))
	receipt := "project context: " + digest + "\n" +
		"workspace " + strconv.QuoteToGraphic(filepath.Join(realRoot, "AGENTS.md")) + ": 8 bytes, sha256:" + hex.EncodeToString(sum[:]) + ", retained\n" +
		"Review the listed files before approving their contents.\n" +
		"approve with: /trust " + digest + "\n" +
		"project context approved: " + digest + "\n"
	if strings.Count(stderr, "project context approved:") != 1 {
		t.Fatalf("want exactly one receipt:\n%q", stderr)
	}
	i := strings.Index(stderr, "\n\n"+receipt)
	if i < 1 || stderr[i-1] == '\n' {
		t.Errorf("receipt is not one blank line below the previous block, whole and exact:\n%q\nwant it to contain %q", stderr, "\n\n"+receipt)
	}
}

// #857 PR 3 retired the notice batch: -grounding with no retrieval is a
// problem, and the headless needs-attention block is one blank line below the
// project-context receipt, whole.
func TestHeadlessSpacingWithProblem(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-p", "say done", "-grounding", "-trust-project-context", trustFixtureDigest(t, root))
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	const block = "golem: 1 needs attention\n" +
		"   1  -grounding had no effect: retrieval is off\n" +
		"      Answers are not checked against retrieved evidence.\n" +
		"      Fix: drop -no-rag, or drop -grounding\n"
	i := strings.Index(stderr, block)
	if i < 3 || stderr[i-2:i] != "\n\n" || stderr[i-3] == '\n' || !strings.HasPrefix(stderr[strings.LastIndex(stderr[:i-2], "\n")+1:], "project context approved: ") {
		t.Errorf("the attention block is not whole, one blank line below the receipt:\n%q", stderr)
	}
	if strings.Contains(stderr, "warning: ") {
		t.Errorf("a batch line:\n%q", stderr)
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

// #857 PR 3 retired the notice batch: an ignored flag, an explicit -rag-db
// that cannot open, and -grounding with no retrieval are one needs-attention
// block, one blank line below the model-server section, in recorded order.
func TestHeadlessProblemsAreOneBlock(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory", "-profile", "trusted",
		"-rag-db", filepath.Join(t.TempDir(), "missing", "index.db"), "-no-git-context", "-no-auto-index", "-no-session", "-no-project-context",
		"-p", "say done", "-allow-write", "-grounding")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	i := strings.Index(stderr, "golem: 3 need attention\n")
	if i < 0 || !strings.HasPrefix(stderr, "── model servers") || !strings.HasSuffix(stderr[:i], "checks    model list\n\n") || strings.HasSuffix(stderr[:i], "\n\n\n") {
		t.Fatalf("the attention block does not follow the model-server section by exactly one blank line:\n%q", stderr)
	}
	block := stderr[i:]
	if end := strings.Index(block, "\ndone\n"); end >= 0 {
		block = block[:end+1]
	}
	if strings.Contains(block, "\n\n") {
		t.Errorf("the attention block is split:\n%q", block)
	}
	got := flat(block)
	order := []string{"1 -allow-write was ignored: -p cannot ask for approval", "2 retrieval is off:", "3 -grounding had no effect: retrieval is off", "Fix: fix the retrieval problem above, or drop -grounding"}
	at := 0
	for _, w := range order {
		j := strings.Index(got[at:], w)
		if j < 0 {
			t.Fatalf("attention lacks %q after byte %d:\n%s", w, at, block)
		}
		at += j + len(w)
	}
	if strings.Contains(stderr, "warning: ") {
		t.Errorf("a batch line:\n%q", stderr)
	}
}

// With stdout a pipe and stderr a file, every separator is on stderr and the
// stdout bytes are the answer alone.
func TestSpacingStderrOnly(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "guidance")
	in, _, errf := runTestFiles(t)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string)
	go func() { b, _ := io.ReadAll(pr); got <- string(b) }()
	err = run([]string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-no-session", "-p", "say done", "-trust-project-context", trustFixtureDigest(t, root)}, in, pw, errf)
	_ = pw.Close()
	stdout := <-got
	_ = pr.Close()
	stderr := readRunTestFile(t, errf)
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

// A failed turn is rendered by run itself and main prints nothing after it, so
// no separator may trail the output.
func TestFailedTurnLeavesNoTrailingBlank(t *testing.T) {
	spacingEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
			return
		}
		http.Error(w, "bad", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	cfg := cfg857(t, prov857("local", srv.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	_, stderr, err := runSpacing(t, "-config", cfg, "-root", t.TempDir(), "-no-probe", "-no-cap-probe", "-no-memory",
		"-no-rag", "-no-git-context", "-no-auto-index", "-no-session", "-no-project-context", "-p", "say done")
	if err == nil {
		t.Fatalf("a 400 turn succeeded:\n%s", stderr)
	}
	if !strings.Contains(stderr, "── model servers") || strings.HasSuffix(stderr, "\n\n") {
		t.Errorf("stderr must hold the startup blocks and end without a blank line:\n%q", stderr)
	}
}

func TestPrintsFailureLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"ordinary", errors.New("boom"), true},
		{"help", flag.ErrHelp, false},
		{"status exit without diagnostic", &agentflowStatusExit{code: 3}, false},
		{"status exit with diagnostic", &agentflowStatusExit{code: 3, diagnostic: "x"}, true},
		{"audit exit", &auditExitError{}, false},
		{"index failed", fmt.Errorf("w: %w", errIndexFailed), false},
		{"one-shot failed", errOneShotFailed, false},
		{"agentflow task failed", errAgentflowTaskFailed, false},
		{"source failed", errSourceFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := printsFailureLine(tc.err); got != tc.want {
				t.Errorf("printsFailureLine(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
