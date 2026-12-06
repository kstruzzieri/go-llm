//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO with no writer where a managed file was: rag refuses it without
// opening it, and golem's check must not block on it either (it holds the
// writer lease meanwhile); the line names the regular-file requirement
// (#917 B7).
func TestSourceReindexFIFO(t *testing.T) {
	deps, _ := sourceTestDeps(t, "test/space")
	root := t.TempDir()
	doc := filepath.Join(root, "notes.md")
	if err := os.WriteFile(doc, []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := addTestDoc(t, deps, root, doc)
	if err := os.Remove(doc); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(doc, 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runSourceWith(context.Background(), []string{"reindex", "-root", root, id}, strings.NewReader(""), &out, &errOut, deps)
	}()
	select {
	case err := <-done:
		const want = "golem source reindex: indexing failed: the source could not be reindexed; the source is no longer a regular file; remove and re-add the source\n"
		if !errors.Is(err, errSourceFailed) || out.Len() != 0 || errOut.String() != want {
			t.Fatalf("err=%v stdout=%q stderr=\n%q\nwant\n%q", err, out.String(), errOut.String(), want)
		}
	case <-time.After(30 * time.Second):
		// Unblock the reader so the test process can exit.
		if f, err := os.OpenFile(doc, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("reindex blocked on the FIFO")
	}
}
