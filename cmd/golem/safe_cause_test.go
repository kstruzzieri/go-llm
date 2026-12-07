package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestSafeCauseWithholdsUntypedText(t *testing.T) {
	const marker = "BODY-MARKER"
	http500 := &provider.HTTPStatusError{StatusCode: 500, Status: "500 Internal Server Error"}
	// A local SQLite URI typo (-feedback-db 'file:///tmp/%zz') is a
	// *url.Error from url.Parse: never the network's "no response".
	_, uriTypo := sqlitedsn.ResolveTarget("file:///tmp/%zz", sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite})
	if uriTypo == nil {
		t.Fatal("sqlitedsn.ResolveTarget accepted a malformed URI")
	}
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
		{"path error wrapped errno", &fs.PathError{Op: "open", Path: marker, Err: fmt.Errorf("wrapped: %w", syscall.EACCES)}, ""},
		{"path error joined errno", &fs.PathError{Op: "open", Path: marker, Err: errors.Join(errors.New("other failure"), syscall.EACCES)}, ""},
		{"path error SQLite URI", &fs.PathError{Op: "stat", Path: "file:/tmp/x.db?cache=private&" + marker, Err: syscall.ENOENT}, ""},
		{"path error op cleaned", &fs.PathError{Op: "open\x1b[31m", Path: "/tmp/p", Err: syscall.EACCES}, `open\x1b[31m /tmp/p: permission denied`},
		{"exhaustion one http cause", provider.NewChainExhaustedError([]error{http500}), "HTTP 500 Internal Server Error"},
		{"exhaustion one untyped cause", provider.NewChainExhaustedError([]error{errors.New(marker)}), ""},
		{"exhaustion two causes", provider.NewChainExhaustedError([]error{http500, errors.New(marker)}), ""},
		{"timeout", context.DeadlineExceeded, "timed out"},
		{"local URI typo", uriTypo, ""},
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
