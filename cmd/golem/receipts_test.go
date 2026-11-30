package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/signing"
)

// recoverJoined runs recoverStartup and returns every emitted receipt line
// joined by newlines, so tests written against the old single-string notice
// keep their original intent.
func recoverJoined(ctx context.Context, j *checkpointJournal) (string, error) {
	var lines []string
	err := j.recoverStartup(ctx, func(l string) { lines = append(lines, l) })
	return strings.Join(lines, "\n"), err
}

const signingReceiptTail = "Back up this shared key securely; losing it disables writes and authenticated undo for existing workspace receipt history."

// A key created right before the history scan fails must already have been
// announced: the receipt reaches stderr once, in full, before the fatal line.
func TestSigningReceiptBeforeScanFailure(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	ctx := context.Background()
	s, err := openCheckpointStore(ctx, testGetenv(data), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var stderr strings.Builder
	_, _, err = loadMutationSigning(ctx, testGetenv(data), root, s, func(line string) {
		_, _ = fmt.Fprintln(&stderr, line)
		_ = s.db.Close() // the paged scan that follows the emit now fails
	})
	if err == nil {
		t.Fatal("scan on a closed store succeeded")
	}
	_, _ = fmt.Fprintln(&stderr, err.Error())
	out := stderr.String()
	if strings.Count(out, "new signing identity: kid ") != 1 || strings.Count(out, signingReceiptTail) != 1 {
		t.Fatalf("identity receipt not printed once: %q", out)
	}
	if strings.Index(out, signingReceiptTail) > strings.Index(out, "mutation receipt history") {
		t.Fatalf("receipt printed after the fatal line: %q", out)
	}
	if strings.Contains(out, "warning: ") {
		t.Fatalf("receipt carries a warning prefix: %q", out)
	}
}

// The record store is created before the hardening step that can fail, so its
// new identity is announced first and the existing warning follows.
func TestAgentMemoryReceiptBeforeChmodFailure(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	var log []string
	old := chmodMemoryDBFiles
	chmodMemoryDBFiles = func(string) error {
		log = append(log, "chmod")
		return errors.New("chmod refused")
	}
	t.Cleanup(func() { chmodMemoryDBFiles = old })
	rt := openMemoryRuntime(context.Background(), getenv, "/workspace", true, true, func(line string) { log = append(log, line) })
	if len(rt.warns) != 2 || !strings.HasPrefix(rt.warns[1], "agent memory disabled:") {
		t.Fatalf("warns = %q", rt.warns)
	}
	var receipts int
	for i, l := range log {
		if strings.HasPrefix(l, "agent memory: created signing identity ") {
			receipts++
			if i != 0 || len(strings.TrimPrefix(l, "agent memory: created signing identity ")) != 64 {
				t.Fatalf("receipt %q at %d, want first with a 64-hex id; log=%q", l, i, log)
			}
		}
	}
	if receipts != 1 || len(log) != 2 || log[1] != "chmod" {
		t.Fatalf("log = %q, want one receipt then chmod", log)
	}
}

func TestAgentMemoryReopenNoReceipt(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	var lines []string
	emit := func(l string) { lines = append(lines, l) }
	for run := 1; run <= 2; run++ {
		rt := openMemoryRuntime(context.Background(), getenv, "/workspace", true, true, emit)
		if rt.records == nil {
			t.Fatalf("run %d: records disabled: %q", run, rt.warns)
		}
		_ = rt.db.Close()
		if len(lines) != 1 {
			t.Fatalf("after run %d: %d receipt(s) %q, want exactly the first run's", run, len(lines), lines)
		}
	}
}

// writeOpenGroup leaves one interrupted group whose never-landed-or-landed
// state is set by landed: a prepared intent for path, optionally on disk.
func writeOpenGroup(t *testing.T, j *checkpointJournal, root, goal, path string, landed bool) {
	t.Helper()
	ctx := context.Background()
	_, fid, err := j.store.testPrepareIntent(ctx, goal, testNow, testRec(path, "", false))
	if err != nil {
		t.Fatal(err)
	}
	if landed {
		if err := os.WriteFile(filepath.Join(root, path), []byte("X1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := j.store.testCommitIntent(ctx, fid); err != nil {
			t.Fatal(err)
		}
	}
}

// Recovery seals the interrupted turn for good, so its receipt is printed at
// the seal: a startup step that fails afterwards (the verifier here) must not
// take it back, and a retry finds nothing left to announce.
func TestDurableReceiptSurvivesLaterFailure(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	ctx := context.Background()
	staged, err := openCheckpointStore(ctx, os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	wt, journal, err := buildWriteTools(root, staged, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, journal, "crashed")
	if res := applyTool(t, wt, "write_file", map[string]any{"path": "c.txt", "content": "C1"}); res.IsError {
		t.Fatal(res.Content)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	orig := buildVerifierFn
	t.Cleanup(func() { buildVerifierFn = orig })
	buildVerifierFn = func(string, agenttools.SandboxConfig, time.Duration) (*agenttools.VerifyCommand, string, error) {
		return nil, "", errors.New("stub verifier failure")
	}
	args := []string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-rag",
		"-no-project-context", "-no-session", "-no-memory", "-allow-write"}
	for attempt := 1; attempt <= 2; attempt++ {
		stdin, stdout, stderr := runTestFiles(t)
		err := run(args, stdin, stdout, stderr, runHooks{startAutoIndex: func() func() { return func() {} }})
		out := readRunTestFile(t, stderr)
		if err == nil || !strings.Contains(err.Error(), "stub verifier failure") {
			t.Fatalf("attempt %d: run = %v, want the verifier failure", attempt, err)
		}
		want := "recovered an interrupted turn as a checkpoint (1 file(s)); /undo can revert it\n"
		if attempt == 1 && strings.Count(out, want) != 1 {
			t.Fatalf("recovery receipt not printed once before the failure: %q", out)
		}
		if attempt == 2 && strings.Contains(out, "recovered") {
			t.Fatalf("a retry re-announced the sealed turn: %q", out)
		}
	}
}

func TestRecoveryReceiptLineCounts(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, j *checkpointJournal, tools []agent.Tool, root string)
		want  []string
	}{
		{"kept only", func(t *testing.T, j *checkpointJournal, tools []agent.Tool, root string) {
			beginTestTurn(t, j, "crashed")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "k.txt", "content": "K"}); res.IsError {
				t.Fatal(res.Content)
			}
		}, []string{"recovered an interrupted turn as a checkpoint (1 file(s)); /undo can revert it"}},
		{"unconfirmed only", func(t *testing.T, j *checkpointJournal, tools []agent.Tool, root string) {
			writeOpenGroup(t, j, root, "crashed", "u.txt", false)
		}, []string{"recovered 1 unconfirmed mutation attempt(s); no applied receipt"}},
		{"both", func(t *testing.T, j *checkpointJournal, tools []agent.Tool, root string) {
			beginTestTurn(t, j, "crashed")
			if res := applyTool(t, tools, "write_file", map[string]any{"path": "k.txt", "content": "K"}); res.IsError {
				t.Fatal(res.Content)
			}
			// Same open group: a second intent that never landed.
			if _, _, err := j.store.testPrepareIntent(context.Background(), "crashed", testNow, testRec("u.txt", "", false)); err != nil {
				t.Fatal(err)
			}
		}, []string{"recovered an interrupted turn as a checkpoint (1 file(s)); /undo can revert it", "recovered 1 unconfirmed mutation attempt(s); no applied receipt"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j, tools, root := newJournalFixture(t)
			c.setup(t, j, tools, root)
			var got []string
			if err := j.recoverStartup(context.Background(), func(l string) { got = append(got, l) }); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("lines = %q, want %q", got, c.want)
			}
		})
	}
}

