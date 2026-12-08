package sqlitedsn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// seedMarker creates the database at path, absolute, holding one marker row
// (#891, spec §12, Seeded marker). It opens path through an escaped file: URI
// the test spells itself, so '?', '#', '%' and spaces stay part of the name,
// and checks the file landed at exactly that name.
func seedMarker(t *testing.T, path, marker string) {
	t.Helper()
	writeMarker(t, (&url.URL{Scheme: "file", Path: uriPath(path)}).String(), marker)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("seeded database is not at %q: %v", path, err)
	}
}

// writeMarker creates the marker table in the database dsn opens and writes
// marker into it: a creation case's write through the DSN under test.
func writeMarker(t *testing.T, dsn, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker(v TEXT)"); err != nil {
		t.Fatalf("write a marker through %q: %v", dsn, err)
	}
	if _, err := db.Exec("INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatalf("write a marker through %q: %v", dsn, err)
	}
}

// readMarker returns the marker row of the database dsn opens: the file a
// resolved DSN reaches, as SQLite reaches it.
func readMarker(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var v string
	if err := db.QueryRow("SELECT v FROM marker").Scan(&v); err != nil {
		t.Fatalf("read the marker through %q: %v", dsn, err)
	}
	return v
}

// openedFile returns the main database file SQLite reports for dsn, "" for
// an in-memory or temporary database: SQLite's own answer to "which file?".
func openedFile(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var file string
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		t.Fatalf("open %q: %v", dsn, err)
	}
	return file
}

// physicalDir is dir as a resolved Disk spells it: on Unix with symlinks
// resolved (a macOS temp dir lives under /var, a link to /private/var); on
// Windows lexical.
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

// escapedPath is absolute path p as an escaped file: URI path, for fixtures
// that append a deliberately encoded or literal suffix: '#', '?', '%' or a
// space in a temp directory stay part of the name.
func escapedPath(p string) string {
	return (&url.URL{Path: uriPath(p)}).EscapedPath()
}

// resolveOK resolves input and fails the test on an error.
func resolveOK(t *testing.T, input string, opts Options) Target {
	t.Helper()
	got, err := ResolveTarget(input, opts)
	if err != nil {
		t.Fatalf("ResolveTarget(%q, %+v): %v", input, opts, err)
	}
	return got
}

// refusedErr asserts ResolveTarget refuses input with Target{} (D13) and an
// error that carries reason under the resolver's prefix, and returns that
// error, so a caller checks its Reason and wrapped cause on the same result.
func refusedErr(t *testing.T, input string, opts Options, reason string) error {
	t.Helper()
	got, err := ResolveTarget(input, opts)
	if err == nil || got != (Target{}) {
		t.Errorf("ResolveTarget(%q, %+v) = %+v, %v; want Target{} and an error", input, opts, got, err)
		return err
	}
	if prefix := fmt.Sprintf("sqlitedsn: resolve %q: ", input); !strings.HasPrefix(err.Error(), prefix) || !strings.Contains(err.Error(), reason) {
		t.Errorf("ResolveTarget(%q, %+v): %v; want %q followed by reason %q", input, opts, err, prefix, reason)
	}
	if Reason(err) == "" {
		t.Errorf("ResolveTarget(%q, %+v): %v carries no Reason; every refusal needs one", input, opts, err)
	}
	return err
}

// checkRefused is refusedErr for a caller that needs nothing more from the
// error.
func checkRefused(t *testing.T, input string, opts Options, reason string) {
	t.Helper()
	_ = refusedErr(t, input, opts, reason)
}

