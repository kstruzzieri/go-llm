package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// Late lines (#857 section D): each covered late writer prints one line built
// from facts, never a server's or a library's text.

// lateMarker is server text no late line may print. It carries an ESC
// sequence and a second line, so a leak also breaks the line apart.
const lateMarker = "BODY-MARKER\x1b[31m\nsecond line"

// plainMarker is printable text that only an error's or a command output's
// text carries.
const plainMarker = "PLAIN-MARKER"

// assertLateLine fails unless line is exactly want: one line, without a
// marker or an ESC byte.
func assertLateLine(t *testing.T, line, want string) {
	t.Helper()
	if strings.Contains(line, "BODY-MARKER") || strings.Contains(line, plainMarker) || strings.ContainsAny(line, "\x1b\n") {
		t.Errorf("late line carries foreign text: %q", line)
	}
	if line != want {
		t.Errorf("late line = %q\nwant        %q", line, want)
	}
}

// failingRouter is golem's provider bootstrap over one openai-compat server
// that lists its models, then answers every other request with HTTP 500 and
// lateMarker as the body; with passProbe it embeds the auto-index startup
// probe. It returns the router, the config's chain for role and the count of
// requests the server failed.
func failingRouter(t *testing.T, role string, passProbe bool) (*provider.Router, []string, *atomic.Int64) {
	t.Helper()
	var failed atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"embed-model"},{"id":"summary-model"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if passProbe && strings.Contains(string(body), "golem startup index probe") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"embedding": realisticTestVector(), "index": 0}}, "model": "embed-model"})
			return
		}
		failed.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, lateMarker)
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"lc": {BaseURL: srv.URL, APIFormat: "openai-compat"}},
		Models: map[string]config.ModelConfig{
			"embed": {Name: "embed-model", Provider: "lc", Type: "embedding", ContextWindow: 8192, Capabilities: []string{"embed"}},
			"sum":   {Name: "summary-model", Provider: "lc", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{"agent": "sum", "embedding": "embed", "summarize": "sum"},
	}
	bundle, err := providerbootstrap.New(t.Context(), providerbootstrap.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bundle.Close() })
	chain, err := cfg.RoleFallbackChain(role)
	if err != nil {
		t.Fatal(err)
	}
	return bundle.Router, chain, &failed
}

// failingEmbedder is the auto-index chain embedder main.go builds, routed to
// a server that fails embed requests with HTTP 500 and lateMarker (all of
// them, or all but the startup probe).
func failingEmbedder(t *testing.T, passProbe bool) (rag.Embedder, *atomic.Int64) {
	t.Helper()
	router, chain, failed := failingRouter(t, "embedding", passProbe)
	return newChainEmbedder(func(ctx context.Context, rr provider.RoutingRequest) (embedExecutor, error) {
		return router.Route(ctx, rr)
	}, chain, nil), failed
}

// probeSpaceEmbedder answers the startup probe in ollama/nomic and every
// workspace input in docs, so a build fails after executeIndex has printed
// its "indexed ... -> <db path>" line.
func probeSpaceEmbedder(docs string) rag.Embedder {
	return rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		vsid := docs
		if len(inputs) == 1 && inputs[0] == "golem startup index probe" {
			vsid = "ollama/nomic"
		}
		vecs := make([][]float64, len(inputs))
		for i := range vecs {
			vecs[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vecs, VectorSpaceID: vsid}, nil
	})
}

// markedDBPath is an index path whose directory names plainMarker, so the
// output line executeIndex prints for it carries the marker.
func markedDBPath(t *testing.T) string {
	return filepath.Join(t.TempDir(), plainMarker, "k.db")
}

