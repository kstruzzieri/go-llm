package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/signing"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// checkpointState is the lifecycle of one persisted checkpoint (#355).
// open: the turn is in progress, or a process died mid-turn (startup
// reconciliation resolves those). completed: sealed at turn end; the only
// state retention may prune. undoing: an undo committed intent; never pruned,
// deleted only when every applied file row is restored.
type checkpointState string

const (
	checkpointOpen      checkpointState = "open"
	checkpointCompleted checkpointState = "completed"
	checkpointUndoing   checkpointState = "undoing"
)

// Retention defaults (issue #355): strict per-workspace undo snapshot caps.
// Receipt metadata survives pruning and grows indefinitely; retention requires
// an explicit future policy rather than silently discarding audit evidence.
const (
	defaultMaxCheckpoints = 50
	defaultMaxPriorBytes  = 64 << 20 // 64 MiB of prior content
)

// checkpointSchemaVersion is the newest schema this binary understands and
// opens. checkpointMigrateSchemaVersion is the version new stores are created
// at and older (v0..v3) stores migrate to: a store stays at v4 until a v2
// mutation-approval row is written (#1047, ADR 0006). The schema is internal:
// #347 consumes the semantic mutation/turn contract, never these tables.
// v2 (#443) adds the nullable checkpoint_files.after_mode column: the exact
// tracked permission bits of a promoted create, NULL for every legacy and
// write/edit row.
// v3 (#445) adds an independent receipt ledger and nullable unique references.
// v4 (#850, ADR 0005) adds an additive mutation_approvals table for adjacent
// signed write-approval provenance records, leaving mutation_receipts v1 intact.
// v5 (#1046/#1047, ADR 0006) keeps the v4 tables unchanged and marks a store
// that may contain "go-llm/mutation-approval/v2" rows.
const (
	checkpointSchemaVersion        = 5
	checkpointMigrateSchemaVersion = 4
)

// checkpointLeaseHeldText is the shared human sentence for a held checkpoint
// lease: used by the sentinel, failure_view's sentinel table, and the
// lock-path refusal fact (#934).
const checkpointLeaseHeldText = "another golem process holds this workspace's checkpoint store"

// errCheckpointLeaseHeld reports that another live golem process owns this
// workspace's checkpoint store. Checkpoints fail closed on contention (D10):
// there is no last-writer-wins mode for undo history.
var errCheckpointLeaseHeld = errors.New("golem: " + checkpointLeaseHeldText)

// checkpointStore persists per-turn mutation checkpoints in one hardened
// per-workspace SQLite DB under the per-user data dir, owned exclusively via
// an OS file lease for the store's lifetime. It knows nothing about the
// Workspace; restoring files is checkpointJournal's job. Deleted rows never
// shrink the DB file (no vacuum). Retention bounds prior-content snapshots;
// receipt metadata and its SQLite overhead are not bounded by those caps.
type checkpointStore struct {
	db            *sql.DB
	dbPath        string
	lease         *checkpointLease
	workspaceHash string

	maxCheckpoints int
	maxPriorBytes  int64
}

// checkpointDBPath locates the per-workspace checkpoint DB OUTSIDE the repo:
// <dataDirBase>/golem/checkpoints/<workspace-hash>.db, where the hash is the
// stable identity workspaceID derives from the canonical root.
func checkpointDBPath(getenv func(string) string, root string) (string, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return "", &dataPathError{err: err}
	}
	root, err = agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return "", err
	}
	return datadir.CheckpointDBPath(base, root), nil
}

// openCheckpointStore acquires this workspace's exclusive checkpoint lease,
// opens (creating if missing) the hardened DB, migrates to the current schema, and
// re-secures every on-disk file. Any failure releases whatever was acquired
// and returns the error: -allow-write startup fails closed on it (D6). A
// failure nothing below speaks for names the store's path and errno words
// (#917), for startup and /allow-write alike.
func openCheckpointStore(ctx context.Context, getenv func(string) string, root string) (*checkpointStore, error) {
	path, err := checkpointDBPath(getenv, root)
	if err != nil {
		return nil, err
	}
	s, err := openCheckpointStoreAt(ctx, path, root)
	if err != nil {
		if facts := checkpointFacts("the checkpoint store at "+dataPathFact(path)+" could not be opened", err); facts != nil {
			return nil, newIndexRefusal(facts, "%w", err)
		}
		return nil, err
	}
	return s, nil
}

// checkpointFacts is fact with err's errno words or SQLite not-a-database /
// corrupt code, for a checkpoint step's failure, or nil when err already
// speaks: golem's own words below it, the lease (its line names the lock file)
// or an interruption. No move-aside repair is suggested because moving the
// checkpoint database aside discards undo history (#934).
func checkpointFacts(fact string, err error) []string {
	if describeFailure(err).recognized() || errors.Is(err, errCheckpointLeaseHeld) || errors.Is(err, context.Canceled) {
		return nil
	}
	if cause := errnoCause(err); cause != "" {
		return []string{fact + " (" + cause + ")"}
	}
	if cause := checkpointSQLiteCause(err); cause != "" {
		return []string{fact + " (" + cause + ")"}
	}
	return []string{fact}
}

// checkpointSQLiteCause maps SQLite's not-a-database and corrupt primary codes
// to fixed, safe human words, never SQLite's own error text.
func checkpointSQLiteCause(err error) string {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return ""
	}
	switch sqliteErr.Code() & 0xff {
	case sqlite3.SQLITE_NOTADB:
		return "file is not a database"
	case sqlite3.SQLITE_CORRUPT:
		return "database is corrupt"
	}
	return ""
}

// checkpointStepError is a startup checkpoint step's failure as run reports
// it: format's text, unwrapping to err, with fact unless err speaks for
// itself (checkpointFacts).
func checkpointStepError(fact, format string, err error) error {
	return newIndexRefusal(checkpointFacts(fact, err), format, err)
}

// openCheckpointStoreAt is openCheckpointStore's work at the resolved path.
func openCheckpointStoreAt(ctx context.Context, path, root string) (*checkpointStore, error) {
	target, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite, Busy: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("golem: resolve checkpoint db %q: %w", path, err)
	}
	disk := target.Disk
	if disk == "" {
		return nil, fmt.Errorf("golem: checkpoint db %q names no database file", path)
	}
	if err := validatePathOutsideWorkspace(disk, root); err != nil {
		return nil, &dataPathError{path: path, err: err}
	}
	canonicalRoot, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return nil, err
	}
	// The compatibility lease writes beside the configured path too. Validate
	// it before any creation, even when the DB symlink points outside the root.
	if err := validatePathOutsideWorkspace(path+".lock", root); err != nil {
		return nil, &dataPathError{path: path + ".lock", err: err}
	}
	dir := filepath.Dir(disk)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("golem: create checkpoint dir %q: %w", dir, err)
	}
	lease, err := acquireCheckpointLease(path, disk)
	if err != nil {
		return nil, err
	}
	// Only harden the configured, dedicated leaf directory. A final DB symlink
	// or a symlinked leaf directory may point into a shared directory whose
	// existing permissions must be preserved. Wait until the lease is held so
	// a refused canonical-path contender cannot chmod that shared directory.
	dir = filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("golem: stat checkpoint dir %q: %w", dir, err), lease.Close())
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, errors.Join(fmt.Errorf("golem: chmod checkpoint dir %q: %w", dir, err), lease.Close())
		}
	}
	if err := memory.PrepareResolvedDBFile(disk); err != nil {
		return nil, errors.Join(err, lease.Close())
	}
	db, err := sql.Open("sqlite", target.DSN)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("golem: open checkpoint db %q: %w", disk, err), lease.Close())
	}
	db.SetMaxOpenConns(1)
	if err := sqlitedsn.CheckMainFile(ctx, db, disk); err != nil {
		return nil, errors.Join(fmt.Errorf("golem: open checkpoint db %q: %w", disk, err), db.Close(), memory.SecureResolvedDBFiles(disk), lease.Close())
	}
	if err := sqlitedsn.EnableWAL(ctx, db); err != nil {
		return nil, errors.Join(fmt.Errorf("golem: checkpoint db PRAGMA journal_mode=WAL: %w", err), db.Close(), memory.SecureResolvedDBFiles(disk), lease.Close())
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		return nil, errors.Join(err, db.Close(), lease.Close())
	}
	s := &checkpointStore{
		db:             db,
		dbPath:         disk,
		lease:          lease,
		workspaceHash:  agenttools.ContentHash([]byte(canonicalRoot)),
		maxCheckpoints: defaultMaxCheckpoints,
		maxPriorBytes:  defaultMaxPriorBytes,
	}
	fail := func(err error) (*checkpointStore, error) {
		return nil, errors.Join(err, db.Close(), memory.SecureResolvedDBFiles(disk), lease.Close())
	}
	// The single connection relies on ON DELETE CASCADE for checkpoint_files.
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fail(fmt.Errorf("golem: checkpoint foreign_keys: %w", err))
	}
	if err := s.migrate(ctx); err != nil {
		return fail(err)
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		return nil, errors.Join(err, db.Close(), lease.Close())
	}
	return s, nil
}

