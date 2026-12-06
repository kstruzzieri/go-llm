//go:build unix

package mcp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/conversation"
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
	// txlock is how a replacement connection's transaction takes the write
	// lock: "immediate" at BEGIN (RAG's read-write openers), "deferred" at
	// its first write (the other read-write openers exposing a database); ""
	// for the snapshot, which writes nothing, and for openers exposing no
	// database, whose owner packages check it (provider's, memory's and
	// transcript's DSN tests).
	txlock string
	// beside is what the opener keeps next to its database x.db after the
	// close, by name relative to the database's folder, and kind.
	beside map[string]string
	// seed, set for an opener that exposes no database, stores a record
	// with a unique token in the database at absolute path, through the
	// store itself opened by that path, and returns the token. Transcripts
	// have no reader: their seed only makes the token, which holds records.
	seed func(t *testing.T, path string) string
	open func(t *testing.T, input string) (dsnHandle, error)
}

// dsnHandle is what an opener opened.
type dsnHandle struct {
	db    *sql.DB // the database the opener reads through; nil when it exposes none
	close func() error
	// holds, set when db is nil, reports whether the opened store holds the
	// record seed stored at want under token, read through the store's own
	// API. A transcript store records token through itself, and holds reads
	// it back from want independently.
	holds func(t *testing.T, want, token string) bool
}

// recordStoreConfig is the record store's configuration as MCP opens it.
var recordStoreConfig = memory.RecordStoreConfig{Writer: memory.WriterMCP}

// feedbackKey is the routing-feedback key a seed stores under token.
func feedbackKey(token string) provider.FeedbackKey {
	return provider.FeedbackKey{Provider: "dsn-acceptance", Model: token, UseCase: "proof"}
}

// conversationsAt counts the conversations with id in the transcript
// database at absolute path, read through an independent read-only URI.
func conversationsAt(t *testing.T, path, id string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dsnFileURI(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM conversations WHERE id = ?", id).Scan(&n); err != nil {
		t.Fatalf("count conversation %q at %s: %v", id, path, err)
	}
	return n
}

