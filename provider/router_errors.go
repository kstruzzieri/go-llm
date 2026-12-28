// router_errors.go defines sentinel errors, error classification, and
// circuit-breaker state types used by the routing layer. These allow callers
// to distinguish infrastructure failures (network errors, 5xx, rate limiting)
// from client-side or application errors.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Sentinel errors
// ---------------------------------------------------------------------------

// ErrNoViableCandidate is returned when the router cannot find any
// provider/model that satisfies the request's capability requirements. When
// a chain route also had candidates refused for the request's token budget,
// the returned error wraps it with the refused models and their reasons, as
// a bounded list that counts the rest.
var ErrNoViableCandidate = errors.New("router: no viable candidate for request")

// ErrAllBreakersOpen is returned when every candidate provider has its
// circuit breaker in the open state. On a non-strict chain whose
// recommendation tail had candidates refused for the request's token budget,
// the returned error wraps it with the refused models and their reasons, as
// a bounded list that counts the rest.
var ErrAllBreakersOpen = errors.New("router: all circuit breakers are open")

// ErrBudgetAdaptationRequired is returned when the request's token budget
// exceeds what any available model can handle and needs to be adapted.
var ErrBudgetAdaptationRequired = errors.New("router: budget adaptation required")

// ErrBudgetExceeded is returned when a request would exceed the configured
// token budget and cannot be routed. The returned error wraps it with the
// refused models and their reasons, such as a missing context window, as a
// bounded list that counts the rest.
var ErrBudgetExceeded = errors.New("router: budget exceeded")

// Bounds on the budget-refusal detail withBudgetRefusals appends (#890).
const (
	// maxOtherRefusals caps the refusals named from outside a configured
	// chain (global scoring or the recommendation tail), which can be every
	// model a large gateway lists.
	maxOtherRefusals = 5
	// maxRefusalKeyRunes caps one displayed model key.
	maxRefusalKeyRunes = 128
	// maxRefusalDetailBytes bounds the whole appended detail, suffixes
	// included, so a long chain or a large gateway cannot grow the error
	// without limit. It is half of Golem's 8 KiB display cap; lookup
	// diagnostics that can precede the detail are not bounded by it.
	maxRefusalDetailBytes = 4096
)

// refusalKey renders a model key as one printable ASCII token. Model IDs can
// come from a provider's listing, so an escape sequence, line break or
// combining-mark flood must not reach a terminal; a cut key is a display
// abbreviation, not an identifier.
func refusalKey(k ModelKey) string {
	s := k.String()
	if utf8.RuneCountInString(s) > maxRefusalKeyRunes {
		s = string([]rune(s)[:maxRefusalKeyRunes]) + "..."
	}
	return strconv.QuoteToASCII(s)
}

