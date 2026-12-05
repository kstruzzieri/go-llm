// Package sqlitetest provides SQLite test helpers shared by go-llm's store
// packages.
package sqlitetest

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// FileURI is path, made absolute, as an escaped file: URI with rawQuery
// appended: the DSN for a test's own connection to a database file (#891).
// modernc cuts a bare path at its first '?', and an unescaped URI ends its
// filename at '?' or '#', so a temp directory spelled with either would open
// another file, outside the test's directory. It renders through
// sqlitedsn.FileURL, never the resolver under test. A path that is already a
// file: URI keeps its own query, and adding rawQuery to it fails the test. ""
// and ":memory:" name no file and fail the test: as a path they would create
// one in the working directory.
func FileURI(t testing.TB, path, rawQuery string) string {
	t.Helper()
	if path == "" || path == ":memory:" {
		t.Fatalf("FileURI needs a database file; %q names none", path)
	}
	u, err := sqlitedsn.FileURL(path)
	if err != nil {
		t.Fatalf("build the URI for %q: %v", path, err)
	}
	if rawQuery != "" {
		if u.RawQuery != "" {
			t.Fatalf("FileURI: %q already has a query; add %q to it there", path, rawQuery)
		}
		u.RawQuery = rawQuery
	}
	return u.String()
}

// LockFileFor holds path's database file lock from another connection and
// releases it after d, which must stay below the busy_timeout of the opener
// under test. EXCLUSIVE locking mode set before the first WAL access keeps the
// file locked until that connection closes. Scheduling delay can only hide a
// regression: an opener that reaches its first lock after the release passes
// whether or not it waits.
func LockFileFor(t testing.TB, path string, d time.Duration) {
	t.Helper()
	holder, err := sql.Open("sqlite", FileURI(t, path, ""))
	if err != nil {
		t.Fatalf("open lock holder: %v", err)
	}
	holder.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = holder.Close() })
	var tables int
	if _, err := holder.Exec("PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		t.Fatalf("lock holder locking_mode: %v", err)
	}
	if err := holder.QueryRow("SELECT COUNT(*) FROM sqlite_schema").Scan(&tables); err != nil {
		t.Fatalf("lock holder read: %v", err)
	}
	release := time.AfterFunc(d, func() { _ = holder.Close() })
	t.Cleanup(func() { release.Stop() })
}

// AssertNewConnectionBusyTimeout checks that a connection db opens after
// discarding its current one starts with busy_timeout = want. database/sql
// discards a modernc connection after a context-cancelled statement run outside
// a transaction, so a one-off PRAGMA on the first connection does not survive;
// the timeout must come from the DSN. It stops db from keeping idle
// connections.
func AssertNewConnectionBusyTimeout(t testing.TB, db *sql.DB, want time.Duration) {
	t.Helper()
	// With no idle connections kept, every statement runs on a new connection.
	db.SetMaxIdleConns(0)
	for i := range 2 {
		var got int64
		if err := db.QueryRow("PRAGMA busy_timeout").Scan(&got); err != nil {
			t.Fatalf("read busy_timeout on new connection %d: %v", i+1, err)
		}
		if got != want.Milliseconds() {
			t.Fatalf("busy_timeout on new connection %d = %dms, want %dms", i+1, got, want.Milliseconds())
		}
	}
}

// AssertNewConnectionDeferredTx checks that a transaction db begins on a
// connection it opens after discarding its current one is deferred: until
// that transaction writes, a separate private-cache writer opened with
// writerDSN, which must name the same database file and set no
// busy_timeout, takes the write lock at once. A _txlock=immediate or
// exclusive DSN takes that lock at BEGIN, and the writer then fails with
// SQLITE_BUSY. It stops db from keeping idle connections.
func AssertNewConnectionDeferredTx(t testing.TB, db *sql.DB, writerDSN string) {
	t.Helper()
	ctx := context.Background()
	db.SetMaxIdleConns(0)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin a transaction on a new connection: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("a separate writer during db's new, unwritten transaction: %v; want the write lock (a deferred BEGIN)", err)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
}

// AssertNewConnectionImmediateTx checks that a transaction db begins on a
// connection it opens after discarding its current one takes the write lock
// at BEGIN (_txlock=immediate or exclusive): before that transaction writes
// anything, a separate private-cache writer opened with writerDSN, which must
// name the same database file and set no busy_timeout, is refused with
// SQLITE_BUSY. A deferred BEGIN takes no lock, and the writer then gets it.
// It stops db from keeping idle connections.
func AssertNewConnectionImmediateTx(t testing.TB, db *sql.DB, writerDSN string) {
	t.Helper()
	ctx := context.Background()
	db.SetMaxIdleConns(0)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin a transaction on a new connection: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	writer, err := sql.Open("sqlite", writerDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	conn, err := writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	if err == nil {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		t.Fatal("a separate writer took the write lock during db's new, unwritten transaction; want SQLITE_BUSY (an immediate BEGIN)")
	}
	if !strings.Contains(err.Error(), "SQLITE_BUSY") {
		t.Fatalf("a separate writer during db's new, unwritten transaction: %v; want SQLITE_BUSY (an immediate BEGIN)", err)
	}
}
