package openaicompat

import (
	"errors"
	"fmt"
)

const (
	// DefaultMaxToolCallArgBytes is the default maximum accumulated argument
	// size (in bytes) for a single streamed tool call (1 MiB).
	DefaultMaxToolCallArgBytes = 1 << 20

	// DefaultMaxTotalToolCallArgBytes is the default maximum combined
	// accumulated argument size (in bytes) across all streamed tool calls in
	// one stream (4 MiB).
	DefaultMaxTotalToolCallArgBytes = 4 << 20

	// DefaultMaxToolCalls is the default maximum number of distinct streamed
	// tool calls accumulated in one stream.
	DefaultMaxToolCalls = 128

	// DefaultMaxStreamEvents is the default maximum number of SSE data events
	// read from one streaming response (ChatStream and GenerateStream).
	DefaultMaxStreamEvents = 100_000

	// maxToolCallMetadataBytes caps the combined byte length of ID, Type, and
	// Function.Name held on a single streamed tool call. Real IDs and tool
	// names are tens of bytes; 4 KiB leaves wide headroom while preventing a
	// server from packing megabytes into metadata fields across calls.
	maxToolCallMetadataBytes = 4 << 10
)

// StreamLimits bounds per-stream accumulation and event framing in ChatStream
// and GenerateStream. Any zero or negative field falls back to its package
// default from DefaultStreamLimits. Each limit is enforced independently.
type StreamLimits struct {
	// MaxToolCallArgBytes caps the accumulated argument bytes for any single
	// streamed tool call. Defaults to DefaultMaxToolCallArgBytes (1 MiB).
	MaxToolCallArgBytes int

	// MaxTotalToolCallArgBytes caps the combined accumulated argument bytes
	// across all streamed tool calls in one stream. Defaults to
	// DefaultMaxTotalToolCallArgBytes (4 MiB).
	MaxTotalToolCallArgBytes int

	// MaxToolCalls caps the number of distinct streamed tool calls in one
	// stream. Defaults to DefaultMaxToolCalls (128).
	MaxToolCalls int

	// MaxEvents caps the number of SSE data events read in one stream
	// (ChatStream and GenerateStream), excluding the terminal [DONE] sentinel.
	// Defaults to DefaultMaxStreamEvents (100,000).
	MaxEvents int
}

// DefaultStreamLimits returns the default per-stream limits applied when
// WithStreamLimits is omitted or leaves fields unset.
func DefaultStreamLimits() StreamLimits {
	return StreamLimits{
		MaxToolCallArgBytes:      DefaultMaxToolCallArgBytes,
		MaxTotalToolCallArgBytes: DefaultMaxTotalToolCallArgBytes,
		MaxToolCalls:             DefaultMaxToolCalls,
		MaxEvents:                DefaultMaxStreamEvents,
	}
}

// withDefaults returns a copy of l with any zero or negative field replaced by
// its package default.
func (l StreamLimits) withDefaults() StreamLimits {
	d := DefaultStreamLimits()
	if l.MaxToolCallArgBytes <= 0 {
		l.MaxToolCallArgBytes = d.MaxToolCallArgBytes
	}
	if l.MaxTotalToolCallArgBytes <= 0 {
		l.MaxTotalToolCallArgBytes = d.MaxTotalToolCallArgBytes
	}
	if l.MaxToolCalls <= 0 {
		l.MaxToolCalls = d.MaxToolCalls
	}
	if l.MaxEvents <= 0 {
		l.MaxEvents = d.MaxEvents
	}
	return l
}

// WithStreamLimits configures per-stream safety bounds enforced by ChatStream
// and GenerateStream. Any zero or negative field falls back to its package
// default (see DefaultStreamLimits).
func WithStreamLimits(limits StreamLimits) ClientOption {
	return func(c *Client) {
		c.streamLimits = limits
	}
}

// ErrStreamLimitExceeded reports that a streaming response exceeded a
// configured StreamLimits bound (per-call or total tool-call argument bytes,
// tool-call metadata bytes, tool-call count, SSE event count, or consecutive
// non-data SSE lines). Use errors.Is to detect it and errors.As with
// *StreamLimitError to inspect which bound tripped.
var ErrStreamLimitExceeded = errors.New("openaicompat: stream limit exceeded")

// StreamLimitError identifies which per-stream safety bound was exceeded and
// the configured maximum. Its Error text never echoes server payload bytes.
type StreamLimitError struct {
	// Limit names the bound that tripped (for example "tool_call_arg_bytes",
	// "total_tool_call_arg_bytes", "tool_call_metadata_bytes", "tool_calls",
	// "events", or "non_data_lines").
	Limit string

	// Max is the configured bound that was exceeded.
	Max int
}

// Error formats the limit violation without echoing server payload text.
func (e *StreamLimitError) Error() string {
	if e == nil {
		return ErrStreamLimitExceeded.Error()
	}
	return fmt.Sprintf("openaicompat: stream limit exceeded: %s (max %d)", e.Limit, e.Max)
}

// Is reports whether target is ErrStreamLimitExceeded.
func (e *StreamLimitError) Is(target error) bool {
	return e != nil && target == ErrStreamLimitExceeded
}

// Unwrap returns ErrStreamLimitExceeded.
func (e *StreamLimitError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrStreamLimitExceeded
}
