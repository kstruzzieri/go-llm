package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// TestProtocolErrorsWiring_HeadlessHumanAndMachineBytes wires real cmd/golem
// CLI execution through the real runtime, orchestrator, router, openaicompat
// provider, and ollama provider against loopback mock HTTP servers only.
// It varies fault modes across turns on one OpenAI-compat server and one
// Ollama server, pinning both the safe fixed human failure line and the
// byte-identical machine output (golem.result.v1, stream-json, and exit code).
func TestProtocolErrorsWiring_HeadlessHumanAndMachineBytes(t *testing.T) {
	var openAIMode atomic.Value
	openAIMode.Store("ok")
	openAISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			switch openAIMode.Load().(string) {
			case "missing_usage":
				_, _ = io.WriteString(w,
					`data: {"model":"agent-model","choices":[{"delta":{"content":"part"},"finish_reason":null}]}`+"\n\n"+
						`data: {"model":"agent-model","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
						"data: [DONE]\n\n")
			case "missing_final":
				_, _ = io.WriteString(w,
					`data: {"model":"agent-model","choices":[{"delta":{"content":"part"},"finish_reason":null}]}`+"\n\n"+
						"data: [DONE]\n\n")
			case "stream_limit":
				for range 10_001 {
					_, _ = io.WriteString(w, ": keepalive "+hostileText+"\n")
				}
			default:
				http.Error(w, "unexpected mode", http.StatusInternalServerError)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer openAISrv.Close()

	var ollamaMode atomic.Value
	ollamaMode.Store("bad_chunk")
	badOllamaChunk := "{bad " + hostileText
	var ollamaChunkSyntax ollama.ChatResponse
	wantOllamaChunkErr := json.Unmarshal([]byte(badOllamaChunk), &ollamaChunkSyntax).Error()
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"name":"agent-model","size":1,"digest":"sha256:abc"}]}`)
		case "/api/show":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"details":{"family":"llama"},"capabilities":["completion","tools"]}`)
		case "/api/chat":
			w.Header().Set("Content-Type", "application/x-ndjson")
			if ollamaMode.Load().(string) == "bad_chunk" {
				_, _ = io.WriteString(w, badOllamaChunk+"\n")
				return
			}
			http.Error(w, "unexpected mode", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	openAICfg := cfg857(t, prov857("local", openAISrv.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	ollamaProv := fmt.Sprintf(`"local":{"base_url":%q,"timeout":"5s"}`, ollamaSrv.URL)
	ollamaCfg := cfg857(t, ollamaProv, model857("agent", "agent-model", "local", full857), `"agent":"agent"`)

	cases := []struct {
		name        string
		cfg         string
		setup       func()
		wantHuman   string
		wantMachine string
	}{
		{
			name:        "openaicompat chat stream ended before usage chunk",
			cfg:         openAICfg,
			setup:       func() { openAIMode.Store("missing_usage") },
			wantHuman:   "error: the server's reply stream ended before its usage report\n",
			wantMachine: "provider: openaicompat: chat stream: ended before usage chunk",
		},
		{
			name:        "openaicompat chat stream ended before final chunk",
			cfg:         openAICfg,
			setup:       func() { openAIMode.Store("missing_final") },
			wantHuman:   "error: the server's reply stream ended early\n",
			wantMachine: "provider: openaicompat: chat stream: ended before final chunk",
		},
		{
			name:        "openaicompat chat stream exceeded limit",
			cfg:         openAICfg,
			setup:       func() { openAIMode.Store("stream_limit") },
			wantHuman:   "error: the server's reply stream exceeded the stream limit\n",
			wantMachine: "provider: openaicompat: chat stream: openaicompat: stream limit exceeded: non_data_lines (max 10000)",
		},
		{
			name:        "ollama chat stream malformed chunk",
			cfg:         ollamaCfg,
			setup:       func() { ollamaMode.Store("bad_chunk") },
			wantHuman:   "error: the server sent a malformed stream chunk\n",
			wantMachine: "provider: ollama: chat stream: ollama: decode chat chunk: " + wantOllamaChunkErr,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()

			t.Run("text", func(t *testing.T) {
				exit, stdout, stderr := runMainOutputs(t, headless857(t, tc.cfg, "-no-cap-probe")...)
				if exit != 1 {
					t.Errorf("exit = %d, want 1\nstdout: %q\nstderr: %q", exit, stdout, stderr)
				}
				if stdout != "" {
					t.Errorf("stdout = %q, want empty", stdout)
				}
				assertNoHostile(t, stderr)
				if !strings.HasSuffix(stderr, tc.wantHuman) {
					t.Errorf("stderr =\n%q\nwant suffix\n%q", stderr, tc.wantHuman)
				}
			})

			wantRecordBytes, err := json.Marshal(struct {
				Schema     string  `json:"schema"`
				Status     string  `json:"status"`
				Answer     *string `json:"answer"`
				StopReason *string `json:"stopReason"`
				Model      *string `json:"model"`
				Error      struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				Grounding *string `json:"grounding"`
			}{
				Schema: "golem.result.v1",
				Status: "error",
				Error: struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				}{
					Code:    "internal",
					Message: tc.wantMachine,
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			wantRecordLine := string(wantRecordBytes) + "\n"

			t.Run("json", func(t *testing.T) {
				exit, stdout, stderr := runMainOutputs(t, headless857(t, tc.cfg, "-no-cap-probe", "-output-format", "json")...)
				if exit != 1 {
					t.Errorf("exit = %d, want 1\nstdout: %q\nstderr: %q", exit, stdout, stderr)
				}
				assertNoHostile(t, stderr)
				if stdout != wantRecordLine {
					t.Errorf("json stdout =\n%q\nwant\n%q", stdout, wantRecordLine)
				}
			})

			t.Run("stream-json", func(t *testing.T) {
				exit, stdout, stderr := runMainOutputs(t, headless857(t, tc.cfg, "-no-cap-probe", "-output-format", "stream-json")...)
				if exit != 1 {
					t.Errorf("exit = %d, want 1\nstdout: %q\nstderr: %q", exit, stdout, stderr)
				}
				assertNoHostile(t, stderr)
				lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
				if len(lines) < 3 || !strings.HasSuffix(stdout, "\n") {
					t.Fatalf("stream-json stdout = %q, want >= 3 NDJSON lines", stdout)
				}
				if got := lines[len(lines)-1] + "\n"; got != wantRecordLine {
					t.Errorf("final stream-json record =\n%q\nwant\n%q", got, wantRecordLine)
				}
				var failedEvent struct {
					Type    string `json:"type"`
					Payload struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"payload"`
				}
				if err := json.Unmarshal([]byte(lines[len(lines)-2]), &failedEvent); err != nil {
					t.Fatalf("decode run.failed event: %v\nline: %q", err, lines[len(lines)-2])
				}
				if failedEvent.Type != "run.failed" || failedEvent.Payload.Code != "internal" || failedEvent.Payload.Message != tc.wantMachine {
					t.Errorf("run.failed event = %+v, want code=internal message=%q", failedEvent, tc.wantMachine)
				}
			})
		})
	}
}