// checkpointLease holds the canonical lock and, when it names a different
// file, the configured-path lock used by older Golem processes.
type checkpointLease struct {
	*flockLease
	legacy *flockLease
}

// Close releases both leases, including when one release fails.
func (l *checkpointLease) Close() error {
	if l == nil {
		return nil
	}
	return errors.Join(l.legacy.Close(), l.flockLease.Close())
}

func acquireCheckpointLease(path, disk string) (*checkpointLease, error) {
	acquire := func(lockPath string) (*flockLease, error) {
		lease, err := acquireFlockLease(lockPath)
		if errors.Is(err, errIndexWriterLeaseHeld) {
			return nil, newIndexRefusal([]string{checkpointLeaseHeldText + " (lock " + dataPathFact(lockPath) + ")"},
				"%w (lock %s)", errCheckpointLeaseHeld, lockPath)
		}
		return lease, err
	}
	canonical, err := acquire(disk + ".lock")
	if err != nil {
		return nil, err
	}
	lease := &checkpointLease{flockLease: canonical}
	legacyPath := path + ".lock"
	if path != disk {
		// Parent symlinks and hard links can make distinct names refer to the
		// canonical lock's inode. A second flock would contend with ourselves.
		legacyInfo, err := os.Stat(legacyPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, errors.Join(fmt.Errorf("golem: stat checkpoint lock %q: %w", legacyPath, err), lease.Close())
		}
		if err == nil {
			canonicalInfo, err := canonical.file.Stat()
			if err != nil {
				return nil, errors.Join(fmt.Errorf("golem: stat checkpoint lock %q: %w", disk+".lock", err), lease.Close())
			}
			if os.SameFile(legacyInfo, canonicalInfo) {
				return lease, nil
			}
		}
		lease.legacy, err = acquire(legacyPath)
		if err != nil {
			return nil, errors.Join(err, lease.Close())
		}
	}
	return lease, nil
}

// migrate steps the schema to the current version in one transaction per
// starting version, so a crash mid-migration leaves the old version intact
// and a clean retry. v0 creates the schema; v1/v2 gain nullable columns and
// the independent ledger additively — existing rows are never copied or replaced
// (a destructive table rebuild would risk undo history). A database from a
// newer binary is rejected rather than guessed at.
func (s *checkpointStore) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("golem: checkpoint schema version: %w", err)
	}
	if version > checkpointSchemaVersion {
		return &checkpointSchemaError{path: s.dbPath, version: version, newest: checkpointSchemaVersion}
	}
	if version >= checkpointMigrateSchemaVersion {
		return nil
	}
	var stmts []string
	switch version {
	case 0:
		stmts = []string{
			`CREATE TABLE checkpoints (
				id         INTEGER PRIMARY KEY AUTOINCREMENT,
				created_at TEXT    NOT NULL,
				goal       TEXT    NOT NULL,
				state      TEXT    NOT NULL
					CHECK (state IN ('open', 'completed', 'undoing'))
			)`,
			`CREATE UNIQUE INDEX checkpoints_one_open
				ON checkpoints(state) WHERE state = 'open'`,
			`CREATE INDEX checkpoints_state_id ON checkpoints(state, id DESC)`,
			`CREATE TABLE checkpoint_files (
				id            INTEGER PRIMARY KEY AUTOINCREMENT,
				checkpoint_id INTEGER NOT NULL
					REFERENCES checkpoints(id) ON DELETE CASCADE,
				path          TEXT    NOT NULL,
				prior_content BLOB,
				prior_hash    TEXT    NOT NULL,
				existed       INTEGER NOT NULL CHECK (existed IN (0, 1)),
				after_hash    TEXT    NOT NULL,
				summary       TEXT    NOT NULL,
				at            TEXT    NOT NULL,
				applied       INTEGER NOT NULL DEFAULT 0 CHECK (applied IN (0, 1)),
				restored      INTEGER NOT NULL DEFAULT 0 CHECK (restored IN (0, 1)),
				after_mode    INTEGER,
				CHECK (restored = 0 OR applied = 1)
			)`,
			`CREATE INDEX checkpoint_files_checkpoint
				ON checkpoint_files(checkpoint_id, id DESC)`,
		}
	case 1:
		stmts = []string{
			`ALTER TABLE checkpoint_files ADD COLUMN after_mode INTEGER`,
		}
	case 2:
	case 3:
	default:
		return fmt.Errorf("golem: checkpoint db %s has unexpected schema v%d", s.dbPath, version)
	}
	if version < 3 {
		stmts = append(stmts,
			`CREATE TABLE mutation_receipts (
				sequence INTEGER PRIMARY KEY AUTOINCREMENT,
				mutation_id TEXT NOT NULL UNIQUE,
				intent_json TEXT NOT NULL,
				applied_json TEXT
			)`,
			`ALTER TABLE checkpoint_files ADD COLUMN forward_mutation_id TEXT
				REFERENCES mutation_receipts(mutation_id) DEFAULT NULL`,
			`ALTER TABLE checkpoint_files ADD COLUMN inverse_mutation_id TEXT
				REFERENCES mutation_receipts(mutation_id) DEFAULT NULL`,
			`CREATE UNIQUE INDEX checkpoint_files_forward_mutation ON checkpoint_files(forward_mutation_id)`,
			`CREATE UNIQUE INDEX checkpoint_files_inverse_mutation ON checkpoint_files(inverse_mutation_id)`,
		)
	}
	stmts = append(stmts,
		`CREATE TABLE mutation_approvals (
			mutation_id TEXT PRIMARY KEY
				REFERENCES mutation_receipts(mutation_id),
			approval_json TEXT NOT NULL
		)`,
	)
	stmts = append(stmts, fmt.Sprintf("PRAGMA user_version = %d", checkpointMigrateSchemaVersion))
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("golem: checkpoint migrate begin: %w", err)
	}
	if version == 1 || version == 2 {
		var interrupted int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkpoints WHERE state IN ('open', 'undoing')`).Scan(&interrupted); err != nil {
			return errors.Join(fmt.Errorf("golem: checkpoint migration recovery check: %w", err), tx.Rollback())
		}
		if interrupted != 0 {
			return errors.Join(&checkpointUpgradeError{}, tx.Rollback())
		}
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return errors.Join(fmt.Errorf("golem: checkpoint migrate: %w", err), tx.Rollback())
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("golem: checkpoint migrate commit: %w", err)
	}
	return nil
}

// secure re-chmods the DB file and sidecars (the #237 per-write invariant).
func (s *checkpointStore) secure() error { return memory.SecureResolvedDBFiles(s.dbPath) }

// Close releases the DB handle and the workspace lease, joining both errors.
func (s *checkpointStore) Close() error {
	return errors.Join(s.db.Close(), s.lease.Close())
}

// errCheckpointQuota reports a Prepare refused by strict size admission (D8):
// the new intent cannot fit inside maxPriorBytes even after pruning every
// completed checkpoint, because open/undoing records are never pruned. It is
// an expected policy refusal, not store damage: the journal cancels the turn
// but does not latch.
var errCheckpointQuota = errors.New("golem: checkpoint prior-content quota exceeded")

// checkpointQuotaError is a refused admission's counts: the prior bytes
// unfinished (open and undoing) checkpoints hold, the write's own, and the
// quota. Its Error() is the text it replaced, and it unwraps to
// errCheckpointQuota alone, as checkpointQuotaOnly requires.
type checkpointQuotaError struct{ held, need, max int64 }

func (e *checkpointQuotaError) Error() string {
	return fmt.Sprintf("%s: %d prior bytes held by active records, intent needs %d of %d",
		errCheckpointQuota.Error(), e.held, e.need, e.max)
}

func (e *checkpointQuotaError) Unwrap() error { return errCheckpointQuota }

// humanFacts is the refusal with its counts, true whether or not unfinished
// checkpoints hold anything.
func (e *checkpointQuotaError) humanFacts() []string {
	return []string{fmt.Sprintf("the write's %d bytes of prior content do not fit the checkpoint prior-content quota (%d bytes, %d held by unfinished checkpoints), so it was refused",
		e.need, e.max, e.held)}
}

// checkpointSchemaError is a checkpoint database a newer golem wrote. Its
// Error() is the text it replaced; it wraps nothing.
type checkpointSchemaError struct {
	path            string
	version, newest int
}

func (e *checkpointSchemaError) Error() string {
	return fmt.Sprintf("golem: checkpoint db %s is schema v%d; this binary supports up to v%d", e.path, e.version, e.newest)
}

// humanFacts is the database and its schema, then the repair (#917).
func (e *checkpointSchemaError) humanFacts() []string {
	return []string{fmt.Sprintf("checkpoint database %s is schema v%d; this golem supports up to v%d", dataPathFact(e.path), e.version, e.newest),
		"upgrade golem to open it"}
}

// checkpointUpgradeError refuses to upgrade a checkpoint database while it
// holds open or undoing checkpoints, which only the older golem can finish.
// Its Error() is the text it replaced; it wraps nothing.
type checkpointUpgradeError struct{}

func (*checkpointUpgradeError) Error() string {
	return "golem: finish checkpoint recovery/undo with the old binary before upgrading"
}

// humanFacts is the refusal, then the repair (#917).
func (*checkpointUpgradeError) humanFacts() []string {
	return []string{"the checkpoint database holds unfinished checkpoints from an older golem",
		"finish their recovery or undo with that golem before upgrading"}
}

// checkpointInfo is one /checkpoints listing row.
type checkpointInfo struct {
	id        int64
	createdAt time.Time
	goal      string
	state     checkpointState
	files     int
	bytes     int64
}

// checkpointFile is one recorded mutation loaded from the store.
type checkpointFile struct {
	id           int64
	path         string
	priorContent []byte
	priorHash    string
	existed      bool
	afterHash    string
	applied      bool
	restored     bool
	// afterMode/trackedMode mirror MutationRecord (#443): the exact tracked
	// permission bits of a promoted create. A NULL column loads untracked.
	afterMode         fs.FileMode
	trackedMode       bool
	forwardMutationID sql.NullString
	inverseMutationID sql.NullString
}

// checkpointGroup is one checkpoint with its file rows in reverse mutation
// order (newest write first) — the order undo applies them.
type checkpointGroup struct {
	id    int64
	goal  string
	state checkpointState
	files []checkpointFile
}

// checkpointGoalMaxRunes bounds the stored turn-goal label (D11).
const checkpointGoalMaxRunes = 160

// sanitizeCheckpointGoal flattens the turn goal to one control-safe line and
// truncates rune-safely (D11): a pasted newline, ANSI escape, or bidi format
// character cannot forge or reorder /checkpoints rows. FlattenRecordContent
// strips control runes; QuoteToGraphic then escapes the remaining non-graphic
// ones (bidi controls are format characters, not control characters).
func sanitizeCheckpointGoal(goal string) string {
	q := strconv.QuoteToGraphic(agenttools.FlattenRecordContent(goal))
	q = q[1 : len(q)-1] // QuoteToGraphic guarantees the outer ASCII quotes
	runes := []rune(q)
	if len(runes) > checkpointGoalMaxRunes {
		runes = runes[:checkpointGoalMaxRunes]
	}
	return string(runes)
}

// canonicalCheckpointPath is the stored spelling of a workspace-relative path.
// Required for chain simulation when the same file is written as a.go, ./a.go,
// or x/../a.go in different turns.
func canonicalCheckpointPath(p string) string {
	return filepath.ToSlash(filepath.Clean(p))
}

func formatCheckpointTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// checkpointHardeningError is returned only after a successful commit.
type checkpointHardeningError struct{ error }

func (e *checkpointHardeningError) Unwrap() error { return e.error }

func checkpointCommitted(err error) bool {
	var hardeningErr *checkpointHardeningError
	return err == nil || errors.As(err, &hardeningErr)
}

// execTx runs fn inside one transaction and re-secures the DB files afterward
// on every path (a WAL/SHM sidecar left with looser bits keeps them). A
// hardening failure is an operation failure, never ignored.
func (s *checkpointStore) execTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("golem: checkpoint tx begin: %w", err)
	}
	if err := fn(tx); err != nil {
		rerr := tx.Rollback()
		if rerr == sql.ErrTxDone {
			rerr = nil
		}
		return errors.Join(err, rerr, s.secure())
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(fmt.Errorf("golem: checkpoint tx commit: %w", err), s.secure())
	}
	if err := s.secure(); err != nil {
		return &checkpointHardeningError{err}
	}
	return nil
}

// requireOneRow converts a conditional UPDATE/DELETE result into a hard state
// machine: a missing row or invalid source state is an error, never silence.
func requireOneRow(res sql.Result, op string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("golem: checkpoint %s rows: %w", op, err)
	}
	if n != 1 {
		return fmt.Errorf("golem: checkpoint %s: no row in the required state", op)
	}
	return nil
}

// deleteCheckpointTx removes one checkpoint and its file rows, requiring the
// checkpoint row to still be in wantState at deletion time. File rows are
// deleted explicitly rather than trusting FK cascade: the foreign_keys pragma
// is per-connection, and a recycled pool connection would silently drop it.
func deleteCheckpointTx(ctx context.Context, tx *sql.Tx, cpID int64, wantState checkpointState) error {
	res, err := tx.ExecContext(ctx,
		`DELETE FROM checkpoints WHERE id = ? AND state = ?`, cpID, wantState)
	if err != nil {
		return fmt.Errorf("golem: checkpoint delete %d: %w", cpID, err)
	}
	if err := requireOneRow(res, fmt.Sprintf("delete %d (%s)", cpID, wantState)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM checkpoint_files WHERE checkpoint_id = ?`, cpID); err != nil {
		return fmt.Errorf("golem: checkpoint delete %d files: %w", cpID, err)
	}
	return nil
}

