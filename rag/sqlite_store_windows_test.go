//go:build windows

package rag

import (
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// refusedCreatingDir asserts NewSQLiteStoreCreatingDir refuses input with an
// error carrying reason and that parent does not exist afterwards.
func refusedCreatingDir(t *testing.T, input, reason, parent string) {
	t.Helper()
	store, err := NewSQLiteStoreCreatingDir(input)
	if err == nil {
		_ = store.Close()
		t.Errorf("NewSQLiteStoreCreatingDir(%q) succeeded; want a refusal (%s)", input, reason)
	} else if !strings.Contains(err.Error(), reason) {
		t.Errorf("NewSQLiteStoreCreatingDir(%q): %v; want reason %q", input, err, reason)
	}
	if _, err := os.Lstat(parent); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after refusing %q, %q: %v; want it absent", input, parent, err)
	}
}

// TestNewSQLiteStoreCreatingDirWindowsUTF8 is §12's "Windows UTF-8" row
// through rag's preparing constructor (#891, spec §5.4, r2 P1-3). Go writes
// an unpaired surrogate as WTF-8 while SQLite's MultiByteToWideChar replaces
// invalid sequences, so the two would name different files: invalid UTF-8 in
// the filename, or in a full path that inherits it from the working
// directory, is refused before any folder is created. The working-directory
// case is the one that catches dropping the full-path check.
func TestNewSQLiteStoreCreatingDirWindowsUTF8(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	t.Run("filename", func(t *testing.T) {
		sub := filepath.Join(physicalDir(t, t.TempDir()), "sub")
		for _, input := range []string{
			fileURI(t, sub, "") + "/%ED%A0%80.db",
			filepath.Join(sub, "\xed\xa0\x80.db"),
		} {
			refusedCreatingDir(t, input, "not valid UTF-8", sub)
		}
	})
	t.Run("working directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wd\xed\xa0\x80")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		// The precondition: the working directory's name holds an unpaired
		// surrogate, which Go reads back as invalid UTF-8.
		if full, err := syscall.FullPath("x.db"); err != nil || utf8.ValidString(full) {
			t.Fatalf("syscall.FullPath(%q) = %q, %v; want a full path that is not valid UTF-8", "x.db", full, err)
		}
		for _, input := range []string{"x.db", "file:x.db", `sub\x.db`, "file:sub/x.db"} {
			refusedCreatingDir(t, input, "not valid UTF-8", filepath.Join(dir, "sub"))
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("the working directory holds %v, %v after the refusals; want it empty", entries, err)
		}
	})
}