// dsnOpeners is every opener under test, in a fixed order.
func dsnOpeners() []dsnOpener {
	store := func(open func(string) (*rag.SQLiteStore, error)) func(*testing.T, string) (dsnHandle, error) {
		return func(_ *testing.T, in string) (dsnHandle, error) {
			s, err := open(in)
			if err != nil {
				return dsnHandle{}, err
			}
			return dsnHandle{db: s.DB(), close: s.Close}, nil
		}
	}
	return []dsnOpener{
		{name: "rag.NewSQLiteStore", busy: 5 * time.Second, txlock: "immediate", open: store(rag.NewSQLiteStore)},
		{name: "rag.NewSQLiteStoreCreatingDir", busy: 5 * time.Second, txlock: "immediate", open: store(rag.NewSQLiteStoreCreatingDir)},
		{name: "rag.OpenSQLiteStoreReadOnly", snapshot: true, open: store(rag.OpenSQLiteStoreReadOnly)},
		{name: "rag.OpenSQLiteStoreReadOnlyChecked", snapshot: true, open: store(func(in string) (*rag.SQLiteStore, error) {
			return rag.OpenSQLiteStoreReadOnlyChecked(context.Background(), in, func(string) error { return nil })
		})},
		{
			name: "provider.OpenSQLiteFeedbackStore",
			seed: func(t *testing.T, path string) string {
				s, err := provider.OpenSQLiteFeedbackStore(t.Context(), path, provider.SQLiteFeedbackStoreConfig{})
				if err != nil {
					t.Fatalf("seed routing feedback at %s: %v", path, err)
				}
				defer func() { _ = s.Close() }()
				token := rand.Text()
				if err := s.Record(t.Context(), feedbackKey(token), provider.FeedbackSignal{Kind: provider.RoutingSignalSuccess}); err != nil {
					t.Fatalf("seed routing feedback at %s: %v", path, err)
				}
				return token
			},
			open: func(t *testing.T, in string) (dsnHandle, error) {
				s, err := provider.OpenSQLiteFeedbackStore(t.Context(), in, provider.SQLiteFeedbackStoreConfig{})
				if err != nil {
					return dsnHandle{}, err
				}
				return dsnHandle{close: s.Close, holds: func(t *testing.T, _, token string) bool {
					agg, err := s.Get(t.Context(), feedbackKey(token))
					if err != nil {
						t.Fatalf("read routing feedback: %v", err)
					}
					return agg.SampleCount == 1
				}}, nil
			},
		},
		{name: "memory.OpenHardenedDB", busy: 5 * time.Second, txlock: "deferred", open: func(t *testing.T, in string) (dsnHandle, error) {
			db, err := memory.OpenHardenedDB(t.Context(), in)
			if err != nil {
				return dsnHandle{}, err
			}
			return dsnHandle{db: db, close: db.Close}, nil
		}},
		{
			name:      "memory.OpenRecordStore",
			needsFile: true,
			beside:    map[string]string{"x.db.keys": "dir", "x.db.keys/current.pem": "file"}, // the signing key
			seed: func(t *testing.T, path string) string {
				rt, err := memory.OpenRecordStore(t.Context(), path, recordStoreConfig)
				if err != nil {
					t.Fatalf("seed an agent memory record at %s: %v", path, err)
				}
				defer func() { _ = rt.Close() }()
				rec, err := rt.Store().Create(t.Context(), memory.CreateRecordParams{Kind: memory.KindSemantic, Content: "dsn acceptance " + rand.Text()})
				if err != nil {
					t.Fatalf("seed an agent memory record at %s: %v", path, err)
				}
				return rec.ID
			},
			open: func(t *testing.T, in string) (dsnHandle, error) {
				rt, err := memory.OpenRecordStore(t.Context(), in, recordStoreConfig)
				if err != nil {
					return dsnHandle{}, err
				}
				return dsnHandle{close: rt.Close, holds: func(t *testing.T, _, id string) bool {
					_, err := rt.Store().Get(t.Context(), id, memory.RecordAccess{})
					return err == nil
				}}, nil
			},
		},
		{
			name: "transcript.Open",
			seed: func(*testing.T, string) string { return rand.Text() },
			open: func(t *testing.T, in string) (dsnHandle, error) {
				s, err := transcript.Open(t.Context(), in)
				if err != nil {
					return dsnHandle{}, err
				}
				return dsnHandle{close: s.Close, holds: func(t *testing.T, want, token string) bool {
					if err := s.Record(t.Context(), transcript.RecordInput{
						ConversationID: token,
						Request:        []conversation.Message{{Role: "user", Content: token}},
						Response:       conversation.Message{Role: "assistant", Content: "ok"},
					}); err != nil {
						t.Fatalf("record a transcript: %v", err)
					}
					return conversationsAt(t, want, token) == 1
				}}, nil
			},
		},
		{name: "mcp retrieval feedback", busy: 5 * time.Second, txlock: "deferred", open: func(t *testing.T, in string) (dsnHandle, error) {
			db, _, err := openRetrievalFeedbackWeighter(t.Context(), in)
			if err != nil {
				return dsnHandle{}, err
			}
			return dsnHandle{db: db, close: db.Close}, nil
		}},
		{name: "mcp.NewServer RAG", busy: 5 * time.Second, txlock: "immediate", open: func(t *testing.T, in string) (dsnHandle, error) {
			s, err := newDSNServer(t, in)
			if err != nil {
				return dsnHandle{}, err
			}
			return dsnHandle{db: ragDB(t, s), close: s.Close}, nil
		}},
	}
}