// TestReasonHoldsNoPartOfTheInput: a refusal's Reason names the broken rule
// with a fixed phrase, so a caller that must not print the input (llm-bench's
// D13 stop) can still say why (#891). The inputs carry canaries in the user
// info and the query; the full error quotes them, Reason must not. Mutation:
// return the error's message from Reason.
func TestReasonHoldsNoPartOfTheInput(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	inEmptyWorkDir(t)
	missing := (&url.URL{Scheme: "file", Path: uriPath(filepath.Join(t.TempDir(), "missing.db")), RawQuery: "token=QUERY_CANARY&mode=ro"}).String()
	for _, tc := range []struct {
		input string
		want  reason
	}{
		{"file://user:PASS_CANARY@localhost/cache.db?token=QUERY_CANARY", reasonUser},
		{"file:cache.db?token=QUERY_CANARY&x=a\tb", reasonURIParse},
		{"file:cache.db?token=QUERY_CANARY&_pragma=busy_timeout(1)&_pragma=busy_timeout(2)", reasonBusyRepeat},
		{"file:cache.db?token=QUERY_CANARY;x=1", reasonSemicolon},
		{"file:cache.db?token=QUERY_CANARY&vfs=unix", reasonVFS},
		{missing, reasonMustExist},
	} {
		_, err := ResolveTarget(tc.input, Options{Form: Preserving, Busy: 5 * time.Second})
		if !strings.Contains(fmt.Sprint(err), "CANARY") {
			t.Fatalf("ResolveTarget(%q) = %v; the fixture expects the full error to quote the input", tc.input, err)
		}
		if got := Reason(err); got != string(tc.want) || strings.Contains(got, "CANARY") {
			t.Errorf("Reason(ResolveTarget(%q)) = %q, want %q", tc.input, got, tc.want)
		}
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=1")
	_, err := ResolveTarget("file:cache.db?token=QUERY_CANARY", Options{Form: Preserving, Busy: 5 * time.Second})
	if got := Reason(err); got != string(reasonFinalQuery) {
		t.Errorf("Reason at the query limit = %q (err %v), want %q", got, err, reasonFinalQuery)
	}
	for _, err := range []error{nil, errors.New("not the resolver's")} {
		if got := Reason(err); got != "" {
			t.Errorf("Reason(%v) = %q, want \"\"", err, got)
		}
	}
}

// TestDisplayCauseHoldsNoPartOfTheInput (#891, C1): DisplayCause gives a
// refusal's Reason, an errno PathError's op, quoted path and errno when the
// path is not a file: URI, and fixed words for anything else, including an
// error whose text quotes the input. Mutations: return err's text in the
// fallback; drop the file: URI check.
func TestDisplayCauseHoldsNoPartOfTheInput(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const fallback = "the database could not be opened"
	_, refused := ResolveTarget("file:x.db?token=QUERY_CANARY&mode=bad", Options{})
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"refusal", fmt.Errorf("open %q: %w", "file:x.db?token=QUERY_CANARY", refused), string(reasonModeValue)},
		{"path error", fmt.Errorf("x: %w", &os.PathError{Op: "mkdir", Path: "/a/b\n", Err: syscall.ENOTDIR}), `mkdir "/a/b\n": ` + syscall.ENOTDIR.Error()},
		{"URI path error", &os.PathError{Op: "stat", Path: "file:x.db?token=QUERY_CANARY", Err: syscall.ENOENT}, fallback},
		{"wrapped errno", &os.PathError{Op: "stat", Path: "/a", Err: fmt.Errorf("token=QUERY_CANARY: %w", syscall.ENOENT)}, fallback},
		{"other", fmt.Errorf("open %q: boom", "file:x.db?token=QUERY_CANARY"), fallback},
	} {
		if got := DisplayCause(tc.err); got != tc.want || strings.Contains(got, "CANARY") {
			t.Errorf("%s: DisplayCause(%v) = %q, want %q", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestResolveTargetSnapshotMissing is D16's resolver half (#891, spec §5.2
// step 8, §12 "Plain, Snapshot, missing"): under Snapshot a missing file
// resolves to its walked Disk with no stat, because the read-only opener
// checks it after its caller's check; under ReadWrite a mode=ro or mode=rw
// URI still needs the file, and the error wraps os.ErrNotExist. Mutations:
// stat under Snapshot too; drop the ReadWrite stat.
func TestResolveTargetSnapshotMissing(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, name := range []string{"missing.db", filepath.Join("missing-parent", "missing.db")} {
		t.Run("Snapshot/"+name, func(t *testing.T) {
			want := filepath.Join(physicalDir(t, inEmptyWorkDir(t)), name)
			for _, input := range []string{name, "file:" + filepath.ToSlash(name) + "?mode=ro", "file:" + filepath.ToSlash(name) + "?mode=rw"} {
				got := resolveOK(t, input, snapshotOptions)
				if got.Disk != want || !strings.HasSuffix(got.DSN, "?mode=ro&immutable=1&cache=private") {
					t.Errorf("ResolveTarget(%q, Snapshot) = %+v; want Disk %q and the forced read-only query", input, got, want)
				}
			}
		})
		for _, mode := range []string{"ro", "rw"} {
			t.Run("ReadWrite/"+mode+"/"+name, func(t *testing.T) {
				inEmptyWorkDir(t)
				input := "file:" + filepath.ToSlash(name) + "?mode=" + mode
				for _, opts := range []Options{{}, ragOptions} {
					if err := reasonErr(t, input, opts, "needs an existing database", reasonMustExist); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("ResolveTarget(%q): %v; want it to wrap os.ErrNotExist", input, err)
					}
				}
			})
		}
	}
	t.Run("ReadWrite/existing", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		seedMarker(t, filepath.Join(dir, "present.db"), "present")
		for _, mode := range []string{"ro", "rw"} {
			got := resolveOK(t, "file:present.db?mode="+mode, Options{})
			if m := readMarker(t, got.DSN); m != "present" {
				t.Errorf("mode=%s opens marker %q, want %q", mode, m, "present")
			}
		}
	})
}

// TestResolveTargetURINoFile: a file: URI naming no file keeps the input's
// bytes before its first '?' or '#', gets the final query, and has no Disk
// (#891, spec §5.2, §5.5, §12 "URI, no file"); SQLite opens no file for the
// DSN and nothing appears in the working directory. Mutations: decode and
// re-encode the filename (%6E is lost); walk the name (file:/ is the root
// directory, refused under ReadWrite).
func TestResolveTargetURINoFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const tail = "_pragma=busy_timeout%285000%29&_txlock=immediate"
	cases := []struct {
		input, want string
		shared      bool
	}{
		{"file:/?mode=memory", "file:/?mode=memory&" + tail, false},
		{"file:nested/named?mode=memory", "file:nested/named?mode=memory&" + tail, false},
		{"file:%6Eamed?mode=memory", "file:%6Eamed?mode=memory&" + tail, false},
		{"file::memory:", "file::memory:?" + tail, false},
		{"file::memory:#", "file::memory:?" + tail, false},
		{"file::memory:?cache=shared#", "file::memory:?cache=shared&" + tail, true},
		{"file:%3Amemory%3A", "file:%3Amemory%3A?" + tail, false},
		{"file:", "file:?" + tail, false},
		{"file:?_txlock=deferred", "file:?" + tail, false},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			inEmptyWorkDir(t)
			got := resolveOK(t, tc.input, ragOptions)
			if got != (Target{DSN: tc.want, SharedMemory: tc.shared}) {
				t.Fatalf("ResolveTarget(%q) = %+v, want DSN %q and no Disk", tc.input, got, tc.want)
			}
			if again := resolveOK(t, got.DSN, ragOptions); again != got {
				t.Errorf("resolving %q again = %+v, want %+v", got.DSN, again, got)
			}
			if f := openedFile(t, got.DSN); f != "" {
				t.Errorf("SQLite opened file %q for %q, want none", f, got.DSN)
			}
		})
	}
}

