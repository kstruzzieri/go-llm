package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type auditDiagnostic struct{ code, target, message string }

type auditResult struct {
	scope, assurance, outcome string
	checked                   int64
	total                     *int64
	paths, sources            int64
	approvalModes             map[string]int64
	diagnostics               []auditDiagnostic
	earlyStop                 bool
}

// withAuditStore requires stopped writers and a checkpointed database. The
// observations detect ordinary concurrent changes, not an atomic snapshot.
// Callers validate workspace placement and their supported schema in scan,
// which also receives the file the audit opened (#891).
func withAuditStore(ctx context.Context, path string, scan func(db *sql.DB, disk string) auditResult) auditResult {
	// On Unix "//x" would clean to "/x"; on Windows both are UNC paths.
	if strings.HasPrefix(path, "//") || strings.HasPrefix(path, `\\`) {
		return auditStoreFailure(path, "incomplete", "store-unavailable", "Store is unavailable or unsafe.")
	}
	// The store's own verdicts come before the resolution, so a resolver
	// refusal never replaces one (#891).
	before, err := observeAuditStore(path)
	if err != nil {
		return auditStoreFailure(path, "incomplete", "store-unavailable", "Store is unavailable or unsafe.")
	}
	if before.files[0] == nil {
		return auditStoreFailure(path, "not-present", "store-not-present", "Store is not present.")
	}
	for _, i := range []int{1, 3} {
		if before.files[i] != nil && before.files[i].Size() > 0 {
			return auditStoreFailure(path, "incomplete", "store-active-journal", "Close the writer cleanly and retry; a nonempty journal is present.")
		}
	}
	t, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.Snapshot})
	if err != nil {
		return auditStoreFailure(path, "incomplete", "store-unavailable", "Store is unavailable or unsafe.")
	}
	return withAuditTarget(ctx, path, before, t, scan)
}

// withAuditTarget audits the store at path through t, its one resolution. It
// first pins t.Disk to the main file and folder observed in before, which was
// taken before the resolution: a fresh look at path's folder would follow a
// link retargeted in between, as the resolution did. It confirms SQLite
// opened t.Disk before reading, and hands t.Disk to scan.
func withAuditTarget(ctx context.Context, path string, before auditStoreObservation, t sqlitedsn.Target, scan func(db *sql.DB, disk string) auditResult) (result auditResult) {
	changed := auditStoreFailure(path, "incomplete", "store-changed", "Store changed during verification; close the writer cleanly and retry.")
	file, err := os.Lstat(t.Disk)
	if err != nil || !os.SameFile(file, before.files[0]) {
		return changed
	}
	dir, err := os.Stat(filepath.Dir(t.Disk))
	if err != nil || !os.SameFile(dir, before.dir) {
		return changed
	}
	defer func() {
		// Registered first so this comparison runs after the connection closes.
		after, err := observeAuditStore(path)
		if err != nil || !auditStoreUnchanged(before, after) {
			result = changed
		}
	}()
	db, err := sql.Open("sqlite", t.DSN)
	if err != nil {
		return auditStoreReadFailure(path, err)
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if err := db.Close(); err != nil {
			result = auditStoreReadFailure(path, err)
		}
	}()
	if err := sqlitedsn.CheckMainFile(ctx, db, t.Disk); err != nil {
		return auditStoreReadFailure(path, err)
	}
	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&integrity); err != nil {
		return auditStoreReadFailure(path, err)
	}
	if integrity != "ok" {
		return auditStoreFailure(path, "violation", "store-corrupt", "SQLite integrity verification failed.")
	}
	result = scan(db, t.Disk)
	if result.outcome == "valid" && ctx.Err() != nil {
		return auditStoreReadFailure(path, ctx.Err())
	}
	return result
}

func auditStoreReadFailure(path string, err error) auditResult {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return auditStoreFailure(path, "violation", "store-corrupt", "SQLite integrity verification failed.")
		}
	}
	return auditStoreFailure(path, "incomplete", "store-unavailable", "Store is unavailable or unsafe.")
}

// auditStoreObservation is what the audit sees of a store: path, -wal, -shm
// and -journal (nil when absent), and the folder holding them.
type auditStoreObservation struct {
	files [4]os.FileInfo
	dir   os.FileInfo
}

// Go on Windows loads a path-based FileInfo's file ID lazily, by reopening
// the path at its first os.SameFile (go1.27.1 os/stat_windows.go, and
// loadFileId in os/types_windows.go). Without the forced load below,
// os.SameFile(info, info) right after each stat, an observation would
// identify whatever sits at the path later. A load that fails would leave
// the identity to a later reopen, so it fails the observation. On Unix the
// identity comes with the stat, and the forced load is always true.
func observeAuditStore(path string) (auditStoreObservation, error) {
	var o auditStoreObservation
	// The folder as the kernel walks it: path minus its final element, never
	// cleaned, so "link/../audit.db" observes "link/../", not ".".
	dir := strings.TrimSuffix(path, filepath.Base(path))
	if dir == "" {
		dir = "."
	}
	info, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return o, err
	}
	if err == nil {
		if !os.SameFile(info, info) {
			return o, os.ErrInvalid
		}
		o.dir = info
	}
	for i, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		info, err := os.Lstat(path + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return o, err
		}
		if !info.Mode().IsRegular() || !os.SameFile(info, info) {
			return o, os.ErrInvalid
		}
		o.files[i] = info
	}
	return o, nil
}

// auditStoreUnchanged compares the folder by identity only: its size and
// modification time change whenever any file beside the store is created.
func auditStoreUnchanged(before, after auditStoreObservation) bool {
	if (before.dir == nil) != (after.dir == nil) || before.dir != nil && !os.SameFile(before.dir, after.dir) {
		return false
	}
	for i, old := range before.files {
		now := after.files[i]
		if old == nil || now == nil {
			if old != nil || now != nil {
				return false
			}
			continue
		}
		if !os.SameFile(old, now) || old.Size() != now.Size() || old.Mode() != now.Mode() || !old.ModTime().Equal(now.ModTime()) {
			return false
		}
	}
	return true
}

func auditStoreFailure(path, outcome, code, message string) auditResult {
	return auditResult{outcome: outcome, diagnostics: []auditDiagnostic{{code: code, target: path, message: message}}}
}
