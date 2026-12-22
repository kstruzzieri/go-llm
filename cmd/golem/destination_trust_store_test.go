package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/provider"
)

func testTOFUStore(t *testing.T) (*destinationTrustStore, string, string) {
	t.Helper()
	dataBase := t.TempDir()
	workspace := t.TempDir()
	store, err := newDestinationTrustStore(testGetenv(dataBase), workspace)
	if err != nil {
		t.Fatalf("newDestinationTrustStore: %v", err)
	}
	return store, dataBase, workspace
}

func testTOFURecord(t *testing.T, prov, rawURL, apiFormat string, id remoteGrantIdentity, origin destinationTrustOrigin, purposes []string, now time.Time) destinationTrustRecord {
	t.Helper()
	d, err := provider.NewDestination(prov, rawURL)
	if err != nil {
		t.Fatalf("NewDestination(%q, %q): %v", prov, rawURL, err)
	}
	rec, err := buildDestinationTrustRecord(d, id, origin, purposes, now)
	if err != nil {
		t.Fatalf("buildDestinationTrustRecord: %v", err)
	}
	return rec
}

func TestDestinationTrustStoreMissingDoesNotCreateFiles(t *testing.T) {
	store, dataBase, _ := testTOFUStore(t)
	ctx := context.Background()

	recs, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List missing: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("List missing = %v, want empty", recs)
	}
	if _, found, err := store.Revoke(ctx, strings.Repeat("a", 16)); err != nil || found {
		t.Fatalf("Revoke missing = (%v, %v), want (false, nil)", found, err)
	}
	if count, cleared, err := store.Clear(ctx); err != nil || cleared || count != 0 {
		t.Fatalf("Clear missing = (%d, %v, %v), want (0, false, nil)", count, cleared, err)
	}
	if _, err := os.Stat(filepath.Join(dataBase, "golem")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing read/revoke/clear created golem dir: err=%v", err)
	}

	// Even when golem/ already exists (e.g. sessions.db), Revoke/Clear when
	// destination-trust.json is absent must NOT create destination-trust.lock.
	golemDir := filepath.Join(dataBase, "golem")
	if err := os.MkdirAll(golemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Revoke(ctx, strings.Repeat("b", 16)); err != nil || found {
		t.Fatalf("Revoke with existing golem dir = (%v, %v), want (false, nil)", found, err)
	}
	if count, cleared, err := store.Clear(ctx); err != nil || cleared || count != 0 {
		t.Fatalf("Clear with existing golem dir = (%d, %v, %v), want (0, false, nil)", count, cleared, err)
	}
	if _, err := os.Stat(filepath.Join(golemDir, destTrustLockName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-op Revoke/Clear created lock file: err=%v", err)
	}
}

func TestDestinationTrustStoreRoundTripUpsertRevokeClear(t *testing.T) {
	store, dataBase, _ := testTOFUStore(t)
	ctx := context.Background()
	t1 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	now := t1
	store.clock = func() time.Time { return now }

	envID := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "OPENAI_API_KEY"}
	keylessID := remoteGrantIdentity{apiFormat: "ollama", keyKind: "none"}
	profOrigin := destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"}
	userOrigin := destinationTrustOrigin{Kind: "user-config"}

	rec1 := testTOFURecord(t, "openai", "https://api.openai.com:443/", "openai-compat", envID, profOrigin, []string{"agent"}, t1)
	rec2 := testTOFURecord(t, "remote-ollama", "https://ollama.example.com", "ollama", keylessID, userOrigin, []string{"agent", "summarize"}, t1)

	if err := store.Remember(ctx, rec1, rec2); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	// Verify private modes on Unix.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(filepath.Join(dataBase, "golem"))
		if err != nil {
			t.Fatalf("stat golem dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("golem dir mode = %04o, want 0700", dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(filepath.Join(dataBase, "golem", destTrustFileName))
		if err != nil {
			t.Fatalf("stat trust file: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("trust file mode = %04o, want 0600", fileInfo.Mode().Perm())
		}
	}

	got, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len(List) = %d, want 2", len(got))
	}
	// Verify every persisted field round-trips intact.
	byID := map[string]destinationTrustRecord{}
	for _, r := range got {
		byID[r.ID] = r
	}
	got1, ok := byID[rec1.ID]
	if !ok {
		t.Fatalf("rec1 missing after round-trip: %+v", got)
	}
	if got1.SchemeVersion != provider.DestinationSchemeVersion ||
		got1.Provider != "openai" ||
		got1.BaseURL != "https://api.openai.com" ||
		got1.APIFormat != "openai-compat" ||
		got1.CredentialKind != "env_ref" ||
		!slices.Equal(got1.APIKeyRefNames, []string{"OPENAI_API_KEY"}) ||
		got1.OriginKind != "profile" ||
		got1.OriginID != "curated/cloud" ||
		!slices.Equal(got1.Purposes, []string{"agent"}) ||
		got1.CreatedAt != t1.Format(time.RFC3339) ||
		got1.UpdatedAt != t1.Format(time.RFC3339) {
		t.Fatalf("rec1 mismatch after round-trip: %+v", got1)
	}

	// Upsert same binding with an added purpose unions purposes and preserves CreatedAt.
	now = t2
	rec1Wide := testTOFURecord(t, "openai", "https://api.openai.com", "openai-compat", envID, profOrigin, []string{"embedding"}, t2)
	if rec1Wide.ID != rec1.ID {
		t.Fatalf("same binding produced different IDs: %s vs %s", rec1Wide.ID, rec1.ID)
	}
	if err := store.Remember(ctx, rec1Wide); err != nil {
		t.Fatalf("Remember upsert: %v", err)
	}
	got, err = store.List(ctx)
	if err != nil {
		t.Fatalf("List after upsert: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("upsert created duplicate record: len=%d", len(got))
	}
	for _, r := range got {
		if r.ID == rec1.ID {
			if !slices.Equal(r.Purposes, []string{"agent", "embedding"}) {
				t.Fatalf("merged purposes = %v, want [agent embedding]", r.Purposes)
			}
			if r.CreatedAt != t1.Format(time.RFC3339) || r.UpdatedAt != t2.Format(time.RFC3339) {
				t.Fatalf("timestamps = (%s, %s), want (%s, %s)", r.CreatedAt, r.UpdatedAt, t1.Format(time.RFC3339), t2.Format(time.RFC3339))
			}
		}
	}

	// Revoke one record.
	removed, found, err := store.Revoke(ctx, rec1.ID)
	if err != nil || !found || removed.ID != rec1.ID {
		t.Fatalf("Revoke(%s) = (%+v, %v, %v)", rec1.ID, removed, found, err)
	}
	got, err = store.List(ctx)
	if err != nil || len(got) != 1 || got[0].ID != rec2.ID {
		t.Fatalf("List after revoke = (%+v, %v)", got, err)
	}

	// Clear remaining record.
	count, cleared, err := store.Clear(ctx)
	if err != nil || !cleared || count != 1 {
		t.Fatalf("Clear = (%d, %v, %v), want (1, true, nil)", count, cleared, err)
	}
	got, err = store.List(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("List after clear = (%+v, %v), want empty", got, err)
	}
}

func TestDestinationTrustRecordMatchingDimensions(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	baseID := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "KEY_A\x00KEY_B"}
	baseOrigin := destinationTrustOrigin{Kind: "profile", ID: "user/work"}
	rec := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", baseID, baseOrigin, []string{"agent", "summarize"}, now)
	dest := admDest(t, "cloud", "https://api.example.com")

	if !rec.matches(dest, baseID, baseOrigin, []string{"agent"}) {
		t.Fatal("subset purpose did not match")
	}
	if !rec.matches(dest, baseID, baseOrigin, []string{"agent", "summarize"}) {
		t.Fatal("exact purposes did not match")
	}

	tests := []struct {
		name     string
		rec      destinationTrustRecord
		dest     provider.Destination
		id       remoteGrantIdentity
		origin   destinationTrustOrigin
		purposes []string
	}{
		{
			name:     "new data-bearing purpose (embeddings)",
			rec:      rec,
			dest:     dest,
			id:       baseID,
			origin:   baseOrigin,
			purposes: []string{"agent", "embedding"},
		},
		{
			name:     "different provider key",
			rec:      rec,
			dest:     admDest(t, "other", "https://api.example.com"),
			id:       baseID,
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "different base_url",
			rec:      rec,
			dest:     admDest(t, "cloud", "https://other.example.com"),
			id:       baseID,
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "different api_format",
			rec:      rec,
			dest:     dest,
			id:       remoteGrantIdentity{apiFormat: "ollama", keyKind: "env_ref", envRefKey: "KEY_A\x00KEY_B"},
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "different env ref order",
			rec:      rec,
			dest:     dest,
			id:       remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "KEY_B\x00KEY_A"},
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "keyless vs env_ref",
			rec:      rec,
			dest:     dest,
			id:       remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"},
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "different profile id",
			rec:      rec,
			dest:     dest,
			id:       baseID,
			origin:   destinationTrustOrigin{Kind: "profile", ID: "user/other"},
			purposes: []string{"agent"},
		},
		{
			name:     "profile vs user-config origin",
			rec:      rec,
			dest:     dest,
			id:       baseID,
			origin:   destinationTrustOrigin{Kind: "user-config"},
			purposes: []string{"agent"},
		},
		{
			name:     "stale scheme version",
			rec:      func() destinationTrustRecord { r := rec.clone(); r.SchemeVersion = "destination/v0"; return r }(),
			dest:     dest,
			id:       baseID,
			origin:   baseOrigin,
			purposes: []string{"agent"},
		},
		{
			name:     "empty required purposes",
			rec:      rec,
			dest:     dest,
			id:       baseID,
			origin:   baseOrigin,
			purposes: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.rec.matches(tc.dest, tc.id, tc.origin, tc.purposes) {
				t.Fatalf("expected mismatch for %s", tc.name)
			}
		})
	}
}

func TestDestinationTrustStoreHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("workspace containment refusal", func(t *testing.T) {
		ws := t.TempDir()
		inside := filepath.Join(ws, "data")
		_, err := newDestinationTrustStore(testGetenv(inside), ws)
		if !errors.Is(err, errDestTrustUnsafe) || !errors.Is(err, pathguard.ErrInsideRoot) {
			t.Fatalf("err = %v, want errDestTrustUnsafe + pathguard.ErrInsideRoot", err)
		}
		if line := describeFailure(err).line("fallback"); strings.Contains(line, ws) {
			t.Fatalf("human failure line leaked raw workspace path: %q", line)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("unsafe directory permissions rejected", func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			golemDir := filepath.Join(dataBase, "golem")
			if err := os.MkdirAll(golemDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(golemDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := store.List(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("List on 0755 dir = %v, want errDestTrustUnsafe", err)
			}
			if _, _, err := store.Clear(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("Clear on 0755 dir = %v, want errDestTrustUnsafe", err)
			}
		})

		t.Run("unsafe file permissions rejected", func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			golemDir := filepath.Join(dataBase, "golem")
			if err := os.MkdirAll(golemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(golemDir, destTrustFileName)
			if err := os.WriteFile(file, []byte(`{"version":1,"records":[]}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(file, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := store.List(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("List on 0644 file = %v, want errDestTrustUnsafe", err)
			}
			if _, _, err := store.Clear(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("Clear on 0644 file = %v, want errDestTrustUnsafe", err)
			}
		})

		t.Run("symlinked golem dir rejected", func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			target := t.TempDir()
			if err := os.Chmod(target, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dataBase, "golem")); err != nil {
				t.Fatal(err)
			}
			if _, err := store.List(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("List on symlink dir = %v, want errDestTrustUnsafe", err)
			}
		})

		t.Run("symlinked trust file rejected", func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			golemDir := filepath.Join(dataBase, "golem")
			if err := os.MkdirAll(golemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "real.json")
			if err := os.WriteFile(target, []byte(`{"version":1,"records":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(golemDir, destTrustFileName)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.List(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("List on symlink file = %v, want errDestTrustUnsafe", err)
			}
			if _, _, err := store.Clear(ctx); !errors.Is(err, errDestTrustUnsafe) {
				t.Fatalf("Clear on symlink file = %v, want errDestTrustUnsafe", err)
			}
		})
	}
}

func TestDestinationTrustStoreCorruptRejectionAndClearRecovery(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	validRec := testTOFURecord(t, "openai", "https://api.openai.com", "openai-compat",
		remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "OPENAI_API_KEY"},
		destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"},
		[]string{"agent"}, now)

	mutateJSON := func(t *testing.T, fn func(*destinationTrustRecord)) []byte {
		t.Helper()
		r := validRec.clone()
		fn(&r)
		b, err := json.Marshal(destinationTrustFile{Version: 1, Records: []destinationTrustRecord{r}})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{"invalid json", []byte("{not json")},
		{"invalid utf8", []byte{0xff, 0xfe}},
		{"unknown field", []byte(`{"version":1,"records":[],"extra":true}`)},
		{"trailing data", []byte(`{"version":1,"records":[]} {}`)},
		{"unsupported version", []byte(`{"version":2,"records":[]}`)},
		{"tampered id", mutateJSON(t, func(r *destinationTrustRecord) { r.ID = strings.Repeat("0", 16) })},
		{"loopback destination", mutateJSON(t, func(r *destinationTrustRecord) {
			r.BaseURL = "http://127.0.0.1:11434"
			r.ID = r.computeID()
		})},
		{"working-dir origin", mutateJSON(t, func(r *destinationTrustRecord) {
			r.OriginKind = "working-dir"
			r.OriginID = ""
			r.ID = r.computeID()
		})},
		{"literal credential kind", mutateJSON(t, func(r *destinationTrustRecord) {
			r.CredentialKind = "literal"
			r.APIKeyRefNames = nil
			r.ID = r.computeID()
		})},
		{"invalid env ref name", mutateJSON(t, func(r *destinationTrustRecord) {
			r.APIKeyRefNames = []string{"sk-secret-value"}
			r.ID = r.computeID()
		})},
		{"metadata purpose", mutateJSON(t, func(r *destinationTrustRecord) {
			r.Purposes = []string{provider.DestinationPurposeModelRefresh}
		})},
		{"unsorted purposes", mutateJSON(t, func(r *destinationTrustRecord) {
			r.Purposes = []string{"summarize", "agent"}
		})},
		{"duplicate records", func() []byte {
			b, _ := json.Marshal(destinationTrustFile{Version: 1, Records: []destinationTrustRecord{validRec, validRec}})
			return b
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			golemDir := filepath.Join(dataBase, "golem")
			if err := os.MkdirAll(golemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(golemDir, destTrustFileName), tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.List(context.Background()); !errors.Is(err, errDestTrustCorrupt) {
				t.Fatalf("List(%s) = %v, want errDestTrustCorrupt", tc.name, err)
			}
			// Remember must NOT overwrite a corrupt store.
			if err := store.Remember(context.Background(), validRec); !errors.Is(err, errDestTrustCorrupt) {
				t.Fatalf("Remember(%s) = %v, want errDestTrustCorrupt", tc.name, err)
			}
			// Clear on a safe regular corrupt file recovers cleanly.
			if _, cleared, err := store.Clear(context.Background()); err != nil || !cleared {
				t.Fatalf("Clear(%s) = (%v, %v), want (true, nil)", tc.name, cleared, err)
			}
		})
	}
}

func TestDestinationTrustStoreConcurrentAndContention(t *testing.T) {
	store, dataBase, _ := testTOFUStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "KEY_SHARED"}
			origin := destinationTrustOrigin{Kind: "profile", ID: "user/p" + string(rune('a'+idx))}
			rec := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", id, origin, []string{"agent"}, now)
			errs <- store.Remember(ctx, rec)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Remember error: %v", err)
		}
	}
	got, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List after concurrent Remember: %v", err)
	}
	if len(got) != workers {
		t.Fatalf("got %d records after %d concurrent writers, want %d", len(got), workers, workers)
	}

	// Verify flock contention returns errDestTrustContention when held.
	lockPath := filepath.Join(dataBase, "golem", destTrustLockName)
	lf, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := lockDestTrustFile(lf)
	if err != nil {
		_ = lf.Close()
		t.Fatalf("lockDestTrustFile: %v", err)
	}
	defer func() { _ = lease.Close() }()

	fastStore, err := newDestinationTrustStore(testGetenv(dataBase), "")
	if err != nil {
		t.Fatal(err)
	}
	fastStore.ops.leaseBudget = 30 * time.Millisecond
	rec := testTOFURecord(t, "extra", "https://extra.example.com", "ollama",
		remoteGrantIdentity{apiFormat: "ollama", keyKind: "none"},
		destinationTrustOrigin{Kind: "user-config"}, []string{"agent"}, now)
	if err := fastStore.Remember(ctx, rec); !errors.Is(err, errDestTrustContention) {
		t.Fatalf("Remember under held lock = %v, want errDestTrustContention", err)
	}
}

// List takes no lock, so a publish landing between its identity checks must
// not read as tampering, while a file that keeps changing still fails closed.
func TestDestinationTrustStoreListDuringPublish(t *testing.T) {
	ctx := context.Background()
	rec := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat",
		remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"},
		destinationTrustOrigin{Kind: "user-config"}, []string{"agent"}, time.Now())
	for _, tc := range []struct {
		name      string
		publishes int
		wantErr   error
	}{
		{"one publish", 1, nil},
		{"replaced on every attempt", 100, errDestTrustUnsafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, dataBase, _ := testTOFUStore(t)
			if err := store.Remember(ctx, rec); err != nil {
				t.Fatal(err)
			}
			writer, err := newDestinationTrustStore(testGetenv(dataBase), "")
			if err != nil {
				t.Fatal(err)
			}
			left := tc.publishes
			store.ops.afterLstat = func(name string) {
				if name == destTrustFileName && left > 0 {
					left--
					if err := writer.Remember(ctx, rec); err != nil {
						t.Errorf("concurrent Remember: %v", err)
					}
				}
			}
			recs, err := store.List(ctx)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && len(recs) != 1) {
				t.Fatalf("List = (%d records, %v), want error %v", len(recs), err, tc.wantErr)
			}
		})
	}
}

