package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// seedMarkerDB creates the database at absolute path holding one marker row
// (#891, spec §12, Seeded marker). It opens path through an escaped file: URI
// the test spells itself, never through the opener under test, so the marker
// read back through an opener proves which file that opener reached. The
// database keeps a rollback journal.
func seedMarkerDB(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", fileURI(t, path, ""))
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

// fileURI is absolute path as an escaped file: URI with rawQuery appended, so
// '#', '?', '%' or spaces in a temp directory stay part of the name. Every
// connection a test opens itself goes through it: a bare pathname DSN is cut
// at its first '?' by the driver.
func fileURI(t *testing.T, path, rawQuery string) string {
	t.Helper()
	u, err := sqlitedsn.FileURL(path)
	if err != nil {
		t.Fatal(err)
	}
	u.RawQuery = rawQuery
	return u.String()
}

// markerOf reads the marker row through db.
func markerOf(t *testing.T, db *sql.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&v); err != nil {
		t.Fatalf("read the marker: %v", err)
	}
	return v
}

// writeMarker creates the marker table through db and stores marker in it.
func writeMarker(t *testing.T, db *sql.DB, marker string) {
	t.Helper()
	if _, err := db.Exec("CREATE TABLE marker(v TEXT)"); err != nil {
		t.Fatalf("write marker %q: %v", marker, err)
	}
	if _, err := db.Exec("INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatalf("write marker %q: %v", marker, err)
	}
}

