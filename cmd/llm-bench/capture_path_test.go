//go:build !windows

package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// markerDB makes a SQLite file at path whose table marker(v) holds v.
func markerDB(t *testing.T, path, v string) {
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
	if _, err := db.Exec(`CREATE TABLE marker(v TEXT)`); err != nil {
		t.Fatalf("create marker in %s: %v", path, err)
	}
	if _, err := db.Exec(`INSERT INTO marker(v) VALUES (?)`, v); err != nil {
		t.Fatalf("insert marker in %s: %v", path, err)
	}
}

// readMarker reads the marker twice, each on a replacement connection.
func readMarker(t *testing.T, db *sql.DB) string {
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

// captureCwd moves into a fresh folder and returns its physical path.
func captureCwd(t *testing.T) string {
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

func TestOpenCaptureDBSpellings(t *testing.T) {
	ctx := context.Background()
	odd := "a space%?#&mode=rw.db"
	tests := []struct {
		name  string
		input func(cwd string) string
		setup func(t *testing.T, cwd string)
		want  string
	}{
		{"absolute", func(cwd string) string { return filepath.Join(cwd, "x.db") },
			func(t *testing.T, cwd string) { markerDB(t, "x.db", "abs") }, "abs"},
		{"relative", func(string) string { return "x.db" },
			func(t *testing.T, cwd string) { markerDB(t, "x.db", "rel") }, "rel"},
		{"odd characters", func(string) string { return odd },
			func(t *testing.T, cwd string) { markerDB(t, odd, "odd") }, "odd"},
		{"file: name is a file name", func(string) string { return "file:x.db" },
			func(t *testing.T, cwd string) { markerDB(t, "file:x.db", "literal"); markerDB(t, "x.db", "decoy") }, "literal"},
		{":memory: is a file name", func(string) string { return ":memory:" },
			func(t *testing.T, cwd string) { markerDB(t, ":memory:", "mem") }, "mem"},
		{"trailing slash", func(string) string { return "x.db/" },
			func(t *testing.T, cwd string) { markerDB(t, "x.db", "slash") }, "slash"},
		{"dotdot after a symlink is lexical", func(string) string { return "link/../chat.db" },
			func(t *testing.T, cwd string) {
				if err := os.MkdirAll("other/sub", 0o700); err != nil {
					t.Fatal(err)
				}
				sqlitetest.Symlink(t, "other/sub", "link")
				markerDB(t, "chat.db", "here")
			}, "here"},
		{"symlink to a missing dotdot", func(string) string { return "link" },
			func(t *testing.T, cwd string) {
				sqlitetest.Symlink(t, "missing/../x.db", "link")
				markerDB(t, "x.db", "x")
			}, "x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cwd := captureCwd(t)
			tc.setup(t, cwd)
			before := sqlitetest.Tree(t, cwd)
			db, _, err := openCaptureDB(ctx, tc.input(cwd))
			if err != nil {
				t.Fatalf("openCaptureDB: %v", err)
			}
			defer func() { _ = db.Close() }()
			if got := readMarker(t, db); got != tc.want {
				t.Errorf("marker = %q, want %q", got, tc.want)
			}
			sqlitetest.AssertTree(t, cwd, before)
		})
	}
}

func TestOpenCaptureDBErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("dotdot file only past the symlink", func(t *testing.T) {
		cwd := captureCwd(t)
		if err := os.MkdirAll("other/sub", 0o700); err != nil {
			t.Fatal(err)
		}
		sqlitetest.Symlink(t, "other/sub", "link")
		markerDB(t, "other/chat.db", "there")
		_, _, err := openCaptureDB(ctx, "link/../chat.db")
		if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(cwd, "chat.db")) {
			t.Fatalf("err = %v, want not-exist naming %s", err, filepath.Join(cwd, "chat.db"))
		}
	})
	t.Run("file: spelling names the file", func(t *testing.T) {
		cwd := captureCwd(t)
		markerDB(t, "x.db", "x")
		_, _, err := openCaptureDB(ctx, "file:x.db")
		if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), cwd+"/file:x.db") {
			t.Fatalf("err = %v, want not-exist naming %s/file:x.db", err, cwd)
		}
	})
	t.Run("directory", func(t *testing.T) {
		cwd := captureCwd(t)
		if err := os.Mkdir("d", 0o700); err != nil {
			t.Fatal(err)
		}
		_, _, err := openCaptureDB(ctx, "d")
		if err == nil || !strings.Contains(err.Error(), "is a directory") || !strings.Contains(err.Error(), filepath.Join(cwd, "d")) {
			t.Fatalf("err = %v, want a directory error naming %s", err, filepath.Join(cwd, "d"))
		}
	})
	t.Run("root", func(t *testing.T) {
		captureCwd(t)
		_, _, err := openCaptureDB(ctx, "/")
		if err == nil || !strings.Contains(err.Error(), "is a directory") || !strings.Contains(err.Error(), `"/"`) {
			t.Fatalf("err = %v, want a directory error naming /", err)
		}
	})
	t.Run("NUL", func(t *testing.T) {
		cwd := captureCwd(t)
		before := sqlitetest.Tree(t, cwd)
		_, _, err := openCaptureDB(ctx, "a\x00b")
		if got := sqlitedsn.Reason(err); got != "the input has a NUL" {
			t.Fatalf("Reason(%v) = %q", err, got)
		}
		sqlitetest.AssertTree(t, cwd, before)
	})
}

