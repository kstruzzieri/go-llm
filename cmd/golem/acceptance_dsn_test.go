//go:build unix

package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/provider"
)

// golemDSNOpener is one Golem opener the cross-opener acceptance tests drive
// through its database (#891, spec §12): the session store and the feedback
// writer. -rag-db has its own helper, ragDBSpace.
type golemDSNOpener struct {
	name string
	busy time.Duration // what a replacement connection reports
	open func(t *testing.T, input string) (db *sql.DB, closeFn func() error, err error)
}

// golemDSNOpeners is the session store, opened as -session opens it, and the
// feedback writer, opened as -feedback-db opens it, through the one
// resolution its workspace guard checks (D14), with the workspace in a temp
// dir of its own.
func golemDSNOpeners() []golemDSNOpener {
	return []golemDSNOpener{
		{name: "session", busy: 5 * time.Second, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			s, _, err := openSession(t.Context(), in, "acceptance")
			if err != nil {
				return nil, nil, err
			}
			return s.db, s.Close, nil
		}},
		{name: "feedback", busy: time.Second, open: func(t *testing.T, in string) (*sql.DB, func() error, error) {
			svc, issue := openConfiguredFeedback(t.Context(), true, physicalTempDir(t), in, func(string) string { return "" }, func(string) {}, openFeedbackService)
			if svc == nil {
				return nil, nil, fmt.Errorf("feedback refused: %+v", issue)
			}
			return svc.writer, func() error { _, err := svc.close(); return err }, nil
		}},
	}
}

// golemMarkerAt reads the marker of the database at absolute path through an
// independent, escaped, read-only file: URI.
func golemMarkerAt(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", golemFileURI(path)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var v string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&v); err != nil {
		t.Fatalf("read the marker at %q: %v", path, err)
	}
	return v
}

// golemAssertOpened checks, then closes, what o opened, which must be the
// seeded database at want holding marker, read through the opener's database
// on a connection opened after the first, which keeps o's busy_timeout and
// deferred transactions. afterClose runs right after the close, before this
// check reads want again.
func golemAssertOpened(t *testing.T, o golemDSNOpener, db *sql.DB, closeFn func() error, want, marker string, afterClose ...func()) {
	t.Helper()
	db.SetMaxIdleConns(0) // every statement below runs on a new connection
	var got string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != marker {
		_ = closeFn()
		t.Fatalf("%s opened the database marked %q (%v); want %q, the one at %s", o.name, got, err, marker, want)
	}
	sqlitetest.AssertNewConnectionBusyTimeout(t, db, o.busy)
	// Neither forces _txlock: BEGIN stays deferred (spec §8).
	sqlitetest.AssertNewConnectionDeferredTx(t, db, golemFileURI(want))
	// Close as a running Golem does, with db's own connection open: the
	// feedback writer then closes after its read-only weight reader, and a
	// read-write last close removes the WAL sidecars (a read-only one keeps
	// them).
	db.SetMaxIdleConns(1)
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatalf("%s: %v", o.name, err)
	}
	if err := closeFn(); err != nil {
		t.Fatalf("close %s: %v", o.name, err)
	}
	for _, f := range afterClose {
		f()
	}
	if m := golemMarkerAt(t, want); m != marker {
		t.Errorf("marker at %s = %q after %s, want %q", want, m, o.name, marker)
	}
}

// golemAssertUntouched checks that the decoy at path still holds its bytes.
func golemAssertUntouched(t *testing.T, path string, before []byte) {
	t.Helper()
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Errorf("decoy %s changed (%v)", path, err)
	}
}

// readBytes is path's contents.
func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// seedRAGDBIndex seeds an index at path whose vector space is vsid, with no
// WAL sidecars left beside it, as the read-only snapshot needs.
func seedRAGDBIndex(t *testing.T, path, vsid string) {
	t.Helper()
	seedIndex(t, path, "workspace:k", vsid)
	removeSQLiteSidecars(t, path)
}

// Vector spaces of the -rag-db fixtures: the expected index's matches
// embedCfg, the decoy's does not.
const (
	ragDBSpaceWant  = "ollama/nomic"
	ragDBSpaceDecoy = "ollama/DECOY"
)

// ragDBSpace opens -rag-db input as golem does (enableRetrieve) and returns
// the vector space stored in the index it opened, read through that open:
// ragDBSpaceWant registers retrieval and names shown, and any other space
// comes back as the mismatch issue's stored space.
func ragDBSpace(t *testing.T, input, shown string) string {
	t.Helper()
	r := enableRetrieve(t.Context(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: input})
	if r.reader != nil {
		if err := r.reader.closeAfterDrain(); err != nil {
			t.Fatal(err)
		}
	}
	switch {
	case r.reader != nil && r.issue == nil:
		if want := "retrieve: rag-db " + displayField(shown); r.line != want {
			t.Errorf("-rag-db %q: disclosure %q, want %q", input, r.line, want)
		}
		return ragDBSpaceWant
	case r.issue != nil && r.issue.kind == retrieveMismatch:
		return r.issue.stored
	default:
		t.Fatalf("-rag-db %q: reader %v, issue %+v; want an opened index", input, r.reader != nil, r.issue)
		return ""
	}
}

