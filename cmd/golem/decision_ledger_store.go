package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/signing"
)

const decisionLedgerSchemaVersion = 2 // requires an independently stored checkpoint

// decisionLedgerStore persists sequence-numbered, hash-chained, Ed25519-signed
// decision ledger entries in a dedicated hardened per-workspace SQLite DB
// outside the repository (ADR 0005). It is opened ONLY when the user opts in
// via -decision-ledger or /decisions on.
type decisionLedgerStore struct {
	mu            sync.Mutex
	checkpoint    decisionCheckpoint
	db            *sql.DB
	dbPath        string
	workspaceHash string
	runID         string // isolates invocations without a persisted session
	signer        signing.Signer
	verifier      signing.Verifier
	// injectAppendErr is a test seam for verifying write-failure visibility.
	injectAppendErr func() error
}

type storedDecisionEntry struct {
	sequence  int64
	entryJSON []byte
	entryHash string
	entry     DecisionLedgerEntry
}

func decisionLedgerDBPath(getenv func(string) string, root string) (string, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return "", &dataPathError{err: err}
	}
	canonical, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return "", err
	}
	return datadir.DecisionLedgerDBPath(base, canonical), nil
}

func openDecisionLedgerStore(ctx context.Context, getenv func(string) string, root string, emit func(string)) (*decisionLedgerStore, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	path, err := decisionLedgerDBPath(getenv, root)
	if err != nil {
		return nil, err
	}
	canonicalRoot, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return nil, err
	}
	checkpoint, err := newDecisionCheckpoint(getenv, canonicalRoot)
	if err != nil {
		return nil, err
	}
	var store *decisionLedgerStore
	err = checkpoint.locked(ctx, func(dir *os.Root) error {
		var openErr error
		store, openErr = openDecisionLedgerLocked(ctx, getenv, canonicalRoot, path, emit, checkpoint, dir)
		return openErr
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("golem: open decision ledger: %w", err), store.Close())
	}
	return store, nil
}

func openDecisionLedgerLocked(ctx context.Context, getenv func(string) string, canonicalRoot, path string, emit func(string), checkpoint decisionCheckpoint, checkpointDir *os.Root) (*decisionLedgerStore, error) {
	raw, err := checkpoint.read(checkpointDir)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		if _, err := os.Lstat(path); err != nil {
			return nil, fmt.Errorf("golem: checkpoint exists but ledger is unavailable: %w", err)
		}
	}
	target, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite, Busy: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("golem: resolve decision ledger db %q: %w", path, err)
	}
	disk := target.Disk
	if disk == "" {
		return nil, fmt.Errorf("golem: decision ledger db %q names no database file", path)
	}
	if err := validatePathOutsideWorkspace(disk, canonicalRoot); err != nil {
		return nil, &dataPathError{path: path, err: err}
	}
	dir := filepath.Dir(disk)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("golem: create decision ledger dir %q: %w", dir, err)
	}
	if info, err := os.Lstat(filepath.Dir(path)); err == nil && info.Mode()&os.ModeSymlink == 0 {
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("golem: chmod decision ledger dir: %w", err)
		}
	}
	if err := memory.PrepareResolvedDBFile(disk); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", target.DSN)
	if err != nil {
		return nil, fmt.Errorf("golem: open decision ledger db %q: %w", disk, err)
	}
	db.SetMaxOpenConns(1)
	fail := func(cause error) (*decisionLedgerStore, error) {
		return nil, errors.Join(cause, db.Close(), memory.SecureResolvedDBFiles(disk))
	}
	if err := sqlitedsn.CheckMainFile(ctx, db, disk); err != nil {
		return fail(fmt.Errorf("golem: open decision ledger db %q: %w", disk, err))
	}
	if err := sqlitedsn.EnableWAL(ctx, db); err != nil {
		return fail(fmt.Errorf("golem: decision ledger WAL: %w", err))
	}
	if err := migrateDecisionLedger(ctx, db, disk); err != nil {
		return fail(err)
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		return fail(err)
	}

	s := &decisionLedgerStore{
		db:            db,
		checkpoint:    checkpoint,
		dbPath:        disk,
		workspaceHash: agenttools.ContentHash([]byte(canonicalRoot)),
		runID:         "ephemeral:" + rand.Text(),
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if raw == nil && version != 1 {
		return fail(errInvalidDecisionCheckpoint)
	}
	signer, verifier, err := loadDecisionLedgerSigning(ctx, getenv, canonicalRoot, s, emit, raw != nil)
	if err != nil {
		return fail(err)
	}
	s.signer = signer
	s.verifier = verifier
	// v1 has no checkpoint. Establish a baseline only after every retained
	// entry verifies. Never re-baseline a v2 ledger after checkpoint loss.
	err = s.walkEntries(ctx, verifier, nil, func(seq int64, digest string) error {
		if raw != nil {
			return s.checkTip(ctx, checkpointDir, seq, digest)
		}
		initial, err := s.signTip(ctx, seq, digest)
		if err != nil {
			return err
		}
		return checkpoint.ops.replace(ctx, checkpointDir, checkpoint.name, initial)
	})
	if err != nil {
		return fail(fmt.Errorf("golem: decision ledger history verification failed: %w", err))
	}
	if version == 1 {
		if _, err := db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", decisionLedgerSchemaVersion)); err != nil {
			return fail(err)
		}
		if err := memory.SecureResolvedDBFiles(disk); err != nil {
			return fail(err)
		}
	}
	return s, nil
}

