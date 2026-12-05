// routing_feedback_sqlite.go provides the SQLite-backed RoutingFeedbackStore.
// Identical semantics to MemoryStore (validation, retention, atomic batch)
// but persistent and shareable across processes (e.g., the same workspace
// *sql.DB used by rag/, conversation/, fingerprint/).
//
// Constructor shape: caller-owned *sql.DB is the primary path
// (NewSQLiteFeedbackStore); OpenSQLiteFeedbackStore is a convenience for
// quick setup and tests that requires an explicit path argument
// (":memory:" is the only zero-arg-equivalent that must be spelled out).
package provider

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// Compile-time interface check.
var _ RoutingFeedbackStore = (*SQLiteFeedbackStore)(nil)

// SQLiteFeedbackStoreConfig configures a SQLiteFeedbackStore. Per-key
// retention knobs mirror MemoryStoreConfig so an operator switching
// stores does not change observable Get/Record/RecordBatch behavior.
type SQLiteFeedbackStoreConfig struct {
	// NeutralScore is returned by Get() when ScoredCount == 0. Zero value
	// selects DefaultNeutralScore (0.5). Out-of-range fails construction.
	NeutralScore float64

	// MaxRetainedSamples bounds per-key retention. 0 -> default 1000;
	// -1 -> unbounded; >0 -> explicit cap with FIFO eviction on overflow.
	MaxRetainedSamples int

	// MaxMetaKeys / MaxMetaValueBytes bound Meta. 0 -> defaults.
	MaxMetaKeys       int
	MaxMetaValueBytes int

	// ownDB is set internally by OpenSQLiteFeedbackStore; users of the
	// caller-owned constructor leave it false. Controls whether Close
	// closes the underlying *sql.DB.
	ownDB bool
}

// SQLiteFeedbackStore is the persistent RoutingFeedbackStore. Safe for
// concurrent use; SQLite serializes writes via the connection pool, and
// reads use a single SELECT per call.
type SQLiteFeedbackStore struct {
	db    *sql.DB
	cfg   resolvedConfig
	ownDB bool

	// closeOnce guards the conditional Close-the-DB path so that calling
	// Close twice on a store opened via OpenSQLiteFeedbackStore does not
	// double-close.
	closeOnce sync.Once

	// capHook, when non-nil, runs after runInTxBefore has capped busy_timeout
	// at each phase, with the connection or transaction the cap went through,
	// so a test can read back the value SQLite will use at BEGIN and at COMMIT
	// instead of inferring it from elapsed time (#693). Test seam (precedent:
	// queuedHook on slotAdmission); nil in production. Read unguarded: tests
	// set it before the store's first deadline-bearing write and never change
	// it afterward.
	capHook func(capPhase, sqlExecer)
}

// NewSQLiteFeedbackStore wraps a caller-owned *sql.DB. Runs the schema
// migrations; the caller retains responsibility for closing the DB.
//
// Concurrent migrations claim each version under SQLite's write lock. Each
// migrating connection needs a positive busy_timeout, for example via the
// modernc SQLite DSN parameter _pragma=busy_timeout(5000). A one-off PRAGMA
// configures only that connection, not replacements in the pool. A zero or
// expired timeout returns the underlying lock error. Cancellation is observed
// between statements; a waiting claim may take up to busy_timeout to return.
// Current-schema opens only read. Compatible unversioned tables are validated
// under the claim and receive missing baseline indexes without replacing rows
// or existing indexes.
//
// WAL is recommended for concurrent reads. Complete journal_mode setup before
// racing constructors: migration coordination does not serialize that setup.
// OpenSQLiteFeedbackStore sets busy_timeout in its DSN and uses a single
// connection; caller-owned handles retain their own connection configuration.
// Record and RecordBatch with a ctx deadline pin one pooled connection, lower
// its busy_timeout to the time left for the duration of the write, and restore
// it before returning the connection; a connection still inside a
// transaction, or whose busy_timeout restore fails, is closed instead, losing
// connection-local state such as TEMP tables.
func NewSQLiteFeedbackStore(ctx context.Context, db *sql.DB, cfg SQLiteFeedbackStoreConfig) (*SQLiteFeedbackStore, error) {
	if db == nil {
		return nil, errors.New("provider: SQLiteFeedbackStore requires non-nil *sql.DB")
	}
	resolved, err := resolveSQLiteConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := runFeedbackMigrations(ctx, db); err != nil {
		return nil, fmt.Errorf("provider: init routing feedback store: %w", err)
	}
	return &SQLiteFeedbackStore{db: db, cfg: resolved, ownDB: cfg.ownDB}, nil
}