// A late /allow-write reports a recovered group on the REPL writer, once.
func TestLateMountReceipts(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root, fakeNamedTool{name: "edit_file"})
	ctx := context.Background()
	staged, err := openCheckpointStore(ctx, os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	wt, journal, err := buildWriteTools(root, staged, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, journal, "crashed")
	if res := applyTool(t, wt, "write_file", map[string]any{"path": "c.txt", "content": "C1"}); res.IsError {
		t.Fatal(res.Content)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	_, _ = dispatchSlash(ctx, &out, sess, "/allow-write")
	text := out.String()
	if n := strings.Count(text, "recovered an interrupted turn as a checkpoint (1 file(s)); /undo can revert it\n"); n != 1 {
		t.Fatalf("recovery receipt printed %d times on the REPL writer: %q", n, text)
	}
	if strings.Contains(text, "warning: recovered") {
		t.Fatalf("receipt carries a warning prefix: %q", text)
	}
}

// Startup: both identities and no recovery are printed exactly once as plain
// immediate lines, and neither joins the late notice batch.
func TestReceiptsPrintOnceOnSuccess(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	stdin, stdout, stderr := runTestFiles(t)
	errStop := errors.New("stop after startup")
	err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-rag",
		"-no-project-context", "-no-auto-index", "-agent-memory", "-allow-write"}, stdin, stdout, stderr,
		runHooks{startAutoIndex: func() func() { return func() {} },
			afterSessionReady: func(*replSession) error { return errStop }})
	out := readRunTestFile(t, stderr)
	if !errors.Is(err, errStop) {
		t.Fatalf("run = %v; stderr: %s", err, out)
	}
	for _, c := range []struct{ prefix, tail string }{
		{"new signing identity: kid ", ""},
		{"agent memory: created signing identity ", ""},
	} {
		lines := 0
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, c.prefix) {
				lines++
				if !strings.HasPrefix(l, c.prefix) {
					t.Fatalf("receipt line %q is not a plain line", l)
				}
			}
		}
		if lines != 1 {
			t.Fatalf("%q printed %d times: %s", c.prefix, lines, out)
		}
	}
	if strings.Count(out, signingReceiptTail) != 1 {
		t.Fatalf("identity text not two lines: %s", out)
	}
	if strings.Contains(out, "warning: new signing") || strings.Contains(out, "warning: agent memory: created") ||
		strings.Contains(out, "; created signing identity") {
		t.Fatalf("receipt in the warning or notice batch: %s", out)
	}
}

