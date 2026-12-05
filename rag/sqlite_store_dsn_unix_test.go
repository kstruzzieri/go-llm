//go:build unix

package rag

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// TestOpenSQLiteStoreReadOnlyCheckedOneResolution is the rag half of §12's
// "Golem -rag-db" row (#891, D14, D16). Unix only: Windows Disk keeps links
// in the name (spec §10). The input is a symlink to A.db; the check gets
// A.db's walked path, then retargets the link to B.db before anything opens;
// the store still reads A.db's marker, because the open uses the Target the
// check saw. Mutation: resolve the raw input again after the check and open
// that (reads B.db). The test proves the handoff, not a resolver call count.
func TestOpenSQLiteStoreReadOnlyCheckedOneResolution(t *testing.T) {
	root := physicalDir(t, t.TempDir())
	a, b, link := filepath.Join(root, "A.db"), filepath.Join(root, "B.db"), filepath.Join(root, "link.db")
	seedMarkerDB(t, a, "A")
	seedMarkerDB(t, b, "B")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	calls := 0
	store, err := OpenSQLiteStoreReadOnlyChecked(t.Context(), link, func(disk string) error {
		calls++
		if disk != a {
			t.Errorf("check got %q, want A.db's walked path %q", disk, a)
		}
		if err := os.Remove(link); err != nil {
			return err
		}
		return os.Symlink(b, link)
	})
	if err != nil {
		t.Fatalf("OpenSQLiteStoreReadOnlyChecked: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if calls != 1 {
		t.Errorf("check ran %d times, want once", calls)
	}
	if m := markerOf(t, store.db); m != "A" {
		t.Errorf("store read marker %q, want A (the file the check saw)", m)
	}
	// Control: the retargeted link now names B.db, so the fixture tells the
	// two opens apart.
	retargeted, err := OpenSQLiteStoreReadOnly(link)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retargeted.Close() }()
	if m := markerOf(t, retargeted.db); m != "B" {
		t.Fatalf("control: the retargeted link reads %q, want B", m)
	}
}