func migrateDecisionLedger(ctx context.Context, db *sql.DB, disk string) error {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("golem: decision ledger schema version: %w", err)
	}
	if version > decisionLedgerSchemaVersion {
		return fmt.Errorf("golem: decision ledger db %s is schema v%d; this binary supports up to v%d", disk, version, decisionLedgerSchemaVersion)
	}
	if version == 1 || version == decisionLedgerSchemaVersion {
		return nil
	}
	if version != 0 {
		return fmt.Errorf("golem: decision ledger db %s has unexpected schema v%d", disk, version)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("golem: decision ledger migrate begin: %w", err)
	}
	stmts := []string{
		`CREATE TABLE decision_entries (
			sequence   INTEGER PRIMARY KEY,
			entry_json TEXT    NOT NULL,
			entry_hash TEXT    NOT NULL
		)`,
		`PRAGMA user_version = 1`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return errors.Join(fmt.Errorf("golem: decision ledger migrate: %w", err), tx.Rollback())
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("golem: decision ledger migrate commit: %w", err)
	}
	return nil
}

func loadDecisionLedgerSigning(ctx context.Context, getenv func(string) string, canonicalRoot string, store *decisionLedgerStore, emit func(string), checkpointExists bool) (signing.Signer, signing.Verifier, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return nil, nil, &dataPathError{err: err}
	}
	keyPath := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if err := validatePathOutsideWorkspace(keyPath, canonicalRoot); err != nil {
		return nil, nil, fmt.Errorf("golem: signing key path: %w", checkpointDisplayError{cause: &dataPathError{path: keyPath, err: err}})
	}
	first, err := store.scan(ctx, 0, 1)
	if err != nil {
		return nil, nil, fmt.Errorf("golem: decision ledger history invalid: %w", err)
	}
	var signer *signing.Ed25519Signer
	created := false
	if len(first) > 0 || checkpointExists {
		signer, err = signing.LoadEd25519(keyPath)
	} else {
		signer, created, err = loadOrCreateSigningKey(keyPath)
	}
	if err != nil {
		if kid := signing.PublishedKeyIDOf(err); kid != "" && emit != nil {
			emit(fmt.Sprintf("new signing identity: kid %s (key file %s)", kid, dataPathField(keyPath)))
		}
		return nil, nil, fmt.Errorf("golem: decision ledger signing key: %w", err)
	}
	if created && emit != nil {
		emit(fmt.Sprintf("new signing identity: kid %s (key file %s)", signer.KeyID(), dataPathField(keyPath)))
	}
	return signer, signer.Verifier(), nil
}

func (s *decisionLedgerStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	return errors.Join(db.Close(), memory.SecureResolvedDBFiles(s.dbPath))
}

