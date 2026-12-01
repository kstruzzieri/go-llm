package memory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/signing"
)

// The tests in this file swap package seams (loadOrCreateRecordKey,
// secureRecordFiles), so none of them may call t.Parallel().

// keyHook records OnKeyCreated calls; concurrent opens share one.
type keyHook struct {
	mu  sync.Mutex
	ids []string
}

func (h *keyHook) record(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids = append(h.ids, id)
}

func (h *keyHook) calls() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ids)
}

func recordKeyDir(t *testing.T, path string) string {
	t.Helper()
	keyDir, err := DefaultRecordKeyDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return keyDir
}

// onDiskKeyID reads the key OpenRecordStore keeps beside path.
func onDiskKeyID(t *testing.T, path string) string {
	t.Helper()
	s, err := signing.LoadEd25519(filepath.Join(recordKeyDir(t, path), "current.pem"))
	if err != nil {
		t.Fatalf("load created key: %v", err)
	}
	return s.KeyID()
}

// withTrustedFile makes retained-verifier loading fail on every platform: a
// regular file where the trusted directory belongs.
func withTrustedFile(t *testing.T, path string) {
	t.Helper()
	keyDir := recordKeyDir(t, path)
	if err := os.MkdirAll(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keyDir, "trusted"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func swapRecordKeySeam(t *testing.T, fn func(string) (*signing.Ed25519Signer, bool, error)) (restore func()) {
	t.Helper()
	original := loadOrCreateRecordKey
	loadOrCreateRecordKey = fn
	restore = func() { loadOrCreateRecordKey = original }
	t.Cleanup(restore)
	return restore
}

func swapSecureSeam(t *testing.T, fn func(string) error) (restore func()) {
	t.Helper()
	original := secureRecordFiles
	secureRecordFiles = fn
	restore = func() { secureRecordFiles = original }
	t.Cleanup(restore)
	return restore
}

// openFunc opens a record store once and reports its CreatedKeyID.
type openFunc func(ctx context.Context, onKey func(string)) (string, error)

func openRuntime(path string) openFunc {
	return func(ctx context.Context, onKey func(string)) (string, error) {
		rt, err := OpenRecordStore(ctx, path, RecordStoreConfig{Writer: WriterMCP, OnKeyCreated: onKey})
		if err != nil {
			return "", err
		}
		defer func() { _ = rt.Close() }()
		return rt.Store().CreatedKeyID(), nil
	}
}

// legacyInvalidKindDB holds one legacy row whose kind fails validation.
func legacyInvalidKindDB(t *testing.T, path string) openFunc {
	t.Helper()
	db := legacyRecordDB(t, path, 1)
	if _, err := db.Exec(`UPDATE memory_records SET kind = 'unsupported'`); err != nil {
		t.Fatal(err)
	}
	keyDir := recordKeyDir(t, path)
	return func(ctx context.Context, onKey func(string)) (string, error) {
		s, err := NewMemoryRecordStore(ctx, db, RecordStoreConfig{KeyDir: keyDir, Writer: WriterDirect, OnKeyCreated: onKey})
		if err != nil {
			return "", err
		}
		return s.CreatedKeyID(), nil
	}
}

func noRestore() {}

// Every open that publishes current.pem and then fails announces the key
// exactly once; the next open names it in ErrIncompleteInitialization and
// announces nothing.
func TestRecordCreatedKeyReportedWhenOpenFails(t *testing.T) {
	cases := []struct {
		name string
		// prepare installs fixtures and seams; restore undoes the seams
		// before the reopen.
		prepare        func(t *testing.T, path string) (open openFunc, restore func())
		cancelInHook   bool
		want           string
		wantIs         error
		reopenSucceeds bool
	}{
		{
			name: "key durability",
			prepare: func(t *testing.T, path string) (openFunc, func()) {
				restore := swapRecordKeySeam(t, func(p string) (*signing.Ed25519Signer, bool, error) {
					s, created, err := signing.LoadOrCreateEd25519(p)
					if err != nil || !created {
						return s, created, err
					}
					return nil, true, &signing.PublishedKeyError{KeyID: s.KeyID(), Err: fmt.Errorf("%w: synthetic", signing.ErrKeyFileDurability)}
				})
				return openRuntime(path), restore
			},
			want:   "memory: load signing identity: signing: key storage directory durability is uncertain: synthetic",
			wantIs: signing.ErrKeyFileDurability,
		},
		{
			name: "retained verifiers",
			prepare: func(t *testing.T, path string) (openFunc, func()) {
				withTrustedFile(t, path)
				return openRuntime(path), noRestore
			},
			want:   "signing: key directory is not an owner-only real directory",
			wantIs: signing.ErrInsecureKeyDirectory,
		},
		{
			// The hook cancels the context, so the configuration challenge
			// fails: the key is announced before the challenge and import run.
			name: "hook runs before challenge and import",
			prepare: func(t *testing.T, path string) (openFunc, func()) {
				return legacyInvalidKindDB(t, path), noRestore
			},
			cancelInHook: true,
			want:         "memory: signing configuration: context canceled",
			wantIs:       context.Canceled,
		},
		{
			name: "legacy import",
			prepare: func(t *testing.T, path string) (openFunc, func()) {
				return legacyInvalidKindDB(t, path), noRestore
			},
			want:   "memory: invalid legacy record: memory: invalid kind",
			wantIs: ErrBadKind,
		},
		{
			// Initialization committed before the files failed to re-secure,
			// so the next open succeeds and uses the announced key.
			name: "secure files",
			prepare: func(t *testing.T, path string) (openFunc, func()) {
				restore := swapSecureSeam(t, func(string) error { return errors.New("memory: chmod synthetic") })
				return openRuntime(path), restore
			},
			want:           "memory: chmod synthetic",
			reopenSucceeds: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "records.db")
			open, restore := tc.prepare(t, path)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var hook keyHook
			_, err := open(ctx, func(id string) {
				hook.record(id)
				if tc.cancelInHook {
					cancel()
				}
			})
			restore()

			if err == nil || err.Error() != tc.want {
				t.Fatalf("open error = %v, want %q", err, tc.want)
			}
			if tc.wantIs != nil && !errors.Is(err, tc.wantIs) {
				t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantIs)
			}
			kid := onDiskKeyID(t, path)
			if got := hook.calls(); len(got) != 1 || got[0] != kid {
				t.Fatalf("OnKeyCreated calls = %q, want exactly [%s]", got, kid)
			}

			var again keyHook
			created, err := open(context.Background(), again.record)
			if got := again.calls(); len(got) != 0 {
				t.Fatalf("reopen announced %q, want nothing", got)
			}
			if tc.reopenSucceeds {
				if err != nil || created != "" {
					t.Fatalf("reopen = created %q, err %v; want ordinary reopen", created, err)
				}
				return
			}
			want := ErrIncompleteInitialization.Error() + " (key " + kid + ")"
			if !errors.Is(err, ErrIncompleteInitialization) || err.Error() != want {
				t.Fatalf("reopen error = %v, want %q", err, want)
			}
		})
	}
}

