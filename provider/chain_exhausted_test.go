package provider

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// Literals below were printed by the pre-change fmt.Errorf("%w: %s", ...) code.
const (
	wantTwoCauses = "router: no viable candidate for request: chain entry \"p/m\": context deadline exceeded\n500 Internal Server Error"
	wantNilCause  = "router: no viable candidate for request: %!s(<nil>)"
)

func exhaustionFixture() (status *HTTPStatusError, causes []error, timeout error) {
	timeout = fmt.Errorf("chain entry %q: %w", "p/m", context.DeadlineExceeded)
	status = &HTTPStatusError{StatusCode: 500, Status: "500 Internal Server Error"}
	return status, []error{timeout, status}, timeout
}

func TestChainExhaustionBytesAndTypes(t *testing.T) {
	_, causes, timeout := exhaustionFixture()
	r := &Router{}
	err := r.classifyChainExhaustion(false, 0, 0, causes)
	if err.Error() != wantTwoCauses {
		t.Errorf("Error() = %q, want %q", err.Error(), wantTwoCauses)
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
	got := ce.Causes()
	if len(got) != 2 || got[0] != timeout {
		t.Fatalf("causes = %v", got)
	}
	if !errors.As(got[1], &hs) || hs.HTTPStatusCode() != 500 {
		t.Error("httpStatuser not reachable through Causes()")
	}
	if nilErr := r.classifyChainExhaustion(false, 0, 0, []error{nil}); nilErr.Error() != wantNilCause {
		t.Errorf("nil edge %q, want %q", nilErr.Error(), wantNilCause)
	}
	if got := r.classifyChainExhaustion(false, 0, 0, nil); got != ErrNoViableCandidate {
		t.Errorf("no lookups = %v", got)
	}
}

func TestJoinNoViableCandidateIsChainExhaustedError(t *testing.T) {
	_, diags, _ := exhaustionFixture()
	err := joinNoViableCandidate(diags)
	if err.Error() != wantTwoCauses {
		t.Errorf("Error() = %q, want %q", err.Error(), wantTwoCauses)
	}
	if !errors.Is(err, ErrNoViableCandidate) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Is: NoViable=%v Deadline=%v, want true, false", errors.Is(err, ErrNoViableCandidate), errors.Is(err, context.DeadlineExceeded))
	}
	var ce *ChainExhaustedError
	if !errors.As(err, &ce) || len(ce.Causes()) != 2 {
		t.Errorf("errors.As to *ChainExhaustedError failed: %v", err)
	}
	if got := joinNoViableCandidate(nil); got != ErrNoViableCandidate {
		t.Errorf("no diags = %v, want ErrNoViableCandidate", got)
	}
}

func TestNewChainExhaustedErrorEmpty(t *testing.T) {
	if got := NewChainExhaustedError(nil); got != ErrNoViableCandidate {
		t.Errorf("nil causes = %v", got)
	}
	if got := NewChainExhaustedError([]error{}); got != ErrNoViableCandidate {
		t.Errorf("empty causes = %v", got)
	}
}
