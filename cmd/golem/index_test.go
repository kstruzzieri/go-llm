package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/secretscan/secrettest"
	"github.com/kstruzzieri/go-llm/rag"
)

var errTestEmbedCmd = errors.New("cmd test embed failure")

func realisticTestVector() []float64 {
	vector := make([]float64, 768)
	vector[0] = 1
	return vector
}

// buildTestIndexer wires a fake embedder (fixed vsid) to a fresh on-disk store.
func buildTestIndexer(t *testing.T, dbPath, vsid string, opts ...rag.IndexerOption) (*rag.SQLiteStore, *rag.Indexer) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := rag.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	emb := rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		vecs := make([][]float64, len(inputs))
		for i := range vecs {
			vecs[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vecs, Model: "nomic", Provider: "ollama", VectorSpaceID: vsid}, nil
	})
	idx, err := rag.NewIndexerWithEmbedder(emb, store, append(opts, rag.WithEmbeddingModel(vsid))...)
	if err != nil {
		t.Fatal(err)
	}
	return store, idx
}

func writeWorkspaceFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func removeSQLiteSidecars(t *testing.T, dbPath string) {
	t.Helper()
	for _, p := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func rewriteEmbeddingsAsLegacyJSON(t *testing.T, dbPath string) {
	t.Helper()
	store, err := rag.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(realisticTestVector())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`UPDATE chunks SET embedding = ?`, string(encoded)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	removeSQLiteSidecars(t, dbPath)
}

func assertNoSQLiteSidecars(t *testing.T, dbPath string) {
	t.Helper()
	for _, p := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s should not exist, stat err=%v", p, err)
		}
	}
}

func assertIndexDBModes(t *testing.T, dbPath string) {
	t.Helper()
	info, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("db mode = %v, want 0600", info.Mode().Perm())
	}
	for _, p := range []string{dbPath + "-wal", dbPath + "-shm"} {
		info, err := os.Stat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", p, info.Mode().Perm())
		}
	}
}

func TestChmodIndexDBFilesRejectsDirectories(t *testing.T) {
	t.Parallel()
	for name, suffix := range map[string]string{"main": "", "wal": "-wal", "shm": "-shm"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dbPath := filepath.Join(t.TempDir(), "index.db")
			dir := dbPath + suffix
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, before.Mode().Perm()) })
			if err := chmodIndexDBFiles(dbPath); err == nil {
				t.Errorf("chmodIndexDBFiles(%q) = nil with directory %q, want error", dbPath, dir)
			}
			after, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode().Perm() != before.Mode().Perm() {
				t.Errorf("chmodIndexDBFiles(%q) changed directory %q mode to %o, want %o", dbPath, dir, after.Mode().Perm(), before.Mode().Perm())
			}
		})
	}
}

func TestChmodIndexDBFilesHardensRegularFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file mode bits are not portable on Windows")
	}
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.WriteFile(dbPath+suffix, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dbPath+suffix, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := chmodIndexDBFiles(dbPath); err != nil {
		t.Fatalf("chmodIndexDBFiles(%q) = %v, want nil", dbPath, err)
	}
	assertIndexDBModes(t, dbPath)
}

func TestExecuteIndex_HappyPath(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "doc.md", "# Doc\n\nbody\n")

	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	store, idx := buildTestIndexer(t, dbPath, "ollama/nomic")
	defer func() { _ = store.Close() }()

	var out bytes.Buffer
	res := executeIndex(context.Background(), indexJob{
		indexer:        idx,
		store:          store,
		root:           root,
		dbPath:         dbPath,
		sidecarPath:    sidecarPath(dbPath),
		workspaceID:    "workspace:k",
		requestedModel: "ollama/nomic",
		out:            &out,
	})
	if res.exitErr != nil {
		t.Fatalf("happy path exitErr = %v", res.exitErr)
	}
	sc, err := readSidecar(sidecarPath(dbPath))
	if err != nil {
		t.Fatalf("sidecar not written: %v", err)
	}
	if sc.Status != "complete" || sc.ErrorCount != 0 {
		t.Errorf("sidecar status/errorCount = %q/%d, want complete/0", sc.Status, sc.ErrorCount)
	}
	if sc.VectorSpaceID != "ollama/nomic" {
		t.Errorf("sidecar vsid = %q, want ollama/nomic (from probe)", sc.VectorSpaceID)
	}
	if sc.WorkspaceID != "workspace:k" {
		t.Errorf("sidecar workspaceID = %q", sc.WorkspaceID)
	}
	assertIndexDBModes(t, dbPath)
	if !strings.Contains(out.String(), "sources") {
		t.Errorf("summary missing source count: %q", out.String())
	}
}

