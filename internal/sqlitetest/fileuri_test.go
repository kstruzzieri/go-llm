package sqlitetest_test

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/memory"
)

// TestFixturesStayInsideTheirTempDir (#891, C3): the shared fixtures open a
// temp directory spelled with '?' and '#' as that directory. Before, a bare
// path was cut at its '?' by the driver, and an unescaped URI at its '?' or
// '#', so a fixture opened, and wrote, the file the directory's name starts
// with. An outer root holds that protected prefix file, with known bytes,
// beside a directory named <prefix>?x#y that becomes the temp root (TMPDIR).
// Windows refuses '?' in a name, so there the directory is <prefix>#y ('#'
// still ends an unescaped URI's filename) and the temp root is TMP, the
// first variable os.TempDir reads there. Through RunHardenedPaths (its seeds
// and URI inputs, with memory.OpenHardenedDB as the opener), AssertWAL,
// LockFileFor and FileURI, the prefix file keeps its bytes and nothing else
// appears beside it. Mutations: open a bare path in seedLooseWAL, AssertWAL
// or LockFileFor (Unix: a bare path is cut only at '?'); leave
// RunHardenedPaths' URI paths unescaped.
func TestFixturesStayInsideTheirTempDir(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	outer, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const protected = "protected bytes the fixtures must not touch"
	prefix := filepath.Join(outer, "tmp")
	if err := os.WriteFile(prefix, []byte(protected), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, tempVar := "tmp?x#y", "TMPDIR"
	if runtime.GOOS == "windows" {
		dir, tempVar = "tmp#y", "TMP"
	}
	tmp := filepath.Join(outer, dir)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(tempVar, tmp)
	t.Setenv("GOTMPDIR", "") // a non-empty GOTMPDIR would put t.TempDir outside tmp
	// under is a new t.TempDir, failing t unless it lies inside tmp: a
	// fixture run anywhere else would pass without testing anything.
	under := func(t *testing.T) string {
		t.Helper()
		d := t.TempDir()
		if !strings.HasPrefix(d, tmp+string(filepath.Separator)) {
			t.Fatalf("fixture: temp dir %q is not under %q", d, tmp)
		}
		return d
	}

	t.Run("RunHardenedPaths", func(t *testing.T) {
		under(t) // RunHardenedPaths' rows take their temp dirs from the same root
		sqlitetest.RunHardenedPaths(t, sqlitetest.HardenedPathsOptions{
			URI:      func(name string) string { return "file:" + name },
			MemoryOK: true,
			Open: func(ctx context.Context, input string) (io.Closer, error) {
				return memory.OpenHardenedDB(ctx, input)
			},
		})
	})
	t.Run("AssertWAL, LockFileFor and FileURI", func(t *testing.T) {
		path := filepath.Join(under(t), "x.db")
		db, err := memory.OpenHardenedDB(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE marker(v TEXT); INSERT INTO marker VALUES ('x')"); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		sqlitetest.AssertWAL(t, path)
		sqlitetest.LockFileFor(t, path, 10*time.Millisecond)
		ro, err := sql.Open("sqlite", sqlitetest.FileURI(t, path, "mode=ro"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ro.Close() }()
		ro.SetMaxOpenConns(1)
		var v string
		if err := ro.QueryRowContext(context.Background(), "PRAGMA busy_timeout=5000; SELECT v FROM marker").Scan(&v); err != nil || v != "x" {
			t.Errorf("marker through FileURI = %q, %v; want x", v, err)
		}
	})

	if b, err := os.ReadFile(prefix); err != nil || string(b) != protected {
		t.Errorf("the protected prefix file holds %q, %v; want its bytes unchanged", b, err)
	}
	entries, err := os.ReadDir(outer)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"tmp", dir}; !slices.Equal(names, want) {
		t.Errorf("the outer root holds %q, want only %q", names, want)
	}
}
