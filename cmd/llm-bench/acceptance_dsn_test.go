//go:build unix

package main

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// judgeCacheOpener is one way llm-bench opens -judge-cache (#891, spec §12):
// the run's one resolution, checked by the -report guard against a distinct
// report and then opened (D14), and -calibrate's unguarded open.
type judgeCacheOpener struct {
	name string
	// guarded: the -report guard stops the run with log.Fatalf when the
	// cache does not resolve (D13), so each row runs in a process of its own
	// (isolate) and a regression there fails only that row.
	guarded bool
	open    func(t *testing.T, input string) (*sqliteJudgeCache, error)
}

// judgeCacheOpeners is every judge-cache opener, in a fixed order.
func judgeCacheOpeners() []judgeCacheOpener {
	return []judgeCacheOpener{
		{name: "run", guarded: true, open: func(t *testing.T, in string) (*sqliteJudgeCache, error) {
			return resolveRunJudgeCache(filepath.Join(t.TempDir(), "report.json"), in).open()
		}},
		{name: "calibrate", open: func(_ *testing.T, in string) (*sqliteJudgeCache, error) { return openJudgeCache(in) }},
	}
}

// isolate reports whether the calling row should run here: false in the
// parent of a guarded opener's row, which ran the row in a process of its own
// (sqlitetest.InOwnProcess) and took its result; true otherwise. Call it
// first in the row.
func (o judgeCacheOpener) isolate(t *testing.T) bool {
	t.Helper()
	return !o.guarded || sqlitetest.InOwnProcess(t)
}

// benchMarkerAt reads the marker of the database at absolute path through an
// independent, escaped, read-only file: URI.
func benchMarkerAt(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", judgeCacheFileURI(t, path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	return judgeCacheQuery(t, db, "SELECT v FROM marker")
}

// assertJudgeCacheOpened checks, then closes, the cache o opened, which must
// be the seeded database at want holding marker, read through the cache's
// database on a connection opened after the first, which keeps the 5 s
// busy_timeout and deferred transactions. afterClose runs right after the
// close, before this check reads want again.
func assertJudgeCacheOpened(t *testing.T, o judgeCacheOpener, c *sqliteJudgeCache, want, marker string, afterClose ...func()) {
	t.Helper()
	c.db.SetMaxIdleConns(0) // every statement below runs on a new connection
	if got := judgeCacheQuery(t, c.db, "SELECT v FROM marker"); got != marker {
		_ = c.Close()
		t.Fatalf("%s opened the cache marked %q; want %q, the one at %s", o.name, got, marker, want)
	}
	sqlitetest.AssertNewConnectionBusyTimeout(t, c.db, 5*time.Second)
	// The cache forces no _txlock: BEGIN stays deferred (spec §8).
	sqlitetest.AssertNewConnectionDeferredTx(t, c.db, judgeCacheFileURI(t, want))
	if err := c.Close(); err != nil {
		t.Fatalf("close the %s cache: %v", o.name, err)
	}
	for _, f := range afterClose {
		f()
	}
	if m := benchMarkerAt(t, want); m != marker {
		t.Errorf("marker at %s = %q after the %s open, want %q", want, m, o.name, marker)
	}
}

// fileBytes is path's contents.
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// benchDirNames is the sorted names in dir.
func benchDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return names
}

// enterOrdinaryDir enters <root>/real/work, a fresh working directory, and
// returns root, that directory and its parent, where an anchor at the wrong
// root would land. Physical (alias false), $PWD and the kernel both spell
// it <root>/real/work. Through an alias, as a shell's cd through a symlink
// does, $PWD is <root>/link/work, clean and naming the same directory
// (spec §5.3); the link fails the fixture on Unix (spec §12).
func enterOrdinaryDir(t *testing.T, alias bool) (root, cwd, parent string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent = filepath.Join(root, "real")
	cwd = filepath.Join(parent, "work")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	pwd := cwd
	if alias {
		sqlitetest.Symlink(t, parent, filepath.Join(root, "link"))
		pwd = filepath.Join(root, "link", "work")
	}
	t.Chdir(pwd)
	if wd, err := os.Getwd(); err != nil || wd != pwd {
		t.Fatalf("fixture: os.Getwd() = %q, %v; want $PWD, %s", wd, err, pwd)
	}
	return root, cwd, parent
}

