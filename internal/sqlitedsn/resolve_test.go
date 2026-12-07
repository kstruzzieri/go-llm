package sqlitedsn

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// readWrite is the options go-llm's read-write openers resolve with: a
// Lexical plain path, the caller's mode standing, and busy as go-llm's
// default busy_timeout (#891).
func readWrite(busy time.Duration) Options {
	return Options{Form: Lexical, Policy: ReadWrite, Busy: busy}
}

// checkReason is checkRefused plus the specific Reason the refusal carries,
// checked on the same error.
func checkReason(t *testing.T, input string, opts Options, msg string, want reason) {
	t.Helper()
	_ = reasonErr(t, input, opts, msg, want)
}

// reasonErr is checkReason that returns the refusal, so a caller checks its
// wrapped cause on the same result. (A checkReason that returned the error
// would trip errcheck at every statement caller.)
func reasonErr(t *testing.T, input string, opts Options, msg string, want reason) error {
	t.Helper()
	err := refusedErr(t, input, opts, msg)
	if Reason(err) != string(want) {
		t.Errorf("Reason(ResolveTarget(%q, %+v)) = %q (err %v), want %q", input, opts, Reason(err), err, want)
	}
	return err
}

// newConnBusyTimeout opens dsn and returns the busy_timeout of a connection
// the pool opened after the first: the first is forced and, with no idle
// connections kept, closed on release, so a setting that reached only it is
// not seen.
func newConnBusyTimeout(t *testing.T, dsn string) int {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxIdleConns(0)
	if err := db.Ping(); err != nil {
		t.Fatalf("open %q: %v", dsn, err)
	}
	var ms int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil {
		t.Fatalf("read busy_timeout through %q on a replacement connection: %v", dsn, err)
	}
	return ms
}

// walMainFile opens dsn, switches it to WAL as the store openers do, and
// returns the main database's file name as SQLite itself reports it ("" for a
// temporary or in-memory database). A DSN SQLite opens read-only fails the
// switch, so the oracle checks the access the openers need, not only the file.
func walMainFile(t *testing.T, dsn string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if err := EnableWAL(context.Background(), db); err != nil {
		t.Fatalf("EnableWAL(%q): %v", dsn, err)
	}
	var file string
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil {
		t.Fatal(err)
	}
	return file
}

// symlinkOrSkip makes link a symbolic link to target for a fixture. A
// refusal fails t (spec §12 runs every case a symlink can reproduce on every
// Unix), except Windows refusing for lack of the privilege to make one
// (ERROR_PRIVILEGE_NOT_HELD), which skips t. sqlitetest.Symlink is the same
// rule; this package cannot import it.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return
	}
	if symlinkPrivilegeRefused(err) {
		var errno syscall.Errno
		_ = errors.As(err, &errno)
		t.Skipf("symlinks unavailable: this process lacks the privilege to make one (errno %d): %v", uintptr(errno), err)
	}
	t.Fatalf("fixture: symlink %s -> %s: %v", link, target, err)
}

func mkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}

// uriPath renders an absolute path as a file: URI filename, with the leading
// "/" Windows drive paths need ("/C:/x").
func uriPath(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p
}