// markerAt reads the marker of the database at absolute path through an
// independent, escaped, read-only file: URI.
func markerAt(t *testing.T, path string) string {
	t.Helper()
	db, err := sql.Open("sqlite", fileURI(t, path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	return markerOf(t, db)
}

// physicalDir is dir as a resolved Disk spells it: absolute, with symlinks
// resolved on Unix (a macOS temp dir lives under /var, a link to
// /private/var), lexical on Windows.
func physicalDir(t *testing.T, dir string) string {
	t.Helper()
	p, err := filepath.Abs(dir)
	if err == nil && runtime.GOOS != "windows" {
		p, err = filepath.EvalSymlinks(p)
	}
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// listDir returns the names in dir.
func listDir(t *testing.T, dir string) []string {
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

// recordDSN is an sql.Open stand-in that stores the DSN of its last call in
// *dsn, then opens it (#891, C2). A store keeps no copy of its DSN, so a test
// sees the DSN a constructor opens at that constructor's per-call seam.
func recordDSN(dsn *string) sqlOpenFunc {
	return func(driverName, dataSourceName string) (*sql.DB, error) {
		*dsn = dataSourceName
		return sql.Open(driverName, dataSourceName)
	}
}

// busyTimeoutFields returns the decoded _pragma values of dsn's query that
// mention busy_timeout.
func busyTimeoutFields(t *testing.T, dsn string) []string {
	t.Helper()
	_, query, _ := strings.Cut(dsn, "?")
	var out []string
	for _, f := range strings.Split(query, "&") {
		k, v, _ := strings.Cut(f, "=")
		v, err := url.QueryUnescape(v)
		if err != nil {
			t.Fatalf("decode %q: %v", f, err)
		}
		if k == "_pragma" && strings.Contains(strings.ToLower(v), "busy_timeout") {
			out = append(out, v)
		}
	}
	return out
}

// holdSharedLock holds a SHARED lock on the rollback-journal database at
// path until release: one connection in EXCLUSIVE locking mode keeps the
// lock its first read takes. Another writer can still take RESERVED and
// PENDING, but cannot commit until release. release is idempotent and also
// runs at cleanup.
func holdSharedLock(t *testing.T, path string) (release func()) {
	t.Helper()
	db, err := sql.Open("sqlite", fileURI(t, path, ""))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	var once sync.Once
	release = func() { once.Do(func() { _ = db.Close() }) }
	t.Cleanup(release)
	if _, err := db.Exec("PRAGMA locking_mode=EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM marker").Scan(&n); err != nil {
		t.Fatalf("lock holder read: %v", err)
	}
	return release
}

// TestStoreFormatsWithoutItsDSN (#891, C2): an accepted DSN can carry a
// credential in its query, and an embedder may log a store with %v, %+v or
// %#v. A store keeps no copy of its DSN, so no format of it shows the query
// (fmt prints the fields of the struct a pointer names). Mutation: keep the
// DSN in a store field.
func TestStoreFormatsWithoutItsDSN(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const canary = "SYNTH_CANARY_C2"
	path := filepath.Join(t.TempDir(), "x.db")
	seedMarkerDB(t, path, "x")
	for _, opener := range []struct {
		name string
		open func(string) (*SQLiteStore, error)
	}{
		{"NewSQLiteStore", NewSQLiteStore},
		{"NewSQLiteStoreCreatingDir", NewSQLiteStoreCreatingDir},
		{"OpenSQLiteStoreReadOnly", OpenSQLiteStoreReadOnly},
	} {
		store, err := opener.open(fileURI(t, path, "token="+canary))
		if err != nil {
			t.Fatalf("%s: %v", opener.name, err)
		}
		if m := markerOf(t, store.db); m != "x" {
			t.Errorf("%s: marker = %q, want x", opener.name, m)
		}
		for _, verb := range []string{"%v", "%+v", "%#v"} {
			if out := fmt.Sprintf(verb, store); strings.Contains(out, canary) {
				t.Errorf("%s: %s of the store shows the DSN's query: %s", opener.name, verb, out)
			}
		}
		_ = store.Close()
	}
}

// TestDSNRelativeURIStaysOnItsFile is A1 through rag.NewSQLiteStore (#891,
// spec §9.2, §12): a relative file: URI is resolved once, at open, so a
// connection the pool opens after a Chdir still reaches the first file, not
// the decoy in the new working directory, and keeps go-llm's busy_timeout
// and BEGIN IMMEDIATE. Red on develop, which handed SQLite the relative URI.
// Mutation: resolve with TxLock "deferred" (the transaction check fails).
func TestDSNRelativeURIStaysOnItsFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	first, other := t.TempDir(), t.TempDir()
	seedMarkerDB(t, filepath.Join(first, "x.db"), "first")
	seedMarkerDB(t, filepath.Join(other, "x.db"), "decoy")
	t.Chdir(first)
	store, err := NewSQLiteStore("file:x.db")
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := markerOf(t, store.db); m != "first" {
		t.Fatalf("marker = %q, want first", m)
	}
	t.Chdir(other)
	sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second) // drops idle connections
	sqlitetest.AssertNewConnectionImmediateTx(t, store.db, fileURI(t, filepath.Join(first, "x.db"), ""))
	if m := markerOf(t, store.db); m != "first" {
		t.Errorf("a connection opened after the Chdir read marker %q, want first", m)
	}
	if got := listDir(t, other); !slices.Equal(got, []string{"x.db"}) {
		t.Errorf("the new working directory holds %q, want only the decoy x.db", got)
	}
}

// TestDSNBusyTimeoutForms is A3's integration half through rag.NewSQLiteStore
// (#891, spec §7, §12). A lookup (_pragma=busy_timeout) is not a setter, so
// go-llm's 5000 ms default is still in place on a replacement connection
// (mutation: count the lookup as a setter). An accepted setter beside a
// header write (application_id=7) runs first, so the open waits for a
// competing lock and succeeds once it is released.
//
// The lock is a held SHARED lock on a rollback-journal file, so a writer
// takes RESERVED and then waits to commit. Control, under one held lock: a
// raw DSN that modernc runs the other way round (main.busy_timeout is not
// moved ahead of application_id) fails with SQLITE_BUSY. Then, under a fresh
// lock, the opener runs in the background; a probe's BEGIN IMMEDIATE turning
// SQLITE_BUSY shows the opener holds RESERVED, inside its header write, and
// waiting rather than failed. Only then does the lock stay held for a
// further 300 ms and get released; the opener must not return before that
// release and must then succeed. No timer races the opener's start.
// Mutation: drop the caller's setter (the header write then fails at once).
func TestDSNBusyTimeoutForms(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	t.Run("lookup keeps the default", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "x.db")
		seedMarkerDB(t, path, "x")
		store, err := NewSQLiteStore(fileURI(t, path, "_pragma=busy_timeout"))
		if err != nil {
			t.Fatalf("NewSQLiteStore: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		if m := markerOf(t, store.db); m != "x" {
			t.Errorf("marker = %q, want x", m)
		}
		sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second)
	})
	t.Run("setter runs before a header write", func(t *testing.T) {
		ctx := context.Background()
		path := filepath.Join(t.TempDir(), "x.db")
		seedMarkerDB(t, path, "x")
		header := "_pragma=" + url.QueryEscape("application_id=7")

		release := holdSharedLock(t, path)
		control, err := sql.Open("sqlite", fileURI(t, path, header+"&_pragma="+url.QueryEscape("main.busy_timeout(250)")))
		if err != nil {
			t.Fatal(err)
		}
		conn, err := control.Conn(ctx)
		if err == nil {
			_ = conn.Close()
		}
		_ = control.Close()
		if err == nil || !strings.Contains(err.Error(), "SQLITE_BUSY") {
			t.Fatalf("control (timeout installed after the header write) under a held lock: %v; want SQLITE_BUSY", err)
		}
		release()

		probe, err := sql.Open("sqlite", fileURI(t, path, ""))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = probe.Close() }()
		pc, err := probe.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pc.Close() }()

		release = holdSharedLock(t, path)
		input := fileURI(t, path, header+"&_pragma=busy_timeout(10000)")
		type result struct {
			store *SQLiteStore
			err   error
			at    time.Time
		}
		done := make(chan result, 1)
		go func() {
			s, err := NewSQLiteStore(input)
			done <- result{s, err, time.Now()}
		}()
		returnedEarly := func(r result) {
			if r.store != nil {
				_ = r.store.Close()
			}
			t.Fatalf("NewSQLiteStore returned while the lock was held: %v; want it to wait", r.err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; {
			select {
			case r := <-done:
				returnedEarly(r)
			default:
			}
			_, err := pc.ExecContext(ctx, "BEGIN IMMEDIATE")
			if err != nil && strings.Contains(err.Error(), "SQLITE_BUSY") {
				break // the opener holds RESERVED and waits to commit
			}
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			if _, err := pc.ExecContext(ctx, "ROLLBACK"); err != nil {
				t.Fatalf("probe: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatal("the opener never took the write lock")
			}
			time.Sleep(time.Millisecond)
		}
		const hold = 300 * time.Millisecond
		time.Sleep(hold)
		select {
		case r := <-done:
			returnedEarly(r)
		default:
		}
		released := time.Now()
		release()
		r := <-done
		if r.err != nil {
			t.Fatalf("NewSQLiteStore with the setter beside the header write: %v", r.err)
		}
		t.Cleanup(func() { _ = r.store.Close() })
		if r.at.Before(released) {
			t.Errorf("open returned at %v, before the lock was released at %v", r.at, released)
		}
		var id int
		if err := r.store.db.QueryRow("PRAGMA application_id").Scan(&id); err != nil || id != 7 {
			t.Errorf("application_id = %d, %v; want 7", id, err)
		}
		if m := markerOf(t, r.store.db); m != "x" {
			t.Errorf("marker = %q, want x", m)
		}
	})
}

// TestDSNCallerBusyTimeoutWins is A4 (#891, spec §7, §12): a caller's
// busy_timeout setter replaces go-llm's default instead of sitting beside it.
// The DSN the store passed to sql.Open carries exactly one timeout field,
// and a replacement connection reports 250 ms. Both are needed: modernc runs
// either of two setters first, so a DSN carrying both can still report 250,
// and a DSN that lost the caller's setter reports 5000. The opened DSN has
// two fields (the setter and _txlock); under urlmaxqueryparams=3 modernc's
// own parse accepts two and refuses a third, so a field added at the
// sql.Open call itself fails the open even if the seam that records the
// DSN were bypassed. A replacement connection also keeps BEGIN IMMEDIATE.
// Mutations: add the default beside the setter; append a second setter to
// the sql.Open argument; resolve with TxLock "deferred".
func TestDSNCallerBusyTimeoutWins(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // seeding is not under test
	dir := t.TempDir()
	seedMarkerDB(t, filepath.Join(dir, "x.db"), "x")
	t.Setenv("GODEBUG", "urlmaxqueryparams=3")
	t.Chdir(dir)
	var dsn string
	store, err := newSQLiteStore("file:x.db?_pragma=busy_timeout(250)", recordDSN(&dsn))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got := busyTimeoutFields(t, dsn); !slices.Equal(got, []string{"busy_timeout(250)"}) {
		t.Errorf("opened DSN %q has timeout fields %q, want exactly the caller's", dsn, got)
	}
	if m := markerOf(t, store.db); m != "x" {
		t.Errorf("marker = %q, want x", m)
	}
	sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 250*time.Millisecond)
	sqlitetest.AssertNewConnectionImmediateTx(t, store.db, fileURI(t, filepath.Join(dir, "x.db"), ""))
}