// withBudgetRefusals wraps err, the error a routing path already chose, with
// why each budget-refused candidate was refused: `"provider/model": reason`
// entries joined by "; ". Chain refusals come first in the order collected;
// other refusals follow sorted by key, at most maxOtherRefusals of them. A key
// is named once. Entries stop before the detail would pass
// maxRefusalDetailBytes, and the rest are counted. blocked holds the keys a
// circuit breaker kept out; those not also refused are counted last. With no
// refusal err is returned unchanged, so a breaker-only failure stays bare.
func withBudgetRefusals(err error, chain, other []scoredCandidate, blocked map[ModelKey]bool) error {
	refused := make(map[ModelKey]bool, len(chain)+len(other))
	dedup := func(in []scoredCandidate) []scoredCandidate {
		var out []scoredCandidate
		for _, sc := range in {
			if !refused[sc.profile.Key] {
				refused[sc.profile.Key] = true
				out = append(out, sc)
			}
		}
		return out
	}
	chain, other = dedup(chain), dedup(other)
	total := len(chain) + len(other)
	if total == 0 {
		return err
	}
	sort.SliceStable(other, func(i, j int) bool {
		a, b := other[i].profile.Key, other[j].profile.Key
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})
	listed := make([]scoredCandidate, 0, len(chain)+maxOtherRefusals)
	listed = append(listed, chain...)
	listed = append(listed, other[:min(len(other), maxOtherRefusals)]...)

	breakers := 0
	for k := range blocked {
		if !refused[k] {
			breakers++
		}
	}
	omittedSuffix := func(n int) string { return fmt.Sprintf("and %d more refused for budget", n) }
	breakerSuffix := fmt.Sprintf("and %d more blocked by a circuit breaker", breakers)
	// suffixRoom is what the detail still needs after an entry when
	// remaining refusals stay unlisted: an omission count only if any do.
	// Checking it before each entry keeps the final suffixes within bound.
	suffixRoom := func(remaining int) int {
		n := 0
		if remaining > 0 {
			n += 2 + len(omittedSuffix(remaining))
		}
		if breakers > 0 {
			n += 2 + len(breakerSuffix)
		}
		return n
	}

	parts := make([]string, 0, len(listed)+2)
	size := 0
	for _, sc := range listed {
		entry := refusalKey(sc.profile.Key) + ": " + sc.budget.Reason
		grow := len(entry)
		if len(parts) > 0 {
			grow += 2
		}
		if size+grow+suffixRoom(total-len(parts)-1) > maxRefusalDetailBytes {
			break
		}
		parts = append(parts, entry)
		size += grow
	}
	if omitted := total - len(parts); omitted > 0 {
		parts = append(parts, omittedSuffix(omitted))
	}
	if breakers > 0 {
		parts = append(parts, breakerSuffix)
	}
	return fmt.Errorf("%w: %s", err, strings.Join(parts, "; "))
}

// ErrRouterClosed is returned when Route is called on a shut-down router.
var ErrRouterClosed = errors.New("router: router is closed")

// ErrProviderMismatch is returned when a RoutingRequest sets both a
// provider-qualified Model (e.g. "ollama-a/qwen3:8b") and a Provider field
// ("ollama-b") that disagree. This is a caller-side invariant violation and
// is detected inside Router.Route before any candidate resolution to prevent
// silently routing to the wrong provider instance.
var ErrProviderMismatch = errors.New("router: provider mismatch between qualified model and Provider field")

// ErrContentDenied is returned when a request body carries a configured
// credential and so was not sent. It is a local policy refusal, not an
// infrastructure failure: IsInfrastructureError reports false for it, so the
// router neither falls back to another candidate nor counts it against a
// circuit breaker. Its attempt is attributed as AttemptStatusUnknown, so
// routing feedback records no failure or latency against the model.
var ErrContentDenied = errors.New("provider: request content denied: configured credential")

// ErrCredentialsRejected is matched via errors.Is by CredentialsRejectedError
// when a provider backend rejects the request's credentials (HTTP 401 or 403).
var ErrCredentialsRejected = errors.New("provider: credentials rejected")

// ErrSelfReviewRefused is matched via errors.Is by SelfReviewRefusedError when
// RoutingRequest.SelfReviewPolicy is SelfReviewRefuse and normal candidate
// selection (or an execution-time fallback) lands on an authoring model (#847).
var ErrSelfReviewRefused = errors.New("router: self-review refused")

// SelfReviewRefusedError describes why a review route was refused under
// SelfReviewRefuse (#847). Its message uses sanitized model keys and bounded
// error classes and never includes raw provider error bodies.
type SelfReviewRefusedError struct {
	Candidate     ModelIdentity
	Author        ModelIdentity
	UseCase       string
	Chain         []string
	Model         string
	AfterFallback bool
	PrimaryClass  ErrorClass
}

// Unwrap exposes ErrSelfReviewRefused for errors.Is checks.
func (e *SelfReviewRefusedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return ErrSelfReviewRefused
}