func TestExecuteIndex_PartialExitsNonZeroButWritesSidecar(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "ok.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "bad.go", "package a\n\nfunc B() {}\n")

	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := rag.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	emb := rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		for _, in := range inputs {
			if strings.Contains(in, "func B") {
				return rag.EmbedResult{}, errTestEmbedCmd
			}
		}
		vecs := make([][]float64, len(inputs))
		for i := range vecs {
			vecs[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vecs, Model: "nomic", Provider: "ollama", VectorSpaceID: "ollama/nomic"}, nil
	})
	idx, err := rag.NewIndexerWithEmbedder(emb, store, rag.WithEmbeddingModel("ollama/nomic"))
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	res := executeIndex(context.Background(), indexJob{
		indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k",
		requestedModel: "ollama/nomic", out: &out,
	})
	if res.exitErr == nil {
		t.Fatal("partial run must return a non-nil exitErr")
	}
	sc, err := readSidecar(sidecarPath(dbPath))
	if err != nil {
		t.Fatalf("partial run must still write a sidecar: %v", err)
	}
	if sc.Status != "partial" || sc.ErrorCount != 1 {
		t.Errorf("sidecar = %q/%d, want partial/1", sc.Status, sc.ErrorCount)
	}
}

func TestExecuteIndex_EmptyCorpusNoSidecar(t *testing.T) {
	root := t.TempDir() // no indexable files
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "indexes", "k.db")
	store, idx := buildTestIndexer(t, dbPath, "ollama/nomic")
	defer func() { _ = store.Close() }()

	var out bytes.Buffer
	res := executeIndex(context.Background(), indexJob{
		indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k",
		requestedModel: "ollama/nomic", out: &out,
	})
	if res.exitErr == nil {
		t.Fatal("empty corpus should be a non-zero outcome")
	}
	if _, err := os.Stat(sidecarPath(dbPath)); !os.IsNotExist(err) {
		t.Errorf("empty corpus must not write a sidecar (stat err=%v)", err)
	}
}

func TestRun_DispatchUnknownCommand(t *testing.T) {
	// A non-flag, non-"index" positional arg => unknown command error.
	err := run([]string{"frobnicate"}, os.Stdin, os.Stdout, os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "unknown command") {
		t.Fatalf("want unknown-command error, got %v", err)
	}
}

func indexPolicyCandidate() string { return "ghp_" + strings.Repeat("aB3d", 6) }

