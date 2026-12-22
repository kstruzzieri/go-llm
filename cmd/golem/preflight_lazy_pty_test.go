//go:build linux || darwin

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

// Real PTY verification of <1s interactive prompt readiness against a delayed
// mock inventory server with zero test hooks (#946).
func TestLazyInteractivePreflight_RealPTYPromptReadyUnder1s(t *testing.T) {
	var modelsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelsHits.Add(1)
			time.Sleep(2 * time.Second)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"agent-model"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	raw, err := json.Marshal(map[string]any{
		"providers": map[string]any{
			"local": map[string]any{"base_url": srv.URL, "api_format": "openai-compat", "timeout": "5s"},
		},
		"models": map[string]any{
			"agent": map[string]any{
				"name": "agent-model", "provider": "local", "type": "dense",
				"context_window": 32768, "capabilities": []string{"chat", "generate", "stream", "tool_call"},
			},
		},
		"defaults": map[string]any{"agent": "agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	p := openPTY(t)
	stderr := statusTempFile(t, "")
	env := append([]string{
		"XDG_DATA_HOME=" + t.TempDir(),
		"XDG_CONFIG_HOME=" + t.TempDir(),
	}, statusEnv...)
	args := []string{
		"-config", cfgPath,
		"-root", ws,
		"-no-session", "-no-memory", "-no-rag",
		"-no-git-context", "-no-project-context", "-no-probe",
	}

	start := time.Now()
	r := startBannerRun(t, p, p.slave, p.slave, stderr, env, args...)
	r.waitFor("the prompt", func() bool { return strings.Contains(r.norm(), promptText) })
	elapsed := time.Since(start)
	r.send("/exit\r")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nstderr:\n%s", code, readFile(t, stderr.Name()))
	}
	if elapsed >= time.Second {
		t.Fatalf("real PTY prompt took %v, want <1s", elapsed)
	}
	if got := modelsHits.Load(); got != 0 {
		t.Fatalf("/v1/models hit %d times before interactive PTY prompt, want 0", got)
	}
}