// prepareSignedIntent persists canonical signed evidence and its snapshot in one
// transaction with strict size admission. Pruning commits only with accepted
// evidence. The caller authenticates the signature; storage binds its metadata.
func (s *checkpointStore) prepareSignedIntent(ctx context.Context, goal string, at time.Time, rec agenttools.MutationRecord, intentJSON []byte) (cpID, fileID int64, err error) {
	return s.prepareSignedIntentWithApproval(ctx, goal, at, rec, intentJSON, nil)
}

// prepareSignedIntentWithApproval persists canonical signed mutation intent,
// optional adjacent signed write-approval provenance (ADR 0005), and its
// checkpoint snapshot atomically in one transaction.
func (s *checkpointStore) prepareSignedIntentWithApproval(ctx context.Context, goal string, at time.Time, rec agenttools.MutationRecord, intentJSON, approvalJSON []byte) (cpID, fileID int64, err error) {
	path := canonicalCheckpointPath(rec.Path)
	priorHash := ""
	existed := 0
	if rec.Existed {
		priorHash = agenttools.ContentHash(rec.PriorContent)
		existed = 1
	}
	intent, err := decodeStoredMutationReceipt(intentJSON)
	if err != nil {
		return 0, 0, err
	}
	f := checkpointFile{path: path, priorHash: priorHash, existed: rec.Existed, afterHash: rec.AfterHash, afterMode: rec.AfterMode, trackedMode: rec.TrackedMode}
	if err := s.bindForwardReceipt(f, intent); err != nil {
		return 0, 0, err
	}
	var approvalVersion int
	if len(approvalJSON) > 0 {
		approval, err := decodeStoredMutationApproval(approvalJSON)
		if err != nil {
			return 0, 0, err
		}
		switch approval.Version {
		case agenttools.MutationApprovalVersionV1:
		case agenttools.MutationApprovalVersionV2:
			if approval.Body.ApprovalMode != agenttools.ApprovalModeGrantFile {
				return 0, 0, fmt.Errorf("golem: mutation approval v2 only permitted for %s", agenttools.ApprovalModeGrantFile)
			}
		default:
			return 0, 0, fmt.Errorf("golem: unsupported mutation approval version v%d", approval.Version)
		}
		if err := agenttools.BindMutationApprovalAny(intent, approval); err != nil {
			return 0, 0, err
		}
		approvalVersion = approval.Version
	}
	mutationID := intent.Body.MutationID
	err = s.execTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mutation_receipts (mutation_id, intent_json) VALUES (?, ?)`, mutationID, string(intentJSON)); err != nil {
			return fmt.Errorf("golem: insert forward intent: %w", err)
		}
		if len(approvalJSON) > 0 {
			if approvalVersion == agenttools.MutationApprovalVersionV2 {
				var version int
				if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
					return fmt.Errorf("golem: read checkpoint schema version: %w", err)
				}
				if version < checkpointMigrateSchemaVersion {
					return fmt.Errorf("golem: checkpoint schema v%d does not support mutation approvals", version)
				}
				if version < checkpointSchemaVersion {
					// ADR 0006 §4b: bump lazily from schema v4 to v5 in the
					// same transaction as the first grant_file v2 row so a
					// failed transaction leaves both undone.
					if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, checkpointSchemaVersion)); err != nil {
						return fmt.Errorf("golem: bump checkpoint schema to v%d: %w", checkpointSchemaVersion, err)
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO mutation_approvals (mutation_id, approval_json) VALUES (?, ?)`, mutationID, string(approvalJSON)); err != nil {
				return fmt.Errorf("golem: insert forward approval: %w", err)
			}
		}
		newBytes := int64(len(rec.PriorContent))
		for {
			var total int64
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(SUM(LENGTH(prior_content)), 0) FROM checkpoint_files`).Scan(&total); err != nil {
				return fmt.Errorf("golem: checkpoint admission size: %w", err)
			}
			if total+newBytes <= s.maxPriorBytes {
				break
			}
			var victim int64
			verr := tx.QueryRowContext(ctx,
				`SELECT id FROM checkpoints WHERE state = ? ORDER BY id LIMIT 1`,
				checkpointCompleted).Scan(&victim)
			if verr == sql.ErrNoRows {
				return &checkpointQuotaError{held: total, need: newBytes, max: s.maxPriorBytes}
			}
			if verr != nil {
				return fmt.Errorf("golem: checkpoint admission victim: %w", verr)
			}
			if err := deleteCheckpointTx(ctx, tx, victim, checkpointCompleted); err != nil {
				return err
			}
		}
		verr := tx.QueryRowContext(ctx,
			`SELECT id FROM checkpoints WHERE state = ?`, checkpointOpen).Scan(&cpID)
		if verr == sql.ErrNoRows {
			res, ierr := tx.ExecContext(ctx,
				`INSERT INTO checkpoints (created_at, goal, state) VALUES (?, ?, ?)`,
				formatCheckpointTime(at), sanitizeCheckpointGoal(goal), checkpointOpen)
			if ierr != nil {
				return fmt.Errorf("golem: checkpoint create: %w", ierr)
			}
			if cpID, ierr = res.LastInsertId(); ierr != nil {
				return fmt.Errorf("golem: checkpoint create id: %w", ierr)
			}
		} else if verr != nil {
			return fmt.Errorf("golem: checkpoint find open: %w", verr)
		}
		var afterMode any // NULL for every untracked record
		if rec.TrackedMode {
			afterMode = int64(rec.AfterMode)
		}
		res, ierr := tx.ExecContext(ctx,
			`INSERT INTO checkpoint_files
			 (checkpoint_id, path, prior_content, prior_hash, existed, after_hash, summary, at, after_mode, forward_mutation_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			cpID, path, rec.PriorContent, priorHash, existed, rec.AfterHash,
			rec.Summary, formatCheckpointTime(rec.At), afterMode, mutationID)
		if ierr != nil {
			return fmt.Errorf("golem: checkpoint intent %s: %w", path, ierr)
		}
		if fileID, ierr = res.LastInsertId(); ierr != nil {
			return fmt.Errorf("golem: checkpoint intent id: %w", ierr)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return cpID, fileID, nil
}

// abortIntent discards a prepared row whose workspace write failed.
func (s *checkpointStore) abortIntent(ctx context.Context, fileID int64) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		var mutationID sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT forward_mutation_id FROM checkpoint_files WHERE id = ?`, fileID).Scan(&mutationID); err != nil {
			return err
		}
		if mutationID.Valid {
			_, forward, err := s.boundForwardTx(ctx, tx, fileID)
			if err != nil {
				return err
			}
			if forward.appliedJSON != nil {
				return errors.New("golem: cannot abort completed evidence")
			}
		}
		// Remove the reference first, then its definitely unused intent. Recovery
		// instead uses recoverDropIntent and preserves unresolved evidence.
		res, err := tx.ExecContext(ctx,
			`DELETE FROM checkpoint_files WHERE id = ? AND applied = 0 AND inverse_mutation_id IS NULL
			 AND checkpoint_id IN (SELECT id FROM checkpoints WHERE state = ?)`, fileID, checkpointOpen)
		if err != nil {
			return fmt.Errorf("golem: abort intent: %w", err)
		}
		if err := requireOneRow(res, "abort intent"); err != nil {
			return err
		}
		if mutationID.Valid {
			if _, err := tx.ExecContext(ctx, `DELETE FROM mutation_approvals WHERE mutation_id = ?
			 AND NOT EXISTS (SELECT 1 FROM checkpoint_files WHERE forward_mutation_id = ? OR inverse_mutation_id = ?)`, mutationID.String, mutationID.String, mutationID.String); err != nil {
				return fmt.Errorf("golem: abort approval: %w", err)
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM mutation_receipts WHERE mutation_id = ? AND applied_json IS NULL
			 AND NOT EXISTS (SELECT 1 FROM checkpoint_files WHERE forward_mutation_id = ? OR inverse_mutation_id = ?)`, mutationID.String, mutationID.String, mutationID.String)
			if err != nil {
				return fmt.Errorf("golem: abort evidence: %w", err)
			}
			return requireOneRow(res, "abort evidence")
		}
		return nil
	})
}

