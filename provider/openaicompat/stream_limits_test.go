package openaicompat

import (
	"bufio"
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

func assertStreamLimitErr(t *testing.T, err error, wantLimit string, wantMax int, forbiddenSubstr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want ErrStreamLimitExceeded (%s, max %d)", wantLimit, wantMax)
	}
	if !errors.Is(err, ErrStreamLimitExceeded) {
		t.Fatalf("errors.Is(%v, ErrStreamLimitExceeded) = false, want true", err)
	}
	var sle *StreamLimitError
	if !errors.As(err, &sle) {
		t.Fatalf("errors.As(%v, *StreamLimitError) = false, want true", err)
	}
	if !sle.Is(ErrStreamLimitExceeded) {
		t.Errorf("(*StreamLimitError).Is(ErrStreamLimitExceeded) = false, want true")
	}
	if sle.Limit != wantLimit {
		t.Errorf("StreamLimitError.Limit = %q, want %q", sle.Limit, wantLimit)
	}
	if sle.Max != wantMax {
		t.Errorf("StreamLimitError.Max = %d, want %d", sle.Max, wantMax)
	}
	if provider.IsInfrastructureError(err) {
		t.Errorf("provider.IsInfrastructureError(%v) = true, want false", err)
	}
	if forbiddenSubstr != "" && strings.Contains(err.Error(), forbiddenSubstr) {
		t.Errorf("error text leaked server payload %q: %s", forbiddenSubstr, err.Error())
	}
}

func TestStreamLimits_DefaultsAndWithStreamLimits(t *testing.T) {
	want := StreamLimits{
		MaxToolCallArgBytes:      1 << 20,
		MaxTotalToolCallArgBytes: 4 << 20,
		MaxToolCalls:             128,
		MaxEvents:                100_000,
	}
	if got := DefaultStreamLimits(); got != want {
		t.Fatalf("DefaultStreamLimits() = %+v, want %+v", got, want)
	}

	cDefault := NewClient("http://localhost:8080")
	if cDefault.streamLimits != want {
		t.Errorf("default client streamLimits = %+v, want %+v", cDefault.streamLimits, want)
	}

	// Zero and negative fields fall back to defaults; positive fields override.
	cPartial := NewClient("http://localhost:8080", WithStreamLimits(StreamLimits{
		MaxToolCallArgBytes:      2048,
		MaxTotalToolCallArgBytes: -1,
		MaxToolCalls:             0,
		MaxEvents:                50,
	}))
	wantPartial := StreamLimits{
		MaxToolCallArgBytes:      2048,
		MaxTotalToolCallArgBytes: want.MaxTotalToolCallArgBytes,
		MaxToolCalls:             want.MaxToolCalls,
		MaxEvents:                50,
	}
	if cPartial.streamLimits != wantPartial {
		t.Errorf("partial client streamLimits = %+v, want %+v", cPartial.streamLimits, wantPartial)
	}

	// Nil *StreamLimitError safety.
	var nilErr *StreamLimitError
	if nilErr.Error() != ErrStreamLimitExceeded.Error() {
		t.Errorf("nil StreamLimitError.Error() = %q, want %q", nilErr.Error(), ErrStreamLimitExceeded.Error())
	}
	if nilErr.Is(ErrStreamLimitExceeded) {
		t.Errorf("nil StreamLimitError.Is(ErrStreamLimitExceeded) = true, want false")
	}
	if nilErr.Unwrap() != nil {
		t.Errorf("nil StreamLimitError.Unwrap() = %v, want nil", nilErr.Unwrap())
	}
}

