package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

func fileURI(name string) string { return "file:" + name }

// TestOpenHardenedDBHardensTheFileSQLiteOpens: OpenHardenedDB backs the CLI
// memory store, capability probes, checkpoints and Golem's thread stores; the
// 0600 promise must cover the file SQLite opens for every input form (#648).
func TestOpenHardenedDBHardensTheFileSQLiteOpens(t *testing.T) {
	sqlitetest.RunHardenedPaths(t, sqlitetest.HardenedPathsOptions{
		URI:      fileURI,
		MemoryOK: true,
		Open: func(ctx context.Context, input string) (io.Closer, error) {
			return OpenHardenedDB(ctx, input)
		},
	})
}

// TestOpenRecordStoreHardensTheFileSQLiteOpens: the record store keeps its
// signing keys beside the database, so an input naming no file is refused
// unless the caller says where the keys live (#648).
func TestOpenRecordStoreHardensTheFileSQLiteOpens(t *testing.T) {
	sqlitetest.RunHardenedPaths(t, sqlitetest.HardenedPathsOptions{
		URI:      fileURI,
		MemoryOK: false,
		Open: func(ctx context.Context, input string) (io.Closer, error) {
			return OpenRecordStore(ctx, input, RecordStoreConfig{})
		},
	})
}

// TestOpenRecordStoreKeysBesideTheFileSQLiteOpens: the default key directory
// is derived from the database SQLite opens, so a file: URI no longer puts the
// private key under a directory named after the raw URI (#648).
func TestOpenRecordStoreKeysBesideTheFileSQLiteOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.db")
	cwd := t.TempDir()
	t.Chdir(cwd)
	rt, err := OpenRecordStore(context.Background(), sqlitetest.FileURI(t, path, ""), RecordStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	if _, err := os.Stat(path + ".keys/current.pem"); err != nil {
		t.Fatalf("signing key not beside the database: %v", err)
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("working directory after the open: %v, %v; want it empty", entries, err)
	}
}

// TestOpenRecordStoreRefusesLegacyKeyDir: before #648 a file:-URI record
// store kept its keys in a directory named after the raw URI, relative to
// the working directory. Reopening such a store must not create a second
// identity beside the database: it fails and names the move to make.
func TestOpenRecordStoreRefusesLegacyKeyDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.db")
	cwd := t.TempDir()
	t.Chdir(cwd)
	input := sqlitetest.FileURI(t, path, "")
	legacy := input + ".keys"
	if err := os.MkdirAll(filepath.Join(legacy, "trusted"), 0o700); err != nil {
		t.Skipf("cannot create the legacy key directory name here: %v", err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	keyDir := filepath.Join(dir, "records.db.keys") // beside the file SQLite opens
	_, err = OpenRecordStore(context.Background(), input, RecordStoreConfig{})
	want := fmt.Sprintf("(mv %q %q)", legacy, keyDir)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("OpenRecordStore = %v, want an error containing %s", err, want)
	}
	// Typed for a host that words the move itself; the text is unchanged.
	le := (*LegacyKeyDirError)(nil)
	if !errors.As(err, &le) || *le != (LegacyKeyDirError{Path: input, Legacy: legacy, KeyDir: keyDir}) {
		t.Fatalf("OpenRecordStore = %#v, want a *LegacyKeyDirError for %q, %q", err, legacy, keyDir)
	}
	text := fmt.Sprintf("memory: signing keys for %q are in %q, where go-llm kept them before it resolved database paths (#648); move that directory to %q (mv %q %q) and reopen", input, legacy, keyDir, legacy, keyDir)
	if err.Error() != text {
		t.Fatalf("text = %q, want %q", err.Error(), text)
	}
	if _, err := os.Stat(keyDir); !os.IsNotExist(err) {
		t.Fatalf("a new key directory was created beside the database: %v", err)
	}
}