// seal completes the turn's checkpoint: it requires zero unapplied intents,
// deletes an all-aborted empty checkpoint instead of publishing it, applies
// count retention in the same transaction, and conditionally transitions
// open -> completed. It returns the number of distinct files with applied
// mutations in the sealed checkpoint (0 when an all-aborted checkpoint was
// deleted or nothing committed).
func (s *checkpointStore) seal(ctx context.Context, cpID int64) (int, error) {
	appliedFiles := 0
	err := s.execTx(ctx, func(tx *sql.Tx) error {
		var total, unapplied, distinctFiles int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(SUM(1 - applied), 0),
			        COUNT(DISTINCT CASE WHEN applied = 1 THEN path END)
			 FROM checkpoint_files WHERE checkpoint_id = ?`, cpID).Scan(&total, &unapplied, &distinctFiles); err != nil {
			return fmt.Errorf("golem: checkpoint seal count: %w", err)
		}
		if unapplied > 0 {
			return fmt.Errorf("golem: checkpoint seal %d: %d unapplied intent(s)", cpID, unapplied)
		}
		if total == 0 {
			appliedFiles = 0
			return deleteCheckpointTx(ctx, tx, cpID, checkpointOpen)
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE checkpoints SET state = ? WHERE id = ? AND state = ?`,
			checkpointCompleted, cpID, checkpointOpen)
		if err != nil {
			return fmt.Errorf("golem: checkpoint seal %d: %w", cpID, err)
		}
		if err := requireOneRow(res, fmt.Sprintf("seal %d", cpID)); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM checkpoints WHERE state = ?
			 ORDER BY id DESC LIMIT -1 OFFSET ?`, checkpointCompleted, s.maxCheckpoints)
		if err != nil {
			return fmt.Errorf("golem: checkpoint count retention: %w", err)
		}
		var victims []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return fmt.Errorf("golem: checkpoint count retention scan: %w", err)
			}
			victims = append(victims, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("golem: checkpoint count retention rows: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("golem: checkpoint count retention close: %w", err)
		}
		for _, id := range victims {
			if err := deleteCheckpointTx(ctx, tx, id, checkpointCompleted); err != nil {
				return err
			}
		}
		appliedFiles = distinctFiles
		return nil
	})
	if err != nil && !checkpointCommitted(err) {
		return 0, err
	}
	return appliedFiles, err
}

// markUndoing commits undo intent for the given checkpoints in one
// transaction, requiring every row to transition completed -> undoing. After
// this they are never pruned and survive crashes until fully restored.
func (s *checkpointStore) markUndoing(ctx context.Context, ids []int64) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			res, err := tx.ExecContext(ctx,
				`UPDATE checkpoints SET state = ? WHERE id = ? AND state = ?`,
				checkpointUndoing, id, checkpointCompleted)
			if err != nil {
				return fmt.Errorf("golem: checkpoint mark undoing %d: %w", id, err)
			}
			if err := requireOneRow(res, fmt.Sprintf("mark undoing %d", id)); err != nil {
				return err
			}
		}
		return nil
	})
}

// deleteRestored deletes an undoing checkpoint only when a guard query proves
// zero applied rows remain unrestored — the guard, not the caller's belief,
// decides (a crash between a restore and its flag must never orphan work).
func (s *checkpointStore) deleteRestored(ctx context.Context, cpID int64) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		var pending int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM checkpoint_files
			 WHERE checkpoint_id = ? AND applied = 1 AND restored = 0`, cpID).Scan(&pending); err != nil {
			return fmt.Errorf("golem: checkpoint delete pending: %w", err)
		}
		if pending > 0 {
			return fmt.Errorf("golem: checkpoint %d has %d unrestored file(s)", cpID, pending)
		}
		return deleteCheckpointTx(ctx, tx, cpID, checkpointUndoing)
	})
}

