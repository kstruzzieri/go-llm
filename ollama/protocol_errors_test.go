package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProtocolErrors_SentinelsAndByteIdenticalStrings(t *testing.T) {
	allSentinels := []error{
		ErrDecodeResponse,
		ErrStreamChunkDecode,
		ErrNoEmbeddings,
	}

	var chatTarget ChatResponse
	badDecodeErr := json.NewDecoder(strings.NewReader("{bad")).Decode(&chatTarget)
	badChunkErr := json.Unmarshal([]byte("{bad"), &chatTarget)
	var modelsEntries []listModelEntry
	badModelsErr := json.Unmarshal(json.RawMessage(`"not-an-array"`), &modelsEntries)

	tests := []struct {
		name           string
		handler        http.HandlerFunc
		call           func(context.Context, *Client) error
		wantSentinel   error
		wantExact      string
		unwrapDepth    int // steps from the public error to the original decoder error before #925
		wantSyntaxErr  bool
		wantUnmarshalE bool
		wantEOF        bool
	}{
		{
			name: "chat decode bad JSON",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad")
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.Chat(ctx, ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "hi"}}})
				return err
			},
			wantSentinel:  ErrDecodeResponse,
			wantExact:     "ollama: chat: ollama: decode response: " + badDecodeErr.Error(),
			unwrapDepth:   2,
			wantSyntaxErr: true,
		},
		{
			name: "generate decode empty body EOF",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.Generate(ctx, GenerateRequest{Model: "m", Prompt: "hi"})
				return err
			},
			wantSentinel: ErrDecodeResponse,
			wantExact:    "ollama: generate: ollama: decode response: EOF",
			unwrapDepth:  2,
			wantEOF:      true,
		},
		{
			name: "show model decode bad JSON",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad")
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ShowModel(ctx, "m")
				return err
			},
			wantSentinel:  ErrDecodeResponse,
			wantExact:     `ollama: show model "m": ollama: decode response: ` + badDecodeErr.Error(),
			unwrapDepth:   2,
			wantSyntaxErr: true,
		},
		{
			name: "list models decode invalid models array",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"models":"not-an-array"}`)
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.ListModels(ctx)
				return err
			},
			wantSentinel:   ErrDecodeResponse,
			wantExact:      "ollama: list models: decode response: " + badModelsErr.Error(),
			unwrapDepth:    1,
			wantUnmarshalE: true,
		},
		{
			name: "chat stream decode bad chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad\n")
			},
			call: func(ctx context.Context, c *Client) error {
				return c.ChatStream(ctx, ChatRequest{Model: "m", Messages: []ChatMessage{{Role: "user", Content: "hi"}}}, func(ChatResponse) error { return nil })
			},
			wantSentinel:  ErrStreamChunkDecode,
			wantExact:     "ollama: decode chat chunk: " + badChunkErr.Error(),
			unwrapDepth:   1,
			wantSyntaxErr: true,
		},
		{
			name: "generate stream decode bad chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad\n")
			},
			call: func(ctx context.Context, c *Client) error {
				return c.GenerateStream(ctx, GenerateRequest{Model: "m", Prompt: "hi"}, func(GenerateResponse) error { return nil })
			},
			wantSentinel:  ErrStreamChunkDecode,
			wantExact:     "ollama: decode generate chunk: " + badChunkErr.Error(),
			unwrapDepth:   1,
			wantSyntaxErr: true,
		},
		{
			name: "pull model decode bad progress chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad\n")
			},
			call: func(ctx context.Context, c *Client) error {
				return c.PullModel(ctx, "m", func(string, int64, int64) {})
			},
			wantSentinel:  ErrStreamChunkDecode,
			wantExact:     "ollama: decode pull progress: " + badChunkErr.Error(),
			unwrapDepth:   1,
			wantSyntaxErr: true,
		},
		{
			name: "embed empty embeddings",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"embeddings":[]}`)
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.Embed(ctx, "nomic", "hello")
				return err
			},
			wantSentinel: ErrNoEmbeddings,
			wantExact:    `ollama: embed: server returned no embeddings for model "nomic"`,
		},
		{
			name: "embed batch preserves sentinel and exact string",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"embeddings":[]}`)
			},
			call: func(ctx context.Context, c *Client) error {
				_, err := c.EmbedBatch(ctx, "nomic", []string{"hello"})
				return err
			},
			wantSentinel: ErrNoEmbeddings,
			wantExact:    `ollama: embed batch item 0: ollama: embed: server returned no embeddings for model "nomic"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			c := NewClient(WithBaseURL(srv.URL))
			err := tc.call(context.Background(), c)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if err.Error() != tc.wantExact {
				t.Errorf("Error() = %q, want %q", err.Error(), tc.wantExact)
			}
			for _, s := range allSentinels {
				want := s == tc.wantSentinel
				if got := errors.Is(err, s); got != want {
					t.Errorf("errors.Is(%v, %v) = %v, want %v", err, s, got, want)
				}
			}
			cause := err
			for range tc.unwrapDepth {
				cause = errors.Unwrap(cause)
			}
			if tc.wantSyntaxErr {
				var se *json.SyntaxError
				if !errors.As(err, &se) {
					t.Errorf("errors.As(*json.SyntaxError) = false for %v", err)
				} else if cause != se {
					t.Errorf("after %d unwraps got %T, want the original *json.SyntaxError", tc.unwrapDepth, cause)
				}
			}
			if tc.wantUnmarshalE {
				var ue *json.UnmarshalTypeError
				if !errors.As(err, &ue) {
					t.Errorf("errors.As(*json.UnmarshalTypeError) = false for %v", err)
				} else if cause != ue {
					t.Errorf("after %d unwraps got %T, want the original *json.UnmarshalTypeError", tc.unwrapDepth, cause)
				}
			}
			if tc.wantEOF && !errors.Is(err, io.EOF) {
				t.Errorf("errors.Is(io.EOF) = false for %v", err)
			}
			if tc.wantEOF && cause != io.EOF {
				t.Errorf("after %d unwraps got %v, want io.EOF", tc.unwrapDepth, cause)
			}
		})
	}
}
