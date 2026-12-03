package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestChainExhaustionBytesAndTypes(t *testing.T) {
	timeout := fmt.Errorf("chain entry %q: %w", "p/m", context.DeadlineExceeded)
	status := &HTTPStatusError{StatusCode: 500, Status: "500 Internal Server Error"}
	r := &Router{}
	lookups := []error{timeout, status}
	err := r.classifyChainExhaustion(false, 0, 0, lookups)
	want := fmt.Errorf("%w: %s", ErrNoViableCandidate, errors.Join(lookups...)).Error()
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if !errors.Is(err, ErrNoViableCandidate) {
		t.Error("not ErrNoViableCandidate")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Error("a timeout cause must stay unreachable through errors.Is")
	}
	var hs interface{ HTTPStatusCode() int }
	if errors.As(err, &hs) {
		t.Error("causes must stay unreachable through errors.As on the chain")
	}
	// Still reachable after withBudgetRefusals wraps it.
	wrapped := withBudgetRefusals(err, []scoredCandidate{{profile: &ModelProfile{Key: ModelKey{Provider: "p", Model: "m"}}, budget: BudgetResult{Decision: BudgetReject, Reason: "r"}}}, nil, nil)
	var ce *ChainExhaustedError
	if wrapped == err || !errors.As(wrapped, &ce) {
		t.Fatalf("wrapped = %v, errors.As to *ChainExhaustedError failed", wrapped)
	}
	causes := ce.Causes()
	if len(causes) != 2 || causes[0] != timeout {
		t.Fatalf("causes = %v", causes)
	}
	if !errors.As(causes[1], &hs) || hs.HTTPStatusCode() != 500 {
		t.Error("httpStatuser not reachable through Causes()")
	}
	// The all-nil edge keeps today's bytes.
	nilErr := r.classifyChainExhaustion(false, 0, 0, []error{nil})
	if w := fmt.Errorf("%w: %s", ErrNoViableCandidate, errors.Join([]error{nil}...)).Error(); nilErr.Error() != w {
		t.Errorf("nil edge %q, want %q", nilErr.Error(), w)
	}
	if got := r.classifyChainExhaustion(false, 0, 0, nil); got != ErrNoViableCandidate {
		t.Errorf("no lookups = %v", got)
	}
}