// TestOpenRecordStoreReopensWithoutLegacyRefusal: the legacy-key check must not
// refuse a healthy store whose keys already sit beside the database, however
// the path is spelled: a file: URI, a symlinked parent directory, or a relative
// plain path.
func TestOpenRecordStoreReopensWithoutLegacyRefusal(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	inputs := map[string]string{
		"file URI":         sqlitetest.FileURI(t, filepath.Join(real, "a.db"), ""),
		"relative plain":   "b.db",
		"symlinked parent": filepath.Join(base, "link", "c.db"),
	}
	if err := os.Symlink(real, filepath.Join(base, "link")); err != nil {
		delete(inputs, "symlinked parent")
	}
	t.Chdir(real)
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			for i := range 2 {
				rt, err := OpenRecordStore(context.Background(), input, RecordStoreConfig{})
				if err != nil {
					t.Fatalf("open %d of %q: %v", i+1, input, err)
				}
				if err := rt.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestOpenHardenedDBRejectsNonWAL: the doc's promise, previously untested for
// this opener (#648 investigation).
func TestOpenHardenedDBRejectsNonWAL(t *testing.T) {
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "x.db"))
	cwd := t.TempDir()
	t.Chdir(cwd)
	db, err := OpenHardenedDB(t.Context(), sqlitetest.FileURI(t, path, "nolock=1"))
	if err == nil {
		_ = db.Close()
		t.Fatal("open of a nolock database succeeded; want a WAL-mode error")
	}
	if !strings.Contains(err.Error(), `journal_mode is "delete", want wal`) {
		t.Fatalf("err = %v, want the WAL-mode error", err)
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("working directory after the open: %v, %v; want it empty", entries, err)
	}
}

// TestPrepareAndSecureResolveTheirInput: callers outside this package
// (Golem's session and checkpoint stores, MCP) prepare and secure by the path
// they opened with, so both helpers must act on the file SQLite opens for it.
func TestPrepareAndSecureResolveTheirInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not portable on Windows")
	}
	path := filepath.Join(t.TempDir(), "m.db")
	cwd := t.TempDir()
	t.Chdir(cwd)
	input := sqlitetest.FileURI(t, path, "")
	if err := PrepareDBFile(input); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != dbFileMode {
		t.Fatalf("PrepareDBFile(%q): %s = %v, %v; want it created 0600", input, path, info, err)
	}
	for _, p := range []string{path, path + "-wal"} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := SecureDBFiles(input); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + "-wal"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != dbFileMode {
			t.Fatalf("SecureDBFiles(%q): %s = %v, %v; want 0600", input, p, info, err)
		}
	}
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Fatalf("working directory after prepare and secure: %v, %v; want it empty", entries, err)
	}
}

