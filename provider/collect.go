package provider

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultMaxCollectedBytes is the default safety cap on combined Content and
// Thinking bytes accumulated by Collect and CollectWithLimit (16 MiB).
const DefaultMaxCollectedBytes = 16 << 20

// ErrCollectLimitExceeded reports that the combined Content and Thinking text
// accumulated by Collect or CollectWithLimit exceeded the configured byte
// limit. IsInfrastructureError reports false for it.
var ErrCollectLimitExceeded = errors.New("provider: collected stream response exceeded byte limit")

// Collect wraps a streaming ChatResponse callback to accumulate the
// aggregated final response, bounded by DefaultMaxCollectedBytes (16 MiB) of
// combined Content and Thinking text. Chunks stream to fn in real-time; call
// getFinal after streaming completes (or is cancelled) to retrieve
// the accumulated result.
//
// Streaming callbacks are delta-oriented: resp.Content and resp.Thinking
// contain only the newly emitted text for that chunk. Collect turns
// those deltas into a final aggregated response.
//
// If fn is nil, chunks are accumulated without forwarding. Use
// CollectWithLimit to supply a custom byte cap.
//
// Usage:
//
//	callback, getFinal := provider.Collect(myHandler)
//	err := p.ChatStream(ctx, req, callback)
//	final := getFinal()
func Collect(fn func(ChatResponse) error) (wrapped func(ChatResponse) error, getFinal func() ChatResponse) {
	return CollectWithLimit(fn, DefaultMaxCollectedBytes)
}

// CollectWithLimit is like Collect, with an explicit maximum combined byte
// count for accumulated Content and Thinking text. A zero or negative maxBytes
// falls back to DefaultMaxCollectedBytes. When a chunk would exceed maxBytes,
// the wrapped callback returns an error wrapping ErrCollectLimitExceeded
// without mutating the buffers or forwarding the offending chunk to fn.
func CollectWithLimit(fn func(ChatResponse) error, maxBytes int) (wrapped func(ChatResponse) error, getFinal func() ChatResponse) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxCollectedBytes
	}

	var (
		contentBuf  strings.Builder
		thinkingBuf strings.Builder
		result      ChatResponse
	)

	wrapped = func(resp ChatResponse) error {
		used := contentBuf.Len() + thinkingBuf.Len()
		if len(resp.Content) > maxBytes-used || len(resp.Thinking) > maxBytes-used-len(resp.Content) {
			return fmt.Errorf("provider: collect: %w (max %d bytes)", ErrCollectLimitExceeded, maxBytes)
		}

		if resp.Content != "" {
			contentBuf.WriteString(resp.Content)
		}
		if resp.Thinking != "" {
			thinkingBuf.WriteString(resp.Thinking)
		}

		if resp.Model != "" {
			result.Model = resp.Model
		}
		if resp.Provider != "" {
			result.Provider = resp.Provider
		}

		if len(resp.ToolCalls) > 0 {
			result.ToolCalls = append(result.ToolCalls, resp.ToolCalls...)
		}

		if resp.Done {
			result.Done = true
			result.Partial = resp.Partial
			result.FinishReason = NormalizeFinishReason(resp.FinishReason)
			result.Usage = resp.Usage
			result.Latency = resp.Latency
		}

		if fn != nil {
			return fn(resp)
		}
		return nil
	}

	getFinal = func() ChatResponse {
		result.Content = contentBuf.String()
		result.Thinking = thinkingBuf.String()
		return result
	}

	return wrapped, getFinal
}
