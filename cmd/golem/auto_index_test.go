package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/rag"
)

func TestProbeAutoIndexEmbedder_CallsWithOneInputAndModel(t *testing.T) {
	var gotModel string
	var gotInputs []string
	var hadDeadline bool
	emb := rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		gotModel = model
		gotInputs = inputs
		_, hadDeadline = ctx.Deadline()
		return rag.EmbedResult{Embeddings: [][]float64{realisticTestVector()}, VectorSpaceID: "ollama/nomic"}, nil
	})

	actual, err := probeAutoIndexEmbedder(context.Background(), emb, "ollama/nomic")
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if actual != "ollama/nomic" {
		t.Fatalf("actual vector space = %q", actual)
	}
	if gotModel != "ollama/nomic" {
		t.Errorf("model = %q, want ollama/nomic", gotModel)
	}
	if len(gotInputs) != 1 || gotInputs[0] != "golem startup index probe" {
		t.Fatalf(`inputs = %v, want exactly ["golem startup index probe"]`, gotInputs)
	}
	if !hadDeadline {
		t.Error("probe context must carry a deadline")
	}
}

func TestProbeAutoIndexEmbedder_EmbedErrorIsOrdinaryError(t *testing.T) {
	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		return rag.EmbedResult{}, errTestEmbedCmd
	})
	_, err := probeAutoIndexEmbedder(context.Background(), emb, "m")
	if err == nil {
		t.Fatal("embed failure must fail the probe")
	}
	if !strings.Contains(err.Error(), errTestEmbedCmd.Error()) {
		t.Errorf("error should carry the cause: %v", err)
	}
}

func TestProbeAutoIndexEmbedder_WrongVectorCount(t *testing.T) {
	for name, vecs := range map[string][][]float64{
		"zero":      {},
		"two":       {{1}, {2}},
		"one-empty": {{}},
	} {
		t.Run(name, func(t *testing.T) {
			emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
				return rag.EmbedResult{Embeddings: vecs}, nil
			})
			if _, err := probeAutoIndexEmbedder(context.Background(), emb, "m"); err == nil {
				t.Fatal("probe must require exactly one vector")
			}
		})
	}
}

func TestProbeAutoIndexEmbedder_RejectsMissingVectorSpaceIdentity(t *testing.T) {
	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		return rag.EmbedResult{Embeddings: [][]float64{realisticTestVector()}}, nil
	})
	if _, err := probeAutoIndexEmbedder(context.Background(), emb, "m"); err == nil || !strings.Contains(err.Error(), "vector-space identity") {
		t.Fatalf("error = %v, want missing vector-space identity", err)
	}
}

// seedAutoIndexStore builds and indexes a small workspace at dbPath with the
// given vsid, writing the sidecar via executeIndex, then closes the store and
// strips WAL/SHM so read-only classification can open it.
func seedAutoIndexStore(t *testing.T, dbPath, vsid, workspaceID string) {
	t.Helper()
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	store, idx := buildTestIndexer(t, dbPath, vsid)
	var out bytes.Buffer
	res := executeIndex(context.Background(), indexJob{
		indexer: idx, store: store, root: root, dbPath: dbPath,
		sidecarPath: sidecarPath(dbPath), workspaceID: workspaceID,
		requestedModel: vsid, out: &out,
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if res.exitErr != nil {
		t.Fatalf("seed index failed: %v\n%s", res.exitErr, out.String())
	}
	removeSQLiteSidecars(t, dbPath)
}

// autoIndexTestEmbedder emits fixed vectors under vsid, failing any batch whose
// input contains failSubstr ("" never fails). The startup probe input contains
// no source code, so content-targeted failures leave the probe passing.
func autoIndexTestEmbedder(vsid, failSubstr string) rag.Embedder {
	return rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		if failSubstr != "" {
			for _, in := range inputs {
				if strings.Contains(in, failSubstr) {
					return rag.EmbedResult{}, errTestEmbedCmd
				}
			}
		}
		vecs := make([][]float64, len(inputs))
		for i := range vecs {
			vecs[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vecs, Model: "nomic", Provider: "ollama", VectorSpaceID: vsid}, nil
	})
}

// realReadOnlyOpen is an openRetriever seam that performs a genuine immutable
// read-only open + Stats on dbPath. With immutable=1 the open may SUCCEED
// against a stale pre-checkpoint snapshot even while a writer is live, so the
// ordering invariant is pinned by the source counts the callers assert on
// (a stale snapshot reads 0 sources), not by this open failing.
func realReadOnlyOpen(_ string) func(context.Context, string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
	return func(ctx context.Context, dbPath string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
		store, err := rag.OpenSQLiteStoreReadOnly(dbPath)
		if err != nil {
			return nil, vsDecision{}, rag.StoreStats{}, err
		}
		stats, err := store.Stats(ctx)
		if err != nil {
			return nil, vsDecision{}, rag.StoreStats{}, errors.Join(err, store.Close())
		}
		return newOwnedRetrievalReader(&agenttools.Retrieve{}, store), vsDecision{}, stats, nil
	}
}

// retrieveStateOf reads the wrapper state for assertions.
func retrieveStateOf(r *readyRetrieve) retrieveReadyState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state
}

