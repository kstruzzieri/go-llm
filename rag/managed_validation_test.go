package rag

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func requireManagedValidation(t *testing.T, err error, text string, problem ManagedSourceProblem) {
	t.Helper()
	if err == nil || err.Error() != text {
		t.Fatalf("error = %v, want %q", err, text)
	}
	var validation *ManagedSourceError
	typed := errors.As(err, &validation)
	if problem == 0 {
		if typed {
			t.Fatalf("unexpected source validation for %q: %v", text, validation.Problem)
		}
	} else if !typed || validation.Problem != problem {
		t.Fatalf("source validation = %#v, want problem %v", validation, problem)
	}
}

func TestManagedTextValidationReasons(t *testing.T) {
	managed, _, _ := newManagedTestService(t, &managedTestEmbedder{vectorSpaceID: "test/v1"})
	const invalid = "rag: ingest text: input must be valid UTF-8"
	const oversized = "rag: ingest text: input exceeds managed size limit"
	for _, tc := range []struct {
		test, name, content, text string
		problem                   ManagedSourceProblem
	}{
		{"invalid content", "name", "\xff", invalid, ManagedSourceInvalidUTF8},
		{"invalid name", "\xff", "content", invalid, 0},
		{"oversized content", "name", strings.Repeat("a", MaxManagedDocumentBytes+1), oversized, ManagedSourceTooLarge},
		{"oversized name", strings.Repeat("a", MaxManagedMetadataBytes+1), "content", oversized, 0},
	} {
		t.Run(tc.test, func(t *testing.T) {
			_, err := managed.IngestText(t.Context(), tc.name, tc.content, DocumentOptions{})
			requireManagedValidation(t, err, tc.text, tc.problem)
		})
	}
}

func TestManagedFileValidationPreservesFailureRecord(t *testing.T) {
	managed, _, store := newManagedTestService(t, &managedTestEmbedder{vectorSpaceID: "test/v1"})
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(path, []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := managed.IngestFile(t.Context(), path, DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte{0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = managed.IngestFile(t.Context(), path, DocumentOptions{})
	requireManagedValidation(t, err, fmt.Sprintf("rag: ingest file %q: content must be valid UTF-8", path), ManagedSourceInvalidUTF8)
	_, err = managed.IngestFile(t.Context(), dir, DocumentOptions{})
	requireManagedValidation(t, err, fmt.Sprintf("rag: ingest file %q: not a regular file", dir), ManagedSourceNotRegular)

	reindex := func(want string, problem ManagedSourceProblem) {
		t.Helper()
		got, err := managed.ReindexDocument(t.Context(), doc.ID)
		requireManagedValidation(t, err, want, problem)
		if stored := requireManagedDocument(t, managed, doc.ID); got.LastError != want || stored.LastError != want {
			t.Fatalf("reindex last_error = %q in result, %q in storage, want %q", got.LastError, stored.LastError, want)
		}
	}
	reindex(fmt.Sprintf("rag: read managed file %q: content must be valid UTF-8", path), ManagedSourceInvalidUTF8)
	const relative = "notes.txt"
	if _, err := store.db.ExecContext(t.Context(), "UPDATE managed_documents SET origin = ? WHERE id = ?", relative, doc.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = managed.ReindexDocument(ctx, doc.ID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reindex = %v, want context.Canceled", err)
	}
	reindex(`rag: read managed file "notes.txt": managed file path "notes.txt" is not absolute`, ManagedSourceRelativePath)
}