func TestStreamToolCallAccumulator_PerCallArgByteLimit(t *testing.T) {
	const limit = 16
	payload := `{"k":"01234567"}` // exact 16 bytes
	if len(payload) != limit {
		t.Fatalf("len(payload) = %d, want %d", len(payload), limit)
	}

	t.Run("single fragment exact boundary passes", func(t *testing.T) {
		acc := newStreamToolCallAccumulator(StreamLimits{MaxToolCallArgBytes: limit})
		if err := acc.Add([]chatToolCall{toolCallOpen(0)}); err != nil {
			t.Fatalf("Add open: %v", err)
		}
		if err := acc.Add([]chatToolCall{argFragment(envelope(t, payload))}); err != nil {
			t.Fatalf("Add exact boundary: %v", err)
		}
		assertToolCall(t, acc.Snapshot(), 0, payload, false)
	})

	t.Run("single fragment +1 byte fails before mutating", func(t *testing.T) {
		acc := newStreamToolCallAccumulator(StreamLimits{MaxToolCallArgBytes: limit})
		if err := acc.Add([]chatToolCall{toolCallOpen(0)}); err != nil {
			t.Fatalf("Add open: %v", err)
		}
		over := `{"k":"012345678"}` // 17 bytes
		err := acc.Add([]chatToolCall{argFragment(envelope(t, over))})
		assertStreamLimitErr(t, err, "tool_call_arg_bytes", limit, "012345678")
		if got := len(acc.calls[0].arguments); got != 0 {
			t.Errorf("accumulated bytes after rejection = %d, want 0", got)
		}
	})

	t.Run("split fragments exact boundary passes and +1 byte fails", func(t *testing.T) {
		for _, mode := range []string{"envelope", "raw"} {
			t.Run(mode, func(t *testing.T) {
				acc := newStreamToolCallAccumulator(StreamLimits{MaxToolCallArgBytes: limit})
				if err := acc.Add([]chatToolCall{toolCallOpen(0)}); err != nil {
					t.Fatalf("Add open: %v", err)
				}
				wrap := func(s string) string {
					if mode == "envelope" {
						return envelope(t, s)
					}
					return s
				}
				if err := acc.Add([]chatToolCall{argFragment(wrap(payload[:8]))}); err != nil {
					t.Fatalf("Add first half: %v", err)
				}
				if err := acc.Add([]chatToolCall{argFragment(wrap(payload[8:]))}); err != nil {
					t.Fatalf("Add second half (exact boundary): %v", err)
				}
				// One more byte trips the limit without mutating accumulated bytes.
				err := acc.Add([]chatToolCall{argFragment(wrap("Z"))})
				assertStreamLimitErr(t, err, "tool_call_arg_bytes", limit, "Z")
				assertToolCall(t, acc.Snapshot(), 0, payload, false)
			})
		}
	})
}

func TestStreamToolCallAccumulator_TotalArgByteLimit(t *testing.T) {
	const perCall, total = 16, 24
	arg1 := `{"a":"01234567"}` // 16 bytes
	arg2Fit := `{"b":12}`      // 8 bytes -> total 24
	arg2Over := `{"b":123}`    // 9 bytes -> total 25

	t.Run("exact total boundary across two calls passes", func(t *testing.T) {
		acc := newStreamToolCallAccumulator(StreamLimits{
			MaxToolCallArgBytes:      perCall,
			MaxTotalToolCallArgBytes: total,
		})
		if err := acc.Add([]chatToolCall{
			{Index: intPtr(0), ID: "c0", Type: "function", Function: chatToolCallFunction{Name: "f0", Arguments: json.RawMessage(envelope(t, arg1))}},
			{Index: intPtr(1), ID: "c1", Type: "function", Function: chatToolCallFunction{Name: "f1", Arguments: json.RawMessage(envelope(t, arg2Fit))}},
		}); err != nil {
			t.Fatalf("Add exact total boundary: %v", err)
		}
		if got := len(acc.Snapshot()); got != 2 {
			t.Fatalf("Snapshot len = %d, want 2", got)
		}
	})

	t.Run("total +1 byte across two calls fails before inserting second call", func(t *testing.T) {
		acc := newStreamToolCallAccumulator(StreamLimits{
			MaxToolCallArgBytes:      perCall,
			MaxTotalToolCallArgBytes: total,
		})
		if err := acc.Add([]chatToolCall{
			{Index: intPtr(0), ID: "c0", Type: "function", Function: chatToolCallFunction{Name: "f0", Arguments: json.RawMessage(envelope(t, arg1))}},
		}); err != nil {
			t.Fatalf("Add first call: %v", err)
		}
		err := acc.Add([]chatToolCall{
			{Index: intPtr(1), ID: "c1", Type: "function", Function: chatToolCallFunction{Name: "f1", Arguments: json.RawMessage(envelope(t, arg2Over))}},
		})
		assertStreamLimitErr(t, err, "total_tool_call_arg_bytes", total, "123")
		if acc.totalArgBytes != len(arg1) {
			t.Errorf("totalArgBytes = %d, want %d", acc.totalArgBytes, len(arg1))
		}
		if len(acc.calls) != 1 {
			t.Errorf("calls len = %d, want 1 (rejected call must not be inserted)", len(acc.calls))
		}
	})
}