// Failed opens that created no key announce nothing.
func TestRecordFailedOpenWithoutCreationNotReported(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, path string) openFunc
		wantIs  error
		// wantText, when set, is the exact error text.
		wantText func(t *testing.T, path string) string
	}{
		{
			name: "existing unmarked key",
			prepare: func(t *testing.T, path string) openFunc {
				if _, _, err := signing.LoadOrCreateEd25519(filepath.Join(recordKeyDir(t, path), "current.pem")); err != nil {
					t.Fatal(err)
				}
				return openRuntime(path)
			},
			wantIs: ErrIncompleteInitialization,
			wantText: func(t *testing.T, path string) string {
				return ErrIncompleteInitialization.Error() + " (key " + onDiskKeyID(t, path) + ")"
			},
		},
		{
			name: "initialized reopen",
			prepare: func(t *testing.T, path string) openFunc {
				if _, err := openRuntime(path)(context.Background(), nil); err != nil {
					t.Fatal(err)
				}
				withTrustedFile(t, path)
				return openRuntime(path)
			},
			wantIs: signing.ErrInsecureKeyDirectory,
		},
		{
			name: "durability error without creation",
			prepare: func(t *testing.T, path string) openFunc {
				swapRecordKeySeam(t, func(string) (*signing.Ed25519Signer, bool, error) {
					return nil, false, &signing.PublishedKeyError{KeyID: strings.Repeat("a", 64), Err: signing.ErrKeyFileDurability}
				})
				return openRuntime(path)
			},
			wantIs: signing.ErrKeyFileDurability,
		},
		{
			name: "creation without a published key ID",
			prepare: func(t *testing.T, path string) openFunc {
				swapRecordKeySeam(t, func(string) (*signing.Ed25519Signer, bool, error) {
					return nil, true, signing.ErrKeyFileDurability
				})
				return openRuntime(path)
			},
			wantIs: signing.ErrKeyFileDurability,
		},
		{
			name: "injected credentials",
			prepare: func(t *testing.T, path string) openFunc {
				db := legacyRecordDB(t, path, 1)
				if _, err := db.Exec(`UPDATE memory_records SET kind = 'unsupported'`); err != nil {
					t.Fatal(err)
				}
				config := recordTestConfig(t)
				return func(ctx context.Context, onKey func(string)) (string, error) {
					config.OnKeyCreated = onKey
					_, err := NewMemoryRecordStore(ctx, db, config)
					return "", err
				}
			},
			wantIs: ErrBadKind,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "records.db")
			open := tc.prepare(t, path)
			var hook keyHook
			_, err := open(context.Background(), hook.record)
			if !errors.Is(err, tc.wantIs) {
				t.Fatalf("open error = %v, want %v", err, tc.wantIs)
			}
			if tc.wantText != nil {
				if want := tc.wantText(t, path); err.Error() != want {
					t.Fatalf("open error = %q, want %q", err.Error(), want)
				}
			}
			if got := hook.calls(); len(got) != 0 {
				t.Fatalf("OnKeyCreated calls = %q, want none", got)
			}
		})
	}
}

