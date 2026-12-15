package fingerprint

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type migration struct {
	version     int
	description string
	fn          func(tx *sql.Tx) error
}

var migrations = []migration{
	{
		version:     1,
		description: "baseline fingerprint profiles and failures tables",
		fn:          migrateV1,
	},
	{
		version:     2,
		description: "capability_probes table for tri-state capability verdicts",
		fn:          migrateV2,
	},
	{
		version:     3,
		description: "append-only capability evidence log, listings, named models, model access and store_meta",
		fn:          migrateV3,
	},
	{
		version:     4,
		description: "listing_snapshots adapter column and evidence and model_access lookup indexes",
		fn:          migrateV4,
	},
	{
		version:     5,
		description: "private per-credential automatic tools probe cooldowns",
		fn:          migrateV5,
	},
}

func migrateV1(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS fingerprint_profiles (
			backend_id                  TEXT NOT NULL,
			model_name                  TEXT NOT NULL,
			model_digest                TEXT NOT NULL,
			model_kind                  TEXT NOT NULL,
			capabilities                TEXT NOT NULL DEFAULT '[]',
			incomplete_capabilities     TEXT NOT NULL DEFAULT '[]',
			kind_source                 TEXT NOT NULL DEFAULT '',
			profile_version             INTEGER NOT NULL DEFAULT 1,
			tested_at                   INTEGER NOT NULL,
			effective_context           INTEGER NOT NULL DEFAULT 0,
			tool_calling_rate           REAL NOT NULL DEFAULT -1,
			instruction_score           REAL NOT NULL DEFAULT -1,
			generation_tokens_per_sec   REAL NOT NULL DEFAULT -1,
			prompt_latency_ns           INTEGER NOT NULL DEFAULT 0,
			cold_start_latency_ns       INTEGER NOT NULL DEFAULT 0,
			embedding_dim               INTEGER NOT NULL DEFAULT 0,
			embedding_coherence         REAL NOT NULL DEFAULT -1,
			embedding_latency_ns        INTEGER NOT NULL DEFAULT 0,
			peak_memory_mb              INTEGER NOT NULL DEFAULT 0,
			gpu_layers_used             INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (backend_id, model_name)
		)`,
		`CREATE TABLE IF NOT EXISTS fingerprint_failures (
			backend_id      TEXT NOT NULL,
			model_name      TEXT NOT NULL,
			model_digest    TEXT NOT NULL,
			last_error      TEXT NOT NULL,
			attempted_at    INTEGER NOT NULL,
			attempt_count   INTEGER NOT NULL DEFAULT 1,
			PRIMARY KEY (backend_id, model_name)
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("fingerprint: migrate v1: %w", err)
		}
	}
	return nil
}

func migrateV2(tx *sql.Tx) error {
	const stmt = `CREATE TABLE IF NOT EXISTS capability_probes (
		backend_id    TEXT NOT NULL,
		model_name    TEXT NOT NULL,
		capability    TEXT NOT NULL,
		state         TEXT NOT NULL,
		model_digest  TEXT NOT NULL,
		probe_version INTEGER NOT NULL,
		tested_at     INTEGER NOT NULL,
		expires_at    INTEGER,
		PRIMARY KEY (backend_id, model_name, capability)
	)`
	if _, err := tx.Exec(stmt); err != nil {
		return fmt.Errorf("fingerprint: migrate v2: %w", err)
	}
	return nil
}

