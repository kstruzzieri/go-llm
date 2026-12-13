package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

// These tests freeze the bytes a script or a harness reads from golem today
// (exit codes, stdout, golem.result.v1 records, stream-json events, the
// preflight warnings slice) before #857 rewords the human text around them.
// Every expectation is a literal written from the output of the unmodified
// tree and read line by line; none is derived from the code under test.

// mock857 is one loopback openai-compat server for the machine-output pins.
type mock857 struct {
	*httptest.Server
	listStatus           int                                      // 0 serves the listing; else this status
	probe                func(http.ResponseWriter, *http.Request) // nil answers a capability check with a tool call
	lists, probes, turns atomic.Int64
}

func newMock857(t *testing.T, ids ...string) *mock857 {
	t.Helper()
	m := &mock857{}
	data := make([]string, len(ids))
	for i, id := range ids {
		data[i] = fmt.Sprintf(`{"id":%q}`, id)
	}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			m.lists.Add(1)
			if m.listStatus != 0 {
				http.Error(w, "listing refused", m.listStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[`+strings.Join(data, ",")+`]}`)
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			if strings.Contains(string(raw), "get_time") { // a capability check, not a turn
				m.probes.Add(1)
				if m.probe != nil {
					m.probe(w, r)
					return
				}
				_, _ = io.WriteString(w, mcCalled)
				return
			}
			m.turns.Add(1)
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`+"\n\n"+
				`data: {"model":"agent-model","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\ndata: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

// subs maps this server's loopback address to the <PORT> token.
func (m *mock857) subs() map[string]string {
	_, port, _ := net.SplitHostPort(m.Listener.Addr().String())
	return map[string]string{"127.0.0.1:" + port: "127.0.0.1:<PORT>"}
}

func prov857(name, url string) string {
	return fmt.Sprintf(`%q:{"base_url":%q,"api_format":"openai-compat","timeout":"5s"}`, name, url)
}

func model857(key, name, prov, caps string) string {
	c := ""
	if caps != "" {
		c = `,"capabilities":` + caps
	}
	return fmt.Sprintf(`%q:{"name":%q,"provider":%q,"type":"dense","context_window":32768%s}`, key, name, prov, c)
}

const (
	full857 = `["chat","generate","stream","tool_call"]`
	weak857 = `["chat","generate","stream"]`
)

// cfg857 writes a models.json under t.TempDir() and returns its path.
func cfg857(t *testing.T, providers, models, defaults string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	body := `{"providers":{` + providers + `},"models":{` + models + `},"defaults":{` + defaults + `}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// run857 runs the real main with null stdin and returns the exit code and the
// stdout bytes. Stderr is human text and is not pinned here.
func run857(t *testing.T, args ...string) (exit int, stdout string) {
	t.Helper()
	return run857cEnv(t, nil, args...)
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

// headless857 is the argument list of a one-shot run that skips every
// optional subsystem; extra flags follow it.
func headless857(t *testing.T, cfg string, extra ...string) []string {
	t.Helper()
	args := []string{"-config", cfg, "-root", t.TempDir(), "-no-probe", "-no-rag", "-no-project-context", "-no-session", "-no-memory", "-p", "say done"}
	return append(args, extra...)
}

// recordMessage857 decodes the one result record in out and returns its
// error message; it fails the test unless out is exactly one record line.
func recordMessage857(t *testing.T, out string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("stdout holds %d lines, want exactly one record:\n%q", len(lines), out)
	}
	var rec struct {
		Schema string `json:"schema"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil || rec.Schema != "golem.result.v1" {
		t.Fatalf("stdout is not one golem.result.v1 record (%v):\n%q", err, out)
	}
	return rec.Error.Message
}

var machineFormats857 = []string{"json", "stream-json"}

// TestMachineBytes857_PreRunRecords pins the failures that end before the
// runtime starts: a capability gap and a rejected -base-url write no record
// and exit 2; a provider-dependent failure writes exactly one record and exits
// 1; a destination denial writes one record and exits 2. Both machine formats
// produce the same bytes.
func TestMachineBytes857_PreRunRecords(t *testing.T) {
	type scenario struct {
		name     string
		build    func(t *testing.T) (args []string, subs map[string]string, check func(t *testing.T))
		wantExit int
		wantOut  string // the normalized stdout, byte for byte
		wantMsg  string // the record's decoded error.message ("" when there is no record)
	}
	scenarios := []scenario{
		{
			name: "capability gap on the active chain",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "agent-model")
				cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", weak857), `"agent":"agent"`)
				return headless857(t, cfg, "-no-cap-probe"), m.subs(), func(t *testing.T) {
					if m.lists.Load() == 0 {
						t.Error("the mock never received the listing request")
					}
				}
			},
			wantExit: 2,
		},
		{
			name: "recommendation answered no without probing",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "m1", "m2")
				cfg := cfg857(t, prov857("local", m.URL), model857("r1", "m1", "local", "")+","+model857("r2", "m2", "local", ""), ``)
				return headless857(t, cfg, "-no-cap-probe"), m.subs(), func(t *testing.T) {
					if m.lists.Load() == 0 {
						t.Error("the mock never received the listing request")
					}
				}
			},
			wantExit: 2,
		},
		{
			name: "listing 500 on the active chain",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "agent-model")
				m.listStatus = http.StatusInternalServerError
				cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
				return headless857(t, cfg, "-no-cap-probe"), m.subs(), func(t *testing.T) {
					if m.lists.Load() == 0 {
						t.Error("the mock never received the listing request")
					}
				}
			},
			wantExit: 1,
			wantOut:  `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": cannot reach provider \"local\" at \"http://127.0.0.1:<PORT>\" (GET /v1/models -\u003e 500 Internal Server Error); check server/base_url"},"grounding":null}` + "\n",
			wantMsg:  "golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": cannot reach provider \"local\" at \"http://127.0.0.1:<PORT>\" (GET /v1/models -> 500 Internal Server Error); check server/base_url",
		},
		{
			name: "listing 500 on a -dispatch-role chain",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				good := newMock857(t, "agent-model")
				bad := newMock857(t, "dispatch-model")
				bad.listStatus = http.StatusInternalServerError
				cfg := cfg857(t, prov857("local", good.URL)+","+prov857("dsp", bad.URL),
					model857("agent", "agent-model", "local", full857)+","+model857("analysis", "dispatch-model", "dsp", full857),
					`"agent":"agent","analysis":"analysis"`)
				return headless857(t, cfg, "-no-cap-probe", "-dispatch", "-dispatch-role", "analysis"), bad.subs(), func(t *testing.T) {
					if bad.lists.Load() == 0 {
						t.Error("the dispatch provider never received the listing request")
					}
				}
			},
			wantExit: 1,
			wantOut:  `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"golem: tool-capability preflight failed:\ndispatch fallback \"dsp/dispatch-model\": cannot reach provider \"dsp\" at \"http://127.0.0.1:<PORT>\" (GET /v1/models -\u003e 500 Internal Server Error); check server/base_url"},"grounding":null}` + "\n",
			wantMsg:  "golem: tool-capability preflight failed:\ndispatch fallback \"dsp/dispatch-model\": cannot reach provider \"dsp\" at \"http://127.0.0.1:<PORT>\" (GET /v1/models -> 500 Internal Server Error); check server/base_url",
		},
		{
			name: "recommendation with nothing confirmed",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "m1", "m2")
				m.probe = func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad request", http.StatusBadRequest) }
				cfg := cfg857(t, prov857("local", m.URL), model857("r1", "m1", "local", "")+","+model857("r2", "m2", "local", ""), ``)
				return headless857(t, cfg), m.subs(), func(t *testing.T) {
					if m.probes.Load() == 0 {
						t.Error("the mock never received a capability check")
					}
				}
			},
			wantExit: 1,
			wantOut:  `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"golem: no recommended model could be confirmed tool-capable: the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain"},"grounding":null}` + "\n",
			wantMsg:  "golem: no recommended model could be confirmed tool-capable: the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain",
		},
		{
			name: "tool check answered 500 after a good listing",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "agent-model")
				m.probe = func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "MARKBODY", http.StatusInternalServerError)
				}
				cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", ""), `"agent":"agent"`)
				return headless857(t, cfg), m.subs(), func(t *testing.T) {
					if m.probes.Load() == 0 {
						t.Error("the mock never received the capability check")
					}
				}
			},
			wantExit: 1,
			wantOut:  `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"provider_unavailable","message":"golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": tool-capability probe failed: \"fingerprint: openaicompat chat-stream-tools probe \\\"agent-model\\\": provider: openaicompat: chat stream: openaicompat: 500 Internal Server Error: MARKBODY\"; if it supports function calling, add \"capabilities\": [\"chat\",\"generate\",\"stream\",\"tool_call\"] to the model entry for \"local/agent-model\" in models.json"},"grounding":null}` + "\n",
			wantMsg:  "golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": tool-capability probe failed: \"fingerprint: openaicompat chat-stream-tools probe \\\"agent-model\\\": provider: openaicompat: chat stream: openaicompat: 500 Internal Server Error: MARKBODY\"; if it supports function calling, add \"capabilities\": [\"chat\",\"generate\",\"stream\",\"tool_call\"] to the model entry for \"local/agent-model\" in models.json",
		},
		{
			name: "startup destination denial",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				cfg := cfg857(t, prov857("opencode", "https://opencode.invalid/zen/go"), model857("agent", "remote-model", "opencode", full857), `"agent":"agent"`)
				return headless857(t, cfg, "-no-cap-probe"), nil, nil
			},
			wantExit: 2,
			wantOut:  `{"schema":"golem.result.v1","status":"error","answer":null,"stopReason":null,"model":null,"error":{"code":"destination_denied","message":"provider: destination opencode/https://opencode.invalid/zen/go not admitted for agent; pass -allow-destination \"opencode/https://opencode.invalid/zen/go\" to permit it"},"grounding":null}` + "\n",
			wantMsg:  `provider: destination opencode/https://opencode.invalid/zen/go not admitted for agent; pass -allow-destination "opencode/https://opencode.invalid/zen/go" to permit it`,
		},
		{
			name: "rejected -base-url is human text only",
			build: func(t *testing.T) ([]string, map[string]string, func(*testing.T)) {
				m := newMock857(t, "agent-model")
				cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
				return headless857(t, cfg, "-no-cap-probe", "-base-url", "http://127.0.0.1:1/?k=x"), m.subs(), func(t *testing.T) {
					if n := m.lists.Load() + m.probes.Load() + m.turns.Load(); n != 0 {
						t.Errorf("the mock was contacted %d times; a rejected -base-url must stop first", n)
					}
				}
			},
			wantExit: 2,
		},
	}
	for _, sc := range scenarios {
		for _, format := range machineFormats857 {
			t.Run(sc.name+"/"+format, func(t *testing.T) {
				args, subs, check := sc.build(t)
				exit, out := run857(t, append(args, "-output-format", format)...)
				got := string(normalize857([]byte(out), subs))
				if exit != sc.wantExit {
					t.Errorf("exit = %d, want %d", exit, sc.wantExit)
				}
				if got != sc.wantOut {
					t.Errorf("stdout =\n%q\nwant\n%q", got, sc.wantOut)
				}
				if sc.wantOut != "" {
					if msg := recordMessage857(t, got); msg != sc.wantMsg {
						t.Errorf("decoded message =\n%q\nwant\n%q", msg, sc.wantMsg)
					}
				}
				if check != nil {
					check(t)
				}
			})
		}
	}
}

