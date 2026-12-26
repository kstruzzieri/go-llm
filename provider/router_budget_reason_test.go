package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// The tests in this file pin the detail #890 appends to routing exhaustion
// errors: each model refused for the request's token budget is named with its
// reason, the sentinel the path already returned is kept, and provider-listed
// names render as one printable ASCII token each.

const noWindowReason = "model has no context window configured"

// refusalProfile is a complete replacement profile: seedChainProfile replaces
// the whole cached profile, so every field the gates read is set here.
func refusalProfile(provider, model string, window int, quality Tier) *ModelProfile {
	return &ModelProfile{
		Key:           ModelKey{Provider: provider, Model: model},
		Caps:          CapChat,
		Quality:       quality,
		Speed:         TierGood,
		ContextWindow: window,
	}
}

// newRefusalRouter lists every profile with its provider (a profile passed
// twice is listed twice, like a duplicate listing row) and seeds it.
func newRefusalRouter(t *testing.T, opts []RouterOption, profiles ...*ModelProfile) *Router {
	t.Helper()
	keys := make([]ModelKey, len(profiles))
	for i, p := range profiles {
		keys[i] = p.Key
	}
	mr, pr := newChainTestRegistry(t, keys...)
	for _, p := range profiles {
		seedChainProfile(t, mr, p)
	}
	r := NewRouter(mr, pr, opts...)
	cleanupRouter(t, r)
	return r
}

func tripProviderBreaker(t *testing.T, r *Router, providerName string) {
	t.Helper()
	infraErr := &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"}
	cb := r.getOrCreateBreaker(providerName)
	for range 3 {
		cb.RecordFailure(infraErr)
	}
	if cb.State() != BreakerOpen {
		t.Fatalf("breaker %q state = %v, want open", providerName, cb.State())
	}
}

// refusalRequest is about 10,000 input tokens: far past a 4096 window's 2048
// budget once the chat use case reserves 2048 for output.
func refusalRequest(chain []string, strict bool) RoutingRequest {
	return RoutingRequest{
		UseCase:        "chat",
		RequiredCaps:   CapChat,
		PreferredChain: chain,
		StrictChain:    strict,
		Messages:       []ChatMessage{{Role: "user", Content: strings.Repeat("x ", 20_000)}},
	}
}

func refusalEntry(key, reason string) string {
	return strconv.QuoteToASCII(key) + ": " + reason
}