// TestDSNCountsOnlyTheFinalQuery is A6 (#891, spec §6.4, §12): three _txlock
// fields at urlmaxqueryparams=3 become one timeout and one _txlock=immediate,
// two fields, so the open is accepted and the DSN the store opened carries
// one _txlock. On a replacement connection a normal read-write BeginTx then
// takes the write lock at once: a separate writer is refused before the
// transaction writes anything, and reports go-llm's busy_timeout 5000. The
// same limit makes modernc refuse a third field added at the sql.Open call.
// Mutations: count the original fields; check the query after adding the
// timeout but before collapsing _txlock; append a field to the sql.Open
// argument; resolve without Busy.
func TestDSNCountsOnlyTheFinalQuery(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // seeding is not under test
	path := filepath.Join(t.TempDir(), "x.db")
	seedMarkerDB(t, path, "x")
	input := fileURI(t, path, "_txlock=deferred&_txlock=deferred&_txlock=exclusive")
	t.Setenv("GODEBUG", "urlmaxqueryparams=3")
	var dsn string
	store, err := newSQLiteStore(input, recordDSN(&dsn))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if n := strings.Count(dsn, "_txlock="); n != 1 || !strings.HasSuffix(dsn, "&_txlock=immediate") {
		t.Errorf("opened DSN %q: want exactly one _txlock, immediate", dsn)
	}
	if m := markerOf(t, store.db); m != "x" {
		t.Errorf("marker = %q, want x", m)
	}
	sqlitetest.AssertNewConnectionImmediateTx(t, store.db, fileURI(t, path, ""))
	sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second)
}