// failAfterPublish makes the key creation step really publish the key, then
// report the post-publish failure signing.LoadOrCreateEd25519 can return.
func failAfterPublish(t *testing.T, cause error) {
	t.Helper()
	old := loadOrCreateSigningKey
	loadOrCreateSigningKey = func(path string) (*signing.Ed25519Signer, bool, error) {
		if _, created, err := signing.LoadOrCreateEd25519(path); err != nil || !created {
			t.Fatalf("stub could not create the key: created=%v err=%v", created, err)
		}
		return nil, true, cause
	}
	t.Cleanup(func() { loadOrCreateSigningKey = old })
}

// A key published and then failing a durability step is already on disk, so it
// is announced once and the original error comes back unchanged.
func TestSigningReceiptWhenCreationFailsAfterPublish(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	ctx := context.Background()
	s, err := openCheckpointStore(ctx, testGetenv(data), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	cause := errors.New("stub directory sync failure")
	failAfterPublish(t, cause)
	var lines []string
	_, _, err = loadMutationSigning(ctx, testGetenv(data), root, s, func(l string) { lines = append(lines, l) })
	if err == nil || !errors.Is(err, cause) || err.Error() != "golem: signing key: "+cause.Error() {
		t.Fatalf("error = %v, want the original unchanged", err)
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "new signing identity: kid ") || !strings.Contains(lines[0], signingReceiptTail) {
		t.Fatalf("receipts = %q, want the one two-line identity text", lines)
	}
}

// Through run: startup fails on the key step after the key is published; the
// identity is on stderr once, and the next run, which loads the file as
// existing, does not announce it again.
func TestRunSigningReceiptSurvivesCreationFailure(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	cause := errors.New("stub directory sync failure")
	args := []string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-rag",
		"-no-project-context", "-no-session", "-no-memory", "-allow-write"}
	hooks := runHooks{startAutoIndex: func() func() { return func() {} }}
	old := loadOrCreateSigningKey
	failAfterPublish(t, cause)
	stdin, stdout, stderr := runTestFiles(t)
	err := run(args, stdin, stdout, stderr, hooks)
	out := readRunTestFile(t, stderr)
	if err == nil || !errors.Is(err, cause) {
		t.Fatalf("run = %v, want the key failure", err)
	}
	if strings.Count(out, "new signing identity: kid ") != 1 || strings.Count(out, signingReceiptTail) != 1 {
		t.Fatalf("identity not announced once: %q err=%v", out, err)
	}
	loadOrCreateSigningKey = old
	errStop := errors.New("stop after startup")
	hooks.afterSessionReady = func(*replSession) error { return errStop }
	stdin, stdout, stderr = runTestFiles(t)
	err = run(args, stdin, stdout, stderr, hooks)
	out = readRunTestFile(t, stderr)
	if !errors.Is(err, errStop) || strings.Contains(out, "new signing identity") {
		t.Fatalf("second run = %v, stderr %q; want no second announcement", err, out)
	}
}

// The record store can create its key and then fail on a later step (here a
// retained-verifier directory that is a file). The identity is announced once;
// the retry refuses the unmarked key and says nothing new.
func TestAgentMemoryReceiptWhenStoreFailsAfterKeyCreation(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	dbPath, err := memoryDBPathForWorkspace(getenv, "/workspace")
	if err != nil {
		t.Fatal(err)
	}
	keyDir, err := memory.DefaultRecordKeyDir(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "trusted"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	emit := func(l string) { lines = append(lines, l) }
	for attempt := 1; attempt <= 2; attempt++ {
		rt := openMemoryRuntime(context.Background(), getenv, "/workspace", false, true, emit)
		if rt.records != nil || len(rt.warns) != 1 || !strings.HasPrefix(rt.warns[0], "agent memory disabled:") {
			t.Fatalf("attempt %d: %+v", attempt, rt)
		}
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "agent memory: created signing identity ") {
			t.Fatalf("after attempt %d: receipts %q, want one from the first", attempt, lines)
		}
	}
}