func routeRefusalErr(t *testing.T, r *Router, req RoutingRequest, want error) string {
	t.Helper()
	plan, err := r.Route(context.Background(), req)
	if plan != nil {
		t.Fatalf("Route returned a plan for %s; want a %v failure", plan.Profile.Key, want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("Route error = %v, want errors.Is %v", err, want)
	}
	return err.Error()
}

func assertOnce(t *testing.T, msg, sub string) {
	t.Helper()
	if n := strings.Count(msg, sub); n != 1 {
		t.Errorf("%q appears %d times in:\n%s", sub, n, msg)
	}
}

func assertBefore(t *testing.T, msg, first, second string) {
	t.Helper()
	i, j := strings.Index(msg, first), strings.Index(msg, second)
	if i < 0 || j < 0 || i > j {
		t.Errorf("want %q before %q in:\n%s", first, second, msg)
	}
}

func TestRoute_BudgetRefusals_Global(t *testing.T) {
	nowin := refusalProfile("test", "nowin", 0, TierGood)
	// The lexically later key scores higher, so Recommend yields it first:
	// only the formatter's sort can put nowin ahead of it.
	small := refusalProfile("test", "small", 4096, TierBest)
	r := newRefusalRouter(t, nil, nowin, nowin, small)

	msg := routeRefusalErr(t, r, refusalRequest(nil, false), ErrBudgetExceeded)
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
	assertOnce(t, msg, `"test/small": input `)
	assertBefore(t, msg, `"test/nowin": `, `"test/small": `)
	if !strings.Contains(msg, "far exceeds 2048 budget") {
		t.Errorf("small model's reason lacks its 2048-token budget:\n%s", msg)
	}
	if strings.Contains(msg, "more refused for budget") {
		t.Errorf("a duplicate listing row was counted as omitted:\n%s", msg)
	}
}

func TestRoute_BudgetRefusals_StrictChain(t *testing.T) {
	r := newRefusalRouter(t, nil,
		refusalProfile("test", "nowin", 0, TierGood),
		refusalProfile("test", "small", 4096, TierGood),
	)
	msg := routeRefusalErr(t, r, refusalRequest([]string{"test/small", "test/nowin"}, true), ErrBudgetExceeded)
	assertOnce(t, msg, `"test/small": input `)
	if !strings.Contains(msg, "far exceeds 2048 budget") {
		t.Errorf("small model's reason lacks its 2048-token budget:\n%s", msg)
	}
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
	assertBefore(t, msg, `"test/small": `, `"test/nowin": `)
}

func TestRoute_BudgetRefusals_ChainAndTail(t *testing.T) {
	// The configured key sorts after the tail key: chain entries come first
	// anyway.
	r := newRefusalRouter(t, nil,
		refusalProfile("test", "zz-nowin", 0, TierGood),
		refusalProfile("test", "small", 4096, TierGood),
	)
	msg := routeRefusalErr(t, r, refusalRequest([]string{"test/zz-nowin"}, false), ErrBudgetExceeded)
	assertOnce(t, msg, refusalEntry("test/zz-nowin", noWindowReason))
	assertOnce(t, msg, `"test/small": input `)
	if !strings.Contains(msg, "far exceeds 2048 budget") {
		t.Errorf("small model's reason lacks its 2048-token budget:\n%s", msg)
	}
	assertBefore(t, msg, `"test/zz-nowin": `, `"test/small": `)
}

// TestRoute_BudgetRefusals_DistinguishesMissingWindowFromOversizedPrompt pins
// that a missing context_window and a prompt exceeding a known window produce
// distinct error messages on both the global and chain paths (with multiple
// rejected candidates so per-model reasons appear), while both still match
// errors.Is(err, ErrBudgetExceeded) (#890).
func TestRoute_BudgetRefusals_DistinguishesMissingWindowFromOversizedPrompt(t *testing.T) {
	smallPrompt := []ChatMessage{{Role: "user", Content: "hi"}}
	largePrompt := []ChatMessage{{Role: "user", Content: strings.Repeat("x ", 20_000)}}

	for _, tc := range []struct {
		name         string
		missingChain []string
		knownChain   []string
		strict       bool
	}{
		{"global", nil, nil, false},
		{"strict chain", []string{"test/nowin-a", "test/nowin-b"}, []string{"test/small-a", "test/small-b"}, true},
		{"non-strict chain", []string{"test/nowin-a"}, []string{"test/small-a"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missingRouter := newRefusalRouter(t, nil,
				refusalProfile("test", "nowin-a", 0, TierGood),
				refusalProfile("test", "nowin-b", 0, TierGood),
			)
			knownRouter := newRefusalRouter(t, nil,
				refusalProfile("test", "small-a", 4096, TierGood),
				refusalProfile("test", "small-b", 4096, TierGood),
			)

			missingMsg := routeRefusalErr(t, missingRouter, RoutingRequest{
				UseCase:        "chat",
				RequiredCaps:   CapChat,
				PreferredChain: tc.missingChain,
				StrictChain:    tc.strict,
				Messages:       smallPrompt,
			}, ErrBudgetExceeded)

			oversizedMsg := routeRefusalErr(t, knownRouter, RoutingRequest{
				UseCase:        "chat",
				RequiredCaps:   CapChat,
				PreferredChain: tc.knownChain,
				StrictChain:    tc.strict,
				Messages:       largePrompt,
			}, ErrBudgetExceeded)

			if missingMsg == oversizedMsg {
				t.Fatalf("missing-window and oversized-prompt produced identical error:\n%s", missingMsg)
			}
			for _, k := range []string{"test/nowin-a", "test/nowin-b"} {
				assertOnce(t, missingMsg, refusalEntry(k, noWindowReason))
			}
			if strings.Contains(missingMsg, "far exceeds") {
				t.Errorf("missing-window error mentions prompt overflow:\n%s", missingMsg)
			}
			for _, k := range []string{"test/small-a", "test/small-b"} {
				assertOnce(t, oversizedMsg, strconv.QuoteToASCII(k)+": input ")
			}
			if strings.Count(oversizedMsg, "far exceeds 2048 budget") != 2 {
				t.Errorf("oversized-prompt error lacks per-model 2048 budget detail:\n%s", oversizedMsg)
			}
			if strings.Contains(oversizedMsg, noWindowReason) {
				t.Errorf("oversized-prompt error mentions missing window:\n%s", oversizedMsg)
			}
		})
	}
}

func mixedBreakerRouter(t *testing.T) *Router {
	t.Helper()
	r := newRefusalRouter(t, nil,
		refusalProfile("down", "a", 262_144, TierGood),
		refusalProfile("down", "b", 262_144, TierGood),
		refusalProfile("test", "nowin", 0, TierGood),
	)
	tripProviderBreaker(t, r, "down")
	return r
}

func assertMixedBreakerDetail(t *testing.T, msg string) {
	t.Helper()
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
	if !strings.HasSuffix(msg, "; and 2 more blocked by a circuit breaker") {
		t.Errorf("want the two blocked models counted once each:\n%s", msg)
	}
	if strings.Contains(msg, `"down/`) {
		t.Errorf("a blocked model is listed as a budget refusal:\n%s", msg)
	}
}

func TestRoute_BudgetRefusals_MixedBreaker_StrictChain(t *testing.T) {
	r := mixedBreakerRouter(t)
	req := refusalRequest([]string{"down/a", "down/b", "test/nowin"}, true)
	// The chain path classifies budget plus breaker as no viable candidate;
	// #890 keeps that and only adds the detail.
	assertMixedBreakerDetail(t, routeRefusalErr(t, r, req, ErrNoViableCandidate))
}

func TestRoute_BudgetRefusals_MixedBreaker_Global(t *testing.T) {
	r := mixedBreakerRouter(t)
	assertMixedBreakerDetail(t, routeRefusalErr(t, r, refusalRequest(nil, false), ErrBudgetExceeded))
}

func TestRoute_BudgetRefusals_ConfiguredBlockedTailRefused(t *testing.T) {
	r := newRefusalRouter(t, nil,
		refusalProfile("down", "a", 262_144, TierGood),
		refusalProfile("test", "nowin", 0, TierGood),
	)
	tripProviderBreaker(t, r, "down")
	msg := routeRefusalErr(t, r, refusalRequest([]string{"down/a"}, false), ErrAllBreakersOpen)
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
	if !strings.HasSuffix(msg, "; and 1 more blocked by a circuit breaker") {
		t.Errorf("want the blocked configured model counted:\n%s", msg)
	}
}

func TestRoute_BudgetRefusals_ConfiguredRefusedTailBlocked(t *testing.T) {
	r := newRefusalRouter(t, nil,
		refusalProfile("test", "nowin", 0, TierGood),
		refusalProfile("down", "a", 262_144, TierGood),
	)
	tripProviderBreaker(t, r, "down")
	msg := routeRefusalErr(t, r, refusalRequest([]string{"test/nowin"}, false), ErrBudgetExceeded)
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
	if !strings.HasSuffix(msg, "; and 1 more blocked by a circuit breaker") {
		t.Errorf("want the blocked tail model counted:\n%s", msg)
	}
}

func TestRoute_BudgetRefusals_TailOnlyAfterLookupFailure(t *testing.T) {
	r := newRefusalRouter(t, nil, refusalProfile("test", "nowin", 0, TierGood))
	msg := routeRefusalErr(t, r, refusalRequest([]string{"missing/none"}, false), ErrNoViableCandidate)
	if !strings.Contains(msg, `chain entry "missing/none"`) {
		t.Errorf("the lookup diagnostic is gone:\n%s", msg)
	}
	assertOnce(t, msg, refusalEntry("test/nowin", noWindowReason))
}

func TestRoute_BudgetRefusals_KeysRenderInert(t *testing.T) {
	flood := "flood" + strings.Repeat("́", 500)
	models := []string{"bad\x1b[2J\nmodel", "x/y", flood, "a\",b"}
	var profiles []*ModelProfile
	var chain []string
	for _, m := range models {
		profiles = append(profiles, refusalProfile("test", m, 0, TierGood))
		chain = append(chain, "test/"+m)
	}
	r := newRefusalRouter(t, nil, profiles...)
	msg := routeRefusalErr(t, r, refusalRequest(chain, true), ErrBudgetExceeded)

	for i := 0; i < len(msg); i++ {
		if msg[i] < 0x20 || msg[i] > 0x7e {
			t.Fatalf("byte %#x at %d is not printable ASCII:\n%q", msg[i], i, msg)
		}
	}
	for _, want := range []string{
		strconv.QuoteToASCII("test/bad\x1b[2J\nmodel") + ": ",
		`"test/x/y": `,
		strconv.QuoteToASCII("test/a\",b") + ": ",
		strconv.QuoteToASCII(string([]rune("test/" + flood)[:128])+"...") + ": " + noWindowReason,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %s in:\n%s", want, msg)
		}
	}
}