// TestMachineBytes857_SuccessStdout pins the whole stdout of a completed -p in
// each output format.
func TestMachineBytes857_SuccessStdout(t *testing.T) {
	for _, tc := range []struct {
		format string // "" is the default text mode
		want   string
	}{
		{"", "done\n"},
		{"json", `{"schema":"golem.result.v1","status":"completed","answer":"done","stopReason":"completed","model":"local/agent-model","error":null,"grounding":null}` + "\n"},
		{"stream-json",
			`{"protocol":1,"runId":"<RUN>","seq":1,"type":"run.started","payload":{}}` + "\n" +
				`{"protocol":1,"runId":"<RUN>","seq":2,"type":"message.delta","payload":{"messageId":"<RUN>:0","text":"done"}}` + "\n" +
				`{"protocol":1,"runId":"<RUN>","seq":3,"type":"run.finished","payload":{"stopReason":"completed","model":"local/agent-model"}}` + "\n" +
				`{"schema":"golem.result.v1","status":"completed","answer":"done","stopReason":"completed","model":"local/agent-model","error":null,"grounding":null}` + "\n"},
	} {
		t.Run("format="+tc.format, func(t *testing.T) {
			m := newMock857(t, "agent-model")
			cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
			args := headless857(t, cfg, "-no-cap-probe")
			if tc.format != "" {
				args = append(args, "-output-format", tc.format)
			}
			exit, out := run857(t, args...)
			if exit != 0 {
				t.Errorf("exit = %d, want 0", exit)
			}
			if got := string(normalize857([]byte(out), m.subs())); got != tc.want {
				t.Errorf("stdout =\n%q\nwant\n%q", got, tc.want)
			}
			if m.turns.Load() != 1 {
				t.Errorf("model turns = %d, want 1", m.turns.Load())
			}
		})
	}
}

