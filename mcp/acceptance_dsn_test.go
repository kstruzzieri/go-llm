//go:build unix

package mcp

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
	"github.com/kstruzzieri/go-llm/transcript"
)

// dsnOpener is one opener the cross-opener acceptance tests drive (#891,
// spec §12): every library opener mcp can reach (rag, provider, memory,
// transcript) and MCP's own.
type dsnOpener struct {
	name      string
	snapshot  bool          // the read-only opener: forces mode=ro and refuses an input naming no file
	needsFile bool          // refuses an input naming no file for a reason of its own
	busy      time.Duration // what a replacement connection reports; 0 when not asserted
	// open opens input and returns the database the opener reads through,
	// or nil when it exposes none: then the tables it wrote into the file it
	// opened show which file that was.
	open func(t *testing.T, input string) (db *sql.DB, closeFn func() error, err error)
}

// dsnOpeners is every opener under test, in a fixed order.
func dsnOpeners() []dsnOpener {
	store := func(open func(string) (*rag.SQLiteStore, error)) func(*testing.T, string) (*sql.DB, func() error, error) {
		return func(_ *testing.T, in string) (*sql.DB, func() error, error) {
			s, err := open(in)
			if err != nil {
				return nil, nil, err
			}
			return s.DB(), s.Close, nil
		}
	}
	return []dsnOpener{
		{name: "rag.NewSQLiteStore", busy: 5 * time.Second, open: store(rag.NewSQLiteStore)},
		{name: "rag.NewSQLiteStoreCreatingDir", busy: 5 * time.Second, open: store(rag.NewSQLiteStoreCreatingDir)},
		{name: "rag.OpenSQLiteStoreReadOnly", snapshot: true, open: store(rag.OpenSQLiteStoreReadOnly)},
		{name: "rag.OpenSQLiteStoreReadOnlyChecked", snapshot: true, open: store(func(in string) (*rag.SQLiteStore, error) {
			return rag.OpenSQLiteStoreReadOnlyChecked(context.Background(), in, func(string) error { return nil })
		})},
		{name: "provider.OpenSQLiteFeedbackStore", open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			s, err := provider.OpenSQLiteFeedbackStore(t.Context(), in, provider.SQLiteFeedbackStoreConfig{})
			if err != nil {
				return nil, nil, err
			}
			return nil, s.Close, nil
		}},
		{name: "memory.OpenHardenedDB", busy: 5 * time.Second, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			db, err := memory.OpenHardenedDB(t.Context(), in)
			if err != nil {
				return nil, nil, err
			}
			return db, db.Close, nil
		}},
		{name: "memory.OpenRecordStore", needsFile: true, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			rt, err := memory.OpenRecordStore(t.Context(), in, memory.RecordStoreConfig{Writer: memory.WriterMCP})
			if err != nil {
				return nil, nil, err
			}
			return nil, rt.Close, nil
		}},
		{name: "transcript.Open", open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			s, err := transcript.Open(t.Context(), in)
			if err != nil {
				return nil, nil, err
			}
			return nil, s.Close, nil
		}},
		{name: "mcp retrieval feedback", busy: 5 * time.Second, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			db, _, err := openRetrievalFeedbackWeighter(t.Context(), in)
			if err != nil {
				return nil, nil, err
			}
			return db, db.Close, nil
		}},
		{name: "mcp.NewServer RAG", busy: 5 * time.Second, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			s, err := newDSNServer(t, in)
			if err != nil {
				return nil, nil, err
			}
			return ragDB(t, s), s.Close, nil
		}},
	}
}

// tablesAt is the sorted table names of the database at absolute path, read
// through an independent, escaped, read-only file: URI.
func tablesAt(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", dsnFileURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query("SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatalf("read the tables at %q: %v", path, err)
	}
	defer func() { _ = rows.Close() }()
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
	return names
}

// assertOpened checks, then closes, what o opened, which must be the seeded
// database at want holding marker: read through the opener's database when
// it has one, on a connection opened after the first, with the busy_timeout
// o promises, and refusing a write for the snapshot; otherwise by the tables
// o wrote into want.
func assertOpened(t *testing.T, o dsnOpener, db *sql.DB, closeFn func() error, want, marker string) {
	t.Helper()
	if db != nil {
		db.SetMaxIdleConns(0) // every statement below runs on a new connection
		var got string
		if err := db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != marker {
			_ = closeFn()
			t.Fatalf("%s opened the database marked %q (%v); want %q, the one at %s", o.name, got, err, marker, want)
		}
		if o.busy > 0 {
			sqlitetest.AssertNewConnectionBusyTimeout(t, db, o.busy)
		}
		if o.snapshot {
			if _, err := db.Exec("CREATE TABLE written(v)"); err == nil {
				t.Errorf("%s: a replacement connection wrote to the read-only snapshot", o.name)
			}
		}
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close %s: %v", o.name, err)
	}
	if m := dsnMarkerAt(t, want); m != marker {
		t.Errorf("marker at %s = %q after %s, want %q", want, m, o.name, marker)
	}
	if db == nil {
		if tables := tablesAt(t, want); len(tables) < 2 {
			t.Errorf("%s left %s holding tables %q; want its own beside marker, the proof it opened that file", o.name, want, tables)
		}
	}
}