// Error implements the error interface with bounded, sanitized identifiers.
func (e *SelfReviewRefusedError) Error() string {
	if e == nil {
		return ErrSelfReviewRefused.Error()
	}
	cand := formatRefusalIdentity(e.Candidate)
	auth := formatRefusalIdentity(e.Author)
	var b strings.Builder
	if e.AfterFallback {
		b.WriteString("router: self-review refused after fallback")
		if e.PrimaryClass != "" {
			fmt.Fprintf(&b, " (primary error: %s)", e.PrimaryClass)
		}
		fmt.Fprintf(&b, ": fallback %s matches authoring model %s", cand, auth)
	} else {
		fmt.Fprintf(&b, "router: self-review refused: candidate %s matches authoring model %s", cand, auth)
	}
	if e.UseCase != "" {
		b.WriteString(", use_case=")
		b.WriteString(strconv.QuoteToASCII(e.UseCase))
	}
	if e.Model != "" {
		b.WriteString(", model=")
		b.WriteString(strconv.QuoteToASCII(e.Model))
	}
	if len(e.Chain) > 0 {
		const maxChainShown = 3
		shown := min(len(e.Chain), maxChainShown)
		parts := make([]string, 0, shown+1)
		for _, sel := range e.Chain[:shown] {
			parts = append(parts, strconv.QuoteToASCII(sel))
		}
		if len(e.Chain) > shown {
			parts = append(parts, fmt.Sprintf("+%d more", len(e.Chain)-shown))
		}
		fmt.Fprintf(&b, ", chain=[%s]", strings.Join(parts, ", "))
	}
	return b.String()
}

func formatRefusalIdentity(id ModelIdentity) string {
	if id.Key.Provider != "" || id.Key.Model != "" {
		return refusalKey(id.Key)
	}
	if id.Model != "" {
		return strconv.QuoteToASCII(id.Model)
	}
	return `""`
}

// ---------------------------------------------------------------------------
// BreakerState
// ---------------------------------------------------------------------------

// BreakerState represents the current state of a circuit breaker.
type BreakerState int

const (
	// BreakerClosed means the circuit is healthy and requests flow normally.
	BreakerClosed BreakerState = iota
	// BreakerOpen means the circuit has tripped and requests are rejected.
	BreakerOpen
	// BreakerHalfOpen means the circuit is testing whether the backend has recovered.
	BreakerHalfOpen
)

