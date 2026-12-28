package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/rag"
)

type closeFunc func() error

func (f closeFunc) Close() error { return f() }

func TestOpenSessionConcurrentFirstOpens(t *testing.T) {
	sqlitetest.RunConcurrentFirstOpens(t, 4, 5, func(ctx context.Context, path string) (io.Closer, error) {
		s, _, err := openSession(ctx, path, "concurrent")
		if err != nil {
			return nil, err
		}
		return s, nil
	})
}

func TestOpenFeedbackServiceConcurrentFirstOpens(t *testing.T) {
	sqlitetest.RunConcurrentFirstOpens(t, 4, 5, func(ctx context.Context, path string) (io.Closer, error) {
		svc, err := openFeedbackServiceAt(ctx, filepath.Dir(path), path, func(string) {})
		if err != nil {
			return nil, err
		}
		return closeFunc(func() error { _, err := svc.close(); return err }), nil
	})
}

// A connection that cannot use WAL must fail the open, not run the store with
// a rollback journal: nolock=1 turns locking off, and SQLite then reports
// journal mode "delete". The working directory is empty so a decoy named after
// the raw URI would show (#648).
func TestOpenSessionRejectsNonWAL(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	input := golemFileURI(filepath.Join(t.TempDir(), "x.db")) + "?nolock=1"
	cwd := t.TempDir()
	t.Chdir(cwd)
	s, _, err := openSession(t.Context(), input, "nonwal")
	if err == nil {
		_ = s.Close()
		t.Fatal("open of a nolock database succeeded; want a WAL-mode error")
	}
	if !strings.Contains(err.Error(), `journal_mode is "delete", want wal`) {
		t.Fatalf("err = %v, want the WAL-mode error", err)
	}
	assertEmptyDir(t, cwd)
}

// TestOpenFeedbackServiceRejectsNonWAL is TestOpenSessionRejectsNonWAL for
// the feedback writer.
func TestOpenFeedbackServiceRejectsNonWAL(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	input := golemFileURI(filepath.Join(t.TempDir(), "x.db")) + "?nolock=1"
	cwd := t.TempDir()
	t.Chdir(cwd)
	svc, err := openFeedbackServiceAt(t.Context(), t.TempDir(), input, func(string) {})
	if err == nil {
		_, _ = svc.close()
		t.Fatal("open of a nolock database succeeded; want a WAL-mode error")
	}
	if !strings.Contains(err.Error(), `journal_mode is "delete", want wal`) {
		t.Fatalf("err = %v, want the WAL-mode error", err)
	}
	assertEmptyDir(t, cwd)
}

// TestOpenConfiguredFeedbackPreservesURIOptions: the Target the guard
// resolved goes to the writer as it is, so a URI option and go-llm's 1s
// default both reach every connection the writer opens.
func TestOpenConfiguredFeedbackPreservesURIOptions(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, tc := range []struct {
		name, query, wantError string
		busy                   time.Duration
	}{
		{"no locking", "nolock=1", `journal_mode is "delete", want wal`, 0},
		{"read only", "mode=ro", "readonly", 0},
		{"busy timeout", "_pragma=busy_timeout(37)", "", 37 * time.Millisecond},
		{"default busy timeout", "", "", time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "feedback.db")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			input := golemFileURI(path)
			if tc.query != "" {
				input += "?" + tc.query
			}
			// The opener's error is read here: the problem carries no error
			// text. The Target goes straight to the writer, never through a
			// helper that resolves again, which would hide a setting lost in
			// the handoff.
			var openErr error
			opener := func(ctx context.Context, root string, target sqlitedsn.Target, db string, warn func(string)) (*feedbackService, error) {
				svc, err := openFeedbackService(ctx, root, target, db, warn)
				openErr = err
				return svc, err
			}
			svc, issue := openConfiguredFeedback(t.Context(), true, t.TempDir(), input,
				func(string) string { return "" }, func(string) {}, opener)
			if svc != nil {
				t.Cleanup(func() { _, _ = svc.close() })
			}
			if tc.wantError != "" {
				// The notice names the resolved file and can direct the user to drop -feedback-db.
				want := storeIssue{feature: featureFeedback, cause: storeOpen, resource: resolvedDisk(t, input, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite}), explicit: true}
				if svc != nil || openErr == nil || !strings.Contains(openErr.Error(), tc.wantError) || issue != want {
					t.Fatalf("openConfiguredFeedback(%q): service=%v, open error %v, issue=%+v; want disabled with %q, %+v", input, svc != nil, openErr, issue, tc.wantError, want)
				}
				return
			}
			if svc == nil || issue != (storeIssue{}) {
				t.Fatalf("openConfiguredFeedback(%q): service=%v, issue=%+v, open error %v; want enabled", input, svc != nil, issue, openErr)
			}
			sqlitetest.AssertNewConnectionBusyTimeout(t, svc.writer, tc.busy)
		})
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("%s after the open: %v, %v; want it empty", dir, entries, err)
	}
}

