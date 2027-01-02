package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExactFileGrantKeyDerivationAndStability(t *testing.T) {
	t.Parallel()
	root1 := t.TempDir()
	root2 := t.TempDir()
	for _, r := range []string{root1, root2} {
		if err := os.Mkdir(filepath.Join(r, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(r, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r, "a.go"), []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r, "b.go"), []byte("package b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r, "sub", "c.go"), []byte("package sub\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ws1, err := NewWorkspace(root1)
	if err != nil {
		t.Fatal(err)
	}
	ws2, err := NewWorkspace(root2)
	if err != nil {
		t.Fatal(err)
	}

	wf1 := NewWriteFile(ws1, nil)
	ef1 := NewEditFile(ws1, nil)
	wf2 := NewWriteFile(ws2, nil)

	writeA, err := wf1.Plan(context.Background(), json.RawMessage(`{"path":"a.go","content":"package a2\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(a.go): %v", err)
	}
	editA, err := ef1.Plan(context.Background(), json.RawMessage(`{"path":"./a.go","old_string":"package a","new_string":"package a2"}`))
	if err != nil {
		t.Fatalf("EditFile.Plan(./a.go): %v", err)
	}
	writeB, err := wf1.Plan(context.Background(), json.RawMessage(`{"path":"b.go","content":"package b2\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(b.go): %v", err)
	}
	writeSubC, err := wf1.Plan(context.Background(), json.RawMessage(`{"path":"sub/c.go","content":"package sub2\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(sub/c.go): %v", err)
	}
	writeAOtherWS, err := wf2.Plan(context.Background(), json.RawMessage(`{"path":"a.go","content":"package a2\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(ws2 a.go): %v", err)
	}

	if writeA.ApprovalKey != WriteClassApprovalKey || editA.ApprovalKey != WriteClassApprovalKey {
		t.Fatalf("ApprovalKey write=%q edit=%q, want %q", writeA.ApprovalKey, editA.ApprovalKey, WriteClassApprovalKey)
	}
	if writeA.FileGrant == nil || editA.FileGrant == nil || writeB.FileGrant == nil || writeSubC.FileGrant == nil || writeAOtherWS.FileGrant == nil {
		t.Fatalf("expected non-nil FileGrant on ordinary files")
	}
	if !strings.HasPrefix(writeA.FileGrant.Key, fileApprovalKeyPrefix) {
		t.Fatalf("FileGrant.Key = %q, want prefix %q", writeA.FileGrant.Key, fileApprovalKeyPrefix)
	}
	if writeA.FileGrant.Key != editA.FileGrant.Key {
		t.Fatalf("write_file and edit_file on same canonical path must share FileGrant.Key: %q vs %q", writeA.FileGrant.Key, editA.FileGrant.Key)
	}
	if writeA.FileGrant.Label != "a.go" || editA.FileGrant.Label != "a.go" {
		t.Fatalf("FileGrant.Label write=%q edit=%q, want a.go", writeA.FileGrant.Label, editA.FileGrant.Label)
	}
	if writeSubC.FileGrant.Label != "sub/c.go" {
		t.Fatalf("nested FileGrant.Label = %q, want sub/c.go", writeSubC.FileGrant.Label)
	}
	if writeA.FileGrant.Key == writeB.FileGrant.Key {
		t.Fatal("distinct paths produced identical FileGrant.Key")
	}
	if writeA.FileGrant.Key == writeAOtherWS.FileGrant.Key {
		t.Fatal("same relative path in different workspaces produced identical FileGrant.Key")
	}
}

func TestExactFileGrantEmptyKeySuppression(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"CLAUDE.md":      "@docs/policy.md\n",
		"AGENTS.md":      "rules\n",
		"docs/policy.md": "policy\n",
		"notes.txt":      "hello\n",
	}
	for rel, content := range files {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(rel)), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	wf := NewWriteFile(ws, nil)
	ef := NewEditFile(ws, nil)

	for _, rel := range []string{"CLAUDE.md", "AGENTS.md", "docs/policy.md"} {
		wArgs, _ := json.Marshal(map[string]string{"path": rel, "content": "updated\n"})
		wp, err := wf.Plan(context.Background(), wArgs)
		if err != nil {
			t.Fatalf("WriteFile.Plan(%s): %v", rel, err)
		}
		if wp.ApprovalKey != "" || wp.FileGrant != nil {
			t.Fatalf("WriteFile.Plan(%s) = key:%q fileGrant:%+v, want empty and nil", rel, wp.ApprovalKey, wp.FileGrant)
		}
		eArgs, _ := json.Marshal(map[string]string{"path": rel, "old_string": strings.TrimSpace(files[rel]), "new_string": "updated"})
		ep, err := ef.Plan(context.Background(), eArgs)
		if err != nil {
			t.Fatalf("EditFile.Plan(%s): %v", rel, err)
		}
		if ep.ApprovalKey != "" || ep.FileGrant != nil {
			t.Fatalf("EditFile.Plan(%s) = key:%q fileGrant:%+v, want empty and nil", rel, ep.ApprovalKey, ep.FileGrant)
		}
	}

	// Unverified spelling suppresses both ApprovalKey and FileGrant.
	ws.resolveForKey = func(p string) (string, bool, error) {
		return p, false, nil
	}
	wp, err := wf.Plan(context.Background(), json.RawMessage(`{"path":"notes.txt","content":"new\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(unverified): %v", err)
	}
	if wp.ApprovalKey != "" || wp.FileGrant != nil {
		t.Fatalf("unverified spelling = key:%q fileGrant:%+v, want empty and nil", wp.ApprovalKey, wp.FileGrant)
	}

	// Incomplete harness reference scan suppresses both ApprovalKey and FileGrant.
	ws.resolveForKey = nil
	ws.harnessMaxEntries = 1
	wp, err = wf.Plan(context.Background(), json.RawMessage(`{"path":"notes.txt","content":"new\n"}`))
	if err != nil {
		t.Fatalf("WriteFile.Plan(incomplete scan): %v", err)
	}
	if wp.ApprovalKey != "" || wp.FileGrant != nil {
		t.Fatalf("incomplete scan = key:%q fileGrant:%+v, want empty and nil", wp.ApprovalKey, wp.FileGrant)
	}
}

func TestHarnessKeyLostTargetRecheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		initialRel  string
		mutatedRel  string
		mutatedVer  bool
		wantRefusal bool
	}{
		{
			name:        "unchanged canonical target succeeds",
			initialRel:  "dir/a.go",
			mutatedRel:  "dir/a.go",
			mutatedVer:  true,
			wantRefusal: false,
		},
		{
			name:        "canonical path swap between Plan and Invoke fails closed",
			initialRel:  "dir/a.go",
			mutatedRel:  "dir/b.go",
			mutatedVer:  true,
			wantRefusal: true,
		},
		{
			name:        "case-spelling drift between Plan and Invoke fails closed",
			initialRel:  "dir/a.go",
			mutatedRel:  "dir/A.go",
			mutatedVer:  true,
			wantRefusal: true,
		},
		{
			name:        "directory rename drift between Plan and Invoke fails closed",
			initialRel:  "dir/a.go",
			mutatedRel:  "Dir/a.go",
			mutatedVer:  true,
			wantRefusal: true,
		},
		{
			name:        "unverified spelling between Plan and Invoke fails closed",
			initialRel:  "dir/a.go",
			mutatedRel:  "dir/a.go",
			mutatedVer:  false,
			wantRefusal: true,
		},
	}

	for _, tc := range cases {
		t.Run("write_file/"+tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "dir", "a.go"), []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ws, err := NewWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			curRel, curVer := tc.initialRel, true
			ws.resolveForKey = func(string) (string, bool, error) {
				return curRel, curVer, nil
			}
			wf := NewWriteFile(ws, nil)
			raw := json.RawMessage(`{"path":"dir/a.go","content":"new\n"}`)
			plan, err := wf.Plan(context.Background(), raw)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if plan.FileGrant == nil {
				t.Fatal("expected FileGrant on initial Plan")
			}

			curRel, curVer = tc.mutatedRel, tc.mutatedVer
			res, err := wf.Invoke(context.Background(), raw)
			if err != nil {
				t.Fatalf("Invoke error: %v", err)
			}
			if tc.wantRefusal {
				if !res.IsError || !strings.Contains(res.Content, harnessKeyLostMsg) {
					t.Fatalf("Invoke = %+v, want refusal %q", res, harnessKeyLostMsg)
				}
				got, _ := os.ReadFile(filepath.Join(root, "dir", "a.go"))
				if string(got) != "old\n" {
					t.Fatalf("file was mutated despite target drift: %q", string(got))
				}
			} else if res.IsError {
				t.Fatalf("Invoke unexpectedly failed: %+v", res)
			}
		})

		t.Run("edit_file/"+tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "dir", "a.go"), []byte("old\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ws, err := NewWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			curRel, curVer := tc.initialRel, true
			ws.resolveForKey = func(string) (string, bool, error) {
				return curRel, curVer, nil
			}
			ef := NewEditFile(ws, nil)
			raw := json.RawMessage(`{"path":"dir/a.go","old_string":"old","new_string":"new"}`)
			plan, err := ef.Plan(context.Background(), raw)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if plan.FileGrant == nil {
				t.Fatal("expected FileGrant on initial Plan")
			}

			curRel, curVer = tc.mutatedRel, tc.mutatedVer
			res, err := ef.Invoke(context.Background(), raw)
			if err != nil {
				t.Fatalf("Invoke error: %v", err)
			}
			if tc.wantRefusal {
				if !res.IsError || !strings.Contains(res.Content, harnessKeyLostMsg) {
					t.Fatalf("Invoke = %+v, want refusal %q", res, harnessKeyLostMsg)
				}
				got, _ := os.ReadFile(filepath.Join(root, "dir", "a.go"))
				if string(got) != "old\n" {
					t.Fatalf("file was mutated despite target drift: %q", string(got))
				}
			} else if res.IsError {
				t.Fatalf("Invoke unexpectedly failed: %+v", res)
			}
		})
	}
}