// TestOpenRecordStoreKeysBesideTheOpenedDisk: the key folder comes from the
// file the open reported, never from resolving the input a second time (#891).
func TestOpenRecordStoreKeysBesideTheOpenedDisk(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.db"), filepath.Join(dir, "b.db")
	// b is a real database file, so the hardening that follows the open acts on it.
	bdb, _, err := openHardenedDB(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	_ = bdb.Close()
	open := func(ctx context.Context, path string) (*sql.DB, string, error) {
		db, _, err := openHardenedDB(ctx, path)
		return db, b, err
	}
	rt, err := openRecordStore(context.Background(), a, RecordStoreConfig{}, open)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	if _, err := os.Stat(b + ".keys/current.pem"); err != nil {
		t.Fatalf("signing key not beside the disk the open returned: %v", err)
	}
	if _, err := os.Stat(a + ".keys"); !os.IsNotExist(err) {
		t.Fatalf("a key folder was made beside the input: %v", err)
	}
}

// TestRecordKeyDirFor: the default key folder for an input whose resolved file
// is already known.
func TestRecordKeyDirFor(t *testing.T) {
	type keyDirCase struct {
		name string
		// setup returns the input and the resolved file, after preparing the
		// working folder.
		setup   func(t *testing.T) (path, disk string)
		want    func(path, disk string) string // "" for an error
		wantErr func(path, disk string) error  // nil: just the no-file text
	}
	legacyErr := func(path, disk string) error {
		return &LegacyKeyDirError{Path: path, Legacy: path + ".keys", KeyDir: disk + ".keys"}
	}
	paths := func(t *testing.T) (string, string) {
		dir := t.TempDir()
		t.Chdir(dir)
		return filepath.Join(dir, "p.db"), filepath.Join(dir, "d.db")
	}
	cases := []keyDirCase{
		{name: "no file", setup: func(*testing.T) (string, string) { return ":memory:", "" }},
		{name: "beside the disk", setup: paths, want: func(_, disk string) string { return disk + ".keys" }},
		{name: "legacy only", setup: func(t *testing.T) (string, string) {
			p, d := paths(t)
			if err := os.MkdirAll(p+".keys", 0o700); err != nil {
				t.Fatal(err)
			}
			return p, d
		}, wantErr: legacyErr},
		{name: "legacy and disk keys", setup: func(t *testing.T) (string, string) {
			p, d := paths(t)
			for _, k := range []string{p + ".keys", d + ".keys"} {
				if err := os.MkdirAll(k, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			return p, d
		}, want: func(_, disk string) string { return disk + ".keys" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, disk := c.setup(t)
			got, err := RecordKeyDirFor(path, disk)
			switch {
			case c.want != nil:
				if err != nil || got != c.want(path, disk) {
					t.Fatalf("RecordKeyDirFor = %q, %v; want %q", got, err, c.want(path, disk))
				}
			case c.wantErr != nil:
				le := (*LegacyKeyDirError)(nil)
				if !errors.As(err, &le) || *le != *c.wantErr(path, disk).(*LegacyKeyDirError) {
					t.Fatalf("err = %#v, want %#v", err, c.wantErr(path, disk))
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "names no database file") || !strings.Contains(err.Error(), strconv.Quote(path)) {
					t.Fatalf("err = %v, want the no-database-file error quoting the input", err)
				}
			}
		})
	}
}

// TestOpenHardenedDBDiskReturnsTheOpenedFile: the returned file is the one
// SQLite opens, with links walked on Unix and kept on Windows.
func TestOpenHardenedDBDiskReturnsTheOpenedFile(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	t.Run("symlinked parent", func(t *testing.T) {
		base := t.TempDir()
		real := filepath.Join(base, "real")
		if err := os.MkdirAll(real, 0o700); err != nil {
			t.Fatal(err)
		}
		sqlitetest.Symlink(t, real, filepath.Join(base, "link"))
		input := filepath.Join(base, "link", "x.db")
		var want string
		if runtime.GOOS == "windows" {
			abs, err := filepath.Abs(input)
			if err != nil {
				t.Fatal(err)
			}
			want = abs
		} else {
			dir, err := filepath.EvalSymlinks(filepath.Join(base, "link"))
			if err != nil {
				t.Fatal(err)
			}
			want = filepath.Join(dir, "x.db")
		}
		db, disk, err := OpenHardenedDBDisk(context.Background(), input)
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		if disk != want {
			t.Fatalf("disk = %q, want %q", disk, want)
		}
	})
	t.Run("memory", func(t *testing.T) {
		db, disk, err := OpenHardenedDBDisk(context.Background(), ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
		if disk != "" {
			t.Fatalf("disk = %q, want \"\"", disk)
		}
	})
}

// checkKeyPlacement opens input through OpenRecordStore and checks the key beside
// disk, a record created and read back on a replacement connection.
func checkKeyPlacement(t *testing.T, input, disk string, notBeside ...string) {
	t.Helper()
	rt, err := OpenRecordStore(context.Background(), input, RecordStoreConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()
	if _, err := os.Stat(disk + ".keys/current.pem"); err != nil {
		t.Fatalf("signing key not beside %q: %v", disk, err)
	}
	// The raw spelling plus ".keys" (a path under the working folder, which
	// callers keep inside t.TempDir()) must stay absent wherever it differs
	// from the folder beside Disk.
	// A plain relative input is the same file as Disk, so only URIs and
	// absolute spellings can differ.
	// A raw spelling whose directory is a link (macOS /var) reaches the same
	// folder as Disk, so compare after walking its directory.
	raw := input
	if filepath.IsAbs(input) {
		if d, err := filepath.EvalSymlinks(filepath.Dir(input)); err == nil {
			raw = filepath.Join(d, filepath.Base(input))
		}
	}
	if runtime.GOOS != "windows" && (strings.HasPrefix(input, "file:") || filepath.IsAbs(input)) && raw+".keys" != disk+".keys" {
		if _, err := os.Lstat(input + ".keys"); !os.IsNotExist(err) {
			t.Fatalf("a key folder exists at the raw spelling %q: %v", input+".keys", err)
		}
	}
	for _, p := range notBeside {
		if _, err := os.Lstat(p + ".keys"); !os.IsNotExist(err) {
			t.Fatalf("a key folder was made beside the spelling %q: %v", p, err)
		}
	}
	rec, err := rt.Store().Create(context.Background(), CreateRecordParams{Kind: KindSemantic, Content: "placed", WorkspaceID: "ws"})
	if err != nil {
		t.Fatal(err)
	}
	rt.db.SetMaxIdleConns(0)
	for i := range 2 {
		got, err := rt.Store().Get(context.Background(), rec.ID, RecordAccess{WorkspaceID: "ws"})
		if err != nil || got.Content != "placed" {
			t.Fatalf("read %d on a replacement connection = %q, %v; want %q", i+1, got.Content, err, "placed")
		}
	}
}

// TestOpenRecordStoreKeyPlacement: keys sit beside the walked Disk for every
// way of spelling the file (design 8.3), and a store with keys only at the
// pre-#648 spelling is refused.
func TestOpenRecordStoreKeyPlacement(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	unix := runtime.GOOS != "windows"
	t.Run("absolute", func(t *testing.T) {
		t.Chdir(t.TempDir())
		dir := t.TempDir()
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		checkKeyPlacement(t, filepath.Join(dir, "a.db"), filepath.Join(real, "a.db"))
	})
	t.Run("relative plain", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		checkKeyPlacement(t, "r.db", filepath.Join(real, "r.db"))
	})
	t.Run("relative file URI", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		checkKeyPlacement(t, "file:u.db", filepath.Join(real, "u.db"))
	})
	t.Run("escaped name", func(t *testing.T) {
		if !unix {
			t.Skip("a ? or # in a file name is Unix only")
		}
		t.Chdir(t.TempDir())
		dir := t.TempDir()
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		checkKeyPlacement(t, sqlitetest.FileURI(t, filepath.Join(dir, "a?b#c.db"), ""), filepath.Join(real, "a?b#c.db"))
	})
	t.Run("symlinked final component", func(t *testing.T) {
		if !unix {
			t.Skip("Unix link walking")
		}
		t.Chdir(t.TempDir())
		base := t.TempDir()
		realDB := filepath.Join(base, "real.db")
		if err := os.WriteFile(realDB, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link.db")
		sqlitetest.Symlink(t, realDB, link)
		disk, err := filepath.EvalSymlinks(link)
		if err != nil {
			t.Fatal(err)
		}
		checkKeyPlacement(t, link, disk, link)
	})
	t.Run("literal dot-dot after a link", func(t *testing.T) {
		if !unix {
			t.Skip("Unix link walking")
		}
		t.Chdir(t.TempDir())
		base := t.TempDir()
		sub := filepath.Join(base, "real", "sub")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		sqlitetest.Symlink(t, sub, filepath.Join(base, "link"))
		walked, err := filepath.EvalSymlinks(filepath.Join(base, "real"))
		if err != nil {
			t.Fatal(err)
		}
		spelling := filepath.Join(base, "x.db")
		checkKeyPlacement(t, "file:"+base+"/link/../x.db", filepath.Join(walked, "x.db"), spelling)
	})
	t.Run("legacy symlinked final component", func(t *testing.T) {
		if !unix {
			t.Skip("Unix link walking")
		}
		base := t.TempDir()
		realDB := filepath.Join(base, "real.db")
		if err := os.WriteFile(realDB, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(base, "link.db")
		sqlitetest.Symlink(t, realDB, link)
		disk, err := filepath.EvalSymlinks(link)
		if err != nil {
			t.Fatal(err)
		}
		checkLegacyRow(t, link, link+".keys", disk+".keys")
	})
	t.Run("legacy relative file URI", func(t *testing.T) {
		if !unix {
			t.Skip("a file: URI was never a Windows key folder")
		}
		dir := t.TempDir()
		t.Chdir(dir)
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		// The legacy name "file:a/b.db.keys" is relative to the working folder.
		if err := os.Mkdir("file:a", 0o700); err != nil {
			t.Fatal(err)
		}
		checkLegacyRow(t, "file:a/b.db", "file:a/b.db.keys", filepath.Join(real, "a", "b.db.keys"))
	})
}

// checkLegacyRow: keys only at legacy are refused with the typed error naming
// the original spelling. With a different real key beside the disk too, the
// store reopens on the Disk-side key: a record signed after the reopen verifies
// against that folder and not against the legacy one.
func checkLegacyRow(t *testing.T, input, legacy, keyDir string) {
	t.Helper()
	ctx := context.Background()
	// A real identity at legacy, made by a store of its own, as a pre-#648 run
	// left it (a scratch database keeps this database's identity unset).
	scratch, err := OpenRecordStore(ctx, filepath.Join(t.TempDir(), "legacy.db"), RecordStoreConfig{KeyDir: legacy})
	if err != nil {
		t.Fatal(err)
	}
	_ = scratch.Close()
	_, err = OpenRecordStore(ctx, input, RecordStoreConfig{})
	le := (*LegacyKeyDirError)(nil)
	if !errors.As(err, &le) || *le != (LegacyKeyDirError{Path: input, Legacy: legacy, KeyDir: keyDir}) {
		t.Fatalf("OpenRecordStore = %#v, want a *LegacyKeyDirError for %q", err, input)
	}
	// A different real identity beside the disk, for this database.
	diskSide, err := OpenRecordStore(ctx, input, RecordStoreConfig{KeyDir: keyDir})
	if err != nil {
		t.Fatal(err)
	}
	_ = diskSide.Close()
	legacyKey, err := os.ReadFile(filepath.Join(legacy, "current.pem"))
	if err != nil {
		t.Fatal(err)
	}
	diskKey, err := os.ReadFile(filepath.Join(keyDir, "current.pem"))
	if err != nil || string(legacyKey) == string(diskKey) {
		t.Fatalf("want two different keys, got equal=%v err=%v", string(legacyKey) == string(diskKey), err)
	}
	rt, err := OpenRecordStore(ctx, input, RecordStoreConfig{})
	if err != nil {
		t.Fatalf("with keys beside the disk too: %v", err)
	}
	defer func() { _ = rt.Close() }()
	if _, err := rt.Store().Create(ctx, CreateRecordParams{Kind: KindSemantic, Content: "after", WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	if report, err := AuditRecords(ctx, rt.db, keyDir); err != nil || report.Verified != 1 {
		t.Fatalf("audit against the Disk-side keys = %+v, %v; want 1 verified", report, err)
	}
	if report, err := AuditRecords(ctx, rt.db, legacy); err == nil {
		t.Fatalf("audit against the legacy keys = %+v; want a failure", report)
	}
}

// TestOpenRecordStoreInMemory: an in-memory input has no file to keep keys
// beside, so it needs an explicit KeyDir, and then runs on one connection.
func TestOpenRecordStoreInMemory(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, input := range []string{":memory:", "file::memory:", "file:n?mode=memory", "file:n?mode=memory&cache=shared"} {
		t.Run(input, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			_, err := OpenRecordStore(context.Background(), input, RecordStoreConfig{})
			if err == nil || !strings.Contains(err.Error(), "names no database file") {
				t.Fatalf("without KeyDir: err = %v, want the no-database-file error", err)
			}
			if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
				t.Fatalf("working folder after the refusal: %v, %v; want it empty", entries, err)
			}
			rt, err := OpenRecordStore(context.Background(), input, RecordStoreConfig{KeyDir: filepath.Join(t.TempDir(), "keys")})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rt.Close() }()
			rec, err := rt.Store().Create(context.Background(), CreateRecordParams{Kind: KindSemantic, Content: "mem", WorkspaceID: "ws"})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := rt.Store().Get(context.Background(), rec.ID, RecordAccess{WorkspaceID: "ws"}); err != nil || got.Content != "mem" {
				t.Fatalf("read back = %q, %v", got.Content, err)
			}
			if n := rt.db.Stats().MaxOpenConnections; n != 1 {
				t.Fatalf("MaxOpenConnections = %d, want 1", n)
			}
			if strings.Contains(input, "cache=shared") {
				other, err := sql.Open("sqlite", input)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = other.Close() }()
				var n int
				if err := other.QueryRow("SELECT COUNT(*) FROM memory_records").Scan(&n); err != nil || n != 1 {
					t.Fatalf("second open of the shared cache sees %d records, %v; want 1", n, err)
				}
			}
		})
	}
}