// newAutoIndexTestJob wires a runAutoIndex job over root/dbPath with the given
// embedder, a real read-only openRetriever seam, and notice capture.
func newAutoIndexTestJob(root, dbPath string, emb rag.Embedder, notices *[]string) autoIndexJob {
	return autoIndexJob{
		root:        root,
		dbPath:      dbPath,
		workspaceID: "workspace:k",
		embedder:    emb,
		embChain:    []string{"ollama/nomic"},
		ready:       newReadyRetrieve(),
		notice:      func(s string) { *notices = append(*notices, s) },

		openRetriever: realReadOnlyOpen(dbPath),
	}
}

func installActiveTestReader(t *testing.T, ready *readyRetrieve, dbPath string) indexGeneration {
	t.Helper()
	gen, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	reader, _, _, err := realReadOnlyOpen(dbPath)(context.Background(), gen.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	reader.bindGeneration(dbPath, "workspace:k", gen)
	if !ready.install(reader) {
		t.Fatal("install active reader")
	}
	return gen
}

func TestRunAutoIndex_PolicyFailuresDetach(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"empty", "open", "gate", "cancel", "publication"} {
		t.Run(mode, func(t *testing.T) {
			root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
			writeWorkspaceFile(t, root, "secret.md", "previous content")
			if mode != "empty" {
				writeWorkspaceFile(t, root, "safe.md", "safe content")
			}
			var notices []string
			job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
			runAutoIndex(context.Background(), job)
			defer func() { _ = job.ready.close() }()
			if !job.ready.hasReader() {
				t.Fatal("seed did not install")
			}
			writeWorkspaceFile(t, root, "secret.md", "credential: "+indexPolicyCandidate())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cause := errors.New("open failed " + indexPolicyCandidate())
			if mode != "empty" {
				job.openRetriever = func(c context.Context, path string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
					switch mode {
					case "open":
						return nil, vsDecision{}, rag.StoreStats{}, cause
					case "gate":
						return nil, vsDecision{stored: "other"}, rag.StoreStats{}, nil
					case "publication":
						// The builder's stale-temp cleanup has finished. Keep the old pointer intact.
						if err := os.Mkdir(activePointerPath(dbPath)+".tmp", 0o700); err != nil {
							return nil, vsDecision{}, rag.StoreStats{}, err
						}
					}
					reader, dec, stats, err := realReadOnlyOpen(dbPath)(c, path)
					if mode == "cancel" {
						cancel()
					}
					return reader, dec, stats, err
				}
			}
			notices = nil
			runErr := executeAutoIndex(ctx, job)
			var policy *rag.IndexPolicyError
			if !errors.As(runErr, &policy) {
				t.Error("auto failure lost typed policy cause")
			}
			if mode == "open" && !errors.Is(runErr, cause) {
				t.Error("auto failure lost original cause")
			}
			if mode == "cancel" && !errors.Is(runErr, context.Canceled) {
				t.Error("auto failure lost cancellation")
			}
			if mode == "publication" {
				var pathErr *os.PathError
				if !errors.As(runErr, &pathErr) {
					t.Error("auto retirement lost I/O cause")
				}
			}
			if job.ready.hasReader() {
				t.Error("affected failure retained local reader")
			}
			result, _ := job.ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
			assertNamesFileTools(t, result.Content)
			if strings.Contains(strings.Join(notices, "\n"), indexPolicyCandidate()) {
				t.Error("notice exposed candidate")
			}
			pointer, err := readActivePointer(context.Background(), dbPath)
			if mode == "publication" {
				if err != nil || pointer.Retired {
					t.Error("failed pointer write incorrectly claimed durable retirement")
				}
				if !strings.Contains(strings.Join(notices, "\n"), "retirement could not be persisted") {
					t.Error("retirement durability failure not surfaced")
				}
			} else if err != nil || !pointer.Retired {
				t.Error("affected failure retained active pointer")
			}
			replTool, _ := newCountingRetrieveTool("replacement")
			if !job.ready.install(newRetrievalReader(replTool, nil)) {
				t.Error("affected failure permanently disabled replacement")
			}
		})
	}
}

func TestAutoIndex_ManagedIdentityOnBuildAndAdoption(t *testing.T) {
	for _, adopt := range []bool{false, true} {
		t.Run(fmt.Sprint(adopt), func(t *testing.T) {
			root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
			writeWorkspaceFile(t, root, "safe.md", "safe content")
			var notices []string
			job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
			if adopt {
				publishTestGeneration(t, dbPath, "workspace:k", strings.Repeat("a", 32))
				if !adoptActiveGeneration(context.Background(), job) {
					t.Fatal("adoption failed")
				}
			} else {
				runAutoIndex(context.Background(), job)
			}
			t.Cleanup(func() { _ = job.ready.close() })
			if !job.ready.hasReader() {
				t.Fatal("reader missing")
			}
			if err := retireActiveGeneration(context.Background(), dbPath, "workspace:k"); err != nil {
				t.Fatal(err)
			}
			result, _ := job.ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
			if job.ready.hasReader() {
				t.Error("installed managed reader ignored pointer retirement")
			}
			assertNamesFileTools(t, result.Content)
		})
	}
}