// TestResolveMatchesSQLite is A10 (#891, spec §12): for every input form the
// store openers accept, each output of ResolveTarget is checked against a
// file the test seeded, never against the other output. Each seeded location
// holds a marker naming it, written through an escaped URI the test spells.
// The DSN must read the expected marker, and so must Disk, read back through
// an escaped absolute mode=ro URI the test spells from it (mode=ro, so a wrong
// Disk creates nothing); SQLite must also report Disk as the DSN's main file,
// which a Disk that kept a symlink fails. Decoys sit where a wrong anchor or
// walk would land, and "link/.." is written out literally. A row naming no
// file has no marker: its rendered DSN is asserted, SQLite opens no file for
// it, and the working directory stays empty. On Windows Disk is lexical (spec
// §10), so a URI's "link/.." lands on the cleaned file there. Mutation: clean
// a URI's literal "link/.." lexically, so both outputs name the decoy (they
// still agree with each other and with SQLite's report; the markers do not).
func TestResolveMatchesSQLite(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	const tail = "_pragma=busy_timeout%281000%29"
	cases := []struct {
		name        string
		setup       func(t *testing.T, base string) string // returns the input; cwd is base/cwd
		seed        []string                               // locations under base, each seeded with its own name as marker
		want        string                                 // the location both outputs must reach; "" for no file
		windowsWant string                                 // want on Windows, when it differs
		dsn         string                                 // the rendered DSN of a row naming no file
	}{
		{name: "plain absolute", setup: func(t *testing.T, base string) string { return filepath.Join(base, "real", "t.db") },
			seed: []string{"real/t.db"}, want: "real/t.db"},
		{name: "plain relative", setup: func(t *testing.T, base string) string { return "t.db" },
			seed: []string{"cwd/t.db"}, want: "cwd/t.db"},
		{name: "plain dotdot after symlink is cleaned", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "sub"), filepath.Join(base, "cwd", "link"))
			return "link/../t.db"
		}, seed: []string{"cwd/t.db", "real/t.db"}, want: "cwd/t.db"},
		{name: "plain final-component symlink", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "real.db"), filepath.Join(base, "cwd", "t.db"))
			return "t.db"
		}, seed: []string{"real/real.db"}, want: "real/real.db"},
		{name: "plain relative symlink target", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join("..", "real", "real.db"), filepath.Join(base, "cwd", "t.db"))
			return "t.db"
		}, seed: []string{"real/real.db"}, want: "real/real.db"},
		{name: "plain symlink to symlink", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "real.db"), filepath.Join(base, "real", "hop.db"))
			symlinkOrSkip(t, filepath.Join(base, "real", "hop.db"), filepath.Join(base, "cwd", "t.db"))
			return "t.db"
		}, seed: []string{"real/real.db"}, want: "real/real.db"},
		{name: "uri absolute", setup: func(t *testing.T, base string) string {
			return "file:" + escapedPath(filepath.Join(base, "real", "t.db"))
		}, seed: []string{"real/t.db"}, want: "real/t.db"},
		{name: "uri escaped space", setup: func(t *testing.T, base string) string {
			return "file:" + escapedPath(filepath.Join(base, "real")) + "/a%20b.db"
		}, seed: []string{"real/a b.db", "real/a%20b.db"}, want: "real/a b.db"},
		{name: "uri relative", setup: func(t *testing.T, base string) string { return "file:t.db" },
			seed: []string{"cwd/t.db"}, want: "cwd/t.db"},
		{name: "uri dotdot after symlink", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "sub"), filepath.Join(base, "cwd", "link"))
			return "file:" + escapedPath(filepath.Join(base, "cwd")) + "/link/../t.db"
		}, seed: []string{"real/t.db", "cwd/t.db"}, want: "real/t.db", windowsWant: "cwd/t.db"},
		{name: "uri relative dotdot after symlink", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "sub"), filepath.Join(base, "cwd", "link"))
			return "file:link/../t.db"
		}, seed: []string{"real/t.db", "cwd/t.db"}, want: "real/t.db", windowsWant: "cwd/t.db"},
		{name: "uri dotdot over missing directory", setup: func(t *testing.T, base string) string {
			return "file:" + escapedPath(filepath.Join(base, "cwd")) + "/missing/../t.db"
		}, seed: []string{"cwd/t.db", "t.db"}, want: "cwd/t.db"},
		{name: "uri final-component symlink", setup: func(t *testing.T, base string) string {
			symlinkOrSkip(t, filepath.Join(base, "real", "real.db"), filepath.Join(base, "cwd", "t.db"))
			return "file:" + escapedPath(filepath.Join(base, "cwd", "t.db"))
		}, seed: []string{"real/real.db"}, want: "real/real.db"},
		{name: "uri with query", setup: func(t *testing.T, base string) string {
			return "file:" + escapedPath(filepath.Join(base, "real", "t.db")) + "?cache=private&_pragma=busy_timeout(250)"
		}, seed: []string{"real/t.db"}, want: "real/t.db"},
		{name: "memory", setup: func(t *testing.T, base string) string { return ":memory:" }, dsn: ":memory:"},
		{name: "uri memory", setup: func(t *testing.T, base string) string { return "file::memory:" }, dsn: "file::memory:?" + tail},
		{name: "uri mode=memory", setup: func(t *testing.T, base string) string { return "file:m.db?mode=memory" }, dsn: "file:m.db?mode=memory&" + tail},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			cwd := filepath.Join(base, "cwd")
			mkdirAll(t, cwd)
			mkdirAll(t, filepath.Join(base, "real", "sub"))
			input := tc.setup(t, base)
			for _, loc := range tc.seed {
				seedMarker(t, filepath.Join(base, filepath.FromSlash(loc)), loc)
			}
			t.Chdir(cwd)
			got := resolveOK(t, input, readWrite(time.Second))
			if tc.want == "" {
				if got != (Target{DSN: tc.dsn}) {
					t.Errorf("ResolveTarget(%q) = %+v, want DSN %q and no Disk", input, got, tc.dsn)
				}
				if f := walMainFile(t, got.DSN); f != "" {
					t.Errorf("SQLite opened file %q for %q, want none", f, got.DSN)
				}
				if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
					t.Errorf("the working directory holds %v, %v; want it empty", entries, err)
				}
				return
			}
			want := tc.want
			if runtime.GOOS == "windows" && tc.windowsWant != "" {
				want = tc.windowsWant
			}
			if !filepath.IsAbs(got.Disk) {
				t.Fatalf("ResolveTarget(%q).Disk = %q, not absolute", input, got.Disk)
			}
			if m := readMarker(t, got.DSN); m != want {
				t.Errorf("ResolveTarget(%q) DSN %q opens marker %q, want %q", input, got.DSN, m, want)
			}
			if m := readMarker(t, fileDSNFor(got.Disk, "mode=ro")); m != want {
				t.Errorf("ResolveTarget(%q).Disk %q holds marker %q, want %q", input, got.Disk, m, want)
			}
			if f := walMainFile(t, got.DSN); f != got.Disk {
				t.Errorf("SQLite opened %q in WAL for DSN %q, want Disk %q", f, got.DSN, got.Disk)
			}
		})
	}
}

