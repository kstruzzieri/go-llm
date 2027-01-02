package runview

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/signing"

	_ "modernc.org/sqlite"
)

func createCheckpointDB(t *testing.T, dataDir, wsDir string, schemaVersion int) (dbPath, wsHash string) {
	t.Helper()
	canon, err := agenttools.CanonicalWorkspaceRoot(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	wsHash = agenttools.ContentHash([]byte(canon))
	dbPath = filepath.Join(dataDir, "golem", "checkpoints", wsHash[:16]+".db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	stmts := []string{
		`CREATE TABLE checkpoints (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			goal TEXT NOT NULL,
			state TEXT NOT NULL
		)`,
		`CREATE TABLE checkpoint_files (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			checkpoint_id INTEGER NOT NULL,
			path TEXT NOT NULL,
			prior_content BLOB,
			prior_hash TEXT NOT NULL,
			existed INTEGER NOT NULL,
			after_hash TEXT NOT NULL,
			summary TEXT NOT NULL,
			at TEXT NOT NULL,
			applied INTEGER NOT NULL,
			restored INTEGER NOT NULL,
			after_mode INTEGER,
			forward_mutation_id TEXT,
			inverse_mutation_id TEXT
		)`,
		`CREATE TABLE mutation_receipts (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			mutation_id TEXT NOT NULL UNIQUE,
			intent_json TEXT NOT NULL,
			applied_json TEXT
		)`,
	}
	for _, st := range stmts {
		if _, err := db.Exec(st); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`PRAGMA user_version = ` + string(rune('0'+schemaVersion))); err != nil {
		t.Fatal(err)
	}
	return dbPath, wsHash
}

func makeSignerAt(t *testing.T, dataDir string) (*signing.Ed25519Signer, string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "golem"), 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dataDir, "golem", "signing", "agent-ed25519.pem")
	signer, _, err := signing.LoadOrCreateEd25519(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	return signer, keyPath
}

func signReceiptPair(
	t *testing.T,
	signer *signing.Ed25519Signer,
	wsHash, relPath, beforeHash, afterHash, undoOf string,
	at time.Time,
) (mutID, intentJSON, appliedJSON string) {
	t.Helper()
	mutID = rand.Text()
	body := agenttools.MutationReceiptBody{
		Kind:          "intent",
		MutationID:    mutID,
		WorkspaceHash: wsHash,
		Path:          relPath,
		BeforeHash:    beforeHash,
		AfterHash:     afterHash,
		Timestamp:     at.UTC().Format(time.RFC3339Nano),
		AgentID:       signer.KeyID(),
		UndoOf:        undoOf,
	}
	intent, err := agenttools.SignMutationReceipt(context.Background(), signer, body)
	if err != nil {
		t.Fatal(err)
	}
	body.Kind = "applied"
	body.Timestamp = at.Add(time.Second).UTC().Format(time.RFC3339Nano)
	applied, err := agenttools.SignMutationReceipt(context.Background(), signer, body)
	if err != nil {
		t.Fatal(err)
	}
	ib, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	ab, err := json.Marshal(applied)
	if err != nil {
		t.Fatal(err)
	}
	return mutID, string(ib), string(ab)
}