// list returns this workspace's checkpoints newest first with file counts and
// prior-content byte totals.
func (s *checkpointStore) list(ctx context.Context) ([]checkpointInfo, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, c.created_at, c.goal, c.state,
		        COUNT(f.id), COALESCE(SUM(LENGTH(f.prior_content)), 0)
		 FROM checkpoints c LEFT JOIN checkpoint_files f ON f.checkpoint_id = c.id
		 GROUP BY c.id ORDER BY c.id DESC`)
	if err != nil {
		return nil, fmt.Errorf("golem: checkpoint list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []checkpointInfo
	for rows.Next() {
		var in checkpointInfo
		var created, state string
		if err := rows.Scan(&in.id, &created, &in.goal, &state, &in.files, &in.bytes); err != nil {
			return nil, fmt.Errorf("golem: checkpoint list scan: %w", err)
		}
		in.state = checkpointState(state)
		if in.createdAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return nil, fmt.Errorf("golem: checkpoint list time: %w", err)
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("golem: checkpoint list rows: %w", err)
	}
	return out, nil
}

// loadGroups loads checkpoint groups in the given state, newest checkpoint
// first, files in reverse mutation order, up to limit (0 = no limit).
// appliedOnly excludes write-ahead intents that never landed — undo consumes
// only applied rows; startup reconciliation reads everything.
func (s *checkpointStore) loadGroups(ctx context.Context, state checkpointState, limit int, appliedOnly bool) ([]checkpointGroup, error) {
	q := `SELECT id, goal FROM checkpoints WHERE state = ? ORDER BY id DESC`
	args := []any{state}
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("golem: checkpoint load: %w", err)
	}
	var groups []checkpointGroup
	for rows.Next() {
		g := checkpointGroup{state: state}
		if err := rows.Scan(&g.id, &g.goal); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("golem: checkpoint load scan: %w", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("golem: checkpoint load rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("golem: checkpoint load close: %w", err)
	}
	for i := range groups {
		if groups[i].files, err = s.loadFiles(ctx, groups[i].id, appliedOnly); err != nil {
			return nil, err
		}
	}
	return groups, nil
}

func (s *checkpointStore) loadFiles(ctx context.Context, cpID int64, appliedOnly bool) ([]checkpointFile, error) {
	return s.queryFiles(ctx, cpID, appliedOnly, true)
}

var errCheckpointMetadata = errors.New("golem: invalid stored checkpoint metadata")

// loadFileMetadata omits prior-content blobs for checkpoint listings. Invalid
// modes return the rows plus errCheckpointMetadata so the listing can still
// authenticate their references and attribute the metadata fault to this group.
func (s *checkpointStore) loadFileMetadata(ctx context.Context, cpID int64, appliedOnly bool) ([]checkpointFile, error) {
	return s.queryFiles(ctx, cpID, appliedOnly, false)
}

func (s *checkpointStore) queryFiles(ctx context.Context, cpID int64, appliedOnly, withContent bool) ([]checkpointFile, error) {
	content := "NULL"
	if withContent {
		content = "prior_content"
	}
	q := `SELECT id, path, ` + content + `, prior_hash, existed, after_hash, applied, restored, after_mode, forward_mutation_id, inverse_mutation_id
	      FROM checkpoint_files WHERE checkpoint_id = ?`
	if appliedOnly {
		q += ` AND applied = 1`
	}
	q += ` ORDER BY id DESC`
	rows, err := s.db.QueryContext(ctx, q, cpID)
	if err != nil {
		return nil, fmt.Errorf("golem: checkpoint files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []checkpointFile
	var metadataErr error
	for rows.Next() {
		var f checkpointFile
		var existed, applied, restored int
		var afterMode sql.NullInt64
		var forward, inverse sql.NullString
		if err := rows.Scan(&f.id, &f.path, &f.priorContent, &f.priorHash,
			&existed, &f.afterHash, &applied, &restored, &afterMode, &forward, &inverse); err != nil {
			return nil, fmt.Errorf("golem: checkpoint files scan: %w", err)
		}
		f.forwardMutationID, f.inverseMutationID = forward, inverse
		f.existed, f.applied, f.restored = existed != 0, applied != 0, restored != 0
		if afterMode.Valid {
			if afterMode.Int64 < 0 || afterMode.Int64 > 0o777 {
				metadataErr = fmt.Errorf("%w: mode", errCheckpointMetadata)
				if withContent {
					return nil, metadataErr
				}
			} else {
				f.trackedMode = true
				f.afterMode = fs.FileMode(afterMode.Int64)
			}
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("golem: checkpoint files rows: %w", err)
	}
	return out, metadataErr
}

// newestCompleted loads the n newest completed checkpoints (applied rows only)
// for undo.
func (s *checkpointStore) newestCompleted(ctx context.Context, n int) ([]checkpointGroup, error) {
	return s.loadGroups(ctx, checkpointCompleted, n, true)
}

// undoingGroups loads every interrupted-undo checkpoint, newest first.
func (s *checkpointStore) undoingGroups(ctx context.Context) ([]checkpointGroup, error) {
	return s.loadGroups(ctx, checkpointUndoing, 0, true)
}

// checkpointQueryObserver, when set, is told of every countState query. It is
// nil in production; a test sets it to see a query whose result is discarded.
var checkpointQueryObserver func(op string)

// countState reports how many checkpoints sit in the given state.
func (s *checkpointStore) countState(ctx context.Context, state checkpointState) (int, error) {
	if checkpointQueryObserver != nil {
		checkpointQueryObserver("count " + string(state))
	}
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM checkpoints WHERE state = ?`, state).Scan(&n); err != nil {
		return 0, fmt.Errorf("golem: checkpoint count %s: %w", state, err)
	}
	return n, nil
}

// checkpointSummaryState classifies whether checkpoint counts are known.
// Zero value (checkpointSummaryUnset) means no summary was recorded (used by
// narrow test sessions that never run startup).
type checkpointSummaryState int

const (
	checkpointSummaryUnset checkpointSummaryState = iota
	checkpointSummaryAvailable
	checkpointSummaryUnavailable
)

// checkpointSummary holds one snapshot or live count of checkpoint states.
type checkpointSummary struct {
	state     checkpointSummaryState
	completed int
	undoing   int
	open      int
}