// assertUntouched checks that the seeded database at path still holds only
// its marker table and marker.
func assertUntouched(t *testing.T, path, marker string) {
	t.Helper()
	if m, tables := dsnMarkerAt(t, path), tablesAt(t, path); m != marker || !slices.Equal(tables, []string{"marker"}) {
		t.Errorf("decoy %s holds marker %q and tables %q; want %q and only marker, untouched", path, m, tables, marker)
	}
}

// fileSnapshot is the names and contents of the regular files in dir.
func fileSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	for _, name := range dirNames(t, dir) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			snap[name] = "unreadable: " + err.Error()
			continue
		}
		snap[name] = string(b)
	}
	return snap
}

// enterOrdinaryDir enters a working directory the ordinary way, through a
// symlink as a shell's cd does: the kernel's working directory is
// <root>/real/work and $PWD is <root>/link/work, clean and naming the same
// directory (spec §5.3, D12). It returns that directory and its parent,
// where an anchor at the wrong root would land.
func enterOrdinaryDir(t *testing.T) (cwd, parent string) {
	t.Helper()
	root := dsnTempDir(t)
	parent = filepath.Join(root, "real")
	cwd = filepath.Join(parent, "work")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Chdir(filepath.Join(root, "link", "work"))
	if wd, err := os.Getwd(); err != nil || wd != filepath.Join(root, "link", "work") {
		t.Fatalf("fixture: os.Getwd() = %q, %v; want $PWD, the symlinked spelling", wd, err)
	}
	return cwd, parent
}

// TestOrdinaryRelativeInputsDoNotMove is Review Focus 1 for the library and
// MCP openers (#891, spec §9.1): #891 anchors relative URIs (D1) and
// read-only plain paths (D9) at the kernel's working directory, and that
// must move nothing from an ordinary one. From a working directory entered
// through a symlink, file:x.db and x.db open the seeded x.db there, marker
// read back through the opener (or, for an opener exposing no database, its
// tables written into that file); a replacement connection keeps the
// opener's busy_timeout; the decoy one level up, where an anchor at the
// wrong root lands, and its folder are untouched; the working directory
// gains nothing but x.db's own files. Named mutations: anchor a relative
// input at the working directory's parent (every row opens the decoy); skip
// the walk, so a $PWD-anchored plain path keeps its symlinked spelling (the
// x.db rows fail the first-connection check).
func TestOrdinaryRelativeInputsDoNotMove(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range dsnOpeners() {
		for _, in := range []string{"x.db", "file:x.db"} {
			t.Run(o.name+"/"+in, func(t *testing.T) {
				cwd, parent := enterOrdinaryDir(t)
				want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
				seedDSNMarker(t, want, "cwd")
				seedDSNMarker(t, decoy, "parent")
				db, closeFn, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				assertOpened(t, o, db, closeFn, want, "cwd")
				assertUntouched(t, decoy, "parent")
				assertDirNames(t, parent, "work", "x.db")
				for _, name := range dirNames(t, cwd) {
					if !strings.HasPrefix(name, "x.db") && name != ".keys" {
						t.Errorf("%s(%q) created %s in the working directory", o.name, in, name)
					}
				}
			})
		}
	}
}