// TestResolveTargetClassificationAfterEdits: a URI is classified after the
// policy's edits (#891, spec §5.2 step 5, §12): Snapshot forces mode=ro, so
// file:x.db?mode=memory names the disk file x.db and opens it read-only,
// while ReadWrite keeps mode=memory and names no file. Snapshot refuses a URI
// that names no file. Mutation: classify before the edits (Snapshot then
// refuses x.db or opens an empty in-memory database).
func TestResolveTargetClassificationAfterEdits(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const input = "file:x.db?mode=memory"
	t.Run("Snapshot opens the disk file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		seedMarker(t, filepath.Join(dir, "x.db"), "x")
		got := resolveOK(t, input, snapshotOptions)
		if want := filepath.Join(physicalDir(t, dir), "x.db"); got.Disk != want {
			t.Errorf("ResolveTarget(%q, Snapshot).Disk = %q, want %q", input, got.Disk, want)
		}
		if m := readMarker(t, got.DSN); m != "x" {
			t.Errorf("Snapshot DSN %q opens marker %q, want %q", got.DSN, m, "x")
		}
		db, err := sql.Open("sqlite", got.DSN)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO marker VALUES ('written')"); err == nil {
			t.Errorf("a write through the Snapshot DSN %q succeeded; want it refused", got.DSN)
		}
		_ = db.Close()
	})
	t.Run("ReadWrite names no file", func(t *testing.T) {
		inEmptyWorkDir(t)
		if rw := resolveOK(t, input, Options{}); rw != (Target{DSN: input}) {
			t.Errorf("ResolveTarget(%q, ReadWrite) = %+v; want no file and the input unchanged", input, rw)
		}
	})

	t.Run("Snapshot refuses a URI naming no file", func(t *testing.T) {
		inEmptyWorkDir(t)
		for _, in := range []string{"file::memory:", "file:?mode=ro", "file:", "file:%3Amemory%3A?mode=ro"} {
			checkRefused(t, in, snapshotOptions, "names none")
		}
	})
}

