package sqlitedsn

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// TestResolveOpensExactFile: a plain path is never a URI, so ' ', '?', '#'
// and '%' stay part of the file name the DSN opens (#891, spec §5.5). The
// database does not exist yet: the marker is written through the resolved DSN
// and read back through an escaped absolute mode=ro URI the test spells from
// the path, and busy_timeout is read on a replacement connection.
func TestResolveOpensExactFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, name := range []string{"plain.db", "space name.db", "query?name.db", "hash#name.db", "percent%41name.db"} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && name == "query?name.db" {
				t.Skip("'?' is not valid in Windows file names")
			}
			path := filepath.Join(t.TempDir(), name)
			got := resolveOK(t, path, readWrite(1500*time.Millisecond))
			writeMarker(t, got.DSN, name)
			if m := readMarker(t, fileDSNFor(path, "mode=ro")); m != name {
				t.Errorf("the DSN %q wrote marker %q into %q, want %q", got.DSN, m, path, name)
			}
			if ms := newConnBusyTimeout(t, got.DSN); ms != 1500 {
				t.Errorf("busy_timeout = %d, want 1500", ms)
			}
		})
	}
}

// TestResolveKeepsCallerQueryFields: a file: URI keeps its own query fields,
// and its own busy_timeout setter replaces go-llm's default instead of
// joining it, since modernc runs two setters in no defined order. Each row
// keeps the go-llm default its pre-#891 test used (2s with mode=rwc, 5s
// against the caller's 250ms). The rendered DSN is asserted exactly, opens
// the seeded file, and a replacement connection reports the timeout that won.
func TestResolveKeepsCallerQueryFields(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // not a limit test; it adds query fields
	dir := t.TempDir()
	path := filepath.Join(dir, "uri.db")
	seedMarker(t, path, "uri")
	disk := filepath.Join(physicalDir(t, dir), "uri.db")
	for _, tc := range []struct {
		query string
		dflt  time.Duration
		want  string
		busy  int
	}{
		{"mode=rwc", 2 * time.Second, "mode=rwc&_pragma=busy_timeout%282000%29", 2000},
		{"_pragma=busy_timeout(250)", 5 * time.Second, "_pragma=busy_timeout(250)", 250},
	} {
		input := fileDSNFor(path, tc.query)
		got := resolveOK(t, input, readWrite(tc.dflt))
		if want := (Target{DSN: fileDSNFor(disk, tc.want), Disk: disk}); got != want {
			t.Errorf("ResolveTarget(%q) = %+v, want %+v", input, got, want)
		}
		if m := readMarker(t, got.DSN); m != "uri" {
			t.Errorf("ResolveTarget(%q) DSN %q opens marker %q, want %q", input, got.DSN, m, "uri")
		}
		if ms := newConnBusyTimeout(t, got.DSN); ms != tc.busy {
			t.Errorf("busy_timeout through %q = %d, want %d", got.DSN, ms, tc.busy)
		}
	}
}

// TestLinkedSQLiteHasWALResetFix fails when the linked SQLite predates 3.51.3,
// the first release with the WAL-reset corruption fix
// (https://www.sqlite.org/wal.html, section 11). go-llm's stores run in WAL
// mode and can share a file across processes, the bug's trigger, so a go.mod
// downgrade of modernc.org/sqlite below v1.46.2 must not pass CI. modernc v1.46.2
// still embeds SQLite 3.40.0 on netbsd/amd64 and 3.41.2 on freebsd/386 and
// freebsd/arm; this test fails there by design, because those targets do not
// have the fix.
func TestLinkedSQLiteHasWALResetFix(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version string
	if err := db.QueryRow("SELECT sqlite_version()").Scan(&version); err != nil {
		t.Fatal(err)
	}
	var major, minor, patch int
	if _, err := fmt.Sscanf(version, "%d.%d.%d", &major, &minor, &patch); err != nil {
		t.Fatalf("parse sqlite_version() %q: %v", version, err)
	}
	if slices.Compare([]int{major, minor, patch}, []int{3, 51, 3}) < 0 {
		t.Fatalf("linked SQLite %s predates 3.51.3 (WAL-reset corruption fix); keep modernc.org/sqlite at v1.46.2 or later", version)
	}
}

// TestResolveRefusesAQueryItCannotRead: URL.Query drops pairs it cannot
// parse, and past Go's parameter limit every pair, so a DSN rebuilt from it
// could lose mode=memory or mode=ro and open the file read-write (#886). Each
// is refused with its reason. GODEBUG pins a small limit so the ambient
// setting cannot hide it.
func TestResolveRefusesAQueryItCannotRead(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=3")
	// file::memory: names no file, so it resolves on every OS and working
	// directory and the refusal can only come from the query.
	inEmptyWorkDir(t)
	for _, tc := range []struct {
		query, msg string
		reason     reason
	}{
		{"mode=memory&a=1&b=2", limitReason, reasonFinalQuery},
		{"mode=memory&x=%zz", "invalid URL escape", reasonEscape},
		{"mode=memory&x=1;y=2", "raw ';'", reasonSemicolon},
	} {
		checkReason(t, "file::memory:?"+tc.query, readWrite(5*time.Second), tc.msg, tc.reason)
	}
}