func insertReceiptRow(t *testing.T, dbPath, mutID, intentJSON string, appliedJSON *string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if appliedJSON == nil {
		if _, err := db.Exec(`INSERT INTO mutation_receipts(mutation_id, intent_json, applied_json) VALUES (?, ?, NULL)`, mutID, intentJSON); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := db.Exec(`INSERT INTO mutation_receipts(mutation_id, intent_json, applied_json) VALUES (?, ?, ?)`, mutID, intentJSON, *appliedJSON); err != nil {
		t.Fatal(err)
	}
}

func TestReadReceiptsAllFiveStatesAndPrivacyWithholding(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, 3)
	signer, _ := makeSignerAt(t, dataDir)
	otherKeyDir := t.TempDir()
	otherSigner, _ := makeSignerAt(t, otherKeyDir)

	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h1 := agenttools.ContentHash([]byte("before-content"))
	h2 := agenttools.ContentHash([]byte("after-content"))

	// Plant secret sentinels in checkpoints.goal, checkpoint_files.prior_content,
	// and MutationReceiptBody.Path to prove zero leakage.
	const goalSentinel = "SECRET_GOAL_PROMPT_SENTINEL_937"
	const priorSentinel = "SECRET_PRIOR_FILE_CONTENT_937"
	const pathSentinel = "secret/internal/vault_path_937.txt"

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO checkpoints(created_at, goal, state) VALUES (?, ?, 'completed')`, t0.Format(time.RFC3339), goalSentinel); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO checkpoint_files(checkpoint_id, path, prior_content, prior_hash, existed, after_hash, summary, at, applied, restored) VALUES (1, ?, ?, ?, 1, ?, 'edit', ?, 1, 0)`,
		pathSentinel, []byte(priorSentinel), h1, h2, t0.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 1. verified_applied (create)
	id1, int1, app1 := signReceiptPair(t, signer, wsHash, pathSentinel, "absent", h2, "", t0)
	insertReceiptRow(t, dbPath, id1, int1, &app1)

	// 2. verified_intent_only (modify)
	id2, int2, _ := signReceiptPair(t, signer, wsHash, pathSentinel, h1, h2, "", t0.Add(time.Minute))
	insertReceiptRow(t, dbPath, id2, int2, nil)

	// 3. unverified_key_mismatch (signed by rotated/other key)
	id3, int3, app3 := signReceiptPair(t, otherSigner, wsHash, pathSentinel, h1, "absent", "", t0.Add(2*time.Minute))
	insertReceiptRow(t, dbPath, id3, int3, &app3)

	// 4. invalid: tampered applied_json (signature mismatch after modifying timestamp)
	id4, int4, app4 := signReceiptPair(t, signer, wsHash, pathSentinel, h1, h2, "", t0.Add(3*time.Minute))
	tamperedApp4 := strings.Replace(app4, "12:03:01Z", "12:03:02Z", 1)
	insertReceiptRow(t, dbPath, id4, int4, &tamperedApp4)

	// 5. invalid: cross-workspace substitution (signed with valid key, wrong workspace hash)
	wrongWSHash := agenttools.ContentHash([]byte("/some/other/workspace"))
	id5, int5, app5 := signReceiptPair(t, signer, wrongWSHash, pathSentinel, h1, h2, "", t0.Add(4*time.Minute))
	insertReceiptRow(t, dbPath, id5, int5, &app5)

	const rawID = "private workspace/receipt"
	insertReceiptRow(t, dbPath, rawID, int1, nil)
	oversized := strings.Repeat("x", agenttools.MaxMutationReceiptBytes+1)
	insertReceiptRow(t, dbPath, "oversized", oversized, nil)

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})

	if snap.Receipts.State != LedgerStateOK {
		t.Fatalf("Ledger.State = %q, want ok", snap.Receipts.State)
	}
	if snap.Receipts.KeyState != KeyStateAvailable {
		t.Fatalf("KeyState = %q, want available", snap.Receipts.KeyState)
	}
	c := snap.Receipts.Counts
	if c.Total != 7 || c.VerifiedApplied != 1 || c.VerifiedIntentOnly != 1 || c.UnverifiedKeyMismatch != 1 || c.Invalid != 4 {
		t.Fatalf("unexpected counts: %+v", c)
	}

	// Verify exact status per mutation ID.
	byID := map[string]ReceiptEntry{}
	for _, e := range snap.Receipts.Receipts {
		byID[e.MutationID] = e
	}
	if byID[id1].Status != ReceiptStatusVerifiedApplied || byID[id1].Operation != "create" {
		t.Fatalf("id1 = %+v, want verified_applied create", byID[id1])
	}
	if byID[id2].Status != ReceiptStatusVerifiedIntentOnly || byID[id2].Operation != "modify" {
		t.Fatalf("id2 = %+v, want verified_intent_only modify", byID[id2])
	}
	if byID[id3].Status != ReceiptStatusUnverifiedKeyMismatch || byID[id3].Operation != "delete" {
		t.Fatalf("id3 = %+v, want unverified_key_mismatch delete", byID[id3])
	}
	if byID[id4].Status != ReceiptStatusInvalid {
		t.Fatalf("id4 tampered applied = %q, want invalid", byID[id4].Status)
	}
	if byID[id5].Status != ReceiptStatusInvalid {
		t.Fatalf("id5 cross-workspace = %q, want invalid", byID[id5].Status)
	}

	// Privacy check: zero leakage in full JSON snapshot or Markdown.
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{goalSentinel, priorSentinel, pathSentinel, rawID, oversized, "BEGIN PRIVATE KEY"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("runview snapshot leaked %q", secret)
		}
	}
}

