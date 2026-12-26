package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests cover a session between its prompt and its first goal, while the
// deferred preflight is still to run (#946).

// lazyServer lists models and answers every chat, recording each request body.
type lazyServer struct {
	*httptest.Server
	mu    sync.Mutex
	chats []map[string]any
}

func newLazyServer(t *testing.T, models ...string) *lazyServer {
	t.Helper()
	s := &lazyServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			var data []map[string]any
			for _, m := range models {
				data = append(data, map[string]any{"id": m})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.mu.Lock()
			s.chats = append(s.chats, body)
			s.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"content":"answered"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`+"\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *lazyServer) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.chats...)
}

// lazyModel is one models.json role on provider "local"; caps "" leaves tool
// support to the preflight and window 0 leaves the context size unknown.
func lazyModel(name, caps string, window int) string {
	out := fmt.Sprintf(`{"name": %q, "provider": "local", "type": "dense"`, name)
	if caps != "" {
		out += `, "capabilities": [` + caps + `]`
	}
	if window > 0 {
		out += fmt.Sprintf(`, "context_window": %d`, window)
	}
	return out + "}"
}

const (
	lazyToolCaps = `"chat", "stream", "tool_call"`
	lazyChatCaps = `"chat", "stream"`
)

func startLazyREPL(t *testing.T, baseURL, models string, args ...string) *liveREPL {
	t.Helper()
	return startLazyREPLHooked(t, runHooks{}, baseURL, models, args...)
}

func startLazyREPLHooked(t *testing.T, hooks runHooks, baseURL, models string, args ...string) *liveREPL {
	t.Helper()
	hooks.forceLazyPreflight = true
	cfg := filepath.Join(t.TempDir(), "models.json")
	body := fmt.Sprintf(`{"providers": {"local": {"base_url": %q, "api_format": "openai-compat"}}, "models": {%s}, "defaults": {"agent": "agent"}}`, baseURL, models)
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return startLiveREPL(t, hooks, append([]string{
		"-config", cfg, "-root", t.TempDir(), "-no-session", "-no-memory", "-no-rag", "-no-git-context", "-no-project-context", "-no-color",
	}, args...)...)
}

func mustContain(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing %q:\n%s", what, want, got)
		}
	}
}

func mustNotContain(t *testing.T, what, got string, bans ...string) {
	t.Helper()
	for _, ban := range bans {
		if strings.Contains(got, ban) {
			t.Errorf("%s contains %q:\n%s", what, ban, got)
		}
	}
}

// deadURL is a loopback address nothing listens on.
func deadURL(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	return s.URL
}

// scanOnly makes discovery scan rawURL's port and no other.
func scanOnly(t *testing.T, rawURL string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	low, high := backendScanPortLow, backendScanPortHigh
	backendScanPortLow, backendScanPortHigh = port, port
	t.Cleanup(func() { backendScanPortLow, backendScanPortHigh = low, high })
}

// A startup model that fails its check must not stop /model set from replacing
// it, on the configured port or on one discovery had to find.
func TestLazyPreflight_ModelSetReplacesAFailingStartupModel(t *testing.T) {
	for _, discovered := range []bool{false, true} {
		t.Run(fmt.Sprintf("discovered=%v", discovered), func(t *testing.T) {
			srv := newLazyServer(t, "no-tools", "tools")
			base, args := srv.URL, []string{"-no-probe"}
			if discovered {
				scanOnly(t, srv.URL)
				base, args = deadURL(t), nil
			}
			repl := startLazyREPL(t, base, `"agent": `+lazyModel("no-tools", lazyChatCaps, 32768)+`, "alt": `+lazyModel("tools", lazyToolCaps, 32768), args...)

			mustContain(t, "the first goal", repl.cmd("hello"), "preflight failed:", "local/no-tools")
			// A refused switch leaves the old selection, still repairable.
			mustContain(t, "a refused switch", repl.cmd("/model set missing"), "model unchanged:")
			mustContain(t, "/model after it", repl.cmd("/model"), "chain: local/no-tools")
			status := repl.cmd("/status")
			mustContain(t, "/status after it", status, base)
			if discovered { // only the refused switch used this port
				mustNotContain(t, "/status after it", status, srv.URL)
			}

			got := repl.cmd("/model set alt")
			mustContain(t, "/model set", got, "chain: local/tools", "chain minimum")
			mustNotContain(t, "/model set", got, "preflight failed", "model unchanged")
			mustNotContain(t, "/status after /model set", repl.cmd("/status"), "checked before the first goal")
			mustContain(t, "the goal after it", repl.cmd("hello again"), "answered")

			reqs := srv.requests()
			if len(reqs) != 1 || reqs[0]["model"] != "tools" {
				t.Errorf("chat requests = %v, want one to tools", reqs)
			}
			_ = repl.close()
		})
	}
}

// A refused switch leaves the session on the provider stack it had: the one it
// prepared is closed.
func TestLazyPreflight_RefusedModelSetKeepsTheProviderStack(t *testing.T) {
	srv, base := newLazyServer(t, "tools"), deadURL(t)
	scanOnly(t, srv.URL)
	var sess *replSession
	repl := startLazyREPLHooked(t, runHooks{afterSessionReady: func(s *replSession) error { sess = s; return nil }},
		base, `"agent": `+lazyModel("tools", lazyToolCaps, 32768))
	mustContain(t, "/model set", repl.cmd("/model set missing"), "model unchanged:")
	_ = repl.close()
	if got := sess.selection.effective.Config().Providers["local"].BaseURL; got != base {
		t.Errorf("the selection routes to %q after a refused switch, want %q", got, base)
	}
	if n := len(sess.switchedBundles); n != 0 {
		t.Errorf("a refused switch left %d provider stack(s) in the session", n)
	}
}

// /model set settles only the chain it was given: an explicit dispatch chain is
// still checked before the first goal.
func TestLazyPreflight_ModelSetStillChecksTheDispatchChain(t *testing.T) {
	srv := newLazyServer(t, "no-tools", "tools")
	repl := startLazyREPL(t, srv.URL, `"agent": `+lazyModel("tools", lazyToolCaps, 32768)+`, "child": `+lazyModel("no-tools", lazyChatCaps, 32768)+`, "alt": `+lazyModel("tools", lazyToolCaps, 32768),
		"-no-probe", "-dispatch", "-dispatch-role", "child")
	mustContain(t, "/model set", repl.cmd("/model set alt"), "chain: local/tools")
	mustContain(t, "the goal", repl.cmd("hello"), "preflight failed:", "local/no-tools")
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Errorf("a refused goal still sent %d chat request(s)", len(reqs))
	}
	_ = repl.close()
}

// The thinking setting a command shows or changes before the first goal is the
// one that goal sends.
func TestLazyPreflight_ThinkSettingBeforeTheFirstGoal(t *testing.T) {
	models := `"agent": ` + lazyModel("one", lazyToolCaps, 32768) + `, "alt": ` + lazyModel("two", lazyToolCaps, 32768)
	for _, tc := range []struct {
		name, line, want string
		effort           any
	}{
		{"untouched", "/think", "think: high", "high"},
		{"reset", "/think default", "think: default (model decides)", nil},
		{"changed", "/think low", "think: low", "low"},
		{"kept by /model set", "/model set alt", "think: high", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newLazyServer(t, "one", "two")
			repl := startLazyREPL(t, srv.URL, models, "-no-probe", "-think", "high")
			mustContain(t, "/status", repl.cmd("/status"), "think: high")
			mustContain(t, tc.line, repl.cmd(tc.line), tc.want)
			mustContain(t, "the goal", repl.cmd("hello"), "answered")
			mustContain(t, "/think after it", repl.cmd("/think"), tc.want)
			reqs := srv.requests()
			if len(reqs) != 1 {
				t.Fatalf("chat requests = %d, want 1", len(reqs))
			}
			if got := reqs[0]["reasoning_effort"]; got != tc.effort {
				t.Errorf("reasoning_effort sent = %v, want %v", got, tc.effort)
			}
			_ = repl.close()
		})
	}
}

// Before the preflight golem knows no context size and says so; the problems
// the preflight then finds are shown once, not left for /status.
func TestLazyPreflight_ReportsWhatItHasNotCheckedThenWhatItFound(t *testing.T) {
	srv := newLazyServer(t, "tools")
	repl := startLazyREPL(t, srv.URL, `"agent": `+lazyModel("tools", lazyToolCaps, 0), "-no-probe")
	const unchecked = "input ceiling: not checked yet"
	for _, line := range []string{"/model", "/context", "/status"} {
		got := repl.cmd(line)
		mustContain(t, line, got, unchecked)
		mustNotContain(t, line, got, "8192 tokens")
	}
	mustContain(t, "/status", repl.cmd("/status"), "tool support: checked before the first goal")

	const problem = "the input ceiling defaulted to 8192 tokens"
	mustContain(t, "the first goal", repl.cmd("hello"), "1 needs attention", problem, `set "context_window"`)
	mustNotContain(t, "the second goal", repl.cmd("hello again"), "needs attention")
	got := repl.cmd("/status")
	mustContain(t, "/status after it", got, problem)
	mustNotContain(t, "/status after it", got, unchecked, "checked before the first goal")
	_ = repl.close()
}

// A primary model that fails its check, with a fallback that passes, is news at
// the first goal: the goal runs on the fallback.
func TestLazyPreflight_ReportsAFailingPrimary(t *testing.T) {
	srv := newLazyServer(t, "no-tools", "tools")
	agent := strings.TrimSuffix(lazyModel("no-tools", lazyChatCaps, 32768), "}") + `, "fallbacks": ["spare"]}`
	repl := startLazyREPL(t, srv.URL, `"agent": `+agent+`, "spare": `+lazyModel("tools", lazyToolCaps, 32768), "-no-probe")
	mustContain(t, "the first goal", repl.cmd("hello"), "1 needs attention", "local/no-tools", "answered")
	mustNotContain(t, "the second goal", repl.cmd("hello again"), "needs attention")
	_ = repl.close()
}

// An index job that cannot reach its embedding server before the first goal
// waits for it instead of reporting a failure: the preflight can still find
// the server, and restarts the job.
func TestLazyPreflight_IndexWaitsForTheServerPreflight(t *testing.T) {
	var up atomic.Bool
	srv := newUseServer(t, "chat-a", "emb")
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/embeddings" && !up.Load() {
			http.Error(w, "loading", http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, srv.URL+r.URL.Path, bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(front.Close)

	store, root := newUseWorkspace(t)
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, front.URL, "chat-a", withEmbedding("emb")))
	var sess *replSession
	hooks := runHooks{
		afterSessionReady:  func(s *replSession) error { sess = s; return nil },
		forceLazyPreflight: true,
		turnGateOptions:    []turnGateOption{withTurnGateQuietWindow(0), withTurnGateCooldown(0)},
		// The job starts before this hook runs; let it reach the dead server.
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			for deadline := time.Now().Add(10 * time.Second); !sess.lazyPreflight.indexYielded.Load(); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					return fmt.Errorf("the index job never yielded")
				}
			}
			if got, want := retrieveStatus(sess), "retrieve: warming (deferred until the first goal)"; got != want {
				t.Errorf("status = %q, want %q", got, want)
			}
			up.Store(true)
			return nil
		},
	}
	out, errOut, _ := runUseSessionHooked(t, root, []string{"-profile", "trusted", "-use", "user/alpha", "-no-session"}, hooks,
		useStep{line: "hello"},
		useStep{line: "/exit", await: "auto-index ready"},
	)
	mustNotContain(t, "the session", out+errOut, "automatic workspace index failed")
}

// /use checks the new profile's models with real requests, so the running index
// job yields to it, even when only the new profile's chat shares its server.
func TestUseHoldsTheIndexDuringItsChecks(t *testing.T) {
	var (
		embedding, checking     atomic.Int32
		embeds, checks, overlap atomic.Int32
	)
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"emb"},{"id":"mystery"}]}`)
		case "/v1/embeddings":
			embedding.Add(1)
			defer embedding.Add(-1)
			embeds.Add(1)
			if checking.Load() > 0 {
				overlap.Add(1)
			}
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			time.Sleep(20 * time.Millisecond)
			data := make([]map[string]any, len(req.Input))
			for i := range data {
				data[i] = map[string]any{"index": i, "embedding": []float64{1, .5, .25, .125}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "emb", "data": data})
		case "/v1/chat/completions":
			checking.Add(1)
			defer checking.Add(-1)
			checks.Add(1)
			if embedding.Load() > 0 {
				overlap.Add(1)
			}
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, mcCalled)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(b.Close)
	a := newUseServer(t, "chat-a")

	store, root := newUseWorkspace(t)
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("n%d.md", i)), fmt.Appendf(nil, "note %d\n", i), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// alpha chats on a and embeds on b: no shared host. beta chats on b, with a
	// model whose tool support only a request can settle.
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", func(doc map[string]any) {
		withEmbedding("emb")(doc)
		doc["providers"].(map[string]any)["other"] = map[string]any{"base_url": b.URL, "api_format": "openai-compat"}
		doc["models"].(map[string]any)["embedding"].(map[string]any)["provider"] = "other"
	}))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "mystery", func(doc map[string]any) {
		delete(doc["models"].(map[string]any)["agent"].(map[string]any), "capabilities")
	}))
	hooks := runHooks{
		turnGateOptions: []turnGateOption{withTurnGateQuietWindow(0), withTurnGateCooldown(0)},
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			for deadline := time.Now().Add(10 * time.Second); embeds.Load() < 6; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					return fmt.Errorf("the index job never embedded a file")
				}
			}
			return nil
		},
	}
	_, _, sess := runUseSessionHooked(t, root, []string{"-profile", "trusted", "-use", "user/alpha", "-no-session", "-no-cap-probe=false"}, hooks,
		useStep{line: "/use user/beta"},
		useStep{line: "/exit", await: "profile: user/beta"},
	)
	if checks.Load() == 0 {
		t.Fatal("/use sent no capability check, so this test proves nothing")
	}
	if n := embeds.Load(); n > 250 {
		t.Fatalf("the index was nearly done (%d embeds) before /use, so this test proves nothing", n)
	}
	if n := overlap.Load(); n != 0 {
		t.Errorf("%d request(s) of the index and /use's checks overlapped on one server", n)
	}
	if sess.turnGate.Contended() {
		t.Error("beta has no embedding model, but the gate still reports contention")
	}
}

// Files are embedded concurrently, so a request is usually queued behind the
// one in flight. That is progress, not a deferral.
func TestTurnGate_QueuedBackgroundRequestIsNotDeferral(t *testing.T) {
	gate := newTurnGate(true, nil, nil, nil, withTurnGateQuietWindow(0), withTurnGateCooldown(0))
	gate.SetBackgroundRunning(true)
	release, err := gate.AcquireBackground(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan error, 1)
	go func() {
		done, err := gate.AcquireBackground(ctx)
		if done != nil {
			done()
		}
		queued <- err
	}()
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got := gate.Phase(); got != autoIndexPhaseActive {
			t.Fatalf("phase = %v with a request in flight, want active", got)
		}
	}
	cancel()
	if err := <-queued; err == nil {
		t.Error("the queued request was admitted beside the one in flight")
	}
	release()
}
