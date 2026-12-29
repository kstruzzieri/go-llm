package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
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
		{"openaicompat stream missing usage", fmt.Errorf("%s: %w", marker, openaicompat.ErrStreamMissingUsage), "the server's reply stream ended before its usage report"},
		{"openaicompat stream incomplete", fmt.Errorf("%s: %w", marker, openaicompat.ErrStreamIncomplete), "the server's reply stream ended early"},
		{"openaicompat no choices", fmt.Errorf("%s: %w", marker, openaicompat.ErrNoChoices), "the server's reply carried no choices"},
		{"openaicompat decode", fmt.Errorf("%w: %s", openaicompat.ErrDecodeResponse, marker), "the server sent a malformed response"},
		{"openaicompat decode timeout keeps timed out", fmt.Errorf("%w: %w", openaicompat.ErrDecodeResponse, context.DeadlineExceeded), "timed out"},
		{"ollama chunk decode", fmt.Errorf("%w: %s", ollama.ErrStreamChunkDecode, marker), "the server sent a malformed stream chunk"},
		{"ollama no embeddings", fmt.Errorf("%s: %w", marker, ollama.ErrNoEmbeddings), "the server's reply carried no embeddings"},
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

func TestSafeCauseAndDataPathCauseScreenCredentials(t *testing.T) {
	secret := secretTestValue()
	longDir := "/" + strings.Repeat("d", 120)
	tests := []struct {
		name         string
		path         string
		wantSafe     string
		wantDataPath string
	}{
		{
			name:         "short credential folder",
			path:         "/home/" + secret + "/golem/metadata.json",
			wantSafe:     "open /home/[REDACTED_SECRET]/golem/metadata.json: permission denied",
			wantDataPath: "open /home/[REDACTED_SECRET]/golem/metadata.json: permission denied",
		},
		{
			name:         "tab-glued credential folder",
			path:         "/home/a\t" + secret + "/golem/metadata.json",
			wantSafe:     `open /home/a\t[REDACTED_SECRET]/golem/metadata.json: permission denied`,
			wantDataPath: `open /home/a\t[REDACTED_SECRET]/golem/metadata.json: permission denied`,
		},
		{
			name:         "long credential folder",
			path:         "/" + secret + longDir + "/metadata.json",
			wantSafe:     "open /[REDACTED_SECRET]" + longDir + "/metadata.json: permission denied",
			wantDataPath: "open " + filepath.FromSlash("…/metadata.json") + ": permission denied",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := &fs.PathError{Op: "open", Path: tc.path, Err: syscall.EACCES}
			gotSafe := safeCause(err)
			if strings.Contains(gotSafe, secret[3:]) {
				t.Errorf("safeCause leaked secret: %q", gotSafe)
			}
			if gotSafe != tc.wantSafe {
				t.Errorf("safeCause = %q, want %q", gotSafe, tc.wantSafe)
			}
			gotData := dataPathCause(err)
			if strings.Contains(gotData, secret[3:]) {
				t.Errorf("dataPathCause leaked secret: %q", gotData)
			}
			if gotData != tc.wantDataPath {
				t.Errorf("dataPathCause = %q, want %q", gotData, tc.wantDataPath)
			}
		})
	}
}
