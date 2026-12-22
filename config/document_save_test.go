package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// P0 LINEARIZATION (spec amendment 6): a mutation cannot interleave between
// a save's snapshot and its commit. With publication paused mid-save, a
// concurrent mutation must BLOCK until the save completes; afterwards the
// document's revision matches the on-disk bytes (pre-mutation content) and
// the mutation's edit lives only in the draft.
func TestSaveMutationLinearization(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "lin.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	m := d.authored.Models["agent"]
	m.Description = "pre-save edit"
	d.authored.Models["agent"] = m

	publishEntered := make(chan struct{})
	releasePublish := make(chan struct{})
	orig := publishReplaceFn
	publishReplaceFn = func(path string, data []byte, rev string) error {
		close(publishEntered)
		<-releasePublish
		return orig(path, data, rev)
	}
	t.Cleanup(func() { publishReplaceFn = orig })

	saveDone := make(chan error, 1)
	rev := d.Revision()
	go func() { saveDone <- d.SaveReplace(p, rev) }()
	<-publishEntered

	// Any d.mu acquirer stands in for a draft mutation (BindUseCase arrives
	// in a later task and re-exercises this via its concurrent test).
	mutDone := make(chan struct{})
	go func() {
		d.mu.Lock()
		m := d.authored.Models["agent"]
		m.Description = "post-save edit"
		d.authored.Models["agent"] = m
		d.mu.Unlock()
		close(mutDone)
	}()

	select {
	case <-mutDone:
		t.Fatal("mutation completed while save held the document — not linearized")
	case <-time.After(50 * time.Millisecond):
	}
	close(releasePublish)
	if err := <-saveDone; err != nil {
		t.Fatal(err)
	}
	<-mutDone
	onDisk, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(onDisk)
	if d.Revision() != hex.EncodeToString(sum[:]) {
		t.Fatal("revision does not match published bytes after interleaved mutation")
	}
	if !bytes.Contains(onDisk, []byte("pre-save edit")) {
		t.Fatal("save lost the snapshot content")
	}
}