func TestRunAutoIndex_FirstRunBuildsAndMarksReady(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("state = %d, want ready; notices = %v", got, notices)
	}
	want := "retrieve: auto-index ready, 1 sources, ollama/nomic, updated "
	if len(notices) != 1 || !strings.HasPrefix(notices[0], want) {
		t.Fatalf("notices = %v, want one line with prefix %q", notices, want)
	}
	gen, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatalf("active generation not published: %v", err)
	}
	if gen.metadata.VectorSpaceID != "ollama/nomic" || gen.metadata.SourceCount != 1 {
		t.Fatalf("generation metadata = %+v", gen.metadata)
	}
	assertIndexDBModes(t, gen.dbPath)
}

func TestRunAutoIndex_RebuiltStoreUsesBorrowedFeedbackWeighter(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	cfg, router, _ := testRoutingEmbedder(t)
	weighter := &countingBehavioralWeighter{}
	var notices []string
	job := autoIndexJob{
		root: root, dbPath: dbPath, workspaceID: "workspace:k",
		cfg: cfg, router: router, embedder: autoIndexTestEmbedder("embed-test/a", ""),
		embChain: []string{"embed-test/a"}, weighter: weighter,
		ready: newReadyRetrieve(), notice: func(s string) { notices = append(notices, s) },
	}

	runAutoIndex(context.Background(), job)
	result, err := job.ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"find A"}`))
	if err != nil || result.IsError {
		t.Fatalf("Invoke = %+v, %v; notices=%v", result, err, notices)
	}
	if got := weighter.callCount(); got != 1 {
		t.Fatalf("behavioral weight calls = %d, want 1", got)
	}
	if err := job.ready.close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunAutoIndex_ProgressiveSummaryGenerationIsOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "default no-op", true: "enabled"}[enabled], func(t *testing.T) {
			root := t.TempDir()
			writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
			dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
			var notices []string
			job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)

			calls := 0
			if enabled {
				job.summarize = func(_ context.Context, in rag.SourceSummaryInput) (rag.GeneratedSourceSummary, error) {
					calls++
					if filepath.Base(in.Source) != "a.go" || len(in.Chunks) == 0 {
						t.Fatalf("summary input = %+v", in)
					}
					return rag.GeneratedSourceSummary{
						Abstract: "Provides A.",
						Overview: "Defines the A symbol.",
						Model:    "provider/summary",
					}, nil
				}
			}

			runAutoIndex(context.Background(), job)
			gen, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
			if err != nil {
				t.Fatalf("resolve active generation: %v; notices=%v", err, notices)
			}
			store, err := rag.OpenSQLiteStoreReadOnly(gen.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			sources, readErr := store.ListSources(context.Background())
			if readErr != nil {
				t.Fatal(readErr)
			}
			rows, readErr := store.SourceSummaryBatch(context.Background(), sources)
			closeErr := store.Close()
			if readErr != nil {
				t.Fatal(readErr)
			}
			if closeErr != nil {
				t.Fatal(closeErr)
			}

			wantCalls, wantRows := 0, 0
			if enabled {
				wantCalls, wantRows = 1, 1
			}
			if calls != wantCalls || len(rows) != wantRows {
				t.Fatalf("generator calls/rows = %d/%d, want %d/%d", calls, len(rows), wantCalls, wantRows)
			}
		})
	}
}

func TestRunAutoIndex_SummaryFailurePublishesWithMissingSummaryFallback(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "b.go", "package b\n\nfunc B() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	wantErr := errors.New("summary provider offline")
	job.summarize = func(_ context.Context, in rag.SourceSummaryInput) (rag.GeneratedSourceSummary, error) {
		if filepath.Base(in.Source) == "a.go" {
			return rag.GeneratedSourceSummary{}, wantErr
		}
		return rag.GeneratedSourceSummary{
			Abstract: "Provides B.",
			Overview: "Defines B.",
			Model:    "provider/summary",
		}, nil
	}

	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("summary failure must not discard the index, state = %d; notices = %v", got, notices)
	}
	gen, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatalf("active generation not published: %v; notices = %v", err, notices)
	}
	store, err := rag.OpenSQLiteStoreReadOnly(gen.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	sources, err := store.ListSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rows, readErr := store.SourceSummaryBatch(context.Background(), sources)
	closeErr := store.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	if len(rows) != 1 {
		t.Fatalf("summary rows = %+v, want only the healthy source", rows)
	}
	for source, row := range rows {
		if filepath.Base(source) != "b.go" || row.Abstract != "Provides B." {
			t.Fatalf("healthy summary = %q %+v, want b.go", source, row)
		}
	}
	var sawReady, sawWarning bool
	for _, notice := range notices {
		sawReady = sawReady || strings.HasPrefix(notice, "retrieve: auto-index ready, 2 sources, ")
		sawWarning = sawWarning || strings.Contains(notice, "progressive summaries incomplete")
	}
	if !sawReady || !sawWarning {
		t.Fatalf("notices = %v, want ready plus summary warning", notices)
	}
}

func TestRunAutoIndex_PartialRunMarksReadyWithWarning(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "ok.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "bad.go", "package a\n\nfunc B() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", "func B"), &notices)
	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("partial usable run must end ready, state = %d; notices = %v", got, notices)
	}
	want := `warning: retrieve auto-index partial, 1 sources, 1 errors; retrieval enabled; rerun "golem index" for this workspace`
	if len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %v, want exactly [%q]", notices, want)
	}
}

func TestRunAutoIndex_EmbedderDownMarksFailedWithoutTouchingStore(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		return rag.EmbedResult{}, errTestEmbedCmd
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveFailed {
		t.Fatalf("state = %d, want failed", got)
	}
	// errTestEmbedCmd is untyped: its text stays off the line (#857).
	if want := "warning: automatic workspace index failed: the index run failed; using file and search tools"; len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q, want [%q]", notices, want)
	}
	if fileExists(dbPath) {
		t.Fatal("dead embedder must not create the index DB")
	}
}

func TestRunAutoIndex_InvalidSidecarRebuildsAndEndsReady(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	seedAutoIndexStore(t, dbPath, "ollama/nomic", "workspace:k")
	if err := os.Remove(sidecarPath(dbPath)); err != nil {
		t.Fatal(err)
	}

	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("self-heal run must end ready, state = %d; notices = %v", got, notices)
	}
	// The invalid-index cause is golem text around a path: not printed (#857).
	if len(notices) != 2 ||
		notices[0] != "warning: retrieve auto-index rebuilding private store: prior index unavailable" ||
		!strings.HasPrefix(notices[1], "retrieve: auto-index ready, ") {
		t.Fatalf("notices = %q, want the rebuild warning then ready line", notices)
	}
}

func TestRunAutoIndex_LegacyEmbeddingFormatRebuildsNewGenerationWithoutMutatingActive(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	seedAutoIndexStore(t, dbPath, "ollama/nomic", "workspace:k")
	rewriteEmbeddingsAsLegacyJSON(t, dbPath)
	wantDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSidecar, err := os.ReadFile(sidecarPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}

	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	runAutoIndex(context.Background(), job)
	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("state = %d, want ready; notices = %v", got, notices)
	}
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	if active.legacy || active.dbPath == dbPath {
		t.Fatalf("active generation = %+v, want new immutable generation", active)
	}
	store, err := rag.OpenSQLiteStoreReadOnly(active.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	stats, statsErr := store.Stats(context.Background())
	closeErr := store.Close()
	if statsErr != nil || closeErr != nil {
		t.Fatalf("packed generation stats/close = %v/%v", statsErr, closeErr)
	}
	if stats.EmbeddingFormat != rag.EmbeddingFormatPackedFloat32 {
		t.Fatalf("active format = %q", stats.EmbeddingFormat)
	}
	gotDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	gotSidecar, err := os.ReadFile(sidecarPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotDB, wantDB) || !bytes.Equal(gotSidecar, wantSidecar) {
		t.Fatal("legacy active DB or sidecar was mutated")
	}
}

func TestRunAutoIndex_WriterClosesBeforeRetrieverAndPrunesDeleted(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	writeWorkspaceFile(t, root, "b.go", "package a\n\nfunc B() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	// First run: realReadOnlyOpen in the seam opens with immutable=1, so it
	// sees only the checkpointed main DB file. The ready-notice source count
	// is the ordering detector: an un-closed writer leaves the rows in the
	// WAL and the immutable snapshot reads 0 sources, not 2.
	var notices1 []string
	job1 := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices1)
	runAutoIndex(context.Background(), job1)
	if got := retrieveStateOf(job1.ready); got != retrieveReady {
		t.Fatalf("first run state = %d, want ready; notices = %v", got, notices1)
	}
	if len(notices1) == 0 || !strings.Contains(notices1[len(notices1)-1], "2 sources") {
		t.Fatalf("first-run ready notice must count both sources (writer closed before open): %v", notices1)
	}

	// Refresh after a deletion: the pruned source must be gone.
	if err := os.Remove(filepath.Join(root, "b.go")); err != nil {
		t.Fatal(err)
	}
	var notices2 []string
	job2 := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices2)
	runAutoIndex(context.Background(), job2)
	if got := retrieveStateOf(job2.ready); got != retrieveReady {
		t.Fatalf("refresh state = %d, want ready; notices = %v", got, notices2)
	}

	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	store, err := rag.OpenSQLiteStoreReadOnly(active.dbPath)
	if err != nil {
		t.Fatalf("open after refresh: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	sources, err := store.ListSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sawA bool
	for _, s := range sources {
		if strings.Contains(s, "b.go") {
			t.Fatalf("deleted source still indexed: %q", s)
		}
		if strings.Contains(s, "a.go") {
			sawA = true
		}
	}
	if !sawA {
		t.Fatalf("surviving source missing after prune: %v", sources)
	}
}

func TestRunAutoIndex_CollectsSupersededGenerations(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	for i := 0; i < 3; i++ {
		var notices []string
		job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		runAutoIndex(context.Background(), job)
		if got := retrieveStateOf(job.ready); got != retrieveReady {
			t.Fatalf("run %d state = %d, want ready; notices = %v", i, got, notices)
		}
		if err := job.ready.close(); err != nil {
			t.Fatal(err)
		}
	}
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(generationsPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	var finalized []string
	for _, e := range entries {
		if e.IsDir() && validGenerationID(e.Name()) {
			finalized = append(finalized, e.Name())
		}
	}
	// Steady state: the generation that was active during the last build's
	// cleanup plus the newly published one.
	if len(finalized) != 2 {
		t.Fatalf("finalized generations = %v, want 2 (previous active + new)", finalized)
	}
	found := false
	for _, id := range finalized {
		if id == active.id {
			found = true
		}
	}
	if !found {
		t.Fatalf("active generation %s missing from %v", active.id, finalized)
	}
}

func TestRunAutoIndex_ContextCanceledStaysSilent(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	// The probe (first call) succeeds; the first indexing embed cancels the
	// run, simulating shutdown mid-index.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int32
	emb := rag.EmbedderFunc(func(c context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		if calls.Add(1) == 1 {
			return rag.EmbedResult{Embeddings: [][]float64{realisticTestVector()}, Model: "nomic", Provider: "ollama", VectorSpaceID: "ollama/nomic"}, nil
		}
		cancel()
		return rag.EmbedResult{}, context.Canceled
	})

	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	runAutoIndex(ctx, job)

	if got := retrieveStateOf(job.ready); got != retrieveWarming {
		t.Fatalf("cancelled run must stay warming, state = %d", got)
	}
	if len(notices) != 0 {
		t.Fatalf("cancelled run must be silent, notices = %v", notices)
	}
}

// refreshFailedLine is the late line for a failed refresh whose cause has no
// safe words.
const refreshFailedLine = "warning: automatic workspace index refresh failed: the index run failed"

func TestRunAutoIndex_FailedRefreshPreservesActiveGenerationByteForByte(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	active := installActiveTestReader(t, seed.ready, dbPath)
	wantDB, err := os.ReadFile(active.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wantMetadata, err := os.ReadFile(active.metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	wantPointer, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	failing := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		return rag.EmbedResult{}, errTestEmbedCmd
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, failing, &notices)
	installActiveTestReader(t, job.ready, dbPath)
	runAutoIndex(context.Background(), job)

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("state = %d, want active reader preserved; notices = %v", got, notices)
	}
	if len(notices) != 1 || notices[0] != refreshFailedLine {
		t.Fatalf("notices = %q, want [%q]", notices, refreshFailedLine)
	}
	for path, want := range map[string][]byte{active.dbPath: wantDB, active.metadataPath: wantMetadata, activePointerPath(dbPath): wantPointer} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("active artifact %q changed after failed refresh", path)
		}
	}
}

func TestRunAutoIndex_RetrieverOpenFailureDoesNotPublish(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	wantPointer, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}

	ready := newReadyRetrieve()
	oldTool, _ := newCountingRetrieveTool("old")
	ready.install(newRetrievalReader(oldTool, nil))
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	job.ready = ready
	job.openRetriever = func(context.Context, string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
		return nil, vsDecision{}, rag.StoreStats{}, errors.New("reader open failed")
	}
	runAutoIndex(context.Background(), job)

	gotPointer, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotPointer, wantPointer) {
		t.Fatal("retriever open failure changed the active generation pointer")
	}
	result, err := ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil || result.Content != "old" {
		t.Fatalf("active reader after failed replacement = %+v, %v", result, err)
	}
	if len(notices) != 1 || notices[0] != refreshFailedLine {
		t.Fatalf("notices = %q, want [%q]", notices, refreshFailedLine)
	}
}

func TestRunAutoIndex_DeletedLastSourceFailsInsteadOfServingStaleMarker(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")

	var notices1 []string
	job1 := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices1)
	runAutoIndex(context.Background(), job1)
	if got := retrieveStateOf(job1.ready); got != retrieveReady {
		t.Fatalf("seed state = %d, want ready; notices = %v", got, notices1)
	}

	if err := os.Remove(filepath.Join(root, "a.go")); err != nil {
		t.Fatal(err)
	}
	var notices2 []string
	job2 := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices2)
	installActiveTestReader(t, job2.ready, dbPath)
	err := executeAutoIndex(context.Background(), job2)

	if got := retrieveStateOf(job2.ready); got != retrieveReady {
		t.Fatalf("empty refresh must preserve active reader, state = %d; notices = %v", got, notices2)
	}
	// The unusable corpus stays in the returned error; the late line prints
	// no index output (#857).
	if err == nil || !strings.Contains(err.Error(), "corpus not usable (sources=0") {
		t.Fatalf("executeAutoIndex = %v, want unusable-corpus failure", err)
	}
	if len(notices2) != 1 || notices2[0] != refreshFailedLine {
		t.Fatalf("notices = %q, want [%q]", notices2, refreshFailedLine)
	}
}

func TestRunAutoIndex_ServesActiveWhileBlockedThenPublishesAndSwaps(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	old, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}

	ready := newReadyRetrieve()
	oldTool, _ := newCountingRetrieveTool("old")
	ready.install(newRetrievalReader(oldTool, nil))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	emb := rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		once.Do(func() { close(entered); <-release })
		vectors := make([][]float64, len(inputs))
		for i := range vectors {
			vectors[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vectors, Provider: "ollama", Model: "nomic", VectorSpaceID: "ollama/nomic"}, nil
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	job.ready = ready
	job.openRetriever = func(ctx context.Context, path string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
		store, err := rag.OpenSQLiteStoreReadOnly(path)
		if err != nil {
			return nil, vsDecision{}, rag.StoreStats{}, err
		}
		stats, err := store.Stats(ctx)
		if err != nil {
			return nil, vsDecision{}, rag.StoreStats{}, errors.Join(err, store.Close())
		}
		newTool, _ := newCountingRetrieveTool("new")
		return newOwnedRetrievalReader(newTool, store), vsDecision{}, stats, nil
	}
	done := make(chan struct{})
	go func() { runAutoIndex(context.Background(), job); close(done) }()
	<-entered
	result, err := ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"during"}`))
	if err != nil || result.Content != "old" {
		t.Fatalf("retrieval during refresh = %+v, %v", result, err)
	}
	close(release)
	<-done
	result, err = ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"after"}`))
	if err != nil || result.Content != "new" {
		t.Fatalf("retrieval after swap = %+v, %v", result, err)
	}
	current, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	if current.id == old.id {
		t.Fatal("successful refresh did not publish a new generation")
	}
}

func TestRunAutoIndex_LeaseContentionPreservesActiveAndLiveStaging(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	pointerBefore, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	staging, err := createStagingGeneration(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := acquireIndexWriterLease(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Error(err)
		}
	})

	ready := newReadyRetrieve()
	activeTool, _ := newCountingRetrieveTool("active")
	ready.install(newRetrievalReader(activeTool, nil))
	var embedCalls atomic.Int32
	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		embedCalls.Add(1)
		return rag.EmbedResult{}, errors.New("must not run")
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	job.ready = ready
	runAutoIndex(context.Background(), job)
	if embedCalls.Load() != 0 {
		t.Fatal("contending writer reached embedding probe")
	}
	// The outcome only: neither which index retrieval serves (decided when it
	// runs) nor what the lease holder is doing (golem source rm holds it too).
	if len(notices) != 1 || notices[0] != "warning: retrieve auto-index writer lease already held" {
		t.Fatalf("notices = %q", notices)
	}
	if _, err := os.Stat(filepath.Dir(staging.dbPath)); err != nil {
		t.Fatalf("contending writer removed live staging: %v", err)
	}
	pointerAfter, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pointerBefore, pointerAfter) {
		t.Fatal("lease contention changed active pointer")
	}
	current, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil || current.id != active.id {
		t.Fatalf("active after contention = %+v, %v", current, err)
	}
}

func TestRunAutoIndex_WaitsOutLeaseAndAdoptsPublishedGeneration(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	lease, err := acquireIndexWriterLease(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// The loser must adopt, never rebuild: any embed call is a failure.
	var embedCalls atomic.Int32
	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		embedCalls.Add(1)
		return rag.EmbedResult{}, errTestEmbedCmd
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	done := make(chan struct{})
	go func() { runAutoIndex(context.Background(), job); close(done) }()

	// Publish as the winning writer while the loser polls for the lease.
	published := publishTestGeneration(t, dbPath, "workspace:k", strings.Repeat("d", 32))
	select {
	case <-done:
		t.Fatal("loser returned while the lease was still held")
	case <-time.After(50 * time.Millisecond):
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("loser did not adopt after lease release")
	}

	if got := retrieveStateOf(job.ready); got != retrieveReady {
		t.Fatalf("state = %d, want adopted ready; notices = %v", got, notices)
	}
	if embedCalls.Load() != 0 {
		t.Fatalf("adoption ran %d embed calls, want none", embedCalls.Load())
	}
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil || active.id != published.id {
		t.Fatalf("active = %+v, %v; want winner's %q untouched", active, err, published.id)
	}
	if len(notices) == 0 || !strings.Contains(notices[0], "retrieve: auto index") {
		t.Fatalf("notices = %v, want adopted auto-index line", notices)
	}
	if err := job.ready.close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunAutoIndex_AdoptedStoreUsesBorrowedFeedbackWeighter(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	lease, err := acquireIndexWriterLease(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, router, _ := testRoutingEmbedder(t)
	weighter := &countingBehavioralWeighter{}
	var notices []string
	job := autoIndexJob{
		root: root, dbPath: dbPath, workspaceID: "workspace:k",
		cfg: cfg, router: router, embedder: autoIndexTestEmbedder("embed-test/a", ""),
		embChain: []string{"embed-test/a"}, weighter: weighter,
		ready: newReadyRetrieve(), notice: func(s string) { notices = append(notices, s) },
	}
	done := make(chan struct{})
	go func() { runAutoIndex(context.Background(), job); close(done) }()
	publishTestGeneration(t, dbPath, "workspace:k", strings.Repeat("e", 32))
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("adoption did not finish")
	}
	result, err := job.ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"find A"}`))
	if err != nil || result.IsError {
		t.Fatalf("Invoke = %+v, %v; notices=%v", result, err, notices)
	}
	if got := weighter.callCount(); got != 1 {
		t.Fatalf("behavioral weight calls = %d, want 1", got)
	}
	if err := job.ready.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := weighter.WeightsBatch(context.Background(), nil); err != nil {
		t.Fatalf("reader retirement closed borrowed weighter: %v", err)
	}
}

