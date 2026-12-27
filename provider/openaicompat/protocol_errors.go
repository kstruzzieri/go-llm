package openaicompat

import (
	"errors"
	"fmt"
)

var (
	// ErrNoChoices reports that a 2xx chat or completion response carried an
	// empty choices list.
	ErrNoChoices = errors.New("openaicompat: response had no choices")

	// ErrStreamMissingUsage reports that a streaming chat response emitted a
	// terminal finish_reason without sending the requested usage chunk before
	// closing.
	ErrStreamMissingUsage = errors.New("openaicompat: stream ended before usage chunk")

	// ErrStreamIncomplete reports that a streaming chat or completion response
	// terminated before any choice carried a finish_reason.
	ErrStreamIncomplete = errors.New("openaicompat: stream ended before final chunk")

	// ErrInvalidEmbedResponse reports that a 2xx /v1/embeddings response
	// returned the wrong embedding count or an out-of-range or missing index.
	ErrInvalidEmbedResponse = errors.New("openaicompat: invalid embedding response")

	// ErrDecodeResponse reports that a 2xx JSON response body could not be
	// decoded into the expected OpenAI wire shape.
	ErrDecodeResponse = errors.New("openaicompat: decode response")
)

// protocolError preserves the pre-#925 Error() text byte-for-byte while
// unwrapping to sentinel (and cause, when non-nil) so errors.Is matches the
// exported sentinel without breaking underlying cause checks.
type protocolError struct {
	sentinel error
	msg      string
	cause    error
}

func (e *protocolError) Error() string {
	if e.cause != nil {
		return e.msg + ": " + e.cause.Error()
	}
	return e.msg
}

func (e *protocolError) Unwrap() []error {
	if e.cause != nil {
		return []error{e.sentinel, e.cause}
	}
	return []error{e.sentinel}
}

func wrapProtocol(sentinel error, msg string) error {
	return &protocolError{sentinel: sentinel, msg: msg}
}

func wrapProtocolf(sentinel error, format string, args ...any) error {
	return &protocolError{sentinel: sentinel, msg: fmt.Sprintf(format, args...)}
}

func wrapProtocolCause(sentinel error, msg string, cause error) error {
	return &protocolError{sentinel: sentinel, msg: msg, cause: cause}
}
