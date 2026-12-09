package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/kstruzzieri/go-llm/rag"
)

func TestSourceWorkspaceFailureAtCLI(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing-workspace")
	_, pathErr := filepath.EvalSymlinks(root)
	if !errors.Is(pathErr, os.ErrNotExist) {
		t.Fatalf("fixture: %v", pathErr)
	}
	id := strings.Repeat("0", 32)
	for _, args := range [][]string{
		{"list", "-root", root, "-json"},
		{"add", "-root", root, "-text", "-name", "doc"},
		{"rm", "-root", root, id},
		{"reindex", "-root", root, id},
	} {
		t.Run(args[0], func(t *testing.T) {
			exit, stdout, stderr := runFinishedEnv(t, nil, append([]string{"source"}, args...)...)
			want := "golem: source " + args[0] + " failed: the workspace root could not be resolved (" + errnoCause(pathErr) + ")\n"
			if exit != 1 || stdout != "" || stderr != want {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1, empty stdout, stderr %q", exit, stdout, stderr, want)
			}
		})
	}
}

func TestSourceConfigFailureAtCLI(t *testing.T) {
	root := t.TempDir()
	document := filepath.Join(root, "note.txt")
	if err := os.WriteFile(document, []byte("note"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing.json")
	exit, stdout, stderr := runFinishedEnv(t, nil, "source", "add", "-config", missing, "-root", root, document)
	if exit != 1 || stdout != "" || stderr != "golem: source add failed: models.json "+cappedQuotedField(missing)+" could not be read (no such file or directory)\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", exit, stdout, stderr)
	}
}

func TestSourceStdinFailureKeepsCause(t *testing.T) {
	deps, _ := sourceTestDeps(t, "test/space")
	cause := errors.New("synthetic reader detail")
	var out, errOut bytes.Buffer
	err := runSourceWith(t.Context(), []string{"add", "-root", t.TempDir(), "-text", "-name", "doc"}, iotest.ErrReader(cause), &out, &errOut, deps)
	if !errors.Is(err, cause) || err.Error() != "golem source add: read stdin: "+cause.Error() {
		t.Fatalf("source error = %v; want original cause and text", err)
	}
	if exit := finishCLI(err, fatalContext{}, &errOut); exit != 1 || out.Len() != 0 || errOut.String() != "golem: source add failed: stdin could not be read\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", exit, out.String(), errOut.String())
	}
}

func TestSourcePublicationFailureAtCLI(t *testing.T) {
	deps, _ := sourceTestDeps(t, "test/space")
	root := t.TempDir()
	_, dbPath, _, err := sourceWorkspace(root, deps.getenv)
	if err != nil {
		t.Fatal(err)
	}
	pointerTemp := activePointerPath(dbPath) + ".tmp"
	// Occupy the pointer's temp name after generation cleanup, when the
	// document is embedded. This drives the real publication error.
	const body = "source publication fixture"
	embedder := deps.embedder
	deps.embedder = rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		for _, input := range inputs {
			if strings.Contains(input, body) {
				if err := os.MkdirAll(pointerTemp, 0o700); err != nil {
					return rag.EmbedResult{}, err
				}
			}
		}
		return embedder.Embed(ctx, model, inputs)
	})
	var out, errOut bytes.Buffer
	err = runSourceWith(t.Context(), []string{"add", "-root", root, "-text", "-name", "doc"}, strings.NewReader(body), &out, &errOut, deps)
	var pe *os.PathError
	if !errors.As(err, &pe) || pe.Path != pointerTemp {
		t.Fatalf("source error = %v; want pointer publication failure at %q", err, pointerTemp)
	}
	exit := finishCLI(err, fatalContext{}, &errOut)
	want := "golem: source add failed: the index publication could not be confirmed: " + errnoCause(pe) + "\n"
	if exit != 1 || out.Len() != 0 || errOut.String() != want {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1, empty stdout, stderr %q", exit, out.String(), errOut.String(), want)
	}
}