// Revision conflicts are a typed sentinel.
func TestSaveReplaceRevisionConflictSentinel(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "sc.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	rev := d.Revision()
	if err := os.WriteFile(p, []byte(`{"providers":{},"models":{},"defaults":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(p, rev); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("err = %v, want ErrRevisionConflict", err)
	}
}

// Profile saves record PROFILE provenance via the origin-aware variants.
func TestSaveNewAsProfileOrigin(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "prof.json")
	if err := d.SaveNewAs(p, OriginProfile); err != nil {
		t.Fatal(err)
	}
	if o := d.Origin(); o.Source != OriginProfile || o.Path != p {
		t.Fatalf("origin = %+v, want profile@%s", o, p)
	}
}

// Durability-uncertain via the As-variants: bytes live, state committed
// WITH profile origin, typed error at the config layer (the profile store
// converts it to a nil-error SaveOutcome warning — spec amendment 4).
func TestSaveReplaceAsDurabilityUncertainCommitsProfileOrigin(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "prof.json")
	if err := d.SaveNewAs(p, OriginProfile); err != nil {
		t.Fatal(err)
	}
	m := d.authored.Models["agent"]
	m.Description = "changed"
	d.authored.Models["agent"] = m

	orig := syncDir
	syncDir = func(string) error { return errors.New("injected") }
	t.Cleanup(func() { syncDir = orig })

	err := d.SaveReplaceAs(p, d.Revision(), OriginProfile)
	if !errors.Is(err, ErrDurabilityUncertain) {
		t.Fatalf("err = %v", err)
	}
	// Pins the diagWrap at the dir-sync site: a future outer CodeIO wrap
	// would shadow CodeDurabilityUncertain without tripping errors.Is above.
	assertDiag(t, err, CodeDurabilityUncertain, SubjectNone, "")
	if o := d.Origin(); o.Source != OriginProfile {
		t.Fatalf("lost profile origin: %+v", o)
	}
	onDisk, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	sum := sha256.Sum256(onDisk)
	if d.Revision() != hex.EncodeToString(sum[:]) {
		t.Fatal("state does not reflect published bytes")
	}
}

const rawWithUnknown = `{
  "x-team-note": "keep me",
  "providers": {
    "local": {"base_url": "http://localhost:8080", "api_key": "${DOC_TEST_KEY}", "x-provider-note": "keep me too"}
  },
  "models": {
    "agent": {"name": "m1", "provider": "local", "type": "dense",
      "capabilities": ["chat","tool_call"],
      "options": {"temperature": 0.2, "x-options-note": "nested unknown survives"},
      "x-model-note": "also me"}
  },
  "defaults": {"agent": "agent"}
}`

// Unknown fields survive at EVERY depth; secrets stay literal.
func TestCanonicalBytesPreservesUnknownRecursively(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	out, err := d.canonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"x-team-note", "x-provider-note", "x-model-note", "x-options-note", "${DOC_TEST_KEY}"} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("canonical bytes lost %q", want) // deliberately no full dump
		}
	}
	if bytes.Contains(out, []byte("sekret-value")) {
		t.Fatal("canonical bytes leak an expanded secret") // no dump
	}
}

func TestSaveProviderUnknownFieldLifecycle(t *testing.T) {
	d := loadTestDoc(t, `{
  "providers": {
    "local": {"base_url": "http://old", "x-provider-note": "remove me"},
    "q": {"base_url": "http://q"}
  },
  "models": {"agent": {"name": "m", "provider": "q", "type": "dense"}},
  "defaults": {"agent": "agent"}
}`)
	path := d.Origin().Path
	if err := d.UpdateProvider("local", ProviderSpec{BaseURL: "http://updated"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(updated, []byte(`"x-provider-note"`)) {
		t.Fatal("provider update lost unknown field")
	}

	if err := d.RemoveProvider("local"); err != nil {
		t.Fatal(err)
	}
	if err := d.AddProvider("local", ProviderSpec{BaseURL: "http://replacement"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(path, "wrong revision"); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("pre-publication save err = %v, want ErrRevisionConflict", err)
	}
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	replaced, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(replaced, []byte(`"x-provider-note"`)) {
		t.Fatal("replacement provider inherited removed provider's unknown field")
	}
}

// A cleared known field is DELETED from output, not left stale in the raw tree.
func TestCanonicalBytesDeletesClearedKnownField(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	m := d.authored.Models["agent"]
	m.Capabilities = nil // simulates slice-3 SetRoleModel clearing the override
	d.authored.Models["agent"] = m
	out, err := d.canonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte(`"capabilities"`)) {
		t.Fatal("cleared capabilities survived")
	}
	if !bytes.Contains(out, []byte("x-model-note")) || !bytes.Contains(out, []byte("x-options-note")) {
		t.Fatal("unknown fields lost during deletion merge")
	}
}

// Round-trip: canonical bytes re-load to an equivalent authored config, and
// canonicalizing again is byte-identical (idempotence).
func TestCanonicalBytesRoundTripIdempotent(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	out1, err := d.canonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	d2, err := newDocument(out1, d.origin)
	if err != nil {
		t.Fatalf("canonical bytes do not re-load: %v", err)
	}
	if !reflect.DeepEqual(d.authored, d2.authored) {
		t.Fatal("authored config changed across round-trip")
	}
	out2, err := d2.canonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatal("canonicalization not idempotent")
	}
}

func TestSaveNewCreateOnly(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "new.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveNew(p); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second SaveNew err = %v, want ErrExist", err)
	}
}

func TestSaveReplaceConflictDetection(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "c.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	rev := d.Revision()
	external := []byte(`{"providers":{},"models":{},"defaults":{}}`)
	if err := os.WriteFile(p, external, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(p, rev); err == nil {
		t.Fatal("SaveReplace must refuse a revision mismatch")
	}
	got, rerr := os.ReadFile(p)
	if rerr != nil || !bytes.Equal(got, external) {
		t.Fatal("refused save still modified the file")
	}
}

func TestSaveReplaceDetectsPublicationWindowConflict(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "publication-window.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	expectedRevision := d.Revision()
	m := d.authored.Models["agent"]
	m.Description = "local edit"
	d.authored.Models["agent"] = m

	external := []byte(`{"providers":{},"models":{},"defaults":{},"external":true}`)
	orig := publishReplaceFn
	publishReplaceFn = func(path string, data []byte, expectedRevision string) error {
		if err := os.WriteFile(path, external, 0o600); err != nil {
			return err
		}
		return orig(path, data, expectedRevision)
	}
	t.Cleanup(func() { publishReplaceFn = orig })

	err := d.SaveReplace(p, expectedRevision)
	if err == nil || !strings.Contains(err.Error(), "revision conflict") {
		t.Fatalf("SaveReplace err = %v, want revision conflict", err)
	}
	got, readErr := os.ReadFile(p)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, external) {
		t.Fatal("SaveReplace overwrote publication-window external edit")
	}
}

func TestSaveUpdatesDocumentState(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "s.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(onDisk)
	if d.Revision() != hex.EncodeToString(sum[:]) {
		t.Fatal("revision does not match written bytes")
	}
	if o := d.Origin(); o.Source != OriginExplicit || o.Path != p {
		t.Fatalf("origin not updated: %+v", o)
	}
	// NOTE: baseline profile ID / Dirty are SLICE 3 caller-owned state —
	// Document deliberately has no such fields to update here.
}

// Saving back to the document's own path preserves its discovery Source; a
// new path is an explicit-path act.
func TestSavePreservesSameFileOriginSource(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "o.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	// Simulate an env-override-discovered document at this path.
	d.mu.Lock()
	d.origin = Origin{Source: OriginEnvOverride, Path: p}
	d.mu.Unlock()
	if err := d.SaveReplace(p, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if o := d.Origin(); o.Source != OriginEnvOverride {
		t.Fatalf("same-path save rewrote origin source: %+v", o)
	}
	p2 := filepath.Join(t.TempDir(), "o2.json")
	if err := d.SaveNew(p2); err != nil {
		t.Fatal(err)
	}
	if o := d.Origin(); o.Source != OriginExplicit || o.Path != p2 {
		t.Fatalf("new-path save origin = %+v, want explicit-path", o)
	}
}

func TestSavePreservesOriginAcrossEquivalentPathSpellings(t *testing.T) {
	for _, tc := range []struct {
		name       string
		originPath func(string) string
		savePath   func(string) string
	}{
		{"clean relative to dot relative", func(string) string { return "models.json" }, func(string) string { return "./models.json" }},
		{"dot relative to absolute", func(string) string { return "./models.json" }, func(dir string) string { return filepath.Join(dir, "models.json") }},
		{"absolute to relative", func(dir string) string { return filepath.Join(dir, "models.json") }, func(string) string { return "models.json" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "models.json")
			d := loadTestDoc(t, rawWithUnknown)
			if err := d.SaveNew(p); err != nil {
				t.Fatal(err)
			}
			d.mu.Lock()
			d.origin = Origin{Source: OriginWorkingDir, Path: tc.originPath(dir)}
			d.mu.Unlock()
			t.Chdir(dir)

			if err := d.SaveReplace(tc.savePath(dir), d.Revision()); err != nil {
				t.Fatal(err)
			}
			if got := d.Origin(); got.Source != OriginWorkingDir || got.Path != tc.originPath(dir) {
				t.Fatalf("origin = %+v, want working-dir path %q", got, tc.originPath(dir))
			}
		})
	}
}

func TestSavePreservesLoadedRelativeOriginAfterChdir(t *testing.T) {
	root := t.TempDir()
	originalDir := filepath.Join(root, "original")
	otherDir := filepath.Join(root, "other")
	for _, dir := range []string{originalDir, otherDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	originalPath := filepath.Join(originalDir, "models.json")
	if err := os.WriteFile(originalPath, []byte(literalKey(rawWithUnknown)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOC_TEST_KEY", "sekret-value")
	unsetEnvForTest(t, "GO_LLM_CONFIG")
	t.Chdir(originalDir)
	d, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(otherDir)
	if err := d.SaveReplace(originalPath, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if got := d.Origin(); got.Source != OriginWorkingDir || got.Path != "models.json" {
		t.Fatalf("origin = %+v, want original working-dir origin", got)
	}
}

func TestSaveDoesNotPreserveLoadedRelativeOriginInDifferentDirectory(t *testing.T) {
	root := t.TempDir()
	originalDir := filepath.Join(root, "original")
	otherDir := filepath.Join(root, "other")
	for _, dir := range []string{originalDir, otherDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(literalKey(rawWithUnknown)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DOC_TEST_KEY", "sekret-value")
	unsetEnvForTest(t, "GO_LLM_CONFIG")
	t.Chdir(originalDir)
	d, err := DefaultDocument()
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(otherDir)
	if err := d.SaveReplace("models.json", d.Revision()); err != nil {
		t.Fatal(err)
	}
	if got := d.Origin(); got.Source != OriginExplicit || got.Path != "models.json" {
		t.Fatalf("origin = %+v, want explicit path in new working directory", got)
	}
}

func unsetEnvForTest(t *testing.T, name string) {
	t.Helper()
	value, ok := os.LookupEnv(name)
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(name, value)
		} else {
			_ = os.Unsetenv(name)
		}
	})
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// Byte-stability proven by an injected publication counter, not timing.
func TestSaveReplaceByteStableNoRewrite(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "b.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	var publishes atomic.Int64
	orig := publishReplaceFn
	publishReplaceFn = func(path string, data []byte, expectedRevision string) error {
		publishes.Add(1)
		return orig(path, data, expectedRevision)
	}
	t.Cleanup(func() { publishReplaceFn = orig })
	if err := d.SaveReplace(p, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if publishes.Load() != 0 {
		t.Fatalf("unchanged content published %d time(s), want 0", publishes.Load())
	}
}

func TestSaveNeverWritesExpandedSecret(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "sec.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte("sekret-value")) {
		t.Fatal("expanded secret on disk") // no dump
	}
	if !bytes.Contains(got, []byte("${DOC_TEST_KEY}")) {
		t.Fatal("literal reference lost")
	}
}

// After a durability-uncertain publication the bytes ARE live: document state
// must converge to the published truth alongside the typed error.
func TestSaveReplaceDurabilityUncertainUpdatesState(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "du.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	// Change content so SaveReplace actually publishes.
	m := d.authored.Models["agent"]
	m.Description = "changed"
	d.authored.Models["agent"] = m

	origSync := syncDir
	syncDir = func(string) error { return errors.New("injected dir-sync failure") }
	t.Cleanup(func() { syncDir = origSync })

	err := d.SaveReplace(p, d.Revision())
	if !errors.Is(err, ErrDurabilityUncertain) {
		t.Fatalf("err = %v, want ErrDurabilityUncertain", err)
	}
	onDisk, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	sum := sha256.Sum256(onDisk)
	if d.Revision() != hex.EncodeToString(sum[:]) {
		t.Fatal("document revision does not reflect published bytes after durability-uncertain save")
	}
}

// A durability-uncertain publication is a real commit: pending model
// bookkeeping (fork raw seeds, tombstones) is cleared alongside the typed
// error, exactly as on a clean save — the published file carries the fork.
func TestSaveReplaceDurabilityUncertainClearsModelBookkeeping(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}

	origSync := syncDir
	syncDir = func(string) error { return errors.New("injected dir-sync failure") }
	t.Cleanup(func() { syncDir = origSync })

	err := d.SaveReplace(d.Origin().Path, d.Revision())
	if !errors.Is(err, ErrDurabilityUncertain) {
		t.Fatalf("err = %v, want ErrDurabilityUncertain", err)
	}
	if d.modelDrops != nil || d.modelRawSeeds != nil || d.providerDrops != nil {
		t.Fatalf("bookkeeping not cleared: drops=%v seeds=%v providerDrops=%v",
			d.modelDrops, d.modelRawSeeds, d.providerDrops)
	}
	onDisk, rerr := os.ReadFile(d.Origin().Path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !bytes.Contains(onDisk, []byte(`"agent-m"`)) {
		t.Fatalf("published file missing fork:\n%s", onDisk)
	}
}

// SaveNew shares the durability-uncertain contract: bytes live → state
// converges alongside the typed error.
func TestSaveNewDurabilityUncertainUpdatesState(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "ndu.json")

	origSync := syncDir
	syncDir = func(string) error { return errors.New("injected dir-sync failure") }
	t.Cleanup(func() { syncDir = origSync })

	err := d.SaveNew(p)
	if !errors.Is(err, ErrDurabilityUncertain) {
		t.Fatalf("err = %v, want ErrDurabilityUncertain", err)
	}
	onDisk, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	sum := sha256.Sum256(onDisk)
	if d.Revision() != hex.EncodeToString(sum[:]) {
		t.Fatal("document revision does not reflect published bytes after durability-uncertain SaveNew")
	}
}

// Deleting a whole authored entry deletes it (and its raw unknowns) from the
// canonical output: authored entries drive existence.
func TestCanonicalBytesDeletesRemovedEntry(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	delete(d.authored.Models, "agent")
	d.authored.Defaults = map[string]string{} // keep config self-consistent
	out, err := d.canonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{`"agent"`, "x-model-note", "x-options-note"} {
		if bytes.Contains(out, []byte(gone)) {
			t.Fatalf("removed entry residue %q in canonical output", gone)
		}
	}
	if !bytes.Contains(out, []byte("x-team-note")) || !bytes.Contains(out, []byte("x-provider-note")) {
		t.Fatal("unrelated unknown fields lost")
	}
}

// Concurrent SaveReplace + reads under -race, exercising both mutexes.
func TestSaveConcurrentWithReads(t *testing.T) {
	d := loadTestDoc(t, rawWithUnknown)
	p := filepath.Join(t.TempDir(), "cc.json")
	if err := d.SaveNew(p); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_ = d.SaveReplace(p, d.Revision())
		}
	}()
	for i := 0; i < 200; i++ {
		_ = d.Config()
		_ = d.Revision()
	}
	<-done
}

// The schema tree is reflection-derived — spot-pin it against the real
// structs so schema evolution cannot silently drift.
func TestConfigSchemaCoversCurrentSectionsAndEntryTags(t *testing.T) {
	root := configSchema()
	for _, section := range []string{"providers", "models", "defaults"} {
		if child, ok := root.known[section]; !ok || child == nil || !child.isMap() {
			t.Fatalf("root schema missing map section %q", section)
		}
	}
	providerNode := root.known["providers"].elem
	for _, tag := range []string{"base_url", "timeout", "api_key", "api_format", "slot_discovery"} {
		if _, ok := providerNode.known[tag]; !ok {
			t.Fatalf("provider schema missing %q", tag)
		}
	}
	modelNode := root.known["models"].elem
	for _, tag := range []string{
		"name", "provider", "description", "type", "parameters",
		"context_window", "dimensions", "capabilities", "fallbacks",
		"options", "slots", "think_mode", "think_tags",
	} {
		if _, ok := modelNode.known[tag]; !ok {
			t.Fatalf("model schema missing %q", tag)
		}
	}
}

func TestPublishReplaceWritesAtomically(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "out.json")
	if err := publishReplace(p, []byte("hello\n"), ""); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != "hello\n" {
		t.Fatalf("content = %q, err = %v", got, err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %v, want 0600", info.Mode().Perm())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("temp residue: %v", entries)
	}
}

// Create-only publication: existing target survives untouched.
func TestPublishNewRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "out.json")
	if err := os.WriteFile(p, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := publishNew(p, []byte("clobber"))
	if err == nil || !errors.Is(err, os.ErrExist) {
		t.Fatalf("err = %v, want ErrExist", err)
	}
	got, rerr := os.ReadFile(p)
	if rerr != nil || string(got) != "original" {
		t.Fatal("existing target was modified")
	}
	entries, derr := os.ReadDir(dir)
	if derr != nil {
		t.Fatal(derr)
	}
	if len(entries) != 1 {
		t.Fatalf("temp residue after refusal: %v", entries)
	}
}

// Post-rename dir-sync failure = published but durability uncertain: typed
// error, bytes live.
func TestPublishDurabilityUncertain(t *testing.T) {
	orig := syncDir
	syncDir = func(string) error { return errors.New("injected dir-sync failure") }
	t.Cleanup(func() { syncDir = orig })

	p := filepath.Join(t.TempDir(), "out.json")
	err := publishReplace(p, []byte("data\n"), "")
	if !errors.Is(err, ErrDurabilityUncertain) {
		t.Fatalf("err = %v, want ErrDurabilityUncertain", err)
	}
	got, rerr := os.ReadFile(p)
	if rerr != nil || string(got) != "data\n" {
		t.Fatal("bytes were not published despite post-rename phase")
	}
}

var updateRenderGoldens = flag.Bool("update-render-goldens", false, "rewrite canonical render goldens")

// TestCanonicalRenderCorpus pins the canonical render output byte-for-byte.
// Goldens were generated from the pre-walker renderer; a diff means the
// shared schema walker changed rendering — fix the walker, never the golden.
func TestCanonicalRenderCorpus(t *testing.T) {
	fixtures := []struct{ name, raw string }{
		{"document", docTestConfig},
		{"unknowns", rawWithUnknown},
	}
	for _, tc := range fixtures {
		t.Run(tc.name, func(t *testing.T) {
			d := loadTestDoc(t, tc.raw)
			d.mu.Lock()
			got, err := d.canonicalBytes()
			d.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join("testdata", "render", tc.name+".json")
			if *updateRenderGoldens {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("canonical render differs from %s; inspect, then re-run with -update-render-goldens if intended", path)
			}
		})
	}
}

func TestRenderCanonicalIdempotentForFreshContent(t *testing.T) {
	// A config whose entries and nested structs have NO raw counterparts
	// must render identically when its own output is fed back as raw:
	// otherwise a freshly added entry costs a spurious publication on the
	// next no-op save.
	tp := 0.5
	authored := &Config{
		Providers: map[string]ProviderConfig{"p": {BaseURL: "http://h"}},
		Models: map[string]ModelConfig{"agent": {
			Name: "m", Type: "dense", Provider: "p",
			Options: &SamplingOptions{TopP: &tp},
		}},
		Defaults: map[string]string{"agent": "agent"},
	}
	out1, err := renderCanonical([]byte("{}"), authored)
	if err != nil {
		t.Fatal(err)
	}
	out2, err := renderCanonical(out1, authored)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out1, out2) {
		t.Fatalf("render not idempotent:\nfirst:  %s\nsecond: %s", out1, out2)
	}
}

// TestNonCanonicalSourceNormalizesExactlyOnce pins amended criterion 2: a
// genuinely non-canonical on-disk source (compact, odd whitespace, unknown
// key) publishes its canonical normalization on the FIRST zero-mutation save
// and publishes nothing on the second — normalize once, then byte-stable.
func TestNonCanonicalSourceNormalizesExactlyOnce(t *testing.T) {
	raw := []byte("{\"defaults\":{\"agent\":\"agent\"},\n\t\"models\": {\"agent\":{\"type\":\"dense\",\"name\":\"m\",\"provider\":\"p\",\"x_note\":\"keep\"}},\"providers\":{\"p\":{\"base_url\":\"http://h\"}}}")
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := LoadDocument(path)
	if err != nil {
		t.Fatal(err)
	}

	var publishes int
	original := publishReplaceFn
	publishReplaceFn = func(path string, data []byte, revision string) error {
		publishes++
		return original(path, data, revision)
	}
	t.Cleanup(func() { publishReplaceFn = original })

	// Zero mutations: first SaveReplace must publish canonical normalization.
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if publishes != 1 {
		t.Fatalf("first save published %d times, want exactly 1", publishes)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first, raw) {
		t.Fatal("first save did not normalize the non-canonical source")
	}
	if !strings.Contains(string(first), `"x_note": "keep"`) {
		t.Fatalf("normalization lost unknown member x_note:\n%s", first)
	}

	// Still zero mutations: the normalized document now publishes nothing.
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if publishes != 1 {
		t.Fatalf("second save added a publication; total = %d", publishes)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("normalized bytes changed on the second save")
	}
}

// The canonicalBytes raw rewrite tolerates a raw tree with a missing
// models section when only drops are pending (defensive; seeds also
// materialize it — pinned in the fork task).
func TestRewriteRawSectionMissingSection(t *testing.T) {
	raw := map[string]json.RawMessage{}
	if err := rewriteRawSection(raw, "models",
		map[string]struct{}{"gone": {}}, nil); err != nil {
		t.Fatal(err)
	}
	if string(raw["models"]) != "{}" {
		t.Fatalf("models = %s", raw["models"])
	}
	if err := rewriteRawSection(raw, "models", nil,
		map[string]json.RawMessage{"seeded": json.RawMessage(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	if string(raw["models"]) != `{"seeded":{"a":1}}` {
		t.Fatalf("seed not inserted: %s", raw["models"])
	}
	// Same-name reuse makes ordering observable: stale target first
	// disappears, then the source seed wins.
	raw["models"] = json.RawMessage(`{"reused":{"stale":true}}`)
	if err := rewriteRawSection(raw, "models",
		map[string]struct{}{"reused": {}},
		map[string]json.RawMessage{"reused": json.RawMessage(`{"from_source":true}`)}); err != nil {
		t.Fatal(err)
	}
	if string(raw["models"]) != `{"reused":{"from_source":true}}` {
		t.Fatalf("seed did not replace stale target: %s", raw["models"])
	}
}

// utf8JoinPath appends a struct field name to a reflection path label.
func utf8JoinPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// authoredStringPaths lists, by type, every place a Config holds a string
// that rendering encodes: string fields, slice elements and map keys and
// values, through pointers and nested structs. Unexported fields (resolved,
// ModelPrice.problem) are never rendered and are skipped. Any other kind
// (an array, an interface) fails the test: setNthAuthoredString cannot
// reach strings inside it, so it must be classified first.
func authoredStringPaths(t *testing.T, typ reflect.Type, path string) []string {
	t.Helper()
	switch typ.Kind() {
	case reflect.String:
		return []string{path}
	case reflect.Pointer:
		return authoredStringPaths(t, typ.Elem(), path)
	case reflect.Slice:
		return authoredStringPaths(t, typ.Elem(), path+"[]")
	case reflect.Map:
		return append(authoredStringPaths(t, typ.Key(), path+"{key}"), authoredStringPaths(t, typ.Elem(), path+"{}")...)
	case reflect.Struct:
		var out []string
		for i := range typ.NumField() {
			if f := typ.Field(i); f.IsExported() {
				out = append(out, authoredStringPaths(t, f.Type, utf8JoinPath(path, f.Name))...)
			}
		}
		return out
	}
	if !isScalarKind(typ.Kind()) {
		t.Fatalf("unclassified Config field kind %s at %s: teach authoredStringPaths, setNthAuthoredString "+
			"and checkAuthoredUTF8 about it", typ.Kind(), path)
	}
	return nil
}

// setNthAuthoredString sets the n-th string site reachable from v, labeled
// as authoredStringPaths labels it, to bad and returns its path; ok is false
// once n is past the last site. Map values are copied, edited and stored
// back, since they are not addressable.
func setNthAuthoredString(v reflect.Value, path string, n *int, bad string) (string, bool) {
	switch v.Kind() {
	case reflect.String:
		if *n == 0 {
			v.SetString(bad)
			return path, true
		}
		*n--
	case reflect.Pointer:
		if !v.IsNil() {
			return setNthAuthoredString(v.Elem(), path, n, bad)
		}
	case reflect.Slice:
		for i := range v.Len() {
			if p, ok := setNthAuthoredString(v.Index(i), path+"[]", n, bad); ok {
				return p, true
			}
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			val := v.MapIndex(k)
			nk := reflect.New(k.Type()).Elem()
			nk.Set(k)
			if p, ok := setNthAuthoredString(nk, path+"{key}", n, bad); ok {
				v.SetMapIndex(k, reflect.Value{})
				v.SetMapIndex(nk, val)
				return p, true
			}
			nv := reflect.New(val.Type()).Elem()
			nv.Set(val)
			if p, ok := setNthAuthoredString(nv, path+"{}", n, bad); ok {
				v.SetMapIndex(k, nv)
				return p, true
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if f := v.Type().Field(i); f.IsExported() {
				if p, ok := setNthAuthoredString(v.Field(i), utf8JoinPath(path, f.Name), n, bad); ok {
					return p, true
				}
			}
		}
	}
	return "", false
}

// renderCanonical is the last point before encoding/json rewrites invalid
// UTF-8 to U+FFFD and collapses names that then collide, so it refuses an
// authored string that is not valid UTF-8 (#894). The setters and
// NewDocument refuse such strings first; this covers a future path that
// bypasses them. Every string site in Config, found by reflection, is tried.
func TestRenderCanonicalRefusesNonUTF8Authored(t *testing.T) {
	baseline := func() *Config {
		return &Config{
			Providers: map[string]ProviderConfig{"p": {BaseURL: "http://localhost:1", APIKey: "syn-key",
				APIFormat: "openai-compat", CacheAffinity: "openai"}},
			Models: map[string]ModelConfig{"r": {Name: "m", Provider: "p", Description: "d", Type: "dense",
				Parameters: "7B", Capabilities: []string{"chat"}, Fallbacks: []string{"r2"}, ThinkMode: "toggle",
				ThinkTags: &ThinkTagsConfig{Open: "<t>", Close: "</t>"}, Options: &SamplingOptions{}, Price: &ModelPrice{}}},
			Defaults: map[string]string{"agent": "r"},
			Golem:    &GolemDefaults{DispatchRole: "r", DelegateRole: "r", EscalationProfile: "curated/local"},
		}
	}
	if _, err := renderCanonical([]byte("{}"), baseline()); err != nil {
		t.Fatalf("baseline render: %v", err)
	}
	var got []string
	for n := 0; ; n++ {
		cfg, k := baseline(), n
		path, ok := setNthAuthoredString(reflect.ValueOf(cfg).Elem(), "", &k, "<SYNMARK\xff>")
		if !ok {
			break
		}
		got = append(got, path)
		t.Run(path, func(t *testing.T) {
			_, err := renderCanonical([]byte("{}"), cfg)
			assertDiag(t, err, CodeRenderError, SubjectNone, "")
			if !strings.Contains(err.Error(), "invalid UTF-8") {
				t.Fatalf("error = %q, want it to name invalid UTF-8", err)
			}
			assertNoEcho(t, err, "SYNMARK")
		})
	}
	want := authoredStringPaths(t, reflect.TypeOf(Config{}), "")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("string sites tried %v, want every authored string %v: populate the baseline", got, want)
	}

	t.Run("save leaves the file untouched", func(t *testing.T) {
		path := writeTempConfig(t, nonUTF8Fixture)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		d, err := LoadDocument(path)
		if err != nil {
			t.Fatal(err)
		}
		// Simulates a setter that skipped its check: saved, "p\xff" would
		// become "p\uFFFD" and replace the existing provider of that name.
		d.authored.Providers["p\xff"] = ProviderConfig{BaseURL: "http://localhost:9"}
		assertDiag(t, d.SaveReplace(path, d.Revision()), CodeRenderError, SubjectNone, "")
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("a refused save changed the file")
		}
	})
}

// Regression for #912: ProviderConfig.Timeout uses omitzero so saving a
// Document does not materialize "timeout": "0s" onto untouched providers that
// omitted the key, while explicit non-zero timeouts survive and explicit "0s"
// normalizes to absent (same 5m default).
func TestSaveOmitsZeroProviderTimeout(t *testing.T) {
	raw := `{
  "providers": {
    "omitted": {"base_url": "http://localhost:11434"},
    "explicit_zero": {"base_url": "http://localhost:11435", "timeout": "0s"},
    "explicit_set": {"base_url": "http://localhost:11436", "timeout": "30s"}
  },
  "models": {
    "a": {"name": "m1", "provider": "omitted", "type": "dense"},
    "b": {"name": "m2", "provider": "explicit_set", "type": "dense"}
  },
  "defaults": {"chat": "a"}
}`
	d := loadTestDoc(t, raw)
	path := d.Origin().Path

	// Mutate something unrelated to providers (a default route).
	if err := d.BindUseCase("chat", "b"); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}

	savedProviders := func(t *testing.T, file string) map[string]map[string]json.RawMessage {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var top struct {
			Providers map[string]map[string]json.RawMessage `json:"providers"`
		}
		if err := json.Unmarshal(data, &top); err != nil {
			t.Fatalf("unmarshal saved json: %v", err)
		}
		return top.Providers
	}

	assertSaved := func(t *testing.T, file string) {
		t.Helper()
		providers := savedProviders(t, file)
		if rawTimeout, has := providers["omitted"]["timeout"]; has {
			t.Fatalf("untouched provider materialized timeout: %s", rawTimeout)
		}
		if rawTimeout, has := providers["explicit_zero"]["timeout"]; has {
			t.Fatalf("explicit 0s provider kept timeout: %s", rawTimeout)
		}
		got, has := providers["explicit_set"]["timeout"]
		if !has || string(got) != `"30s"` {
			t.Fatalf("explicit_set timeout = %s (present=%v), want \"30s\"", got, has)
		}

		reloaded, err := Load(file)
		if err != nil {
			t.Fatalf("reload saved config: %v", err)
		}
		if got := reloaded.Provider("omitted").Timeout.Duration; got != 5*time.Minute {
			t.Fatalf("reloaded omitted default timeout = %v, want 5m", got)
		}
		if got := reloaded.Provider("explicit_zero").Timeout.Duration; got != 5*time.Minute {
			t.Fatalf("reloaded explicit_zero default timeout = %v, want 5m", got)
		}
		if got := reloaded.Provider("explicit_set").Timeout.Duration; got != 30*time.Second {
			t.Fatalf("reloaded explicit_set timeout = %v, want 30s", got)
		}
	}

	t.Run("SaveReplace", func(t *testing.T) {
		assertSaved(t, path)
	})

	t.Run("SaveNew", func(t *testing.T) {
		newPath := filepath.Join(t.TempDir(), "new.json")
		if err := d.SaveNew(newPath); err != nil {
			t.Fatal(err)
		}
		assertSaved(t, newPath)
	})

	t.Run("Marshal", func(t *testing.T) {
		b, err := json.Marshal(ProviderConfig{BaseURL: "http://localhost:1"})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(`"timeout"`)) {
			t.Fatalf("marshaled zero-timeout ProviderConfig contains timeout: %s", b)
		}
	})

	// Clearing a set timeout through the edit path must delete the key, not
	// leave the raw "30s" behind: struct levels of the merge mirror authored
	// known keys, so an omitted key counts as deleted.
	t.Run("UpdateProviderClearsTimeout", func(t *testing.T) {
		// A fresh document: SaveNew above moved d's origin to another file.
		fresh := loadTestDoc(t, raw)
		freshPath := fresh.Origin().Path
		spec, err := fresh.AuthoredProvider("explicit_set")
		if err != nil {
			t.Fatal(err)
		}
		spec.Timeout = Duration{}
		if err := fresh.UpdateProvider("explicit_set", spec); err != nil {
			t.Fatal(err)
		}
		if err := fresh.SaveReplace(freshPath, fresh.Revision()); err != nil {
			t.Fatal(err)
		}
		if rawTimeout, has := savedProviders(t, freshPath)["explicit_set"]["timeout"]; has {
			t.Fatalf("cleared timeout still saved: %s", rawTimeout)
		}
		reloaded, err := Load(freshPath)
		if err != nil {
			t.Fatalf("reload saved config: %v", err)
		}
		if got := reloaded.Provider("explicit_set").Timeout.Duration; got != 5*time.Minute {
			t.Fatalf("reloaded cleared timeout = %v, want 5m", got)
		}
	})
}

// Same class as #912: Config.Models and Config.Defaults use omitempty so a
// save never adds an empty "models" or "defaults" section the file did not
// have; an explicit empty section normalizes to absent, and a populated one
// survives.
func TestSaveOmitsEmptyTopLevelSections(t *testing.T) {
	const provider = `"providers": {"p": {"base_url": "http://localhost:1"}}`
	cases := []struct {
		name string
		raw  string
		want map[string]bool // top-level section -> present after save
	}{
		{"absent", `{` + provider + `}`,
			map[string]bool{"models": false, "defaults": false}},
		{"explicit empty", `{` + provider + `, "models": {}, "defaults": {}}`,
			map[string]bool{"models": false, "defaults": false}},
		{"populated", `{` + provider + `, "models": {"a": {"name": "m", "provider": "p", "type": "dense"}}, "defaults": {"chat": "a"}}`,
			map[string]bool{"models": true, "defaults": true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := loadTestDoc(t, tc.raw)
			replacePath := d.Origin().Path
			if err := d.SaveReplace(replacePath, d.Revision()); err != nil {
				t.Fatal(err)
			}
			newPath := filepath.Join(t.TempDir(), "new.json")
			if err := d.SaveNew(newPath); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{replacePath, newPath} {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var top map[string]json.RawMessage
				if err := json.Unmarshal(data, &top); err != nil {
					t.Fatalf("unmarshal saved json: %v", err)
				}
				for section, want := range tc.want {
					if got, has := top[section]; has != want {
						t.Fatalf("%s: %q present=%v (%s), want present=%v", filepath.Base(file), section, has, got, want)
					}
				}
				if _, err := Load(file); err != nil {
					t.Fatalf("reload %s: %v", filepath.Base(file), err)
				}
			}
		})
	}

	t.Run("Marshal", func(t *testing.T) {
		b, err := json.Marshal(Config{Providers: map[string]ProviderConfig{"p": {BaseURL: "http://localhost:1"}}})
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(`"models"`)) || bytes.Contains(b, []byte(`"defaults"`)) {
			t.Fatalf("marshaled Config with empty sections contains them: %s", b)
		}
	})
}
