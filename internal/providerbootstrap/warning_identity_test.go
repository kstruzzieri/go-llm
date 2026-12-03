package providerbootstrap

import (
	"errors"
	"testing"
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
