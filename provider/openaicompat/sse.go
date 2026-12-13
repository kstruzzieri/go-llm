package openaicompat

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

const (
	// sseReaderBufSize is the internal bufio.Reader chunk size used to read
	// SSE lines incrementally without rescanning earlier bytes on trickle reads.
	sseReaderBufSize = 64 * 1024

	// maxSSELineBytes caps a single SSE line (excluding trailing \r\n or \n)
	// at 1 MiB. Individual chat-completion chunks can carry long tool-call
	// argument payloads, so 64 KiB is too small, while an unbounded line would
	// let a hostile server exhaust memory on a single frame.
	maxSSELineBytes = 1024 * 1024

	// maxConsecutiveNonDataLines bounds how many blank, comment, or non-data
	// SSE lines Next will skip before failing with ErrStreamLimitExceeded.
	// Prevents a server streaming endless keepalive comments from holding the
	// reader open until the HTTP client timeout.
	maxConsecutiveNonDataLines = 10_000
)

// sseReader iterates one OpenAI-shape SSE event at a time. The wire format is
// "data: <json>\n\n" frames terminated by the literal "data: [DONE]\n\n"
// sentinel. Comments (": keepalive") and non-data fields (event:, id:, retry:)
// are tolerated and skipped so we don't choke on proxy keepalives.
//
// The reader is single-use: callers MUST Close the underlying body. Errors
// other than io.EOF are returned from Next(); io.EOF and the [DONE] sentinel
// both produce errStreamDone, which callers should treat as normal termination.
type sseReader struct {
	body            io.ReadCloser
	br              *bufio.Reader
	maxLineBytes    int
	maxNonDataLines int
}

// errStreamDone is returned by sseReader.Next when the stream ends, either
// via OpenAI's [DONE] sentinel or via io.EOF on the underlying connection.
// Both are NORMAL termination signals — callers should not surface this
// as an error to upstream code. Sentinel value (not a wrapped error) so
// errors.Is checks are cheap.
var errStreamDone = errors.New("openaicompat: sse stream done")

// newSSEReader wraps body in an sseReader backed by a bounded bufio.Reader.
// Using bufio.Reader.ReadSlice avoids bufio.Scanner's quadratic rescanning
// when a server trickles one byte per Read, while enforcing the same 1 MiB
// maximum line length.
func newSSEReader(body io.ReadCloser) *sseReader {
	return newSSEReaderWithConfig(body, sseReaderBufSize, maxSSELineBytes, maxConsecutiveNonDataLines)
}

func newSSEReaderWithConfig(body io.ReadCloser, bufSize, maxLineBytes, maxNonDataLines int) *sseReader {
	return &sseReader{
		body:            body,
		br:              bufio.NewReaderSize(body, bufSize),
		maxLineBytes:    maxLineBytes,
		maxNonDataLines: maxNonDataLines,
	}
}

// Next returns the next data: payload as raw JSON bytes. It returns
// errStreamDone when the [DONE] sentinel is reached or the underlying
// connection EOFs. Other read errors are wrapped and returned verbatim.
//
// Per the SSE spec, an event is terminated by a blank line — but for the
// OpenAI dialect, each event is exactly one "data: <json>" line followed
// by a blank line, so we treat each data: line as a complete event and
// skip the blank.
func (r *sseReader) Next() ([]byte, error) {
	skipped := 0
	for {
		line, err := r.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, errStreamDone
			}
			return nil, fmt.Errorf("openaicompat: sse read: %w", err)
		}
		// Skip blank lines (event separators) and SSE comments (":...").
		if len(line) == 0 || line[0] == ':' {
			skipped++
			if skipped > r.maxNonDataLines {
				return nil, &StreamLimitError{Limit: "non_data_lines", Max: r.maxNonDataLines}
			}
			continue
		}
		// Only data: lines carry the JSON payload. Skip event:/id:/retry:.
		const dataPrefix = "data:"
		if len(line) < len(dataPrefix) || string(line[:len(dataPrefix)]) != dataPrefix {
			skipped++
			if skipped > r.maxNonDataLines {
				return nil, &StreamLimitError{Limit: "non_data_lines", Max: r.maxNonDataLines}
			}
			continue
		}
		payload := line[len(dataPrefix):]
		// Trim a single leading space per the SSE spec ("data: <text>" vs "data:<text>").
		if len(payload) > 0 && payload[0] == ' ' {
			payload = payload[1:]
		}
		if string(payload) == "[DONE]" {
			return nil, errStreamDone
		}
		// Copy: fast-path slices alias r.br's internal buffer and slow-path
		// slices may carry excess capacity or the "data: " prefix.
		out := make([]byte, len(payload))
		copy(out, payload)
		return out, nil
	}
}

