package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/ollama"
)

func TestChatResponse_FinishReasonJSON(t *testing.T) {
	b, err := json.Marshal(ChatResponse{FinishReason: "length"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"finish_reason":"length"`) {
		t.Errorf("set: %s lacks finish_reason", b)
	}
	b, err = json.Marshal(ChatResponse{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "finish_reason") {
		t.Errorf("empty: %s carries finish_reason", b)
	}
}

func TestGenerateResponse_FinishReasonJSON(t *testing.T) {
	b, err := json.Marshal(GenerateResponse{FinishReason: "length"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"finish_reason":"length"`) {
		t.Errorf("set: %s lacks finish_reason", b)
	}
	b, err = json.Marshal(GenerateResponse{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "finish_reason") {
		t.Errorf("empty: %s carries finish_reason", b)
	}
}

func TestOllamaProvider_FinishReason(t *testing.T) {
	cases := []struct {
		name       string
		doneReason string
		want       string
	}{
		{"length", "length", "length"},
		{"stop", "stop", "stop"},
		{"unreported stays empty", "", ""},
	}
	for _, tc := range cases {
		t.Run("chat/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/chat" {
					http.NotFound(w, r)
					return
				}
				var req ollama.ChatRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if !req.Stream {
					_ = json.NewEncoder(w).Encode(ollama.ChatResponse{
						Model:      "m",
						Message:    ollama.ChatMessage{Role: "assistant", Content: "hi"},
						Done:       true,
						DoneReason: tc.doneReason,
					})
					return
				}
				_, _ = fmt.Fprintln(w, `{"model":"m","message":{"role":"assistant","content":"hi"},"done":false}`)
				finalBytes, _ := json.Marshal(ollama.ChatResponse{
					Model:      "m",
					Message:    ollama.ChatMessage{Role: "assistant"},
					Done:       true,
					DoneReason: tc.doneReason,
				})
				_, _ = fmt.Fprintln(w, string(finalBytes))
			}))
			defer srv.Close()

			p := NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(srv.URL)), WithThinkMode(ThinkNone))

			chatReq := ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}
			resp, err := p.Chat(context.Background(), chatReq)
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("Chat FinishReason = %q, want %q", resp.FinishReason, tc.want)
			}

			cb, getFinal := Collect(nil)
			var last ChatResponse
			if err := p.ChatStream(context.Background(), chatReq, func(r ChatResponse) error {
				last = r
				return cb(r)
			}); err != nil {
				t.Fatalf("ChatStream: %v", err)
			}
			if !last.Done || last.FinishReason != tc.want {
				t.Errorf("ChatStream Done chunk FinishReason = %q (Done=%t), want %q", last.FinishReason, last.Done, tc.want)
			}
			if got := getFinal().FinishReason; got != tc.want {
				t.Errorf("Collect FinishReason = %q, want %q", got, tc.want)
			}
		})

		t.Run("generate/"+tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/generate" {
					http.NotFound(w, r)
					return
				}
				var req ollama.GenerateRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				w.Header().Set("Content-Type", "application/json")
				if !req.Stream {
					_ = json.NewEncoder(w).Encode(ollama.GenerateResponse{
						Model:      "m",
						Response:   "hi",
						Done:       true,
						DoneReason: tc.doneReason,
					})
					return
				}
				_, _ = fmt.Fprintln(w, `{"model":"m","response":"hi","done":false}`)
				finalBytes, _ := json.Marshal(ollama.GenerateResponse{
					Model:      "m",
					Done:       true,
					DoneReason: tc.doneReason,
				})
				_, _ = fmt.Fprintln(w, string(finalBytes))
			}))
			defer srv.Close()

			p := NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(srv.URL)))

			resp, err := p.Generate(context.Background(), GenerateRequest{Model: "m", Prompt: "p"})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("Generate FinishReason = %q, want %q", resp.FinishReason, tc.want)
			}

			var last GenerateResponse
			var interimReasons []string
			if err := p.GenerateStream(context.Background(), GenerateRequest{Model: "m", Prompt: "p"}, func(r GenerateResponse) error {
				if !r.Done && r.FinishReason != "" {
					interimReasons = append(interimReasons, r.FinishReason)
				}
				last = r
				return nil
			}); err != nil {
				t.Fatalf("GenerateStream: %v", err)
			}
			if len(interimReasons) > 0 {
				t.Errorf("interim chunks carried FinishReason: %v", interimReasons)
			}
			if !last.Done || last.FinishReason != tc.want {
				t.Errorf("GenerateStream Done chunk FinishReason = %q (Done=%t), want %q", last.FinishReason, last.Done, tc.want)
			}
		})
	}
}

func TestOllamaProvider_FinishReason_CancelledStreamEmpty(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprintln(w, `{"model":"m","message":{"role":"assistant","content":"hi"},"done":false,"done_reason":"length"}`)
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		p := NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(srv.URL)), WithThinkMode(ThinkNone))
		var seen []ChatResponse
		err := p.ChatStream(ctx, ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}, func(r ChatResponse) error {
			seen = append(seen, r)
			cancel()
			return nil
		})
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if len(seen) == 0 {
			t.Fatal("expected at least one interim chunk")
		}
		for i, r := range seen {
			if r.FinishReason != "" {
				t.Errorf("chunk %d FinishReason = %q, want empty on non-Done chunk", i, r.FinishReason)
			}
		}
	})

	t.Run("generate", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flusher, _ := w.(http.Flusher)
			_, _ = fmt.Fprintln(w, `{"model":"m","response":"hi","done":false,"done_reason":"length"}`)
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		p := NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(srv.URL)))
		var seen []GenerateResponse
		err := p.GenerateStream(ctx, GenerateRequest{Model: "m", Prompt: "p"}, func(r GenerateResponse) error {
			seen = append(seen, r)
			cancel()
			return nil
		})
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if len(seen) == 0 {
			t.Fatal("expected at least one interim chunk")
		}
		for i, r := range seen {
			if r.FinishReason != "" {
				t.Errorf("chunk %d FinishReason = %q, want empty on non-Done chunk", i, r.FinishReason)
			}
		}
	})
}