func TestExecuteIndex_PolicyOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		mixed, redact, unsafe   bool
		wantSources, wantErrors int
		wantStatus              string
	}{
		{name: "sole skip"},
		{name: "mixed skip", mixed: true, wantSources: 1, wantErrors: 1, wantStatus: "partial"},
		{name: "sole redact", redact: true, wantSources: 1, wantStatus: "complete"},
		{name: "mixed redact", mixed: true, redact: true, wantSources: 2, wantStatus: "complete"},
		{name: "unsafe cleanup", mixed: true, unsafe: true, wantSources: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
			var opts []rag.IndexerOption
			if tc.redact {
				opts = append(opts, rag.WithSensitiveRedaction(rag.SensitiveGitHubToken))
			}
			store, idx := buildTestIndexer(t, dbPath, "ollama/nomic", opts...)
			t.Cleanup(func() { _ = store.Close() })
			path := filepath.Join(root, "sensitive.md")
			writeWorkspaceFile(t, root, "sensitive.md", "old source")
			if err := idx.IndexFile(context.Background(), path); err != nil {
				t.Fatal("seed failed")
			}
			if tc.unsafe {
				if _, err := store.DB().Exec(`CREATE TRIGGER deny_clear BEFORE DELETE ON chunks BEGIN SELECT RAISE(FAIL, 'clear denied'); END`); err != nil {
					t.Fatal(err)
				}
			}
			writeWorkspaceFile(t, root, "sensitive.md", "credential: "+indexPolicyCandidate()+"\n")
			if tc.mixed {
				writeWorkspaceFile(t, root, "safe.md", "safe source")
			}
			var out bytes.Buffer
			res := executeIndex(context.Background(), indexJob{indexer: idx, store: store, root: root, dbPath: dbPath,
				sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k", requestedModel: "ollama/nomic", out: &out})
			if strings.Contains(out.String(), indexPolicyCandidate()) {
				t.Fatal("diagnostic exposed candidate")
			}
			if (res.exitErr == nil) != tc.redact {
				t.Error("exit status does not reflect policy outcome")
			}
			if !tc.redact {
				var policy *rag.IndexPolicyError
				if !errors.As(res.exitErr, &policy) || policy.Outcome.Unsafe != tc.unsafe {
					t.Error("typed policy cause missing")
				}
			}
			stats, err := store.Stats(context.Background())
			if err != nil || stats.TotalSources != tc.wantSources {
				t.Errorf("sources = %d, want %d", stats.TotalSources, tc.wantSources)
			}
			sc, err := readSidecar(sidecarPath(dbPath))
			if tc.wantStatus == "" {
				if !os.IsNotExist(err) {
					t.Error("unusable generation wrote a sidecar")
				}
			} else if err != nil || sc.Status != tc.wantStatus || sc.ErrorCount != tc.wantErrors {
				t.Errorf("sidecar status/count = %q/%d, want %q/%d", sc.Status, sc.ErrorCount, tc.wantStatus, tc.wantErrors)
			}
			if !strings.Contains(out.String(), "index policy:") {
				t.Error("policy counts missing")
			}
		})
	}
}