// OpenSQLiteFeedbackStore opens a SQLite database at path (use ":memory:"
// for in-process tests; explicit empty string is rejected to avoid the
// default-string footgun) and returns a store that owns the *sql.DB.
// Close on this store closes the DB. path may be a file: URI. path is
// resolved once, at open, to the file SQLite opens for it, so a relative
// file: URI keeps naming that file after a working-directory change; inputs
// the resolver refuses (a vfs or repeated mode parameter, a NUL, a foreign
// host, a fragment) fail before anything is opened, and the open fails if
// SQLite's first connection reports another file. The open switches the
// database to WAL and fails if the connection cannot use it (immutable=1,
// nolock=1, or mode=ro on a rollback-journal file); for read-only access,
// open a *sql.DB yourself and pass it to NewSQLiteFeedbackStore.
func OpenSQLiteFeedbackStore(ctx context.Context, path string, cfg SQLiteFeedbackStoreConfig) (*SQLiteFeedbackStore, error) {
	if path == "" {
		return nil, errors.New("provider: OpenSQLiteFeedbackStore requires non-empty path; pass \":memory:\" explicitly")
	}
	// busy_timeout = 5000ms: bounded wait on a contended lock before giving up
	// with SQLITE_BUSY, instead of tight retry loops in the calling code.
	// Record and RecordBatch (runInTxBefore) and the WAL switch below
	// (EnableWAL) cap it to the time left on ctx's deadline; the migrations do
	// not. The DSN sets it on every connection: the WAL switch retries within
	// it when another opener races it, and database/sql replaces a connection
	// after a context-cancelled statement run outside a transaction. path is
	// resolved once: the DSN names the file SQLite opens for it, so a
	// relative file: URI stays on that file after a Chdir (#891).
	t, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite, Busy: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("provider: open sqlite %q: %w", path, err)
	}
	db, err := sql.Open("sqlite", t.DSN)
	if err != nil {
		return nil, fmt.Errorf("provider: open sqlite %q: %w", path, err)
	}
	// One connection serializes the low-rate routing-feedback writes and
	// keeps :memory: from opening a private database per connection.
	db.SetMaxOpenConns(1)

	// Verify that the first connection opened t.Disk ("" for none) before
	// switching to WAL or running migrations: a shared cache can hand a disk
	// URI another database of the same name (#891). Opening that connection
	// has already run the DSN's pragmas, so a caller's
	// _pragma=application_id=7 can write the header before this check.
	if err := sqlitedsn.CheckMainFile(ctx, db, t.Disk); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("provider: open sqlite %q: %w", path, err)
	}
	if path != ":memory:" {
		if err := sqlitedsn.EnableWAL(ctx, db); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("provider: set WAL mode: %w", err)
		}
	}
	cfg.ownDB = true
	store, err := NewSQLiteFeedbackStore(ctx, db, cfg)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the underlying *sql.DB if and only if the store opened
// it (via OpenSQLiteFeedbackStore). Stores constructed against a
// caller-owned *sql.DB leave Close as a no-op so the caller can manage
// its own lifecycle.
func (s *SQLiteFeedbackStore) Close() error {
	var err error
	s.closeOnce.Do(func() {
		if s.ownDB {
			err = s.db.Close()
		}
	})
	return err
}

