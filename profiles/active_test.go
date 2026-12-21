package profiles

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStoreActiveAbsentCreatesNothing(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent-root")
	s := NewStore(root)

	id, err := s.Active(context.Background())
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if id != "" {
		t.Fatalf("Active = %q, want empty", id)
	}
	if err := s.ClearActive(context.Background()); err != nil {
		t.Fatalf("ClearActive on absent root: %v", err)
	}
	if _, statErr := os.Stat(root); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("Active/ClearActive created root directory")
	}
}

func TestStoreSetActiveRoundTripAndListExclusion(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	ctx := context.Background()

	// Curated profile creates 0700 profiles/ dir and persists .active.json.
	if err := s.SetActive(ctx, "curated/local"); err != nil {
		t.Fatalf("SetActive(curated/local): %v", err)
	}
	got, err := s.Active(ctx)
	if err != nil {
		t.Fatalf("Active: %v", err)
	}
	if got != "curated/local" {
		t.Fatalf("Active = %q, want curated/local", got)
	}

	// Verify exact JSON schema on disk.
	activePath := filepath.Join(root, "profiles", ".active.json")
	raw, err := os.ReadFile(activePath)
	if err != nil {
		t.Fatalf("read .active.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal .active.json: %v", err)
	}
	if parsed["version"] != float64(1) || parsed["active_profile"] != "curated/local" || len(parsed) != 2 {
		t.Fatalf("unexpected .active.json schema: %s", string(raw))
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(activePath)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf(".active.json mode = %04o, want 0600", fi.Mode().Perm())
		}
	}

	// .active.json must be invisible to Store.List().
	seedUserProfile(t, root, "work", storeFixtureBody)
	infos, err := s.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, info := range infos {
		if strings.Contains(string(info.ID), ".active") {
			t.Fatalf("List leaked active pointer as profile: %+v", info)
		}
	}

	// Switch to a user profile (even one with unset ${ENV} key refs).
	cloudBody := `{"providers":{"cloud":{"base_url":"https://api.example.com","api_format":"openai-compat","api_key":"${UNSET_PROFILE_TEST_KEY}"}},
		"models":{"agent":{"name":"m1","provider":"cloud","type":"dense"}},
		"defaults":{"agent":"agent"}}`
	seedUserProfile(t, root, "cloud", cloudBody)
	if err := s.SetActive(ctx, "user/cloud"); err != nil {
		t.Fatalf("SetActive(user/cloud): %v", err)
	}
	got, err = s.Active(ctx)
	if err != nil || got != "user/cloud" {
		t.Fatalf("Active after switch = (%q, %v), want (user/cloud, nil)", got, err)
	}

	// ClearActive removes pointer and is idempotent.
	if err := s.ClearActive(ctx); err != nil {
		t.Fatalf("ClearActive: %v", err)
	}
	if err := s.ClearActive(ctx); err != nil {
		t.Fatalf("second ClearActive: %v", err)
	}
	got, err = s.Active(ctx)
	if err != nil || got != "" {
		t.Fatalf("Active after ClearActive = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestStoreSetActiveErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid id", func(t *testing.T) {
		s := NewStore(t.TempDir())
		if err := s.SetActive(ctx, "user/../evil"); CodeOf(err) != CodeInvalidID {
			t.Fatalf("got %v, want invalid_id", err)
		}
	})

	t.Run("missing curated", func(t *testing.T) {
		s := NewStore(t.TempDir())
		if err := s.SetActive(ctx, "curated/missing"); CodeOf(err) != CodeNotFound {
			t.Fatalf("got %v, want not_found", err)
		}
	})

	t.Run("missing user does not create root", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "no-root")
		s := NewStore(root)
		if err := s.SetActive(ctx, "user/missing"); CodeOf(err) != CodeNotFound {
			t.Fatalf("got %v, want not_found", err)
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("SetActive on missing user profile created root")
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		s := NewStore(t.TempDir())
		if _, err := s.Active(cctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("Active canceled = %v", err)
		}
		if err := s.SetActive(cctx, "curated/local"); !errors.Is(err, context.Canceled) {
			t.Fatalf("SetActive canceled = %v", err)
		}
		if err := s.ClearActive(cctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("ClearActive canceled = %v", err)
		}
	})
}

func TestStoreActiveValidationAndSafety(t *testing.T) {
	ctx := context.Background()
	badPayloads := []struct {
		name string
		body []byte
	}{
		{"malformed json", []byte("{bad")},
		{"invalid utf8", []byte("{\"version\":1,\"active_profile\":\"curated/\xff\"}")},
		{"wrong version", []byte(`{"version":2,"active_profile":"curated/local"}`)},
		{"unknown field", []byte(`{"version":1,"active_profile":"curated/local","extra":true}`)},
		{"empty active_profile", []byte(`{"version":1,"active_profile":""}`)},
		{"invalid id", []byte(`{"version":1,"active_profile":"user/../evil"}`)},
		{"trailing json", []byte(`{"version":1,"active_profile":"curated/local"}{}`)},
		{"oversized", append([]byte(`{"version":1,"active_profile":"curated/local"}`), make([]byte, maxActiveFileBytes)...)},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			pdir := filepath.Join(root, "profiles")
			if err := os.MkdirAll(pdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pdir, ".active.json"), tc.body, 0o600); err != nil {
				t.Fatal(err)
			}
			s := NewStore(root)
			if _, err := s.Active(ctx); CodeOf(err) != CodeConfigInvalid {
				t.Fatalf("Active(%s) = %v, want config_invalid", tc.name, err)
			}
		})
	}

	t.Run("symlink active pointer refused", func(t *testing.T) {
		root := t.TempDir()
		pdir := filepath.Join(root, "profiles")
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "target.json")
		if err := os.WriteFile(outside, []byte(`{"version":1,"active_profile":"curated/local"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(pdir, ".active.json")); err != nil {
			t.Fatal(err)
		}
		s := NewStore(root)
		if _, err := s.Active(ctx); CodeOf(err) != CodeStoreUnsafe {
			t.Fatalf("Active on symlink = %v, want store_unsafe", err)
		}
		if err := s.SetActive(ctx, "curated/local"); CodeOf(err) != CodeStoreUnsafe {
			t.Fatalf("SetActive on symlink = %v, want store_unsafe", err)
		}
		if err := s.ClearActive(ctx); CodeOf(err) != CodeStoreUnsafe {
			t.Fatalf("ClearActive on symlink = %v, want store_unsafe", err)
		}
	})
}