func TestReadReceiptsCrossWorkspaceInvalidEvenWithoutKey(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := t.TempDir()
	dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, 3)

	// Sign with an external key, leaving dataDir's key absent.
	tmpKeyDir := t.TempDir()
	signer, _ := makeSignerAt(t, tmpKeyDir)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h1 := agenttools.ContentHash([]byte("a"))

	// Row 1: valid workspace hash, missing key -> unverified_key_unavailable.
	idOK, intOK, appOK := signReceiptPair(t, signer, wsHash, "a.go", "absent", h1, "", t0)
	insertReceiptRow(t, dbPath, idOK, intOK, &appOK)

	// Row 2: wrong workspace hash, missing key -> MUST still be invalid!
	wrongWS := agenttools.ContentHash([]byte("/wrong/ws"))
	idWrong, intWrong, appWrong := signReceiptPair(t, signer, wrongWS, "b.go", "absent", h1, "", t0.Add(time.Second))
	insertReceiptRow(t, dbPath, idWrong, intWrong, &appWrong)

	r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
	snap := r.Snapshot(context.Background(), opsview.Snapshot{})
	if snap.Receipts.KeyState != KeyStateUnavailable || snap.Receipts.KeyCode != KeyCodeMissing {
		t.Fatalf("KeyState=%q KeyCode=%q, want unavailable/key_missing", snap.Receipts.KeyState, snap.Receipts.KeyCode)
	}
	byID := map[string]ReceiptEntry{}
	for _, e := range snap.Receipts.Receipts {
		byID[e.MutationID] = e
	}
	if byID[idOK].Status != ReceiptStatusUnverifiedKeyUnavailable {
		t.Fatalf("idOK status = %q, want unverified_key_unavailable", byID[idOK].Status)
	}
	if byID[idWrong].Status != ReceiptStatusInvalid {
		t.Fatalf("cross-workspace receipt without key = %q, want invalid", byID[idWrong].Status)
	}
}