func resolveSQLiteConfig(cfg SQLiteFeedbackStoreConfig) (resolvedConfig, error) {
	r := resolvedConfig{
		neutralScore:       cfg.NeutralScore,
		maxRetainedSamples: cfg.MaxRetainedSamples,
		maxMetaKeys:        cfg.MaxMetaKeys,
		maxMetaValueBytes:  cfg.MaxMetaValueBytes,
	}
	if r.neutralScore == 0 {
		r.neutralScore = DefaultNeutralScore
	}
	if r.maxRetainedSamples == 0 {
		r.maxRetainedSamples = DefaultMaxRetainedSamples
	}
	if r.maxMetaKeys == 0 {
		r.maxMetaKeys = DefaultMaxMetaKeys
	}
	if r.maxMetaValueBytes == 0 {
		r.maxMetaValueBytes = DefaultMaxMetaValueBytes
	}
	if err := validateNeutralScore(r.neutralScore); err != nil {
		return r, err
	}
	if r.maxRetainedSamples < -1 {
		return r, fmt.Errorf("provider: MaxRetainedSamples %d out of range; use -1 for unbounded", r.maxRetainedSamples)
	}
	if r.maxMetaKeys < 0 {
		return r, fmt.Errorf("provider: MaxMetaKeys %d out of range", r.maxMetaKeys)
	}
	if r.maxMetaValueBytes < 0 {
		return r, fmt.Errorf("provider: MaxMetaValueBytes %d out of range", r.maxMetaValueBytes)
	}
	return r, nil
}

