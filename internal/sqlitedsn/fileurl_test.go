package sqlitedsn

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWindowsURIPath(t *testing.T) {
	accept := map[string]string{
		`C:\Users\fred\x.db`: "/C:/Users/fred/x.db",
		`c:\a b\#x%41.db`:    "/c:/a b/#x%41.db",
		`D:/mixed\sep/x.db`:  "/D:/mixed/sep/x.db",
		`Z:\`:                "/Z:/",
	}
	for in, want := range accept {
		got, err := windowsURIPath(in)
		if err != nil || got != want {
			t.Errorf("windowsURIPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	// The rendered URL is what SQLite parses: no authority, drive kept. This
	// is also the golden for cmd/golem's audit URI, whose Windows test only
	// compiles in CI.
	p, err := windowsURIPath(`C:\audit files\100%.db`)
	if err != nil {
		t.Fatal(err)
	}
	u := &url.URL{Scheme: "file", Path: p, RawQuery: url.Values{"cache": {"private"}, "immutable": {"1"}, "mode": {"ro"}}.Encode()}
	if got, want := u.String(), "file:///C:/audit%20files/100%25.db?cache=private&immutable=1&mode=ro"; got != want {
		t.Errorf("rendered URL = %q, want %q", got, want)
	}
	for _, in := range []string{
		`\\server\share\x.db`, `//server/share/x.db`, `\\?\C:\x.db`, `\\?\UNC\server\share\x.db`,
		`\\.\pipe\x`, `C:`, `C:x.db`, `dir\x.db`, `1:\x.db`,
	} {
		if got, err := windowsURIPath(in); err == nil {
			t.Errorf("windowsURIPath(%q) = %q, want an error", in, got)
		}
	}
}

func TestWindowsURIFilename(t *testing.T) {
	for _, in := range []string{
		"file:///C:/x.db", "file://localhost/C:/x.db", "file:x.db", "file::memory:",
		"file:///C:/x.db?mode=ro", "file:C:/x.db",
	} {
		if err := windowsURIFilename(mustParse(t, in), windowsAbs(`C:\work`)); err != nil {
			t.Errorf("windowsURIFilename(%q) = %v, want nil", in, err)
		}
	}
	for _, in := range []string{
		"file:%5C%5Cserver%5Cshare%5Cx.db",
		"file:/%5C%5C%3F%5CUNC%5Cserver%5Cshare%5Cx.db",
		"file:%5C%5C.%5Cpipe%5Cx",
		"file:////server/share/x.db",
		"file://server/share/x.db",
		"file://LOCALHOST/C:/x.db",
		// A stray % does not decode, but SQLite copies it literally.
		"file:%5C%5Cserver%5Cshare%5C100%.db",
	} {
		if err := windowsURIFilename(mustParse(t, in), windowsAbs(`C:\work`)); err == nil {
			t.Errorf("windowsURIFilename(%q) = nil, want an error", in)
		}
	}
}

// A relative or rooted URI filename resolves against the working directory,
// as SQLite resolves it with GetFullPathNameW. Under a UNC working directory
// it opens the share, so it must be rejected; under a drive it is local.
func TestWindowsURIFilenameResolvesAgainstWorkingDirectory(t *testing.T) {
	unc := windowsAbs(`\\server\share\work`)
	for _, in := range []string{
		"file:x.db", "file:/x.db", "file:///x.db", "file://localhost/x.db", "file:sub/x.db?mode=ro",
		// Only the filename decides whether a file is named: SQLite applies the
		// last mode option, and callers may change the query after FileURL returns.
		"file:shared?mode=memory&cache=shared", "file:x.db?mode=memory&mode=rwc", "file:x.db?mode=memory",
		// SQLite stops the filename at %00 and opens x.db; Windows filepath.Abs
		// fails on the NUL, which must not be read as an in-memory database.
		"file:x.db%00", "file:///x.db%00",
	} {
		if err := windowsURIFilename(mustParse(t, in), unc); err == nil {
			t.Errorf("windowsURIFilename(%q) under a UNC working directory = nil, want an error", in)
		}
	}
	// These name a drive-letter file, or no file at all.
	for _, in := range []string{
		"file:///C:/x.db", "file://localhost/C:/x.db", "file:C:/x.db",
		"file::memory:", "file::memory:?cache=shared",
		"file:", "file:?mode=ro",
	} {
		if err := windowsURIFilename(mustParse(t, in), unc); err != nil {
			t.Errorf("windowsURIFilename(%q) under a UNC working directory = %v, want nil", in, err)
		}
	}
	drive := windowsAbs(`C:\work`)
	for _, in := range []string{"file:x.db", "file:/x.db", "file:///x.db"} {
		if err := windowsURIFilename(mustParse(t, in), drive); err != nil {
			t.Errorf("windowsURIFilename(%q) under a drive working directory = %v, want nil", in, err)
		}
	}
}