// TestResolveTargetURIChecks is step 3 (#891, spec §5.2): a Go parse error, a
// user, a host other than localhost, an authority with no path, a non-empty
// fragment, a filename that does not decode and a NUL in it are refused
// before anything else, under every policy. The authority restriction is
// deliberate (r3 P2-2): Go parses file:x.db and file:?mode=ro with an empty
// Path too, so the predicate is the literal "file://" prefix with an empty
// Path, and those two pass step 3. Mutations: refuse on an empty Path alone or
// on url.URL.OmitHost (file:x.db and file:?mode=ro are refused); drop the
// authority check (file://localhost becomes a temporary database).
func TestResolveTargetURIChecks(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	refused := []struct{ input, reason string }{
		{"file://", "authority and no path"},
		{"file://localhost", "authority and no path"},
		{"file://localhost?mode=memory", "authority and no path"},
		{"file://?x=1", "authority and no path"},
		{"file://server/x.db", "names host"},
		{"file://localhost:80/x.db", "names host"},
		{"file://LOCALHOST/x.db", "names host"},
		{"file://user@localhost/x.db", "names a user"},
		{"file:x.db#frag", "has a fragment"},
		{"file::memory:#frag", "has a fragment"},
		{"file:x%zz.db", "invalid URL escape"},
		{"file:/x%zz.db", "invalid URL escape"},
		{"file:a%00b.db", "NUL"},
		{"file:/a%00b.db", "NUL"},
		{"file:x.db\t", "invalid control character"},
	}
	for _, tc := range refused {
		t.Run(tc.input, func(t *testing.T) {
			inEmptyWorkDir(t)
			for _, opts := range []Options{{}, ragOptions, snapshotOptions} {
				checkRefused(t, tc.input, opts, tc.reason)
			}
		})
	}

	t.Run("pass step 3", func(t *testing.T) {
		dir := physicalDir(t, inEmptyWorkDir(t))
		cases := []struct {
			input string
			opts  Options
			want  Target
		}{
			{"file:x.db", Options{}, Target{DSN: fileDSNFor(filepath.Join(dir, "x.db"), ""), Disk: filepath.Join(dir, "x.db")}},
			{"file:x.db#", Options{}, Target{DSN: fileDSNFor(filepath.Join(dir, "x.db"), ""), Disk: filepath.Join(dir, "x.db")}},
			{"file:x%23.db", Options{}, Target{DSN: fileDSNFor(filepath.Join(dir, "x#.db"), ""), Disk: filepath.Join(dir, "x#.db")}},
			{"file://localhost" + escapedPath(filepath.Join(dir, "y.db")), Options{}, Target{DSN: fileDSNFor(filepath.Join(dir, "y.db"), ""), Disk: filepath.Join(dir, "y.db")}},
			{"file:?mode=ro", Options{}, Target{DSN: "file:?mode=ro"}},
		}
		for _, tc := range cases {
			if got := resolveOK(t, tc.input, tc.opts); got != tc.want {
				t.Errorf("ResolveTarget(%q) = %+v, want %+v", tc.input, got, tc.want)
			}
		}
		// file:?mode=ro reaches step 5, which refuses it under Snapshot.
		checkRefused(t, "file:?mode=ro", snapshotOptions, "names none")
	})
}