// TestDSNCreatingDirQueryLimit is A7's RAG boundary (#891, spec §6.4, §12,
// g P2-3): RAG adds two fields (the timeout and _txlock), so at
// urlmaxqueryparams=2 a plain path and a file: URI, each under a missing
// parent, are refused with the limit reason and the parent stays absent; at
// 3 both open, a marker written through the store reads back from the
// expected file, and replacement connections keep the read-write settings
// (busy_timeout 5000, BEGIN IMMEDIATE): NewSQLiteStoreCreatingDir is public,
// so its own resolution is pinned here, not only through NewSQLiteStore.
// Mutations: resolve it without Busy, or with TxLock "deferred".
func TestDSNCreatingDirQueryLimit(t *testing.T) {
	root := t.TempDir()
	cases := func(limit string) map[string]string { // input -> its expected file
		plain, uri := filepath.Join(root, "plain"+limit, "x.db"), filepath.Join(root, "uri"+limit, "x.db")
		return map[string]string{plain: plain, fileURI(t, uri, ""): uri}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=2")
	for input, file := range cases("2") {
		store, err := NewSQLiteStoreCreatingDir(input)
		if err == nil {
			_ = store.Close()
			t.Errorf("NewSQLiteStoreCreatingDir(%q) at limit 2 succeeded; want the limit refusal", input)
			continue
		}
		if !strings.Contains(err.Error(), "final query") {
			t.Errorf("NewSQLiteStoreCreatingDir(%q) at limit 2: %v; want the final-query limit reason", input, err)
		}
		if _, err := os.Lstat(filepath.Dir(file)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("after the refusal of %q, its parent: %v; want it absent", input, err)
		}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=3")
	for input, file := range cases("3") {
		store, err := NewSQLiteStoreCreatingDir(input)
		if err != nil {
			t.Errorf("NewSQLiteStoreCreatingDir(%q) at limit 3: %v", input, err)
			continue
		}
		writeMarker(t, store.db, "limit3")
		sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second)
		sqlitetest.AssertNewConnectionImmediateTx(t, store.db, fileURI(t, file, ""))
		_ = store.Close()
		if m := markerAt(t, file); m != "limit3" {
			t.Errorf("marker at %q after opening %q = %q, want limit3", file, input, m)
		}
	}
}

// TestDSNCreatingDirOpensTheNamedFile is Review Focus 2-5 end to end through
// a real opener (#891): rag.NewSQLiteStoreCreatingDir, from a temp working
// directory, against a seeded expected file and the decoys a cut, unescaped
// or twice-escaped DSN would open instead. Each input reads the expected
// file's marker, and a replacement connection keeps the read-write settings
// (busy_timeout 5000, BEGIN IMMEDIATE); after the close every decoy keeps
// its own marker and the directory holds exactly the seeded entries. An
// empty mode= is refused and its absent parent stays absent. Windows runs
// every row but the two whose names it cannot hold. Named mutations: render
// the DSN unescaped, "file:" + path + "?" + query (the '?' row no longer
// opens its file); resolve without Busy, or with TxLock "deferred" (every
// opening row fails).
func TestDSNCreatingDirOpensTheNamedFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, tc := range []struct {
		name, input, want string   // want: the file it opens, relative to the working directory
		decoys            []string // files it must not open
		notOnWindows      string   // why Windows cannot run the row; "" runs it everywhere
	}{
		{"? # and % in a plain path", "we?ird#na%me.db", "we?ird#na%me.db", []string{"we", "we?ird"}, "Windows file names cannot hold '?'"},
		{"a space", "a b.db", "a b.db", []string{"a%20b.db"}, ""},
		{"an escaped slash in a URI", "file:a%2Fb.db", "a/b.db", []string{"a%2Fb.db"}, ""},
		{"an upper-case scheme is a filename", "FILE:x.db", "FILE:x.db", []string{"x.db"}, "on Windows the ':' in FILE:x.db names an alternate data stream of FILE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.notOnWindows != "" && runtime.GOOS == "windows" {
				t.Skip(tc.notOnWindows)
			}
			dir := t.TempDir()
			t.Chdir(dir)
			tree := map[string]string{tc.want: "file"}
			if parent := filepath.Dir(tc.want); parent != "." {
				if err := os.MkdirAll(filepath.Join(dir, parent), 0o755); err != nil {
					t.Fatal(err)
				}
				tree[parent] = "dir"
			}
			seedMarkerDB(t, filepath.Join(dir, tc.want), "want")
			for _, d := range tc.decoys {
				seedMarkerDB(t, filepath.Join(dir, d), "decoy")
				tree[d] = "file"
			}
			store, err := NewSQLiteStoreCreatingDir(tc.input)
			if err != nil {
				t.Fatalf("NewSQLiteStoreCreatingDir(%q): %v", tc.input, err)
			}
			m := markerOf(t, store.db)
			sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second)
			sqlitetest.AssertNewConnectionImmediateTx(t, store.db, fileURI(t, filepath.Join(dir, tc.want), ""))
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if m != "want" {
				t.Errorf("NewSQLiteStoreCreatingDir(%q) read marker %q; want the one in %q", tc.input, m, tc.want)
			}
			for _, d := range tc.decoys {
				if m := markerAt(t, filepath.Join(dir, d)); m != "decoy" {
					t.Errorf("decoy %q holds marker %q after opening %q; want it untouched", d, m, tc.input)
				}
			}
			sqlitetest.AssertTree(t, dir, tree)
		})
	}
	t.Run("an empty mode=", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		store, err := NewSQLiteStoreCreatingDir("file:missing/x.db?mode=")
		if err == nil {
			_ = store.Close()
			t.Fatal("NewSQLiteStoreCreatingDir accepted an empty mode=")
		}
		if got := sqlitedsn.Reason(err); got != "mode is not exactly ro, rw, rwc or memory" {
			t.Errorf("refusal %v has reason %q; want the mode-value reason", err, got)
		}
		sqlitetest.AssertTree(t, dir, map[string]string{})
	})
}