func TestReadReceiptsActiveJournalSchemaVersionAndCacheInvalidation(t *testing.T) {
	t.Run("nonempty wal refused as store_active_journal", func(t *testing.T) {
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		dbPath, _ := createCheckpointDB(t, dataDir, wsDir, 3)
		if err := os.WriteFile(dbPath+"-wal", []byte("nonempty"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Receipts.State != LedgerStateActiveJournal {
			t.Fatalf("State = %q, want store_active_journal", snap.Receipts.State)
		}
	})

	t.Run("legacy schema v2 refused as schema_unsupported", func(t *testing.T) {
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		createCheckpointDB(t, dataDir, wsDir, 2)
		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Receipts.State != LedgerStateSchemaUnsupported {
			t.Fatalf("State = %q, want schema_unsupported", snap.Receipts.State)
		}
	})

	t.Run("schema v4 and v5 accepted and v6 refused as schema_unsupported", func(t *testing.T) {
		for _, ver := range []int{4, 5} {
			dataDir := t.TempDir()
			wsDir := t.TempDir()
			dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, ver)
			signer, _ := makeSignerAt(t, dataDir)
			t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			h1 := agenttools.ContentHash([]byte("a"))
			id1, int1, app1 := signReceiptPair(t, signer, wsHash, "a.go", "absent", h1, "", t0)
			insertReceiptRow(t, dbPath, id1, int1, &app1)

			r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
			snap := r.Snapshot(context.Background(), opsview.Snapshot{})
			if snap.Receipts.State != LedgerStateOK || snap.Receipts.Counts.VerifiedApplied != 1 {
				t.Fatalf("schema v%d: state=%q counts=%+v, want ok with 1 verified_applied", ver, snap.Receipts.State, snap.Receipts.Counts)
			}
		}

		dataDir := t.TempDir()
		wsDir := t.TempDir()
		createCheckpointDB(t, dataDir, wsDir, 6)
		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Receipts.State != LedgerStateSchemaUnsupported {
			t.Fatalf("schema v6 State = %q, want schema_unsupported", snap.Receipts.State)
		}
		if !strings.Contains(snap.Display.ReceiptsSummary, "v3-v5") {
			t.Fatalf("schema v6 ReceiptsSummary = %q, want v3-v5", snap.Display.ReceiptsSummary)
		}
	})

	t.Run("cache hit and invalidation on key or db change", func(t *testing.T) {
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, 3)
		tmpKeyDir := t.TempDir()
		signer, tmpKeyPath := makeSignerAt(t, tmpKeyDir)
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		h1 := agenttools.ContentHash([]byte("a"))
		id1, int1, app1 := signReceiptPair(t, signer, wsHash, "a.go", "absent", h1, "", t0)
		insertReceiptRow(t, dbPath, id1, int1, &app1)

		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		// First read: key absent -> unverified_key_unavailable and cached.
		s1 := r.Snapshot(context.Background(), opsview.Snapshot{})
		if s1.Receipts.Counts.UnverifiedKeyUnavailable != 1 {
			t.Fatalf("first read counts = %+v, want 1 unverified_key_unavailable", s1.Receipts.Counts)
		}
		// Second read: identical stat -> cache hit returns same result.
		s2 := r.Snapshot(context.Background(), opsview.Snapshot{})
		if s2.Receipts.Counts.UnverifiedKeyUnavailable != 1 {
			t.Fatalf("cached read counts = %+v", s2.Receipts.Counts)
		}

		// Now install the signing key: key stat changes -> cache MUST invalidate.
		keyBytes, err := os.ReadFile(tmpKeyPath)
		if err != nil {
			t.Fatal(err)
		}
		keyDst := filepath.Join(dataDir, "golem", "signing", "agent-ed25519.pem")
		if err := os.MkdirAll(filepath.Dir(keyDst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyDst, keyBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		s3 := r.Snapshot(context.Background(), opsview.Snapshot{})
		if s3.Receipts.Counts.VerifiedApplied != 1 {
			t.Fatalf("after key install counts = %+v, want 1 verified_applied", s3.Receipts.Counts)
		}

		// Now add another receipt to DB: db stat changes -> cache MUST invalidate.
		id2, int2, app2 := signReceiptPair(t, signer, wsHash, "b.go", "absent", h1, "", t0.Add(time.Minute))
		insertReceiptRow(t, dbPath, id2, int2, &app2)
		s4 := r.Snapshot(context.Background(), opsview.Snapshot{})
		if s4.Receipts.Counts.Total != 2 || s4.Receipts.Counts.VerifiedApplied != 2 {
			t.Fatalf("after db insert counts = %+v, want 2 verified_applied", s4.Receipts.Counts)
		}
	})

	t.Run("insecure key file maps to fixed path-free code", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission bits check")
		}
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, 3)
		signer, keyPath := makeSignerAt(t, dataDir)
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		h1 := agenttools.ContentHash([]byte("a"))
		id1, int1, app1 := signReceiptPair(t, signer, wsHash, "a.go", "absent", h1, "", t0)
		insertReceiptRow(t, dbPath, id1, int1, &app1)

		// Make key world-readable to trigger ErrInsecureKeyFile.
		if err := os.Chmod(keyPath, 0o644); err != nil {
			t.Fatal(err)
		}
		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		snap := r.Snapshot(context.Background(), opsview.Snapshot{})
		if snap.Receipts.KeyState != KeyStateUnsafe || snap.Receipts.KeyCode != KeyCodeInsecure {
			t.Fatalf("KeyState=%q KeyCode=%q, want unsafe/key_insecure", snap.Receipts.KeyState, snap.Receipts.KeyCode)
		}
		raw, _ := json.Marshal(snap)
		if strings.Contains(string(raw), keyPath) {
			t.Fatalf("snapshot leaked key path %q", keyPath)
		}
	})

	t.Run("cancelled context never marks receipts invalid or poisons cache", func(t *testing.T) {
		dataDir := t.TempDir()
		wsDir := t.TempDir()
		dbPath, wsHash := createCheckpointDB(t, dataDir, wsDir, 3)
		signer, _ := makeSignerAt(t, dataDir)
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		h1 := agenttools.ContentHash([]byte("a"))
		id1, int1, app1 := signReceiptPair(t, signer, wsHash, "a.go", "absent", h1, "", t0)
		insertReceiptRow(t, dbPath, id1, int1, &app1)

		r := NewReader(Options{DataDirBase: dataDir, WorkspaceRoot: wsDir})
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		sCancelled := r.Snapshot(cancelledCtx, opsview.Snapshot{})
		if sCancelled.Receipts.Counts.Invalid != 0 {
			t.Fatalf("cancelled context falsely marked receipts invalid: %+v", sCancelled.Receipts)
		}

		// Subsequent healthy call MUST NOT see a poisoned cache and MUST verify applied!
		sHealthy := r.Snapshot(context.Background(), opsview.Snapshot{})
		if sHealthy.Receipts.State != LedgerStateOK || sHealthy.Receipts.Counts.VerifiedApplied != 1 || sHealthy.Receipts.Counts.Invalid != 0 {
			t.Fatalf("healthy call after cancelled context = %+v, want ok with 1 verified_applied", sHealthy.Receipts)
		}

		// Mid-verification cancellation must surface context error, never ReceiptStatusInvalid.
		_, err := verifyReceiptRow(cancelledCtx, 1, id1, int1, sql.NullString{String: app1, Valid: true}, wsHash, signer.Verifier())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("verifyReceiptRow under cancelled ctx returned err=%v, want context.Canceled", err)
		}
	})
}