func TestRunAutoIndex_LeaseWaitCancelledStaysSilentWarming(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	lease, err := acquireIndexWriterLease(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Error(err)
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	done := make(chan struct{})
	go func() { runAutoIndex(ctx, job); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled lease wait did not return")
	}
	if got := retrieveStateOf(job.ready); got != retrieveWarming {
		t.Fatalf("state = %d, want warming after cancelled wait", got)
	}
	if len(notices) != 0 {
		t.Fatalf("cancelled wait must be silent, notices = %v", notices)
	}
}

func TestRunAutoIndex_CancellationPreservesActiveGenerationByteForByte(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	wantDB, err := os.ReadFile(active.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wantMetadata, err := os.ReadFile(active.metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	wantPointer, err := os.ReadFile(activePointerPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() { println(\"changed\") }\n")

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	emb := rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
		if calls.Add(1) > 1 {
			cancel()
			return rag.EmbedResult{}, context.Canceled
		}
		return rag.EmbedResult{Embeddings: [][]float64{realisticTestVector()}, Provider: "ollama", Model: "nomic", VectorSpaceID: "ollama/nomic"}, nil
	})
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	installActiveTestReader(t, job.ready, dbPath)
	runAutoIndex(ctx, job)
	if len(notices) != 0 {
		t.Fatalf("cancellation notices = %v", notices)
	}
	if !job.ready.hasReader() {
		t.Fatal("cancellation removed active reader")
	}
	for path, want := range map[string][]byte{active.dbPath: wantDB, active.metadataPath: wantMetadata, activePointerPath(dbPath): wantPointer} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("active artifact %q changed after cancellation", path)
		}
	}
}

func TestRunAutoIndex_PinsGenerationToSuccessfulProbeVectorSpace(t *testing.T) {
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	dbPath := filepath.Join(t.TempDir(), "indexes", "k.db")
	emb := autoIndexTestEmbedder("actual/fallback", "")
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, emb, &notices)
	job.embChain = []string{"configured/primary", "actual/fallback"}
	runAutoIndex(context.Background(), job)
	active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
	if err != nil {
		t.Fatal(err)
	}
	if active.metadata.VectorSpaceID != "actual/fallback" {
		t.Fatalf("published vector space = %q, want actual/fallback", active.metadata.VectorSpaceID)
	}
}