// countSummary counts completed, undoing, and open checkpoints in one query,
// refusing unknown or NULL state rows.
func (s *checkpointStore) countSummary(ctx context.Context) (checkpointSummary, error) {
	if checkpointQueryObserver != nil {
		checkpointQueryObserver("count " + string(checkpointUndoing))
	}
	var completed, undoing, open, invalid int
	err := s.db.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN state = 'completed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'undoing' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'open' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state IS NULL OR state NOT IN ('open', 'completed', 'undoing') THEN 1 ELSE 0 END), 0)
		FROM checkpoints`).Scan(&completed, &undoing, &open, &invalid)
	if err != nil {
		return checkpointSummary{state: checkpointSummaryUnavailable}, fmt.Errorf("golem: checkpoint summary: %w", err)
	}
	if invalid > 0 {
		return checkpointSummary{state: checkpointSummaryUnavailable}, fmt.Errorf("golem: checkpoint summary: %d row(s) with invalid state", invalid)
	}
	return checkpointSummary{
		state:     checkpointSummaryAvailable,
		completed: completed,
		undoing:   undoing,
		open:      open,
	}, nil
}

type checkpointSnapshotStatus int

const (
	checkpointSnapshotOK checkpointSnapshotStatus = iota
	checkpointSnapshotMissing
	checkpointSnapshotBusy
	checkpointSnapshotUnavailable
)

// withCheckpointSnapshot opens this workspace's checkpoint store read-only
// using sqlitedsn.Snapshot under a short nonblocking shared flock on an
// existing .lock file, never creating or chmodding any file. It reuses
// audit_store.go's identity, regular-file, and nonempty WAL/journal checks,
// adds private mode/ownership and outside-workspace checks, skips
// integrity_check, verifies supported schema v3..v5, and rejects concurrent
// store mutation.
func withCheckpointSnapshot(ctx context.Context, getenv func(string) string, root string, fn func(*checkpointStore) error) (checkpointSnapshotStatus, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	canonical, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return checkpointSnapshotUnavailable, err
	}
	path, err := checkpointDBPath(getenv, canonical)
	if err != nil {
		return checkpointSnapshotUnavailable, err
	}
	if strings.HasPrefix(path, "//") || strings.HasPrefix(path, `\\`) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint path uses unsupported UNC prefix")
	}
	if err := validatePathOutsideWorkspace(path, canonical); err != nil {
		return checkpointSnapshotUnavailable, err
	}
	dirRaw := strings.TrimSuffix(path, filepath.Base(path))
	leafDir := strings.TrimRight(dirRaw, `/\`)
	if leafDir == "" {
		leafDir = dirRaw
	}
	preDir, preErr := os.Lstat(leafDir)
	if preErr != nil && !errors.Is(preErr, os.ErrNotExist) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint directory is unsafe")
	}
	if preErr == nil && (!preDir.IsDir() || preDir.Mode()&os.ModeSymlink != 0 || !checkpointOwnerAndModeOK(preDir)) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint directory is unsafe")
	}
	lease, err := acquireSharedFlockIfExists(path + ".lock")
	if err != nil {
		if errors.Is(err, errIndexWriterLeaseHeld) {
			return checkpointSnapshotBusy, err
		}
		return checkpointSnapshotUnavailable, err
	}
	if lease != nil {
		defer func() { _ = lease.Close() }()
	}
	before, err := observeAuditStore(path)
	if err != nil {
		return checkpointSnapshotUnavailable, err
	}
	if before.dir != nil {
		linfo, lerr := os.Lstat(leafDir)
		if lerr != nil || !linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(linfo, before.dir) || !checkpointOwnerAndModeOK(before.dir) {
			return checkpointSnapshotUnavailable, errors.New("golem: checkpoint directory is unsafe")
		}
	}
	if before.files[0] == nil {
		for _, sidecar := range before.files[1:] {
			if sidecar != nil {
				return checkpointSnapshotUnavailable, errors.New("golem: checkpoint sidecar present without database")
			}
		}
		return checkpointSnapshotMissing, nil
	}
	if before.dir == nil || !checkpointOwnerAndModeOK(before.dir) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint directory is unsafe")
	}
	for _, fi := range before.files {
		if fi != nil && (!fi.Mode().IsRegular() || !checkpointOwnerAndModeOK(fi)) {
			return checkpointSnapshotUnavailable, errors.New("golem: checkpoint file is unsafe")
		}
	}
	for _, i := range []int{1, 3} {
		if before.files[i] != nil && before.files[i].Size() > 0 {
			return checkpointSnapshotUnavailable, errors.New("golem: checkpoint store has nonempty journal")
		}
	}
	t, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot})
	if err != nil {
		return checkpointSnapshotUnavailable, err
	}
	return withCheckpointSnapshotTarget(ctx, path, canonical, before, t, fn)
}

func withCheckpointSnapshotTarget(ctx context.Context, path, canonical string, before auditStoreObservation, t sqlitedsn.Target, fn func(*checkpointStore) error) (status checkpointSnapshotStatus, retErr error) {
	if err := validatePathOutsideWorkspace(t.Disk, canonical); err != nil {
		return checkpointSnapshotUnavailable, err
	}
	fileInfo, err := os.Lstat(t.Disk)
	if err != nil || !fileInfo.Mode().IsRegular() || !os.SameFile(fileInfo, before.files[0]) || !checkpointOwnerAndModeOK(fileInfo) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint file changed before open")
	}
	dirInfo, err := os.Stat(filepath.Dir(t.Disk))
	if err != nil || !os.SameFile(dirInfo, before.dir) || !checkpointOwnerAndModeOK(dirInfo) {
		return checkpointSnapshotUnavailable, errors.New("golem: checkpoint directory changed before open")
	}
	db, err := sql.Open("sqlite", t.DSN)
	if err != nil {
		return checkpointSnapshotUnavailable, err
	}
	db.SetMaxOpenConns(1)
	defer func() {
		after, afterErr := observeAuditStore(path)
		if afterErr != nil || !auditStoreUnchanged(before, after) {
			status = checkpointSnapshotUnavailable
			retErr = errors.Join(retErr, afterErr, errors.New("golem: checkpoint store changed during snapshot"))
		}
	}()
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			status = checkpointSnapshotUnavailable
			retErr = errors.Join(retErr, closeErr)
		}
	}()
	if err := sqlitedsn.CheckMainFile(ctx, db, t.Disk); err != nil {
		return checkpointSnapshotUnavailable, err
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return checkpointSnapshotUnavailable, err
	}
	if version < 3 || version > checkpointSchemaVersion {
		return checkpointSnapshotUnavailable, &checkpointSchemaError{path: t.Disk, version: version, newest: checkpointSchemaVersion}
	}
	snap := &checkpointStore{
		db:            db,
		dbPath:        t.Disk,
		workspaceHash: agenttools.ContentHash([]byte(canonical)),
	}
	if err := fn(snap); err != nil {
		return checkpointSnapshotUnavailable, err
	}
	return checkpointSnapshotOK, nil
}

// peekCheckpointSummary inspects this workspace's checkpoint counts without
// creating files or acquiring a writer lease. A missing DB reports 0; busy,
// unsafe, unsupported, or unrecovered (open > 0 or undoing > 0) stores report
// unavailable rather than fabricating 0.
func peekCheckpointSummary(ctx context.Context, getenv func(string) string, root string) checkpointSummary {
	var sum checkpointSummary
	status, err := withCheckpointSnapshot(ctx, getenv, root, func(s *checkpointStore) error {
		var cerr error
		sum, cerr = s.countSummary(ctx)
		return cerr
	})
	switch status {
	case checkpointSnapshotMissing:
		return checkpointSummary{state: checkpointSummaryAvailable}
	case checkpointSnapshotOK:
		if err != nil {
			return checkpointSummary{state: checkpointSummaryUnavailable}
		}
		if sum.open > 0 || sum.undoing > 0 {
			return checkpointSummary{
				state:     checkpointSummaryUnavailable,
				completed: sum.completed,
				undoing:   sum.undoing,
				open:      sum.open,
			}
		}
		return sum
	default:
		return checkpointSummary{state: checkpointSummaryUnavailable}
	}
}

// checkpointReceipt is the sole stored whole-envelope representation. Sequence
// orders a bounded scan, not timestamps; gaps do not prove ledger completeness.
type checkpointReceipt struct {
	sequence    int64
	mutationID  string
	intentJSON  []byte
	appliedJSON []byte
	// Decoded once by the SQL read helper, then consumed read-only. These are
	// structural checks of this read's bytes, never cached signature authority.
	intent  agenttools.MutationReceipt
	applied *agenttools.MutationReceipt
}

func decodeStoredMutationReceipt(raw []byte) (agenttools.MutationReceipt, error) {
	receipt, err := agenttools.DecodeMutationReceipt(raw)
	if err != nil {
		return agenttools.MutationReceipt{}, err
	}
	canonical, err := signing.MarshalCanonical(receipt)
	if err != nil {
		return agenttools.MutationReceipt{}, err
	}
	if !bytes.Equal(raw, canonical) {
		return agenttools.MutationReceipt{}, errors.New("golem: noncanonical stored mutation receipt")
	}
	return receipt, nil
}

func matchingAppliedReceipt(intent, applied agenttools.MutationReceipt) error {
	a, b := intent.Body, applied.Body
	if a.Kind != "intent" || b.Kind != "applied" || intent.Signature.Alg != applied.Signature.Alg || intent.Signature.KeyID != applied.Signature.KeyID {
		return errors.New("golem: applied receipt does not match intent")
	}
	if (a.AfterMode == nil) != (b.AfterMode == nil) || a.AfterMode != nil && *a.AfterMode != *b.AfterMode {
		return errors.New("golem: applied receipt mode differs from intent")
	}
	b.Kind, b.Timestamp, b.AfterMode = a.Kind, a.Timestamp, a.AfterMode
	if a != b {
		return errors.New("golem: applied receipt body differs from intent")
	}
	return nil
}

func decodeCheckpointReceipt(entry *checkpointReceipt) error {
	intent, err := decodeStoredMutationReceipt(entry.intentJSON)
	if err != nil {
		return err
	}
	if intent.Body.Kind != "intent" || intent.Body.MutationID != entry.mutationID {
		return errors.New("golem: ledger intent identity mismatch")
	}
	if entry.appliedJSON != nil {
		applied, err := decodeStoredMutationReceipt(entry.appliedJSON)
		if err != nil {
			return err
		}
		if err := matchingAppliedReceipt(intent, applied); err != nil {
			return err
		}
		entry.applied = &applied
	}
	entry.intent = intent
	return nil
}

func scanCheckpointReceipt(row interface{ Scan(...any) error }) (checkpointReceipt, error) {
	var entry checkpointReceipt
	if err := row.Scan(&entry.sequence, &entry.mutationID, &entry.intentJSON, &entry.appliedJSON); err != nil {
		return checkpointReceipt{}, err
	}
	if err := decodeCheckpointReceipt(&entry); err != nil {
		return checkpointReceipt{}, err
	}
	return entry, nil
}

// checkpointApproval holds one stored adjacent write-approval provenance
// envelope (v1 or v2) keyed by mutation_id (ADR 0005, ADR 0006).
type checkpointApproval struct {
	mutationID   string
	approvalJSON []byte
	approval     agenttools.MutationApprovalRecord
}

func decodeStoredMutationApproval(raw []byte) (agenttools.MutationApprovalRecord, error) {
	approval, err := agenttools.DecodeMutationApprovalAny(raw)
	if err != nil {
		return agenttools.MutationApprovalRecord{}, err
	}
	canonical, err := signing.MarshalCanonical(approval)
	if err != nil {
		return agenttools.MutationApprovalRecord{}, err
	}
	if !bytes.Equal(raw, canonical) {
		return agenttools.MutationApprovalRecord{}, errors.New("golem: noncanonical stored mutation approval")
	}
	return approval, nil
}

func (s *checkpointStore) schemaVersion(ctx context.Context) (int, error) {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, err
	}
	return version, nil
}

func (s *checkpointStore) hasApprovalTable(ctx context.Context) (bool, error) {
	version, err := s.schemaVersion(ctx)
	if err != nil {
		return false, err
	}
	return version >= 4, nil
}

// validateApprovalTableStructure verifies that every retained
// mutation_approvals row has valid key/payload types, unique mutation_id,
// and binds an existing mutation_receipts row.
func (s *checkpointStore) validateApprovalTableStructure(ctx context.Context) error {
	var bad bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mutation_approvals WHERE typeof(mutation_id)!='text' OR approval_json IS NULL)
 OR EXISTS(SELECT 1 FROM mutation_approvals GROUP BY mutation_id HAVING COUNT(*)>1)
 OR EXISTS(SELECT 1 FROM mutation_approvals a LEFT JOIN mutation_receipts r ON r.mutation_id=a.mutation_id WHERE r.mutation_id IS NULL)`).Scan(&bad)
	if err != nil {
		return err
	}
	if bad {
		return errors.New("golem: mutation approvals contain orphaned or invalid rows")
	}
	return nil
}

