//go:build windows

package memory

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenHardenedDBWindowsFullPath is §12's "Windows full path" row through
// memory.OpenHardenedDB, which prepares its file (#891, spec §5.4, r3 P1-3,
// r4 P1-4, f P2-3). Each spelling whose native full path names a directory,
// or whose rendered DSN Windows reads as another name, gets two fixtures.
// (1) Beside a seeded x.db: the control opens the raw spelling with SQLite,
// bypassing the resolver, and must not read x.db's marker; then the opener
// refuses with the resolver's reason and x.db keeps its marker. (2) Under a
// missing parent: the opener refuses and the parent stays missing. Both URI
// spellings, file:///C:/… and the single-slash file:/C:/…, escaped, get the
// URI rows; they, and the plain x.db/, open the seeded file, and SQLite
// reports exactly that file as its main database. Mutation: Clean the URI's
// native full path (the "/..%20" case then opens x.db).
func TestOpenHardenedDBWindowsFullPath(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	disk := filepath.Join(dir, "x.db")
	seedDSNMarker(t, disk, "x")

	uri := dsnURI(t, disk, "")
	missing := filepath.Join(dir, "missing")
	missingURI := dsnURI(t, filepath.Join(missing, "x.db"), "")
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
		if m, err := rawDSNMarker(tc.seeded); err == nil && m == "x" {
			t.Errorf("control: SQLite itself opens the seeded x.db for %q; the case cannot tell a refusal from an open", tc.seeded)
		}
		for _, in := range []string{tc.seeded, tc.underMissing} {
			db, err := OpenHardenedDB(t.Context(), in)
			if err == nil {
				_ = db.Close()
				t.Errorf("OpenHardenedDB(%q) succeeded; want a refusal (%s)", in, tc.reason)
			} else if !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("OpenHardenedDB(%q): %v; want reason %q", in, err, tc.reason)
			}
		}
		if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after refusing %q, %q: %v; want it absent", tc.underMissing, missing, err)
		}
	}
	if m, err := rawDSNMarker(dsnURI(t, disk, "mode=ro")); err != nil || m != "x" {
		t.Errorf("seeded x.db after the refusals: %q, %v; want marker x", m, err)
	}

	for _, input := range []string{uri, single, "x.db/"} {
		db, err := OpenHardenedDB(t.Context(), input)
		if err != nil {
			t.Fatalf("OpenHardenedDB(%q): %v", input, err)
		}
		var file, m string
		if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil || file != disk {
			t.Errorf("OpenHardenedDB(%q): SQLite reports main file %q, %v; want exactly %q", input, file, err, disk)
		}
		if err := db.QueryRow("SELECT v FROM marker").Scan(&m); err != nil || m != "x" {
			t.Errorf("OpenHardenedDB(%q) read marker %q, %v; want x", input, m, err)
		}
		_ = db.Close()
	}
}
