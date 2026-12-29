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

// protocolError matches its sentinel through Is so errors.Unwrap still
// returns the original decoder error at the same depth as before #925.
type protocolError struct {
	sentinel error
	msg      string
	cause    error
}

func (e *protocolError) Error() string { return e.msg }

func (e *protocolError) Is(target error) bool { return target == e.sentinel }

func (e *protocolError) Unwrap() error { return e.cause }

func wrapProtocolf(sentinel error, format string, args ...any) error {
	return &protocolError{sentinel: sentinel, msg: fmt.Sprintf(format, args...)}
}

func wrapProtocolCause(sentinel error, prefix string, cause error) error {
	return &protocolError{sentinel: sentinel, msg: fmt.Sprintf("%s: %v", prefix, cause), cause: cause}
}