func (s *decisionLedgerStore) append(ctx context.Context, body DecisionLedgerBody) (DecisionLedgerEntry, error) {
	if s == nil {
		return DecisionLedgerEntry{}, errors.New("golem: decision ledger store is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.injectAppendErr != nil {
		if err := s.injectAppendErr(); err != nil {
			return DecisionLedgerEntry{}, err
		}
	}
	if s.db == nil || s.signer == nil || s.verifier == nil {
		return DecisionLedgerEntry{}, errors.New("golem: decision ledger store is closed")
	}
	var entry DecisionLedgerEntry
	err := s.checkpoint.locked(ctx, func(dir *os.Root) error {
		var appendErr error
		entry, appendErr = s.appendLocked(ctx, body, dir)
		return appendErr
	})
	return entry, err
}

func (s *decisionLedgerStore) appendLocked(ctx context.Context, body DecisionLedgerBody, dir *os.Root) (DecisionLedgerEntry, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DecisionLedgerEntry{}, fmt.Errorf("golem: decision ledger tx begin: %w", err)
	}
	var lastSeq int64
	var lastHash string
	row := tx.QueryRowContext(ctx, `SELECT sequence, entry_hash FROM decision_entries ORDER BY sequence DESC LIMIT 1`)
	if err := row.Scan(&lastSeq, &lastHash); errors.Is(err, sql.ErrNoRows) {
		lastSeq = 0
		lastHash = DecisionLedgerGenesisDigest
	} else if err != nil {
		return DecisionLedgerEntry{}, errors.Join(fmt.Errorf("golem: decision ledger tip: %w", err), tx.Rollback())
	}
	if err := s.checkTip(ctx, dir, lastSeq, lastHash); err != nil {
		return DecisionLedgerEntry{}, errors.Join(err, tx.Rollback())
	}
	body.Sequence = lastSeq + 1
	body.PrevDigest = lastHash
	body.WorkspaceHash = s.workspaceHash
	body.AgentID = s.signer.KeyID()
	body.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	if body.Paths == nil {
		body.Paths = []string{}
	}
	if body.ReceiptIDs == nil {
		body.ReceiptIDs = []string{}
	}
	entry, raw, err := signDecisionLedgerEntry(ctx, s.signer, body)
	if err != nil {
		return DecisionLedgerEntry{}, errors.Join(err, tx.Rollback())
	}
	if err := verifyDecisionLedgerEntry(ctx, s.verifier, entry); err != nil {
		return DecisionLedgerEntry{}, errors.Join(err, tx.Rollback())
	}
	entryHash := agenttools.ContentHash(raw)
	tip, err := s.signTip(ctx, body.Sequence, entryHash)
	if err != nil {
		return DecisionLedgerEntry{}, errors.Join(err, tx.Rollback())
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO decision_entries (sequence, entry_json, entry_hash) VALUES (?, ?, ?)`,
		entry.Body.Sequence, string(raw), entryHash); err != nil {
		return DecisionLedgerEntry{}, errors.Join(fmt.Errorf("golem: insert decision entry: %w", err), tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return DecisionLedgerEntry{}, errors.Join(fmt.Errorf("golem: commit decision entry: %w", err), memory.SecureResolvedDBFiles(s.dbPath))
	}
	// After commit finish publication even when the caller cancels. A failed
	// replacement leaves a detectable mismatch and blocks further appends.
	publishErr := s.checkpoint.ops.replace(context.WithoutCancel(ctx), dir, s.checkpoint.name, tip)
	if err := errors.Join(publishErr, memory.SecureResolvedDBFiles(s.dbPath)); err != nil {
		return entry, &decisionCheckpointError{cause: fmt.Errorf("decision committed but checkpoint publication or file protection failed: %w", err)}
	}
	return entry, nil
}

func (s *decisionLedgerStore) scan(ctx context.Context, afterSeq int64, limit int) ([]storedDecisionEntry, error) {
	if afterSeq < 0 || limit < 1 || limit > 1000 {
		return nil, errors.New("golem: decision ledger scan requires nonnegative cursor and limit 1..1000")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT sequence, entry_json, entry_hash FROM decision_entries WHERE sequence > ? ORDER BY sequence ASC LIMIT ?`, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []storedDecisionEntry
	for rows.Next() {
		var row storedDecisionEntry
		if err := rows.Scan(&row.sequence, &row.entryJSON, &row.entryHash); err != nil {
			return nil, err
		}
		decoded, err := decodeStoredDecisionLedgerEntry(row.entryJSON)
		if err != nil {
			return nil, err
		}
		if decoded.Body.Sequence != row.sequence {
			return nil, errors.New("golem: decision ledger sequence mismatch")
		}
		row.entry = decoded
		out = append(out, row)
	}
	return out, rows.Err()
}

// walkVerified authenticates the entire workspace chain in order. Callers
// must discard collected entries on any error, including a later broken link.
func (s *decisionLedgerStore) walkVerified(ctx context.Context, verifier signing.Verifier, visit func(DecisionLedgerEntry)) error {
	return s.checkpoint.locked(ctx, func(dir *os.Root) error {
		return s.walkEntries(ctx, verifier, visit, func(seq int64, digest string) error {
			return s.checkTip(ctx, dir, seq, digest)
		})
	})
}

func (s *decisionLedgerStore) walkEntries(ctx context.Context, verifier signing.Verifier, visit func(DecisionLedgerEntry), finish func(int64, string) error) error {
	expectedSeq := int64(1)
	prevDigest := DecisionLedgerGenesisDigest
	for cursor := int64(0); ; {
		entries, err := s.scan(ctx, cursor, 100)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return finish(cursor, prevDigest)
		}
		for _, row := range entries {
			if row.sequence != expectedSeq {
				return fmt.Errorf("golem: decision ledger sequence gap (got %d, want %d)", row.sequence, expectedSeq)
			}
			if row.entry.Body.WorkspaceHash != s.workspaceHash {
				return errors.New("golem: decision ledger workspace mismatch")
			}
			if row.entry.Body.PrevDigest != prevDigest {
				return fmt.Errorf("golem: decision ledger hash chain mismatch at sequence %d", row.sequence)
			}
			actualHash := agenttools.ContentHash(row.entryJSON)
			if row.entryHash != actualHash {
				return fmt.Errorf("golem: decision ledger entry hash mismatch at sequence %d", row.sequence)
			}
			if err := verifyDecisionLedgerEntry(ctx, verifier, row.entry); err != nil {
				return err
			}
			if visit != nil {
				visit(row.entry)
			}
			prevDigest = actualHash
			expectedSeq++
			cursor = row.sequence
		}
	}
}