// The auto-index's human line names golem's sentence and the failure view:
// errno words for a path error, never the path, and never the line the
// model reads. The model's text is unchanged (#917).
func TestAutoIndexHumanLineErrnoOnly(t *testing.T) {
	t.Parallel()
	t.Run("missing root", func(t *testing.T) {
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(tmp, hostileText, "ws")
		var errno syscall.Errno
		if _, err := os.Lstat(root); !errors.As(err, &errno) {
			t.Fatalf("Lstat(root) = %v, want an errno", err)
		}
		var notices []string
		job := newAutoIndexTestJob(root, filepath.Join(tmp, "k.db"), autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		runAutoIndex(context.Background(), job)
		defer func() { _ = job.ready.close() }()
		want := "warning: automatic workspace index failed: " + errno.Error() + "; using file and search tools"
		if len(notices) != 1 || notices[0] != want {
			t.Fatalf("notices = %q, want [%q]", notices, want)
		}
		res, err := job.ready.liveTool().Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want a non-error result", res, err)
		}
		if res.Content != testUnavailableRetrieveMessage {
			t.Errorf("model text = %q, want %q", res.Content, testUnavailableRetrieveMessage)
		}
	})
	for _, c := range hostileCorpus() {
		t.Run("corpus/"+c.name, func(t *testing.T) {
			root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "k.db")
			writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
			var notices []string
			job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
			job.openRetriever = func(context.Context, string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
				return nil, vsDecision{}, rag.StoreStats{}, c.err
			}
			runAutoIndex(context.Background(), job)
			defer func() { _ = job.ready.close() }()
			want := "warning: automatic workspace index failed: " + viewOr(c.want, "the index run failed") + "; using file and search tools"
			if len(notices) != 1 || notices[0] != want {
				t.Errorf("notices = %q, want [%q]", notices, want)
			}
			for _, n := range notices {
				assertNoHostile(t, n)
			}
		})
	}
}