// loadApprovals fetches adjacent approval provenance records (v1 or v2) for a
// bounded page of mutation IDs. Missing IDs (legacy v1 receipts) are omitted.
// A v2 row found in a store below schema v5 fails closed (ADR 0006).
func (s *checkpointStore) loadApprovals(ctx context.Context, ids []string) (map[string]checkpointApproval, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 1000 {
		return nil, errors.New("golem: approval lookup requires at most 1000 IDs")
	}
	version, err := s.schemaVersion(ctx)
	if err != nil {
		return nil, err
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := s.db.QueryContext(ctx, `SELECT mutation_id, approval_json
	 FROM mutation_approvals WHERE mutation_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]checkpointApproval, len(ids))
	for rows.Next() {
		var entry checkpointApproval
		if err := rows.Scan(&entry.mutationID, &entry.approvalJSON); err != nil {
			return nil, err
		}
		approval, err := decodeStoredMutationApproval(entry.approvalJSON)
		if err != nil {
			return nil, err
		}
		if approval.Version > agenttools.MutationApprovalVersionV1 && version < checkpointSchemaVersion {
			return nil, fmt.Errorf("golem: mutation approval v%d requires checkpoint schema v%d (store is v%d)", approval.Version, checkpointSchemaVersion, version)
		}
		if approval.Body.MutationID != entry.mutationID {
			return nil, errors.New("golem: ledger approval identity mismatch")
		}
		entry.approval = approval
		out[entry.mutationID] = entry
	}
	return out, rows.Err()
}

func (s *checkpointStore) loadReceipt(ctx context.Context, mutationID string) (checkpointReceipt, error) {
	return scanCheckpointReceipt(s.db.QueryRowContext(ctx, `SELECT sequence, mutation_id, intent_json, applied_json FROM mutation_receipts WHERE mutation_id = ?`, mutationID))
}

// loadReceipts fetches a bounded page's referenced originals in one query.
// Missing IDs are omitted; callers must still authenticate and bind each result.
func (s *checkpointStore) loadReceipts(ctx context.Context, ids []string) ([]checkpointReceipt, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 1000 {
		return nil, errors.New("golem: receipt lookup requires at most 1000 IDs")
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := s.db.QueryContext(ctx, `SELECT sequence, mutation_id, intent_json, applied_json
	 FROM mutation_receipts WHERE mutation_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []checkpointReceipt
	for rows.Next() {
		entry, err := scanCheckpointReceipt(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func loadReceiptTx(ctx context.Context, tx *sql.Tx, mutationID string) (checkpointReceipt, error) {
	return scanCheckpointReceipt(tx.QueryRowContext(ctx, `SELECT sequence, mutation_id, intent_json, applied_json FROM mutation_receipts WHERE mutation_id = ?`, mutationID))
}

// scanReceipts is metadata-only and starts at the independent ledger, so pruning
// or completed undo never hides evidence. Authentication belongs to the caller.
func (s *checkpointStore) scanReceipts(ctx context.Context, afterSequence int64, limit int) ([]checkpointReceipt, error) {
	if afterSequence < 0 || limit < 1 || limit > 1000 {
		return nil, errors.New("golem: receipt scan requires nonnegative cursor and limit 1..1000")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT sequence, mutation_id, intent_json, applied_json
	 FROM mutation_receipts WHERE sequence > ? ORDER BY sequence ASC LIMIT ?`, afterSequence, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []checkpointReceipt
	for rows.Next() {
		entry, err := scanCheckpointReceipt(rows)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (s *checkpointStore) bindForwardReceipt(f checkpointFile, intent agenttools.MutationReceipt) error {
	body := intent.Body
	beforeHash := "absent"
	if f.existed {
		beforeHash = f.priorHash
	}
	if body.Kind != "intent" || body.UndoOf != "" || body.WorkspaceHash != s.workspaceHash || body.Path != f.path || body.BeforeHash != beforeHash || body.AfterHash != f.afterHash || (body.AfterMode != nil) != f.trackedMode || body.AfterMode != nil && fs.FileMode(*body.AfterMode) != f.afterMode {
		return errors.New("golem: forward intent does not bind checkpoint metadata")
	}
	return nil
}

func (s *checkpointStore) boundForwardTx(ctx context.Context, tx *sql.Tx, fileID int64) (checkpointFile, checkpointReceipt, error) {
	var f checkpointFile
	var mode sql.NullInt64
	var forward, inverse sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, path, prior_hash, existed, after_hash, after_mode, forward_mutation_id, inverse_mutation_id
	 FROM checkpoint_files WHERE id = ?`, fileID).Scan(&f.id, &f.path, &f.priorHash, &f.existed, &f.afterHash, &mode, &forward, &inverse)
	if err != nil {
		return f, checkpointReceipt{}, err
	}
	if mode.Valid && (mode.Int64 < 0 || mode.Int64 > 0o777) {
		return f, checkpointReceipt{}, errors.New("golem: invalid stored checkpoint mode")
	}
	f.afterMode, f.trackedMode = fs.FileMode(mode.Int64), mode.Valid
	f.forwardMutationID, f.inverseMutationID = forward, inverse
	if !forward.Valid || forward.String == "" {
		return f, checkpointReceipt{}, errors.New("golem: checkpoint has no verifiable forward intent")
	}
	if inverse.Valid && inverse.String == "" {
		return f, checkpointReceipt{}, errors.New("golem: checkpoint has an invalid inverse reference")
	}
	entry, err := loadReceiptTx(ctx, tx, forward.String)
	if err != nil {
		return f, entry, err
	}
	intent, err := decodeStoredMutationReceipt(entry.intentJSON)
	if err != nil {
		return f, entry, err
	}
	return f, entry, s.bindForwardReceipt(f, intent)
}

func boundInverseTx(ctx context.Context, tx *sql.Tx, forward checkpointReceipt, inverseID string) (checkpointReceipt, error) {
	entry, err := loadReceiptTx(ctx, tx, inverseID)
	if err != nil {
		return entry, err
	}
	original, err := decodeStoredMutationReceipt(forward.intentJSON)
	if err != nil {
		return entry, err
	}
	inverse, err := decodeStoredMutationReceipt(entry.intentJSON)
	if err != nil {
		return entry, err
	}
	if err := bindInverseReceipt(original, inverse); err != nil {
		return entry, err
	}
	return entry, nil
}

func bindInverseReceipt(forward, inverse agenttools.MutationReceipt) error {
	f, i := forward.Body, inverse.Body
	if f.Kind != "intent" || f.UndoOf != "" || i.Kind != "intent" || i.UndoOf != f.MutationID || i.WorkspaceHash != f.WorkspaceHash || i.Path != f.Path || i.BeforeHash != f.AfterHash || i.AfterHash != f.BeforeHash || i.AfterMode != nil {
		return errors.New("golem: inverse intent does not reverse forward intent")
	}
	return nil
}

func commitReceiptTx(ctx context.Context, tx *sql.Tx, entry checkpointReceipt, appliedJSON []byte) error {
	intent, err := decodeStoredMutationReceipt(entry.intentJSON)
	if err != nil {
		return err
	}
	applied, err := decodeStoredMutationReceipt(appliedJSON)
	if err != nil {
		return err
	}
	if err := matchingAppliedReceipt(intent, applied); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE mutation_receipts SET applied_json = ? WHERE mutation_id = ? AND applied_json IS NULL`, string(appliedJSON), entry.mutationID)
	if err != nil {
		return fmt.Errorf("golem: commit receipt: %w", err)
	}
	return requireOneRow(res, "commit receipt")
}

// commitSignedIntent atomically records observed evidence and snapshot progress.
func (s *checkpointStore) commitSignedIntent(ctx context.Context, fileID int64, appliedJSON []byte) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		_, entry, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		if err := commitReceiptTx(ctx, tx, entry, appliedJSON); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE checkpoint_files SET applied = 1 WHERE id = ? AND applied = 0
		 AND inverse_mutation_id IS NULL AND checkpoint_id IN (SELECT id FROM checkpoints WHERE state = ?)`, fileID, checkpointOpen)
		if err != nil {
			return err
		}
		return requireOneRow(res, "commit signed intent")
	})
}

// recoverCommitIntent preserves an uncertain forward as undoable bookkeeping;
// it never fabricates an observed applied receipt.
func (s *checkpointStore) recoverCommitIntent(ctx context.Context, fileID int64) error {
	return s.recoverForwardIntent(ctx, fileID, true)
}

// recoverDropIntent removes a snapshot whose target was already reached while
// retaining the unresolved intent. It is not a definite Abort.
func (s *checkpointStore) recoverDropIntent(ctx context.Context, fileID int64) error {
	return s.recoverForwardIntent(ctx, fileID, false)
}

func (s *checkpointStore) recoverForwardIntent(ctx context.Context, fileID int64, keep bool) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		_, entry, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		if entry.appliedJSON != nil {
			return errors.New("golem: recovery requires unconfirmed forward intent")
		}
		query := `DELETE FROM checkpoint_files`
		if keep {
			query = `UPDATE checkpoint_files SET applied = 1`
		}
		res, err := tx.ExecContext(ctx, query+` WHERE id = ? AND applied = 0 AND inverse_mutation_id IS NULL
		 AND checkpoint_id IN (SELECT id FROM checkpoints WHERE state = ?)`, fileID, checkpointOpen)
		if err != nil {
			return err
		}
		return requireOneRow(res, "recover forward intent")
	})
}