// TestResolveAbsolutizesRelativeURI: a relative plain path or file: URI is
// pinned to the working directory at resolve time. The missing file resolves
// to the absolute Disk in that directory and a hierarchical file: URL of it
// (never the relative opaque spelling), so a database database/sql opens
// later, after the process changed directory, is created in the first
// directory: SQLite opens Disk and switches it to WAL as the openers do, the
// marker written through the DSN reads back from there through an escaped
// mode=ro URI the test spells, and the new directory stays empty.
func TestResolveAbsolutizesRelativeURI(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, input := range []string{"file:rel.db", "rel.db"} {
		t.Run(input, func(t *testing.T) {
			dir, later := t.TempDir(), t.TempDir()
			t.Chdir(dir)
			got := resolveOK(t, input, readWrite(time.Second))
			disk := filepath.Join(physicalDir(t, dir), "rel.db")
			if want := (Target{DSN: fileDSNFor(disk, "_pragma=busy_timeout%281000%29"), Disk: disk}); got != want {
				t.Fatalf("ResolveTarget(%q) = %+v, want %+v", input, got, want)
			}
			u, err := url.Parse(got.DSN)
			if err != nil {
				t.Fatal(err)
			}
			if u.Opaque != "" {
				t.Fatalf("ResolveTarget(%q) DSN %q keeps the relative opaque filename %q", input, got.DSN, u.Opaque)
			}
			t.Chdir(later)
			if f := walMainFile(t, got.DSN); f != got.Disk {
				t.Errorf("after chdir SQLite opened %q in WAL for DSN %q, want Disk %q", f, got.DSN, got.Disk)
			}
			writeMarker(t, got.DSN, "pinned")
			if m := readMarker(t, fileDSNFor(filepath.Join(dir, "rel.db"), "mode=ro")); m != "pinned" {
				t.Errorf("after chdir the DSN %q wrote marker %q into %s/rel.db, want %q", got.DSN, m, dir, "pinned")
			}
			if entries, err := os.ReadDir(later); err != nil || len(entries) != 0 {
				t.Errorf("the later working directory holds %v, %v; want it empty", entries, err)
			}
		})
	}
}

// TestResolveKeepsMemoryURISpelling: a memory URI names no file and keeps its
// spelling, which shared-cache identity depends on; go-llm's busy_timeout is
// appended after the caller's fields.
func TestResolveKeepsMemoryURISpelling(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	inEmptyWorkDir(t)
	const want = "file::memory:?cache=shared&_pragma=busy_timeout%281000%29"
	if got := resolveOK(t, "file::memory:?cache=shared", readWrite(time.Second)); got != (Target{DSN: want, SharedMemory: true}) {
		t.Fatalf("ResolveTarget = %+v, want DSN %q and no Disk", got, want)
	}
}

