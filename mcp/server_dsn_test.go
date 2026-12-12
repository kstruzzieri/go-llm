//go:build unix

package mcp

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/rag"
)

// dsnTempDir is a new temp dir spelled as a resolved Disk spells it:
// absolute, symlinks resolved (a macOS temp dir lives under /var, a link to
// /private/var). Take it before any Chdir.
func dsnTempDir(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(t.TempDir())
	if err == nil {
		p, err = filepath.EvalSymlinks(p)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// dsnFileURI is absolute path as a file: URI the test spells itself, escaped
// so '#', '?', '%' or spaces in a temp directory stay part of the name.
func dsnFileURI(path, rawQuery string) string {
	return (&url.URL{Scheme: "file", Path: path, RawQuery: rawQuery}).String()
}

// seedDSNMarker creates the database at absolute path, folders included,
// holding one marker row; it never goes through the opener under test.
func seedDSNMarker(t *testing.T, path, marker string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dsnFileURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker(v TEXT); INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatalf("seed %q: %v", path, err)
	}
}

// dsnMarkerAt reads the marker of the database at absolute path through an
// independent, escaped, read-only file: URI.
func dsnMarkerAt(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dsnFileURI(path, "mode=ro"))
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

// ragDB is the database s's RAG store opened.
func ragDB(t *testing.T, s *Server) *sql.DB {
	t.Helper()
	store, ok := s.store.(*rag.SQLiteStore)
	if !ok {
		t.Fatalf("RAG store is %T, want *rag.SQLiteStore", s.store)
	}
	return store.DB()
}

// writeRAGMarker stores marker in the new database s's RAG store opened; an
// existing marker means the store opened a seeded decoy instead.
func writeRAGMarker(t *testing.T, s *Server, marker string) {
	t.Helper()
	db := ragDB(t, s)
	var v string
	switch err := db.QueryRow("SELECT v FROM marker").Scan(&v); {
	case err == nil:
		t.Fatalf("the RAG store opened an existing database holding marker %q, want a new one", v)
	case !strings.Contains(err.Error(), "no such table"):
		t.Fatalf("probe the RAG store for a marker: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE marker(v TEXT); INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatalf("write marker %q: %v", marker, err)
	}
}

// ragMarker reads the marker through s's RAG store.
func ragMarker(t *testing.T, s *Server) string {
	t.Helper()
	var v string
	if err := ragDB(t, s).QueryRow("SELECT v FROM marker").Scan(&v); err != nil {
		t.Fatalf("read the marker through the RAG store: %v", err)
	}
	return v
}

// dirNames returns the sorted names in dir.
func dirNames(t *testing.T, dir string) []string {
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

// assertRAGSettings reads the read-write settings of s's RAG store on
// replacement connections: busy_timeout 5000 and BEGIN IMMEDIATE (a separate
// writer on path, its file, is refused before the transaction writes).
func assertRAGSettings(t *testing.T, s *Server, path string) {
	t.Helper()
	db := ragDB(t, s)
	sqlitetest.AssertNewConnectionBusyTimeout(t, db, 5*time.Second)
	sqlitetest.AssertNewConnectionImmediateTx(t, db, dsnFileURI(path, ""))
}

// assertDirNames fails unless dir holds exactly want (sorted).
func assertDirNames(t *testing.T, dir string, want ...string) {
	t.Helper()
	if got := dirNames(t, dir); !slices.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", dir, got, want)
	}
}

// newDSNServer starts an MCP server whose RAG store opens ragPath, against a
// mock Ollama.
func newDSNServer(t *testing.T, ragPath string) (*Server, error) {
	t.Helper()
	mock := httptest.NewServer(routingFallbackHandler(http.HandlerFunc(http.NotFound)))
	t.Cleanup(mock.Close)
	s, err := NewServer(context.Background(), WithOllamaURL(mock.URL), WithRAGPath(ragPath))
	if err == nil {
		t.Cleanup(func() { _ = s.Close() })
	}
	return s, err
}

// TestDSNRAGPathA8UncleanPWD is A8's D12 half through MCP (#891, spec §5.3,
// §12): kernel cwd A, B/link -> A/sub, PWD=B/link/../missing/.., input
// missing/rag.db, decoy seeded at B/missing/rag.db. Not seeded at the target:
// creating A/missing is what makes Go's os.Getwd accept that $PWD, so the
// first start creates one folder, on the kernel side, and a second start,
// when os.Getwd would follow $PWD to the decoy, opens the same file. The
// first start's replacement connections keep busy_timeout 5000 and BEGIN
// IMMEDIATE. Named mutations: anchor at an unclean $PWD (drop D12's clean
// check, or use os.Getwd), and the second start opens the decoy; resolve the
// creating-dir opener without Busy, or with TxLock "deferred".
func TestDSNRAGPathA8UncleanPWD(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	r := dsnTempDir(t)
	if err := os.MkdirAll(filepath.Join(r, "A", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r, "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, filepath.Join(r, "A", "sub"), filepath.Join(r, "B", "link"))
	decoy := filepath.Join(r, "B", "missing", "rag.db")
	seedDSNMarker(t, decoy, "decoy at B/missing")
	want := filepath.Join(r, "A", "missing", "rag.db")
	t.Chdir(filepath.Join(r, "A"))
	pwd := r + "/B/link/../missing/.." // literal: filepath.Join would clean it
	t.Setenv("PWD", pwd)
	if wd, err := os.Getwd(); err != nil || wd == pwd {
		t.Fatalf("fixture: os.Getwd() = %q, %v; want it to refuse PWD before A/missing exists", wd, err)
	}

	s, err := newDSNServer(t, "missing/rag.db")
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	writeRAGMarker(t, s, "first start")
	assertRAGSettings(t, s, want)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Exactly the fixture and the one folder and file the start created, on
	// the kernel side; checked before this test's own reads of either file.
	tree := map[string]string{
		"A": "dir", "A/sub": "dir", "A/missing": "dir", "A/missing/rag.db": "file",
		"B": "dir", "B/link": "symlink", "B/missing": "dir", "B/missing/rag.db": "file",
	}
	sqlitetest.AssertTree(t, r, tree)
	if m := dsnMarkerAt(t, want); m != "first start" {
		t.Errorf("marker at %s = %q, want the first start's", want, m)
	}
	// The fixture now holds what makes the old anchor differ: os.Getwd
	// accepts $PWD, and lexical cleaning of it lands on the decoy.
	if wd, err := os.Getwd(); err != nil || wd != pwd {
		t.Fatalf("fixture: os.Getwd() = %q, %v; want it to accept PWD %q", wd, err, pwd)
	}

	s, err = newDSNServer(t, "missing/rag.db")
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if m := ragMarker(t, s); m != "first start" {
		t.Errorf("second start opened the database holding %q, want the first start's", m)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	sqlitetest.AssertTree(t, r, tree) // the second start created nothing
	if m := dsnMarkerAt(t, decoy); m != "decoy at B/missing" {
		t.Errorf("decoy marker = %q, want it unchanged", m)
	}
}

// TestDSNRAGPathA8OneResolution is A8's D5 half (#891, spec §12): kernel cwd
// A/work, clean PWD=B/l, B/l -> A/new/../work (literal), input
// ../new/rag.db, A/new absent. $PWD names no directory until A/new exists,
// so the one resolution anchors at the kernel cwd: the folder and the open
// both land in A/new. Two resolutions, MCP's own for the folder and the
// store's for the open, would open B/new/rag.db (the seeded decoy) once
// mkdir makes the alias valid. Replacement connections keep busy_timeout 5000
// and BEGIN IMMEDIATE. Named mutations: two resolutions (develop's MCP);
// resolve the creating-dir opener without Busy, or with TxLock "deferred".
func TestDSNRAGPathA8OneResolution(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	r := dsnTempDir(t)
	if err := os.MkdirAll(filepath.Join(r, "A", "work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r, "B"), 0o755); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, r+"/A/new/../work", filepath.Join(r, "B", "l"))
	decoy := filepath.Join(r, "B", "new", "rag.db")
	seedDSNMarker(t, decoy, "decoy at B/new")
	want := filepath.Join(r, "A", "new", "rag.db")
	t.Chdir(filepath.Join(r, "A", "work"))
	pwd := r + "/B/l"
	t.Setenv("PWD", pwd)
	if _, err := os.Stat(pwd); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("fixture: stat PWD %q = %v; want it to name no directory before A/new exists", pwd, err)
	}

	s, err := newDSNServer(t, "../new/rag.db")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	writeRAGMarker(t, s, "A/new")
	assertRAGSettings(t, s, want)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Exactly the fixture and the one folder and file the start created;
	// checked before this test's own reads of either file.
	sqlitetest.AssertTree(t, r, map[string]string{
		"A": "dir", "A/work": "dir", "A/new": "dir", "A/new/rag.db": "file",
		"B": "dir", "B/l": "symlink", "B/new": "dir", "B/new/rag.db": "file",
	})
	if m := dsnMarkerAt(t, want); m != "A/new" {
		t.Errorf("marker at %s = %q, want the store's", want, m)
	}
	if m := dsnMarkerAt(t, decoy); m != "decoy at B/new" {
		t.Errorf("decoy marker = %q, want it unchanged", m)
	}
	// The fixture held the case: A/new made $PWD name the working directory.
	if wd, err := os.Getwd(); err != nil || wd != pwd {
		t.Fatalf("fixture: os.Getwd() = %q, %v; want it to accept PWD %q once A/new exists", wd, err, pwd)
	}
}

// TestDSNRAGPathAuthorityWithoutPath is §12's "Authority without path" row
// through MCP (#891, r3 P2-2): each input is refused with the resolver's
// reason (SQLite itself rejects the last two, so the assertion is the
// reason), and MCP's constructor creates nothing. Named mutations: drop the
// resolver's authority rule (SQLite's own error replaces the reason); create
// filepath.Dir of the raw input first (a "file:" folder appears).
func TestDSNRAGPathAuthorityWithoutPath(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, input := range []string{"file://localhost", "file://", "file://localhost?mode=memory", "file://?x=1"} {
		t.Run(input, func(t *testing.T) {
			cwd := dsnTempDir(t)
			t.Chdir(cwd)
			s, err := newDSNServer(t, input)
			if err == nil {
				t.Fatalf("NewServer(WithRAGPath(%q)) opened a store; want it refused", input)
			}
			if s != nil {
				t.Errorf("NewServer returned a server with its error %v", err)
			}
			if want := "URI has an authority and no path"; !strings.Contains(err.Error(), want) {
				t.Errorf("NewServer err = %v; want the reason %q", err, want)
			}
			assertDirNames(t, cwd)
		})
	}
}

// TestDSNRAGPathPlainAbsolute is §12's "Plain, absolute" row through MCP
// (#891, r2 P1-1): from a working directory that is not "/", an absent
// absolute destination gets its folder at <root>/data, where the store's
// marker reads back, and nothing appears under the working directory. Named
// mutation: filepath.Join(wd, input) for an absolute input (the folder
// lands at <cwd><root>/data).
func TestDSNRAGPathPlainAbsolute(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	root, cwd := dsnTempDir(t), dsnTempDir(t)
	t.Chdir(cwd)
	target := filepath.Join(root, "data", "rag.db")
	s, err := newDSNServer(t, target)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	writeRAGMarker(t, s, "absolute")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertDirNames(t, cwd)
	assertDirNames(t, root, "data")
	if m := dsnMarkerAt(t, target); m != "absolute" {
		t.Errorf("marker at %s = %q, want the store's", target, m)
	}
}

// TestDSNRetrievalFeedbackChecksMainFile is D10 for MCP's retrieval-feedback
// weighter (#891, spec §8, §10 "Shared cache"): a disk URI with cache=shared
// joins a held shared-cache in-memory database of the same name, and the
// weighter's first-connection check refuses it before WAL or migrations touch
// that database. Named mutation: drop the weighter's CheckMainFile
// (EnableWAL then accepts the memory journal mode and the weighter opens
// the held memory database).
func TestDSNRetrievalFeedbackChecksMainFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	ctx := t.Context()
	path := filepath.Join(dsnTempDir(t), "feedback.db")
	held, err := sql.Open("sqlite", dsnFileURI(path, "mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	conn, err := held.Conn(ctx) // keeps the memory database alive
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(ctx, "CREATE TABLE marker(v TEXT); INSERT INTO marker VALUES ('memory')"); err != nil {
		t.Fatal(err)
	}

	db, _, err := openRetrievalFeedbackWeighter(ctx, dsnFileURI(path, "cache=shared"))
	if err == nil {
		_ = db.Close()
		t.Fatal("the weighter opened the held memory database")
	}
	if !strings.Contains(err.Error(), `SQLite opened "", not the hardened file`) {
		t.Errorf("err = %v; want the first-connection mismatch", err)
	}
	var tables string
	if err := conn.QueryRowContext(ctx, "SELECT group_concat(name) FROM sqlite_schema").Scan(&tables); err != nil || tables != "marker" {
		t.Errorf("held database tables = %q, %v; want only marker", tables, err)
	}
}

// TestDSNRetrievalFeedbackDeferredTx reads the weighter's transaction mode on
// a replacement connection (#891, spec §8: Lexical, ReadWrite, 5 s, no
// _txlock): BEGIN stays deferred, so a separate writer still gets the write
// lock before the transaction writes. Its busy_timeout is read on a
// replacement connection by TestOpenRetrievalFeedbackWeighterWaitsForLockedWALFile.
// Named mutation: resolve with TxLock "immediate".
func TestDSNRetrievalFeedbackDeferredTx(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(dsnTempDir(t), "feedback.db")
	db, _, err := openRetrievalFeedbackWeighter(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlitetest.AssertNewConnectionDeferredTx(t, db, dsnFileURI(path, ""))
}

// dsnCanary is a synthetic credential in a database input's query (#891,
// C1): a display of an opener's error must never show it.
const dsnCanary = "SYNTH_CANARY_C1"

// captureLog sends the standard logger to a buffer until the test ends. Not
// parallel: the logger is process-global.
func captureLog(t *testing.T) *strings.Builder {
	t.Helper()
	var buf strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// holdSharedMemory holds open a shared-cache in-memory database named by
// path's file: URI, so a disk URI with cache=shared for path joins it and
// fails CheckMainFile after resolution.
func holdSharedMemory(t *testing.T, path string) {
	t.Helper()
	held, err := sql.Open("sqlite", dsnFileURI(path, "mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	conn, err := held.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ExecContext(t.Context(), "CREATE TABLE marker(v TEXT)"); err != nil {
		t.Fatal(err)
	}
}

// TestFeedbackLogShowsNoDatabaseInput is C1's nonfatal half (#891): when the
// retrieval-feedback database fails to open, the degraded-startup log names
// the stage and a bounded cause (the resolver's reason, or fixed words after
// resolution), never the input, whose query can carry a credential. Rows: a
// resolver refusal, and a first-connection mismatch after resolution, whose
// wrapped error quotes the input. Mutation: log the error with %v.
func TestFeedbackLogShowsNoDatabaseInput(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := dsnTempDir(t)
	collide := filepath.Join(dir, "collide.db")
	holdSharedMemory(t, collide)
	for _, tc := range []struct{ name, input, want string }{
		{"refused", "file:x.db?token=" + dsnCanary + "&mode=bad", "mode is not exactly ro, rw, rwc or memory"},
		{"after resolution", dsnFileURI(collide, "cache=shared&token="+dsnCanary), "the database could not be opened"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			t.Chdir(dsnTempDir(t))
			mock := httptest.NewServer(routingFallbackHandler(http.HandlerFunc(http.NotFound)))
			t.Cleanup(mock.Close)
			s, err := NewServer(t.Context(), WithOllamaURL(mock.URL), WithRAGPath(filepath.Join(dir, tc.name, "rag.db")), WithRetrievalFeedback(tc.input))
			if err != nil {
				t.Fatalf("NewServer: %v; want a degraded start", err)
			}
			_ = s.Close()
			out := buf.String()
			if strings.Contains(out, dsnCanary) {
				t.Errorf("log shows the database input's query: %q", out)
			}
			if want := "mcp: behavioral feedback disabled: open retrieval feedback db: " + tc.want; !strings.Contains(out, want) {
				t.Errorf("log = %q; want %q", out, want)
			}
		})
	}
}

// TestStoreOpenErrorKeepsTheDetail (#891, C1): NewServer's error for a
// database it cannot open is a *StoreOpenError naming the store, and keeps
// the opener's full error, input included, for library callers; the
// display boundary (go-llm-mcp) bounds it. Every row is a resolver refusal.
func TestStoreOpenErrorKeepsTheDetail(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	input := "file:x.db?token=" + dsnCanary + "&mode=bad"
	for _, tc := range []struct {
		store string
		opt   Option
	}{
		{"RAG store", WithRAGPath(input)},
		{"transcript store", WithTranscriptStore(input)},
		{"agent memory store", WithAgentMemoryPath(input)},
	} {
		t.Run(tc.store, func(t *testing.T) {
			t.Chdir(dsnTempDir(t))
			mock := httptest.NewServer(routingFallbackHandler(http.HandlerFunc(http.NotFound)))
			t.Cleanup(mock.Close)
			opts := []Option{WithOllamaURL(mock.URL), tc.opt}
			if tc.store != "RAG store" {
				opts = append(opts, WithRAGDisabled())
			}
			s, err := NewServer(t.Context(), opts...)
			if err == nil {
				_ = s.Close()
				t.Fatal("NewServer opened the store; want the mode refusal")
			}
			var se *StoreOpenError
			if !errors.As(err, &se) || se.Store != tc.store {
				t.Fatalf("NewServer err = %#v; want a *StoreOpenError for %q", err, tc.store)
			}
			if want := "mcp: open " + tc.store + ": "; !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), dsnCanary) {
				t.Errorf("err = %q; want the prefix %q and the opener's full error", err, want)
			}
		})
	}
}