// String returns the human-readable name of the breaker state.
func (s BreakerState) String() string {
	switch s {
	case BreakerClosed:
		return "closed"
	case BreakerOpen:
		return "open"
	case BreakerHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

// ---------------------------------------------------------------------------
// BreakerInfo
// ---------------------------------------------------------------------------

// BreakerInfo holds the current status of a circuit breaker for a particular
// provider or model endpoint.
type BreakerInfo struct {
	// State is the current circuit breaker state.
	State BreakerState
	// Failures is the count of consecutive failures.
	Failures int
	// LastFailure is the timestamp of the most recent failure.
	LastFailure time.Time
	// LastError is the most recent error that triggered a failure count.
	LastError error
	// RecoverAt is the earliest time the breaker will transition to half-open.
	RecoverAt time.Time
}

// ---------------------------------------------------------------------------
// HTTPStatusError
// ---------------------------------------------------------------------------

// HTTPStatusError represents an HTTP-level error from a provider backend.
// It carries the status code and status text so callers can classify the
// failure (e.g. distinguishing 429 rate limiting from 500 server errors).
type HTTPStatusError struct {
	// StatusCode is the HTTP status code (e.g. 500, 429).
	StatusCode int
	// Status is the HTTP status text (e.g. "500 Internal Server Error").
	Status string
}

// Error implements the error interface.
func (e *HTTPStatusError) Error() string {
	if e.Status != "" {
		return e.Status
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// HTTPStatusCode exposes the status code through the shared status-code error
// contract used by routing classification. Built-in provider clients can
// implement the same method without importing this package.
func (e *HTTPStatusError) HTTPStatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

type httpStatusCodeError interface {
	HTTPStatusCode() int
}

func httpStatusCode(err error) (int, bool) {
	var statusErr httpStatusCodeError
	if errors.As(err, &statusErr) {
		return statusErr.HTTPStatusCode(), true
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// CredentialsRejectedError
// ---------------------------------------------------------------------------

// CredentialsRejectedError is returned by the router when a candidate provider
// rejects the request's credentials with HTTP 401 or 403 (#709). Provider is
// the configured provider name (the key in models.json's providers map), never
// text returned by the server. Error formats only Provider and StatusCode and
// never includes response body, status text, headers, or key material; Unwrap
// preserves the underlying error so existing errors.As callers keep working.
type CredentialsRejectedError struct {
	// Provider is the configured provider name from models.json.
	Provider string
	// StatusCode is the HTTP status code returned by the provider (401 or 403).
	StatusCode int
	// Err preserves the underlying error for errors.As. It can include
	// server-supplied text and must stay out of serialized diagnostics.
	Err error `json:"-"`
}

// Error implements the error interface using only the configured provider name
// and numeric status code.
func (e *CredentialsRejectedError) Error() string {
	if e == nil {
		return ErrCredentialsRejected.Error()
	}
	if e.Provider == "" {
		return fmt.Sprintf("provider rejected credentials (HTTP %d)", e.StatusCode)
	}
	return fmt.Sprintf("provider %s rejected credentials (HTTP %d)", strconv.QuoteToASCII(e.Provider), e.StatusCode)
}

// Unwrap returns the underlying error so callers using errors.As for
// HTTPStatusError or adapter-specific status errors continue to match.
func (e *CredentialsRejectedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is allows errors.Is(err, ErrCredentialsRejected) to match any
// CredentialsRejectedError.
func (e *CredentialsRejectedError) Is(target error) bool {
	return target == ErrCredentialsRejected
}

// HTTPStatusCode exposes the numeric HTTP status code through the shared
// status-code error contract.
func (e *CredentialsRejectedError) HTTPStatusCode() int {
	if e == nil {
		return 0
	}
	return e.StatusCode
}

// wrapCredentialsRejected wraps an HTTP 401/403 candidate error in a
// CredentialsRejectedError naming providerName. Non-401/403 errors and errors
// already carrying a CredentialsRejectedError are returned unchanged.
func wrapCredentialsRejected(providerName string, err error) error {
	if err == nil {
		return nil
	}
	var existing *CredentialsRejectedError
	if errors.As(err, &existing) {
		return err
	}
	code, ok := httpStatusCode(err)
	if !ok || (code != 401 && code != 403) {
		return err
	}
	return &CredentialsRejectedError{
		Provider:   providerName,
		StatusCode: code,
		Err:        err,
	}
}

// ---------------------------------------------------------------------------
// Infrastructure error classification
// ---------------------------------------------------------------------------

// IsInfrastructureError reports whether err represents a transient
// infrastructure failure that warrants retry or circuit-breaker action.
//
// Infrastructure errors include:
//   - Network errors (net.OpError, net.DNSError)
//   - HTTP 5xx server errors
//   - HTTP 429 rate limiting
//
// The following are NOT infrastructure errors:
//   - nil
//   - context.Canceled and context.DeadlineExceeded (caller-initiated)
//   - HTTP 4xx client errors (except 429)
//   - Generic/unknown errors
func IsInfrastructureError(err error) bool {
	if err == nil {
		return false
	}

	// Context cancellation and deadline are caller-initiated, not infrastructure.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	// Network-level errors are always infrastructure failures.
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	// HTTP status errors: 5xx and 429 are infrastructure, other 4xx are not.
	// Provider-specific wrappers expose their status through HTTPStatusCode.
	if statusCode, ok := httpStatusCode(err); ok {
		if statusCode >= 500 {
			return true
		}
		if statusCode == 429 {
			return true
		}
		return false
	}

	return false
}
