package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/rag"
)

func TestSourceAddKeepsOriginalFailureAfterFileChanges(t *testing.T) {
	const body = "source read before embedding"
	for _, tc := range []struct {
		name string
		stop func(context.CancelFunc) error
		want string
	}{
		{"canceled", func(cancel context.CancelFunc) error {
			cancel()
			return context.Canceled
		}, "interrupted"},
		{"unknown embed error", func(context.CancelFunc) error {
			return errors.New("embedding failed")
		}, "the source could not be indexed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, _ := sourceTestDeps(t, "test/space")
			root := t.TempDir()
			path := filepath.Join(root, "notes")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			embed := deps.embedder
			deps.embedder = rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
				for _, input := range inputs {
					if strings.Contains(input, body) {
						if err := os.WriteFile(path, []byte{0xff}, 0o600); err != nil {
							t.Fatal(err)
						}
						return rag.EmbedResult{}, tc.stop(cancel)
					}
				}
				return embed.Embed(ctx, model, inputs)
			})
			var out, errOut bytes.Buffer
			err := runSourceWith(ctx, []string{"add", "-root", root, path}, nil, &out, &errOut, deps)
			if want := "golem source add: indexing failed: " + tc.want + "\n"; !errors.Is(err, errSourceFailed) || out.Len() != 0 || errOut.String() != want {
				t.Fatalf("err=%v stdout=%q stderr=%q, want %q", err, out.String(), errOut.String(), want)
			}
		})
	}
}

func TestSourceFailurePreservesPrimaryValidation(t *testing.T) {
	validation := &rag.ManagedSourceError{Problem: rag.ManagedSourceInvalidUTF8}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"status write timed out", errors.Join(validation, context.DeadlineExceeded), "the source could not be reindexed; the source is not valid UTF-8, as a managed source must be"},
		{"canceled", errors.Join(context.Canceled, validation), "interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sourceFailureText(tc.err, true); got != tc.want {
				t.Errorf("sourceFailureText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSourceReindexDamagedRelativeOrigin(t *testing.T) {
	t.Chdir(t.TempDir())
	deps, _ := sourceTestDeps(t, "test/space")
	root := t.TempDir()
	original := filepath.Join(root, "notes")
	if err := os.WriteFile(original, []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := addTestDoc(t, deps, root, original)
	_, dbPath, workspaceID, err := sourceWorkspace(root, deps.getenv)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := resolveActiveGeneration(t.Context(), dbPath, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", gen.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE managed_documents SET origin = 'notes' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// This CWD file is unrelated to the stored source.
	if err := os.WriteFile("notes", []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err = runSourceWith(t.Context(), []string{"reindex", "-root", root, id}, nil, &out, &errOut, deps)
	const want = "golem source reindex: indexing failed: the source could not be reindexed; the stored file path is not absolute; remove and re-add the source\n"
	if !errors.Is(err, errSourceFailed) || out.Len() != 0 || errOut.String() != want {
		t.Fatalf("err=%v stdout=%q stderr=%q, want %q", err, out.String(), errOut.String(), want)
	}
}