// TestNewSQLiteStorePlainAbsolutePath is §12's "Plain, absolute" row, RAG
// half (#891, r2 P1-1). From a working directory that is not "/", the
// absolute plain path <root>/data/rag.db opens itself, not the decoy at
// <cwd><root>/data/rag.db; NewSQLiteStoreCreatingDir creates an absent
// destination's folder at <root>/fresh, not under the working directory,
// and the marker it writes reads back there. Mutation: filepath.Join(wd,
// input) for an absolute input.
func TestNewSQLiteStorePlainAbsolutePath(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	root, cwd := physicalDir(t, t.TempDir()), physicalDir(t, t.TempDir())
	t.Chdir(cwd)
	target := filepath.Join(root, "data", "rag.db")
	decoy := filepath.Join(cwd, target)
	for _, p := range []string{target, decoy} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	seedMarkerDB(t, target, "target")
	seedMarkerDB(t, decoy, "decoy")
	store, err := NewSQLiteStore(target)
	if err != nil {
		t.Fatalf("NewSQLiteStore(%q): %v", target, err)
	}
	m := markerOf(t, store.db)
	_ = store.Close()
	if m != "target" {
		t.Errorf("NewSQLiteStore(%q) read marker %q, want target", target, m)
	}

	fresh := filepath.Join(root, "fresh", "rag.db")
	store, err = NewSQLiteStoreCreatingDir(fresh)
	if err != nil {
		t.Fatalf("NewSQLiteStoreCreatingDir(%q): %v", fresh, err)
	}
	for _, q := range []string{"CREATE TABLE marker(v TEXT)", "INSERT INTO marker VALUES ('fresh')"} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	if _, err := os.Lstat(filepath.Join(cwd, root, "fresh")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a folder under the working directory: %v; want none", err)
	}
	db, err := sql.Open("sqlite", fileURI(t, fresh, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if m := markerOf(t, db); m != "fresh" {
		t.Errorf("marker at %q = %q, want fresh", fresh, m)
	}
}

// TestOpenSQLiteStoreReadOnlyMemoryNameIsAFile is §12's "Plain, Preserving
// :memory:" row (#891, r2 P1-2): under the read-only opener's Preserving form
// ":memory:" is an ordinary file name, so a seeded file of that name in the
// working directory is what opens. Mutation: treat ":memory:" as a Sentinel
// under Preserving (Snapshot then refuses it).
func TestOpenSQLiteStoreReadOnlyMemoryNameIsAFile(t *testing.T) {
	dir := t.TempDir()
	seedMarkerDB(t, filepath.Join(dir, ":memory:"), "file")
	t.Chdir(dir)
	store, err := OpenSQLiteStoreReadOnly(":memory:")
	if err != nil {
		t.Fatalf("OpenSQLiteStoreReadOnly(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := markerOf(t, store.db); m != "file" {
		t.Errorf("marker = %q, want the seeded file's", m)
	}
}

// TestNewSQLiteStoreChecksMainFile is §12's CheckMainFile row for
// rag.NewSQLiteStore (#891, D10, r2 P1-4), under a physically resolved root.
// A held shared-cache in-memory database is named by the target's absolute
// path. Control: a raw disk connection to file:<abs>/x.db?cache=shared joins
// it (reads its marker, reports an empty main file). NewSQLiteStore on that
// URI must then fail with the first-connection mismatch before migrations,
// leaving the held database untouched and no file on disk. Without D10 the
// store opens the held database and migrates it (EnableWAL accepts a memory
// journal). Mutation: drop CheckMainFile.
func TestNewSQLiteStoreChecksMainFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	ctx := context.Background()
	abs := filepath.Join(physicalDir(t, t.TempDir()), "x.db")
	held, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=memory&cache=shared"}).String())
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
	disk := (&url.URL{Scheme: "file", Path: abs, RawQuery: "cache=shared"}).String()

	raw, err := sql.Open("sqlite", disk)
	if err != nil {
		t.Fatal(err)
	}
	var file string
	if err := raw.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	if m := markerOf(t, raw); m != "memory" || file != "" {
		t.Fatalf("control: raw %q read marker %q with main file %q; want the held memory database", disk, m, file)
	}
	_ = raw.Close()

	store, err := NewSQLiteStore(disk)
	if err == nil {
		_ = store.Close()
		t.Fatalf("NewSQLiteStore(%q) opened the held memory database", disk)
	}
	if !strings.Contains(err.Error(), `SQLite opened "", not the hardened file`) {
		t.Errorf("NewSQLiteStore(%q): %v; want the first-connection mismatch", disk, err)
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
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"marker"}) {
		t.Errorf("the held database holds %q after the refused open, want only marker", names)
	}
	var m string
	if err := conn.QueryRowContext(ctx, "SELECT v FROM marker").Scan(&m); err != nil || m != "memory" {
		t.Errorf("held marker = %q, %v; want memory", m, err)
	}
	if _, err := os.Lstat(abs); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("disk file after the refused open: %v; want none", err)
	}
}

// TestNewSQLiteStoreKeepsUntouchedFieldBytes is A5 (#891, spec §6.2, §12):
// a field go-llm does not interpret keeps its bytes. modeof=private%20template
// names "private template" to SQLite, which reads '+' literally, so re-encoding
// the query (develop's url.Values.Encode) gives modeof=private+template and
// the other template's mode. The database is absent at the start so SQLite
// creates it with the template's mode, set and checked despite the umask; its
// marker, written through the store, reads back through an independent URI.
func TestNewSQLiteStoreKeepsUntouchedFieldBytes(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := physicalDir(t, t.TempDir())
	t.Chdir(dir)
	for name, mode := range map[string]fs.FileMode{"private template": 0o600, "private+template": 0o640} {
		if err := os.WriteFile(name, nil, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(name); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("template %q: %v, %v; want mode %v", name, info, err, mode)
		}
	}
	const input = "file:new.db?modeof=private%20template"
	target, err := sqlitedsn.ResolveTarget(input, readWriteOptions)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(target.DSN, "?modeof=private%20template&") {
		t.Errorf("DSN %q lost the field's bytes", target.DSN)
	}
	store, err := NewSQLiteStore(input)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	for _, q := range []string{"CREATE TABLE marker(v TEXT)", "INSERT INTO marker VALUES ('new')"} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.Close()
	if info, err := os.Stat("new.db"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("new.db: %v, %v; want private template's mode 0600", info, err)
	}
	db, err := sql.Open("sqlite", fileURI(t, filepath.Join(dir, "new.db"), "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if m := markerOf(t, db); m != "new" {
		t.Errorf("marker = %q, want new", m)
	}
}
