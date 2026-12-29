//go:build go_llm_scratch_test && (darwin || linux)

package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScratchPromotionFixtureCaptureDrift(t *testing.T) {
	root := t.TempDir()
	journal := &recordingJournal{}
	file := ScratchFixtureFile{Path: "a", Mode: 0o600, Data: []byte("before")}
	f, err := NewScratchPromotionFixture(t.Context(), root, journal, file)
	if err != nil {
		t.Fatal(err)
	}
	raw := promoteArgs(f.ID, file.Path)
	if _, err := f.Tool.Plan(t.Context(), raw); err != nil {
		t.Fatal(err)
	}

	// Keep the ID and path claimable. A fresh store lookup would now show
	// the wrong bytes, and only the outcome digest should stop Invoke.
	store := f.Tool.rt.store
	out, _ := store.get(f.ID)
	out.changes[0].data = []byte("edited")
	out.changes[0].hash = ContentHash(out.changes[0].data)
	store.delete(f.ID)
	store.beginPending(f.ID)
	store.completePending(f.ID, out)

	if got, ok := f.Pending(t.Context(), raw); !ok || string(got.Data) != "before" || got.Hash != ContentHash(file.Data) {
		t.Fatal("review must come from the pending plan")
	}
	res, err := f.Tool.Invoke(t.Context(), raw)
	if err != nil || !res.IsError || !strings.Contains(res.Content, "changed since approval") {
		t.Fatalf("expected capture digest refusal: %v, %v", res, err)
	}
	if _, err := os.Lstat(filepath.Join(root, file.Path)); !errors.Is(err, os.ErrNotExist) || len(journal.records) != 0 {
		t.Fatal("changed capture must not install or commit")
	}
}

func TestScratchPromotionFixtureRefusals(t *testing.T) {
	files := []ScratchFixtureFile{{Path: "a", Mode: 0o600, Data: []byte("text")}}
	for i := range scratchDefaultMaxChangedFiles {
		files = append(files, ScratchFixtureFile{Path: fmt.Sprint("b", i), Mode: 0o600})
	}
	for _, tc := range []struct {
		name  string
		files []ScratchFixtureFile
	}{
		{"missing", []ScratchFixtureFile{{Path: "other", Mode: 0o600}}},
		{"binary", []ScratchFixtureFile{{Path: "a", Mode: 0o600, Data: []byte{0}}}},
		{"truncated", files},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := NewScratchPromotionFixture(t.Context(), t.TempDir(), &recordingJournal{}, tc.files...)
			if err != nil {
				t.Fatal(err)
			}
			raw := promoteArgs(f.ID, "a")
			if _, err := f.Tool.Plan(t.Context(), raw); err == nil {
				t.Fatal("plan should refuse")
			}
			if _, ok := f.Pending(t.Context(), raw); ok {
				t.Fatal("refused plan exposed a review")
			}
		})
	}
}