// prepareInverseIntent preserves previous unresolved attempts if a retry needs
// a new identity. Completed inverse evidence must be reconciled, never replaced.
func (s *checkpointStore) prepareInverseIntent(ctx context.Context, fileID int64, intentJSON []byte) error {
	return s.prepareInverseIntentWithApproval(ctx, fileID, intentJSON, nil)
}

// prepareInverseIntentWithApproval persists an inverse mutation intent and its
// optional adjacent signed approval provenance record atomically.
func (s *checkpointStore) prepareInverseIntentWithApproval(ctx context.Context, fileID int64, intentJSON, approvalJSON []byte) error {
	inverse, err := decodeStoredMutationReceipt(intentJSON)
	if err != nil {
		return err
	}
	if len(approvalJSON) > 0 {
		approval, err := decodeStoredMutationApproval(approvalJSON)
		if err != nil {
			return err
		}
		if approval.Version != agenttools.MutationApprovalVersionV1 {
			return fmt.Errorf("golem: mutation approval v%d writes are not enabled", approval.Version)
		}
		if err := agenttools.BindMutationApprovalAny(inverse, approval); err != nil {
			return err
		}
	}
	return s.execTx(ctx, func(tx *sql.Tx) error {
		f, forward, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		original, err := decodeStoredMutationReceipt(forward.intentJSON)
		if err != nil {
			return err
		}
		if err := bindInverseReceipt(original, inverse); err != nil {
			return err
		}
		if f.inverseMutationID.Valid {
			previous, err := boundInverseTx(ctx, tx, forward, f.inverseMutationID.String)
			if err != nil {
				return err
			}
			if previous.appliedJSON != nil {
				return errors.New("golem: completed inverse requires reconciliation")
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO mutation_receipts (mutation_id, intent_json) VALUES (?, ?)`, inverse.Body.MutationID, string(intentJSON)); err != nil {
			return err
		}
		if len(approvalJSON) > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mutation_approvals (mutation_id, approval_json) VALUES (?, ?)`, inverse.Body.MutationID, string(approvalJSON)); err != nil {
				return err
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE checkpoint_files SET inverse_mutation_id = ? WHERE id = ? AND applied = 1 AND restored = 0
		 AND checkpoint_id IN (SELECT id FROM checkpoints WHERE state = ?)`, inverse.Body.MutationID, fileID, checkpointUndoing)
		if err != nil {
			return err
		}
		return requireOneRow(res, "prepare inverse intent")
	})
}

func (s *checkpointStore) commitInverseIntent(ctx context.Context, fileID int64, appliedJSON []byte) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		f, forward, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		inverse, err := boundInverseTx(ctx, tx, forward, f.inverseMutationID.String)
		if err != nil {
			return err
		}
		if err := commitReceiptTx(ctx, tx, inverse, appliedJSON); err != nil {
			return err
		}
		return markSignedRestoredTx(ctx, tx, fileID)
	})
}

func markSignedRestoredTx(ctx context.Context, tx *sql.Tx, fileID int64) error {
	res, err := tx.ExecContext(ctx, `UPDATE checkpoint_files SET restored = 1 WHERE id = ? AND applied = 1 AND restored = 0
	 AND checkpoint_id IN (SELECT id FROM checkpoints WHERE state = ?)`, fileID, checkpointUndoing)
	if err != nil {
		return err
	}
	return requireOneRow(res, "restore signed intent")
}

// recoverRestored records an already-reached target, after caller authentication
// and filesystem guards. Missing/incomplete inverse evidence stays unconfirmed.
func (s *checkpointStore) recoverRestored(ctx context.Context, fileID int64) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		f, forward, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		if f.inverseMutationID.Valid {
			if _, err := boundInverseTx(ctx, tx, forward, f.inverseMutationID.String); err != nil {
				return err
			}
		}
		return markSignedRestoredTx(ctx, tx, fileID)
	})
}

// reconcileInverseIntent binds retained completed inverse evidence to the row
// and records progress without filesystem mutation or new evidence. A different
// unresolved inverse remains in the ledger after its reference is replaced.
func (s *checkpointStore) reconcileInverseIntent(ctx context.Context, fileID int64, inverseID string) error {
	return s.execTx(ctx, func(tx *sql.Tx) error {
		f, forward, err := s.boundForwardTx(ctx, tx, fileID)
		if err != nil {
			return err
		}
		if f.inverseMutationID.Valid {
			if _, err := boundInverseTx(ctx, tx, forward, f.inverseMutationID.String); err != nil {
				return err
			}
		}
		inverse, err := boundInverseTx(ctx, tx, forward, inverseID)
		if err != nil {
			return err
		}
		if inverse.appliedJSON == nil {
			return errors.New("golem: inverse receipt is unconfirmed")
		}
		res, err := tx.ExecContext(ctx, `UPDATE checkpoint_files SET inverse_mutation_id = ? WHERE id = ?`, inverseID, fileID)
		if err != nil {
			return err
		}
		if err := requireOneRow(res, "reconcile inverse reference"); err != nil {
			return err
		}
		return markSignedRestoredTx(ctx, tx, fileID)
	})
}