// Once the rename has published the update, leftover temp-file cleanup cannot
// turn it into a failure: a caller told that a revoke failed keeps live access
// to a destination whose record is already gone.
func TestDestinationTrustStoreCleanupAfterPublishKeepsOutcome(t *testing.T) {
	ctx := context.Background()
	store, _, _ := testTOFUStore(t)
	rename := store.ops.rename
	store.ops.rename = func(root *os.Root, from, to string) error {
		if err := rename(root, from, to); err != nil {
			return err
		}
		// A non-empty directory at the temp name cannot be unlinked.
		return root.MkdirAll(from+"/blocker", 0o700)
	}
	rec := rememberedCloudRecord(t)
	if err := store.Remember(ctx, rec); err != nil {
		t.Fatalf("Remember after publish = %v, want nil", err)
	}
	removed, found, err := store.Revoke(ctx, rec.ID)
	if err != nil || !found || removed.ID != rec.ID {
		t.Fatalf("Revoke after publish = %q, %v, %v; want the removed record", removed.ID, found, err)
	}
	if left, err := store.List(ctx); err != nil || len(left) != 0 {
		t.Fatalf("List after revoke = %v, %v; want no records", left, err)
	}
}

// A record saved under another normalization must neither match nor make the
// store corrupt: provider.DestinationSchemeVersion promises fresh consent.
func TestDestinationTrustStoreKeepsStaleSchemeRecords(t *testing.T) {
	ctx := context.Background()
	store, dataBase, _ := testTOFUStore(t)
	id := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"}
	origin := destinationTrustOrigin{Kind: "user-config"}
	stale := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", id, origin, []string{"agent"}, time.Now())
	stale.SchemeVersion, stale.BaseURL = "destination/v0", "https://API.example.com:443/"
	stale.ID = stale.computeID()
	raw, err := json.Marshal(destinationTrustFile{Version: destTrustStoreVersion, Records: []destinationTrustRecord{stale}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataBase, "golem"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataBase, "golem", destTrustFileName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := store.List(ctx)
	if err != nil || len(recs) != 1 {
		t.Fatalf("List = (%d records, %v), want the stale record", len(recs), err)
	}
	if recs[0].matches(admDest(t, "cloud", "https://api.example.com"), id, origin, []string{"agent"}) {
		t.Fatal("a stale-scheme record authorized a destination")
	}
	var out strings.Builder
	writeSavedDestinations(&out, recs)
	if !strings.Contains(out.String(), "[stale scheme]") {
		t.Fatalf("listing does not mark the record stale:\n%s", out.String())
	}
	current := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", id, origin, []string{"agent"}, time.Now())
	if err := store.Remember(ctx, current); err != nil {
		t.Fatalf("Remember beside a stale record: %v", err)
	}
	if _, found, err := store.Revoke(ctx, stale.ID); err != nil || !found {
		t.Fatalf("Revoke stale = (%v, %v), want found", found, err)
	}
}
