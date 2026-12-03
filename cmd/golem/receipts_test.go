package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	if len(rt.issues) != 2 || rt.issues[1].feature != featureAgentMemory || rt.issues[1].cause != storeSecure {
		t.Fatalf("issues = %+v", rt.issues)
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
			t.Fatalf("run %d: records disabled: %+v", run, rt.issues)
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
	buildVerifierFn = func(string, agenttools.SandboxConfig, time.Duration) (*agenttools.VerifyCommand, verifierNotice, error) {
		return nil, verifierNotice{}, errors.New("stub verifier failure")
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

// An earlier recovery classified a landed write without an applied receipt,
// then stopped before the seal. Both receipt lines belong to that seal.
func TestRecoveryReceiptsOnSealHardeningFailure(t *testing.T) {
	for _, mode := range []string{"startup", "late mount"} {
		t.Run(mode, func(t *testing.T) {
			spacingEnv(t)
			root := t.TempDir()
			// Resolved, since the store reports the path it hardens (macOS
			// /var is a symlink to /private/var).
			badPath, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var sess *replSession
			if mode == "late mount" {
				sess = newMountSession(t, &captureCaller{answer: "ok"}, root)
			}
			ctx := t.Context()
			store, err := openCheckpointStore(ctx, os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			_, journal, err := buildWriteTools(root, store, os.Getenv, nil)
			if err != nil {
				t.Fatal(err)
			}
			beginTestTurn(t, journal, "crashed")
			prepared, err := journal.Prepare(testRec("file", "", false))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "file"), []byte("after-file"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := store.recoverCommitIntent(ctx, prepared.(*checkpointPrepared).fileID); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}

			// The open DB stays valid. Only the chmod performed after commit fails.
			wantErr := fmt.Sprintf("checkpoint recovery: memory: %q is a directory", badPath)
			var output string
			if mode == "startup" {
				hooks := runHooks{startAutoIndex: noHooks.startAutoIndex, afterCheckpointOpen: func(s *checkpointStore) error {
					s.dbPath = badPath
					return nil
				}}
				_, output, err = runView(t, "", hooks, viewArgs(localStatusConfig(t), root, "-allow-write")...)
				if err == nil || err.Error() != "golem: "+wantErr {
					t.Fatalf("startup error = %v, want %q", err, "golem: "+wantErr)
				}
			} else {
				old := openCheckpointStoreFn
				t.Cleanup(func() { openCheckpointStoreFn = old })
				openCheckpointStoreFn = func(ctx context.Context, getenv func(string) string, root string) (*checkpointStore, error) {
					s, err := old(ctx, getenv, root)
					if err == nil {
						s.dbPath = badPath
					}
					return s, err
				}
				output = slash(t, sess, "/allow-write")
				if !strings.HasSuffix(output, "writes not enabled: "+wantErr+"\n") || sess.allowWrite {
					t.Fatalf("late mount: %q", output)
				}
			}
			// Whole lines, so a temp path containing "recovered " cannot count.
			lines := strings.Split(output, "\n")
			for _, want := range []string{
				"recovered an interrupted turn as a checkpoint (1 file(s)); /undo can revert it",
				"recovered 1 unconfirmed mutation attempt(s); no applied receipt",
			} {
				n := 0
				for _, l := range lines {
					if l == want {
						n++
					}
				}
				if n != 1 {
					t.Errorf("receipt %q printed %d times: %q", want, n, output)
				}
			}

			store, err = openCheckpointStore(ctx, os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			_, journal, err = buildWriteTools(root, store, os.Getenv, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := recoverJoined(ctx, journal); err != nil || got != "" {
				t.Fatalf("retry: receipts %q, error %v", got, err)
			}
			if n, err := store.countState(ctx, checkpointCompleted); err != nil || n != 1 {
				t.Fatalf("completed checkpoints: %d, %v", n, err)
			}
		})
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
// report the post-publish failure signing.LoadOrCreateEd25519 can return: a
// *signing.PublishedKeyError naming the published key. after, when non-nil,
// runs between the publish and the return. It returns the published key ID.
func failAfterPublish(t *testing.T, cause error, after func(path string)) *string {
	t.Helper()
	published := new(string)
	old := loadOrCreateSigningKey
	loadOrCreateSigningKey = func(path string) (*signing.Ed25519Signer, bool, error) {
		s, created, err := signing.LoadOrCreateEd25519(path)
		if err != nil || !created {
			t.Fatalf("stub could not create the key: created=%v err=%v", created, err)
		}
		*published = s.KeyID()
		if after != nil {
			after(path)
		}
		return nil, true, &signing.PublishedKeyError{KeyID: s.KeyID(), Err: cause}
	}
	t.Cleanup(func() { loadOrCreateSigningKey = old })
	return published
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
	published := failAfterPublish(t, cause, nil)
	var lines []string
	_, _, err = loadMutationSigning(ctx, testGetenv(data), root, s, func(l string) { lines = append(lines, l) })
	if err == nil || !errors.Is(err, cause) || err.Error() != "golem: signing key: "+cause.Error() {
		t.Fatalf("error = %v, want the original unchanged", err)
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "new signing identity: kid "+*published+" ") || !strings.Contains(lines[0], signingReceiptTail) {
		t.Fatalf("receipts = %q, want the one two-line identity text for kid %s", lines, *published)
	}
}

// #902: the receipt names the key the creation step reports as published,
// never what the key file holds afterwards. Here the file is replaced by
// another key between the publish and the failure: a re-read of the file
// would announce a key this run did not create.
func TestSigningReceiptNamesThePublishedKey(t *testing.T) {
	root, data := t.TempDir(), t.TempDir()
	ctx := context.Background()
	s, err := openCheckpointStore(ctx, testGetenv(data), root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var replacement string
	published := failAfterPublish(t, errors.New("stub directory sync failure"), func(path string) {
		other := filepath.Join(filepath.Dir(path), "other.pem")
		k, created, err := signing.LoadOrCreateEd25519(other)
		if err != nil || !created {
			t.Fatalf("replacement key: created=%v err=%v", created, err)
		}
		replacement = k.KeyID()
		if err := os.Rename(other, path); err != nil {
			t.Fatal(err)
		}
	})
	var lines []string
	if _, _, err = loadMutationSigning(ctx, testGetenv(data), root, s, func(l string) { lines = append(lines, l) }); err == nil {
		t.Fatal("the failed creation step succeeded")
	}
	if replacement == "" || replacement == *published {
		t.Fatalf("setup: replacement %q, published %q", replacement, *published)
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "new signing identity: kid "+*published+" ") {
		t.Fatalf("receipts = %q, want one naming the published kid %s (the file now holds %s)", lines, *published, replacement)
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
	failAfterPublish(t, cause, nil)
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
// retained-verifier directory that is a file). The identity the store
// published is announced once; the retry refuses the unmarked key and says
// nothing new, and with the blocker gone the next start's refusal names that
// same key rather than announcing another.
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
	var lines []string
	emit := func(line string) {
		lines = append(lines, line)
		// Loading retained verifiers is the next step after key publication.
		// If Golem defers the receipt until open returns, this failure is too late.
		if err := os.WriteFile(filepath.Join(keyDir, "trusted"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for attempt := 1; attempt <= 2; attempt++ {
		rt := openMemoryRuntime(context.Background(), getenv, "/workspace", false, true, emit)
		if rt.records != nil || len(rt.issues) != 1 || rt.issues[0].feature != featureAgentMemory || rt.issues[0].resource != keyDir {
			t.Fatalf("attempt %d: %+v", attempt, rt)
		}
		if len(lines) != 1 || !strings.HasPrefix(lines[0], "agent memory: created signing identity ") {
			t.Fatalf("after attempt %d: receipts %q, want one from the first", attempt, lines)
		}
	}
	current, err := signing.LoadEd25519(filepath.Join(keyDir, "current.pem"))
	if err != nil {
		t.Fatal(err)
	}
	kid := current.KeyID()
	if lines[0] != "agent memory: created signing identity "+kid {
		t.Fatalf("receipt %q, want the published key %s", lines[0], kid)
	}
	if err := os.Remove(filepath.Join(keyDir, "trusted")); err != nil {
		t.Fatal(err)
	}
	// The refusal's text is read at the constructor: the problem carries none.
	var refusal error
	old := newMemoryRecordStore
	newMemoryRecordStore = func(ctx context.Context, db *sql.DB, config memory.RecordStoreConfig) (*memory.MemoryRecordStore, error) {
		rs, err := old(ctx, db, config)
		refusal = err
		return rs, err
	}
	t.Cleanup(func() { newMemoryRecordStore = old })
	rt := openMemoryRuntime(context.Background(), getenv, "/workspace", false, true, emit)
	want := storeIssue{feature: featureAgentMemory, cause: storeKeys, resource: keyDir, detail: safeCause(refusal)}
	if len(lines) != 1 || rt.records != nil || !slices.Equal(rt.issues, []storeIssue{want}) || refusal == nil || !strings.HasSuffix(refusal.Error(), "(key "+kid+")") {
		t.Fatalf("next start: receipts %q, issues %+v, refusal %v; want no new receipt and a refusal naming %s", lines, rt.issues, refusal, kid)
	}
}

// #902, round 1 finding A2: another opener initializes agent memory between
// this open's start and its record store, then this open fails on a later
// step. The key is the other opener's, so this open announces nothing.
func TestAgentMemoryNoReceiptForAnotherOpenersKey(t *testing.T) {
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
	var theirs string
	old := newMemoryRecordStore
	newMemoryRecordStore = func(ctx context.Context, db *sql.DB, config memory.RecordStoreConfig) (*memory.MemoryRecordStore, error) {
		other, err := memory.OpenRecordStore(ctx, dbPath, memory.RecordStoreConfig{Writer: memory.WriterGolem,
			OnKeyCreated: func(id string) { theirs = id }})
		if err != nil {
			t.Fatalf("the other opener: %v", err)
		}
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}
		// This open then fails loading retained verifiers.
		if err := os.WriteFile(filepath.Join(keyDir, "trusted"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return old(ctx, db, config)
	}
	t.Cleanup(func() { newMemoryRecordStore = old })
	var lines []string
	rt := openMemoryRuntime(context.Background(), getenv, "/workspace", false, true, func(l string) { lines = append(lines, l) })
	if theirs == "" || rt.records != nil || len(rt.issues) != 1 || rt.issues[0].feature != featureAgentMemory {
		t.Fatalf("setup: other key %q, runtime %+v", theirs, rt)
	}
	if len(lines) != 0 {
		t.Fatalf("receipts %q, want none: key %s is the other opener's", lines, theirs)
	}
}