func TestExecuteIndex_OrdinaryErrorSensitiveFilename(t *testing.T) {
	root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
	store, _ := buildTestIndexer(t, dbPath, "ollama/nomic")
	t.Cleanup(func() { _ = store.Close() })
	name := indexPolicyCandidate() + ".md"
	writeWorkspaceFile(t, root, name, "ordinary content")
	writeWorkspaceFile(t, root, "safe.md", "safe source")
	cause := errors.New("provider failure for " + filepath.Join(root, name))
	emb := rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		if strings.Contains(inputs[0], "ordinary") {
			return rag.EmbedResult{}, cause
		}
		return autoIndexTestEmbedder("ollama/nomic", "").Embed(ctx, model, inputs)
	})
	idx, err := rag.NewIndexerWithEmbedder(emb, store)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res := executeIndex(context.Background(), indexJob{indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k", out: &out})
	if strings.Contains(out.String(), indexPolicyCandidate()) {
		t.Error("ordinary failure diagnostic exposed filename candidate")
	}
	if !errors.Is(res.exitErr, cause) {
		t.Error("ordinary internal cause lost")
	}
}

type indexOutputHook struct {
	bytes.Buffer
	hook func(string)
}

func (w *indexOutputHook) Write(p []byte) (int, error) {
	if w.hook != nil {
		w.hook(string(p))
	}
	return w.Buffer.Write(p)
}

func TestRunIndex_PolicyPublication(t *testing.T) {
	for _, mode := range []string{"partial", "empty", "publication"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			configPath, _ := subcommandHarness(t, "local")
			root := t.TempDir()
			root, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			writeWorkspaceFile(t, root, "secret.md", "previous content")
			if mode != "empty" {
				writeWorkspaceFile(t, root, "safe.md", "safe content")
			}
			args := []string{"-config", configPath, "-root", root}
			var out, errOut bytes.Buffer
			if err := runIndex(context.Background(), args, &out, &errOut); err != nil {
				t.Fatal("seed manual index failed")
			}
			dbPath, workspaceID, err := indexDBPathForWorkspace(os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			before, err := readActivePointer(context.Background(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			writeWorkspaceFile(t, root, "secret.md", "credential: "+indexPolicyCandidate())
			var output indexOutputHook
			if mode == "publication" {
				output.hook = func(text string) {
					if strings.HasPrefix(text, "indexed ") {
						if err := os.Mkdir(activePointerPath(dbPath)+".tmp", 0o700); err != nil {
							t.Error("install publication fault failed")
						}
					}
				}
			}
			errOut.Reset()
			err = runIndex(context.Background(), args, &output, &errOut)
			if !errors.Is(err, errIndexFailed) {
				t.Error("manual policy result lost rendered nonzero sentinel")
			}
			var policy *rag.IndexPolicyError
			if !errors.As(err, &policy) {
				t.Error("manual policy result lost typed cause")
			}
			if strings.Contains(output.String()+errOut.String(), indexPolicyCandidate()) {
				t.Fatal("manual diagnostic exposed candidate")
			}
			pointer, readErr := readActivePointer(context.Background(), dbPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			switch mode {
			case "empty":
				if !pointer.Retired {
					t.Error("sole skip retained active pointer")
				}
			case "publication":
				if pointer != before {
					t.Error("failed publication changed durable pointer")
				}
				if !strings.Contains(output.String()+errOut.String(), "retirement could not be persisted") {
					t.Error("manual durability failure not surfaced")
				}
				var pathErr *os.PathError
				if !errors.As(err, &pathErr) {
					t.Error("joined retirement I/O cause lost")
				}
			case "partial":
				gen, err := resolveActiveGeneration(context.Background(), dbPath, workspaceID)
				if err != nil || gen.id == before.Generation || gen.metadata.Status != "partial" || gen.metadata.ErrorCount != 1 || gen.metadata.SourceCount != 1 {
					t.Error("manual safe partial generation was not published with counts")
				}
			}
		})
	}
}

func TestExecuteIndex_RedactionStateSurvivesEarlyReturns(t *testing.T) {
	for _, mode := range []string{"unchanged", "stats", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
			store, idx := buildTestIndexer(t, dbPath, "ollama/nomic", rag.WithSensitiveRedaction(rag.SensitiveGitHubToken))
			t.Cleanup(func() { _ = store.Close() })
			writeWorkspaceFile(t, root, "secret.md", "credential: "+indexPolicyCandidate())
			if err := idx.IndexFile(context.Background(), filepath.Join(root, "secret.md")); err != nil {
				t.Fatal("seed redaction failed")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out indexOutputHook
			out.hook = func(text string) {
				if !strings.HasPrefix(text, "index policy:") {
					return
				}
				if mode == "stats" {
					_ = store.Close()
				}
				if mode == "cancel" {
					cancel()
				}
			}
			res := executeIndex(ctx, indexJob{indexer: idx, store: store, root: root, dbPath: dbPath,
				sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k", requestedModel: "ollama/nomic", out: &out})
			if !res.policyAffected || res.policyUnsafe {
				t.Error("nil-error redaction lost policy state before early return")
			}
			if (res.exitErr == nil) != (mode == "unchanged") {
				t.Error("redaction exit state incorrect")
			}
			if mode == "cancel" && !errors.Is(res.exitErr, context.Canceled) {
				t.Error("cancellation cause lost")
			}
			if !strings.Contains(out.String(), "1 redacted (1 indexed files)") {
				t.Error("unchanged sanitized file not counted as indexed/redacted")
			}
			if strings.Contains(out.String(), indexPolicyCandidate()) {
				t.Error("redaction diagnostic exposed candidate")
			}
		})
	}
}

// syntheticGitHubToken is the value of cases.json's github-ghp-env-min-body
// case, expanded at test time (#917). Never print it.
func syntheticGitHubToken(t *testing.T) string {
	t.Helper()
	cases, err := secrettest.Cases()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.ID != "github-ghp-env-min-body" {
			continue
		}
		params := maps.Clone(c.Params)
		params["seed"] = c.ID
		v, err := secrettest.Generate(c.Generator, params)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	t.Fatal("cases.json has no github-ghp-env-min-body case")
	return ""
}

// indexFailingServerConfig writes a models.json whose embedding role is an
// openai-compat server that lists its model and answers every embedding with
// HTTP 500 and hostile text (#917).
func indexFailingServerConfig(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"embed-model"}]}`)
			return
		}
		http.Error(w, hostileText, http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "models.json")
	cfg := fmt.Sprintf(`{
  "providers": {"local": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"}},
  "models": {"embedding": {"name": "embed-model", "provider": "local", "type": "embedding", "context_window": 8192}},
  "defaults": {"embedding": "embedding"}
}`, server.URL)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Every golem index failure line is golem's sentence plus the failure view
// (#917): a cause golem cannot vouch for never prints, and each line prints
// once, where it did.
func TestIndexLinesCorpus(t *testing.T) {
	for _, c := range hostileCorpus() {
		t.Run(c.name, func(t *testing.T) {
			got := indexFailureText(false, "indexing failed: ", c.err, "the index could not be built")
			assertNoHostile(t, got)
			if want := "indexing failed: " + viewOr(c.want, "the index could not be built"); got != want {
				t.Errorf("line = %q, want %q", got, want)
			}
		})
	}

	// run is stdout; stderr holds the model-server section and no failure line.
	run := func(t *testing.T, configPath, root string) (string, error) {
		t.Helper()
		var out, errOut bytes.Buffer
		err := runIndex(context.Background(), []string{"-config", configPath, "-root", root}, &out, &errOut)
		assertNoHostile(t, out.String()+errOut.String())
		if strings.Contains(errOut.String(), "golem index:") {
			t.Errorf("stderr = %q, want no failure line", errOut.String())
		}
		return out.String(), err
	}
	t.Run("embedding probe", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		got, err := run(t, indexFailingServerConfig(t), t.TempDir())
		if !errors.Is(err, errIndexFailed) {
			t.Fatalf("err = %v, want the rendered failure", err)
		}
		if got != "golem index: embedding probe failed: HTTP 500 Internal Server Error\n" {
			t.Errorf("output = %q", got)
		}
	})
	t.Run("writer lease", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), hostileText))
		configPath, _ := subcommandHarness(t, "local")
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dbPath, _, err := indexDBPathForWorkspace(os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		// A folder where the lease file belongs: the open fails on a path holding the marker.
		if runtime.GOOS == "windows" {
			t.Skip("the failure is injected as Unix EISDIR (a directory opened as a file)")
		}
		if err := os.MkdirAll(writerLeasePath(dbPath), 0o700); err != nil {
			t.Fatal(err)
		}
		got, err := run(t, configPath, root)
		if !errors.Is(err, errIndexFailed) {
			t.Fatalf("err = %v, want the rendered failure", err)
		}
		if want := "golem index: writer lease failed: " + syscall.EISDIR.Error() + "\n"; got != want {
			t.Errorf("output = %q, want %q", got, want)
		}
	})
	t.Run("setup keeps the models.json repair", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		configPath := opsConfig(t, opsLocalChat, `"agent": "agent"`)
		got, err := run(t, configPath, t.TempDir())
		if !errors.Is(err, errIndexFailed) {
			t.Fatalf("err = %v, want the rendered failure", err)
		}
		if want := "golem index: setup failed: no embedding model configured; set defaults.embedding in models.json\n"; got != want {
			t.Errorf("output = %q, want %q", got, want)
		}
	})
	t.Run("indexing keeps the -full repair", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		configPath, _ := subcommandHarness(t, "local")
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		dbPath, workspaceID, err := indexDBPathForWorkspace(os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		// The active pointer names a generation that is not there: the
		// existing index is invalid, and an incremental build refuses it.
		missing := strings.Repeat("a", 32)
		if err := publishActiveGeneration(context.Background(), dbPath, activeGenerationPointer{
			SchemaVersion: activePointerSchemaVersion, WorkspaceID: workspaceID, Generation: missing,
		}, nil); err != nil {
			t.Fatal(err)
		}
		var errno syscall.Errno
		if _, err := os.Stat(generationPaths(dbPath, missing).metadataPath); !errors.As(err, &errno) {
			t.Fatalf("Stat(generation) = %v, want an errno", err)
		}
		got, err := run(t, configPath, root)
		if !errors.Is(err, errIndexFailed) {
			t.Fatalf("err = %v, want the rendered failure", err)
		}
		want := "golem index: indexing failed: the existing workspace index is invalid (" + errno.Error() + `); run "golem index -full" to rebuild` + "\n"
		if got != want {
			t.Errorf("output = %q, want %q", got, want)
		}
	})
}

// The summary line's index path is golem's, but the folders above it are the
// user's: a credential-shaped name there is redacted, then the path is cleaned
// once. The model's copy keeps today's bytes (#917).
func TestIndexRedactsBeforeCleaning(t *testing.T) {
	token := syntheticGitHubToken(t)
	root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	store, idx := buildTestIndexer(t, dbPath, "ollama/nomic")
	t.Cleanup(func() { _ = store.Close() })
	folder := t.TempDir()
	display := filepath.Join(folder, token+hostileEscape+".db")
	var out, model bytes.Buffer
	res := executeIndex(context.Background(), indexJob{indexer: idx, store: store, root: root, dbPath: dbPath, displayDBPath: display,
		sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k", requestedModel: "ollama/nomic", out: &out, modelOut: &model})
	if res.exitErr != nil {
		t.Fatalf("exitErr = %v", res.exitErr)
	}
	redacted := folder + string(filepath.Separator) + "[REDACTED_SECRET]"
	if want := " -> " + redacted + `\x1b[31m.db` + "\n"; !strings.HasPrefix(out.String(), "indexed 1 sources, ") ||
		!strings.HasSuffix(out.String(), want) || strings.Count(out.String(), "\n") != 1 {
		t.Errorf("human summary = %q, want one line ending %q", out.String(), want)
	}
	assertNoHostile(t, out.String())
	if want := " -> " + redacted + hostileEscape + ".db\n"; !strings.HasSuffix(model.String(), want) {
		t.Errorf("model summary = %q, want today's bytes ending %q", model.String(), want)
	}
	if strings.Contains(out.String()+model.String(), token) {
		t.Error("a summary line carries the credential")
	}
}

// When sensitive-content policy affected the run, every golem index failure
// and warning line is the policy's fixed sentence, whatever the error (#917).
func TestIndexPolicyBranchesFirst(t *testing.T) {
	const policyLine = "sensitive-content policy affected this index; generation unavailable"
	for _, c := range hostileCorpus() {
		if got := indexFailureText(true, "indexing failed: ", c.err, "x"); got != policyLine {
			t.Errorf("%s: failure = %q, want %q", c.name, got, policyLine)
		}
		if got := indexSummaryWarning(true, c.err); got != "sensitive-content policy affected this index" {
			t.Errorf("%s: summary warning = %q", c.name, got)
		}
		got := indexSummaryWarning(false, c.err)
		assertNoHostile(t, got)
		if want := viewOr(c.want, "some sources were not summarized"); got != want {
			t.Errorf("%s: summary warning = %q, want %q", c.name, got, want)
		}
	}
	if got := indexCleanupWarning(true); got != "superseded generation cleanup incomplete" {
		t.Errorf("policy cleanup warning = %q", got)
	}
	if got := indexCleanupWarning(false); got != "could not remove a superseded generation (will retry under the next writer lease)" {
		t.Errorf("cleanup warning = %q", got)
	}

	// Through runIndex: a policy-affected publication failure prints the
	// policy's sentence once, as it did, and the retirement line.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	configPath, _ := subcommandHarness(t, "local")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, "secret.md", "previous content")
	writeWorkspaceFile(t, root, "safe.md", "safe content")
	args := []string{"-config", configPath, "-root", root}
	if err := runIndex(context.Background(), args, io.Discard, io.Discard); err != nil {
		t.Fatal("seed manual index failed")
	}
	dbPath, _, err := indexDBPathForWorkspace(os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, "secret.md", "credential: "+indexPolicyCandidate())
	output := indexOutputHook{hook: func(text string) {
		if strings.HasPrefix(text, "indexed ") {
			if err := os.Mkdir(activePointerPath(dbPath)+".tmp", 0o700); err != nil {
				t.Error("install publication fault failed")
			}
		}
	}}
	var errOut bytes.Buffer
	if err := runIndex(context.Background(), args, &output, &errOut); !errors.Is(err, errIndexFailed) {
		t.Fatalf("err = %v, want the rendered failure", err)
	}
	if n := strings.Count(output.String(), "golem index: "+policyLine+"\n"); n != 1 || strings.Count(output.String(), "golem index: ") != 1 {
		t.Errorf("stdout = %q, want the policy line once and no other failure line", output.String())
	}
	if strings.Count(errOut.String(), "golem index: ") != 1 || !strings.HasSuffix(errOut.String(), "\ngolem index: "+indexRetirementFailureMessage+"\n") {
		t.Errorf("stderr = %q, want the retirement line alone after the model-server section", errOut.String())
	}
}

// A partial run prints one count line where it printed a line per error
// (K8): IndexStatus.Errors counts errors, not files. The model's copy keeps
// today's lines (#917).
func TestIndexErrorCountLine(t *testing.T) {
	root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
	writeWorkspaceFile(t, root, "ok.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "bad1.go", "package a\n\nfunc B() {}\n")
	writeWorkspaceFile(t, root, "bad2.go", "package a\n\nfunc C() {}\n")
	// A .gitignore that is a folder: a walk error that names no file.
	if err := os.Mkdir(filepath.Join(root, ".gitignore"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := rag.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	emb := rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		for _, in := range inputs {
			if strings.Contains(in, "func B") || strings.Contains(in, "func C") {
				return rag.EmbedResult{}, errors.New(hostileText)
			}
		}
		return autoIndexTestEmbedder("ollama/nomic", "").Embed(ctx, model, inputs)
	})
	idx, err := rag.NewIndexerWithEmbedder(emb, store, rag.WithEmbeddingModel("ollama/nomic"))
	if err != nil {
		t.Fatal(err)
	}
	var out, model bytes.Buffer
	res := executeIndex(context.Background(), indexJob{indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: "workspace:k", requestedModel: "ollama/nomic", out: &out, modelOut: &model})
	if res.exitErr == nil {
		t.Fatal("a partial run must exit non-zero")
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "indexed 1 sources, ") || !strings.Contains(lines[0], " (3 errors) -> ") ||
		lines[1] != "golem index: 3 indexing errors" {
		t.Errorf("stdout = %q, want the summary and one count line", out.String())
	}
	assertNoHostile(t, out.String())
	if n := strings.Count(model.String(), "\n  - "); n != 3 || !strings.Contains(model.String(), hostileMarker) {
		t.Errorf("model copy = %q, want today's three error lines", model.String())
	}
}

// A publication failure that nothing earlier reported still prints its one
// line, with golem's sentence and the errno words only (#917).
func TestIndexPublishOnlyFailureReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the failure is injected as Unix EISDIR (a directory opened as a file)")
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	configPath, _ := subcommandHarness(t, "local")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, "a.md", "# doc\n\nsome text\n")
	dbPath, _, err := indexDBPathForWorkspace(os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	output := indexOutputHook{hook: func(text string) {
		if strings.HasPrefix(text, "indexed ") {
			if err := os.Mkdir(activePointerPath(dbPath)+".tmp", 0o700); err != nil {
				t.Error("install publication fault failed")
			}
		}
	}}
	var errOut bytes.Buffer
	err = runIndex(context.Background(), []string{"-config", configPath, "-root", root}, &output, &errOut)
	var pathErr *os.PathError
	if !errors.Is(err, errIndexFailed) || !errors.As(err, &pathErr) {
		t.Fatalf("err = %v, want the rendered failure keeping its cause", err)
	}
	lines := strings.Split(strings.TrimSuffix(output.String(), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "indexed 1 sources, ") ||
		lines[1] != "golem index: publish failed: "+syscall.EISDIR.Error() || strings.Contains(errOut.String(), "golem index:") {
		t.Errorf("stdout = %q, stderr = %q; want the summary and the publish line", output.String(), errOut.String())
	}
}

// A refusal names no vector-space id the database or a server chose: counts
// and golem's repair stand in. Error() keeps today's bytes (#917).
func TestIndexRefusalCountsNotIDs(t *testing.T) {
	noop := func(context.Context, *rag.Indexer, *rag.SQLiteStore) error { return nil }
	t.Run("vector space mismatch", func(t *testing.T) {
		baseDB, workspaceID := filepath.Join(t.TempDir(), "ws.db"), "workspace:ids"
		publishTestGenerationVS(t, baseDB, workspaceID, strings.Repeat("a", 32), "a/"+hostileText)
		_, err := buildIndexGeneration(context.Background(), generationBuildOptions{
			dbPath: baseDB, workspaceID: workspaceID, requestedModel: "m", actualVectorSpace: "b/" + hostileText,
			embedder: autoIndexTestEmbedder("test/space", ""), refuseInvalidActive: true, out: io.Discard, mutate: noop,
		})
		if err == nil || !strings.Contains(err.Error(), "a/"+hostileText) {
			t.Fatalf("err = %v, want today's text naming both spaces", err)
		}
		got := describeFailure(err).line("x")
		assertNoHostile(t, got)
		if want := `the existing index uses a different vector space than the successful embedding route; run "golem index -full" to rebuild`; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
	t.Run("unusable generation", func(t *testing.T) {
		baseDB, workspaceID := mutateFixture(t)
		_, err := buildIndexGeneration(context.Background(), generationBuildOptions{
			dbPath: baseDB, workspaceID: workspaceID, requestedModel: "m", actualVectorSpace: "test/space",
			embedder: autoIndexTestEmbedder("test/space", ""), refuseInvalidActive: true, out: io.Discard,
			mutate: func(ctx context.Context, _ *rag.Indexer, store *rag.SQLiteStore) error {
				// A second chunk of the same source under another space: one source, two spaces.
				_, err := store.DB().ExecContext(ctx, `INSERT INTO chunks (id, content, source, start_line, end_line, language, metadata, embedding, vector_space_id)
					SELECT id || '-2', content, source, start_line, end_line, language, metadata, embedding, ? FROM chunks LIMIT 1`, "a/"+hostileText)
				return err
			},
		})
		if err == nil || !strings.Contains(err.Error(), "a/"+hostileText) {
			t.Fatalf("err = %v, want today's text naming the spaces", err)
		}
		got := describeFailure(err).line("x")
		assertNoHostile(t, got)
		if want := "refusing to publish an unusable index (sources=1, vector spaces=2, legacy=false); a generation must keep at least one source"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
}

// golem's data path in a setup line is redacted, then cleaned once: an
// XDG_DATA_HOME inside the workspace whose folder name is credential-shaped
// prints the placeholder, never the value (#917).
func TestIndexDataPathRedacted(t *testing.T) {
	token := syntheticGitHubToken(t)
	configPath, _ := subcommandHarness(t, "local")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, token))
	dbPath, _, err := indexDBPath(os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := runIndex(context.Background(), []string{"-config", configPath, "-root", root}, &out, &errOut); !errors.Is(err, errIndexFailed) {
		t.Fatalf("err = %v, want the rendered failure", err)
	}
	// dataPathFact bounds a long temporary path to its file name (#917 I5).
	want := "golem index: setup failed: " + dataPathFact(dbPath) +
		" resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again\n"
	if out.String() != want {
		t.Errorf("stdout = %q, want %q", out.String(), want)
	}
	if strings.Contains(out.String()+errOut.String(), token) {
		t.Error("a line carries the credential")
	}
}

// A budget refusal names the context window, the one setting that decides it,
// whether the embedding model has none configured or one too small for the
// request (#917 L1).
func TestIndexBudgetRefusalNamesContextWindow(t *testing.T) {
	for _, window := range []string{``, `, "context_window": 1`} {
		t.Run("window"+window, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			configPath, _ := subcommandHarness(t, "local")
			raw, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			const authored = `"type": "embedding", "context_window": 8192`
			if !strings.Contains(string(raw), authored) {
				t.Fatal("the harness no longer authors the embedding window")
			}
			if err := os.WriteFile(configPath, []byte(strings.Replace(string(raw), authored, `"type": "embedding"`+window, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeWorkspaceFile(t, root, "a.md", "# doc\n\nsome text\n")
			var out, errOut bytes.Buffer
			err = runIndex(context.Background(), []string{"-config", configPath, "-root", root}, &out, &errOut)
			const want = "golem index: embedding probe failed: a candidate model's context window is missing or too small for the request, and no other model could take it; check context_window in models.json\n"
			if !errors.Is(err, errIndexFailed) || out.String() != want {
				t.Errorf("err = %v, stdout = %q; want %q", err, out.String(), want)
			}
		})
	}
}