// TestOrdinaryRelativeInputsDoNotMove is Review Focus 1 for the judge cache
// (#891, spec §9.1): #891 anchors its relative URIs (D1) and plain paths
// (D9) at the kernel's working directory, and that must move nothing from an
// ordinary one. From a physical working directory, the no-alias baseline,
// and from one entered through a symlink, file:x.db and x.db open the
// seeded x.db there, through the run's guarded resolution and through
// -calibrate's open: its marker reads back through the cache on a
// replacement connection with the 5 s busy_timeout, the decoy one level up,
// where an anchor at the wrong root lands, keeps its bytes, and after the
// close the fixture holds exactly its own entries, kinds included. Each run
// row runs in a process of its own, so D13's stop fails only that row.
// Named mutation: anchor a relative input at the working directory's parent
// (every row opens the decoy).
func TestOrdinaryRelativeInputsDoNotMove(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, alias := range []bool{false, true} {
		for _, o := range judgeCacheOpeners() {
			for _, in := range []string{"x.db", "file:x.db"} {
				t.Run(map[bool]string{false: "physical", true: "alias"}[alias]+"/"+o.name+"/"+in, func(t *testing.T) {
					if !o.isolate(t) {
						return
					}
					root, cwd, parent := enterOrdinaryDir(t, alias)
					want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
					seedMarkerDB(t, want, "cwd")
					seedMarkerDB(t, decoy, "parent")
					before := fileBytes(t, decoy)
					c, err := o.open(t, in)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, in, err)
					}
					assertJudgeCacheOpened(t, o, c, want, "cwd", func() {
						tree := map[string]string{"real": "dir", "real/x.db": "file", "real/work": "dir", "real/work/x.db": "file"}
						if alias {
							tree["link"] = "symlink"
						}
						sqlitetest.AssertTree(t, root, tree)
					})
					if !bytes.Equal(fileBytes(t, decoy), before) {
						t.Errorf("decoy %s changed", decoy)
					}
				})
			}
		}
	}
}

// TestA2SymlinkRetargetIsNotFollowed is the issue's Unix symlink-retarget
// case (#891, D2, spec §9.2, §12 A2) for the judge cache, portable to every
// Unix: the input names A.db through link.db; after the open, link.db is
// retargeted to B.db, and a connection the pool opens after that still reads
// A.db. Named portable mutation: render the DSN from the input's symlink
// spelling while returning the walked Disk (the replacement connection reads
// B.db).
func TestA2SymlinkRetargetIsNotFollowed(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range judgeCacheOpeners() {
		for _, in := range []string{"link.db", "file:link.db"} {
			t.Run(o.name+"/"+in, func(t *testing.T) {
				if !o.isolate(t) {
					return
				}
				dir, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Chdir(dir)
				a, b, link := filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db"), filepath.Join(dir, "link.db")
				seedMarkerDB(t, a, "A")
				seedMarkerDB(t, b, "B")
				sqlitetest.Symlink(t, a, link)
				c, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				cleanupJudgeCache(t, c)
				next := link + ".next"
				if err := os.Symlink(b, next); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, link); err != nil {
					t.Fatal(err)
				}
				c.db.SetMaxIdleConns(0) // the read below runs on a connection opened after the retarget
				if got := judgeCacheQuery(t, c.db, "SELECT v FROM marker"); got != "A" {
					t.Fatalf("%s(%q) after link.db moved to B.db: a new connection read %q; want A, the file it opened", o.name, in, got)
				}
			})
		}
	}
}