// Get aggregates signals for key via a single SELECT. Returns a neutral
// aggregate when no rows exist.
func (s *SQLiteFeedbackStore) Get(ctx context.Context, key FeedbackKey) (agg Aggregate, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kind, strength, at_ns FROM routing_feedback_signals
		   WHERE provider = ? AND model = ? AND use_case = ?
		   ORDER BY at_ns ASC, id ASC`,
		key.Provider, key.Model, key.UseCase,
	)
	if err != nil {
		return Aggregate{}, fmt.Errorf("provider: SQLiteFeedbackStore.Get: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("provider: SQLiteFeedbackStore.Get close rows: %w", closeErr)
		}
	}()

	var (
		sum         float64
		scored      int
		sampleCount int
		latestAtNs  int64
	)
	for rows.Next() {
		var (
			kind     string
			strength sql.NullFloat64
			atNs     int64
		)
		if err := rows.Scan(&kind, &strength, &atNs); err != nil {
			return Aggregate{}, fmt.Errorf("provider: SQLiteFeedbackStore.Get scan: %w", err)
		}
		sampleCount++
		if atNs > latestAtNs {
			latestAtNs = atNs
		}
		var eff float64
		if strength.Valid {
			eff = strength.Float64
		} else {
			eff = defaultStrength[RoutingSignalKind(kind)]
		}
		if eff == 0 {
			continue
		}
		if eff < -1 {
			eff = -1
		} else if eff > 1 {
			eff = 1
		}
		sum += eff
		scored++
	}
	if err := rows.Err(); err != nil {
		return Aggregate{}, fmt.Errorf("provider: SQLiteFeedbackStore.Get rows: %w", err)
	}
	if sampleCount == 0 {
		return Aggregate{Score: s.cfg.neutralScore}, nil
	}
	updatedAt := time.Unix(0, latestAtNs)
	if scored == 0 {
		return Aggregate{Score: s.cfg.neutralScore, SampleCount: sampleCount, UpdatedAt: updatedAt}, nil
	}
	return Aggregate{
		Score:       0.5 + 0.5*(sum/float64(scored)),
		SampleCount: sampleCount,
		ScoredCount: scored,
		UpdatedAt:   updatedAt,
	}, nil
}

// Record persists a single signal. Validates the key/signal, defaults At
// to time.Now() when zero, and applies retention inside a transaction so
// reads cannot observe an over-cap state.
func (s *SQLiteFeedbackStore) Record(ctx context.Context, key FeedbackKey, sig FeedbackSignal) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if err := validateSignal(sig, s.cfg.maxMetaKeys, s.cfg.maxMetaValueBytes); err != nil {
		return err
	}
	stored := cloneSignal(sig)
	if stored.At.IsZero() {
		stored.At = time.Now()
	}
	return s.runInTx(ctx, func(tx *sql.Tx) error {
		if err := insertSignalTx(ctx, tx, key, stored); err != nil {
			return err
		}
		return applyRetentionTx(ctx, tx, key, s.cfg.maxRetainedSamples)
	})
}

// RecordBatch persists multiple signals as one atomic transition.
// Per-key FIFO retention is applied once per touched key after all
// inserts complete, still inside the same transaction.
func (s *SQLiteFeedbackStore) RecordBatch(ctx context.Context, items []FeedbackItem) error {
	if len(items) == 0 {
		return nil
	}
	cloned := make([]FeedbackItem, len(items))
	for i, item := range items {
		if err := validateKey(item.Key); err != nil {
			return err
		}
		if err := validateSignal(item.Signal, s.cfg.maxMetaKeys, s.cfg.maxMetaValueBytes); err != nil {
			return err
		}
		cloned[i] = FeedbackItem{Key: item.Key, Signal: cloneSignal(item.Signal)}
	}
	now := time.Now()
	for i := range cloned {
		if cloned[i].Signal.At.IsZero() {
			cloned[i].Signal.At = now
		}
	}
	return s.runInTx(ctx, func(tx *sql.Tx) error {
		touched := make(map[FeedbackKey]struct{}, len(cloned))
		for i := range cloned {
			if err := insertSignalTx(ctx, tx, cloned[i].Key, cloned[i].Signal); err != nil {
				return err
			}
			touched[cloned[i].Key] = struct{}{}
		}
		for k := range touched {
			if err := applyRetentionTx(ctx, tx, k, s.cfg.maxRetainedSamples); err != nil {
				return err
			}
		}
		return nil
	})
}

// sqlExecer is the ExecContext and QueryRowContext pair shared by *sql.Conn
// (the pinned connection before BEGIN) and *sql.Tx (the transaction before
// COMMIT).
type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// capPhase names the point in a deadline-bearing write at which runInTxBefore
// caps busy_timeout to the time left.
type capPhase string

const (
	capBeforeBegin  capPhase = "before BEGIN"
	capBeforeCommit capPhase = "before COMMIT"
)

func (s *SQLiteFeedbackStore) runInTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if deadline, ok := ctx.Deadline(); ok {
		return s.runInTxBefore(ctx, deadline, fn)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("provider: SQLiteFeedbackStore begin: %w", err)
	}
	// Defensive rollback covers the panic path (return early on success
	// commit). database/sql treats Rollback after Commit as a no-op, so
	// this is safe.
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("provider: SQLiteFeedbackStore commit: %w", err)
	}
	return nil
}

// runInTxBefore runs fn in one transaction whose SQLite lock waits end by
// deadline. modernc interrupts a statement when ctx expires, but SQLite's busy
// handler keeps sleeping for up to busy_timeout regardless, so a contended
// write could outlast the deadline by the whole timeout. The store pins a
// connection, lowers its busy_timeout to the time left before BEGIN (which
// takes the write lock itself under _txlock=immediate or exclusive), refreshes
// the cap before COMMIT, and restores it afterward. A statement in fn that must
// escalate its lock later (for example a rollback-journal cache spill) waits
// with the cap computed before BEGIN. Time spent waiting for a pooled
// connection comes out of the budget, but opening a new one runs the DSN
// pragmas under the DSN's own busy_timeout.
//
// The transaction runs under context.WithoutCancel so database/sql does not
// roll it back concurrently when ctx expires; statements in fn still use ctx
// and are interrupted. The store rolls back itself. A connection still inside
// a transaction after a failed rollback or COMMIT, or whose busy_timeout
// restore fails, is discarded instead of returning to the pool in an unknown
// state; SQLite may already have rolled back after an interrupted write, in
// which case the connection is kept.
func (s *SQLiteFeedbackStore) runInTxBefore(ctx context.Context, deadline time.Time, fn func(*sql.Tx) error) (err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("provider: SQLiteFeedbackStore conn: %w", err)
	}
	// Background, not ctx: this PRAGMA never touches the database file, and an
	// interrupt raised here by an expiring ctx would stay set on the connection
	// returned below, so database/sql's validity check would discard it (for
	// ":memory:", the whole database).
	var saved int64
	if err := conn.QueryRowContext(context.Background(), "PRAGMA busy_timeout").Scan(&saved); err != nil {
		_ = conn.Close()
		return fmt.Errorf("provider: SQLiteFeedbackStore read busy_timeout: %w", err)
	}
	var tx *sql.Tx
	committed, discard := false, false
	defer func() {
		if tx != nil && !committed {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				// Still inside a transaction: report and discard. Outside one,
				// SQLite already rolled back; drop only its "no transaction is
				// active" reply and keep any other rollback error visible.
				inTx := !outsideTx(conn)
				if inTx || !isNoTransactionError(rbErr) {
					err = errors.Join(err, fmt.Errorf("provider: SQLiteFeedbackStore rollback: %w", rbErr))
				}
				discard = inTx
			}
		}
		if !discard {
			if _, rsErr := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout = %d", saved)); rsErr != nil {
				err = errors.Join(err, fmt.Errorf("provider: SQLiteFeedbackStore restore busy_timeout: %w", rsErr))
				discard = true
			}
		}
		if discard {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()
	capBusy := func(phase capPhase, e sqlExecer) error {
		ms := min(max(time.Until(deadline).Milliseconds(), 0), saved)
		if _, err := e.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", ms)); err != nil {
			return fmt.Errorf("provider: SQLiteFeedbackStore cap busy_timeout: %w", err)
		}
		if s.capHook != nil {
			s.capHook(phase, e)
		}
		return nil
	}
	if err := capBusy(capBeforeBegin, conn); err != nil {
		return err
	}
	tx, err = conn.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return fmt.Errorf("provider: SQLiteFeedbackStore begin: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("provider: SQLiteFeedbackStore before commit: %w", err)
	}
	if err := capBusy(capBeforeCommit, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		// modernc rolls back after a failed COMMIT that left the connection
		// inside the transaction, but suppresses that rollback's error; keep
		// the connection only if it is now outside a transaction.
		discard = !outsideTx(conn)
		return fmt.Errorf("provider: SQLiteFeedbackStore commit: %w", err)
	}
	committed = true
	return nil
}

// outsideTx reports whether conn is in autocommit mode. SQLite can roll a
// transaction back by itself when a write is interrupted or fails with
// SQLITE_FULL, SQLITE_IOERR, or SQLITE_NOMEM; ROLLBACK then reports that no
// transaction is active. BEGIN succeeds only outside a transaction.
func outsideTx(conn *sql.Conn) bool {
	if _, err := conn.ExecContext(context.Background(), "BEGIN"); err != nil {
		return false
	}
	_, err := conn.ExecContext(context.Background(), "ROLLBACK")
	return err == nil
}

// isNoTransactionError reports whether err is SQLite's reply to a ROLLBACK
// with no transaction active (primary code SQLITE_ERROR), as opposed to an
// I/O or other failure worth surfacing.
func isNoTransactionError(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_ERROR
}

// insertSignalTx writes one signal row. Meta is marshalled to JSON; the
// caller has already enforced the key-count / value-byte limits via
// validateSignal so json.Marshal cannot exceed the column expectations.
func insertSignalTx(ctx context.Context, tx *sql.Tx, key FeedbackKey, sig FeedbackSignal) error {
	var strength sql.NullFloat64
	if sig.Strength != nil {
		strength = sql.NullFloat64{Float64: *sig.Strength, Valid: true}
	}
	meta := []byte("{}")
	if len(sig.Meta) > 0 {
		m, err := json.Marshal(sig.Meta)
		if err != nil {
			return fmt.Errorf("provider: marshal meta: %w", err)
		}
		meta = m
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO routing_feedback_signals
		   (provider, model, use_case, kind, strength, at_ns,
		    latency_ms, error_class, route_id, completion_id, meta)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		key.Provider, key.Model, key.UseCase,
		string(sig.Kind), strength, sig.At.UnixNano(),
		sig.LatencyMs, sig.ErrorClass, sig.RouteID, sig.CompletionID, string(meta),
	)
	if err != nil {
		return fmt.Errorf("provider: insert signal: %w", err)
	}
	return nil
}

// applyRetentionTx deletes all but the newest maxRetained inserted rows for
// key, ordered by id DESC to match MemoryStore's FIFO retention even when a
// caller records backdated or delayed signals. No-op when maxRetained <= 0
// (the "unbounded" semantics from MemoryStoreConfig).
func applyRetentionTx(ctx context.Context, tx *sql.Tx, key FeedbackKey, maxRetained int) error {
	if maxRetained <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`DELETE FROM routing_feedback_signals
		   WHERE provider = ? AND model = ? AND use_case = ?
		     AND id NOT IN (
		       SELECT id FROM routing_feedback_signals
		         WHERE provider = ? AND model = ? AND use_case = ?
		         ORDER BY id DESC
		         LIMIT ?
		     )`,
		key.Provider, key.Model, key.UseCase,
		key.Provider, key.Model, key.UseCase, maxRetained,
	)
	if err != nil {
		return fmt.Errorf("provider: retention DELETE: %w", err)
	}
	return nil
}