// seedStore stores o's unique record in the database at absolute path when
// o exposes no database, and returns its token ("" otherwise).
func seedStore(t *testing.T, o dsnOpener, path string) string {
	t.Helper()
	if o.seed == nil {
		return ""
	}
	return o.seed(t, path)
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
// database at want holding marker. With a database, the marker is read
// through it on a connection opened after the first, with the busy_timeout
// and transaction mode o promises, and the snapshot refuses a write; without
// one, the record seedStore stored at want under token is read back through
// the store. afterClose runs right after the close, before this check reads
// want again (a read-only read of a WAL database leaves its sidecars).
func assertOpened(t *testing.T, o dsnOpener, h dsnHandle, want, marker, token string, afterClose ...func()) {
	t.Helper()
	if h.db != nil {
		h.db.SetMaxIdleConns(0) // every statement below runs on a new connection
		var got string
		if err := h.db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != marker {
			_ = h.close()
			t.Fatalf("%s opened the database marked %q (%v); want %q, the one at %s", o.name, got, err, marker, want)
		}
		if o.busy > 0 {
			sqlitetest.AssertNewConnectionBusyTimeout(t, h.db, o.busy)
		}
		switch o.txlock {
		case "immediate":
			sqlitetest.AssertNewConnectionImmediateTx(t, h.db, dsnFileURI(want, ""))
		case "deferred":
			sqlitetest.AssertNewConnectionDeferredTx(t, h.db, dsnFileURI(want, ""))
		}
		if o.snapshot {
			if _, err := h.db.Exec("CREATE TABLE written(v)"); err == nil {
				t.Errorf("%s: a replacement connection wrote to the read-only snapshot", o.name)
			}
		}
	} else if !h.holds(t, want, token) {
		_ = h.close()
		t.Fatalf("%s opened a store without the record stored at %s; want that file", o.name, want)
	}
	if err := h.close(); err != nil {
		t.Fatalf("close %s: %v", o.name, err)
	}
	for _, f := range afterClose {
		f()
	}
	if m := dsnMarkerAt(t, want); m != marker {
		t.Errorf("marker at %s = %q after %s, want %q", want, m, o.name, marker)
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

// enterOrdinaryDir enters <root>/real/work, a fresh working directory, and
// returns root, that directory and its parent, where an anchor at the wrong
// root would land. Physical (alias false), $PWD and the kernel both spell
// it <root>/real/work. Through an alias, as a shell's cd through a symlink
// does, $PWD is <root>/link/work, clean and naming the same directory
// (spec §5.3, D12); the link fails the fixture on Unix (spec §12).
func enterOrdinaryDir(t *testing.T, alias bool) (root, cwd, parent string) {
	t.Helper()
	root = dsnTempDir(t)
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

// ordinaryTree is what enterOrdinaryDir's root holds after a row opened
// <root>/real/work/x.db and closed it, with the decoy <root>/real/x.db:
// nothing else, at any depth, but the link when alias and the files an
// opener keeps beside its database by design (extra, relative to the
// working directory).
func ordinaryTree(alias bool, extra map[string]string) map[string]string {
	tree := map[string]string{"real": "dir", "real/x.db": "file", "real/work": "dir", "real/work/x.db": "file"}
	if alias {
		tree["link"] = "symlink"
	}
	for name, kind := range extra {
		tree["real/work/"+name] = kind
	}
	return tree
}

// TestOrdinaryRelativeInputsDoNotMove is Review Focus 1 for the library and
// MCP openers (#891, spec §9.1): #891 anchors relative URIs (D1) and
// read-only plain paths (D9) at the kernel's working directory, and that
// must move nothing from an ordinary one. From a physical working directory,
// the no-alias baseline, and from one entered through a symlink, file:x.db
// and x.db, each with a fresh fixture, open the seeded x.db there: its
// marker reads back through the opener's database on a replacement
// connection that keeps the opener's busy_timeout and transaction mode, or,
// for an opener exposing no database, a unique record stored in that file
// reads back through the store; the decoy one level up, where an anchor at
// the wrong root lands, is untouched; after the close the fixture holds
// exactly its own entries, kinds included, and the files the opener keeps
// beside its database. Named mutations: anchor a relative input at the
// working directory's parent (every row opens the decoy); skip the walk, so
// a $PWD-anchored plain path keeps its symlinked spelling (the alias x.db
// rows fail the first-connection check).
func TestOrdinaryRelativeInputsDoNotMove(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, alias := range []bool{false, true} {
		for _, o := range dsnOpeners() {
			for _, in := range []string{"x.db", "file:x.db"} {
				t.Run(map[bool]string{false: "physical", true: "alias"}[alias]+"/"+o.name+"/"+in, func(t *testing.T) {
					root, cwd, parent := enterOrdinaryDir(t, alias)
					want, decoy := filepath.Join(cwd, "x.db"), filepath.Join(parent, "x.db")
					seedDSNMarker(t, want, "cwd")
					seedDSNMarker(t, decoy, "parent")
					token := seedStore(t, o, want)
					h, err := o.open(t, in)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, in, err)
					}
					assertOpened(t, o, h, want, "cwd", token, func() {
						sqlitetest.AssertTree(t, root, ordinaryTree(alias, o.beside))
					})
					assertUntouched(t, decoy, "parent")
				})
			}
		}
	}
}

// fragmentFixture is a fresh temp directory, entered, holding x.db marked
// "x" and a#b.db marked "hash"; it returns their paths.
func fragmentFixture(t *testing.T) (dir, x, hash string) {
	t.Helper()
	dir = dsnTempDir(t)
	t.Chdir(dir)
	x, hash = filepath.Join(dir, "x.db"), filepath.Join(dir, "a#b.db")
	seedDSNMarker(t, x, "x")
	seedDSNMarker(t, hash, "hash")
	return dir, x, hash
}

// TestCrossOpenerFragmentsA9 is A9 through every library and MCP opener
// (#891, spec §12; #680's own fragment tests stay in rag, provider and
// internal/sqlitedsn), each row on a fresh fixture holding x.db and a#b.db.
// A non-empty fragment, on an absolute or a relative URI, is refused with the
// fragment reason and leaves the directory, files and bytes, as it was. An
// empty trailing "#" and a filename's "#" escaped as %23 open the seeded file
// (marker, or a unique record for an opener exposing no database, read back
// through the opener), and the other file is untouched. file::memory:# opens
// under ReadWrite, names no main file and changes nothing; the read-only
// snapshot refuses it as naming no file, and the record store as naming no
// file to keep its keys beside, with the directory's bytes unchanged. Named
// mutations: drop the fragment check (the refusals open); render the DSN
// with the decoded filename, so its "#" starts a fragment (the %23 rows open
// "a" or fail the first-connection check); let Snapshot accept
// file::memory:# (the snapshot rows open an empty database); resolve the
// relative file:a%23b.db to the existing x.db (every %23 row fails, the
// stores exposing no database included).
func TestCrossOpenerFragmentsA9(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, o := range dsnOpeners() {
		t.Run(o.name, func(t *testing.T) {
			for i, refuse := range []func(x string) string{
				func(x string) string { return dsnFileURI(x, "") + "#frag" },
				func(string) string { return "file:x.db#frag" },
				func(x string) string { return dsnFileURI(x, "mode=rw") + "#frag" },
			} {
				t.Run("refused "+[]string{"absolute", "relative", "mode=rw"}[i], func(t *testing.T) {
					dir, x, _ := fragmentFixture(t)
					in := refuse(x)
					before := fileSnapshot(t, dir)
					h, err := o.open(t, in)
					if err == nil {
						_ = h.close()
						t.Fatalf("%s(%q) opened; want the fragment refused", o.name, in)
					}
					if !strings.Contains(err.Error(), "has a fragment") {
						t.Errorf("%s(%q): %v; want the fragment reason", o.name, in, err)
					}
					if after := fileSnapshot(t, dir); !maps.Equal(before, after) {
						t.Errorf("%s(%q) changed %s: %q, then %q", o.name, in, dir, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
					}
				})
			}
			for _, tc := range []struct {
				name string
				in   func(x, hash string) string
				hash bool // a#b.db opens, not x.db
			}{
				{"absolute empty fragment", func(x, _ string) string { return dsnFileURI(x, "") + "#" }, false},
				{"relative empty fragment", func(string, string) string { return "file:x.db#" }, false},
				{"absolute %23", func(_, hash string) string { return dsnFileURI(hash, "") }, true}, // the URL escapes '#' as %23
				{"relative %23", func(string, string) string { return "file:a%23b.db" }, true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					dir, x, hash := fragmentFixture(t)
					want, marker, other, otherMarker := x, "x", hash, "hash"
					if tc.hash {
						want, marker, other, otherMarker = hash, "hash", x, "x"
					}
					in := tc.in(x, hash)
					if tc.hash && !strings.Contains(in, "%23") {
						t.Fatalf("fixture: %q does not escape the filename's '#'", in)
					}
					token := seedStore(t, o, want)
					h, err := o.open(t, in)
					if err != nil {
						t.Fatalf("%s(%q): %v; want the seeded %s", o.name, in, err, want)
					}
					assertOpened(t, o, h, want, marker, token)
					assertUntouched(t, other, otherMarker)
					if _, err := os.Lstat(filepath.Join(dir, "a")); !errors.Is(err, fs.ErrNotExist) {
						t.Errorf("a %%23 filename reached a file cut at its '#': %v", err)
					}
				})
			}
			t.Run("file::memory:#", func(t *testing.T) {
				dir, _, _ := fragmentFixture(t)
				before := fileSnapshot(t, dir)
				h, err := o.open(t, "file::memory:#")
				switch {
				case o.snapshot:
					if err == nil || !strings.Contains(err.Error(), "a read-only snapshot needs a database file, and the input names none") {
						t.Errorf("%s(file::memory:#): %v; want it refused as naming no file", o.name, err)
					}
				case o.needsFile:
					if err == nil || !strings.Contains(err.Error(), "names no database file") {
						t.Errorf("%s(file::memory:#): %v; want it refused as naming no database file", o.name, err)
					}
				case err != nil:
					t.Errorf("%s(file::memory:#): %v; want an in-memory database", o.name, err)
				}
				if err == nil {
					if h.db != nil {
						var file string
						if err := h.db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil || file != "" {
							t.Errorf("%s(file::memory:#): main file %q (%v); want none", o.name, file, err)
						}
					}
					if err := h.close(); err != nil {
						t.Fatal(err)
					}
				}
				if after := fileSnapshot(t, dir); !maps.Equal(before, after) {
					t.Errorf("%s(file::memory:#) changed %s: %q, then %q", o.name, dir, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
				}
			})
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
				sqlitetest.Symlink(t, a, link)
				h, err := o.open(t, in)
				if err != nil {
					t.Fatalf("%s(%q): %v", o.name, in, err)
				}
				defer func() { _ = h.close() }()
				if h.db == nil {
					t.Skipf("%s exposes no database to open a replacement connection on", o.name)
				}
				next := link + ".next"
				if err := os.Symlink(b, next); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(next, link); err != nil {
					t.Fatal(err)
				}
				h.db.SetMaxIdleConns(0) // the read below runs on a connection opened after the retarget
				var got string
				if err := h.db.QueryRow("SELECT v FROM marker").Scan(&got); err != nil || got != "A" {
					t.Fatalf("%s(%q) after link.db moved to B.db: a new connection read %q (%v); want A, the file it opened", o.name, in, got, err)
				}
			})
		}
	}
}

// retargetCase is the test whose run TestA2RetargetRowSkipsSurviveRequiredMode
// judges, and retargetNoDBRows its rows that may skip: the openers exposing
// no database, each with a plain and a URI input.
const retargetCase = "TestA2SymlinkRetargetIsNotFollowed"

var retargetNoDBRows = func() map[string]string { // row -> its opener
	rows := map[string]string{}
	for _, o := range []string{"provider.OpenSQLiteFeedbackStore", "memory.OpenRecordStore", "transcript.Open"} {
		for _, in := range []string{"link.db", "file:link.db"} {
			rows[retargetCase+"/"+o+"/"+in] = o
		}
	}
	return rows
}()

// judgeRetargetRun judges one run of the retarget case (#891): out, its
// output with sqlitetest.FramedVerbose, and err, its exit. The case must
// pass at its top level with an exit that agrees, and its skipped rows must
// be exactly retargetNoDBRows, each skipped once with its own opener's
// reason as its own final reason. It returns every way the run differs.
func judgeRetargetRun(out []byte, err error) []string {
	if o, jerr := sqlitetest.JudgeRun(out, err, retargetCase); jerr != nil || o.Verdict != "PASS" {
		return []string{fmt.Sprintf("%s ended %+v (%v); want a top-level PASS", retargetCase, o, jerr)}
	}
	var problems []string
	skipped := map[string]bool{}
	for row, o := range sqlitetest.Outcomes(out) {
		if o.Verdict != "SKIP" {
			continue
		}
		skipped[row] = true
		opener, ok := retargetNoDBRows[row]
		if _, jerr := sqlitetest.JudgeRun(out, err, row); jerr != nil {
			problems = append(problems, row+": "+jerr.Error())
		} else if want := opener + " exposes no database to open a replacement connection on"; !ok || o.Reason != want {
			problems = append(problems, fmt.Sprintf("%s skipped: %s", row, o.Reason))
		}
	}
	for row := range retargetNoDBRows {
		if !skipped[row] {
			problems = append(problems, row+" did not skip")
		}
	}
	slices.Sort(problems)
	return problems
}

// TestA2RetargetRowSkipsSurviveRequiredMode shows that sqlitetest's
// RequireA2Env=1, which fails every skip meaning the A2 harness could not
// run, leaves the retarget case's own per-row skips as skips (#891): one run
// of TestA2SymlinkRetargetIsNotFollowed under it passes at its top level,
// and exactly the six rows of openers exposing no database skip, each for
// that reason (judgeRetargetRun, TestA2RetargetParentJudgesEachSkippedRow).
func TestA2RetargetRowSkipsSurviveRequiredMode(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+retargetCase+"$", sqlitetest.FramedVerbose, "-test.count=1")
	cmd.Env = append(os.Environ(), sqlitetest.RequireA2Env+"=1")
	out, err := cmd.CombinedOutput()
	if problems := judgeRetargetRun(out, err); problems != nil {
		t.Fatalf("under %s=1: %q:\n%s", sqlitetest.RequireA2Env, problems, out)
	}
}

// TestA2RetargetParentJudgesEachSkippedRow shows how judgeRetargetRun judges
// a run of the retarget case (#891), from synthetic framed output, so no row
// depends on the host: the six accepted skips under a top-level PASS are
// accepted; five of them, a skip given another opener's reason, a row with
// a database skipped for the accepted words, an accepted phrase in an
// earlier log entry followed by an unrelated skip, and a top-level verdict
// the exit disagrees with each fail, naming the row. Named mutations: count
// the skips instead of naming them (the five-row and wrong-row cases pass);
// read a row's reason from any of its entries (the earlier-phrase case
// passes).
func TestA2RetargetParentJudgesEachSkippedRow(t *testing.T) {
	const f = "\x16"
	accepted := func(row string) []string {
		return []string{"    acceptance_dsn_test.go:1: " + retargetNoDBRows[row] + " exposes no database to open a replacement connection on"}
	}
	// run renders a framed run of the case: each row with its log entries
	// and verdict, then the case's own verdict.
	run := func(rows map[string][]string, verdict string) []byte {
		var b strings.Builder
		b.WriteString(f + "=== RUN   " + retargetCase + "\n")
		for _, row := range slices.Sorted(maps.Keys(rows)) {
			b.WriteString(f + "=== RUN   " + row + "\n")
			for _, l := range rows[row] {
				b.WriteString(l + "\n")
			}
			v := "SKIP"
			if len(rows[row]) == 0 {
				v = "PASS"
			}
			b.WriteString(f + "--- " + v + ": " + row + " (0.00s)\n")
		}
		b.WriteString(f + "--- " + verdict + ": " + retargetCase + " (0.00s)\n" + f + "PASS\n")
		return []byte(b.String())
	}
	six := func() map[string][]string {
		rows := map[string][]string{retargetCase + "/rag.NewSQLiteStore/link.db": nil}
		for row := range retargetNoDBRows {
			rows[row] = accepted(row)
		}
		return rows
	}
	const provider = retargetCase + "/provider.OpenSQLiteFeedbackStore/link.db"
	const transcriptRow = retargetCase + "/transcript.Open/file:link.db"
	const ragRow = retargetCase + "/rag.NewSQLiteStore/link.db"
	for _, tc := range []struct {
		name    string
		edit    func(map[string][]string)
		verdict string
		err     error
		want    string // a problem naming it; "" wants none
	}{
		{"the six accepted skips", func(map[string][]string) {}, "PASS", nil, ""},
		{"five of them", func(r map[string][]string) { r[provider] = nil }, "PASS", nil, provider + " did not skip"},
		{"another opener's reason", func(r map[string][]string) { r[provider] = accepted(transcriptRow) }, "PASS", nil, provider + " skipped: transcript.Open exposes"},
		{"a row with a database skipped for the accepted words", func(r map[string][]string) {
			r[ragRow] = []string{"    acceptance_dsn_test.go:1: rag.NewSQLiteStore exposes no database to open a replacement connection on"}
		}, "PASS", nil, ragRow + " skipped: rag.NewSQLiteStore exposes"},
		{"an accepted phrase, then an unrelated skip", func(r map[string][]string) {
			r[provider] = append(accepted(provider), "    acceptance_dsn_test.go:2: a skip of no kind the case has")
		}, "PASS", nil, provider + " skipped: a skip of no kind the case has"},
		{"a top-level PASS with a failed exit", func(map[string][]string) {}, "PASS", errors.New("exit status 1"), retargetCase + " ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := six()
			tc.edit(rows)
			out := run(rows, tc.verdict)
			problems := judgeRetargetRun(out, tc.err)
			switch {
			case tc.want == "" && problems != nil:
				t.Errorf("judgeRetargetRun = %q; want no problem:\n%s", problems, out)
			case tc.want != "" && !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, tc.want) }):
				t.Errorf("judgeRetargetRun = %q; want a problem starting %q:\n%s", problems, tc.want, out)
			}
		})
	}
}