// fileDSNFor is the DSN a file target renders to (spec §5.5), built by the
// test from an escaped URL so the comparison does not depend on the temp
// directory's spelling.
func fileDSNFor(disk, query string) string {
	return (&url.URL{Scheme: "file", Path: uriPath(disk), RawQuery: query}).String()
}

// TestResolveTargetSentinelFinalCheck: a Sentinel gets no go-llm settings,
// but its empty final query is still checked as modernc will check it (#891,
// spec §6.4, A7, §12 "Sentinel final check"). Mutations: skip the final check
// for Sentinels (limit 1 accepts); add go-llm's fields to a Sentinel (limit 2
// changes the DSN).
func TestResolveTargetSentinelFinalCheck(t *testing.T) {
	inEmptyWorkDir(t)
	// readWrite(5s) is the busy default with no TxLock that the removed
	// WithBusyTimeout's own Sentinel test used.
	for _, input := range []string{"", ":memory:"} {
		t.Setenv("GODEBUG", "urlmaxqueryparams=1")
		for _, opts := range []Options{{}, ragOptions, readWrite(5 * time.Second)} {
			checkRefused(t, input, opts, limitReason)
		}
		t.Setenv("GODEBUG", "urlmaxqueryparams=2")
		for _, opts := range []Options{{}, ragOptions, readWrite(5 * time.Second)} {
			if got := resolveOK(t, input, opts); got != (Target{DSN: input}) {
				t.Errorf("ResolveTarget(%q, %+v) = %+v, want the input unchanged and no Disk", input, opts, got)
			}
		}
		checkRefused(t, input, Options{Policy: Snapshot}, "names none")
	}
	checkRefused(t, "", Options{Form: Preserving}, "empty")
	checkRefused(t, "", snapshotOptions, "empty")
}

// TestResolveTargetQueryLimit: the final query is counted for every row
// (#891, spec §6.4, A7), and step 7 runs before step 8's stat, so at
// urlmaxqueryparams=1 a missing mode=ro file under ReadWrite is refused for
// its query, before its absence is checked. Mutations: skip the final check
// for a no-file URI; stat before the final check.
func TestResolveTargetQueryLimit(t *testing.T) {
	inEmptyWorkDir(t)
	const memory, missing = "file:named?mode=memory", "file:missing.db?mode=ro"
	t.Setenv("GODEBUG", "urlmaxqueryparams=1")
	checkRefused(t, memory, Options{}, limitReason)
	t.Run("missing file at limit 1", func(t *testing.T) {
		checkRefused(t, missing, Options{}, limitReason)
	})
	t.Setenv("GODEBUG", "urlmaxqueryparams=2")
	if got := resolveOK(t, memory, Options{}); got != (Target{DSN: memory}) {
		t.Errorf("ResolveTarget(%q) at limit 2 = %+v, want the input unchanged and no Disk", memory, got)
	}
	t.Run("missing file at limit 2", func(t *testing.T) {
		checkRefused(t, missing, Options{}, "needs an existing database")
	})
}

