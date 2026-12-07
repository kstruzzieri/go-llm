package memory

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// dsnURI is absolute path as an escaped file: URI with rawQuery appended,
// so '#', '?', '%' or spaces in a temp directory stay part of the name
// (#891, spec §12, Fixtures).
func dsnURI(t *testing.T, path, rawQuery string) string {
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
	db, err := sql.Open("sqlite", dsnURI(t, path, ""))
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

// rawDSNMarker opens dsn with SQLite directly, bypassing go-llm's resolver,
// forces a connection, and reads the marker row.
func rawDSNMarker(dsn string) (string, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	var v string
	err = db.QueryRow("SELECT v FROM marker").Scan(&v)
	return v, err
}

// TestOpenHardenedDBDSNQueryLimitA7 is A7 through memory.OpenHardenedDB
// (#891, spec §6.4, §12): the opener adds one field (the busy_timeout), so
// at urlmaxqueryparams=1 a plain path and a file: URI, each under a fresh
// missing parent, are refused with the final-query limit reason before the
// parent is created; at 2 both open, a replacement connection has the 5 s
// busy_timeout and begins deferred transactions (a separate writer takes the
// write lock before the first write), and a marker written through the
// opener reads back from the expected file through an independent URI. Red
// on develop, which created the parent before modernc refused the query.
// Mutations: drop Busy (the limits alone cannot tell an empty final query
// from one holding only the timeout); force _txlock=immediate.
func TestOpenHardenedDBDSNQueryLimitA7(t *testing.T) {
	root := t.TempDir()
	cases := func(limit string) map[string]string { // input -> its expected file
		plain, file := filepath.Join(root, "plain"+limit, "x.db"), filepath.Join(root, "uri"+limit, "x.db")
		return map[string]string{plain: plain, dsnURI(t, file, ""): file}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=1")
	for input, file := range cases("1") {
		db, err := OpenHardenedDB(t.Context(), input)
		if err == nil {
			_ = db.Close()
			t.Errorf("OpenHardenedDB(%q) at limit 1 succeeded; want the limit refusal", input)
			continue
		}
		if !strings.Contains(err.Error(), "final query") {
			t.Errorf("OpenHardenedDB(%q) at limit 1: %v; want the final-query limit reason", input, err)
		}
		if _, err := os.Lstat(filepath.Dir(file)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after the refusal of %q, its parent: %v; want it absent", input, err)
		}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=2")
	for input, file := range cases("2") {
		db, err := OpenHardenedDB(t.Context(), input)
		if err != nil {
			t.Errorf("OpenHardenedDB(%q) at limit 2: %v", input, err)
			continue
		}
		sqlitetest.AssertNewConnectionBusyTimeout(t, db, 5*time.Second)
		sqlitetest.AssertNewConnectionDeferredTx(t, db, dsnURI(t, file, ""))
		for _, q := range []string{"CREATE TABLE marker(v TEXT)", "INSERT INTO marker VALUES ('limit2')"} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		_ = db.Close()
		if m, err := rawDSNMarker(dsnURI(t, file, "mode=ro")); err != nil || m != "limit2" {
			t.Errorf("marker at %q after opening %q = %q, %v; want limit2", file, input, m, err)
		}
	}
}

// TestResolvedDBFileHelpersDoNotResolve: PrepareResolvedDBFile,
// SecureResolvedDBFiles and RecordRuntime.Secure act on a Disk a caller
// already resolved and never resolve it again (#891, D14, builder check
// Q6). At urlmaxqueryparams=1 every resolution fails (an empty final query
// counts as one field, spec §6.4), so the raw-input PrepareDBFile and
// SecureDBFiles refuse while the resolved forms create a 0700 parent and a
// 0600 file and re-secure loose sidecars. "" is a no-op that creates
// nothing and touches nothing, not even a "-wal" directory in the working
// directory. Mutations: route either resolved form, or RecordRuntime.Secure,
// through the raw-input form; drop either "" guard.
func TestResolvedDBFileHelpersDoNotResolve(t *testing.T) {
	unix := runtime.GOOS != "windows" // mode bits are not portable on Windows
	dir, cwd := t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	// "" + "-wal" names this directory, so securing "" without the no-op
	// guard fails with "is a directory".
	if err := os.Mkdir(filepath.Join(cwd, "-wal"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	rt, err := OpenRecordStore(t.Context(), filepath.Join(dir, "records.db"), RecordStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	t.Setenv("GODEBUG", "urlmaxqueryparams=1")
	if err := rt.Secure(); err != nil {
		t.Errorf("RecordRuntime.Secure at limit 1: %v; want no second resolution", err)
	}
	disk := filepath.Join(dir, "sub", "m.db")
	if err := PrepareDBFile(disk); err == nil || !strings.Contains(err.Error(), "final query") {
		t.Fatalf("PrepareDBFile(%q) at limit 1: %v; want the limit refusal (the precondition)", disk, err)
	}
	if err := PrepareResolvedDBFile(disk); err != nil {
		t.Fatalf("PrepareResolvedDBFile(%q): %v", disk, err)
	}
	for p, want := range map[string]os.FileMode{filepath.Dir(disk): dbDirMode, disk: dbFileMode} {
		if info, err := os.Stat(p); err != nil || unix && info.Mode().Perm() != want {
			t.Errorf("PrepareResolvedDBFile(%q): %s = %v, %v; want mode %o", disk, p, info, err, want)
		}
	}
	for _, p := range []string{disk, disk + "-wal"} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := SecureDBFiles(disk); err == nil || !strings.Contains(err.Error(), "final query") {
		t.Fatalf("SecureDBFiles(%q) at limit 1: %v; want the limit refusal (the precondition)", disk, err)
	}
	if err := SecureResolvedDBFiles(disk); err != nil {
		t.Fatalf("SecureResolvedDBFiles(%q): %v", disk, err)
	}
	for _, p := range []string{disk, disk + "-wal"} {
		if info, err := os.Stat(p); err != nil || unix && info.Mode().Perm() != dbFileMode {
			t.Errorf("SecureResolvedDBFiles(%q): %s = %v, %v; want 0600", disk, p, info, err)
		}
	}
	if err := PrepareResolvedDBFile(""); err != nil {
		t.Errorf(`PrepareResolvedDBFile(""): %v; want a no-op`, err)
	}
	if err := SecureResolvedDBFiles(""); err != nil {
		t.Errorf(`SecureResolvedDBFiles(""): %v; want a no-op`, err)
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 1 || entries[0].Name() != "-wal" {
		t.Errorf("working directory after the helpers: %v, %v; want only the -wal directory", entries, err)
	}
}

// TestOpenRecordStoreReplacementConnection is §12's settings observable for
// the record store (#891), which exposes no database to the cross-opener
// acceptance test in mcp: opened by the relative file:x.db, its pool's
// connections opened after a Chdir to a folder holding a decoy x.db keep
// busy_timeout 5000 and deferred transactions, and the record stored before
// the Chdir reads back through the store. Named mutation: resolve the
// hardened opener with TxLock "immediate" (the transaction check fails).
func TestOpenRecordStoreReplacementConnection(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	first, other := t.TempDir(), t.TempDir()
	seedDSNMarker(t, filepath.Join(other, "x.db"), "decoy")
	t.Chdir(first)
	rt, err := OpenRecordStore(t.Context(), "file:x.db", RecordStoreConfig{Writer: WriterMCP})
	if err != nil {
		t.Fatalf("OpenRecordStore: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	rec, err := rt.Store().Create(t.Context(), CreateRecordParams{Kind: KindSemantic, Content: "replacement connection"})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(other)
	sqlitetest.AssertNewConnectionBusyTimeout(t, rt.db, 5*time.Second) // drops idle connections
	sqlitetest.AssertNewConnectionDeferredTx(t, rt.db, dsnURI(t, filepath.Join(first, "x.db"), ""))
	if _, err := rt.Store().Get(t.Context(), rec.ID, RecordAccess{}); err != nil {
		t.Errorf("a connection opened after the Chdir does not find the record: %v", err)
	}
	if m, err := rawDSNMarker(dsnURI(t, filepath.Join(other, "x.db"), "mode=ro")); err != nil || m != "decoy" {
		t.Errorf("decoy marker = %q, %v; want it untouched", m, err)
	}
}