func TestRoute_BudgetRefusals_Caps(t *testing.T) {
	var models []*ModelProfile
	for i := 1; i <= 7; i++ {
		models = append(models, refusalProfile("test", fmt.Sprintf("m%d", i), 0, TierGood))
	}
	entries := func(names ...string) string {
		parts := make([]string, len(names))
		for i, n := range names {
			parts[i] = refusalEntry("test/"+n, noWindowReason)
		}
		return strings.Join(parts, "; ")
	}

	t.Run("other refusals stop at five, after deduplication", func(t *testing.T) {
		// m1 is listed twice: 2 omitted, not 3.
		r := newRefusalRouter(t, nil, append([]*ModelProfile{models[0]}, models...)...)
		msg := routeRefusalErr(t, r, refusalRequest(nil, false), ErrBudgetExceeded)
		want := "router: budget exceeded: " + entries("m1", "m2", "m3", "m4", "m5") + "; and 2 more refused for budget"
		if msg != want {
			t.Errorf("error =\n%s\nwant\n%s", msg, want)
		}
	})

	t.Run("configured refusals are all named in chain order", func(t *testing.T) {
		r := newRefusalRouter(t, nil, models...)
		chain := []string{"test/m7", "test/m6", "test/m5", "test/m4", "test/m3", "test/m2", "test/m1"}
		msg := routeRefusalErr(t, r, refusalRequest(chain, true), ErrBudgetExceeded)
		want := "router: budget exceeded: " + entries("m7", "m6", "m5", "m4", "m3", "m2", "m1")
		if msg != want {
			t.Errorf("error =\n%s\nwant\n%s", msg, want)
		}
	})

	t.Run("the detail stays within its byte bound", func(t *testing.T) {
		var long []*ModelProfile
		var chain []string
		for i := range 8 {
			m := strconv.Itoa(i) + strings.Repeat("é", 128)
			long = append(long, refusalProfile("test", m, 0, TierGood))
			chain = append(chain, "test/"+m)
		}
		r := newRefusalRouter(t, nil, long...)
		msg := routeRefusalErr(t, r, refusalRequest(chain, true), ErrBudgetExceeded)
		detail, ok := strings.CutPrefix(msg, "router: budget exceeded: ")
		if !ok {
			t.Fatalf("no detail after the sentinel:\n%s", msg)
		}
		if len(detail) > 4096 {
			t.Errorf("detail is %d bytes, want at most 4096", len(detail))
		}
		var omitted int
		i := strings.LastIndex(detail, "; and ")
		if i < 0 {
			t.Fatalf("no omission count:\n%s", detail)
		}
		if _, err := fmt.Sscanf(detail[i:], "; and %d more refused for budget", &omitted); err != nil || omitted < 1 {
			t.Fatalf("want a trailing omission count, got %q (%v)", detail[i:], err)
		}
		if !strings.HasSuffix(detail, "more refused for budget") {
			t.Errorf("detail does not end with the omission count:\n%s", detail)
		}
		if got := strings.Count(detail, ": "+noWindowReason); got != 8-omitted {
			t.Errorf("%d complete entries, want %d (8 minus %d omitted)", got, 8-omitted, omitted)
		}
	})
}