func TestStreamToolCallAccumulator_MetadataLimit(t *testing.T) {
	t.Run("exact metadata boundary passes", func(t *testing.T) {
		var acc streamToolCallAccumulator
		id := strings.Repeat("i", 1000)
		typ := strings.Repeat("t", 1000)
		name := strings.Repeat("n", maxToolCallMetadataBytes-2000)
		if err := acc.Add([]chatToolCall{{
			Index:    intPtr(0),
			ID:       id,
			Type:     typ,
			Function: chatToolCallFunction{Name: name},
		}}); err != nil {
			t.Fatalf("Add exact metadata boundary: %v", err)
		}
	})

	cases := []struct {
		name  string
		delta chatToolCall
		leak  string
	}{
		{
			name: "oversized ID",
			delta: chatToolCall{
				Index: intPtr(0),
				ID:    "SECRET_ID_" + strings.Repeat("a", maxToolCallMetadataBytes),
			},
			leak: "SECRET_ID_",
		},
		{
			name: "oversized Function.Name",
			delta: chatToolCall{
				Index:    intPtr(0),
				Function: chatToolCallFunction{Name: "SECRET_FN_" + strings.Repeat("b", maxToolCallMetadataBytes)},
			},
			leak: "SECRET_FN_",
		},
		{
			name: "oversized Type",
			delta: chatToolCall{
				Index: intPtr(0),
				Type:  "SECRET_TY_" + strings.Repeat("c", maxToolCallMetadataBytes),
			},
			leak: "SECRET_TY_",
		},
		{
			name: "combined ID+Type+Name exceeds limit by 1 byte",
			delta: chatToolCall{
				Index:    intPtr(0),
				ID:       strings.Repeat("i", 2000),
				Type:     strings.Repeat("t", 1000),
				Function: chatToolCallFunction{Name: strings.Repeat("n", maxToolCallMetadataBytes-3000+1)},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var acc streamToolCallAccumulator
			err := acc.Add([]chatToolCall{tc.delta})
			assertStreamLimitErr(t, err, "tool_call_metadata_bytes", maxToolCallMetadataBytes, tc.leak)
			if len(acc.calls) != 0 {
				t.Errorf("calls len = %d, want 0", len(acc.calls))
			}
		})
	}

	t.Run("repeated small ID and Name updates on one index do not grow", func(t *testing.T) {
		var acc streamToolCallAccumulator
		for i := range 1_000 {
			if err := acc.Add([]chatToolCall{{
				Index:    intPtr(0),
				ID:       fmt.Sprintf("call_%04d", i),
				Type:     "function",
				Function: chatToolCallFunction{Name: "write_file"},
			}}); err != nil {
				t.Fatalf("Add %d: %v", i, err)
			}
		}
		calls := acc.Snapshot()
		if len(calls) != 1 || calls[0].ID != "call_0999" || calls[0].Function.Name != "write_file" {
			t.Fatalf("Snapshot = %+v, want single call with latest overwritten ID", calls)
		}
	})
}