// TestProtocolErrorsWiring_RouterAndProviders covers the non-streaming,
// generate, and embed protocol error paths wired through provider.Router,
// openaicompat.Provider, and provider.OllamaProvider against mock HTTP
// servers, asserting byte-identical Error() text, sentinel matching, and safe
// human causes in both describeFailure and safeCause.
func TestProtocolErrorsWiring_RouterAndProviders(t *testing.T) {
	badBody := "{bad " + hostileText
	var decodeTarget map[string]any
	wantDecodeErr := json.NewDecoder(strings.NewReader(badBody)).Decode(&decodeTarget).Error()
	wantUnmarshalErr := json.Unmarshal([]byte(badBody), &decodeTarget).Error()

	var oaiMode atomic.Value
	oaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
		case "/v1/chat/completions":
			if oaiMode.Load().(string) == "no_choices" {
				_, _ = io.WriteString(w, `{"id":"c","choices":[]}`)
				return
			}
			_, _ = io.WriteString(w, badBody)
		case "/v1/completions":
			switch oaiMode.Load().(string) {
			case "no_choices":
				_, _ = io.WriteString(w, `{"id":"g","choices":[]}`)
			case "gen_stream_incomplete":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"model":"m","choices":[{"text":"hi"}]}`+"\n\ndata: [DONE]\n\n")
			default:
				_, _ = io.WriteString(w, badBody)
			}
		case "/v1/embeddings":
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[0.1]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oaiSrv.Close()

	var olMode atomic.Value
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_, _ = io.WriteString(w, `{"models":[{"name":"m","size":1,"digest":"sha256:abc"}]}`)
		case "/api/show":
			_, _ = io.WriteString(w, `{"details":{"family":"llama"},"capabilities":["completion","tools","embedding"]}`)
		case "/api/chat":
			_, _ = io.WriteString(w, badBody)
		case "/api/generate":
			if olMode.Load().(string) == "gen_stream_bad_chunk" {
				_, _ = io.WriteString(w, badBody+"\n")
				return
			}
			_, _ = io.WriteString(w, badBody)
		case "/api/embed":
			_, _ = io.WriteString(w, `{"embeddings":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer olSrv.Close()

	reg := provider.NewRegistry()
	oaiProv := openaicompat.NewProvider(openaicompat.NewClient(oaiSrv.URL), openaicompat.WithProviderName("oai"))
	olProv := provider.NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(olSrv.URL)), provider.WithProviderName("ol"))
	for _, p := range []provider.Provider{oaiProv, olProv} {
		if err := reg.Register(p); err != nil {
			t.Fatal(err)
		}
		if err := reg.RefreshModels(t.Context(), p.Name()); err != nil {
			t.Fatal(err)
		}
	}
	models, err := provider.NewModelRegistry(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	models.SetCapabilityOverride(func(provider.ModelKey) []string {
		return []string{"chat", "generate", "stream", "embed"}
	})
	models.SetContextWindowOverride(func(provider.ModelKey) int {
		return 32768
	})
	router := provider.NewRouter(models, reg)
	t.Cleanup(func() { _ = router.Close() })

	routePlan := func(t *testing.T, sel string, caps provider.Capability, req provider.RoutingRequest) *provider.RoutePlan {
		t.Helper()
		req.UseCase = "chat"
		req.RequiredCaps = caps
		req.PreferredChain = []string{sel}
		req.StrictChain = true
		plan, err := router.Route(t.Context(), req)
		if err != nil {
			t.Fatalf("Route(%s): %v", sel, err)
		}
		return plan
	}

	tests := []struct {
		name         string
		run          func(*testing.T) error
		wantSentinel error
		wantExact    string
		wantHuman    string
	}{
		{
			name: "openaicompat Chat no choices",
			run: func(t *testing.T) error {
				oaiMode.Store("no_choices")
				_, err := routePlan(t, "oai/m", provider.CapChat, provider.RoutingRequest{
					Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
				}).ExecuteChat(t.Context())
				return err
			},
			wantSentinel: openaicompat.ErrNoChoices,
			wantExact:    "provider: openaicompat: chat: response had no choices",
			wantHuman:    "the server's reply carried no choices",
		},
		{
			name: "openaicompat Chat malformed JSON",
			run: func(t *testing.T) error {
				oaiMode.Store("bad_json")
				_, err := routePlan(t, "oai/m", provider.CapChat, provider.RoutingRequest{
					Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
				}).ExecuteChat(t.Context())
				return err
			},
			wantSentinel: openaicompat.ErrDecodeResponse,
			wantExact:    "provider: openaicompat: chat: openaicompat: decode response: " + wantDecodeErr,
			wantHuman:    "the server sent a malformed response",
		},
		{
			name: "openaicompat Generate no choices",
			run: func(t *testing.T) error {
				oaiMode.Store("no_choices")
				_, err := routePlan(t, "oai/m", provider.CapGenerate, provider.RoutingRequest{
					Prompt: "hi",
				}).ExecuteGenerate(t.Context())
				return err
			},
			wantSentinel: openaicompat.ErrNoChoices,
			wantExact:    "provider: openaicompat: generate: response had no choices",
			wantHuman:    "the server's reply carried no choices",
		},
		{
			name: "openaicompat GenerateStream ended before final chunk",
			run: func(t *testing.T) error {
				oaiMode.Store("gen_stream_incomplete")
				return routePlan(t, "oai/m", provider.CapGenerate|provider.CapStream, provider.RoutingRequest{
					Prompt: "hi",
				}).ExecuteGenerateStream(t.Context(), func(provider.GenerateResponse) error { return nil })
			},
			wantSentinel: openaicompat.ErrStreamIncomplete,
			wantExact:    "provider: openaicompat: generate stream: ended before final chunk",
			wantHuman:    "the server's reply stream ended early",
		},
		{
			name: "openaicompat Embed count mismatch",
			run: func(t *testing.T) error {
				_, err := routePlan(t, "oai/m", provider.CapEmbed, provider.RoutingRequest{
					Input: []string{"a", "b"},
				}).ExecuteEmbed(t.Context())
				return err
			},
			wantSentinel: openaicompat.ErrInvalidEmbedResponse,
			wantExact:    "provider: openaicompat: embed: server returned 1 embeddings for 2 inputs",
			wantHuman:    "the server returned an invalid embedding response",
		},
		{
			name: "ollama Chat malformed JSON",
			run: func(t *testing.T) error {
				_, err := routePlan(t, "ol/m", provider.CapChat, provider.RoutingRequest{
					Messages: []provider.ChatMessage{{Role: "user", Content: "hi"}},
				}).ExecuteChat(t.Context())
				return err
			},
			wantSentinel: ollama.ErrDecodeResponse,
			wantExact:    "provider: ollama: chat: ollama: chat: ollama: decode response: " + wantDecodeErr,
			wantHuman:    "the server sent a malformed response",
		},
		{
			name: "ollama Generate malformed JSON",
			run: func(t *testing.T) error {
				olMode.Store("bad_json")
				_, err := routePlan(t, "ol/m", provider.CapGenerate, provider.RoutingRequest{
					Prompt: "hi",
				}).ExecuteGenerate(t.Context())
				return err
			},
			wantSentinel: ollama.ErrDecodeResponse,
			wantExact:    "provider: ollama: generate: ollama: generate: ollama: decode response: " + wantDecodeErr,
			wantHuman:    "the server sent a malformed response",
		},
		{
			name: "ollama GenerateStream malformed chunk",
			run: func(t *testing.T) error {
				olMode.Store("gen_stream_bad_chunk")
				return routePlan(t, "ol/m", provider.CapGenerate|provider.CapStream, provider.RoutingRequest{
					Prompt: "hi",
				}).ExecuteGenerateStream(t.Context(), func(provider.GenerateResponse) error { return nil })
			},
			wantSentinel: ollama.ErrStreamChunkDecode,
			wantExact:    "provider: ollama: generate stream: ollama: decode generate chunk: " + wantUnmarshalErr,
			wantHuman:    "the server sent a malformed stream chunk",
		},
		{
			name: "ollama Embed empty embeddings",
			run: func(t *testing.T) error {
				_, err := routePlan(t, "ol/m", provider.CapEmbed, provider.RoutingRequest{
					Input: []string{"a"},
				}).ExecuteEmbed(t.Context())
				return err
			},
			wantSentinel: ollama.ErrNoEmbeddings,
			wantExact:    `provider: ollama: embed: ollama: embed: server returned no embeddings for model "m"`,
			wantHuman:    "the server's reply carried no embeddings",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if err.Error() != tc.wantExact {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.wantExact)
			}
			if !errors.Is(err, tc.wantSentinel) {
				t.Errorf("errors.Is(%v, %v) = false, want true", err, tc.wantSentinel)
			}
			gotView := describeFailure(err).line(runFailedText)
			assertNoHostile(t, gotView)
			if gotView != tc.wantHuman {
				t.Errorf("describeFailure = %q, want %q", gotView, tc.wantHuman)
			}
			gotSafe := safeCause(err)
			assertNoHostile(t, gotSafe)
			if gotSafe != tc.wantHuman {
				t.Errorf("safeCause = %q, want %q", gotSafe, tc.wantHuman)
			}
		})
	}
}