// TestRoute_BreakersOnlyStayBare guards existing behavior: with no budget
// refusal nothing is appended, and the sentinel itself is returned.
func TestRoute_BreakersOnlyStayBare(t *testing.T) {
	r := newRefusalRouter(t, nil, refusalProfile("down", "a", 262_144, TierGood))
	tripProviderBreaker(t, r, "down")
	_, err := r.Route(context.Background(), refusalRequest([]string{"down/a"}, true))
	if err != ErrAllBreakersOpen { //nolint:errorlint // identity is the contract here
		t.Fatalf("Route error = %v, want the bare ErrAllBreakersOpen", err)
	}
}

// TestScoreRecommendTail_RejectedSnapshotDoesNotHideExecutableOne guards
// selection: collecting a refused tail snapshot for the error must not mark
// its key seen, or a lower-scoring executable snapshot of the same key is
// skipped and a route that succeeds today fails.
func TestScoreRecommendTail_RejectedSnapshotDoesNotHideExecutableOne(t *testing.T) {
	r := newRefusalRouter(t, []RouterOption{WithWeightOverrides(map[string]*WeightProfile{"chat": {Quality: 1}})},
		refusalProfile("test", "other", 262_144, TierGood))
	refused := refusalProfile("test", "dup", 0, TierBest)
	usable := refusalProfile("test", "dup", 262_144, TierBasic)
	profiles := []*ModelProfile{refused, usable}
	req := refusalRequest(nil, false)
	ctx := context.Background()
	snap := r.buildFeedbackSnapshot(ctx, profiles, req.UseCase)

	// Precondition: the refused snapshot scores first, so it is examined
	// before the usable one.
	if scored := r.scoreChainStep(ctx, profiles, req, snap); len(scored) != 2 || scored[0].profile != refused {
		t.Fatalf("precondition: want the refused snapshot scored first")
	}

	tail, _, _ := r.scoreRecommendTail(ctx, profiles, req, map[ModelKey]bool{}, snap)
	if len(tail) != 1 || tail[0].profile != usable {
		t.Fatalf("tail = %d candidates, want only the usable test/dup snapshot", len(tail))
	}
}

