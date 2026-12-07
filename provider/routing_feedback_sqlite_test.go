package provider

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// newSQLiteFeedbackStoreForTest opens an isolated in-memory DB pinned
// to one connection so the pool doesn't observe an empty DB on a second
// connection, then constructs the store via the caller-owned-*sql.DB path.
func newSQLiteFeedbackStoreForTest(t *testing.T, cfg SQLiteFeedbackStoreConfig) *SQLiteFeedbackStore {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	store, err := NewSQLiteFeedbackStore(context.Background(), db, cfg)
	if err != nil {
		t.Fatalf("NewSQLiteFeedbackStore: %v", err)
	}
	return store
}

// runRoutingFeedbackStoreContract is the parity test runner: PR3 keeps
// MemoryStore and SQLiteFeedbackStore behavior in lockstep by running
// every contract case against both implementations.
func runRoutingFeedbackStoreContract(t *testing.T, name string, factory func(t *testing.T) RoutingFeedbackStore) {
	t.Helper()
	t.Run(name+"/GetEmptyIsNeutral", func(t *testing.T) {
		store := factory(t)
		got, err := store.Get(context.Background(), FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"})
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.SampleCount != 0 || got.ScoredCount != 0 {
			t.Errorf("empty store returned %+v, want zero counts", got)
		}
		if got.Score != DefaultNeutralScore {
			t.Errorf("empty store score = %v, want %v", got.Score, DefaultNeutralScore)
		}
	})
	t.Run(name+"/RecordRejectsInvalidKey", func(t *testing.T) {
		store := factory(t)
		err := store.Record(context.Background(), FeedbackKey{Model: "m"}, FeedbackSignal{Kind: RoutingSignalSuccess})
		if !errors.Is(err, ErrInvalidFeedbackKey) {
			t.Errorf("Record err = %v, want ErrInvalidFeedbackKey", err)
		}
	})
	t.Run(name+"/RecordSuccessIncrementsScore", func(t *testing.T) {
		store := factory(t)
		k := FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"}
		if err := store.Record(context.Background(), k, FeedbackSignal{Kind: RoutingSignalSuccess, At: time.Now()}); err != nil {
			t.Fatalf("Record: %v", err)
		}
		agg, err := store.Get(context.Background(), k)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if agg.SampleCount != 1 || agg.ScoredCount != 1 {
			t.Errorf("counts = (%d,%d), want (1,1)", agg.SampleCount, agg.ScoredCount)
		}
		if agg.Score <= DefaultNeutralScore {
			t.Errorf("Score = %v, want > %v", agg.Score, DefaultNeutralScore)
		}
	})
	t.Run(name+"/RecordBatchAtomicValidationFailureRollsBack", func(t *testing.T) {
		store := factory(t)
		k := FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"}
		items := []FeedbackItem{
			{Key: k, Signal: FeedbackSignal{Kind: RoutingSignalSuccess, At: time.Now()}},
			{Key: FeedbackKey{}, Signal: FeedbackSignal{Kind: RoutingSignalSuccess}}, // invalid
		}
		err := store.RecordBatch(context.Background(), items)
		if !errors.Is(err, ErrInvalidFeedbackKey) {
			t.Fatalf("RecordBatch err = %v, want ErrInvalidFeedbackKey", err)
		}
		agg, _ := store.Get(context.Background(), k)
		if agg.SampleCount != 0 {
			t.Errorf("partial application: SampleCount = %d, want 0 (full rollback)", agg.SampleCount)
		}
	})
	t.Run(name+"/RetentionFIFOSameTimestamp", func(t *testing.T) {
		store := factory(t)
		k := FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"}
		now := time.Now()
		items := make([]FeedbackItem, 5)
		for i := range items {
			items[i] = FeedbackItem{Key: k, Signal: FeedbackSignal{Kind: RoutingSignalSuccess, At: now}}
		}
		if err := store.RecordBatch(context.Background(), items); err != nil {
			t.Fatalf("RecordBatch: %v", err)
		}
		agg, err := store.Get(context.Background(), k)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if agg.SampleCount != 3 {
			t.Errorf("retention SampleCount = %d, want 3 (cap honored even on same timestamp)", agg.SampleCount)
		}
	})
	t.Run(name+"/RetentionFIFOBackdatedInsert", func(t *testing.T) {
		store := factory(t)
		k := FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"}
		positive := 1.0
		negative := -1.0
		base := time.Unix(100, 0)
		for i := 0; i < 3; i++ {
			if err := store.Record(context.Background(), k, FeedbackSignal{
				Kind:     RoutingSignalSuccess,
				Strength: &positive,
				At:       base.Add(time.Duration(i) * time.Second),
			}); err != nil {
				t.Fatalf("Record positive %d: %v", i, err)
			}
		}
		if err := store.Record(context.Background(), k, FeedbackSignal{
			Kind:     RoutingSignalSuccess,
			Strength: &negative,
			At:       base.Add(-time.Hour),
		}); err != nil {
			t.Fatalf("Record backdated: %v", err)
		}
		agg, err := store.Get(context.Background(), k)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if agg.SampleCount != 3 {
			t.Errorf("SampleCount = %d, want 3 after retention", agg.SampleCount)
		}
		want := 0.5 + 0.5*(1.0/3.0)
		if abs(agg.Score-want) > 1e-9 {
			t.Errorf("Score = %v, want %v (newest inserted backdated signal retained)", agg.Score, want)
		}
	})
}

func TestMemoryStoreContract(t *testing.T) {
	runRoutingFeedbackStoreContract(t, "MemoryStore", func(t *testing.T) RoutingFeedbackStore {
		store, err := NewMemoryStore(MemoryStoreConfig{MaxRetainedSamples: 3})
		if err != nil {
			t.Fatalf("NewMemoryStore: %v", err)
		}
		return store
	})
}

func TestSQLiteFeedbackStoreContract(t *testing.T) {
	runRoutingFeedbackStoreContract(t, "SQLiteFeedbackStore", func(t *testing.T) RoutingFeedbackStore {
		return newSQLiteFeedbackStoreForTest(t, SQLiteFeedbackStoreConfig{MaxRetainedSamples: 3})
	})
}

func TestSQLiteFeedbackStoreConcurrentRecord(t *testing.T) {
	store := newSQLiteFeedbackStoreForTest(t, SQLiteFeedbackStoreConfig{MaxRetainedSamples: 0 /* default 1000 */})
	k := FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"}

	const goroutines = 16
	const perGoroutine = 32
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if err := store.Record(context.Background(), k, FeedbackSignal{Kind: RoutingSignalSuccess, At: time.Now()}); err != nil {
					t.Errorf("Record: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	agg, err := store.Get(context.Background(), k)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if agg.SampleCount != goroutines*perGoroutine {
		t.Errorf("SampleCount = %d, want %d (concurrent Record lost writes)", agg.SampleCount, goroutines*perGoroutine)
	}
}

func TestNewSQLiteFeedbackStoreNilDB(t *testing.T) {
	_, err := NewSQLiteFeedbackStore(context.Background(), nil, SQLiteFeedbackStoreConfig{})
	if err == nil {
		t.Errorf("NewSQLiteFeedbackStore(nil) should error, got nil")
	}
}

func TestOpenSQLiteFeedbackStoreEmptyPath(t *testing.T) {
	_, err := OpenSQLiteFeedbackStore(context.Background(), "", SQLiteFeedbackStoreConfig{})
	if err == nil {
		t.Errorf("OpenSQLiteFeedbackStore(\"\") should error, got nil")
	}
}

func TestNewSQLiteFeedbackStoreRejectsInvalidNeutralScore(t *testing.T) {
	cases := []float64{-0.01, 1.01, -1.0, 2.0, math.NaN(), math.Inf(1), math.Inf(-1)}
	for _, n := range cases {
		t.Run("", func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			_, err = NewSQLiteFeedbackStore(context.Background(), db, SQLiteFeedbackStoreConfig{NeutralScore: n})
			if err == nil {
				t.Fatalf("NewSQLiteFeedbackStore(NeutralScore=%v) returned nil error", n)
			}
		})
	}
}

func TestOpenSQLiteFeedbackStoreInMemory(t *testing.T) {
	store, err := OpenSQLiteFeedbackStore(context.Background(), ":memory:", SQLiteFeedbackStoreConfig{})
	if err != nil {
		t.Fatalf("OpenSQLiteFeedbackStore(:memory:): %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Record(context.Background(), FeedbackKey{Provider: "p", Model: "m", UseCase: "chat"},
		FeedbackSignal{Kind: RoutingSignalSuccess, At: time.Now()}); err != nil {
		t.Errorf("Record after Open: %v", err)
	}
}

// A connection that cannot use WAL must fail the open, not run the store with
// a rollback journal: nolock=1 turns locking off, and SQLite then reports
// journal mode "delete".
func TestOpenSQLiteFeedbackStoreRejectsNonWAL(t *testing.T) {
	path := filepath.ToSlash(filepath.Join(t.TempDir(), "feedback.db"))
	store, err := OpenSQLiteFeedbackStore(t.Context(), sqlitetest.FileURI(t, path, "nolock=1"), SQLiteFeedbackStoreConfig{})
	if err == nil {
		_ = store.Close()
		t.Fatal("open of a nolock database succeeded; want a WAL-mode error")
	}
	if !strings.Contains(err.Error(), `journal_mode is "delete", want wal`) {
		t.Fatalf("err = %v, want the WAL-mode error", err)
	}
}

// TestOpenSQLiteFeedbackStoreWaitsForLockedWALFile pins busy_timeout on every
// connection the opener creates: the journal_mode PRAGMA on its first
// connection waits behind a held database lock, and a replacement connection
// keeps the timeout.
func TestOpenSQLiteFeedbackStoreWaitsForLockedWALFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "feedback.db")
	seed, err := OpenSQLiteFeedbackStore(t.Context(), path, SQLiteFeedbackStoreConfig{})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close seed: %v", err)
	}
	sqlitetest.LockFileFor(t, path, 200*time.Millisecond)
	store, err := OpenSQLiteFeedbackStore(t.Context(), path, SQLiteFeedbackStoreConfig{})
	if err != nil {
		t.Fatalf("open behind a held database lock: %v", err)
	}
	sqlitetest.AssertNewConnectionBusyTimeout(t, store.db, 5*time.Second)
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// A file: URI fragment is refused before modernc opens, and so creates, the
// file (#680).
func TestOpenSQLiteFeedbackStoreRejectsURIFragment(t *testing.T) {
	dir := t.TempDir()
	u, err := sqlitedsn.FileURL(filepath.Join(dir, "f.db"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLiteFeedbackStore(context.Background(), u.String()+"#frag", SQLiteFeedbackStoreConfig{})
	if err == nil {
		_ = store.Close()
		t.Fatal("OpenSQLiteFeedbackStore accepted a URI fragment")
	}
	if !strings.Contains(err.Error(), "has a fragment") {
		t.Errorf("OpenSQLiteFeedbackStore error = %v, want a \"has a fragment\" error", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("refused open left %d entries in %s, first %q", len(entries), dir, entries[0].Name())
	}
}