// TestMachineBytes857_ModelsJSON pins `golem models -json` against a listing
// mock, byte for byte.
func TestMachineBytes857_ModelsJSON(t *testing.T) {
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	exit, out := run857(t, "models", "-json", "-config", cfg, "-root", t.TempDir(), "-no-probe")
	if exit != 0 {
		t.Errorf("exit = %d, want 0", exit)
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
      "resolved": "local/agent-model",
      "resolution_state": "resolved",
      "is_fallback": false,
      "chain": [
        "local/agent-model"
      ],
      "candidates": [
        {
          "selector": "local/agent-model",
          "eligibility": "eligible"
        }
      ],
      "source": "config-default"
    }
  ],
  "models": [
    {
      "selector": "local/agent-model",
      "provider": "local",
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
    }
  ],
  "providers": [
    {
      "name": "local",
      "endpoint": "http://127.0.0.1:<PORT>",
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
	if got := string(normalize857([]byte(out), m.subs())); got != want {
		t.Errorf("stdout =\n%s\nwant\n%s", got, want)
	}
}

// reg857 is a capChecker that records every call, in order.
type reg857 struct {
	calls   *[]string
	lookups map[provider.ModelKey]error // an entry returns that error; absent keys resolve without tool_call
	any     map[string][]provider.ModelKey
}

func (r reg857) Lookup(_ context.Context, key provider.ModelKey) (*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "Lookup "+key.String())
	if err := r.lookups[key]; err != nil {
		return nil, err
	}
	return &provider.ModelProfile{Key: key, Caps: provider.CapChat | provider.CapStream}, nil
}

