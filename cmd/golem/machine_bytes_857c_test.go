package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// These pins freeze three more machine outputs before #857 PR 3 runs beside
// them: `golem models -json`, the -p JSON record of a failed preflight, and
// the -p stdout of a run that drops -allow-write. Every expectation is a
// literal written from the output of the unmodified tree. Each case also
// asserts a request counter on its mock, so an equally empty run cannot pass.

// reasonServer857c answers GET /v1/models with a 500 whose body and reason
// phrase are markers, written on a hijacked connection (net/http cannot set a
// custom reason phrase). It counts the listing requests.
func reasonServer857c(t *testing.T, body, reason string) (srv *httptest.Server, lists *atomic.Int64) {
	t.Helper()
	lists = new(atomic.Int64)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		lists.Add(1)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(buf, "HTTP/1.1 500 %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", reason, len(body), body)
		_ = buf.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, lists
}

// twoProviders857c is a config whose agent chain is a model on provider "a"
// with a fallback on provider "b".
func twoProviders857c(t *testing.T, aURL, bURL, fallbackName string) string {
	t.Helper()
	models := `"agent":{"name":"agent-model","provider":"a","type":"dense","context_window":32768,"capabilities":` + full857 + `,"fallbacks":["fb"]},` +
		model857("fb", fallbackName, "b", full857)
	return cfg857(t, prov857("a", aURL)+","+prov857("b", bURL), models, `"agent":"agent"`)
}

func TestMachineBytes857c_ModelsJSONMissingModel(t *testing.T) {
	a := newMock857(t, "agent-model")
	b := newMock857(t, "other-model")
	cfg := twoProviders857c(t, a.URL, b.URL, "gone-model")
	exit, out := run857(t, "models", "-json", "-config", cfg, "-root", t.TempDir(), "-no-probe")
	subs := a.subs()
	for k, v := range b.subs() {
		subs[k] = strings.Replace(v, "<PORT>", "<PORT-B>", 1)
	}
	got := string(normalize857([]byte(out), subs))
	if exit != 0 {
		t.Errorf("exit = %d, want 0", exit)
	}
	if a.lists.Load() == 0 || b.lists.Load() == 0 {
		t.Errorf("listing requests a=%d b=%d, want both nonzero", a.lists.Load(), b.lists.Load())
	}
	const want = `{
  "ready": true,
  "origin": {
    "source": "explicit_path"
  },
  "bindings": [
    {
      "use_case": "agent",
      "role": "agent",
      "resolved": "a/agent-model",
      "resolution_state": "resolved",
      "is_fallback": false,
      "chain": [
        "a/agent-model",
        "b/gone-model"
      ],
      "candidates": [
        {
          "selector": "a/agent-model",
          "eligibility": "eligible"
        },
        {
          "selector": "b/gone-model",
          "eligibility": "eligible"
        },
        {
          "selector": "b/other-model",
          "eligibility": "unknown",
          "reasons": [
            "capability_unknown:chat",
            "capability_unknown:stream",
            "capability_unknown:tool_call"
          ]
        }
      ],
      "source": "config-default"
    }
  ],
  "models": [
    {
      "selector": "a/agent-model",
      "provider": "a",
      "type": "dense",
      "family": "agent-model",
      "caps": [
        "chat",
        "generate",
        "stream",
        "tool_call"
      ],
      "profile_source": "merged",
      "context_window": 32768
    },
    {
      "selector": "b/gone-model",
      "provider": "b",
      "type": "dense",
      "caps": [
        "chat",
        "generate",
        "stream",
        "tool_call"
      ],
      "profile_source": "config",
      "context_window": 32768
    },
    {
      "selector": "b/other-model",
      "provider": "b",
      "family": "other-model",
      "profile_source": "merged"
    }
  ],
  "providers": [
    {
      "name": "a",
      "endpoint": "http://127.0.0.1:<PORT>",
      "api_format": "openai-compat",
      "has_key": false,
      "slot_discovery": false
    },
    {
      "name": "b",
      "endpoint": "http://127.0.0.1:<PORT-B>",
      "api_format": "openai-compat",
      "has_key": false,
      "slot_discovery": false
    }
  ],
  "profile": {
    "dirty": false
  }
}
`
	if got != want {
		t.Errorf("stdout =\n%s\nwant\n%s", got, want)
	}
}