// A rebuild the auto-index must refuse keeps golem's own repair on the
// human line (#917): the refusal's facts are golem's, so the failure view,
// not errno words alone, renders it, and the damaged generation's path
// stays out of the line: only its errno words print. A failure under a
// workspace path is TestAutoIndexHumanLineErrnoOnly's missing root.
func TestAutoIndexRebuildRefusalKeepsRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file in place of a directory reads as missing on Windows, which needs no refusal")
	}
	dbPath := filepath.Join(t.TempDir(), "k.db")
	gen := publishTestGenerationVS(t, dbPath, "workspace:k", strings.Repeat("a", 32), "ollama/nomic")
	// The generation's folder becomes a file: its metadata cannot be read,
	// and whether it holds managed sources cannot be checked.
	if err := os.RemoveAll(filepath.Dir(gen.dbPath)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(gen.dbPath), []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	var errno syscall.Errno
	if _, err := os.Lstat(gen.dbPath); !errors.As(err, &errno) {
		t.Fatalf("Lstat(generation) = %v, want an errno", err)
	}
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	var notices []string
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
	runAutoIndex(context.Background(), job)
	defer func() { _ = job.ready.close() }()
	want := "warning: automatic workspace index failed: refusing workspace rebuild: cannot verify damaged index for managed sources (" +
		errno.Error() + "); back up or remove the damaged index before rebuilding; using file and search tools"
	if len(notices) == 0 || notices[len(notices)-1] != want || strings.Count(strings.Join(notices, "\n"), "workspace index failed") != 1 {
		t.Fatalf("notices = %q, want them to end in %q, once", notices, want)
	}
}