// TestNewSQLiteStoreCreatingDirWindowsFullPath is §12's "Windows full path"
// row through rag's preparing constructor (#891, spec §5.4, r3 P1-3, r4
// P1-4, f P2-3; g P2-2). Each spelling whose native full path names a
// directory, or whose rendered DSN Windows reads as another name, gets two
// fixtures. (1) Beside a seeded x.db: the control opens the raw spelling with
// SQLite, bypassing the resolver, and must not read x.db's marker; then the
// constructor refuses with the resolver's reason. (2) Under a missing parent:
// the constructor refuses and the parent stays missing. Both URI spellings,
// file:///C:/… and the single-slash file:/C:/…, escaped, get the URI rows;
// they, and the plain x.db/, open the seeded file. Natively it also confirms
// each GetFullPathNameW result the spec derives from source, that the DSN the
// store passed to sql.Open leads back to Disk, and that SQLite reports
// exactly Disk as its main file. Mutation: Clean the URI's native full path
// (the "/..%20" case then opens x.db).
func TestNewSQLiteStoreCreatingDirWindowsFullPath(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := physicalDir(t, t.TempDir())
	t.Chdir(dir)
	disk := filepath.Join(dir, "x.db")
	seedMarkerDB(t, disk, "x")
	slash := filepath.ToSlash(disk)
	for in, want := range map[string]string{
		slash + " /":   disk + ` \`, // a trailing space is kept before a separator
		slash + "/.. ": disk + `\`,  // Wine: "c:/test/.. " gives "c:\test\"
		slash + "/":    disk + `\`,
		"x.db /":       disk + ` \`, // filepath.Abs then cleans it to "x.db "
		slash + " ":    disk,        // trimmed at the end of a path
		slash:          disk,        // the accepted spelling is a fixed point
	} {
		if got, err := syscall.FullPath(in); err != nil || got != want {
			t.Errorf("syscall.FullPath(%q) = %q, %v; want %q (spec §5.4)", in, got, err, want)
		}
	}

	uri := fileURI(t, disk, "")
	missing := filepath.Join(dir, "missing")
	missingURI := fileURI(t, filepath.Join(missing, "x.db"), "")
	// singleSlash respells file:///C:/… as file:/C:/…, keeping its escapes.
	singleSlash := func(u string) string { return "file:/" + strings.TrimPrefix(u, "file:///") }
	single, missingSingle := singleSlash(uri), singleSlash(missingURI)
	if !strings.HasPrefix(single, "file:/") || strings.HasPrefix(single, "file://") {
		t.Fatalf("single-slash spelling %q from %q", single, uri)
	}
	cases := []struct{ seeded, underMissing, reason string }{
		{"x.db /", `missing\x.db /`, "SQLite would read the rendered path"},
	}
	for _, sp := range [][2]string{{uri, missingURI}, {single, missingSingle}} {
		for _, suffix := range []string{"%20/", "/..%20", "/"} {
			cases = append(cases, struct{ seeded, underMissing, reason string }{sp[0] + suffix, sp[1] + suffix, "ends in a separator"})
		}
	}
	for _, tc := range cases {
		if m, err := rawMarker(tc.seeded); err == nil && m == "x" {
			t.Errorf("control: SQLite itself opens the seeded x.db for %q; the case cannot tell a refusal from an open", tc.seeded)
		}
		store, err := NewSQLiteStoreCreatingDir(tc.seeded)
		if err == nil {
			_ = store.Close()
			t.Errorf("NewSQLiteStoreCreatingDir(%q) succeeded; want a refusal (%s)", tc.seeded, tc.reason)
		} else if !strings.Contains(err.Error(), tc.reason) {
			t.Errorf("NewSQLiteStoreCreatingDir(%q): %v; want reason %q", tc.seeded, err, tc.reason)
		}
		refusedCreatingDir(t, tc.underMissing, tc.reason, missing)
	}
	if m, err := rawMarker(fileURI(t, disk, "mode=ro")); err != nil || m != "x" {
		t.Errorf("seeded x.db after the refusals: %q, %v; want marker x", m, err)
	}

	for _, input := range []string{uri, single, "x.db/"} {
		target, err := sqlitedsn.ResolveTarget(input, readWriteOptions)
		if err != nil {
			t.Fatalf("ResolveTarget(%q): %v", input, err)
		}
		if target.Disk != disk {
			t.Errorf("ResolveTarget(%q).Disk = %q, want %q", input, target.Disk, disk)
		}
		var dsn string
		store, err := newSQLiteStoreCreatingDir(input, recordDSN(&dsn))
		if err != nil {
			t.Fatalf("NewSQLiteStoreCreatingDir(%q): %v", input, err)
		}
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		// SQLite drops the "/" before the drive letter, then calls
		// GetFullPathNameW on the DSN's decoded filename.
		if back, err := syscall.FullPath(strings.TrimPrefix(u.Path, "/")); err != nil || back != disk {
			t.Errorf("the opened DSN's %q leads to %q, %v; want %q", u.Path, back, err, disk)
		}
		var file string
		if err := store.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil || file != disk {
			t.Errorf("NewSQLiteStoreCreatingDir(%q): SQLite reports main file %q, %v; want exactly %q", input, file, err, disk)
		}
		if m := markerOf(t, store.db); m != "x" {
			t.Errorf("NewSQLiteStoreCreatingDir(%q) read marker %q, want x", input, m)
		}
		_ = store.Close()
	}
}

// rawMarker opens dsn with SQLite directly, bypassing go-llm's resolver,
// forces a connection, and reads the marker row.
func rawMarker(dsn string) (string, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	var v string
	err = db.QueryRow("SELECT v FROM marker").Scan(&v)
	return v, err
}
