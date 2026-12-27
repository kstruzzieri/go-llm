package ollama

import (
	"errors"
	"fmt"
)

var (
	// ErrDecodeResponse reports that a 2xx JSON response body could not be
	// decoded into the expected Ollama wire shape.
	ErrDecodeResponse = errors.New("ollama: decode response")

	// ErrStreamChunkDecode reports that a newline-delimited JSON frame in an
	// Ollama streaming response could not be decoded.
	ErrStreamChunkDecode = errors.New("ollama: decode stream chunk")

	// ErrNoEmbeddings reports that a 2xx /api/embed response carried an empty
	// embeddings list.
	ErrNoEmbeddings = errors.New("ollama: response had no embeddings")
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

func wrapProtocolf(sentinel error, format string, args ...any) error {
	return &protocolError{sentinel: sentinel, msg: fmt.Sprintf(format, args...)}
}

func wrapProtocolCause(sentinel error, msg string, cause error) error {
	return &protocolError{sentinel: sentinel, msg: msg, cause: cause}
}
