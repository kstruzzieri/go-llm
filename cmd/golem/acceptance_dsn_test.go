//go:build unix

package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
// on a connection opened after the first, which keeps o's busy_timeout.
func golemAssertOpened(t *testing.T, o golemDSNOpener, db *sql.DB, closeFn func() error, want, marker string) {
	t.Helper()
	db.SetMaxIdleConns(0) // every statement below runs on a new connection
	var got string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != marker {
		_ = closeFn()
		t.Fatalf("%s opened the database marked %q (%v); want %q, the one at %s", o.name, got, err, marker, want)
	}
	sqlitetest.AssertNewConnectionBusyTimeout(t, db, o.busy)
	if err := closeFn(); err != nil {
		t.Fatalf("close %s: %v", o.name, err)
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

// enterOrdinaryDir enters a working directory the ordinary way, through a
// symlink as a shell's cd does: the kernel's working directory is
// <root>/real/work and $PWD is <root>/link/work, clean and naming the same
// directory (spec §5.3, D12). It returns that directory and its parent,
// where an anchor at the wrong root would land.
func enterOrdinaryDir(t *testing.T) (cwd, parent string) {
	t.Helper()
	root := physicalTempDir(t)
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

// TestOrdinaryRelativeInputsDoNotMove is Review Focus 1 for Golem's openers
// (#891, spec §9.1): the session store, the feedback writer and -rag-db.
// #891 anchors relative URIs (D1) and -rag-db's plain paths (D9) at the
// kernel's working directory, and that must move nothing from an ordinary
// one. From a working directory entered through a symlink, file:x.db and
// x.db open the seeded x.db there: the session's and the writer's marker
// reads back through the opener on a replacement connection with its
// busy_timeout, and -rag-db registers the index whose vector space matches
// and names its file. The decoy one level up, where an anchor at the wrong
// root lands, keeps its bytes, and its folder gains nothing. Named
// mutations: anchor a relative input at the working directory's parent
// (every row opens the decoy); skip the walk (the session and feedback x.db
// rows fail the first-connection check).
func TestOrdinaryRelativeInputsDoNotMove(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, in := range []string{"x.db", "file:x.db"} {
		for _, o := range golemDSNOpeners() {
			t.Run(o.name+"/"+in, func(t *testing.T) {
				cwd, parent := enterOrdinaryDir(t)
				want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
				seedMarkerDB(t, want, "cwd")
				seedMarkerDB(t, decoy, "parent")
				before := readBytes(t, decoy)
				db, closeFn, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				golemAssertOpened(t, o, db, closeFn, want, "cwd")
				golemAssertUntouched(t, decoy, before)
				if got := dirNames(t, parent); !slices.Equal(got, []string{"work", "x.db"}) {
					t.Errorf("%s holds %q, want only work and x.db", parent, got)
				}
			})
		}
		t.Run("rag-db/"+in, func(t *testing.T) {
			cwd, parent := enterOrdinaryDir(t)
			want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
			seedRAGDBIndex(t, want, ragDBSpaceWant)
			seedRAGDBIndex(t, decoy, ragDBSpaceDecoy)
			before := readBytes(t, decoy)
			parentNames, cwdNames := dirNames(t, parent), dirNames(t, cwd)
			if got := ragDBSpace(t, in, want); got != ragDBSpaceWant {
				t.Errorf("-rag-db %q opened the index of space %q; want %q, the one at %s", in, got, ragDBSpaceWant, want)
			}
			golemAssertUntouched(t, decoy, before)
			if got := dirNames(t, parent); !slices.Equal(got, parentNames) {
				t.Errorf("%s holds %q after the read-only open, want %q", parent, got, parentNames)
			}
			if got := dirNames(t, cwd); !slices.Equal(got, cwdNames) {
				t.Errorf("%s holds %q after the read-only open, want %q", cwd, got, cwdNames)
			}
		})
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
				if err := os.Symlink(a, link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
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
