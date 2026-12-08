package feedback

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// weightMarkerDB makes a migrated feedback database at path whose table
// marker(v) holds v, so a read tells one file from another.
func weightMarkerDB(t *testing.T, path, v string) {
	t.Helper()
	abs, err := filepath.Abs(path) // "file:x.db" and ":memory:" must stay file names
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, abs, ""))
	if err != nil {
		t.Fatalf("open fixture %s: %v", path, err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := NewSignalStore(t.Context(), db); err != nil {
		t.Fatalf("migrate %s: %v", path, err)
	}
	if _, err := db.Exec(`CREATE TABLE marker(v TEXT)`); err != nil {
		t.Fatalf("create marker in %s: %v", path, err)
	}
	if _, err := db.Exec(`INSERT INTO marker(v) VALUES (?)`, v); err != nil {
		t.Fatalf("insert marker in %s: %v", path, err)
	}
}

// readWeightMarker reads the marker on two replacement connections and fails
// unless both reads agree.
func readWeightMarker(t *testing.T, db *sql.DB) string {
	t.Helper()
	db.SetMaxIdleConns(0)
	var first string
	for i := range 2 {
		var got string
		if err := db.QueryRow(`SELECT v FROM marker`).Scan(&got); err != nil {
			t.Fatalf("read marker: %v", err)
		}
		if i == 0 {
			first = got
		} else if got != first {
			t.Fatalf("second read = %q, first read = %q", got, first)
		}
	}
	return first
}

// weightCwd moves into a fresh folder and returns its physical path.
func weightCwd(t *testing.T) string {
	t.Helper()
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	phys, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return phys
}

func TestSQLiteWeightReaderSpellings(t *testing.T) {
	ctx := context.Background()
	odd := "a space%?#&mode=rw.db"
	unix := runtime.GOOS != "windows"
	tests := []struct {
		name  string
		unix  bool // skipped on Windows: a colon, '?' or '#' in a name, or a symlink
		input func(cwd string) string
		setup func(t *testing.T, cwd string)
		want  string
	}{
		{"absolute", false, func(cwd string) string { return filepath.Join(cwd, "x.db") },
			func(t *testing.T, cwd string) { weightMarkerDB(t, "x.db", "abs") }, "abs"},
		{"relative", false, func(string) string { return "x.db" },
			func(t *testing.T, cwd string) { weightMarkerDB(t, "x.db", "rel") }, "rel"},
		{"odd characters", true, func(string) string { return odd },
			func(t *testing.T, cwd string) { weightMarkerDB(t, odd, "odd") }, "odd"},
		{"file: name is a file name", true, func(string) string { return "file:x.db" },
			func(t *testing.T, cwd string) {
				weightMarkerDB(t, "file:x.db", "literal")
				weightMarkerDB(t, "x.db", "decoy")
			}, "literal"},
		{":memory: is a file name", true, func(string) string { return ":memory:" },
			func(t *testing.T, cwd string) { weightMarkerDB(t, ":memory:", "mem") }, "mem"},
		{"symlink to a missing dotdot", true, func(string) string { return "link" },
			func(t *testing.T, cwd string) {
				sqlitetest.Symlink(t, "missing/../w.db", "link")
				weightMarkerDB(t, "w.db", "w")
			}, "w"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unix && !unix {
				t.Skip("name or symlink fixture is not portable to Windows")
			}
			cwd := weightCwd(t)
			tc.setup(t, cwd)
			before := sqlitetest.Tree(t, cwd)
			r, err := NewSQLiteWeightReader(ctx, tc.input(cwd), CollectorConfig{})
			if err != nil {
				t.Fatalf("NewSQLiteWeightReader: %v", err)
			}
			defer func() { _ = r.Close() }()
			if got := readWeightMarker(t, r.db); got != tc.want {
				t.Errorf("marker = %q, want %q", got, tc.want)
			}
			sqlitetest.AssertTree(t, cwd, before)
		})
	}

	t.Run("root is not a regular file", func(t *testing.T) {
		weightCwd(t)
		root := string(filepath.Separator)
		_, err := NewSQLiteWeightReader(ctx, root, CollectorConfig{})
		if runtime.GOOS == "windows" {
			// The resolver refuses a drive root, which ends in a separator, before any stat.
			if got := sqlitedsn.Reason(err); got != "the path names a directory" {
				t.Fatalf("Reason = %q (err %v), want the directory refusal", got, err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("error = %v, want not a regular file", err)
		}
	})

	t.Run("replacement connection reads the file it resolved", func(t *testing.T) {
		if !unix {
			t.Skip("Windows resolution keeps the link spelling, so a retargeted link is followed")
		}
		weightCwd(t)
		weightMarkerDB(t, "A.db", "A")
		weightMarkerDB(t, "B.db", "B")
		sqlitetest.Symlink(t, "A.db", "link")
		r, err := NewSQLiteWeightReader(ctx, "link", CollectorConfig{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		r.db.SetMaxIdleConns(0)
		read := func() string {
			var v string
			if err := r.db.QueryRow(`SELECT v FROM marker`).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		if got := read(); got != "A" {
			t.Fatalf("first read = %q, want A", got)
		}
		if err := os.Remove("link"); err != nil {
			t.Fatal(err)
		}
		sqlitetest.Symlink(t, "B.db", "link")
		if got := read(); got != "A" {
			t.Fatalf("after retarget = %q, want A: the DSN must name the resolved file", got)
		}
	})
}

func TestSQLiteWeightReaderSettings(t *testing.T) {
	ctx := context.Background()
	weightCwd(t)
	weightMarkerDB(t, "w.db", "w")
	r, err := NewSQLiteWeightReader(ctx, "w.db", CollectorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	r.db.SetMaxIdleConns(0)
	for i := range 2 {
		conn, err := r.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for pragma, want := range map[string]int{"busy_timeout": 1000, "query_only": 1} {
			var got int
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
				t.Errorf("connection %d: PRAGMA %s = %d, %v; want %d", i, pragma, got, err, want)
			}
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSQLiteWeightReaderQueryParameterLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.db")
	db := openMigrationDB(t, path)
	if _, err := NewSignalStore(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	execMigrationSQL(t, db, `INSERT INTO feedback_aggregates (chunk_key, weighted_score) VALUES ('chunk', 0.5)`)

	// Go requires fewer fields than an explicit limit. This reader needs
	// three fields for mode=ro, busy_timeout and query_only.
	t.Run("limit 3 refuses the reader", func(t *testing.T) {
		t.Setenv("GODEBUG", "urlmaxqueryparams=3")
		reader, err := NewSQLiteWeightReader(t.Context(), path, CollectorConfig{})
		if reader != nil {
			_ = reader.Close()
			t.Fatal("reader opened with a three-field limit")
		}
		if err == nil || !strings.Contains(err.Error(), "number of URL query parameters exceeded limit") {
			t.Fatalf("open error = %v, want a query parameter limit error", err)
		}
	})
	for _, tc := range []struct{ name, godebug string }{
		{"limit 4", "urlmaxqueryparams=4"},
		{"default limit", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GODEBUG", tc.godebug)
			reader, err := NewSQLiteWeightReader(t.Context(), path, CollectorConfig{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()
			weights, err := reader.WeightsBatch(t.Context(), []string{"chunk"})
			if err != nil || weights["chunk"] != 0.5 {
				t.Fatalf("WeightsBatch = %v, %v; want a chunk weight of 0.5", weights, err)
			}
		})
	}
}

func TestOpenWeightReaderTargetChecksMainFile(t *testing.T) {
	weightCwd(t)
	weightMarkerDB(t, "a.db", "a")
	weightMarkerDB(t, "b.db", "b")
	opts := sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.LiveReadOnly, Busy: time.Second}
	a, err := sqlitedsn.ResolveTarget("a.db", opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := sqlitedsn.ResolveTarget("b.db", opts)
	if err != nil {
		t.Fatal(err)
	}
	open, counted := sqlitetest.OpenFiles(t)
	db, err := openWeightReaderTarget(context.Background(), sqlitedsn.Target{DSN: a.DSN, Disk: b.Disk})
	if err == nil || db != nil {
		t.Fatalf("openWeightReaderTarget = %v, %v; want an error and a nil handle", db, err)
	}
	if got, _ := sqlitetest.OpenFiles(t); counted && got != open {
		t.Errorf("open files = %d after the refused open, %d before: the handle was not closed", got, open)
	}
}

func TestSQLiteWeightReaderRefusesNUL(t *testing.T) {
	cwd := weightCwd(t)
	weightMarkerDB(t, "w.db", "w")
	before := sqlitetest.Tree(t, cwd)
	_, err := NewSQLiteWeightReader(context.Background(), "w\x00.db", CollectorConfig{})
	if got := sqlitedsn.Reason(err); got != "the input has a NUL" {
		t.Fatalf("Reason = %q (err %v), want the NUL refusal", got, err)
	}
	sqlitetest.AssertTree(t, cwd, before)
}