// readLine reads one line from r.br, stripping a trailing '\n' (and an
// optional preceding '\r', or trailing '\r' at EOF) to match bufio.ScanLines.
// Lines longer than r.maxLineBytes fail with bufio.ErrTooLong before
// allocating beyond the cap.
func (r *sseReader) readLine() ([]byte, error) {
	frag, err := r.br.ReadSlice('\n')
	if err == nil {
		_, line := trimTrailingCRLF(nil, frag, true)
		if len(line) > r.maxLineBytes {
			return nil, bufio.ErrTooLong
		}
		return line, nil
	}
	if errors.Is(err, io.EOF) {
		if len(frag) == 0 {
			return nil, io.EOF
		}
		_, line := trimTrailingCRLF(nil, frag, false)
		if len(line) > r.maxLineBytes {
			return nil, bufio.ErrTooLong
		}
		return line, nil
	}
	if !errors.Is(err, bufio.ErrBufferFull) {
		return nil, err
	}

	if !canAppendPartialLine(nil, frag, r.maxLineBytes) {
		return nil, bufio.ErrTooLong
	}
	buf := make([]byte, 0, min(len(frag)*2, r.maxLineBytes+1))
	buf = append(buf, frag...)

	for {
		frag, err = r.br.ReadSlice('\n')
		switch {
		case err == nil:
			buf, frag = trimTrailingCRLF(buf, frag, true)
			if len(frag) > r.maxLineBytes-len(buf) {
				return nil, bufio.ErrTooLong
			}
			return append(buf, frag...), nil
		case errors.Is(err, io.EOF):
			buf, frag = trimTrailingCRLF(buf, frag, false)
			if len(frag) > r.maxLineBytes-len(buf) {
				return nil, bufio.ErrTooLong
			}
			return append(buf, frag...), nil
		case errors.Is(err, bufio.ErrBufferFull):
			if !canAppendPartialLine(buf, frag, r.maxLineBytes) {
				return nil, bufio.ErrTooLong
			}
			buf = append(buf, frag...)
		default:
			return nil, err
		}
	}
}

// trimTrailingCRLF strips a trailing '\n' (when hadNewline is true) and at
// most one trailing '\r' across the boundary between buf and frag, matching
// bufio.ScanLines's dropCR behavior.
func trimTrailingCRLF(buf, frag []byte, hadNewline bool) ([]byte, []byte) {
	if hadNewline && len(frag) > 0 && frag[len(frag)-1] == '\n' {
		frag = frag[:len(frag)-1]
	}
	if len(frag) > 0 {
		if frag[len(frag)-1] == '\r' {
			frag = frag[:len(frag)-1]
		}
		return buf, frag
	}
	if len(buf) > 0 && buf[len(buf)-1] == '\r' {
		buf = buf[:len(buf)-1]
	}
	return buf, frag
}

// canAppendPartialLine reports whether appending frag (which contains no '\n')
// to buf can still yield a line of at most maxLine bytes after stripping a
// single trailing '\r' that may pair with '\n' or EOF on the next read.
func canAppendPartialLine(buf, frag []byte, maxLine int) bool {
	extra := 0
	if len(frag) > 0 && frag[len(frag)-1] == '\r' {
		extra = 1
	}
	return len(frag) <= maxLine+extra-len(buf)
}

// Close closes the underlying response body. Safe to call multiple times.
func (r *sseReader) Close() error {
	return r.body.Close()
}
