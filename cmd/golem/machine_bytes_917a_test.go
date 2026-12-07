package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/rag"
)

// These tests freeze the machine output and the model-facing text that #917
// keeps byte for byte while it rewords the human failure lines. Each carries
// hostileMarker, so a pin shows the surface does carry what a server, model,
// subprocess or database chose. Every expectation is a literal written from
// the output of the unmodified tree (after the 857 pins' root and port
// normalization), never derived from the code under test.

func pin917(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s =\n%q\nwant\n%q", what, got, want)
	}
}

// TestMachineBytes917RunFailedRemote pins the stream-json run.failed message
// of a turn whose chat route answers 500 with the marker in the body.
func TestMachineBytes917RunFailedRemote(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
		case "/v1/chat/completions":
			http.Error(w, hostileMarker+hostileEscape, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	m := &mock857{Server: srv}
	cfg := cfg857(t, prov857("local", srv.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	exit, out := run857(t, append(headless857(t, cfg, "-no-cap-probe"), "-output-format", "stream-json")...)
	got := string(normalize857([]byte(out), m.subs()))
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	pin917(t, "stdout", got, `{"protocol":1,"runId":"<RUN>","seq":1,"type":"run.started","payload":{}}`+"\n"+
		`{"protocol":1,"runId":"<RUN>","seq":2,"type":"run.failed","payload":{"code":"provider_unavailable","message":"provider: openaicompat: chat stream: openaicompat: 500 Internal Server Error: SECRET-MARKER-917\u001b[31m"}}`+"\n"+
		`{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"provider: openaicompat: chat stream: openaicompat: 500 Internal Server Error: SECRET-MARKER-917\u001b[31m"},"grounding":null}`+"\n")
}

// TestMachineBytes917ProjectContextUntrusted pins the project_context_untrusted
// record when the global config directory cannot be read: the loader's error
// text, path included, reaches error.message.
func TestMachineBytes917ProjectContextUntrusted(t *testing.T) {
	cfgBase, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgBase = filepath.Join(cfgBase, hostileMarker+hostileEscape)
	if err := os.MkdirAll(cfgBase, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfgBase, "golem"), 0o700); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(cfgBase, "golem", "AGENTS.md")
	if err := os.WriteFile(global, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(global, 0); err != nil { // present but unreadable: the open error names the path
		t.Fatal(err)
	}
	if f, err := os.Open(global); err == nil {
		_ = f.Close()
		t.Skip("file permissions do not stop this user from reading the file")
	}
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	args := append(headless857(t, cfg, "-no-cap-probe", "-trust-project-context", "sha256:"+strings.Repeat("0", 64)), "-output-format", "stream-json")
	for i, a := range args { // headless857 passes -no-project-context; this pin needs the loader to run
		if a == "-no-project-context" {
			args = append(args[:i], args[i+1:]...)
			break
		}
	}
	exit, out := run857cEnv(t, []string{"XDG_CONFIG_HOME=" + cfgBase}, args...)
	subs := m.subs()
	subs[filepath.Dir(cfgBase)] = "<TMP>"
	got := string(normalize857([]byte(out), subs))
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	// The escape reaches the record already neutralized as the text \x1b, which
	// the JSON encoder then writes as \\x1b.
	pin917(t, "stdout", got, `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"project_context_untrusted","message":"project context untrusted: expected sha256:0000000000000000000000000000000000000000000000000000000000000000; actual unavailable: open <TMP>/SECRET-MARKER-917\\x1b[31m/golem/AGENTS.md: permission denied"},"grounding":null}`+"\n")
}

// TestMachineBytes917SourceListJSONLastError pins `golem source list -json`
// over a managed document whose stored failure holds the marker. The document
// has no extension: rag takes its MIME type from the host's tables, which map
// .md on Ubuntu but not on Alpine or macOS, and no host maps an empty one.
func TestMachineBytes917SourceListJSONLastError(t *testing.T) {
	deps, _ := sourceTestDeps(t, "test/space")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(root, "notes")
	if err := os.WriteFile(doc, []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := addTestDoc(t, deps, root, doc)
	_, dbPath, workspaceID, err := sourceWorkspace(root, deps.getenv)
	if err != nil {
		t.Fatal(err)
	}
	gen, err := resolveActiveGeneration(context.Background(), dbPath, workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", gen.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := db.Exec(`UPDATE managed_documents SET state='failed', freshness='stale', last_error=?, indexed_at=1700000000, updated_at=1700000000 WHERE id=?`,
		"embed: 500 "+hostileMarker+hostileEscape, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("updated %d rows, want 1", n)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := runSourceWith(context.Background(), []string{"list", "-json", "-root", root}, strings.NewReader(""), &out, &errOut, deps); err != nil {
		t.Fatalf("list: %v\n%s", err, errOut.String())
	}
	got := strings.NewReplacer(id, "<ID>", root, "<ROOT>").Replace(out.String())
	pin917(t, "stdout", got, "[\n"+
		`  {`+"\n"+
		`    "id": "<ID>",`+"\n"+
		`    "title": "notes",`+"\n"+
		`    "kind": "file",`+"\n"+
		`    "origin": "<ROOT>/notes",`+"\n"+
		`    "mime_type": "application/octet-stream",`+"\n"+
		`    "content_hash": "230d8358dc8e8890b4c58deeb62912ee2f20357ae92a5cc861b98e68fe31acb5",`+"\n"+
		`    "source_signature": "{\"version\":2,\"content_hash\":\"230d8358dc8e8890b4c58deeb62912ee2f20357ae92a5cc861b98e68fe31acb5\",\"embedding_model\":\"test-model\",\"chunker\":\"*rag.codeChunker:v=2:max=1500:overlap=200:language=\",\"stable_key_version\":\"v1\"}",`+"\n"+
		`    "indexed_at": 1700000000,`+"\n"+
		`    "vector_space_id": "test/space",`+"\n"+
		`    "tags": [],`+"\n"+
		`    "state": "failed",`+"\n"+
		`    "freshness": "stale",`+"\n"+
		`    "last_error": "embed: 500 SECRET-MARKER-917\u001b[31m",`+"\n"+
		`    "chunk_count": 1,`+"\n"+
		`    "updated_at": 1700000000`+"\n"+
		`  }`+"\n"+
		"]\n")
	pin917(t, "stderr", errOut.String(), "")
}

// TestMachineBytes917AutoIndexModelText pins the text the model reads from the
// retrieve tool after a first auto-index run fails with no earlier reader.
func TestMachineBytes917AutoIndexModelText(t *testing.T) {
	// Probe inputs hold no source code; the file's input does. The file's
	// vector space differs from the probe's, so the build prints its summary
	// line and then fails the staging-versus-probe check.
	mismatched := rag.EmbedderFunc(func(_ context.Context, _ string, inputs []string) (rag.EmbedResult, error) {
		space := "ollama/nomic"
		for _, in := range inputs {
			if strings.Contains(in, "package") {
				space = "other/space"
			}
		}
		vecs := make([][]float64, len(inputs))
		for i := range vecs {
			vecs[i] = realisticTestVector()
		}
		return rag.EmbedResult{Embeddings: vecs, Model: "nomic", Provider: "ollama", VectorSpaceID: space}, nil
	})
	run := func(t *testing.T, mutate func(root, dbPath string, job *autoIndexJob)) string {
		t.Helper()
		tmp, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(tmp, "ws")
		dbPath := filepath.Join(tmp, hostileMarker, "k.db")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		writeWorkspaceFile(t, root, "a.go", "package a\n\nfunc A() {}\n")
		var notices []string
		job := newAutoIndexTestJob(root, dbPath, autoIndexTestEmbedder("ollama/nomic", ""), &notices)
		mutate(root, dbPath, &job)
		runAutoIndex(context.Background(), job)
		defer func() { _ = job.ready.close() }()
		if retrieveStateOf(job.ready) != retrieveFailed {
			t.Fatalf("state = %d, want failed; notices %q", retrieveStateOf(job.ready), notices)
		}
		res, err := job.ready.Invoke(context.Background(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want a non-error result", res, err)
		}
		return strings.NewReplacer(tmp, "<TMP>").Replace(res.Content)
	}
	t.Run("build failure after a summary line", func(t *testing.T) {
		got := run(t, func(_, _ string, job *autoIndexJob) { job.embedder = mismatched })
		pin917(t, "retrieve text", got, "retrieve: the workspace auto-index failed (indexed 1 sources, 2 chunks (0 errors) -> <TMP>/SECRET-MARKER-917/k.db); use read_file, search, glob, and list instead.")
	})
	t.Run("build failure with empty output", func(t *testing.T) {
		got := run(t, func(_, dbPath string, _ *autoIndexJob) {
			// A file where the generations directory belongs: the build fails before it prints.
			if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(generationsPath(dbPath), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		pin917(t, "retrieve text", got, "retrieve: the workspace auto-index failed (golem: read generations directory \"<TMP>/SECRET-MARKER-917/k.generations\": open <TMP>/SECRET-MARKER-917/k.generations: not a directory); use read_file, search, glob, and list instead.")
	})
	t.Run("reader open failure", func(t *testing.T) {
		got := run(t, func(_, _ string, job *autoIndexJob) {
			job.openRetriever = func(context.Context, string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
				return nil, vsDecision{}, rag.StoreStats{}, errors.New("open: " + hostileMarker + hostileEscape)
			}
		})
		pin917(t, "retrieve text", got, "retrieve: the workspace auto-index failed (open: SECRET-MARKER-917\x1b[31m); use read_file, search, glob, and list instead.")
	})
	t.Run("publish failure after a summary line", func(t *testing.T) {
		got := run(t, func(_, dbPath string, job *autoIndexJob) {
			job.openRetriever = func(c context.Context, path string) (*retrievalReader, vsDecision, rag.StoreStats, error) {
				if err := os.Mkdir(activePointerPath(dbPath)+".tmp", 0o700); err != nil {
					return nil, vsDecision{}, rag.StoreStats{}, err
				}
				return realReadOnlyOpen(dbPath)(c, path)
			}
		})
		pin917(t, "retrieve text", got, "retrieve: the workspace auto-index failed (golem: create \"<TMP>/SECRET-MARKER-917/k.active.json.tmp\": open <TMP>/SECRET-MARKER-917/k.active.json.tmp: is a directory); use read_file, search, glob, and list instead.")
	})
}

// TestMachineBytes917SearchToolErrorResult pins the search tool's error result
// for an invalid regex, the text the model reads.
func TestMachineBytes917SearchToolErrorResult(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, err := buildTools(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	var search agent.Tool
	for _, tl := range tools {
		if tl.Spec().Name == "search" {
			search = tl
		}
	}
	if search == nil {
		t.Fatal("no search tool")
	}
	args, _ := json.Marshal(map[string]any{"pattern": "(" + hostileMarker, "regex": true})
	res, err := search.Invoke(context.Background(), args)
	if err != nil || !res.IsError {
		t.Fatalf("Invoke = %+v, %v; want an error result and a nil error", res, err)
	}
	pin917(t, "content", res.Content, "invalid regex: error parsing regexp: missing closing ): `(SECRET-MARKER-917`")
}