// golemFileURI renders name as a file: URI for a fixture, built without the
// resolver under test: its bytes are escaped, so a temp path holding '#',
// '?', '%' or a space stays in the filename; ".." components stay as
// written; and a Windows drive path becomes file:/C:/... .
func golemFileURI(name string) string {
	p := filepath.ToSlash(name)
	if filepath.VolumeName(name) != "" {
		p = "/" + p
	}
	return "file:" + (&url.URL{Path: p}).EscapedPath()
}

// TestOpenSessionHardensTheFileSQLiteOpens: session transcripts are private;
// the 0600 promise covers the file SQLite opens for every input form (#648).
func TestOpenSessionHardensTheFileSQLiteOpens(t *testing.T) {
	sqlitetest.RunHardenedPaths(t, sqlitetest.HardenedPathsOptions{
		URI:      func(name string) string { return "file:" + name }, // RunHardenedPaths escapes its paths
		MemoryOK: true,
		Open: func(ctx context.Context, input string) (io.Closer, error) {
			s, _, err := openSession(ctx, input, "hardened")
			if err != nil {
				return nil, err
			}
			return s, nil
		},
	})
}

// TestOpenFeedbackServiceHardensTheFileSQLiteOpens: the feedback writer and
// its file-based weight reader must share the file SQLite opens; an input
// naming no file has nothing for the reader to open and is refused (#648).
// Each input goes through openConfiguredFeedback, the one resolution the
// writer opens, with the workspace in a temp dir of its own.
func TestOpenFeedbackServiceHardensTheFileSQLiteOpens(t *testing.T) {
	root := t.TempDir()
	sqlitetest.RunHardenedPaths(t, sqlitetest.HardenedPathsOptions{
		URI:      func(name string) string { return "file:" + name }, // RunHardenedPaths escapes its paths
		MemoryOK: false,
		Open: func(ctx context.Context, input string) (io.Closer, error) {
			var openErr error
			opener := func(ctx context.Context, root string, target sqlitedsn.Target, db string, warn func(string)) (*feedbackService, error) {
				svc, err := openFeedbackService(ctx, root, target, db, warn)
				openErr = err
				return svc, err
			}
			svc, issue := openConfiguredFeedback(ctx, true, root, input, func(string) string { return "" }, func(string) {}, opener)
			if svc == nil {
				return nil, fmt.Errorf("feedback refused: %+v (open error %v)", issue, openErr)
			}
			return closeFunc(func() error { _, err := svc.close(); return err }), nil
		},
	})
}

// TestFeedbackGuardChecksTheFileSQLiteOpens: -feedback-db must stay outside the
// workspace for the file SQLite opens, not for the raw input: a file: URI read
// relative to a working directory elsewhere, or a URI whose ".." follows a
// symlink into the workspace, is refused before the opener runs (#648).
func TestFeedbackGuardChecksTheFileSQLiteOpens(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(t *testing.T) string{
		"absolute URI inside": func(t *testing.T) string {
			return golemFileURI(filepath.Join(root, "x.db"))
		},
		"URI dotdot through a symlink into the workspace": func(t *testing.T) string {
			if runtime.GOOS == "windows" {
				t.Skip("Windows SQLite resolves .. lexically")
			}
			sqlitetest.Symlink(t, filepath.Join(root, "sub"), filepath.Join(outside, "link"))
			return golemFileURI(filepath.Join(outside, "link") + "/../x.db")
		},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			db := input(t)
			t.Chdir(outside)
			called := false
			opener := func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
				called = true
				return nil, nil
			}
			svc, issue := openConfiguredFeedback(t.Context(), true, root, db, func(string) string { return "" }, func(string) {}, opener)
			if called || svc != nil {
				t.Fatalf("openConfiguredFeedback(%q) reached the opener; want the workspace guard to refuse it", db)
			}
			if want := (storeIssue{feature: featureFeedback, cause: storeFlagInside}); issue != want {
				t.Fatalf("issue = %+v, want %+v: feedback refused by the workspace guard", issue, want)
			}
		})
	}
}

// physicalTempDir is t.TempDir() with symlinks resolved, as the resolver
// names files (macOS temp dirs sit under the /var link).
func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// dataHomeEnv is a getenv whose only variable is XDG_DATA_HOME=base.
func dataHomeEnv(base string) func(string) string {
	return func(k string) string {
		if k == "XDG_DATA_HOME" {
			return base
		}
		return ""
	}
}