func TestStreamToolCallAccumulator_ToolCallCountLimit(t *testing.T) {
	const limit = 3
	acc := newStreamToolCallAccumulator(StreamLimits{MaxToolCalls: limit})
	for i := range limit {
		if err := acc.Add([]chatToolCall{{
			Index:    intPtr(i),
			ID:       fmt.Sprintf("call_%d", i),
			Type:     "function",
			Function: chatToolCallFunction{Name: "fn"},
		}}); err != nil {
			t.Fatalf("Add call %d: %v", i, err)
		}
	}
	// Updating an existing index is allowed at the limit.
	if err := acc.Add([]chatToolCall{{
		Index:    intPtr(limit - 1),
		Function: chatToolCallFunction{Arguments: json.RawMessage(envelope(t, `{"ok":true}`))},
	}}); err != nil {
		t.Fatalf("update existing call at limit: %v", err)
	}
	// Introducing distinct call limit+1 fails.
	err := acc.Add([]chatToolCall{{
		Index:    intPtr(limit),
		ID:       "call_overflow",
		Type:     "function",
		Function: chatToolCallFunction{Name: "fn"},
	}})
	assertStreamLimitErr(t, err, "tool_calls", limit, "call_overflow")
	if len(acc.calls) != limit {
		t.Errorf("calls len = %d, want %d", len(acc.calls), limit)
	}
}

func TestProvider_ChatStream_ToolCallLimits_EmitNoDone(t *testing.T) {
	tests := []struct {
		name      string
		limits    StreamLimits
		chunks    []chatChunk
		wantLimit string
		wantMax   int
		leak      string
	}{
		{
			name:   "per-call arg bytes exceeded across split fragments",
			limits: StreamLimits{MaxToolCallArgBytes: 12},
			chunks: []chatChunk{
				{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{Content: "before"}}}},
				toolChunk(toolCallOpen(0)),
				toolChunk(argFragment(envelope(t, `{"q":"1234`))),     // 10 bytes
				toolChunk(argFragment(envelope(t, `56789_SECRET"}`))), // +14 -> 24 > 12
				{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("tool_calls")}}},
				chatUsageChunk(),
			},
			wantLimit: "tool_call_arg_bytes",
			wantMax:   12,
			leak:      "56789_SECRET",
		},
		{
			name:   "total arg bytes exceeded across multiple calls",
			limits: StreamLimits{MaxToolCallArgBytes: 20, MaxTotalToolCallArgBytes: 24},
			chunks: []chatChunk{
				toolChunk(chatToolCall{Index: intPtr(0), ID: "c0", Type: "function", Function: chatToolCallFunction{Name: "f0", Arguments: json.RawMessage(envelope(t, `{"a":"1234567890"}`))}}), // 18 B
				toolChunk(chatToolCall{Index: intPtr(1), ID: "c1", Type: "function", Function: chatToolCallFunction{Name: "f1", Arguments: json.RawMessage(envelope(t, `{"b":123}`))}}),          // +9 = 27 > 24
				{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("tool_calls")}}},
				chatUsageChunk(),
			},
			wantLimit: "total_tool_call_arg_bytes",
			wantMax:   24,
		},
		{
			name:   "tool call count exceeded",
			limits: StreamLimits{MaxToolCalls: 2},
			chunks: []chatChunk{
				toolChunk(chatToolCall{Index: intPtr(0), ID: "c0", Type: "function", Function: chatToolCallFunction{Name: "f0"}}),
				toolChunk(chatToolCall{Index: intPtr(1), ID: "c1", Type: "function", Function: chatToolCallFunction{Name: "f1"}}),
				toolChunk(chatToolCall{Index: intPtr(2), ID: "c2", Type: "function", Function: chatToolCallFunction{Name: "f2"}}),
				{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("tool_calls")}}},
				chatUsageChunk(),
			},
			wantLimit: "tool_calls",
			wantMax:   2,
		},
		{
			name:   "tool call metadata bytes exceeded",
			limits: DefaultStreamLimits(),
			chunks: []chatChunk{
				toolChunk(chatToolCall{
					Index:    intPtr(0),
					ID:       "call_1",
					Type:     "function",
					Function: chatToolCallFunction{Name: "LEAK_FN_" + strings.Repeat("x", maxToolCallMetadataBytes)},
				}),
				{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("tool_calls")}}},
				chatUsageChunk(),
			},
			wantLimit: "tool_call_metadata_bytes",
			wantMax:   maxToolCallMetadataBytes,
			leak:      "LEAK_FN_",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := streamChunks(t, tt.chunks, "data: [DONE]\n\n")
			p := NewProvider(NewClient(srv.URL, WithStreamLimits(tt.limits)), WithThinkMode(provider.ThinkNone))
			var sawDone, sawPartial, sawToolCalls bool
			err := p.ChatStream(context.Background(), provider.ChatRequest{Model: "m"}, func(r provider.ChatResponse) error {
				if r.Done {
					sawDone = true
				}
				if r.Partial {
					sawPartial = true
				}
				if len(r.ToolCalls) > 0 {
					sawToolCalls = true
				}
				return nil
			})
			assertStreamLimitErr(t, err, tt.wantLimit, tt.wantMax, tt.leak)
			if sawDone || sawPartial || sawToolCalls {
				t.Errorf("sawDone=%t sawPartial=%t sawToolCalls=%t; want all false on limit violation", sawDone, sawPartial, sawToolCalls)
			}
		})
	}
}