// TestRoute_BudgetRefusals_FullListNeedsNoSuffixRoom: 24 entries of 168
// bytes fill 4078 of the 4096-byte bound. Nothing is left to count, so no
// entry may be dropped to make room for an omission suffix.
func TestRoute_BudgetRefusals_FullListNeedsNoSuffixRoom(t *testing.T) {
	var profiles []*ModelProfile
	var chain, entries []string
	for i := range 24 {
		m := fmt.Sprintf("%02d", i) + strings.Repeat("m", 119) // "test/"+m is 126 bytes
		profiles = append(profiles, refusalProfile("test", m, 0, TierGood))
		chain = append(chain, "test/"+m)
		entries = append(entries, refusalEntry("test/"+m, noWindowReason))
	}
	detail := strings.Join(entries, "; ")
	if len(detail) != 4078 {
		t.Fatalf("fixture detail is %d bytes, want 4078", len(detail))
	}
	r := newRefusalRouter(t, nil, profiles...)
	msg := routeRefusalErr(t, r, refusalRequest(chain, true), ErrBudgetExceeded)
	if want := "router: budget exceeded: " + detail; msg != want {
		t.Errorf("error =\n%s\nwant all 24 entries and no omission count", msg)
	}
}

// TestRoute_BudgetRefusals_BlockedCountsDistinctModels guards the breaker
// count against counting listing rows: down/a is listed twice.
func TestRoute_BudgetRefusals_BlockedCountsDistinctModels(t *testing.T) {
	a := refusalProfile("down", "a", 262_144, TierGood)
	r := newRefusalRouter(t, nil, a, a,
		refusalProfile("down", "b", 262_144, TierGood),
		refusalProfile("test", "nowin", 0, TierGood),
	)
	tripProviderBreaker(t, r, "down")
	msg := routeRefusalErr(t, r, refusalRequest(nil, false), ErrBudgetExceeded)
	if !strings.HasSuffix(msg, "; and 2 more blocked by a circuit breaker") {
		t.Errorf("want two distinct blocked models:\n%s", msg)
	}
}

// TestWithBudgetRefusals_BlockedKeyAlreadyRefusedCountsOnce: a key both
// refused (here among the omitted) and blocked is counted as a refusal only.
func TestWithBudgetRefusals_BlockedKeyAlreadyRefusedCountsOnce(t *testing.T) {
	var other []scoredCandidate
	for i := 1; i <= 7; i++ {
		other = append(other, scoredCandidate{
			profile: refusalProfile("test", fmt.Sprintf("m%d", i), 0, TierGood),
			budget:  BudgetResult{Decision: BudgetReject, Reason: noWindowReason},
		})
	}
	blocked := map[ModelKey]bool{{Provider: "test", Model: "m7"}: true, {Provider: "down", Model: "x"}: true}
	err := withBudgetRefusals(ErrBudgetExceeded, nil, other, blocked)
	if want := "; and 2 more refused for budget; and 1 more blocked by a circuit breaker"; !strings.HasSuffix(err.Error(), want) {
		t.Errorf("error = %v\nwant suffix %q", err, want)
	}
}
