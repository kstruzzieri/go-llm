package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

func TestOpenCapProbeStore_CreatesHardenedFile(t *testing.T) {
	base := t.TempDir()
	root := t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return base
		}
		return ""
	}
	h, disp, issue := openCapProbeStore(context.Background(), getenv, root)
	if h == nil || h.Probes() == nil {
		t.Fatalf("want non-nil handle, got %#v (issue=%+v)", h, issue)
	}
	defer func() { _ = h.Close() }()
	if disp != capStoreFile || issue != (storeIssue{}) {
		t.Errorf("unexpected disposition %v, issue %+v", disp, issue)
	}
	dbPath := filepath.Join(base, "golem", "fingerprints.db")
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("cap-probe DB not created: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("cap-probe DB mode = %o, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(dbPath))
	if err != nil {
		t.Fatalf("cap-probe DB dir not created: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("cap-probe DB dir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	assertDBFilesSecured(t, dbPath)
}

// assertDBFilesSecured checks the DB file and any present -wal/-shm sidecars
// are 0600. Missing sidecars are fine (WAL may not have spilled yet).
func assertDBFilesSecured(t *testing.T, dbPath string) {
	t.Helper()
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("stat %q: %v", p, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%q mode = %o, want 0600", p, info.Mode().Perm())
		}
	}
}

func TestOpenCapProbeStore_SaveCapProbeSecuresSidecars(t *testing.T) {
	// SaveCapProbe runs mid-session (route-time probes). A -wal/-shm sidecar
	// left with looser bits keeps them, since SQLite only gives new sidecars the
	// DB file's mode. The store decorator must re-chmod after every write.
	base := t.TempDir()
	root := t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return base
		}
		return ""
	}
	ctx := context.Background()
	h, _, issue := openCapProbeStore(ctx, getenv, root)
	if h == nil || h.Probes() == nil {
		t.Fatalf("want non-nil handle, got %#v (issue=%+v)", h, issue)
	}
	defer func() { _ = h.Close() }()

	dbPath := filepath.Join(base, "golem", "fingerprints.db")
	// Loosen the sidecars before the write to prove the decorator re-secures
	// them: if it did not run, they would stay 0666 after SaveCapProbe.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(dbPath+suffix, 0o666); err != nil && !os.IsNotExist(err) {
			t.Fatalf("loosen %s: %v", suffix, err)
		}
	}
	row := fingerprint.CapProbe{
		BackendID:    "lc",
		ModelName:    "m",
		Capability:   "tool_call",
		State:        fingerprint.CapProbeYes,
		ModelDigest:  "d",
		ProbeVersion: fingerprint.CurrentToolProbeVersion,
		TestedAt:     time.Now(),
	}
	if err := h.Probes().SaveCapProbe(ctx, row); err != nil {
		t.Fatalf("SaveCapProbe: %v", err)
	}
	assertDBFilesSecured(t, dbPath)
}

func TestOpenCapProbeStore_FallsBackToMemoryOnFailure(t *testing.T) {
	// XDG_DATA_HOME points at a regular file, so creating <base>/golem fails.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return blocker
		}
		return ""
	}
	ctx := context.Background()
	h, disp, issue := openCapProbeStore(ctx, getenv, t.TempDir())
	if h == nil || h.Probes() == nil {
		t.Fatalf("want in-memory fallback store, got nil (issue=%+v)", issue)
	}
	defer func() { _ = h.Close() }()
	if disp != capStoreMemoryOnly || issue.feature != featureCapMemoryOnly {
		t.Errorf("want a memory-only problem, got %v, %+v", disp, issue)
	}
	// The fallback store must actually work for this run: save + read back.
	row := fingerprint.CapProbe{
		BackendID:    "lc",
		ModelName:    "m",
		Capability:   "tool_call",
		State:        fingerprint.CapProbeYes,
		ModelDigest:  "d",
		ProbeVersion: fingerprint.CurrentToolProbeVersion,
		TestedAt:     time.Now(),
	}
	if err := h.Probes().SaveCapProbe(ctx, row); err != nil {
		t.Fatalf("SaveCapProbe on fallback store: %v", err)
	}
	got, err := h.Probes().GetCapProbe(ctx, "lc", "m", "tool_call")
	if err != nil {
		t.Fatalf("GetCapProbe on fallback store: %v", err)
	}
	if got == nil || got.State != fingerprint.CapProbeYes {
		t.Fatalf("GetCapProbe = %#v, want yes row", got)
	}
}

func TestGolemOpensThroughSharedStore(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return base
		}
		return ""
	}
	h, _, issue := openCapProbeStore(context.Background(), getenv, root)
	if h == nil || issue != (storeIssue{}) {
		t.Fatalf("handle %v issue %+v, want a file-backed store and no problem", h, issue)
	}
	defer func() { _ = h.Close() }()
	if h.Status() != fingerprint.StoreFile {
		t.Errorf("status %q, want file", h.Status())
	}
	// Same path as before the shared opener.
	if _, err := os.Stat(filepath.Join(base, "golem", "fingerprints.db")); err != nil {
		t.Errorf("db not at $XDG_DATA_HOME/golem/fingerprints.db: %v", err)
	}

	// A path inside the workspace degrades; the data directory inside the
	// workspace is the cause, named by its folder.
	inside := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return filepath.Join(root, "data")
		}
		return ""
	}
	h2, disp2, issue2 := openCapProbeStore(context.Background(), inside, root)
	if h2 == nil {
		t.Fatal("inside-workspace open returned no store; want the in-memory fallback")
	}
	defer func() { _ = h2.Close() }()
	want := storeIssue{feature: featureCapMemoryOnly, cause: storeDataDirInside, resource: filepath.Join(root, "data", "golem")}
	if disp2 != capStoreMemoryOnly || issue2 != want {
		t.Errorf("disposition %v, issue %+v; want memory-only, %+v", disp2, issue2, want)
	}
	// The shared store's own warning text is unchanged.
	if !strings.HasPrefix(h2.Warning(), "fingerprint cache degraded to in-memory: ") {
		t.Errorf("warning = %q", h2.Warning())
	}
}
