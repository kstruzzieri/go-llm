package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Required PR 9 verification test #1: <1s interactive prompt readiness against
// a delayed mock inventory server, completing required preflight before the
// first inference call while preserving synchronous headless (-p) startup.
func TestLazyInteractivePreflight_PromptReadyUnder1sAndRunsBeforeFirstInference(t *testing.T) {
	var (
		modelsHits atomic.Int32
		chatHits   atomic.Int32
		delay      atomic.Bool
	)
	delay.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			modelsHits.Add(1)
			if delay.Load() {
				// Exceeds 1s so eager preflight would definitely fail the <1s bound.
				time.Sleep(1500 * time.Millisecond)
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"agent-model"}]}`))
		case "/v1/chat/completions":
			chatHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"hello from lazy"},"finish_reason":null}]}` + "\n\n"))
			_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := map[string]any{
		"providers": map[string]any{
			"local": map[string]any{
				"base_url":   srv.URL,
				"api_format": "openai-compat",
				"timeout":    "5s",
			},
		},
		"models": map[string]any{
			"agent": map[string]any{
				"name":           "agent-model",
				"provider":       "local",
				"type":           "dense",
				"context_window": 32768,
				"capabilities":   []string{"chat", "generate", "stream", "tool_call"},
			},
		},
		"defaults": map[string]any{"agent": "agent"},
	}
	raw, err := json.Marshal(cfgJSON)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	t.Run("interactive REPL reaches prompt in under 1s with zero pre-prompt inventory hits", func(t *testing.T) {
		modelsHits.Store(0)
		chatHits.Store(0)
		delay.Store(true)

		start := time.Now()
		repl := startLiveREPL(t, runHooks{forceLazyPreflight: true},
			"-config", cfgPath,
			"-root", ws,
			"-no-session",
			"-no-memory",
			"-no-rag",
			"-no-git-context",
			"-no-project-context",
			"-no-probe",
		)
		promptElapsed := time.Since(start)
		if promptElapsed >= time.Second {
			t.Fatalf("interactive prompt took %v, want <1s", promptElapsed)
		}
		if got := modelsHits.Load(); got != 0 {
			t.Fatalf("/v1/models hit %d times before interactive prompt, want 0", got)
		}

		// Non-model slash command (/status) stays local and triggers no preflight.
		statusOut := repl.cmd("/status")
		if !strings.Contains(statusOut, "── golem") {
			t.Fatalf("/status output missing golem header:\n%s", statusOut)
		}
		if got := modelsHits.Load(); got != 0 {
			t.Fatalf("/status triggered %d /v1/models hits, want 0", got)
		}

		// Disable delay now so the first inference turn completes quickly and
		// proves lazy preflight runs before the first model call.
		delay.Store(false)
		turnOut := repl.cmd("say hello")
		if !strings.Contains(turnOut, "hello from lazy") {
			t.Fatalf("turn output missing model reply:\n%s", turnOut)
		}
		if got := modelsHits.Load(); got == 0 {
			t.Fatal("expected lazy preflight to refresh /v1/models before first inference")
		}
		if got := chatHits.Load(); got != 1 {
			t.Fatalf("chatHits = %d, want 1", got)
		}
		_ = repl.close()
	})

	t.Run("headless -p preserves synchronous preflight behavior", func(t *testing.T) {
		modelsHits.Store(0)
		chatHits.Store(0)
		delay.Store(false)

		in, out, errf := runTestFiles(t)
		runErr := run([]string{
			"-config", cfgPath,
			"-root", ws,
			"-no-rag",
			"-no-git-context",
			"-no-project-context",
			"-no-probe",
			"-p", "hello",
		}, in, out, errf, noHooks)
		if runErr != nil {
			t.Fatalf("headless -p failed: %v\nstderr:\n%s", runErr, readRunTestFile(t, errf))
		}
		if got := modelsHits.Load(); got == 0 {
			t.Fatal("headless -p did not perform synchronous /v1/models preflight")
		}
		if got := strings.TrimSpace(readRunTestFile(t, out)); got != "hello from lazy" {
			t.Fatalf("stdout = %q, want %q", got, "hello from lazy")
		}
	})
}

func TestLazyInteractivePreflight_ErrorDoesNotLeakRawProviderBody(t *testing.T) {
	const rawSecretBody = "RAW_INTERNAL_PROVIDER_STACKTRACE_946"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, rawSecretBody, http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := `{"providers":{"local":{"base_url":` + jsonString(t, srv.URL) + `,"api_format":"openai-compat","timeout":"5s"}},"models":{"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768}},"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	repl := startLiveREPL(t, runHooks{forceLazyPreflight: true},
		"-config", cfgPath,
		"-root", ws,
		"-no-session",
		"-no-memory",
		"-no-rag",
		"-no-git-context",
		"-no-project-context",
		"-no-probe",
		"-no-cap-probe",
	)
	out := repl.cmd("trigger preflight")
	if strings.Contains(out, rawSecretBody) {
		t.Fatalf("lazy preflight leaked raw provider body:\n%s", out)
	}
	if !strings.Contains(out, "preflight failed:") {
		t.Fatalf("expected bounded preflight failure message:\n%s", out)
	}
	// REPL remains alive for slash commands after preflight failure.
	statusOut := repl.cmd("/status")
	if !strings.Contains(statusOut, "── golem") {
		t.Fatalf("REPL did not remain usable after preflight failure:\n%s", statusOut)
	}
	_ = repl.close()
}

func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