// seedMarkerDB creates a SQLite database at path holding marker, so a test
// can tell which file a store opened.
func seedMarkerDB(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", golemFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker (v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatal(err)
	}
}

// TestFeedbackWriterOpensTheFileTheGuardChecked: openConfiguredFeedback
// resolves -feedback-db once, and the writer opens that Target (D14). The
// open seam moves the working directory, then calls the real writer: a
// writer that resolved the relative file: input again would open the decoy
// in the new directory, and the marker would say so.
func TestFeedbackWriterOpensTheFileTheGuardChecked(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	root, checked, moved := t.TempDir(), t.TempDir(), t.TempDir()
	seedMarkerDB(t, filepath.Join(checked, "feedback.db"), "checked")
	decoy := filepath.Join(moved, "feedback.db")
	seedMarkerDB(t, decoy, "decoy")
	before, err := os.ReadFile(decoy)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(checked)
	opener := func(ctx context.Context, root string, target sqlitedsn.Target, db string, warn func(string)) (*feedbackService, error) {
		t.Chdir(moved)
		return openFeedbackService(ctx, root, target, db, warn)
	}
	input := golemFileURI("feedback.db")
	svc, issue := openConfiguredFeedback(t.Context(), true, root, input, func(string) string { return "" }, func(string) {}, opener)
	if svc == nil {
		t.Fatalf("openConfiguredFeedback(%q): %+v; want the writer open", input, issue)
	}
	t.Cleanup(func() { _, _ = svc.close() })
	var marker string
	if err := svc.writer.QueryRowContext(t.Context(), "SELECT v FROM marker").Scan(&marker); err != nil || marker != "checked" {
		t.Fatalf("the writer opened the file marked %q (%v); want %q, the one the guard checked", marker, err, "checked")
	}
	after, err := os.ReadFile(decoy)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the decoy in the moved working directory changed (%v)", err)
	}
	if entries, err := os.ReadDir(moved); err != nil || len(entries) != 1 {
		t.Fatalf("the moved working directory holds %v (%v); want only the decoy", entries, err)
	}
}

// TestFeedbackRefusesBeforeTheWriter: inputs the guard refuses never reach
// the writer, each for its own reason. The working directory is the
// workspace, so the order shows: a workspace check run on the empty Disk of
// an input naming no file would call it inside the workspace instead.
func TestFeedbackRefusesBeforeTheWriter(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	opens := 0
	opener := func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
		opens++
		return nil, errors.New("the writer ran")
	}
	t.Run("explicit input naming no file", func(t *testing.T) {
		opens = 0
		root := physicalTempDir(t)
		t.Chdir(root)
		input := golemFileURI("n") + "?mode=memory"
		svc, issue := openConfiguredFeedback(t.Context(), true, root, input, dataHomeEnv(physicalTempDir(t)), func(string) {}, opener)
		if want := (storeIssue{feature: featureFeedback, cause: storeFlagUnusable, explicit: true}); svc != nil || opens != 0 || issue != want {
			t.Fatalf("openConfiguredFeedback(%q): service=%v, writer calls %d, issue %+v; want %+v before the writer", input, svc != nil, opens, issue, want)
		}
		assertEmptyDir(t, root)
	})
	t.Run("default path whose final component is a dangling symlink", func(t *testing.T) {
		opens = 0
		root, base, outside := physicalTempDir(t), physicalTempDir(t), physicalTempDir(t)
		getenv := dataHomeEnv(base)
		db, err := feedbackDBPath(getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(outside, "missing.db")
		sqlitetest.Symlink(t, missing, db)
		t.Chdir(root)
		svc, issue := openConfiguredFeedback(t.Context(), true, root, "", getenv, func(string) {}, opener)
		// The default path's own validation cannot resolve the link.
		want := storeIssue{feature: featureFeedback, cause: storeOpen, resource: db,
			detail: safeCause(&fs.PathError{Op: "lstat", Path: missing, Err: syscall.ENOENT})}
		if svc != nil || opens != 0 || issue != want {
			t.Fatalf("openConfiguredFeedback: service=%v, writer calls %d, issue %+v; want %+v before the writer", svc != nil, opens, issue, want)
		}
		assertEmptyDir(t, root)
		assertEmptyDir(t, outside)
		if entries, err := os.ReadDir(filepath.Dir(db)); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(db) {
			t.Fatalf("the default database folder holds %v (%v); want only the link", entries, err)
		}
		if got, err := os.Readlink(db); err != nil || got != missing {
			t.Fatalf("the link reads %q (%v); want %q, unchanged", got, err, missing)
		}
	})
}

