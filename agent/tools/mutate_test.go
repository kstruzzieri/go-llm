package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
)

func TestContentHashDistinctFromAbsent(t *testing.T) {
	if ContentHash([]byte("")) == absentHash {
		t.Fatal("hash of empty content must differ from the absent sentinel")
	}
	if ContentHash([]byte("a")) == ContentHash([]byte("b")) {
		t.Fatal("different content must hash differently")
	}
	h1 := ContentHash([]byte("a"))
	h2 := ContentHash([]byte("a"))
	if h1 != h2 {
		t.Fatal("hash must be stable")
	}
}

func TestUnifiedDiffNewFile(t *testing.T) {
	d := unifiedDiff("a.txt", nil, []byte("one\ntwo\n"), false)
	if !strings.Contains(d, "new file: a.txt") || !strings.Contains(d, "+one") || !strings.Contains(d, "+two") {
		t.Fatalf("new-file diff wrong:\n%s", d)
	}
}

func TestUnifiedDiffEmpty(t *testing.T) {
	d := unifiedDiff("a.txt", []byte("one\ntwo\n"), nil, true)
	if !strings.Contains(d, "empty file: a.txt") || !strings.Contains(d, "-one") {
		t.Fatalf("empty diff wrong:\n%s", d)
	}
}

func TestUnifiedDiffChangeTrimsCommon(t *testing.T) {
	before := []byte("ctx1\nold\nctx2\n")
	after := []byte("ctx1\nnew\nctx2\n")
	d := unifiedDiff("a.txt", before, after, true)
	if !strings.Contains(d, "-old") || !strings.Contains(d, "+new") {
		t.Fatalf("change diff missing -/+ lines:\n%s", d)
	}
	if strings.Contains(d, "-ctx1") || strings.Contains(d, "+ctx1") {
		t.Fatalf("common prefix must not be marked changed:\n%s", d)
	}
}

func TestPendingPlanStoreConsumeByArgsHash(t *testing.T) {
	var base mutatingBase
	ctx := context.Background()
	pp := pendingPlan{path: "a.txt", afterContent: []byte("x")}
	base.store(ctx, "HASH1", pp)
	if _, ok := base.consume(ctx, "WRONG"); ok {
		t.Fatal("consume with wrong hash must fail")
	}
	got, ok := base.consume(ctx, "HASH1")
	if !ok || got.path != "a.txt" {
		t.Fatalf("consume HASH1: ok=%v got=%+v", ok, got)
	}
	if _, ok := base.consume(ctx, "HASH1"); ok {
		t.Fatal("second consume must fail (plan cleared)")
	}
}

func TestUnifiedDiffIdenticalNoChangeLines(t *testing.T) {
	d := unifiedDiff("a.txt", []byte("x\ny\n"), []byte("x\ny\n"), true)
	for _, ln := range strings.Split(d, "\n") {
		if strings.HasPrefix(ln, "+") || strings.HasPrefix(ln, "-") {
			// the +++/--- header lines are allowed; only single +/- change lines are not
			if !strings.HasPrefix(ln, "+++") && !strings.HasPrefix(ln, "---") {
				t.Fatalf("identical inputs produced a change line: %q\nfull:\n%s", ln, d)
			}
		}
	}
}

func TestNewMutatingTools(t *testing.T) {
	ws := mustWorkspace(t, t.TempDir())
	tools := NewMutatingTools(ws, nil)
	want := map[string]bool{"write_file": false, "edit_file": false}
	for _, tl := range tools {
		name := tl.Spec().Name
		if _, ok := want[name]; !ok {
			t.Fatalf("unexpected tool %q", name)
		}
		want[name] = true
		if e := tl.Effect(); e.Class != agent.Write || e.Approval != agent.ApprovalOnWrite {
			t.Fatalf("%q Effect = %+v, want Write/ApprovalOnWrite", name, e)
		}
		if _, ok := tl.(agent.PlanningTool); !ok {
			t.Fatalf("%q must implement PlanningTool", name)
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("missing %q", name)
		}
	}
}

// --- #443 Task 8: tracked after-mode validation ---

func TestMutationRecordTrackedModeValidation(t *testing.T) {
	base := MutationRecord{Path: "a.txt", AfterHash: ContentHash([]byte("x"))}
	cases := []struct {
		name    string
		mut     func(*MutationRecord)
		wantErr bool
	}{
		{"legacy zero-value ok", func(r *MutationRecord) {}, false},
		{"tracked create rwx ok", func(r *MutationRecord) { r.TrackedMode = true; r.AfterMode = 0o640 }, false},
		{"after-mode without tracking", func(r *MutationRecord) { r.AfterMode = 0o640 }, true},
		{"tracked on update", func(r *MutationRecord) { r.TrackedMode = true; r.AfterMode = 0o640; r.Existed = true }, true},
		{"tracked with setuid", func(r *MutationRecord) { r.TrackedMode = true; r.AfterMode = 0o640 | fs.ModeSetuid }, true},
		{"tracked with sticky", func(r *MutationRecord) { r.TrackedMode = true; r.AfterMode = 0o640 | fs.ModeSticky }, true},
		{"tracked with type bit", func(r *MutationRecord) { r.TrackedMode = true; r.AfterMode = 0o640 | fs.ModeDir }, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := base
			tc.mut(&rec)
			wrote := false
			toolErr, internalErr := runJournaledWrite(context.Background(), nil, nil, rec, func() error {
				wrote = true
				return nil
			})
			if internalErr != nil {
				t.Fatalf("internal error: %v", internalErr)
			}
			if tc.wantErr {
				if toolErr == nil {
					t.Fatal("invalid tracked-mode record must be rejected before the write")
				}
				if wrote {
					t.Fatal("rejected record must not write")
				}
				return
			}
			if toolErr != nil {
				t.Fatalf("valid record rejected: %v", toolErr)
			}
			if !wrote {
				t.Fatal("valid record must write")
			}
		})
	}
}