func TestOpenCaptureDBReadsTheFileItResolved(t *testing.T) {
	captureCwd(t)
	markerDB(t, "A.db", "A")
	markerDB(t, "B.db", "B")
	sqlitetest.Symlink(t, "A.db", "link")
	db, _, err := openCaptureDB(context.Background(), "link")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxIdleConns(0)
	read := func() string {
		var v string
		if err := db.QueryRow(`SELECT v FROM marker`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := read(); got != "A" {
		t.Fatalf("first read = %q", got)
	}
	if err := os.Remove("link"); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, "B.db", "link")
	if got := read(); got != "A" {
		t.Fatalf("after retarget = %q, want A: the DSN must name the resolved file", got)
	}
}

func TestOpenCaptureDBSettings(t *testing.T) {
	captureCwd(t)
	markerDB(t, "x.db", "x")
	db, _, err := openCaptureDB(context.Background(), "x.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxIdleConns(0)
	for i := range 2 {
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for pragma, want := range map[string]int{"query_only": 1, "busy_timeout": 0} {
			var got int
			if err := conn.QueryRowContext(context.Background(), "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
				t.Errorf("connection %d: PRAGMA %s = %d, %v; want %d", i, pragma, got, err, want)
			}
		}
		if _, err := conn.ExecContext(context.Background(), `DELETE FROM marker`); err == nil {
			t.Errorf("connection %d: DELETE succeeded on a read-only capture handle", i)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRunCaptureRefusesEmptyPath(t *testing.T) {
	cwd := captureCwd(t)
	for _, p := range []string{"", "  \t"} {
		_, err := runCapture(context.Background(), captureOptions{DBPath: p, OutputDir: filepath.Join(cwd, "out")})
		if err == nil || err.Error() != "capture db path is required" {
			t.Errorf("runCapture(%q) err = %v", p, err)
		}
	}
	sqlitetest.AssertTree(t, cwd, map[string]string{})
}

func TestRunCaptureReadsTheFileItChecks(t *testing.T) {
	cwd := captureCwd(t)
	if err := os.MkdirAll("other/sub", 0o700); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, "other/sub", "link")
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, "chat.db", ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE conversations (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', messages TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`,
		`INSERT INTO conversations VALUES ('conv-1', 'test', '[{"role":"system","content":"sys"},{"role":"user","content":"hello"},{"role":"assistant","content":"world"}]', 1000, 2000)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(cwd, "traces")
	res, err := runCapture(context.Background(), captureOptions{DBPath: "link/../chat.db", OutputDir: out, Source: "test"})
	if err != nil {
		t.Fatalf("runCapture: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("written = %v, want 1 trace", res.Written)
	}
}

func TestOpenCaptureTargetChecksMainFile(t *testing.T) {
	captureCwd(t)
	markerDB(t, "a.db", "a")
	markerDB(t, "b.db", "b")
	opts := sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.LiveReadOnly}
	a, err := sqlitedsn.ResolveTarget("a.db", opts)
	if err != nil {
		t.Fatal(err)
	}
	b, err := sqlitedsn.ResolveTarget("b.db", opts)
	if err != nil {
		t.Fatal(err)
	}
	open, counted := sqlitetest.OpenFiles(t)
	db, err := openCaptureTarget(context.Background(), sqlitedsn.Target{DSN: a.DSN, Disk: b.Disk})
	if err == nil || db != nil {
		t.Fatalf("openCaptureTarget = %v, %v; want an error and a nil handle", db, err)
	}
	if got, _ := sqlitetest.OpenFiles(t); counted && got != open {
		t.Errorf("open files = %d after the refused open, %d before: the handle was not closed", got, open)
	}
}