func TestMachineBytes857c_ModelsJSONInventoryFailure(t *testing.T) {
	a := newMock857(t, "agent-model")
	bad, badLists := reasonServer857c(t, "BODY-MARKER-857c", "REASON-MARKER-857c")
	cfg := twoProviders857c(t, a.URL, bad.URL, "other-model")
	exit, out := run857(t, "models", "-json", "-config", cfg, "-root", t.TempDir(), "-no-probe")
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	if out != "" {
		t.Errorf("stdout = %q, want empty", out)
	}
	if badLists.Load() == 0 {
		t.Error("the failing provider never received the listing request")
	}
}

// ollamaMock857c lists nothing and refuses /api/show, so the qualified
// primary "local/agent-model" is neither listed nor recoverable by direct lookup.
func ollamaMock857c(t *testing.T) (srv *httptest.Server, tags, shows *atomic.Int64) {
	t.Helper()
	tags, shows = new(atomic.Int64), new(atomic.Int64)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tags":
			tags.Add(1)
			_, _ = io.WriteString(w, `{"models":[{"name":"other-model"}]}`)
		case "/api/show":
			shows.Add(1)
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"model not found"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, tags, shows
}

func TestMachineBytes857c_OneShotIgnoredBaseURLPreflight(t *testing.T) {
	srv, tags, shows := ollamaMock857c(t)
	cfg := filepath.Join(t.TempDir(), "models.json")
	body := `{"providers":{"local":{"base_url":` + fmt.Sprintf("%q", srv.URL) + `,"api_format":"ollama","timeout":"5s"}},` +
		`"models":{"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":` + full857 + `}},` +
		`"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	args := headless857(t, cfg, "-output-format", "json")
	exit, out := run857cEnv(t, []string{"GO_LLM_BASE_URL=" + srv.URL}, args...)
	subs := map[string]string{strings.TrimPrefix(srv.URL, "http://"): "127.0.0.1:<PORT>"}
	got := string(normalize857([]byte(out), subs))
	if tags.Load() == 0 || shows.Load() == 0 {
		t.Errorf("mock requests tags=%d show=%d, want both nonzero", tags.Load(), shows.Load())
	}
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	const want = `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"GO_LLM_BASE_URL ignored: no openai-compat agent provider to apply it to (no applicable agent route, unresolvable, or primary model's provider is not openai-compat)\ngolem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": provider lookup failed: \"provider: lookup local/agent-model: model \\\"agent-model\\\" not found on \\\"local\\\"\""},"grounding":null}` + "\n"
	if got != want {
		t.Errorf("stdout =\n%q\nwant\n%q", got, want)
	}
}

func TestMachineBytes857c_OneShotAllowWriteStdout(t *testing.T) {
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	exit, out := run857(t, headless857(t, cfg, "-no-cap-probe", "-allow-write", "-output-format", "json")...)
	if exit != 0 {
		t.Errorf("exit = %d, want 0", exit)
	}
	if m.turns.Load() != 1 {
		t.Errorf("model turns = %d, want 1", m.turns.Load())
	}
	const want = `{"schema":"golem.result.v1","status":"completed","answer":"done","stopReason":"completed","model":"local/agent-model","error":null,"grounding":null}` + "\n"
	if got := string(normalize857([]byte(out), m.subs())); got != want {
		t.Errorf("stdout =\n%q\nwant\n%q", got, want)
	}
}

// run857cEnv is run857 with extra child environment entries.
func run857cEnv(t *testing.T, env []string, args ...string) (exit int, stdout string) {
	t.Helper()
	dir := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.Create(filepath.Join(dir, "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	errOut, err := os.Create(filepath.Join(dir, "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errOut.Close() }()
	exit = runGolemMainFiles(t, in, out, errOut, env, args...)
	b, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	return exit, string(b)
}