func TestReadFileWithModeForUndo(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	data, mode, err := ws.ReadFileWithModeForUndo("f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "data" || mode.Perm() != 0o640 || mode&fs.ModeType != 0 {
		t.Fatalf("data=%q mode=%v", data, mode)
	}
	// Same containment semantics as ReadFileForUndo: a symlink is refused.
	if err := os.Symlink("f.txt", filepath.Join(root, "ln")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.ReadFileWithModeForUndo("ln"); err == nil {
		t.Fatal("symlink must be refused")
	}
	if _, _, err := ws.ReadFileWithModeForUndo("missing.txt"); !os.IsNotExist(err) {
		t.Fatalf("missing file must report IsNotExist, got %v", err)
	}
}

func TestHashFileWithMode(t *testing.T) {
	root := t.TempDir()
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, content string }{
		{"empty", ""},
		{"text", "abc"},
		{"multichunk binary", strings.Repeat("\x00\xff\x01data", 64*1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(root, "file")
			if err := os.WriteFile(path, []byte(tc.content), 0o640); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			hash, mode, err := ws.HashFileWithMode("file")
			if err != nil || hash != ContentHash([]byte(tc.content)) || mode != before.Mode() {
				t.Fatalf("hash=%q mode=%v err=%v, want full content digest and mode %v", hash, mode, err, before.Mode())
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != tc.content {
				t.Fatalf("hash changed file content: %v", err)
			}
		})
	}
	if _, _, err := ws.HashFileWithMode("missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file error = %v", err)
	}
	ws.guard = func(string, bool) error { return errors.New("denied") }
	if _, _, err := ws.HashFileWithMode("file"); !errors.Is(err, errScopeDenied) {
		t.Fatalf("scope guard error = %v", err)
	}
}

// TestWritePreviewHeadersExact drives the real write_file and edit_file Plan
// and pins the whole preview, header included. The path is quoted once, inside
// unifiedDiff: an ordinary path stays bare, a spaced or newline-bearing path
// becomes one quoted token on one line, and never a doubly quoted one.
func TestWritePreviewHeadersExact(t *testing.T) {
	plan := func(t *testing.T, tool agent.PlanningTool, args any) string {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		p, err := tool.Plan(context.Background(), raw)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		return p.Preview
	}
	seed := func(t *testing.T, root, rel string) {
		t.Helper()
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("old\n"), 0o644); err != nil {
			t.Skipf("filesystem refuses the name %q: %v", rel, err)
		}
	}
	cases := []struct {
		name, path string
		seeded     bool
		want       string
	}{
		{"ordinary overwrite", "a/b.go", true, "--- a/b.go\n+++ a/b.go\n-old\n+new\n"},
		{"spaced overwrite", "my file.txt", true, "--- \"my file.txt\"\n+++ \"my file.txt\"\n-old\n+new\n"},
		{"LF overwrite", "a\nb.txt", true, "--- \"a\\nb.txt\"\n+++ \"a\\nb.txt\"\n-old\n+new\n"},
		{"quoted escape overwrite", `"a\nb.txt"`, true, "--- \"\\\"a\\\\nb.txt\\\"\"\n+++ \"\\\"a\\\\nb.txt\\\"\"\n-old\n+new\n"},
		{"ordinary new file", "a/b.go", false, "new file: a/b.go\n+new\n"},
		{"LF new file", "a\nb.txt", false, "new file: \"a\\nb.txt\"\n+new\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, tc.path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.seeded {
				seed(t, root, tc.path)
			}
			got := plan(t, NewWriteFile(mustWorkspace(t, root), nil), map[string]string{"path": tc.path, "content": "new\n"})
			// containment: PREVIEW-PROFILE
			if got != tc.want {
				t.Fatalf("write_file preview:\n got %q\nwant %q", got, tc.want)
			}
			if tc.seeded {
				got := plan(t, NewEditFile(mustWorkspace(t, root), nil), map[string]string{"path": tc.path, "old_string": "old", "new_string": "new"})
				if got != tc.want {
					t.Fatalf("edit_file preview:\n got %q\nwant %q", got, tc.want)
				}
			}
		})
	}
	t.Run("emptied file", func(t *testing.T) {
		root := t.TempDir()
		seed(t, root, "my file.txt")
		got := plan(t, NewWriteFile(mustWorkspace(t, root), nil), map[string]string{"path": "my file.txt", "content": ""})
		if want := "empty file: \"my file.txt\"\n-old\n"; got != want {
			t.Fatalf("emptied preview:\n got %q\nwant %q", got, want)
		}
	})
}
