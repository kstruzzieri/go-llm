package golem_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/golem"
)

func TestRuntimeWithCredentialStoreReachesTransport(t *testing.T) {
	const storeSecret = "sk-runtime-store-secret-99887766"

	var gotAuth atomic.Value
	gotAuth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "test-model"}}})
		case "/v1/chat/completions":
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"model\":\"test-model\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n"))
				_, _ = w.Write([]byte("data: {\"model\":\"test-model\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgJSON := `{
  "providers": {
    "hosted": {"base_url": "` + srv.URL + `", "api_format": "openai-compat"}
  },
  "models": {
    "agent": {"name": "test-model", "provider": "hosted", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}
  },
  "defaults": {"agent": "agent"}
}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	store := config.NewMemoryCredentialStore()
	if err := config.StoreProviderCredential(store, "hosted", srv.URL, storeSecret); err != nil {
		t.Fatal(err)
	}

	rt, err := golem.New(context.Background(), golem.Options{
		Root:            t.TempDir(),
		ConfigPath:      cfgPath,
		CredentialStore: store,
	})
	if err != nil {
		t.Fatalf("golem.New: %v", err)
	}
	defer func() { _ = rt.Close() }()

	if _, err := rt.Run(context.Background(), golem.Turn{RunID: "run-1", Message: "hello"}, func(golem.Event) error { return nil }); err != nil {
		t.Fatalf("rt.Run: %v", err)
	}
	if got := gotAuth.Load().(string); got != "Bearer "+storeSecret {
		t.Fatalf("Authorization = %q, want %q", got, "Bearer "+storeSecret)
	}
}
