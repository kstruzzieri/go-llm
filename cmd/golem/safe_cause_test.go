package main

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

func TestSafeCauseWithholdsUntypedText(t *testing.T) {
	const marker = "BODY-MARKER"
	http500 := &provider.HTTPStatusError{StatusCode: 500, Status: "500 Internal Server Error"}
	tests := []struct {
		name string
		err  error
		want string // "" means no text at all
	}{
		{"plain", errors.New(marker), ""},
		{"untyped stream", errors.New("stream: unexpected reply " + marker), ""},
		{"join http and marker", errors.Join(http500, errors.New(marker)), "HTTP 500 Internal Server Error"},
		{"path error non-errno", &fs.PathError{Op: "open", Path: "/x", Err: errors.New(marker)}, ""},
		{"path error errno", &fs.PathError{Op: "open", Path: "/tmp/p", Err: syscall.EACCES}, "open /tmp/p: permission denied"},
		{"exhaustion one http cause", provider.NewChainExhaustedError([]error{http500}), "HTTP 500 Internal Server Error"},
		{"exhaustion one untyped cause", provider.NewChainExhaustedError([]error{errors.New(marker)}), ""},
		{"exhaustion two causes", provider.NewChainExhaustedError([]error{http500, errors.New(marker)}), ""},
		{"timeout", context.DeadlineExceeded, "timed out"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := safeCause(tc.err)
			if strings.Contains(got, marker) {
				t.Errorf("marker leaked: %q", got)
			}
			if got != tc.want {
				t.Errorf("safeCause = %q, want %q", got, tc.want)
			}
		})
	}
}