// TestDSNReadOnlyAtTheDriverLimit is the read-only half of the driver-boundary
// check (#891, spec §6.4). The Snapshot DSN of a plain path has exactly three
// fields (mode=ro, immutable=1, cache=private). At urlmaxqueryparams=4
// modernc's own parse accepts three and refuses a fourth, so the seeded file
// opens and reads its marker, while a field added at the sql.Open call fails
// the open. Mutation: sql.Open(dsn+"&x=1").
func TestDSNReadOnlyAtTheDriverLimit(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // seeding is not under test
	path := filepath.Join(t.TempDir(), "x.db")
	seedMarkerDB(t, path, "x")
	t.Setenv("GODEBUG", "urlmaxqueryparams=4")
	var dsn string
	store, err := openSQLiteStoreReadOnlyChecked(context.Background(), path, nil, recordDSN(&dsn))
	if err != nil {
		t.Fatalf("OpenSQLiteStoreReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, query, _ := strings.Cut(dsn, "?"); len(strings.Split(query, "&")) != 3 {
		t.Errorf("opened DSN %q: want exactly three query fields", dsn)
	}
	if m := markerOf(t, store.db); m != "x" {
		t.Errorf("marker = %q, want x", m)
	}
}

// TestOpenSQLiteStoreReadOnlySnapshotMissing is the opener half of §12's
// "Plain, Snapshot, missing" row (#891, D16, r3 P3): the resolver does not
// stat under Snapshot, so the read-only opener does, after resolving. A
// missing file is refused with an error wrapping os.ErrNotExist whose path is
// the walked Disk, and nothing is created. Red on develop, where SQLite's own
// open failure wrapped no os.ErrNotExist.
func TestOpenSQLiteStoreReadOnlySnapshotMissing(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	store, err := OpenSQLiteStoreReadOnly("missing.db")
	if store != nil {
		_ = store.Close()
		t.Error("OpenSQLiteStoreReadOnly returned a store for a missing file")
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenSQLiteStoreReadOnly(missing.db): %v; want an error wrapping os.ErrNotExist", err)
	}
	var pe *fs.PathError
	if want := filepath.Join(physicalDir(t, dir), "missing.db"); !errors.As(err, &pe) || pe.Path != want {
		t.Errorf("OpenSQLiteStoreReadOnly(missing.db): %v; want the stat of %q", err, want)
	}
	if got := listDir(t, dir); len(got) != 0 {
		t.Errorf("the working directory holds %q after the refusal, want nothing", got)
	}
}

// TestOpenSQLiteStoreReadOnlyClassifiesAfterForcingMode is §12's
// "Classification after edits" through the read-only opener (#891, astra
// P1-2): the forced mode=ro replaces mode=memory, so file:x.db?mode=memory
// names the seeded x.db, whose marker reads back, and a write fails.
// Mutation: classify before the policy's edits (a URI naming no file, which
// Snapshot refuses).
func TestOpenSQLiteStoreReadOnlyClassifiesAfterForcingMode(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	seedMarkerDB(t, filepath.Join(dir, "x.db"), "x")
	t.Chdir(dir)
	store, err := OpenSQLiteStoreReadOnly("file:x.db?mode=memory")
	if err != nil {
		t.Fatalf("OpenSQLiteStoreReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := markerOf(t, store.db); m != "x" {
		t.Errorf("marker = %q, want x", m)
	}
	if _, err := store.db.Exec("INSERT INTO marker VALUES ('w')"); err == nil {
		t.Error("a write through the read-only store succeeded")
	}
}

// TestOpenSQLiteStoreReadOnlyRefusesANonDatabaseFile (#891, d16 P1-1):
// CheckMainFile's PRAGMA database_list names a file that is not a database
// without reading its schema; the ping's SELECT 1 reads it and refuses.
// Mutation: drop the ping.
func TestOpenSQLiteStoreReadOnlyRefusesANonDatabaseFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(t.TempDir(), "garbage.db")
	if err := os.WriteFile(path, []byte("MARKBODY is not a database at all, not even close"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLiteStoreReadOnly(path)
	if err == nil {
		_ = store.Close()
		t.Fatal("OpenSQLiteStoreReadOnly opened a file that is not a database")
	}
	if !strings.Contains(err.Error(), "not a database") {
		t.Errorf("OpenSQLiteStoreReadOnly(garbage): %v; want SQLite's not-a-database error", err)
	}
}

// TestOpenReadOnlyTargetChecksMainFile is D10's Snapshot half (#891, spec
// §12 CheckMainFile row): Snapshot forces cache=private, so no shared cache
// can stand in for the file; the real open path with a deliberately
// mismatched Disk must fail. That Disk is a second seeded file, so the
// failure is CheckMainFile's, not the must-exist stat's. Control: the
// unchanged Target opens. Mutation: drop CheckMainFile from the read-only
// open.
func TestOpenReadOnlyTargetChecksMainFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	seedMarkerDB(t, a, "a")
	seedMarkerDB(t, b, "b")
	target, err := sqlitedsn.ResolveTarget(a, snapshotOptions)
	if err != nil {
		t.Fatal(err)
	}
	mismatched := target
	mismatched.Disk = b
	store, err := openReadOnlyTarget(context.Background(), a, mismatched, sql.Open)
	if store != nil {
		_ = store.Close()
		t.Error("openReadOnlyTarget returned a store for a mismatched Disk")
	}
	if err == nil || !strings.Contains(err.Error(), "not the hardened file") {
		t.Errorf("openReadOnlyTarget with Disk %q: %v; want CheckMainFile's mismatch", b, err)
	}
	store, err = openReadOnlyTarget(context.Background(), a, target, sql.Open)
	if err != nil {
		t.Fatalf("control: openReadOnlyTarget with the resolved Target: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := markerOf(t, store.db); m != "a" {
		t.Errorf("control marker = %q, want a", m)
	}
}

// TestOpenSQLiteStoreReadOnlyCheckedCheck covers the checked constructor's
// contract (#891, D16): a resolver refusal comes first and the check never
// runs; after a successful resolution the check runs once with Disk, before
// the must-exist stat and before anything opens; its error comes back
// wrapped with no store; with a missing file it still sees the walked Disk,
// and when it returns nil the opener refuses with os.ErrNotExist.
func TestOpenSQLiteStoreReadOnlyCheckedCheck(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := physicalDir(t, t.TempDir())
	path := filepath.Join(dir, "x.db")
	seedMarkerDB(t, path, "x")
	var seen []string
	open := func(input string, result error) (*SQLiteStore, error) {
		seen = nil
		return OpenSQLiteStoreReadOnlyChecked(t.Context(), input, func(disk string) error {
			seen = append(seen, disk)
			return result
		})
	}

	if store, err := open(fileURI(t, path, "_pragma=user_version"), nil); store != nil || err == nil || len(seen) != 0 {
		t.Errorf("a refused input: store %v, err %v, check saw %q; want the resolver's refusal and no check", store, err, seen)
	}

	errCheck := errors.New("check refused the file")
	store, err := open(path, errCheck)
	if store != nil || !errors.Is(err, errCheck) || !slices.Equal(seen, []string{path}) {
		t.Errorf("a failing check: store %v, err %v, check saw %q; want no store, the check's error wrapped, one check of %q", store, err, seen, path)
	}

	missing := filepath.Join(dir, "missing.db")
	store, err = open(missing, nil)
	if store != nil || !errors.Is(err, os.ErrNotExist) || !slices.Equal(seen, []string{missing}) {
		t.Errorf("a missing file: store %v, err %v, check saw %q; want no store, os.ErrNotExist, one check of %q", store, err, seen, missing)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after the refusal the missing file: %v; want it absent", err)
	}

	store, err = open(path, nil)
	if err != nil || !slices.Equal(seen, []string{path}) {
		t.Fatalf("a passing check: err %v, check saw %q; want one check of %q", err, seen, path)
	}
	t.Cleanup(func() { _ = store.Close() })
	if m := markerOf(t, store.db); m != "x" {
		t.Errorf("marker = %q, want x", m)
	}
}