// TestFeedbackDefaultPathChecksTheFileItOpens: the default path's own
// validation checks the path before it is resolved, so the workspace check
// runs again on the Disk the writer would open (D14). No fixed tree shows the
// difference: that validation resolves existing folders as SQLite's walk
// does. A data folder retargeted between the two does, so the resolver seam
// points golem/retrieval-feedback into the workspace for the one resolution
// only: the validation before it and the workspace check after it see the
// folder outside.
func TestFeedbackDefaultPathChecksTheFileItOpens(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows Disk keeps links in the name, so the resolution cannot reach the workspace through one")
	}
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	root, base, outside := physicalTempDir(t), physicalTempDir(t), physicalTempDir(t)
	getenv := dataHomeEnv(base)
	db, err := feedbackDBPath(getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Dir(db)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, outside, link)
	retarget := func(target string) {
		t.Helper()
		next := link + ".next"
		if err := os.Symlink(target, next); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(next, link); err != nil {
			t.Fatal(err)
		}
	}
	var resolved sqlitedsn.Target
	resolve := func(input string, opts sqlitedsn.Options) (sqlitedsn.Target, error) {
		retarget(root)
		target, err := sqlitedsn.ResolveTarget(input, opts)
		retarget(outside)
		resolved = target
		return target, err
	}
	writes := 0
	opener := func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
		writes++
		return nil, errors.New("the writer ran")
	}
	svc, issue := openConfiguredFeedbackWith(t.Context(), true, root, "", getenv, func(string) {}, opener, resolve)
	if want := filepath.Join(root, filepath.Base(db)); resolved.Disk != want {
		t.Fatalf("fixture: the resolution named %q, want %q in the workspace", resolved.Disk, want)
	}
	if want := (storeIssue{feature: featureFeedback, cause: storeFileInside, resource: db}); svc != nil || writes != 0 || issue != want {
		t.Fatalf("openConfiguredFeedback: service=%v, writer calls %d, issue %+v; want %+v before the writer", svc != nil, writes, issue, want)
	}
	assertEmptyDir(t, root)
	assertEmptyDir(t, outside)
	if got, err := os.Readlink(link); err != nil || got != outside {
		t.Fatalf("the data folder link reads %q (%v); want %q", got, err, outside)
	}
}

// TestChmodIndexDBFilesFollowsTheFileSQLiteOpens: when the index path is a
// symlink, SQLite opens the target and names its sidecars after it, so those
// are the files to secure (#648).
func TestChmodIndexDBFilesFollowsTheFileSQLiteOpens(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not portable on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "real.db")
	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "index.db")
	sqlitetest.Symlink(t, target, link)
	if err := chmodIndexDBFiles(link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s = %v, %v; want 0600", p, info, err)
		}
	}
}

// TestChmodIndexStoreDBFilesSecuresOpenedFile verifies that chmodIndexStoreDBFiles
// secures the resolved file SQLite actually opened via PRAGMA database_list
// without re-resolving the raw symlink path (#931).
func TestChmodIndexStoreDBFilesSecuresOpenedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not portable on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "real-index.db")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "index-link.db")
	sqlitetest.Symlink(t, target, link)

	store, err := rag.NewSQLiteStore(link)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if _, err := os.Stat(p); os.IsNotExist(err) {
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := chmodIndexStoreDBFiles(t.Context(), store, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{target, target + "-wal", target + "-shm"} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s = %v, %v; want 0600", p, info, err)
		}
	}
}

// TestOpenMemoryRuntimeKeysBesideTheFileSQLiteOpens: Golem's agent-memory keys
// follow a symlinked memories.db to its target, as OpenRecordStore's do (#648).
func TestOpenMemoryRuntimeKeysBesideTheFileSQLiteOpens(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	dbPath, err := memoryDBPath(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	targetDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDir, "memories.db")
	// An existing target, as a dotfile-managed link would have; the workspace
	// guard refuses a dangling link.
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sqlitetest.Symlink(t, target, dbPath)
	rt := openMemoryRuntime(t.Context(), getenv, "/some/workspace/root", false, true, nil)
	if rt.records == nil {
		t.Fatalf("agent memory not opened: %+v", rt.issues)
	}
	t.Cleanup(func() { _ = rt.db.Close() })
	if _, err := os.Stat(filepath.Join(target+".keys", "current.pem")); err != nil {
		t.Fatalf("signing key not beside the symlink's target: %v", err)
	}
	if _, err := os.Lstat(dbPath + ".keys"); !os.IsNotExist(err) {
		t.Fatalf("key directory created beside the link: %v", err)
	}
}