// TestResolveRejects: inputs whose target cannot be predicted, or that SQLite
// reads differently from Go, are refused with their reason and Target{}
// before anything is created.
func TestResolveRejects(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	for name, tc := range map[string]struct {
		input, msg string
		reason     reason
	}{
		"NUL in filename":    {"file:a%00b.db", "URI filename has a NUL", reasonNUL},
		"NUL in query key":   {"file:x.db?mode=memory&mode%00x=rwc", `query field "mode%00x=rwc" has a NUL`, reasonNUL},
		"duplicate mode":     {"file:x.db?mode=ro&mode=rwc", "repeats mode", reasonModeRepeat},
		"duplicate mode mem": {"file:x.db?mode=memory&mode=rwc", "repeats mode", reasonModeRepeat},
		"vfs parameter":      {"file:x.db?vfs=unix-none", "selects a VFS", reasonVFS},
		"semicolon pair":     {"file:x.db?a=1;b=2", "raw ';'", reasonSemicolon},
		"bad query escape":   {"file:x.db?a=%zz", "invalid URL escape", reasonEscape},
		"foreign host":       {"file://server/x.db", "names host", reasonHost},
		"user in authority":  {"file://user@localhost/x.db", "names a user", reasonUser},
		"fragment":           {"file:x.db#frag", "has a fragment", reasonFragment},
	} {
		t.Run(name, func(t *testing.T) {
			inEmptyWorkDir(t)
			checkReason(t, tc.input, readWrite(time.Second), tc.msg, tc.reason)
		})
	}
}

// TestResolveBusyTimeout: go-llm's default busy_timeout is in the DSN, so a
// connection the pool opens after the first starts with it too.
func TestResolveBusyTimeout(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	got := resolveOK(t, filepath.Join(t.TempDir(), "t.db"), readWrite(1500*time.Millisecond))
	if ms := newConnBusyTimeout(t, got.DSN); ms != 1500 {
		t.Fatalf("busy_timeout = %d, want 1500", ms)
	}
}

// TestCheckMainFile: the post-open check passes when SQLite opened the
// predicted file and fails, naming both, when it did not.
func TestCheckMainFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	base := t.TempDir()
	got := resolveOK(t, filepath.Join(base, "a.db"), readWrite(time.Second))
	db, err := sql.Open("sqlite", got.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := CheckMainFile(context.Background(), db, got.Disk); err != nil {
		t.Fatalf("CheckMainFile(predicted): %v", err)
	}
	for _, other := range []string{filepath.Join(base, "b.db"), `C:\data\b.db`} {
		if err := CheckMainFile(context.Background(), db, other); err == nil || !strings.Contains(err.Error(), strconv.Quote(other)) {
			t.Fatalf("CheckMainFile(%q) = %v, want an error naming %q", other, err, other)
		}
	}
}

func TestCheckMainFileRejectsBeforeWALInitialization(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(t.TempDir(), "fresh.db")
	got := resolveOK(t, path, readWrite(time.Second))
	db, err := sql.Open("sqlite", got.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if err := CheckMainFile(t.Context(), db, filepath.Join(t.TempDir(), "other.db")); err == nil {
		t.Fatal("CheckMainFile with a different path succeeded, want a mismatch error")
	}
	// Opening the lazy connection can create a file, but checking its name
	// must not initialize the database header or create WAL sidecars.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Errorf("CheckMainFile initialized %q to %d bytes, want an empty file", path, info.Size())
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("CheckMainFile left %q (stat error %v), want no sidecar", path+suffix, err)
		}
	}
}