// TestResolveTargetOrderAndIdempotence pins the rendered query (#891, spec
// §5.5, §12 "Order and idempotence"): retained fields in their order with
// their exact bytes, empty fields and duplicates included, then go-llm's
// timeout, the forced _txlock, and Snapshot's forced fields. The order is
// asserted on the DSN itself, not only by comparing two passes, and each
// DSN opens the seeded file. A second resolution returns the same Target.
func TestResolveTargetOrderAndIdempotence(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	seedMarker(t, filepath.Join(dir, "x.db"), "x")
	// SQLite stats a modeof template on every open, so it must exist.
	if err := os.WriteFile(filepath.Join(dir, "private template"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(physicalDir(t, dir), "x.db")
	const rag = "_pragma=busy_timeout%285000%29&_txlock=immediate"
	const snap = "mode=ro&immutable=1&cache=private"
	cases := []struct {
		name, input string
		opts        Options
		query       string
	}{
		{"plain under RAG", "x.db", ragOptions, rag},
		{"plain under Snapshot", "x.db", snapshotOptions, snap},
		{"plain with no options", "x.db", Options{}, ""},
		{"URI with a retained field under Snapshot", "file:x.db?modeof=private%20template", snapshotOptions, "modeof=private%20template&" + snap},
		{"duplicates, empty fields and order under RAG", "file:x.db?b=2&a=1&&b=2&x=a+b&_txlock=deferred", ragOptions, "b=2&a=1&&b=2&x=a+b&" + rag},
		{"caller setter wins", "file:x.db?_pragma=busy_timeout(250)", ragOptions, "_pragma=busy_timeout(250)&_txlock=immediate"},
		{"empty TxLock keeps the caller's _txlock", "file:x.db?_txlock=exclusive", Options{Busy: 5 * time.Second}, "_txlock=exclusive&_pragma=busy_timeout%285000%29"},
		{"TxLock deferred is forced", "file:x.db?_txlock=exclusive&a=1", Options{TxLock: "deferred"}, "a=1&_txlock=deferred"},
		{"TxLock immediate is forced", "file:x.db?_txlock=exclusive&a=1", Options{TxLock: "immediate"}, "a=1&_txlock=immediate"},
		{"TxLock exclusive is forced", "file:x.db?_txlock=deferred&a=1", Options{TxLock: "exclusive"}, "a=1&_txlock=exclusive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveOK(t, tc.input, tc.opts)
			if want := (Target{DSN: fileDSNFor(disk, tc.query), Disk: disk}); got != want {
				t.Fatalf("ResolveTarget(%q, %+v) = %+v, want %+v", tc.input, tc.opts, got, want)
			}
			if q := "?" + tc.query; tc.query != "" && !strings.HasSuffix(got.DSN, q) || tc.query == "" && strings.Contains(got.DSN, "?") {
				t.Errorf("DSN %q does not end in exactly %q", got.DSN, q)
			}
			if m := readMarker(t, got.DSN); m != "x" {
				t.Errorf("DSN %q opens marker %q, want %q", got.DSN, m, "x")
			}
			if again := resolveOK(t, got.DSN, tc.opts); again != got {
				t.Errorf("resolving %q again = %+v, want %+v", got.DSN, again, got)
			}
		})
	}
}

// TestResolveTargetRefusesBadOptions: options that are a programming error
// are refused for every row, Sentinels included (#891, spec §5.1).
func TestResolveTargetRefusesBadOptions(t *testing.T) {
	inEmptyWorkDir(t)
	cases := []struct {
		opts   Options
		reason string
	}{
		{Options{TxLock: "bogus"}, "TxLock"},
		{Options{TxLock: "IMMEDIATE"}, "TxLock"},
		{Options{Policy: Snapshot, Busy: time.Second}, "Snapshot requires Busy and TxLock to be unset"},
		{Options{Form: Preserving, Policy: Snapshot, Busy: -1}, "Snapshot"},
		{Options{Form: Preserving, Policy: Snapshot, TxLock: "immediate"}, "Snapshot"},
		{Options{Policy: Snapshot, TxLock: "bogus"}, "Snapshot requires Busy and TxLock to be unset"},
		{Options{Policy: Policy(3)}, "policy"},
		{Options{Form: Form(3)}, "form"},
		{Options{Form: Lexical, Policy: LiveReadOnly}, "LiveReadOnly"},
		{Options{Form: Preserving, Policy: LiveReadOnly}, "LiveReadOnly"},
		{Options{Form: Literal, Policy: LiveReadOnly, TxLock: "immediate"}, "LiveReadOnly"},
		{Options{Form: Literal, Policy: LiveReadOnly, TxLock: "bogus"}, "LiveReadOnly"},
	}
	for _, tc := range cases {
		for _, input := range []string{"", ":memory:", "x.db", "file:x.db", "file::memory:"} {
			checkReason(t, input, tc.opts, tc.reason, reasonOptions)
		}
	}
}

// TestResolveTargetLiteralOptionsAccepted: the Literal form is accepted under
// every policy, and LiveReadOnly takes a Busy (#891 Part B). Mutation: refuse
// Busy under LiveReadOnly as Snapshot does.
func TestResolveTargetLiteralOptionsAccepted(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	inEmptyWorkDir(t)
	for _, opts := range []Options{
		{Form: Literal, Policy: LiveReadOnly, Busy: time.Second},
		{Form: Literal, Policy: Snapshot},
		{Form: Literal, Policy: ReadWrite},
	} {
		resolveOK(t, "x.db", opts)
	}
}

// TestResolveTargetBusyTimeoutPriority: a value modernc would run before the
// caller's busy_timeout setter is refused with section 7's reason, for file
// and no-file URIs alike (#891, spec §7, §12 "busy_timeout priority").
func TestResolveTargetBusyTimeoutPriority(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	inEmptyWorkDir(t)
	const query = "?_pragma=busy_timeout(250)&_pragma=BUSY_T%C4%B0MEOUT%3B%20PRAGMA%20application_id%3D7"
	for _, input := range []string{"file:x.db" + query, "file::memory:" + query} {
		for _, opts := range []Options{{}, ragOptions} {
			checkRefused(t, input, opts, "not an accepted busy_timeout form")
		}
	}
}

// TestResolveTargetDecodesSeparator: SQLite decodes %2F in a URI filename into
// a path separator, so file:a%2Fb.db names a/b.db; resolving, walking and
// rendering agree on it (#891, Review Focus 3). Mutation: anchor the
// undecoded filename (opens the decoy literally named a%2Fb.db).
func TestResolveTargetDecodesSeparator(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	mkdirAll(t, filepath.Join(dir, "a"))
	seedMarker(t, filepath.Join(dir, "a", "b.db"), "decoded")
	seedMarker(t, filepath.Join(dir, "a%2Fb.db"), "literal")
	want := filepath.Join(physicalDir(t, dir), "a", "b.db")
	for _, input := range []string{"file:a%2Fb.db", "file:" + escapedPath(dir) + "/a%2Fb.db"} {
		got := resolveOK(t, input, ragOptions)
		if got.Disk != want {
			t.Errorf("ResolveTarget(%q).Disk = %q, want %q", input, got.Disk, want)
		}
		if m := readMarker(t, got.DSN); m != "decoded" {
			t.Errorf("ResolveTarget(%q) DSN %q opens marker %q, want %q", input, got.DSN, m, "decoded")
		}
		if again := resolveOK(t, got.DSN, ragOptions); again != got {
			t.Errorf("resolving %q again = %+v, want %+v", got.DSN, again, got)
		}
	}
}

// TestWindowsDisk runs step 6's Windows rules on every OS (#891, spec §5.3,
// §5.4) with models of the two platform functions, one machine whose working
// directory is C:\cwd. fullPath answers from a table of GetFullPathNameW
// results and fails on any other spelling, so each case also pins the
// spelling SQLite's computation is handed; abs is filepath.Abs's result for a
// plain name. The native results are source-derived (spec §5.4, Wine's
// conformance table); TestResolveTargetWindowsFullPath confirms them in the
// windows-sqlite job. Mutations: trim a URI's trailing separator ("/.. "
// accepted; Windows' Clean does that too, which only the native test can
// run); test the separator on the input's spelling ("x.db/" refused, "/.. "
// accepted); compare Disk with itself instead of the rendered spelling (plain
// "x.db /" accepted); check UTF-8 in only the name or only the result; skip
// windowsURIPath's UNC and device refusal; drop the name-level two-separator
// refusal; keep the "/" before a drive letter (no model answers
// "/C:/data/x.db").
func TestWindowsDisk(t *testing.T) {
	native := map[string]string{
		"C:/data/x.db":     `C:\data\x.db`,
		"C:/data/x.db /":   `C:\data\x.db \`, // a trailing space is kept before a separator
		"C:/data/x.db/.. ": `C:\data\x.db\`,  // Wine: "c:/test/.. " gives "c:\test\"
		"C:/data/x.db/":    `C:\data\x.db\`,
		"C:/":              `C:\`,
		"x.db":             `C:\cwd\x.db`,
		"C:/cwd/x.db":      `C:\cwd\x.db`,
		"C:/cwd/x.db ":     `C:\cwd\x.db`, // trimmed at the end of a path
		// A working directory whose name holds an unpaired surrogate, which
		// Go reads back as WTF-8.
		"y.db": "C:\\wd\xed\xa0\x80\\y.db",
		// A UNC working directory.
		"z.db":                `\\server\share\work\z.db`,
		"//server/share/x.db": `\\server\share\x.db`,
		// Not GetFullPathNameW's answer: a stand-in that passes every other
		// check, so only the name-level refusal stands between it and SQLite,
		// which drops this "/" and opens \\?\C:\x.db (sqlite_windows.go:98524).
		`/\\?\C:\x.db`: `C:\x.db`,
		`C:/x.db`:      `C:\x.db`,
	}
	fullPath := func(p string) (string, error) {
		if full, ok := native[p]; ok {
			return full, nil
		}
		return "", fmt.Errorf("no native result modeled for %q", p)
	}
	abs := map[string]string{ // filepath.Abs: GetFullPathNameW, then Clean
		"x.db/":       `C:\cwd\x.db`,
		"x.db /":      `C:\cwd\x.db `,
		`\\?\C:\x.db`: `\\?\C:\x.db`,
	}
	absFn := func(p string) (string, error) {
		if full, ok := abs[p]; ok {
			return full, nil
		}
		return "", fmt.Errorf("no filepath.Abs result modeled for %q", p)
	}
	cases := []struct {
		name   string
		isURI  bool
		want   string // the Disk when reason is ""
		reason string
	}{
		{"/C:/data/x.db", true, `C:\data\x.db`, ""},
		{"C:/data/x.db", true, `C:\data\x.db`, ""},
		{"x.db", true, `C:\cwd\x.db`, ""},
		{"x.db/", false, `C:\cwd\x.db`, ""},
		{"/C:/data/x.db /", true, "", "ends in a separator"},
		{"/C:/data/x.db/.. ", true, "", "ends in a separator"},
		{"/C:/data/x.db/", true, "", "ends in a separator"},
		{"/C:/", true, "", "ends in a separator"},
		{"x.db /", false, "", `SQLite would read the rendered path "/C:/cwd/x.db " as "C:\\cwd\\x.db"`},
		{"/C:/data/\xff.db", true, "", "not valid UTF-8"},
		{"y.db", true, "", "not valid UTF-8"},
		{"z.db", true, "", "not a local drive-letter path"},
		{"//server/share/x.db", true, "", "not a local drive-letter path"},
		{`\\?\C:\x.db`, false, "", "not a local drive-letter path"},
		{`/\\?\C:\x.db`, true, "", "starts with two separators"},
	}
	for _, tc := range cases {
		got, err := windowsDisk(tc.name, tc.isURI, fullPath, absFn)
		switch {
		case tc.reason == "" && (err != nil || got != tc.want):
			t.Errorf("windowsDisk(%q, URI %v) = %q, %v; want %q", tc.name, tc.isURI, got, err, tc.want)
		case tc.reason != "" && (err == nil || got != "" || !strings.Contains(err.Error(), tc.reason)):
			t.Errorf("windowsDisk(%q, URI %v) = %q, %v; want no Disk and reason %q", tc.name, tc.isURI, got, err, tc.reason)
		case err != nil && strings.Contains(err.Error(), "sqlitedsn:"):
			// ResolveTarget adds the one "sqlitedsn: resolve %q: " prefix.
			t.Errorf("windowsDisk(%q, URI %v): %v; want no package prefix of its own", tc.name, tc.isURI, err)
		}
	}
}

// TestSqliteWindowsName: SQLite's winFullPathname drops the "/" only before
// an ASCII letter and a colon (sqlite3Isalpha; sqlite_windows.go:98524).
func TestSqliteWindowsName(t *testing.T) {
	for in, want := range map[string]string{
		"/C:/x.db":      "C:/x.db",
		"/z:x.db":       "z:x.db", // drive-relative, as SQLite hands it on
		"/C:":           "C:",
		"/C":            "/C",
		"/1:/x.db":      "/1:/x.db",
		"/\u00e9:/x.db": "/\u00e9:/x.db",
		"C:/x.db":       "C:/x.db",
		"/x.db":         "/x.db",
		`/\\?\C:\x.db`:  `/\\?\C:\x.db`, // SQLite drops this "/" too; windowsDisk refuses the name
		"//C:/x.db":     "//C:/x.db",
		"":              "",
	} {
		if got := sqliteWindowsName(in); got != want {
			t.Errorf("sqliteWindowsName(%q) = %q, want %q", in, got, want)
		}
	}
}