// The auto-index's managed-source refusal prints golem's refusal and its
// repair, never the managed source it found (#917).
func TestAutoIndexManagedSourceRefusalLine(t *testing.T) {
	dbPath, workspaceID, _ := managedRebuildFixture(t)
	root := t.TempDir()
	writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
	var notices []string
	// A new vector space: a fresh rebuild would drop the stored managed source.
	job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("other/space", ""), &notices)
	job.workspaceID = workspaceID
	runAutoIndex(context.Background(), job)
	defer func() { _ = job.ready.close() }()
	const want = "warning: automatic workspace index failed: refusing workspace rebuild: active index contains managed sources " +
		`that a fresh rebuild cannot preserve; remove them with "golem source rm" before rebuilding; using file and search tools`
	if len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q, want [%q]", notices, want)
	}
}

func TestRunAutoIndex_RebuildNoticeScreensDataPath(t *testing.T) {
	secret := secretTestValue()
	for _, tc := range []struct {
		name      string
		dirParts  []string
		posixOnly bool
	}{
		{name: "plain secret folder", dirParts: []string{secret}},
		{name: "tab-glued secret folder", dirParts: []string{"a\t" + secret}, posixOnly: true},
		{name: "long secret folder", dirParts: []string{secret, strings.Repeat("d", 120)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.posixOnly && runtime.GOOS == "windows" {
				t.Skip("tab is not valid in Windows folder names")
			}
			root := t.TempDir()
			writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
			baseDir := filepath.Join(append([]string{t.TempDir()}, tc.dirParts...)...)
			if err := os.MkdirAll(baseDir, 0o700); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(baseDir, "k.db")

			var seedNotices []string
			seedJob := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &seedNotices)
			runAutoIndex(context.Background(), seedJob)
			if err := seedJob.ready.close(); err != nil {
				t.Fatal(err)
			}
			active, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:k")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(active.metadataPath); err != nil {
				t.Fatal(err)
			}

			var notices []string
			job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
			runAutoIndex(context.Background(), job)
			defer func() { _ = job.ready.close() }()

			if got := retrieveStateOf(job.ready); got != retrieveReady {
				t.Fatalf("state = %d, want ready; notices = %q", got, notices)
			}
			wantRebuild := "warning: retrieve auto-index rebuilding private store: prior index unavailable (open " +
				dataPathFact(active.metadataPath) + ": " + syscall.ENOENT.Error() + ")"
			if len(notices) != 2 || notices[0] != wantRebuild || !strings.HasPrefix(notices[1], "retrieve: auto-index ready, ") {
				t.Fatalf("notices = %q\nwant rebuild %q then ready line", notices, wantRebuild)
			}
			for _, n := range notices {
				if strings.Contains(n, secret) || strings.Contains(n, secret[3:]) {
					t.Errorf("notice leaked secret: %q", n)
				}
			}
		})
	}
}