// windowsAbs models filepath.Abs on Windows (GetFullPathNameW) with working
// directory cwd, for the forms the tests use: drive-qualified and UNC paths
// are kept, a rooted path takes cwd's drive or share, and a relative path is
// joined to cwd. Like Windows, it fails on a NUL byte.
func windowsAbs(cwd string) func(string) (string, error) {
	return func(p string) (string, error) {
		if strings.Contains(p, "\x00") {
			return "", fmt.Errorf("invalid argument: %q contains NUL", p)
		}
		p = strings.ReplaceAll(p, "/", `\`)
		switch {
		case len(p) >= 3 && p[1] == ':' && p[2] == '\\', strings.HasPrefix(p, `\\`):
			return p, nil
		case strings.HasPrefix(p, `\`):
			return windowsVolume(cwd) + p, nil
		default:
			return cwd + `\` + p, nil
		}
	}
}

// windowsVolume returns the drive ("C:") or share (\\server\share) of cwd.
func windowsVolume(cwd string) string {
	if strings.HasPrefix(cwd, `\\`) {
		parts := strings.SplitN(cwd[2:], `\`, 3)
		return `\\` + parts[0] + `\` + parts[1]
	}
	return cwd[:2]
}

func TestFileURLRejectsEmptyPath(t *testing.T) {
	if u, err := FileURL(""); err == nil {
		t.Fatalf(`FileURL("") = %v, want an error`, u)
	}
}

func TestFileURLKeepsURIQuery(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "q.db"))
	u, err := FileURL("file:" + path + "?mode=ro&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("mode") != "ro" || q.Get("_pragma") != "foreign_keys(1)" {
		t.Errorf("FileURL query = %q, want mode=ro and _pragma=foreign_keys(1)", u.RawQuery)
	}
}

func mustParse(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return u
}

// TestFileURLFragmentRule is #680's rule, kept by A9 (#891, spec §12). A
// file: URI with a non-empty fragment is refused with that reason by FileURL,
// and by ResolveTarget under the read-write options, RAG's, and the read-only
// snapshot's. An empty fragment, an empty query and an escaped "#" inside a
// query value are accepted: the DSN has no "#", keeps note=a%23b, and opens
// the seeded file. A refusal leaves the directory and the seeded database as
// they were. A no-file URI drops an empty fragment too (file::memory:#, and a
// named memory database whose escaped "#" stays escaped, under ReadWrite;
// Snapshot refuses file::memory:# for naming no file). Mutation: drop the
// fragment check (the reject rows resolve).
func TestFileURLFragmentRule(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	dir := t.TempDir()
	t.Chdir(dir)
	seedMarker(t, filepath.Join(dir, "x.db"), "x")
	// Escaped by the test, so a "#" in the temp root cannot become the
	// fragment under test.
	x := "file:" + escapedPath(filepath.Join(dir, "x.db"))
	reject := []string{
		x + "#frag",
		x + "?mode=rwc#frag",
		"file:x.db#frag", // opaque, relative
		"file::memory:#frag",
	}
	accept := []string{
		x + "#",
		x + "?",
		x + "?cache=private&note=a%23b",
		"file:x.db#",
	}
	check := func(who, in, dsn string) {
		t.Helper()
		if strings.Contains(dsn, "#") {
			t.Errorf("%s(%q) = %q, want no '#'", who, in, dsn)
		}
		if strings.Contains(in, "note=a%23b") && !strings.Contains(dsn, "note=a%23b") {
			t.Errorf("%s(%q) = %q, want the escaped query value note=a%%23b kept", who, in, dsn)
		}
		if m := readMarker(t, dsn); m != "x" {
			t.Errorf("%s(%q) = %q opens marker %q, want %q", who, in, dsn, m, "x")
		}
	}
	for _, in := range reject {
		if u, err := FileURL(in); err == nil || !strings.Contains(err.Error(), "has a fragment") {
			t.Errorf("FileURL(%q) = %v, %v; want a \"has a fragment\" error", in, u, err)
		}
	}
	for _, in := range accept {
		u, err := FileURL(in)
		if err != nil {
			t.Errorf("FileURL(%q) error: %v", in, err)
			continue
		}
		check("FileURL", in, u.String())
	}
	for _, opts := range []Options{readWrite(time.Second), ragOptions, snapshotOptions} {
		for _, in := range reject {
			before := dirSnapshot(t, dir)
			checkReason(t, in, opts, "has a fragment", reasonFragment)
			if after := dirSnapshot(t, dir); !maps.Equal(before, after) {
				t.Errorf("ResolveTarget(%q, %+v) changed %s: before %q, after %q", in, opts, dir, before, after)
			}
		}
		for _, in := range accept {
			check(fmt.Sprintf("ResolveTarget(%+v)", opts), in, resolveOK(t, in, opts).DSN)
		}
	}
	const memory = "file::memory:?_pragma=busy_timeout%281000%29"
	if got := resolveOK(t, "file::memory:#", readWrite(time.Second)); got != (Target{DSN: memory}) {
		t.Errorf("ResolveTarget(file::memory:#) = %+v, want DSN %q and no Disk", got, memory)
	}
	checkReason(t, "file::memory:#", snapshotOptions, "names none", reasonNamesNoFile)
	// A named memory database keeps its escaped "#": decoding it would name a
	// different database, and re-rendering it bare would become a fragment.
	const named = "file:n%23m?mode=memory&_pragma=busy_timeout%281000%29"
	got := resolveOK(t, "file:n%23m?mode=memory#", readWrite(time.Second))
	if got != (Target{DSN: named}) {
		t.Errorf("ResolveTarget(file:n%%23m?mode=memory#) = %+v, want DSN %q and no Disk", got, named)
	}
	if f := openedFile(t, got.DSN); f != "" {
		t.Errorf("ResolveTarget(file:n%%23m?mode=memory#) DSN %q opened main file %q, want none", got.DSN, f)
	}
}

// dirSnapshot is every entry in dir with its size and the SHA-256 of its
// bytes, so a refusal that creates, removes or writes anything there changes
// it.
func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	snap := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			snap[e.Name()+"/"] = ""
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		snap[e.Name()] = fmt.Sprintf("%d bytes %x", len(b), sha256.Sum256(b))
	}
	return snap
}