// enterOrdinaryDir enters <root>/real/work, a fresh working directory, and
// returns root, that directory and its parent, where an anchor at the wrong
// root would land. Physical (alias false), $PWD and the kernel both spell
// it <root>/real/work. Through an alias, as a shell's cd through a symlink
// does, $PWD is <root>/link/work, clean and naming the same directory
// (spec §5.3, D12); the link fails the fixture on Unix (spec §12).
func enterOrdinaryDir(t *testing.T, alias bool) (root, cwd, parent string) {
	t.Helper()
	root = physicalTempDir(t)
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

// ordinaryTree is what enterOrdinaryDir's root holds once a row opened
// <root>/real/work/x.db and closed it, with the decoy <root>/real/x.db:
// nothing else, at any depth, but the link when alias.
func ordinaryTree(alias bool) map[string]string {
	tree := map[string]string{"real": "dir", "real/x.db": "file", "real/work": "dir", "real/work/x.db": "file"}
	if alias {
		tree["link"] = "symlink"
	}
	return tree
}

// TestOrdinaryRelativeInputsDoNotMove is Review Focus 1 for Golem's openers
// (#891, spec §9.1): the session store, the feedback writer and -rag-db.
// #891 anchors relative URIs (D1) and -rag-db's plain paths (D9) at the
// kernel's working directory, and that must move nothing from an ordinary
// one. From a physical working directory, the no-alias baseline, and from
// one entered through a symlink, file:x.db and x.db open the seeded x.db
// there: the session's and the writer's marker reads back through the
// opener on a replacement connection with its busy_timeout, and -rag-db
// registers the index whose vector space matches and names its file. The
// decoy one level up, where an anchor at the wrong root lands, keeps its
// bytes, and the fixture holds exactly its own entries, kinds included,
// after the close (the read-only -rag-db open changes none). Named
// mutations: anchor a relative input at the working directory's parent
// (every row opens the decoy); skip the walk (the alias session and
// feedback x.db rows fail the first-connection check).
func TestOrdinaryRelativeInputsDoNotMove(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, alias := range []bool{false, true} {
		kind := map[bool]string{false: "physical", true: "alias"}[alias]
		for _, in := range []string{"x.db", "file:x.db"} {
			for _, o := range golemDSNOpeners() {
				t.Run(kind+"/"+o.name+"/"+in, func(t *testing.T) {
					root, cwd, parent := enterOrdinaryDir(t, alias)
					want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
					seedMarkerDB(t, want, "cwd")
					seedMarkerDB(t, decoy, "parent")
					before := readBytes(t, decoy)
					db, closeFn, err := o.open(t, in)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, in, err)
					}
					golemAssertOpened(t, o, db, closeFn, want, "cwd", func() {
						sqlitetest.AssertTree(t, root, ordinaryTree(alias))
					})
					golemAssertUntouched(t, decoy, before)
				})
			}
			t.Run(kind+"/rag-db/"+in, func(t *testing.T) {
				root, cwd, parent := enterOrdinaryDir(t, alias)
				want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
				seedRAGDBIndex(t, want, ragDBSpaceWant)
				seedRAGDBIndex(t, decoy, ragDBSpaceDecoy)
				before, tree := readBytes(t, decoy), sqlitetest.Tree(t, root)
				if got := ragDBSpace(t, in, want); got != ragDBSpaceWant {
					t.Errorf("-rag-db %q opened the index of space %q; want %q, the one at %s", in, got, ragDBSpaceWant, want)
				}
				golemAssertUntouched(t, decoy, before)
				sqlitetest.AssertTree(t, root, tree)
			})
		}
	}
}

// TestA2SymlinkRetargetIsNotFollowed is the issue's Unix symlink-retarget
// case (#891, D2, spec §9.2, §12 A2) for Golem's session store and feedback
// writer, portable to every Unix: the input names A.db through link.db;
// after the open, link.db is retargeted to B.db, and a connection the pool
// opens after that still reads A.db. Named portable mutation: render the DSN
// from the input's symlink spelling while returning the walked Disk (the
// replacement connection reads B.db).
func TestA2SymlinkRetargetIsNotFollowed(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range golemDSNOpeners() {
		for _, in := range []string{"link.db", "file:link.db"} {
			t.Run(o.name+"/"+in, func(t *testing.T) {
				dir := physicalTempDir(t)
				t.Chdir(dir)
				a, b, link := filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db"), filepath.Join(dir, "link.db")
				seedMarkerDB(t, a, "A")
				seedMarkerDB(t, b, "B")
				sqlitetest.Symlink(t, a, link)
				db, closeFn, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				defer func() { _ = closeFn() }()
				next := link + ".next"
				if err := os.Symlink(b, next); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, link); err != nil {
					t.Fatal(err)
				}
				db.SetMaxIdleConns(0) // the read below runs on a connection opened after the retarget
				var got string
				if err := db.QueryRowContext(context.Background(), "SELECT v FROM marker").Scan(&got); err != nil || got != "A" {
					t.Fatalf("%s(%q) after link.db moved to B.db: a new connection read %q (%v); want A, the file it opened", o.name, in, got, err)
				}
			})
		}
	}
}
