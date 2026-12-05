package provider

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// dsnFileURI is absolute path as an escaped file: URI with rawQuery
// appended, so '#', '?', '%' or spaces in a temp directory stay part of the
// name (#891, spec §12, Fixtures).
func dsnFileURI(t *testing.T, path, rawQuery string) string {
	t.Helper()
	u, err := sqlitedsn.FileURL(path)
	if err != nil {
		t.Fatal(err)
	}
	u.RawQuery = rawQuery
	return u.String()
}

// seedDSNMarker creates the database at absolute path holding one marker
// row, through a URI the test spells itself, never through the opener.
func seedDSNMarker(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", dsnFileURI(t, path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker(v TEXT)"); err != nil {
		t.Fatalf("seed %q: %v", path, err)
	}
	if _, err := db.Exec("INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatalf("seed %q: %v", path, err)
	}
}

// dsnMarker reads the marker row through db.
func dsnMarker(t *testing.T, db *sql.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&v); err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	return v
}

// TestOpenSQLiteFeedbackStoreDSNRelativeURI is A1 through
// provider.OpenSQLiteFeedbackStore (#891, spec §9.2, §12): a relative file:
// URI is resolved once, at open, so a connection the pool opens after a
// Chdir still reaches the first file, not the decoy in the new working
// directory, keeps the 5 s busy_timeout and begins deferred transactions (a
// separate writer takes the write lock before the first write). Red on
// develop, which handed SQLite the relative URI. Mutations: open develop's
// relative DSN instead of t.DSN; force _txlock=immediate.
func TestOpenSQLiteFeedbackStoreDSNRelativeURI(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	first, other := t.TempDir(), t.TempDir()
	seedDSNMarker(t, filepath.Join(first, "x.db"), "first")
	seedDSNMarker(t, filepath.Join(other, "x.db"), "decoy")
	t.Chdir(first)
	store, err := OpenSQLiteFeedbackStore(t.Context(), "file:x.db", SQLiteFeedbackStoreConfig{})
	if err != nil {
		t.Fatalf("OpenSQLiteFeedbackStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := dsnMarker(t, store.db); m != "first" {
		t.Fatalf("marker = %q, want first", m)
	}
	t.Chdir(other)
	sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second) // drops idle connections
	sqlitetest.AssertNewConnectionDeferredTx(t, store.db, dsnFileURI(t, filepath.Join(first, "x.db"), ""))
	if m := dsnMarker(t, store.db); m != "first" {
		t.Errorf("a connection opened after the Chdir read marker %q, want first", m)
	}
	if got, err := os.ReadDir(other); err != nil || len(got) != 1 || got[0].Name() != "x.db" {
		t.Errorf("the new working directory holds %v, %v; want only the decoy x.db", got, err)
	}
}

// TestOpenSQLiteFeedbackStoreDSNChecksMainFile is §12's CheckMainFile row
// for provider.OpenSQLiteFeedbackStore (#891, D10, r2 P1-4), under a
// physically resolved root. A held shared-cache in-memory database is named
// by the target's absolute path. Control: a raw disk connection to
// file:<abs>/x.db?cache=shared joins it (reads its marker, reports an empty
// main file). The opener on that URI must then fail with the
// first-connection mismatch before migrations, leaving the held database
// untouched and no file on disk. Unix only: on Windows the memory name would
// have to equal SQLite's native name exactly (r4 P2-2). Mutation: drop
// CheckMainFile (the store opens and migrates the held database).
func TestOpenSQLiteFeedbackStoreDSNChecksMainFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the shared-cache name must equal SQLite's native Windows name exactly; covered on Unix")
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(root, "x.db")
	held, err := sql.Open("sqlite", dsnFileURI(t, abs, "mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	conn, err := held.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for _, q := range []string{"CREATE TABLE marker(v TEXT)", "INSERT INTO marker VALUES ('memory')"} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	disk := dsnFileURI(t, abs, "cache=shared")

	raw, err := sql.Open("sqlite", disk)
	if err != nil {
		t.Fatal(err)
	}
	var file string
	if err := raw.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	if m := dsnMarker(t, raw); m != "memory" || file != "" {
		t.Fatalf("control: raw %q read marker %q with main file %q; want the held memory database", disk, m, file)
	}
	_ = raw.Close()

	store, err := OpenSQLiteFeedbackStore(ctx, disk, SQLiteFeedbackStoreConfig{})
	if err == nil {
		_ = store.Close()
		t.Fatalf("OpenSQLiteFeedbackStore(%q) opened the held memory database", disk)
	}
	if !strings.Contains(err.Error(), `SQLite opened "", not the hardened file`) {
		t.Errorf("OpenSQLiteFeedbackStore(%q): %v; want the first-connection mismatch", disk, err)
	}
	rows, err := conn.QueryContext(ctx, "SELECT name FROM sqlite_schema ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"marker"}) {
		t.Errorf("the held database holds %q after the refused open, want only marker", names)
	}
	var m string
	if err := conn.QueryRowContext(ctx, "SELECT v FROM marker").Scan(&m); err != nil || m != "memory" {
		t.Errorf("held marker = %q, %v after the refused open; want memory", m, err)
	}
	if _, err := os.Lstat(abs); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("disk file after the refused open: %v; want none", err)
	}
}