func (r reg857) LookupAny(_ context.Context, model string) ([]*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "LookupAny "+model)
	var out []*provider.ModelProfile
	for _, k := range r.any[model] {
		out = append(out, &provider.ModelProfile{Key: k, Caps: provider.CapChat | provider.CapStream})
	}
	return out, nil
}

func (r reg857) Recommend(context.Context, provider.RecommendOpts) ([]*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "Recommend")
	return nil, nil
}

// res857 is a toolCallResolver that records every call, in order.
type res857 struct {
	publish map[provider.ModelKey]provider.Capability
	calls   *[]string
	states  map[provider.ModelKey]fingerprint.CapProbeState
	errs    map[provider.ModelKey]error
}

func (r res857) ResolveToolCall(_ context.Context, key provider.ModelKey) (fingerprint.CapProbeState, error) {
	*r.calls = append(*r.calls, "ResolveToolCall "+key.String())
	if err := r.errs[key]; err != nil {
		return "", err
	}
	if r.publish != nil && r.states[key] == fingerprint.CapProbeYes {
		r.publish[key] = fullCaps
	}
	return r.states[key], nil
}

// notFound857 reproduces the registry's absent-model error: its text and its
// match with provider.ErrModelNotFound.
type notFound857 struct{ key provider.ModelKey }

func (e notFound857) Error() string {
	return fmt.Sprintf("model %q not found on %q", e.key.Model, e.key.Provider)
}
func (notFound857) Unwrap() error { return provider.ErrModelNotFound }