func TestProvider_ChatStream_EventCountLimit(t *testing.T) {
	t.Run("exact MaxEvents passes (DONE does not count)", func(t *testing.T) {
		chunks := []chatChunk{
			{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{Content: "hi"}}}},
			{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("stop")}}},
			chatUsageChunk(),
		}
		srv := streamChunks(t, chunks, "data: [DONE]\n\n")
		p := NewProvider(NewClient(srv.URL, WithStreamLimits(StreamLimits{MaxEvents: 3})), WithThinkMode(provider.ThinkNone))
		var content strings.Builder
		var doneCount int
		err := p.ChatStream(context.Background(), provider.ChatRequest{Model: "m"}, func(r provider.ChatResponse) error {
			content.WriteString(r.Content)
			if r.Done {
				doneCount++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("ChatStream exact MaxEvents error = %v, want nil", err)
		}
		if content.String() != "hi" || doneCount != 1 {
			t.Errorf("content=%q doneCount=%d, want hi / 1", content.String(), doneCount)
		}
	})

	t.Run("MaxEvents+1 fails with no Done chunk", func(t *testing.T) {
		chunks := []chatChunk{
			{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{Content: "a"}}}},
			{Model: "m", Choices: []chatChunkChoice{{Delta: chatMessage{Content: "b"}}}},
			{Model: "m", Choices: []chatChunkChoice{{FinishReason: stringPtr("stop")}}},
			chatUsageChunk(),
		}
		srv := streamChunks(t, chunks, "data: [DONE]\n\n")
		p := NewProvider(NewClient(srv.URL, WithStreamLimits(StreamLimits{MaxEvents: 3})), WithThinkMode(provider.ThinkNone))
		var sawDone bool
		err := p.ChatStream(context.Background(), provider.ChatRequest{Model: "m"}, func(r provider.ChatResponse) error {
			if r.Done {
				sawDone = true
			}
			return nil
		})
		assertStreamLimitErr(t, err, "events", 3, "")
		if sawDone {
			t.Errorf("saw Done chunk after event limit exceeded, want none")
		}
	})

	t.Run("malformed JSON data events count toward MaxEvents", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 5 {
				_, _ = fmt.Fprint(w, "data: {not-valid-json\n\n")
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		p := NewProvider(NewClient(srv.URL, WithStreamLimits(StreamLimits{MaxEvents: 3})), WithThinkMode(provider.ThinkNone))
		err := p.ChatStream(context.Background(), provider.ChatRequest{Model: "m"}, func(provider.ChatResponse) error {
			return nil
		})
		assertStreamLimitErr(t, err, "events", 3, "not-valid-json")
	})
}