// seededRefreshJob is an auto-index job over a workspace that already has a
// published generation, served by an installed reader: a refresh.
func seededRefreshJob(t *testing.T, root, dbPath, seedSpace string, emb rag.Embedder, notices *[]string) autoIndexJob {
	t.Helper()
	var seedNotices []string
	seed := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder(seedSpace, ""), &seedNotices)
	runAutoIndex(context.Background(), seed)
	_ = seed.ready.close()
	job := newAutoIndexTestJob(root, dbPath, emb, notices)
	installActiveTestReader(t, job.ready, dbPath)
	t.Cleanup(func() { _ = job.ready.close() })
	return job
}

func TestLateNoticesWithholdServerText(t *testing.T) {
	t.Run("refresh embed HTTP 500", func(t *testing.T) {
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		emb, failed := failingEmbedder(t, false)
		var notices []string
		job := seededRefreshJob(t, root, dbPath, "ollama/nomic", emb, &notices)
		runAutoIndex(context.Background(), job)
		if failed.Load() == 0 {
			t.Fatal("the embedding server received no request")
		}
		if len(notices) != 1 {
			t.Fatalf("notices = %q, want one line", notices)
		}
		assertLateLine(t, notices[0], "warning: automatic workspace index refresh failed: HTTP 500 Internal Server Error")
	})
	t.Run("first run embed HTTP 500", func(t *testing.T) {
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		emb, failed := failingEmbedder(t, false)
		var notices []string
		job := newAutoIndexTestJob(root, dbPath, emb, &notices)
		runAutoIndex(context.Background(), job)
		if failed.Load() == 0 {
			t.Fatal("the embedding server received no request")
		}
		if len(notices) != 1 {
			t.Fatalf("notices = %q, want one line", notices)
		}
		assertLateLine(t, notices[0], "warning: automatic workspace index failed: HTTP 500 Internal Server Error; using file and search tools")
	})
	t.Run("refresh index HTTP 500", func(t *testing.T) {
		// The probe passes and every workspace embed fails: the cause reaches
		// the line from the build's own error tree, not its printed output.
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		emb, failed := failingEmbedder(t, true)
		var notices []string
		job := seededRefreshJob(t, root, dbPath, "ollama/nomic", emb, &notices)
		runAutoIndex(context.Background(), job)
		if failed.Load() == 0 {
			t.Fatal("the embedding server received no workspace request")
		}
		if len(notices) != 1 {
			t.Fatalf("notices = %q, want one line", notices)
		}
		assertLateLine(t, notices[0], "warning: automatic workspace index refresh failed: HTTP 500 Internal Server Error")
	})
	t.Run("refresh index output", func(t *testing.T) {
		root, dbPath := t.TempDir(), markedDBPath(t)
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		var notices []string
		// The active generation's space differs from the probe's, so the
		// refresh rebuilds, and the rebuilt space does not match the probe.
		job := seededRefreshJob(t, root, dbPath, "other/vs", probeSpaceEmbedder("other/vs"), &notices)
		err := executeAutoIndex(context.Background(), job)
		if err == nil || !strings.Contains(err.Error(), "does not match successful probe") {
			t.Fatalf("executeAutoIndex = %v, want the space mismatch kept in the returned error", err)
		}
		if len(notices) != 1 {
			t.Fatalf("notices = %q, want one line", notices)
		}
		assertLateLine(t, notices[0], "warning: automatic workspace index refresh failed: the index run failed")
	})
	t.Run("summaries", func(t *testing.T) {
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		var notices []string
		job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		called := false
		job.summarize = func(context.Context, rag.SourceSummaryInput) (rag.GeneratedSourceSummary, error) {
			called = true
			return rag.GeneratedSourceSummary{}, errors.New(lateMarker)
		}
		runAutoIndex(context.Background(), job)
		t.Cleanup(func() { _ = job.ready.close() })
		if !called {
			t.Fatal("the summarizer was not called")
		}
		if len(notices) != 2 {
			t.Fatalf("notices = %q, want the ready line and one summaries line", notices)
		}
		assertLateLine(t, notices[1], "warning: retrieve auto-index progressive summaries incomplete")
	})
	t.Run("summaries store", func(t *testing.T) {
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		var notices []string
		job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		called := false
		// The model answers; the staging store then refuses the write.
		job.summarize = func(ctx context.Context, in rag.SourceSummaryInput) (rag.GeneratedSourceSummary, error) {
			called = true
			staged, err := filepath.Glob(filepath.Join(generationsPath(dbPath), "*", "index.db"))
			if err != nil || len(staged) != 1 {
				t.Fatalf("staging databases = %v (%v), want one", staged, err)
			}
			db, err := sql.Open("sqlite", sqlitetest.FileURI(t, staged[0], ""))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			if _, err := db.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS refuse BEFORE INSERT ON source_summaries BEGIN SELECT RAISE(ABORT, '`+plainMarker+`'); END`); err != nil {
				t.Fatal(err)
			}
			return rag.GeneratedSourceSummary{Abstract: "a", Overview: "o", Model: "m"}, nil
		}
		runAutoIndex(context.Background(), job)
		t.Cleanup(func() { _ = job.ready.close() })
		if !called {
			t.Fatal("the summarizer was not called")
		}
		if len(notices) != 2 {
			t.Fatalf("notices = %q, want the ready line and one summaries line", notices)
		}
		assertLateLine(t, notices[1], "warning: retrieve auto-index progressive summaries incomplete")
	})
	t.Run("cleanup", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a directory its owner cannot write into")
		}
		root, dbPath := t.TempDir(), filepath.Join(t.TempDir(), "indexes", "k.db")
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		var notices []string
		job := seededRefreshJob(t, root, dbPath, "ollama/nomic", autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		// A superseded generation whose removal fails on a locked subdirectory.
		locked := filepath.Join(generationsPath(dbPath), strings.Repeat("b", 32), plainMarker)
		writeWorkspaceFile(t, locked, "f", "x")
		if err := os.Chmod(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		runAutoIndex(context.Background(), job)
		if len(notices) != 2 {
			t.Fatalf("notices = %q, want the cleanup line and the ready line", notices)
		}
		assertLateLine(t, notices[0], "warning: retrieve auto-index superseded generation cleanup incomplete")
	})
	// compress drives the real runtime's compression through golem's router
	// summarizer over chain, returning the stderr lines and summarizer calls.
	compress := func(t *testing.T, router *provider.Router, chain []string) ([]string, int64) {
		t.Helper()
		var calls atomic.Int64
		summarize := agent.NewRouterSummarizerWithUsage(router, chain, nil)
		var stderr strings.Builder
		rt, err := golemruntime.New(context.Background(), golemruntime.Options{
			Root:   t.TempDir(),
			Budget: agent.Budget{InputCeiling: 32 * 1024},
			Summarizer: func(ctx context.Context, prior string, old []conversation.Message) (string, error) {
				calls.Add(1)
				return summarize(ctx, prior, old)
			},
			OnWarning:    runtimeWarning(&stderr),
			Orchestrator: agent.New(&captureCaller{answer: strings.Repeat("a", 20*1024)}, agent.ContextManager{}),
		})
		if err != nil {
			t.Fatal(err)
		}
		// Five 40 KiB exchanges on one persisted thread cross the 16 KiB-token
		// trigger with more than the four-message floor to fold.
		for i := range 5 {
			if _, err := rt.Run(context.Background(), golemruntime.Turn{
				ThreadID: "thread-late", RunID: fmt.Sprintf("run-late-%d", i),
				Message: fmt.Sprintf("%d-%s", i, strings.Repeat("q", 20*1024)),
			}, func(golemruntime.Event) error { return nil }); err != nil {
				t.Fatalf("Run %d: %v", i, err)
			}
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
		if len(lines) == 0 || lines[0] == "" {
			t.Fatalf("no compression warning; stderr %q", stderr.String())
		}
		return lines, calls.Load()
	}
	t.Run("compression", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		router, chain, failed := failingRouter(t, "summarize", false)
		lines, calls := compress(t, router, chain)
		if calls == 0 || failed.Load() == 0 {
			t.Fatalf("summarizer calls = %d, failed requests = %d; want both", calls, failed.Load())
		}
		for _, line := range lines {
			assertLateLine(t, line, "warning: conversation compression failed: HTTP 500 Internal Server Error")
		}
	})
	t.Run("compression routing refusal", func(t *testing.T) {
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		router, _, failed := failingRouter(t, "summarize", false)
		// The router refuses a chat-less embedding model before any request.
		lines, calls := compress(t, router, []string{"lc/embed-model"})
		if calls == 0 || failed.Load() != 0 {
			t.Fatalf("summarizer calls = %d, failed requests = %d; want calls and no request", calls, failed.Load())
		}
		for _, line := range lines {
			assertLateLine(t, line, "warning: conversation compression failed")
		}
	})
	t.Run("feedback disable", func(t *testing.T) {
		var lines []string
		svc := &feedbackService{warn: newFeedbackNotifier(func(s string) { lines = append(lines, s) })}
		svc.disable("write", errors.New(lateMarker))
		if len(lines) != 1 {
			t.Fatalf("lines = %q, want one", lines)
		}
		assertLateLine(t, lines[0], "warning: behavioral feedback recording disabled (write): the feedback database reported an error")
	})
	t.Run("feedback disable at close timeout", func(t *testing.T) {
		// close's timeout cancels the worker context, and SQLite returns
		// ctx.Err() for the write it stopped: not the database's error.
		var lines []string
		svc := &feedbackService{warn: newFeedbackNotifier(func(s string) { lines = append(lines, s) })}
		svc.disable("write", fmt.Errorf("record batch: %w", context.Canceled))
		if len(lines) != 1 {
			t.Fatalf("lines = %q, want one", lines)
		}
		assertLateLine(t, lines[0], "warning: behavioral feedback recording disabled (write): interrupted")
	})
	t.Run("history", func(t *testing.T) {
		root := t.TempDir()
		getenv, _ := historyEnv(t, root)
		var warns []string
		h := newGoalHistory(getenv, root, collectWarnings(&warns))
		defer func() { _ = h.Close() }()
		h.write = func([]byte) (int, error) { return 0, errors.New(lateMarker) }
		h.Record("one")
		if len(warns) != 1 {
			t.Fatalf("warnings = %q, want one", warns)
		}
		assertLateLine(t, warns[0], "warning: goal history is no longer saved: a write to the history file failed")
	})
}

// The message the retrieve tool serves the model after a failed first run
// keeps its bytes (ruling T5-R1): only the human line changed.
func TestAutoIndexFailMessageForModelUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		emb   rag.Embedder
		model string
	}{
		{
			name: "probe",
			emb: rag.EmbedderFunc(func(context.Context, string, []string) (rag.EmbedResult, error) {
				return rag.EmbedResult{}, errors.New("model-visible reason")
			}),
			model: "retrieve: the workspace auto-index failed (golem: embed probe (ollama/nomic): model-visible reason); use read_file, search, glob, and list instead.",
		},
		{
			// The first line executeIndex printed, as autoIndexFailReason
			// picks it; the model string has always carried it.
			name:  "index output",
			emb:   probeSpaceEmbedder("other/vs"),
			model: "retrieve: the workspace auto-index failed (indexed 1 sources, 2 chunks (0 errors) -> %s); use read_file, search, glob, and list instead.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, dbPath := t.TempDir(), markedDBPath(t)
			writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
			if strings.Contains(tc.model, "%s") {
				tc.model = fmt.Sprintf(tc.model, dbPath)
			}
			var notices []string
			job := newAutoIndexTestJob(root, dbPath, tc.emb, &notices)
			runAutoIndex(context.Background(), job)
			result, err := job.ready.Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
			if err != nil || result.Content != tc.model {
				t.Fatalf("served = %q, %v\nwant     %q", result.Content, err, tc.model)
			}
			if len(notices) != 1 {
				t.Fatalf("notices = %q, want one", notices)
			}
			assertLateLine(t, notices[0], "warning: automatic workspace index failed: the index run failed; using file and search tools")
		})
	}
}

func TestReadyLineCleansFields(t *testing.T) {
	stats := rag.StoreStats{TotalSources: 1}
	got := autoIndexReadyLine(indexSidecar{Status: "complete", VectorSpaceID: "ollama/nomic\x1b[31m\nX", IndexedAt: "2026-12-05\x1b]8;;\a"}, stats)
	if want := `retrieve: auto-index ready, 1 sources, ollama/nomic\x1b[31m\nX, updated 2026-12-05\x1b]8;;\a`; got != want {
		t.Errorf("ready line = %q\nwant         %q", got, want)
	}
	got = autoIndexReadyLine(indexSidecar{Status: "partial", ErrorCount: 1}, stats)
	if want := `warning: retrieve auto-index partial, 1 sources, 1 errors; retrieval enabled; rerun "golem index" for this workspace`; got != want {
		t.Errorf("partial line = %q\nwant           %q", got, want)
	}
	// An adopted partial generation names the same workspace: golem may run
	// with -root elsewhere, and golem index from the shell's directory would
	// index that one (#857 X12).
	got = autoGenerationLine(generationMetadata{Status: "partial", ErrorCount: 2}, stats)
	if want := `retrieve: auto index is partial, 1 sources, 2 errors from last run; rerun "golem index" for this workspace`; got != want {
		t.Errorf("adopted partial line = %q\nwant                   %q", got, want)
	}
}

// Both retrieval wrappers (automatic and explicit -rag-db) print a close
// failure as one late line with no error text.
func TestRetrievalCloseErrorCleaned(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(map[bool]string{false: "automatic", true: "explicit"}[explicit], func(t *testing.T) {
			configPath, root := writeRunLifecycleConfig(t)
			stdin, stdout, stderr := runTestFiles(t)
			args := []string{"-config", configPath, "-root", root, "-profile", "trusted", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context"}
			if explicit {
				dbPath := filepath.Join(t.TempDir(), "explicit.db")
				seedIndex(t, dbPath, workspaceID(root), "test/qwen3-embedding:8b")
				args = append(args, "-rag-db", dbPath)
			}
			errStop := errors.New("stop after startup")
			err := run(args, stdin, stdout, stderr, runHooks{
				startAutoIndex: func() func() { return func() {} },
				afterAutoIndexStart: func(_ lineSourceMode, retrieve agent.Tool, _ *feedbackService) error {
					ready, ok := retrieve.(*readyRetrieve)
					if !ok {
						t.Fatalf("retrieve tool = %T, want *readyRetrieve", retrieve)
					}
					ready.install(newRetrievalReader(&countingTool{content: "x"}, func() error { return errors.New(lateMarker) }), "ready")
					return errStop
				},
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("run error = %v, want test stop", err)
			}
			got := readRunTestFile(t, stderr)
			var lines []string
			for _, line := range strings.Split(got, "\n") {
				if strings.Contains(line, "retrieval close") || strings.Contains(line, "BODY-MARKER") || strings.Contains(line, "second line") {
					lines = append(lines, line)
				}
			}
			if len(lines) != 1 {
				t.Fatalf("close lines = %q, want one; stderr:\n%s", lines, got)
			}
			assertLateLine(t, lines[0], "warning: retrieval close failed: the index database reported an error")
		})
	}
}

func TestEditorFallbackCleaned(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"marker", errors.New(lateMarker), "golem: line editing unavailable (terminal setup failed); using basic input"},
		{"path error", &fs.PathError{Op: "ioctl", Path: "/dev/tty", Err: syscall.ENOTTY}, "golem: line editing unavailable (ioctl /dev/tty: " + syscall.ENOTTY.Error() + "); using basic input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEditorFixture(t, editorOpts{in: strings.NewReader("first\n"), ops: &fakeTermOps{makeRawErr: tc.err}})
			if line, ok, err := f.readGoal(t); err != nil || !ok || line != "first" {
				t.Fatalf("fallback read = %q ok=%v err=%v", line, ok, err)
			}
			assertLateLine(t, strings.TrimSuffix(f.errOut.String(), "\n"), tc.want)
		})
	}
}

// A deferred -dispatch-role entry names its chain, in the golem section,
// the headless notes and /status alike; the agent chain's stays as it was.
func TestDispatchDeferredNoteNamesChain(t *testing.T) {
	deferred := func(chain chainKind, sel string) chainOutcome {
		return chainOutcome{chain: chain, selector: sel, key: provider.ModelKey{Provider: "p", Model: strings.TrimPrefix(sel, "p/")}, position: 1, chainLen: 2, cause: outcomeDeferred}
	}
	sess := &replSession{selection: modelSelection{checkOutcomes: []chainOutcome{deferred(chainAgent, "p/now")}}}
	v := &startupView{dispatch: []chainOutcome{deferred(chainDispatch, "p/child")}}
	for _, headless := range []bool{false, true} {
		notes := liveNotes(sess, v, headless)
		want := []string{
			"p/now (fallback 1) will be checked before golem first routes to it",
			"-dispatch-role chain: p/child (fallback 1) will be checked before golem first routes to it",
		}
		if strings.Join(notes, "\n") != strings.Join(want, "\n") {
			t.Errorf("headless=%v notes = %q\nwant %q", headless, notes, want)
		}
	}
}

// Each runtime warning is worded from its type (ruling T5-R3); only safeCause
// words reach the line, and an untyped warning gets the generic line.
func TestRuntimeWarningLines(t *testing.T) {
	chmod := &fs.PathError{Op: "chmod", Path: "/s/sessions.db", Err: syscall.EPERM}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"compression", &golemruntime.CompressionWarning{Err: errors.New(lateMarker)}, "warning: conversation compression failed"},
		// A Ctrl-C after the answer cancels the run context compression uses:
		// in flight, net/http wraps the cancel in *url.Error ("no response" to
		// safeCause); before the request, the router returns it raw.
		{"compression interrupted in flight", &golemruntime.CompressionWarning{Err: fmt.Errorf("golem: compress thread %q: %w", "t", &url.Error{Op: "Post", URL: "http://127.0.0.1:1/v1/chat/completions", Err: context.Canceled})}, "warning: conversation compression failed: interrupted"},
		{"compression interrupted before request", &golemruntime.CompressionWarning{Err: fmt.Errorf("golem: compress thread %q: %w", "t", context.Canceled)}, "warning: conversation compression failed: interrupted"},
		{"compressed save", &golemruntime.CompressionWarning{Err: errors.New(lateMarker), Saving: true}, "warning: the compressed conversation was not saved: the session database reported an error"},
		{"compressed save interrupted", &golemruntime.CompressionWarning{Err: fmt.Errorf("save compressed conversation: %w", context.Canceled), Saving: true}, "warning: the compressed conversation was not saved: interrupted"},
		{"hardening errno", &golemruntime.SessionHardeningWarning{Err: fmt.Errorf("golem: secure session database: %w", chmod)}, "warning: session files could not be secured: chmod /s/sessions.db: " + syscall.EPERM.Error()},
		{"hardening text", &golemruntime.SessionHardeningWarning{Err: errors.New(lateMarker)}, "warning: session files could not be secured: their permissions could not be set"},
		{"untyped", errors.New(lateMarker), "warning: a background session step failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr strings.Builder
			runtimeWarning(&stderr)(tc.err)
			out := stderr.String()
			if !strings.HasSuffix(out, "\n") {
				t.Fatalf("warning %q does not end its line", out)
			}
			assertLateLine(t, strings.TrimSuffix(out, "\n"), tc.want)
		})
	}
}
