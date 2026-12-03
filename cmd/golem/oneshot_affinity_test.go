package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/datadir"
)

// TestOneShotSendsOpenCodeSessionHeader pins #911: OpenCode Go rejects a
// request without x-opencode-session, and one-shot mode has no session, so
// each -p run must still send a per-run session id. The real CLI path, router
// and openai-compat client are wired to a stub that answers like OpenCode.
// The stub is local, so the opencode affinity mode is set explicitly; for an
// opencode.ai base URL it is inferred (openaicompat.InferCacheAffinity).
func TestOneShotSendsOpenCodeSessionHeader(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	var (
		mu  sync.Mutex
		ids []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
		case "/v1/chat/completions":
			id := r.Header.Get("x-opencode-session")
			mu.Lock()
			ids = append(ids, id)
			mu.Unlock()
			if id == "" {
				http.Error(w, "Request is missing x-opencode-session and cannot be routed efficiently.", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	configPath := filepath.Join(t.TempDir(), "models.json")
	configJSON := `{
  "providers": {"oc": {"base_url": "` + server.URL + `", "api_format": "openai-compat", "cache_affinity": "opencode", "timeout": "5s"}},
  "models": {"agent": {"name": "agent-model", "provider": "oc", "type": "dense", "context_window": 32768,
    "capabilities": ["chat", "generate", "stream", "tool_call"]}},
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(configPath, []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Two runs: each must carry an id, and they must not share one.
	for range 2 {
		stdin, stdout, stderr := runTestFiles(t)
		err := run([]string{"-config", configPath, "-root", t.TempDir(), "-p", "say done",
			"-no-probe", "-no-cap-probe", "-no-rag", "-no-project-context"},
			stdin, stdout, stderr)
		if err != nil {
			t.Fatalf("one-shot run: %v\nstderr:\n%s", err, readRunTestFile(t, stderr))
		}
		if got := readRunTestFile(t, stdout); got != "done\n" {
			t.Fatalf("stdout = %q, want the answer", got)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("chat requests = %d, want 2", len(ids))
	}
	if ids[0] == ids[1] {
		t.Errorf("two one-shot runs shared session id %q", ids[0])
	}

	// The id is an affinity key only: one-shot still persists no session.
	dbPath, err := datadir.SessionDBPath(func(k string) string {
		if k == "XDG_DATA_HOME" {
			return dataHome
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Errorf("one-shot wrote session state at %s (stat err %v)", dbPath, err)
	}
}