func (s *decisionLedgerStore) sessionEntries(ctx context.Context, id string) ([]DecisionLedgerEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil || s.verifier == nil {
		return nil, errors.New("golem: decision ledger store is closed")
	}
	var out []DecisionLedgerEntry
	err := s.walkVerified(ctx, s.verifier, func(entry DecisionLedgerEntry) {
		if entry.Body.SessionID == id {
			out = append(out, entry)
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// --- Session helpers & REPL /decisions command ---

func (s *replSession) decisionLedgerActive() bool {
	return s != nil && s.decisionLedger && s.decisions != nil
}

func (s *replSession) decisionSessionID() string {
	if s.session != nil && s.session.id != "" {
		return s.session.id
	}
	// An empty ID would pool unrelated --no-session runs in one export.
	return s.decisions.runID
}

func (s *replSession) recordDecisionEntry(out io.Writer, body DecisionLedgerBody) {
	if !s.decisionLedgerActive() {
		return
	}
	body.SessionID = s.decisionSessionID()
	if _, err := s.decisions.append(context.Background(), body); err != nil {
		msg := "decision ledger error: failed to record " + body.EventType + ": " + describeFailure(err).line("entry could not be signed or saved")
		if out != nil {
			_, _ = fmt.Fprintln(out, msg)
		} else if s.notice != nil {
			s.notice(msg)
		}
	}
}

func (s *replSession) recordDecisionGoalSubmitted(out io.Writer, goal string) {
	if !s.decisionLedgerActive() {
		return
	}
	s.recordDecisionEntry(out, DecisionLedgerBody{
		EventType: DecisionEventGoalSubmitted,
		Digest:    agenttools.ContentHash([]byte(goal)),
	})
}

func (s *replSession) recordToolDecision(out io.Writer, ev approvalEvent) {
	if !s.decisionLedgerActive() || (ev.Approved && !ev.Fresh) {
		return
	}
	body := DecisionLedgerBody{
		EventType: DecisionEventApprovalDenied,
		ToolName:  ev.Call.Function.Name,
		Target:    decisionTargetForToolCall(ev.Call),
	}
	if ev.VerifierDigest != "" {
		body.Target = "sha256:" + ev.VerifierDigest
	}
	if ev.Approved {
		body.EventType = DecisionEventStrictFreshApproval
	} else if ev.Reason != "" {
		body.ReasonAuthor = "operator"
		body.Reason = ev.Reason
	}
	s.recordDecisionEntry(out, body)
}

func (s *replSession) recordDecisionGrantChanged(out io.Writer, action, grantID, scope string) {
	if !s.decisionLedgerActive() {
		return
	}
	s.recordDecisionEntry(out, DecisionLedgerBody{
		EventType: DecisionEventGrantChanged,
		Action:    action,
		Target:    grantID,
		Scope:     scope,
	})
}

func (s *replSession) recordDecisionAdvisoryStaged(out io.Writer, source, digest string) {
	if !s.decisionLedgerActive() {
		return
	}
	s.recordDecisionEntry(out, DecisionLedgerBody{
		EventType: DecisionEventAdvisoryStaged,
		Scope:     source,
		Digest:    digest,
	})
}

func (s *replSession) recordDecisionUndoApplied(out io.Writer, checkpointID int64, paths, receiptIDs []string) {
	if !s.decisionLedgerActive() || len(paths) == 0 || len(receiptIDs) == 0 {
		return
	}
	cleanPaths := make([]string, len(paths))
	for i, p := range paths {
		cleanPaths[i] = undoPathText(p)
	}
	s.recordDecisionEntry(out, DecisionLedgerBody{
		EventType:  DecisionEventUndoApplied,
		Scope:      fmt.Sprintf("checkpoint:%d", checkpointID),
		Paths:      cleanPaths,
		ReceiptIDs: receiptIDs,
	})
}

func handleDecisions(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	switch {
	case len(fields) == 2 && fields[1] == "on":
		if sess.decisionLedger && sess.decisions != nil {
			_, _ = fmt.Fprintln(out, "decision ledger: on (already active)")
			return
		}
		if sess.decisions == nil {
			receipt := func(line string) { _, _ = fmt.Fprintln(out, line) }
			store, err := openDecisionLedgerStore(ctx, sess.env(), sess.root, receipt)
			if err != nil {
				_, _ = fmt.Fprintln(out, "decision ledger not enabled: "+describeFailure(err).line("the decision ledger could not be opened"))
				return
			}
			sess.decisions = store
			sess.lateDecisions = store
		}
		sess.decisionLedger = true
		sess.bindDecisionGrants(out)
		_, _ = fmt.Fprintln(out, "decision ledger: on")
		return
	case len(fields) == 2 && fields[1] == "off":
		sess.decisionLedger = false
		_, _ = fmt.Fprintln(out, "decision ledger: off (existing entries remain stored)")
		return
	case len(fields) == 2 && fields[1] == "export":
		if sess.decisions == nil {
			_, _ = fmt.Fprintln(out, "decision ledger is off (start with -decision-ledger or run /decisions on)")
			return
		}
		entries, err := sess.decisions.sessionEntries(ctx, sess.decisionSessionID())
		if err != nil {
			_, _ = fmt.Fprintln(out, "decision ledger export failed: "+describeFailure(err).line("ledger verification failed"))
			return
		}
		_, _ = io.WriteString(out, renderDecisionsMarkdown(entries))
		return
	case len(fields) == 1:
		if !sess.decisionLedger && sess.decisions == nil {
			_, _ = fmt.Fprintln(out, "decision ledger is off (start with -decision-ledger or run /decisions on)")
			return
		}
		entries, err := sess.decisions.sessionEntries(ctx, sess.decisionSessionID())
		if err != nil {
			_, _ = fmt.Fprintln(out, "decision ledger error: "+describeFailure(err).line("ledger verification failed"))
			return
		}
		state := "off"
		if sess.decisionLedger {
			state = "on"
		}
		_, _ = fmt.Fprintf(out, "decision ledger (%s, %d verified entries):\n", state, len(entries))
		if len(entries) == 0 {
			_, _ = fmt.Fprintln(out, "  (none)")
			return
		}
		for _, e := range entries {
			_, _ = fmt.Fprintln(out, "  "+formatDecisionSummaryLine(e))
		}
		return
	default:
		_, _ = fmt.Fprintln(out, "usage: /decisions [on|off|export]")
	}
}

func formatDecisionSummaryLine(e DecisionLedgerEntry) string {
	b := e.Body
	var detail string
	switch b.EventType {
	case DecisionEventGoalSubmitted:
		detail = "digest=sha256:" + shortDigest(b.Digest)
	case DecisionEventApprovalDenied:
		detail = fmt.Sprintf("tool=%s target=%s", b.ToolName, b.Target)
		if b.Reason != "" {
			detail += fmt.Sprintf(" reason(%s)=%q", b.ReasonAuthor, b.Reason)
		}
	case DecisionEventGrantChanged:
		detail = fmt.Sprintf("action=%s id=%s scope=%s", b.Action, b.Target, b.Scope)
	case DecisionEventStrictFreshApproval:
		detail = fmt.Sprintf("tool=%s target=%s", b.ToolName, b.Target)
	case DecisionEventAdvisoryStaged:
		detail = fmt.Sprintf("source=%s digest=sha256:%s", b.Scope, shortDigest(b.Digest))
	case DecisionEventUndoApplied:
		detail = fmt.Sprintf("%s paths=%s receipts=%d", b.Scope, strings.Join(b.Paths, ","), len(b.ReceiptIDs))
	}
	return fmt.Sprintf("#%d  %s  %s  %s", b.Sequence, b.Timestamp, b.EventType, detail)
}

func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

func mdEscapeCell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.ReplaceAll(s, "`", "'")
}

// renderDecisionsMarkdown formats verified decision ledger entries into
// PR-ready Markdown (ADR 0005).
func renderDecisionsMarkdown(entries []DecisionLedgerEntry) string {
	var b strings.Builder
	b.WriteString("## Signed Decision Ledger\n\n")
	fmt.Fprintf(&b, "- Domain: `%s`\n", DecisionLedgerDomain)
	fmt.Fprintf(&b, "- Verified entries: `%d` (Ed25519 signature + SHA-256 hash chain verified)\n\n", len(entries))
	if len(entries) == 0 {
		b.WriteString("_No decision ledger entries recorded._\n")
		return b.String()
	}
	b.WriteString("| # | Timestamp (UTC) | Event | Summary |\n")
	b.WriteString("|---:|---|---|---|\n")
	for _, e := range entries {
		body := e.Body
		var summary string
		switch body.EventType {
		case DecisionEventGoalSubmitted:
			summary = fmt.Sprintf("goal `sha256:%s`", shortDigest(body.Digest))
		case DecisionEventApprovalDenied:
			summary = fmt.Sprintf("denied `%s` on `%s`", mdEscapeCell(body.ToolName), mdEscapeCell(body.Target))
			if body.Reason != "" {
				summary += fmt.Sprintf(" (%s reason: `%s`)", body.ReasonAuthor, mdEscapeCell(body.Reason))
			}
		case DecisionEventGrantChanged:
			if body.Target != "" {
				summary = fmt.Sprintf("%s grant `%s` (scope `%s`)", mdEscapeCell(body.Action), mdEscapeCell(body.Target), mdEscapeCell(body.Scope))
			} else {
				summary = fmt.Sprintf("%s grants (scope `%s`)", mdEscapeCell(body.Action), mdEscapeCell(body.Scope))
			}
		case DecisionEventStrictFreshApproval:
			summary = fmt.Sprintf("fresh `[y/N]` approval for `%s` on `%s`", mdEscapeCell(body.ToolName), mdEscapeCell(body.Target))
		case DecisionEventAdvisoryStaged:
			summary = fmt.Sprintf("staged advisory from `%s` (`sha256:%s`)", mdEscapeCell(body.Scope), shortDigest(body.Digest))
		case DecisionEventUndoApplied:
			summary = fmt.Sprintf("applied undo `%s` (%d file(s): `%s`; inverse receipts: `%s`)",
				mdEscapeCell(body.Scope), len(body.Paths),
				mdEscapeCell(strings.Join(body.Paths, ", ")),
				mdEscapeCell(strings.Join(body.ReceiptIDs, ", ")))
		}
		fmt.Fprintf(&b, "| %d | `%s` | `%s` | %s |\n",
			body.Sequence, body.Timestamp, body.EventType, summary)
	}
	return b.String()
}