func TestCheckMainFileWhileDatabaseLocked(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(t.TempDir(), "locked.db")
	holder := pinnedHolder(t, path)
	execConn(t, holder, "BEGIN EXCLUSIVE", "CREATE TABLE t (x)")
	got := resolveOK(t, path, readWrite(0))
	db, err := sql.Open("sqlite", got.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	var tables int
	assertBusy(t, db.QueryRow("SELECT COUNT(*) FROM sqlite_schema").Scan(&tables))
	if err := CheckMainFile(t.Context(), db, got.Disk); err != nil {
		t.Fatalf("CheckMainFile(%q) under an exclusive lock = %v, want filename check without reading the schema", got.Disk, err)
	}
}

func TestCheckMainFileIgnoresShadowTable(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(t.TempDir(), "shadow.db")
	got := resolveOK(t, path, readWrite(time.Second))
	db, err := sql.Open("sqlite", got.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE pragma_database_list (name TEXT, file TEXT); INSERT INTO pragma_database_list VALUES ('main', 'spoofed.db')"); err != nil {
		t.Fatal(err)
	}
	if err := CheckMainFile(t.Context(), db, got.Disk); err != nil {
		t.Fatalf("CheckMainFile(%q) with a shadow table = %v, want SQLite's actual filename", got.Disk, err)
	}
	if err := CheckMainFile(t.Context(), db, "spoofed.db"); err == nil {
		t.Fatal("CheckMainFile accepted the shadow table's spoofed filename, want a mismatch error")
	}
}

// TestResolveWindowsDriveRelative: C:dr.db is relative to the working
// directory on drive C; the DSN reaches the seeded file there, and SQLite,
// switched to WAL as the openers do, reports Disk as its main file.
func TestResolveWindowsDriveRelative(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive-relative paths exist only on Windows")
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	seedMarker(t, filepath.Join(dir, "dr.db"), "drive-relative")
	t.Chdir(dir)
	input := filepath.VolumeName(dir) + "dr.db"
	got := resolveOK(t, input, readWrite(time.Second))
	if m := readMarker(t, got.DSN); m != "drive-relative" {
		t.Errorf("ResolveTarget(%q) DSN %q opens marker %q, want %q", input, got.DSN, m, "drive-relative")
	}
	if f := walMainFile(t, got.DSN); f != got.Disk {
		t.Errorf("ResolveTarget(%q).Disk = %q, SQLite opened %q in WAL", input, got.Disk, f)
	}
}

// TestResolveRequiresExistingFileForReadModes: under ReadWrite a mode=ro or
// mode=rw URI needs an existing file, so preparing the target cannot create a
// database the URI forbids. A missing file is refused with Target{} (D13: no
// Disk either), an error wrapping os.ErrNotExist, and nothing created; an
// existing database, already in WAL as an opener leaves it, opens, and its
// Disk is the file SQLite reports for both the seeded path and the DSN.
func TestResolveRequiresExistingFileForReadModes(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	for _, mode := range []string{"ro", "rw"} {
		for _, name := range []string{"missing.db", "missing-parent/missing.db"} {
			t.Run(mode+"/"+name, func(t *testing.T) {
				base := t.TempDir()
				input := fileDSNFor(filepath.Join(base, filepath.FromSlash(name)), "mode="+mode)
				if err := reasonErr(t, input, readWrite(time.Second), "needs an existing database", reasonMustExist); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("ResolveTarget(%q) = %v, want it to wrap os.ErrNotExist", input, err)
				}
				if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
					t.Errorf("ResolveTarget(%q) left %v, %v; want no files or directories", input, entries, err)
				}
			})
		}
		t.Run(mode+"/existing", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "existing.db")
			seedMarker(t, path, "existing")
			want := walMainFile(t, fileDSNFor(path, ""))
			input := fileDSNFor(path, "mode="+mode)
			got := resolveOK(t, input, readWrite(time.Second))
			if m := readMarker(t, got.DSN); m != "existing" {
				t.Errorf("ResolveTarget(%q) DSN %q opens marker %q, want %q", input, got.DSN, m, "existing")
			}
			if f := walMainFile(t, got.DSN); f != got.Disk || f != want {
				t.Errorf("ResolveTarget(%q).Disk = %q, SQLite opened %q in WAL; want %q", input, got.Disk, f, want)
			}
		})
	}
}

// TestResolvePlainAndURIAgreeAtTheQueryLimit (#891, spec §6.4, A7): the final
// query is counted even when empty, as modernc counts it at open, so at
// urlmaxqueryparams=1 a plain path is refused like its file: URI spelling,
// with or without go-llm's busy_timeout field, and nothing is created; at 2
// both resolve to the same Target. This replaces #886's expectation that a
// plain path resolves at 1 (TestResolveParsesNoEmptyQuery).
func TestResolvePlainAndURIAgreeAtTheQueryLimit(t *testing.T) {
	inEmptyWorkDir(t)
	for _, busy := range []time.Duration{0, time.Second} {
		opts := readWrite(busy)
		t.Setenv("GODEBUG", "urlmaxqueryparams=1")
		for _, input := range []string{"x.db", "file:x.db"} {
			checkReason(t, input, opts, limitReason, reasonFinalQuery)
		}
		t.Setenv("GODEBUG", "urlmaxqueryparams=2")
		if plain, uri := resolveOK(t, "x.db", opts), resolveOK(t, "file:x.db", opts); plain != uri {
			t.Errorf("under %+v at limit 2: plain x.db = %+v, file:x.db = %+v; want the same Target", opts, plain, uri)
		}
	}
}
