package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

func TestProtocolErrors_SentinelsAndByteIdenticalStrings(t *testing.T) {
	allSentinels := []error{
		ErrNoChoices,
		ErrStreamMissingUsage,
		ErrStreamIncomplete,
		ErrInvalidEmbedResponse,
		ErrDecodeResponse,
	}

	// Capture exact standard-library JSON decode error strings for the exact
	// inputs below so compatibility assertions stay independent of Go wording
	// across versions while verifying exact pre-#925 prefix/separator bytes.
	var syntaxTarget chatResponse
	badJSONErr := json.NewDecoder(strings.NewReader("{bad")).Decode(&syntaxTarget)
	var modelsEntries []modelEntry
	badModelsDataErr := json.Unmarshal(json.RawMessage(`"not-an-array"`), &modelsEntries)

	tests := []struct {
		name           string
		handler        http.HandlerFunc
		call           func(context.Context, *Provider) error
		wantSentinel   error
		wantExact      string
		unwrapDepth    int // steps from the public error to the original decoder error before #925
		wantSyntaxErr  bool
		wantUnmarshalE bool
		wantEOF        bool
	}{
		{
			name: "chat no choices",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"id":"c1","choices":[]}`)
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Chat(ctx, provider.ChatRequest{Model: "m"})
				return err
			},
			wantSentinel: ErrNoChoices,
			wantExact:    "provider: openaicompat: chat: response had no choices",
		},
		{
			name: "generate no choices",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"id":"g1","choices":[]}`)
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Generate(ctx, provider.GenerateRequest{Model: "m", Prompt: "hi"})
				return err
			},
			wantSentinel: ErrNoChoices,
			wantExact:    "provider: openaicompat: generate: response had no choices",
		},
		{
			name: "chat stream ended before usage chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeSSE(t, w, []chatChunk{
					{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{}, FinishReason: stringPtr("stop")}}},
				})
			},
			call: func(ctx context.Context, p *Provider) error {
				return p.ChatStream(ctx, provider.ChatRequest{Model: "m"}, func(provider.ChatResponse) error { return nil })
			},
			wantSentinel: ErrStreamMissingUsage,
			wantExact:    "provider: openaicompat: chat stream: ended before usage chunk",
		},
		{
			name: "chat stream ended before final chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeSSE(t, w, []chatChunk{
					{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{Content: "part"}}}},
				})
			},
			call: func(ctx context.Context, p *Provider) error {
				return p.ChatStream(ctx, provider.ChatRequest{Model: "m"}, func(provider.ChatResponse) error { return nil })
			},
			wantSentinel: ErrStreamIncomplete,
			wantExact:    "provider: openaicompat: chat stream: ended before final chunk",
		},
		{
			name: "generate stream ended before final chunk",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", marshalJSON(t, completionChunk{
					Model: "m", Choices: []completionChunkChoice{{Text: "part"}},
				}))
			},
			call: func(ctx context.Context, p *Provider) error {
				return p.GenerateStream(ctx, provider.GenerateRequest{Model: "m", Prompt: "hi"}, func(provider.GenerateResponse) error { return nil })
			},
			wantSentinel: ErrStreamIncomplete,
			wantExact:    "provider: openaicompat: generate stream: ended before final chunk",
		},
		{
			name: "embed count mismatch",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(embedResponse{
					Data: []embeddingDoc{{Index: 0, Embedding: []float64{1}}},
				})
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Embed(ctx, provider.EmbedRequest{Model: "m", Input: []string{"a", "b"}})
				return err
			},
			wantSentinel: ErrInvalidEmbedResponse,
			wantExact:    "provider: openaicompat: embed: server returned 1 embeddings for 2 inputs",
		},
		{
			name: "embed out-of-range index",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(embedResponse{
					Data: []embeddingDoc{
						{Index: 0, Embedding: []float64{1}},
						{Index: 5, Embedding: []float64{2}},
					},
				})
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Embed(ctx, provider.EmbedRequest{Model: "m", Input: []string{"a", "b"}})
				return err
			},
			wantSentinel: ErrInvalidEmbedResponse,
			wantExact:    "provider: openaicompat: embed: server returned out-of-range index 5",
		},
		{
			name: "embed skipped index",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(embedResponse{
					Data: []embeddingDoc{
						{Index: 0, Embedding: []float64{1}},
						{Index: 0, Embedding: []float64{2}},
					},
				})
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Embed(ctx, provider.EmbedRequest{Model: "m", Input: []string{"a", "b"}})
				return err
			},
			wantSentinel: ErrInvalidEmbedResponse,
			wantExact:    "provider: openaicompat: embed: server skipped index 1",
		},
		{
			name: "chat decode bad JSON",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "{bad")
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Chat(ctx, provider.ChatRequest{Model: "m"})
				return err
			},
			wantSentinel:  ErrDecodeResponse,
			wantExact:     "provider: openaicompat: chat: openaicompat: decode response: " + badJSONErr.Error(),
			unwrapDepth:   2,
			wantSyntaxErr: true,
		},
		{
			name: "health decode empty body EOF",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
			call: func(ctx context.Context, p *Provider) error {
				return p.Health(ctx)
			},
			wantSentinel: ErrDecodeResponse,
			wantExact:    "provider: openaicompat: health: openaicompat: decode response: EOF",
			unwrapDepth:  2,
			wantEOF:      true,
		},
		{
			name: "models decode invalid data array",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"data":"not-an-array"}`)
			},
			call: func(ctx context.Context, p *Provider) error {
				_, err := p.Models(ctx)
				return err
			},
			wantSentinel:   ErrDecodeResponse,
			wantExact:      "provider: openaicompat: list models: decode response: " + badModelsDataErr.Error(),
			unwrapDepth:    1,
			wantUnmarshalE: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			p := NewProvider(NewClient(srv.URL), WithThinkMode(provider.ThinkNone))
			err := tc.call(context.Background(), p)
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
			if provider.IsInfrastructureError(err) {
				t.Errorf("IsInfrastructureError(%v) = true, want false", err)
			}
		})
	}
}