// TestCrossOpenerFragmentsA9 is A9 through every library and MCP opener
// (#891, spec §12; #680's own fragment tests stay in rag, provider and
// internal/sqlitedsn). A non-empty fragment, on an absolute or a relative
// URI, is refused with the fragment reason and leaves the directory, files
// and bytes, as it was. An empty trailing "#" and a filename's "#" escaped
// as %23 open the seeded file. file::memory:# opens under ReadWrite and
// creates nothing; the read-only snapshot refuses it as an input naming no
// file. Named mutations: drop the fragment check (the refusals open);
// render the DSN with the decoded filename, so its "#" starts a fragment
// (the %23 rows open "a" or fail the first-connection check); let Snapshot
// accept file::memory:# (the snapshot rows open an empty database).
func TestCrossOpenerFragmentsA9(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range dsnOpeners() {
		t.Run(o.name, func(t *testing.T) {
			dir := dsnTempDir(t)
			t.Chdir(dir)
			x, hash := filepath.Join(dir, "x.db"), filepath.Join(dir, "a#b.db")
			seedDSNMarker(t, x, "x")
			seedDSNMarker(t, hash, "hash")
			for _, in := range []string{dsnFileURI(x, "") + "#frag", "file:x.db#frag", dsnFileURI(x, "mode=rw") + "#frag"} {
				before := fileSnapshot(t, dir)
				_, closeFn, err := o.open(t, in)
				if err == nil {
					_ = closeFn()
					t.Errorf("%s(%q) opened; want the fragment refused", o.name, in)
					continue
				}
				if !strings.Contains(err.Error(), "has a fragment") {
					t.Errorf("%s(%q): %v; want the fragment reason", o.name, in, err)
				}
				if after := fileSnapshot(t, dir); !maps.Equal(before, after) {
					t.Errorf("%s(%q) changed %s: %q, then %q", o.name, in, dir, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
				}
			}
			for _, tc := range []struct{ in, want, marker string }{
				{dsnFileURI(x, "") + "#", x, "x"},
				{"file:x.db#", x, "x"},
				{dsnFileURI(hash, ""), hash, "hash"}, // the URL escapes '#' as %23
				{"file:a%23b.db", hash, "hash"},
			} {
				if !strings.Contains(tc.in, "%23") && tc.want == hash {
					t.Fatalf("fixture: %q does not escape the filename's '#'", tc.in)
				}
				db, closeFn, err := o.open(t, tc.in)
				if err != nil {
					t.Errorf("%s(%q): %v; want the seeded %s", o.name, tc.in, err, tc.want)
					continue
				}
				assertOpened(t, o, db, closeFn, tc.want, tc.marker)
			}
			if _, err := os.Lstat(filepath.Join(dir, "a")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a %%23 filename reached a file cut at its '#': %v", err)
			}
			before := dirNames(t, dir)
			_, closeFn, err := o.open(t, "file::memory:#")
			switch {
			case o.snapshot:
				if err == nil || !strings.Contains(err.Error(), "names none") {
					t.Errorf("%s(file::memory:#): %v; want it refused as naming no file", o.name, err)
				}
			case o.needsFile:
				if err == nil {
					t.Errorf("%s(file::memory:#) opened; want it refused: it needs a file", o.name)
				}
			case err != nil:
				t.Errorf("%s(file::memory:#): %v; want an in-memory database", o.name, err)
			default:
				if err := closeFn(); err != nil {
					t.Fatal(err)
				}
			}
			if after := dirNames(t, dir); !slices.Equal(before, after) {
				t.Errorf("%s(file::memory:#) changed %s: %q, then %q", o.name, dir, before, after)
			}
		})
	}
}

// TestA2SymlinkRetargetIsNotFollowed is the issue's Unix symlink-retarget
// case (#891, D2, spec §9.2, §12 A2), portable to every Unix: the input
// names A.db through link.db; after the open, link.db is retargeted to B.db,
// and a connection the pool opens after that still reads A.db, because the
// DSN names the walked file, not the link. Each opener that exposes its
// database runs it with a plain and a URI input. Named portable mutation:
// render the DSN from the input's symlink spelling while returning the
// walked Disk (the first connection still passes CheckMainFile, since SQLite
// follows the link to A.db; the replacement connection reads B.db).
func TestA2SymlinkRetargetIsNotFollowed(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range dsnOpeners() {
		for _, in := range []string{"link.db", "file:link.db"} {
			t.Run(o.name+"/"+in, func(t *testing.T) {
				dir := dsnTempDir(t)
				t.Chdir(dir)
				a, b, link := filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db"), filepath.Join(dir, "link.db")
				seedDSNMarker(t, a, "A")
				seedDSNMarker(t, b, "B")
				if err := os.Symlink(a, link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				db, closeFn, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				defer func() { _ = closeFn() }()
				if db == nil {
					t.Skipf("%s exposes no database to open a replacement connection on", o.name)
				}
				next := link + ".next"
				if err := os.Symlink(b, next); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, link); err != nil {
					t.Fatal(err)
				}
				db.SetMaxIdleConns(0) // the read below runs on a connection opened after the retarget
				var got string
				if err := db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != "A" {
					t.Fatalf("%s(%q) after link.db moved to B.db: a new connection read %q (%v); want A, the file it opened", o.name, in, got, err)
				}
			})
		}
	}
}