// Concurrent first opens that all fail: only the one whose hard link
// published the key announces it; the rest name it in their refusal.
func TestRecordCreatedKeyReportedOnceAcrossConcurrentOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.db")
	withTrustedFile(t, path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var hook keyHook
	start := make(chan struct{})
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			<-start
			_, errs[i] = openRuntime(path)(ctx, hook.record)
		})
	}
	close(start)
	wg.Wait()

	kid := onDiskKeyID(t, path)
	if got := hook.calls(); len(got) != 1 || got[0] != kid {
		t.Fatalf("OnKeyCreated calls = %q, want exactly [%s]", got, kid)
	}
	wantIncomplete := ErrIncompleteInitialization.Error() + " (key " + kid + ")"
	var creators, refused int
	for _, err := range errs {
		switch {
		case errors.Is(err, signing.ErrInsecureKeyDirectory):
			creators++
		case errors.Is(err, ErrIncompleteInitialization) && err.Error() == wantIncomplete:
			refused++
		default:
			t.Errorf("unexpected open result: %v", err)
		}
	}
	if creators != 1 || refused != 3 {
		t.Fatalf("creators %d, refused %d; want 1 and 3", creators, refused)
	}
}

// sqlOpeners counts live *sql.DB handles by their connection-opener
// goroutine, which exits only when the handle is closed.
func sqlOpeners() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "database/sql.(*DB).connectionOpener")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// A panic in OnKeyCreated propagates, but OpenRecordStore still closes and
// re-secures the database it opened, and the rolled-back claim leaves the key
// named by the next open.
func TestRecordOpenClosesDatabaseWhenKeyCallbackPanics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.db")
	before := sqlOpeners()
	var chmodErr error
	func() {
		defer func() {
			if r := recover(); r != "host callback bug" {
				t.Fatalf("OnKeyCreated panic = %v, want %q", r, "host callback bug")
			}
		}()
		_, _ = OpenRecordStore(context.Background(), path, RecordStoreConfig{
			Writer: WriterMCP,
			OnKeyCreated: func(string) {
				if runtime.GOOS != "windows" {
					chmodErr = os.Chmod(path, 0o644)
				}
				panic("host callback bug")
			},
		})
	}()
	if chmodErr != nil {
		t.Fatalf("loosen db mode before panic: %v", chmodErr)
	}
	for deadline := time.Now().Add(3 * time.Second); sqlOpeners() > before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("database handle still open after the panic: %d opener goroutines, want %d", sqlOpeners(), before)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat db after panic: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("db perm after panic = %04o, want 0600", perm)
		}
	}
	_, err := openRuntime(path)(context.Background(), nil)
	if want := ErrIncompleteInitialization.Error() + " (key " + onDiskKeyID(t, path) + ")"; err == nil || err.Error() != want {
		t.Fatalf("reopen error = %v, want %q", err, want)
	}
}