func TestProvider_GenerateStream_EventCountLimit(t *testing.T) {
	serveCompletion := func(t *testing.T, chunks []completionChunk) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, c := range chunks {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", marshalJSON(t, c))
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("exact MaxEvents passes", func(t *testing.T) {
		srv := serveCompletion(t, []completionChunk{
			{Model: "m", Choices: []completionChunkChoice{{Text: "a"}}},
			{Model: "m", Choices: []completionChunkChoice{{Text: "b"}}},
			{Model: "m", Choices: []completionChunkChoice{{Text: "c", FinishReason: stringPtr("stop")}}},
		})
		p := NewProvider(NewClient(srv.URL, WithStreamLimits(StreamLimits{MaxEvents: 3})))
		var got strings.Builder
		var doneCount int
		err := p.GenerateStream(context.Background(), provider.GenerateRequest{Model: "m", Prompt: "p"}, func(r provider.GenerateResponse) error {
			got.WriteString(r.Response)
			if r.Done {
				doneCount++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("GenerateStream exact MaxEvents error = %v, want nil", err)
		}
		if got.String() != "abc" || doneCount != 1 {
			t.Errorf("got=%q doneCount=%d, want abc / 1", got.String(), doneCount)
		}
	})

	t.Run("MaxEvents+1 fails with no Done chunk", func(t *testing.T) {
		srv := serveCompletion(t, []completionChunk{
			{Model: "m", Choices: []completionChunkChoice{{Text: "a"}}},
			{Model: "m", Choices: []completionChunkChoice{{Text: "b"}}},
			{Model: "m", Choices: []completionChunkChoice{{Text: "c"}}},
			{Model: "m", Choices: []completionChunkChoice{{Text: "d", FinishReason: stringPtr("stop")}}},
		})
		p := NewProvider(NewClient(srv.URL, WithStreamLimits(StreamLimits{MaxEvents: 3})))
		var got strings.Builder
		var sawDone bool
		err := p.GenerateStream(context.Background(), provider.GenerateRequest{Model: "m", Prompt: "p"}, func(r provider.GenerateResponse) error {
			got.WriteString(r.Response)
			if r.Done {
				sawDone = true
			}
			return nil
		})
		assertStreamLimitErr(t, err, "events", 3, "")
		if sawDone {
			t.Errorf("saw Done chunk after event limit exceeded, want none")
		}
		if got.String() != "abc" {
			t.Errorf("got=%q, want abc (4th event must not be dispatched)", got.String())
		}
	})
}

// oneByteReader delivers one byte per Read call to exercise trickle-read
// behavior in sseReader without quadratic rescanning.
type oneByteReader struct {
	data []byte
	pos  int
}

func (r *oneByteReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = r.data[r.pos]
	r.pos++
	return 1, nil
}

func TestSSEReader_TrickleReader_SemanticsAndLineCap(t *testing.T) {
	t.Run("1-byte-per-Read preserves LF, CRLF, comments, non-data, and EOF without newline", func(t *testing.T) {
		stream := ": keepalive\r\nevent: msg\nid: 1\n\ndata: {\"a\":1}\r\ndata:{\"b\":2}\n\ndata: {\"c\":3}\r"
		r := newSSEReader(io.NopCloser(&oneByteReader{data: []byte(stream)}))
		defer func() { _ = r.Close() }()

		want := []string{`{"a":1}`, `{"b":2}`, `{"c":3}`}
		for i, w := range want {
			got, err := r.Next()
			if err != nil {
				t.Fatalf("event %d error: %v", i, err)
			}
			if string(got) != w {
				t.Errorf("event %d = %q, want %q", i, got, w)
			}
		}
		if _, err := r.Next(); !errors.Is(err, errStreamDone) {
			t.Fatalf("final Next error = %v, want errStreamDone", err)
		}
	})

	t.Run("1-byte-per-Read exact 1 MiB line succeeds linearly", func(t *testing.T) {
		// "data: " (6 bytes) + payload = exact maxSSELineBytes (1 MiB), plus \r\n.
		payloadLen := maxSSELineBytes - len("data: ")
		var sb strings.Builder
		sb.Grow(maxSSELineBytes + 32)
		sb.WriteString("data: ")
		sb.WriteString(strings.Repeat("a", payloadLen))
		sb.WriteString("\r\n\r\ndata: [DONE]\r\n\r\n")

		r := newSSEReader(io.NopCloser(&oneByteReader{data: []byte(sb.String())}))
		defer func() { _ = r.Close() }()

		got, err := r.Next()
		if err != nil {
			t.Fatalf("Next on exact 1 MiB trickle line: %v", err)
		}
		if len(got) != payloadLen {
			t.Fatalf("payload len = %d, want %d", len(got), payloadLen)
		}
		if _, err := r.Next(); !errors.Is(err, errStreamDone) {
			t.Fatalf("after [DONE] error = %v, want errStreamDone", err)
		}
	})

	t.Run("1-byte-per-Read 1 MiB + 1 byte line fails with sse read / ErrTooLong", func(t *testing.T) {
		payloadLen := maxSSELineBytes - len("data: ") + 1
		var sb strings.Builder
		sb.Grow(maxSSELineBytes + 16)
		sb.WriteString("data: ")
		sb.WriteString(strings.Repeat("a", payloadLen))
		sb.WriteString("\n\n")

		r := newSSEReader(io.NopCloser(&oneByteReader{data: []byte(sb.String())}))
		defer func() { _ = r.Close() }()

		_, err := r.Next()
		if err == nil {
			t.Fatal("Next on 1 MiB+1 line = nil, want error")
		}
		if !errors.Is(err, bufio.ErrTooLong) {
			t.Errorf("errors.Is(%v, bufio.ErrTooLong) = false, want true", err)
		}
		if !strings.Contains(err.Error(), "sse read") {
			t.Errorf("error = %q, want substring %q", err.Error(), "sse read")
		}
		if provider.IsInfrastructureError(err) {
			t.Errorf("IsInfrastructureError(%v) = true, want false", err)
		}
	})

	t.Run("CRLF split across internal buffer boundary at exact maxLineBytes", func(t *testing.T) {
		// Internal buffer = 16, maxLineBytes = 31:
		// "data: " (6) + 25 'x' (total 31) + '\r' (byte 32, fills 2nd buffer) + '\n' (3rd read).
		body := "data: " + strings.Repeat("x", 25) + "\r\n" +
			"data: " + strings.Repeat("y", 24) + "\r\r\n" + // preserves first \r
			"data: [DONE]\n"
		r := newSSEReaderWithConfig(io.NopCloser(strings.NewReader(body)), 16, 31, 100)
		defer func() { _ = r.Close() }()

		p1, err := r.Next()
		if err != nil {
			t.Fatalf("p1 error: %v", err)
		}
		if string(p1) != strings.Repeat("x", 25) {
			t.Errorf("p1 = %q, want 25 x's", p1)
		}
		p2, err := r.Next()
		if err != nil {
			t.Fatalf("p2 error: %v", err)
		}
		if string(p2) != strings.Repeat("y", 24)+"\r" {
			t.Errorf("p2 = %q, want 24 y's plus preserved CR", p2)
		}
		if _, err := r.Next(); !errors.Is(err, errStreamDone) {
			t.Fatalf("final Next = %v, want errStreamDone", err)
		}
	})

	t.Run("endless non-data SSE lines trip ErrStreamLimitExceeded", func(t *testing.T) {
		body := strings.Repeat(": keepalive\n", 11)
		r := newSSEReaderWithConfig(io.NopCloser(strings.NewReader(body)), 64, 1024, 10)
		defer func() { _ = r.Close() }()

		_, err := r.Next()
		assertStreamLimitErr(t, err, "non_data_lines", 10, "keepalive")
	})
}