// TestPreflightWarningsSlice857 pins the ordered warnings slice, the error
// text, and every call the preflight makes, for a chain that mixes a missing
// fallback, an inconclusive check, a used-up allowance and a bare selector
// served by two providers.
func TestPreflightWarningsSlice857(t *testing.T) {
	var calls []string
	down := provider.ModelKey{Provider: "p", Model: "down"}
	missing := provider.ModelKey{Provider: "p", Model: "missing"}
	inconc := provider.ModelKey{Provider: "p", Model: "inconc"}
	spent := provider.ModelKey{Provider: "p", Model: "spent"}
	bareP := provider.ModelKey{Provider: "p", Model: "bare"}
	bareQ := provider.ModelKey{Provider: "q", Model: "bare"}
	reg := reg857{
		calls:   &calls,
		lookups: map[provider.ModelKey]error{down: connStatusErr{code: 503}, missing: notFound857{missing}},
		any:     map[string][]provider.ModelKey{"bare": {bareP, bareQ}},
	}
	resolver := res857{
		calls: &calls,
		states: map[provider.ModelKey]fingerprint.CapProbeState{
			inconc: fingerprint.CapProbeInconclusive,
			bareP:  fingerprint.CapProbeNo,
			bareQ:  fingerprint.CapProbeInconclusive,
		},
		errs: map[provider.ModelKey]error{spent: fmt.Errorf("provider: resolve: %w", provider.ErrAutomaticProbeBudgetExhausted)},
	}
	endpoints := fixedEndpoints(map[string]preflightEndpoint{
		"p": {BaseURL: "http://127.0.0.1:1", ModelsPath: "/v1/models"},
	})
	warns, _, err := preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"p/down", "p/missing", "p/inconc", "p/spent", "bare"}, label: "agent"}, endpoints, resolver)

	wantWarns := []string{
		`agent fallback "p/down": cannot reach provider "p" at "http://127.0.0.1:1" (GET /v1/models -> 503 Service Unavailable); check server/base_url`,
		`agent fallback "p/missing": provider lookup failed: "model \"missing\" not found on \"p\""`,
		`agent fallback "p/inconc": tool-capability check was inconclusive; golem models -probe-all checks the configured agent chain, or declare capabilities to override: if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "p/inconc" in models.json`,
		`agent fallback "p/spent": tool capability unknown: the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain`,
		`agent fallback "bare": tool-capability check was inconclusive; golem models -probe-all checks the configured agent chain, or declare capabilities to override: if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "bare" in models.json`,
	}
	if !reflect.DeepEqual(warns, wantWarns) {
		t.Errorf("warnings =\n%q\nwant\n%q", warns, wantWarns)
	}
	wantErr := "golem: tool-capability preflight failed:\n" + strings.Join(wantWarns, "\n")
	if err == nil || err.Error() != wantErr {
		t.Errorf("err = %v\nwant\n%q", err, wantErr)
	}
	if isPreflightCapabilityError(err) {
		t.Error("a chain that depended on the provider was marked a capability error")
	}
	wantCalls := []string{
		"Lookup p/down",
		"Lookup p/missing",
		"Lookup p/inconc", "ResolveToolCall p/inconc",
		"Lookup p/spent", "ResolveToolCall p/spent",
		"LookupAny bare", "ResolveToolCall p/bare", "ResolveToolCall q/bare",
	}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Errorf("calls =\n%q\nwant\n%q", calls, wantCalls)
	}
}

// TestVersionStringLiteral857 pins the -version line as a literal. The
// existing -version test compares against versionString() itself, so a
// refactor of the function could not fail it.
func TestVersionStringLiteral857(t *testing.T) {
	oldVersion, oldCommit, oldDate := version, commit, date
	t.Cleanup(func() { version, commit, date = oldVersion, oldCommit, oldDate })
	version, commit, date = "0.9.0", "abc1234", "2026-11-28"
	if got, want := versionString(), "golem 0.9.0 (abc1234) built 2026-11-28"; got != want {
		t.Errorf("versionString() = %q, want %q", got, want)
	}
}
