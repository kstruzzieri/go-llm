package rag

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

func TestNewSQLiteStoreConcurrentFirstOpens(t *testing.T) {
	sqlitetest.RunConcurrentFirstOpens(t, 4, 5, func(_ context.Context, path string) (io.Closer, error) {
		s, err := NewSQLiteStore(path)
		if err != nil {
			return nil, err
		}
		return s, nil
	})
}

// A connection that cannot use WAL must fail the open, not run the store with
// a rollback journal: nolock=1 turns locking off, and SQLite then reports
// journal mode "delete".
func TestNewSQLiteStoreRejectsNonWAL(t *testing.T) {
	store, err := NewSQLiteStore(fileURI(t, filepath.Join(t.TempDir(), "rag.db"), "nolock=1"))
	if err == nil {
		_ = store.Close()
		t.Fatal("open of a nolock database succeeded; want a WAL-mode error")
	}
	if !strings.Contains(err.Error(), `journal_mode is "delete", want wal`) {
		t.Fatalf("err = %v, want the WAL-mode error", err)
	}
}

// A relative read-only path used to render as file://<name>, which SQLite
// rejects as a URI authority.
func TestOpenSQLiteStoreReadOnlyRelativePath(t *testing.T) {
	dir := t.TempDir()
	seed, err := NewSQLiteStore(filepath.Join(dir, "ro.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	store, err := OpenSQLiteStoreReadOnly("ro.db")
	if err != nil {
		t.Fatalf("OpenSQLiteStoreReadOnly(relative) error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// A caller's cache=shared would join the btree of an earlier read-write opener
// in the same process and ignore mode=ro, making the snapshot writable.
func TestOpenSQLiteStoreReadOnlyIgnoresSharedCache(t *testing.T) {
	uri := fileURI(t, filepath.Join(t.TempDir(), "shared.db"), "cache=shared")
	rw, err := NewSQLiteStore(uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rw.Close() })
	ro, err := OpenSQLiteStoreReadOnly(uri)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	if _, err := ro.db.Exec("CREATE TABLE ro_write_probe (x)"); err == nil {
		t.Fatal("CREATE TABLE through the read-only store succeeded; want a read-only error")
	}
}

// Hold the migrated connection while Stats tries to read the same store.
func TestSQLiteStoreMemoryURIPool(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, open := range []struct {
		name string
		fn   func(string) (*SQLiteStore, error)
	}{
		{"ordinary", NewSQLiteStore},
		{"creatingDir", NewSQLiteStoreCreatingDir},
	} {
		for _, tc := range []struct {
			uri    string
			pooled bool
		}{
			{"", false},
			{":memory:", false},
			{"file::memory:", false},
			{"file:named?mode=memory", false},
			{"file:named?mode=memory&cache=shared&cache=private", false},
			{"file:?mode=memory&cache=shared", false},
			{"file::memory:?cache=shared", true},
			{"file:named?mode=memory&cache=private&%63ache=sha%72ed", true},
			{filepath.Join(t.TempDir(), "store.db"), true},
		} {
			t.Run(open.name+"/"+tc.uri, func(t *testing.T) {
				store, err := open.fn(tc.uri)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = store.Close() })
				conn, err := store.db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				if tc.pooled {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					if _, err := store.Stats(ctx); err != nil {
						t.Fatalf("Stats on a second connection: %v", err)
					}
					return
				}
				ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				defer cancel()
				if _, err := store.Stats(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Stats while the private connection is held = %v, want deadline exceeded", err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := store.Stats(t.Context()); err != nil {
					t.Fatalf("Stats after releasing the connection: %v", err)
				}
			})
		}
	}
}