// migrateV3 is additive: capability_probes stays, for binaries that know only
// the migrations before this one and skip it. The version claim in
// applyMigration stops a second opener from seeding store_meta again.
func migrateV3(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS capability_evidence (
			id             INTEGER PRIMARY KEY,
			key_version    INTEGER NOT NULL,
			endpoint       TEXT NOT NULL,
			adapter        TEXT NOT NULL,
			model_name     TEXT NOT NULL,
			model_digest   TEXT NOT NULL,
			capability     TEXT NOT NULL,
			evidence       TEXT NOT NULL,
			kind           TEXT NOT NULL,
			state          TEXT NOT NULL,
			method         TEXT NOT NULL,
			method_version INTEGER NOT NULL,
			detail         TEXT NOT NULL DEFAULT '',
			http_status    INTEGER,
			observed_at    INTEGER NOT NULL,
			fresh_until    INTEGER,
			expires_at     INTEGER
		)`,
		`CREATE INDEX IF NOT EXISTS idx_capability_evidence_lookup
			ON capability_evidence (key_version, endpoint, adapter, model_name, capability, observed_at)`,
		`CREATE TABLE IF NOT EXISTS listing_snapshots (
			id           INTEGER PRIMARY KEY,
			key_version  INTEGER NOT NULL,
			endpoint     TEXT NOT NULL,
			adapter      TEXT NOT NULL,
			account      TEXT NOT NULL,
			started_at   INTEGER NOT NULL,
			committed_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS listing_members (
			snapshot_id  INTEGER NOT NULL,
			model_name   TEXT NOT NULL,
			owned_by     TEXT NOT NULL DEFAULT '',
			model_digest TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (snapshot_id, model_name)
		)`,
		`CREATE TABLE IF NOT EXISTS named_models (
			key_version INTEGER NOT NULL,
			endpoint    TEXT NOT NULL,
			model_name  TEXT NOT NULL,
			added_at    INTEGER NOT NULL,
			PRIMARY KEY (key_version, endpoint, model_name)
		)`,
		`CREATE TABLE IF NOT EXISTS model_access (
			id          INTEGER PRIMARY KEY,
			key_version INTEGER NOT NULL,
			endpoint    TEXT NOT NULL,
			account     TEXT NOT NULL,
			model_name  TEXT NOT NULL,
			state       TEXT NOT NULL,
			http_status INTEGER,
			observed_at INTEGER NOT NULL,
			expires_at  INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS store_meta (
			id             INTEGER PRIMARY KEY CHECK (id = 1),
			generation     INTEGER NOT NULL,
			account_secret BLOB NOT NULL
		)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("fingerprint: migrate v3: %w", err)
		}
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return fmt.Errorf("fingerprint: migrate v3: account secret: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO store_meta (id, generation, account_secret) VALUES (1, 0, ?)`, secret); err != nil {
		return fmt.Errorf("fingerprint: migrate v3: seed store_meta: %w", err)
	}
	return nil
}

// migrateV4 repairs stores migrated by an earlier V3, whose listing_snapshots
// had no adapter column, so a store from either V3 ends the same. Its lookup
// indexes replace one that no query could use past the endpoint, because every
// reader filters by model and none by adapter.
func migrateV4(tx *sql.Tx) error {
	var hasAdapter bool
	if err := tx.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM pragma_table_info('listing_snapshots') WHERE name = 'adapter')`,
	).Scan(&hasAdapter); err != nil {
		return fmt.Errorf("fingerprint: migrate v4: read listing columns: %w", err)
	}
	var stmts []string
	if !hasAdapter {
		stmts = append(stmts, `ALTER TABLE listing_snapshots ADD COLUMN adapter TEXT NOT NULL DEFAULT ''`)
	}
	stmts = append(stmts,
		`DROP INDEX IF EXISTS idx_capability_evidence_lookup`,
		`CREATE INDEX idx_capability_evidence_lookup ON capability_evidence (key_version, endpoint, model_name, observed_at)`,
		`CREATE INDEX idx_model_access_lookup ON model_access (key_version, endpoint, account, model_name, observed_at)`,
	)
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("fingerprint: migrate v4: %w", err)
		}
	}
	return nil
}

func migrateV5(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE automatic_probe_backoff (
		endpoint TEXT NOT NULL, account TEXT NOT NULL, model_name TEXT NOT NULL,
		failed_at INTEGER NOT NULL,
		PRIMARY KEY (endpoint, account, model_name)
	) WITHOUT ROWID`)
	return err
}

func runMigrations(ctx context.Context, db *sql.DB) error {
	return runMigrationsWith(ctx, db, migrations)
}

func runMigrationsWith(ctx context.Context, db *sql.DB, list []migration) error {
	if ctx == nil {
		return errors.New("fingerprint: nil migration context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	currentVersion, err := currentSchemaVersion(ctx, db)
	if err != nil {
		return err
	}
	if currentVersion >= list[len(list)-1].version {
		return nil
	}
	const createVersionTable = `CREATE TABLE IF NOT EXISTS fingerprint_schema_version (
		version     INTEGER PRIMARY KEY,
		description TEXT NOT NULL,
		applied_at  INTEGER NOT NULL
	)`
	if _, err := db.ExecContext(ctx, createVersionTable); err != nil {
		return fmt.Errorf("fingerprint: create version table: %w", err)
	}
	for _, m := range list {
		if m.version <= currentVersion {
			continue
		}
		if err := applyMigration(ctx, db, m); err != nil {
			return err
		}
	}
	return nil
}

func applyMigration(ctx context.Context, db *sql.DB, m migration) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("fingerprint: begin migration v%d: %w", m.version, err)
	}
	defer func() {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("fingerprint: rollback migration v%d: %w", m.version, rbErr))
		}
	}()

	// Claim before any reads or DDL so SQLite waits for the writer without a
	// read-lock upgrade. The claim and migration commit together; a duplicate
	// version means another opener already committed this step.
	result, err := tx.ExecContext(ctx,
		`INSERT INTO fingerprint_schema_version (version, description, applied_at)
		 VALUES (?, ?, ?) ON CONFLICT(version) DO NOTHING`,
		m.version, m.description, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("fingerprint: claim migration v%d: %w", m.version, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("fingerprint: claim migration v%d rows: %w", m.version, err)
	}
	if affected == 0 {
		return nil
	}
	if err := m.fn(tx); err != nil {
		return fmt.Errorf("fingerprint: migration v%d (%s): %w", m.version, m.description, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("fingerprint: commit migration v%d: %w", m.version, err)
	}
	return nil
}

func currentSchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var exists bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'fingerprint_schema_version')`,
	).Scan(&exists); err != nil {
		return 0, fmt.Errorf("fingerprint: check version table: %w", err)
	}
	if !exists {
		return 0, nil
	}
	var version int
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM fingerprint_schema_version`).Scan(&version); err != nil {
		return 0, fmt.Errorf("fingerprint: query schema version: %w", err)
	}
	return version, nil
}
