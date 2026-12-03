package providerbootstrap

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
)

func TestProviderWarningTextAndUnwrap(t *testing.T) {
	inner := errors.New("boom")
	for _, op := range []string{"register", "refresh"} {
		var err error = &ProviderWarning{Provider: "p1", Op: op, Err: inner}
		var got *ProviderWarning
		if !errors.As(err, &got) || got.Provider != "p1" {
			t.Fatalf("%s: errors.As failed", op)
		}
		if want := "providerbootstrap: " + op + ` "p1": boom`; err.Error() != want {
			t.Errorf("Error() = %q, want %q", err.Error(), want)
		}
		if !errors.Is(err, inner) || errors.Unwrap(err) != inner {
			t.Errorf("%s: Unwrap does not reach Err", op)
		}
	}
}

// The register warning is unreachable through New: Materialize rejects an empty
// provider name and config keys are unique, so Registry.Register cannot fail
// there. Only the refresh emit site is pinned at producer level.
func TestNewEmitsRefreshProviderWarning(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"lc": {APIFormat: "openai-compat", BaseURL: "http://127.0.0.1:1"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Provider: "lc", Name: "m", Type: "dense", ContextWindow: 32_768},
		},
	}
	b, err := New(context.Background(), Options{Config: cfg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = b.Close() }()
	if len(b.Warnings) != 1 {
		t.Fatalf("warnings = %v, want exactly one", b.Warnings)
	}
	var pw *ProviderWarning
	if !errors.As(b.Warnings[0], &pw) || pw.Op != "refresh" || pw.Provider != "lc" {
		t.Fatalf("warning %T %q is not a refresh *ProviderWarning for lc", b.Warnings[0], b.Warnings[0])
	}
	if !strings.HasPrefix(pw.Error(), `providerbootstrap: refresh "lc": `) {
		t.Errorf("text = %q", pw.Error())
	}
}
