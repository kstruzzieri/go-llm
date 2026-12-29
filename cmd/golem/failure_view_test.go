package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/analysis"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/secretscan/secrettest"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
	"github.com/kstruzzieri/go-llm/rag"
	"github.com/kstruzzieri/go-llm/recipe"
	"github.com/kstruzzieri/go-llm/signing"
)

// noViableText is the ErrNoViableCandidate sentence, as a literal.
const noViableText = "no configured model could take the request"

// stubFacter is a golem error type with its own human facts, beside no
// admission fact.
type stubFacter struct{ facts []string }

func (s stubFacter) Error() string        { return hostileText }
func (s stubFacter) humanFacts() []string { return s.facts }

// hostileWriter fails every write with hostile text, as a stream whose
// error a foreign layer chose.
type hostileWriter struct{}

func (hostileWriter) Write([]byte) (int, error) { return 0, errors.New(hostileText) }

func TestDescribeFailureCorpus(t *testing.T) {
	for _, c := range hostileCorpus() {
		t.Run(c.name, func(t *testing.T) {
			got := describeFailure(c.err).line("x")
			assertNoHostile(t, got)
			if got != c.want {
				t.Errorf("line = %q, want %q", got, c.want)
			}
		})
	}
}

// TestWithLead pins withLead directly (#934): an inner error with no human
// facts yields nil facts so describeFailure falls through to causes/fallback,
// while an inner error with multiple facts prepends lead (minus any leading
// "golem: ") to only the first fact, keeps every later fact, and never mutates
// the inner slice.
func TestWithLead(t *testing.T) {
	t.Run("empty facts returns nil and falls through", func(t *testing.T) {
		raw := errors.New(hostileText)
		wrapped := withLead("golem models: ", raw)
		if facts := firstHumanFacts(wrapped); facts != nil {
			t.Errorf("firstHumanFacts = %v, want nil", facts)
		}
		if wrapped.Error() != "golem models: "+hostileText || !errors.Is(wrapped, raw) {
			t.Errorf("Error()/Is = %q / %v", wrapped.Error(), errors.Is(wrapped, raw))
		}
		v := describeFailure(wrapped)
		if v.recognized() || v.line("fallback") != "fallback" {
			t.Errorf("view = %+v, line = %q", v, v.line("fallback"))
		}

		// With an errno cause beneath, empty facts lets causeFact speak.
		enoent := &fs.PathError{Op: "open", Path: hostileText, Err: syscall.ENOENT}
		wrappedErr := withLead("golem ops: ", enoent)
		if facts := firstHumanFacts(wrappedErr); facts != nil {
			t.Errorf("firstHumanFacts(enoent) = %v, want nil", facts)
		}
		if got := describeFailure(wrappedErr).line("fallback"); got != syscall.ENOENT.Error() {
			t.Errorf("line(enoent) = %q, want %q", got, syscall.ENOENT.Error())
		}
	})

	t.Run("keeps later facts and does not mutate inner", func(t *testing.T) {
		orig := []string{"first fact", "repair advice", "extra detail"}
		inner := newIndexRefusal(orig, "inner raw")
		wrapped := withLead("golem: subcmd: ", inner)

		wantFacts := []string{"subcmd: first fact", "repair advice", "extra detail"}
		gotFacts := firstHumanFacts(wrapped)
		if !slices.Equal(gotFacts, wantFacts) {
			t.Errorf("firstHumanFacts = %q, want %q", gotFacts, wantFacts)
		}
		if orig[0] != "first fact" {
			t.Errorf("inner facts mutated: %q", orig)
		}
		if wrapped.Error() != "golem: subcmd: inner raw" || !errors.Is(wrapped, inner) {
			t.Errorf("Error()/Is = %q / %v", wrapped.Error(), errors.Is(wrapped, inner))
		}
		v := describeFailure(wrapped)
		if !v.recognized() {
			t.Error("expected view to be recognized")
		}
		if got, want := v.line("fallback"), "subcmd: first fact; repair advice; extra detail"; got != want {
			t.Errorf("line = %q, want %q", got, want)
		}
	})
}

// TestDescribeFailureProtectedFirst: a protected run's line is exactly
// runFailureMessage's fixed text, whatever rides beside it, a failed discard
// included.
func TestDescribeFailureProtectedFirst(t *testing.T) {
	canary := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: "canary", Verdict: agent.VerdictAbort}}}
	sensitive := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: interceptor.Secrets{}.Name(), Verdict: agent.VerdictBlock}}}
	discard := &typeaheadDiscardError{cause: errors.New(hostileText)}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"canary", errors.Join(canary, errors.New(hostileText)), "run aborted: canary detected outside system instructions"},
		{"sensitive", errors.Join(errors.New("sensitive checkpoint error"), sensitive), "run blocked: sensitive content detected"},
		{"canary with a failed discard", errors.Join(canary, discard), "run aborted: canary detected outside system instructions"},
		{"sensitive with a failed discard", errors.Join(sensitive, discard), "run blocked: sensitive content detected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := describeFailure(tc.err)
			if got := v.line("x"); got != tc.want || got != runFailureMessage("", tc.err) {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
			if got := runFailureText(tc.err); got != tc.want {
				t.Errorf("runFailureText = %q, want %q", got, tc.want)
			}
			if got := phaseFailureText(tc.err, "the phase"); got != tc.want {
				t.Errorf("phaseFailureText = %q, want %q alone", got, tc.want)
			}
			if !v.recognized() {
				t.Error("a protected view is not recognized")
			}
		})
	}
}

// TestAdmissionFamilyRealConstructors drives each real producer of an
// admission error: the two branches of consent never share one error.
func TestAdmissionFamilyRealConstructors(t *testing.T) {
	edges := []provider.DestinationEdge{{Purpose: "agent", Destination: admDest(t, "cloud", "https://x.invalid/v1")}}
	const denial = "destination cloud/https://x.invalid/v1 not admitted for agent"
	noninteractive := func(t *testing.T) error {
		adm, _ := newTestAdmission(t, edges, nil, false, &fakePrompt{})
		err := adm.ensure(t.Context())
		if err == nil {
			t.Fatal("noninteractive ensure admitted a remote")
		}
		return err
	}
	interactive := func(t *testing.T) error {
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate: provider.NewDestinationGate(), Edges: edges, Interactive: true,
			PromptYN: (&fakePrompt{answer: true}).ask, Out: hostileWriter{},
		})
		if err != nil {
			t.Fatal(err)
		}
		err = adm.ensure(t.Context())
		if !errors.Is(err, errConsentNotShown) || !strings.Contains(err.Error(), hostileMarker) {
			t.Fatalf("interactive ensure = %v, want a consent surface not shown with the render error", err)
		}
		return err
	}
	for _, tc := range []struct {
		name string
		err  func(*testing.T) error
		want string
	}{
		{"interactive render failure", interactive, denial + "; the question could not be shown, so no answer was accepted"},
		{"noninteractive", noninteractive, denial + `; pass -allow-destination "cloud/https://x.invalid/v1" to permit it`},
		{"headless under a usage error", func(t *testing.T) error { return wrapUsageError(noninteractive(t)) },
			denial + `; pass -allow-destination "cloud/https://x.invalid/v1" to permit it`},
		{"zero destination, empty purpose", func(*testing.T) error {
			return errors.Join(&provider.DestinationDeniedError{Provider: "cloud"}, errors.New(hostileText))
		}, "destination provider cloud not admitted for unknown purpose"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := describeFailure(tc.err(t))
			got := v.line("x")
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
			if !v.recognized() {
				t.Error("an admission view is not recognized")
			}
		})
	}
}

// TestHumanFactsContinuesBelowEmpty: a golem type with no facts (a bare
// usage wrapper) does not stop the search below it or beside it.
func TestHumanFactsContinuesBelowEmpty(t *testing.T) {
	stub := stubFacter{facts: []string{"stub fact"}}
	for _, err := range []error{
		wrapUsageError(stub),
		errors.Join(wrapUsageError(errors.New(hostileText)), stub),
	} {
		v := describeFailure(err)
		got := v.line("x")
		assertNoHostile(t, got)
		if got != "stub fact" || !slices.Equal(firstHumanFacts(err), []string{"stub fact"}) {
			t.Errorf("line = %q, want %q", got, "stub fact")
		}
		if !v.recognized() {
			t.Error("a golem-facts view is not recognized")
		}
	}
	if describeFailure(wrapUsageError(errors.New(hostileText))).recognized() {
		t.Error("an empty usage wrapper is recognized")
	}
}

func TestCollectDenialsJoined(t *testing.T) {
	a := &provider.DestinationDeniedError{Provider: "a", Purpose: "agent"}
	b := &provider.DestinationDeniedError{Provider: "b", Purpose: "summarize"}
	again := &provider.DestinationDeniedError{Provider: "a", Purpose: "agent"}
	err := errors.Join(a, fmt.Errorf("refresh: %w", b), again)
	if got := collectDenials(err); len(got) != 2 || got[0] != a || got[1] != b {
		t.Errorf("collectDenials = %v, want [a b]", got)
	}
	const want = "destination provider a not admitted for agent; destination provider b not admitted for summarize"
	if got := describeFailure(err).line("x"); got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	// Targets or purposes that differ only past the field cap are distinct
	// denials: the key is the whole value, not the capped sentence.
	long := "https://x.invalid/" + strings.Repeat("a", 2*fieldCapRunes)
	longPurpose := strings.Repeat("b", 2*fieldCapRunes)
	for _, tc := range []struct {
		name string
		a, b *provider.DestinationDeniedError
	}{
		{"destination",
			&provider.DestinationDeniedError{Provider: "p", Purpose: "agent", Destination: admDest(t, "p", long+"1")},
			&provider.DestinationDeniedError{Provider: "p", Purpose: "agent", Destination: admDest(t, "p", long+"2")}},
		{"provider", &provider.DestinationDeniedError{Provider: long + "1", Purpose: "agent"},
			&provider.DestinationDeniedError{Provider: long + "2", Purpose: "agent"}},
		{"purpose", &provider.DestinationDeniedError{Provider: "p", Purpose: longPurpose + "1"},
			&provider.DestinationDeniedError{Provider: "p", Purpose: longPurpose + "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := errors.Join(tc.a, tc.b)
			if got := collectDenials(err); len(got) != 2 || got[0] != tc.a || got[1] != tc.b {
				t.Errorf("collectDenials = %v, want both", got)
			}
			line := describeFailure(err).line("x")
			if n := strings.Count(line, " not admitted for "); n != 2 {
				t.Errorf("line names %d denials, want 2: %q", n, line)
			}
		})
	}
}

func TestLifecycleFactsAppend(t *testing.T) {
	hostile := errors.New(hostileText)
	err := errors.Join(hostile, &typeaheadDiscardError{cause: hostile}, &lineSourceCloseError{cause: hostile}, errModelRestoreFailed, hostile)
	got := describeFailure(err).line("x")
	assertNoHostile(t, got)
	const want = "x; typed-ahead input could not be discarded and may reach the shell; the terminal may not have been restored; the recipe's model could not be restored"
	if got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	if describeFailure(err).recognized() {
		t.Error("lifecycle facts alone are recognized")
	}
}

// TestLifecycleCauseIsNeverMain: the cause of a restore, close or discard
// failure never becomes the main fact, even when it would outrank the
// failure beside it: that failure is named, or the fallback when golem cannot
// name it, then the lifecycle sentence.
func TestLifecycleCauseIsNeverMain(t *testing.T) {
	hostile, server := errors.New(hostileText), httpStatus500(hostileText)
	const restored = "the recipe's model could not be restored"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"restore beside an unrecognized turn error", errors.Join(hostile, &modelRestoreError{cause: server}), "x; " + restored},
		{"restore after a clean turn", errors.Join(nil, &modelRestoreError{cause: server}), "x; " + restored},
		{"restore inside a wrapped join", fmt.Errorf("repl: %w", errors.Join(hostile, &modelRestoreError{cause: server})), "x; " + restored},
		{"cancelled restore", errors.Join(hostile, &modelRestoreError{cause: context.Canceled}), "x; " + restored},
		{"restore's sentinel beside the turn's server error", errors.Join(fmt.Errorf("chat: %w", server), &modelRestoreError{cause: golemruntime.ErrClosed}),
			"HTTP 500 Internal Server Error; " + restored},
		{"close beside an unrecognized error", errors.Join(hostile, &lineSourceCloseError{cause: server}), "x; the terminal may not have been restored"},
		{"discard beside an unrecognized error", errors.Join(hostile, &typeaheadDiscardError{cause: server}),
			"x; typed-ahead input could not be discarded and may reach the shell"},
		{"cancelled turn beside a restore", errors.Join(&url.Error{Op: "Post", URL: hostileText, Err: context.Canceled}, &modelRestoreError{cause: server}),
			"interrupted; " + restored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := describeFailure(tc.err).line("x")
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWithoutLifecycleKeepsIdentity: a node above a cut lifecycle subtree
// still matches errors.As and errors.Is as itself and through what is kept,
// and the cut subtree matches nothing.
func TestWithoutLifecycleKeepsIdentity(t *testing.T) {
	ue := &url.Error{Op: "Post", URL: "http://x", Err: errors.Join(context.DeadlineExceeded, &lineSourceCloseError{cause: errors.New(hostileText)})}
	pruned, cut := withoutLifecycle(ue)
	var got *url.Error
	if !cut || !errors.As(pruned, &got) || got != ue {
		t.Fatalf("withoutLifecycle = %v, %v; want a cut that still matches the *url.Error itself", pruned, cut)
	}
	var closeErr *lineSourceCloseError
	if !errors.Is(pruned, context.DeadlineExceeded) || errors.As(pruned, &closeErr) {
		t.Error("the kept child must match and the cut one must not")
	}
	if same, cut := withoutLifecycle(context.Canceled); cut || same != context.Canceled {
		t.Errorf("an error with nothing to cut = %v, %v; want it unchanged", same, cut)
	}
	if rest, _ := withoutLifecycle(&typeaheadDiscardError{cause: errors.New(hostileText)}); rest != nil {
		t.Errorf("a lifecycle failure alone = %v, want nothing left", rest)
	}
}

func TestDescribeFailureOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"cancelled request inside url.Error", &url.Error{Op: "Post", URL: hostileText, Err: context.Canceled}, "interrupted"},
		{"cancellation beside a server error", errors.Join(httpStatus500(hostileText), context.Canceled), "interrupted"},
		{"content refusal inside url.Error", &url.Error{Op: "Post", Err: provider.ErrContentDenied}, "run blocked: sensitive content detected"},
		{"router refusal inside url.Error", &url.Error{Op: "Post", URL: hostileText, Err: provider.ErrBudgetExceeded}, "a candidate model's context window is missing or too small for the request, and no other model could take it; check context_window in models.json"},
		{"breakers", fmt.Errorf("route: %w", provider.ErrAllBreakersOpen), "a candidate model is paused after repeated failures, and no other model could take the request; try again shortly"},
		{"server error beside a restore failure", errors.Join(httpStatus500(hostileText), errModelRestoreFailed, errors.New(hostileText)),
			"HTTP 500 Internal Server Error; the recipe's model could not be restored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := describeFailure(tc.err).line("x")
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDescribeFailureChainExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		causes []error
		want   string
	}{
		{"one server error", []error{httpStatus500(hostileText)}, "HTTP 500 Internal Server Error"},
		{"one refused redirect", []error{&url.Error{Op: "Get", URL: hostileText, Err: provider.ErrRedirectRefused}}, redirectRefusedText},
		{"one cancelled", []error{fmt.Errorf("%s: %w", hostileText, context.Canceled)}, "interrupted"},
		{"one unrecognized", []error{errors.New(hostileText)}, noViableText},
		{"two causes", []error{httpStatus500(hostileText), errors.New(hostileText)}, noViableText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := describeFailure(provider.NewChainExhaustedError(tc.causes)).line("x")
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestErrnoCauseHidesPathAndOp(t *testing.T) {
	err := &fs.PathError{Op: hostileText, Path: hostileText, Err: syscall.ENOENT}
	if got := errnoCause(err); got != syscall.ENOENT.Error() {
		t.Errorf("errnoCause = %q, want %q", got, syscall.ENOENT.Error())
	}
	if got := errnoCause(errors.New(hostileText)); got != "" {
		t.Errorf("errnoCause(no errno) = %q, want empty", got)
	}
}

// TestChangedErrorChains: each golem type that replaced an fmt.Errorf keeps
// its Error() bytes and unwrap shape, and every module consumer's errors.Is
// or errors.As target keeps its result, positive and negative.
func TestChangedErrorChains(t *testing.T) {
	t.Run("admission denial", func(t *testing.T) {
		adm, _ := newTestAdmission(t, []provider.DestinationEdge{{Purpose: "agent", Destination: admDest(t, "cloud", "https://x.invalid/v1")}}, nil, false, &fakePrompt{})
		err := adm.ensure(t.Context())
		var typed *admissionDeniedError
		if !errors.As(err, &typed) {
			t.Fatalf("ensure = %T, want *admissionDeniedError", err)
		}
		const want = `provider: destination cloud/https://x.invalid/v1 not admitted for agent; pass -allow-destination "cloud/https://x.invalid/v1" to permit it`
		if old := fmt.Errorf("%w; pass -allow-destination %q to permit it", typed.denied, "cloud/https://x.invalid/v1"); err.Error() != want || old.Error() != want {
			t.Errorf("Error() = %q, want %q", err, want)
		}
		var denied *provider.DestinationDeniedError
		if errors.Unwrap(err) != error(typed.denied) || !errors.As(err, &denied) || denied != typed.denied {
			t.Errorf("unwrap = %v, want the denial alone", errors.Unwrap(err))
		}
		if !errors.Is(err, provider.ErrDestinationDenied) || errors.Is(err, errConsentNotShown) {
			t.Error("ErrDestinationDenied must match and errConsentNotShown must not")
		}
		if exitCodeFor(err) != 1 || exitCodeFor(wrapUsageError(err)) != 2 {
			t.Errorf("exit codes = %d, %d; want 1, 2", exitCodeFor(err), exitCodeFor(wrapUsageError(err)))
		}
	})

	// Each constructor builds the opaque type for a format without %w and the
	// wrapping type for one with it, unwrapping to that very child; neither
	// matches the other's type, and the opaque one matches no unwrap target.
	t.Run("opaque and wrapping constructors", func(t *testing.T) {
		child := &fs.PathError{Op: "open", Path: "p", Err: syscall.ENOENT}
		for _, tc := range []struct {
			name             string
			opaque, wrapping error
			isOpaque, isWrap func(error) bool
		}{
			{"index refusal", newIndexRefusal([]string{"h"}, "x %v", child), newIndexRefusal([]string{"h"}, "x %w", child),
				func(err error) bool { var e *indexRefusalError; return errors.As(err, &e) },
				func(err error) bool { var e *indexRefusalWrapError; return errors.As(err, &e) }},
			{"audit flag", auditFlagFailure("h", "x %v", child), auditFlagFailure("h", "x %w", child),
				func(err error) bool { var e *auditFlagError; return errors.As(err, &e) },
				func(err error) bool { var e *auditFlagWrapError; return errors.As(err, &e) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var unwrapper interface{ Unwrap() error }
				var pathErr *fs.PathError
				if want := "x " + child.Error(); tc.opaque.Error() != want || tc.wrapping.Error() != want {
					t.Errorf("Error() = %q, %q; want %q", tc.opaque, tc.wrapping, want)
				}
				if errors.As(tc.opaque, &unwrapper) || errors.Unwrap(tc.opaque) != nil || errors.Is(tc.opaque, syscall.ENOENT) || errors.As(tc.opaque, &pathErr) {
					t.Error("the opaque type has a chain")
				}
				if !errors.As(tc.wrapping, &unwrapper) || errors.Unwrap(tc.wrapping) != error(child) || !errors.Is(tc.wrapping, syscall.ENOENT) ||
					!errors.As(tc.wrapping, &pathErr) || pathErr != child {
					t.Error("the wrapping type does not unwrap to its child")
				}
				if !tc.isOpaque(tc.opaque) || tc.isWrap(tc.opaque) || !tc.isWrap(tc.wrapping) || tc.isOpaque(tc.wrapping) {
					t.Error("each constructor must build its own type only")
				}
				if exitCodeFor(tc.opaque) != 1 || exitCodeFor(tc.wrapping) != 1 || describeFailure(tc.wrapping).line("y") != "h" {
					t.Error("exit code or human words changed")
				}
			})
		}
	})

	t.Run("typed-ahead discard", func(t *testing.T) {
		stdin, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stdin.Close() }()
		consent := questionNotShown(errors.New("write failed"))
		cause := errors.New("tcflush: input/output error")
		joined := discardIfConsentNotShown(consent, stdin, func(int) bool { return true }, func(*os.File) error { return cause })
		old := errors.Join(consent, fmt.Errorf("typed-ahead input could not be discarded and may reach the shell: %w", cause))
		if joined.Error() != old.Error() {
			t.Errorf("Error() = %q, want %q", joined, old)
		}
		var typed *typeaheadDiscardError
		if !errors.As(joined, &typed) || errors.Unwrap(typed) != cause {
			t.Fatalf("joined = %v, want a *typeaheadDiscardError unwrapping to the cause", joined)
		}
		var denied *provider.DestinationDeniedError
		if !errors.Is(joined, errConsentNotShown) || !errors.Is(joined, cause) || errors.Is(typed, errConsentNotShown) || errors.Is(joined, provider.ErrDestinationDenied) ||
			errors.As(joined, &denied) {
			t.Error("consumer targets changed")
		}
		if exitCodeFor(joined) != 1 {
			t.Errorf("exit code = %d, want 1", exitCodeFor(joined))
		}
	})

	t.Run("line source close", func(t *testing.T) {
		fnErr, closeErr := errors.New("from fn"), errors.New("close failed")
		err := withLineSource(&countingSource{closeIn: closeErr}, func(lineSource) error { return fnErr })
		if old := errors.Join(fnErr, closeErr); err.Error() != old.Error() {
			t.Errorf("Error() = %q, want %q", err, old)
		}
		var typed *lineSourceCloseError
		if !errors.As(err, &typed) || errors.Unwrap(typed) != closeErr || typed.Error() != closeErr.Error() {
			t.Fatalf("err = %v, want a *lineSourceCloseError unwrapping to the close error", err)
		}
		var denied *provider.DestinationDeniedError
		if !errors.Is(err, fnErr) || !errors.Is(err, closeErr) || errors.Is(err, errConsentNotShown) || errors.Is(err, provider.ErrDestinationDenied) ||
			errors.As(err, &denied) {
			t.Error("consumer targets changed")
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit code = %d, want 1", exitCodeFor(err))
		}
	})

	t.Run("model restore", func(t *testing.T) {
		api := &ollama.APIError{StatusCode: 503, Message: "busy"}
		cause := fmt.Errorf("publish: %w", errors.Join(golemruntime.ErrClosed, api))
		for _, turn := range []error{nil, errors.New("turn failed")} {
			err := errors.Join(turn, &modelRestoreError{cause: cause})
			if old := errors.Join(turn, errModelRestoreFailed, cause); err.Error() != old.Error() {
				t.Errorf("Error() = %q, want %q", err, old)
			}
			var gotAPI *ollama.APIError
			if !errors.Is(err, errModelRestoreFailed) || !errors.Is(err, golemruntime.ErrClosed) || !errors.Is(err, cause) || !errors.As(err, &gotAPI) || gotAPI != api {
				t.Error("the sentinel and the restore's cause chain must match")
			}
			if errors.Is(err, errRecipeHintRefused) || errors.Is(err, errConsentNotShown) || errors.Is(err, provider.ErrDestinationDenied) {
				t.Error("consumer targets changed")
			}
			if exitCodeFor(err) != 1 {
				t.Errorf("exit code = %d, want 1", exitCodeFor(err))
			}
		}
	})

	t.Run("command consent", func(t *testing.T) {
		denied := &provider.DestinationDeniedError{Provider: "cloud", Purpose: "agent"}
		inner := fmt.Errorf("%w; the model-server section %w: %w", denied, errConsentNotShown, errors.New("write failed"))
		err := &commandConsentError{command: "/compact", err: inner}
		if err.Error() != inner.Error() || errors.Unwrap(err) != inner {
			t.Errorf("err = %q unwrapping to %v; want %q unwrapping to it", err, errors.Unwrap(err), inner)
		}
		var gotDenied *provider.DestinationDeniedError
		if !errors.Is(err, errConsentNotShown) || !errors.As(err, &gotDenied) || gotDenied != denied || errors.Is(err, errRecipeHintRefused) {
			t.Error("consumer targets changed")
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit code = %d, want 1", exitCodeFor(err))
		}
	})

	t.Run("checkpoint quota", func(t *testing.T) {
		s := openTestStore(t, t.TempDir())
		s.maxPriorBytes = 50
		_, _, joined := s.testPrepareIntent(t.Context(), "refused", testNow, testRec("big.txt", strings.Repeat("x", 100), true))
		var typed *checkpointQuotaError
		if !errors.As(joined, &typed) {
			t.Fatalf("err = %v, want a *checkpointQuotaError", joined)
		}
		old := fmt.Errorf("%w: %d prior bytes held by active records, intent needs %d of %d", errCheckpointQuota, 0, 100, 50)
		if typed.Error() != old.Error() || errors.Unwrap(typed) != errCheckpointQuota {
			t.Errorf("err = %q unwrapping to %v; want %q unwrapping to errCheckpointQuota", typed, errors.Unwrap(typed), old)
		}
		canceled := errors.Join(joined, context.Canceled)
		if !errors.Is(joined, errCheckpointQuota) || !errors.Is(canceled, errCheckpointQuota) || !checkpointQuotaOnly(joined) || !checkpointQuotaOnly(typed) {
			t.Error("the quota sentinel and quota recognition must match")
		}
		if checkpointQuotaOnly(errors.Join(joined, errors.New("other"))) || errors.Is(joined, errCheckpointLeaseHeld) || errors.Is(joined, context.Canceled) || errors.Is(joined, errConsentNotShown) {
			t.Error("consumer targets changed")
		}
		if exitCodeFor(joined) != 1 {
			t.Errorf("exit code = %d, want 1", exitCodeFor(joined))
		}
	})

	t.Run("data path", func(t *testing.T) {
		root := t.TempDir()
		_, err := openCheckpointStore(t.Context(), func(string) string { return "" }, root)
		var typed *dataPathError
		const old = "golem: cannot locate session data dir (HOME and XDG_DATA_HOME unset)"
		if !errors.As(err, &typed) || err.Error() != old || errors.Unwrap(typed) == nil || errors.Unwrap(typed).Error() != old {
			t.Fatalf("no data dir = %#v (%v), want a *dataPathError reading %q over its cause", err, err, old)
		}
		if !errors.Is(err, datadir.ErrNoDataDir) || errors.Is(err, pathguard.ErrInsideRoot) || storeIssueFor(os.Getenv, root, featureSessions, "", err).cause != storeNoDataDir {
			t.Error("consumer targets changed")
		}
		getenv := testGetenv(root + "/data")
		path, err := checkpointDBPath(getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		_, err = openCheckpointStore(t.Context(), getenv, root)
		inside := validatePathOutsideWorkspace(path, root)
		if !errors.As(err, &typed) || err.Error() != inside.Error() || errors.Unwrap(typed).Error() != inside.Error() {
			t.Fatalf("inside = %#v (%v), want a *dataPathError reading %q over its cause", err, err, inside)
		}
		if !errors.Is(err, pathguard.ErrInsideRoot) || errors.Is(err, datadir.ErrNoDataDir) || errors.Is(err, errCheckpointLeaseHeld) ||
			storeIssueFor(getenv, root, featureSessions, path, err).cause != storeDataDirInside {
			t.Error("consumer targets changed")
		}
		signingPath := fmt.Errorf("golem: signing key path: %w", checkpointDisplayError{cause: &dataPathError{path: path, err: inside}})
		if old := fmt.Errorf("golem: signing key path: %w", checkpointDisplayError{cause: inside}); signingPath.Error() != old.Error() || !errors.Is(signingPath, pathguard.ErrInsideRoot) {
			t.Errorf("signing key path = %q, want %q matching ErrInsideRoot", signingPath, old)
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit code = %d, want 1", exitCodeFor(err))
		}
	})

	t.Run("checkpoint schema", func(t *testing.T) {
		root, getenv := t.TempDir(), testGetenv(t.TempDir())
		s, err := openCheckpointStore(t.Context(), getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, s.db, "PRAGMA user_version = 99")
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = openCheckpointStore(t.Context(), getenv, root)
		var typed *checkpointSchemaError
		old := fmt.Errorf("golem: checkpoint db %s is schema v%d; this binary supports up to v%d", s.dbPath, 99, checkpointSchemaVersion)
		if !errors.As(err, &typed) || err.Error() != old.Error() || typed.Error() != old.Error() || errors.Unwrap(typed) != nil {
			t.Fatalf("newer schema = %#v (%v), want a *checkpointSchemaError reading %q that unwraps to nothing", err, err, old)
		}
		if errors.Is(err, errCheckpointLeaseHeld) || errors.Is(err, errCheckpointQuota) || errors.Is(err, datadir.ErrNoDataDir) || exitCodeFor(err) != 1 {
			t.Error("consumer targets changed")
		}

		root, getenv = t.TempDir(), testGetenv(t.TempDir())
		path := buildV1CheckpointDB(t, getenv, root)
		db, err := memory.OpenHardenedDB(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		checkpointSQL(t, db, `UPDATE checkpoints SET state = 'open'`)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = openCheckpointStore(t.Context(), getenv, root)
		var upgrade *checkpointUpgradeError
		const oldUpgrade = "golem: finish checkpoint recovery/undo with the old binary before upgrading"
		if !errors.As(err, &upgrade) || err.Error() != oldUpgrade || upgrade.Error() != oldUpgrade || errors.Unwrap(upgrade) != nil {
			t.Fatalf("interrupted upgrade = %#v (%v), want a *checkpointUpgradeError reading %q that unwraps to nothing", err, err, oldUpgrade)
		}
		if errors.Is(err, errCheckpointLeaseHeld) || errors.Is(err, errInterruptedUndoPending) || errors.As(err, &typed) || exitCodeFor(err) != 1 {
			t.Error("consumer targets changed")
		}
	})

	t.Run("signing key", func(t *testing.T) {
		const path, id, kid, fileKid = "/data/k\x1b.pem", "AAAAAAAAAAAAAAAAAAAAAAAAAA", "ab12", "cd34"
		for _, tc := range []struct {
			err *signingKeyError
			old error
		}{
			{&signingKeyError{keyPath: path, mutationID: id, kid: kid},
				fmt.Errorf("golem: signing key missing: key file %s is required by receipt %s claiming kid %s; restore the matching key from backup; writes disabled to preserve receipt integrity", checkpointDisplayText(path), id, kid)},
			{&signingKeyError{keyPath: path, mutationID: id, kid: kid, fileKid: fileKid},
				fmt.Errorf("golem: signing key mismatch: receipt %s names kid %s, but key file %s has kid %s; writes disabled to preserve receipt integrity", id, kid, checkpointDisplayText(path), fileKid)},
		} {
			if tc.err.Error() != tc.old.Error() || errors.Unwrap(tc.err) != nil {
				t.Errorf("Error() = %q unwrapping to %v; want %q unwrapping to nothing", tc.err, errors.Unwrap(tc.err), tc.old)
			}
			wrapped := fmt.Errorf("golem: checkpoint store: %w", tc.err)
			if errors.Is(wrapped, os.ErrNotExist) || errors.Is(wrapped, errCheckpointLeaseHeld) || errors.Is(wrapped, signing.ErrKeyMismatch) || exitCodeFor(wrapped) != 1 {
				t.Error("consumer targets changed")
			}
		}
	})

	t.Run("model set selector", func(t *testing.T) {
		eff, err := providerbootstrap.Materialize(&config.Config{Providers: map[string]config.ProviderConfig{
			"p": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"},
			"q": {BaseURL: "http://127.0.0.1:2", APIFormat: "openai-compat"},
		}}, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		const flood = "no\u0301\u0301\u0301"
		for _, tc := range []struct {
			input string
			old   error
		}{
			{flood, fmt.Errorf("golem: /model set %s: ambiguous with %d providers configured (%s); use provider/model", quotedField(flood), 2, displayField("p, q"))},
			{"p/", fmt.Errorf("golem: /model set %s: empty model id after provider %s; use provider/model", quotedField("p/"), quotedField("p"))},
		} {
			_, _, err := resolveModelSelection(eff, tc.input)
			var typed *modelSetError
			if !errors.As(err, &typed) || err.Error() != tc.old.Error() || errors.Unwrap(err) != nil {
				t.Fatalf("err = %#v (%v), want a *modelSetError reading %q that unwraps to nothing", err, err, tc.old)
			}
			if _, ok := preflightOutcomesOf(err); ok || errors.Is(err, errConsentNotShown) || errors.Is(err, provider.ErrDestinationDenied) || errors.Is(err, provider.ErrRedirectRefused) {
				t.Error("consumer targets changed")
			}
			if exitCodeFor(err) != 1 {
				t.Errorf("exit code = %d, want 1", exitCodeFor(err))
			}
		}
	})

	t.Run("usage errors", func(t *testing.T) {
		const marks = "a\u0301\u0302\u0303"
		_, allowErr := newAllowToolSet([]string{marks})
		stdin, stdout, stderr := runTestFiles(t)
		for _, tc := range []struct {
			name  string
			err   error
			old   string
			human string
		}{
			{"unknown -allow-tool", allowErr,
				fmt.Sprintf("golem: unknown -allow-tool %q (want one of: write_file, edit_file, run_command, start_command, stop_command)", marks),
				`unknown -allow-tool "a` + "\u0301\u0302" + `\u0303" (want one of: write_file, edit_file, run_command, start_command, stop_command)`},
			{"stdin is a terminal", func() error { _, err := resolveStdinPrompt(strings.NewReader(""), true); return err }(),
				`golem: -p - reads the prompt from stdin; pipe or redirect input (e.g. echo "..." | golem -p -)`,
				`-p - reads the prompt from stdin; pipe or redirect input (e.g. echo "..." | golem -p -)`},
			{"stdin prompt too large", func() error {
				_, err := resolveStdinPrompt(strings.NewReader(strings.Repeat("a", maxGoalBytes+1)), false)
				return err
			}(), "golem: -p - prompt exceeds 1048576 bytes", "-p - prompt exceeds 1048576 bytes"},
			{"stdin prompt empty", func() error { _, err := resolveStdinPrompt(strings.NewReader(" \n"), false); return err }(),
				"golem: -p requires a non-empty prompt", "-p requires a non-empty prompt"},
			{"prompt too large", run([]string{"-p", strings.Repeat("a", maxGoalBytes+1)}, stdin, stdout, stderr),
				"golem: -p prompt exceeds 1048576 bytes", "-p prompt exceeds 1048576 bytes"},
			{"prompt not UTF-8", run([]string{"-p", "\xff"}, stdin, stdout, stderr),
				"golem: -p prompt must be valid UTF-8", "-p prompt must be valid UTF-8"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var ue *usageError
				if !errors.As(tc.err, &ue) || tc.err.Error() != tc.old {
					t.Fatalf("err = %#v (%v), want a usage error reading %q", tc.err, tc.err, tc.old)
				}
				if errors.Unwrap(ue) == nil || errors.Unwrap(ue).Error() != tc.old {
					t.Errorf("usage error unwraps to %v, want its formatted cause", errors.Unwrap(ue))
				}
				if exitCodeFor(tc.err) != 2 {
					t.Errorf("exit code = %d, want 2", exitCodeFor(tc.err))
				}
				if got := describeFailure(tc.err).line("x"); got != tc.human {
					t.Errorf("human = %q, want %q", got, tc.human)
				}
			})
		}
	})

	t.Run("recipe usage", func(t *testing.T) {
		_, err := bindPositionalArgs([]recipe.Input{{Name: "a"}}, []string{"x", "y"})
		const old = "recipe: too many arguments (want at most 1)"
		var typed *recipeUsageError
		if !errors.As(err, &typed) || err.Error() != old || fmt.Errorf("recipe: too many arguments (want at most %d)", 1).Error() != old {
			t.Fatalf("err = %#v (%v), want a *recipeUsageError reading %q", err, err, old)
		}
		if errors.Unwrap(err) != nil || errors.Is(err, errConsentNotShown) || exitCodeFor(err) != 1 {
			t.Error("the recipe usage error gained a chain or changed its exit code")
		}
		if got := describeFailure(err).line("x"); got != "too many arguments (want at most 1)" {
			t.Errorf("human = %q", got)
		}
	})

	t.Run("config dir", func(t *testing.T) {
		for _, tc := range []struct {
			env map[string]string
			why string
		}{
			{map[string]string{"XDG_CONFIG_HOME": "rel"}, "XDG_CONFIG_HOME is relative and HOME unset"},
			{map[string]string{}, "HOME and XDG_CONFIG_HOME unset"},
			{map[string]string{"HOME": "rel"}, "HOME is relative"},
		} {
			_, err := loadProjectContextDocs(t.Context(), t.TempDir(), func(k string) string { return tc.env[k] })
			old := fmt.Errorf("golem: cannot locate config dir (%s)", tc.why).Error()
			var typed *configDirError
			if !errors.As(err, &typed) || err.Error() != old {
				t.Fatalf("err = %#v (%v), want a *configDirError reading %q", err, err, old)
			}
			if errors.Unwrap(err) != nil || errors.Is(err, datadir.ErrNoDataDir) || exitCodeFor(err) != 1 {
				t.Error("the config dir error gained a chain or changed its exit code")
			}
			want := "the config folder could not be found (" + tc.why + "); set HOME or XDG_CONFIG_HOME to an absolute path, then run golem again"
			if got := describeFailure(err).line("x"); got != want {
				t.Errorf("human = %q, want %q", got, want)
			}
		}
	})

	t.Run("project context trust", func(t *testing.T) {
		cause := &os.PathError{Op: "open", Path: "/" + hostileText + "/AGENTS.md", Err: syscall.EACCES}
		var expected [32]byte
		err := error(projectContextState{}.requirementError(expected, cause))
		zeros := "sha256:" + strings.Repeat("0", 64)
		old := fmt.Sprintf("project context untrusted: expected %s; actual %s", zeros, "unavailable: "+gitContextText(cause.Error()))
		var typed *projectContextTrustError
		if !errors.As(err, &typed) || err.Error() != old {
			t.Fatalf("err = %v, want a *projectContextTrustError reading %q", err, old)
		}
		if errors.Unwrap(err) != nil || errors.Is(err, os.ErrPermission) || exitCodeFor(err) != 1 {
			t.Error("the trust error gained a chain or changed its exit code")
		}
		if got := describeFailure(err).line("x"); got != "project context untrusted: expected "+zeros+"; actual unavailable: permission denied" {
			t.Errorf("human = %q", got)
		}
	})

	t.Run("index refusals", func(t *testing.T) {
		// check: a golem refusal type with today's bytes, unwrapping to what %w
		// wrapped (child) or nothing, matching none of the index code's sentinels.
		check := func(t *testing.T, err error, old string, child error, human string) {
			t.Helper()
			_, hasUnwrap := err.(interface{ Unwrap() error })
			switch err.(type) {
			case *indexRefusalError, *indexRebuildError:
				if hasUnwrap || child != nil {
					t.Errorf("%T: Unwrap method %t, want an opaque refusal for child %v", err, hasUnwrap, child)
				}
			case *indexRefusalWrapError:
				if !hasUnwrap || child == nil {
					t.Errorf("%T: Unwrap method %t, want a wrapping refusal for child %v", err, hasUnwrap, child)
				}
			default:
				t.Fatalf("err = %T %q, want a golem refusal type", err, err)
			}
			if err.Error() != old {
				t.Fatalf("Error() = %q, want %q", err, old)
			}
			if got := errors.Unwrap(err); (got == nil) != (child == nil) || got != nil && got.Error() != child.Error() {
				t.Errorf("unwrap = %v, want %v", got, child)
			}
			if errors.Is(err, errNoActiveGeneration) || errors.Is(err, errEmptyStagingGeneration) || errors.Is(err, rag.ErrDocumentNotFound) ||
				errors.Is(err, errIndexFailed) || exitCodeFor(err) != 1 {
				t.Error("consumer targets or the exit code changed")
			}
			if got := describeFailure(err).line("x"); got != human {
				t.Errorf("human = %q, want %q", got, human)
			}
		}
		build := func(baseDB, workspaceID string, full bool, mutate stagingMutator) (generationBuildResult, error) {
			if mutate == nil {
				mutate = func(context.Context, *rag.Indexer, *rag.SQLiteStore) error { return nil }
			}
			return buildIndexGeneration(context.Background(), generationBuildOptions{
				dbPath: baseDB, workspaceID: workspaceID, requestedModel: "test-model", actualVectorSpace: "test/space",
				embedder: autoIndexTestEmbedder("test/space", ""), refuseInvalidActive: true, full: full, out: io.Discard, mutate: mutate,
			})
		}
		const full = `run "golem index -full" to rebuild`

		t.Run("vector space mismatch", func(t *testing.T) {
			baseDB, workspaceID := filepath.Join(t.TempDir(), "ws.db"), "workspace:ids"
			publishTestGenerationVS(t, baseDB, workspaceID, strings.Repeat("a", 32), "other/space")
			_, err := build(baseDB, workspaceID, false, nil)
			check(t, err, `golem: existing index uses vector space other/space, successful embedding route is test/space; run "golem index -full" to rebuild`, nil,
				"the existing index uses a different vector space than the successful embedding route; "+full)
		})
		t.Run("invalid active", func(t *testing.T) {
			baseDB, workspaceID := mutateFixture(t)
			active, err := resolveActiveGeneration(context.Background(), baseDB, workspaceID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(active.metadataPath); err != nil {
				t.Fatal(err)
			}
			built, err := build(baseDB, workspaceID, false, nil)
			if _, ok := err.(*indexRebuildError); !ok {
				t.Fatalf("err = %T, want *indexRebuildError", err)
			}
			check(t, err, fmt.Sprintf(`golem: existing index is invalid (%v); run "golem index -full" to rebuild`, built.activeErr), nil,
				"the existing workspace index is invalid ("+syscall.ENOENT.Error()+"); "+full)
			if errors.Is(err, os.ErrNotExist) || !errors.Is(built.activeErr, os.ErrNotExist) {
				t.Error("the refusal must not match the cause it formats without wrapping")
			}
		})
		// A legacy refusal below the rebuild refusal already names the
		// repair: the line names it once.
		for _, tc := range []struct{ name, fact string }{
			{"invalid legacy active", "incomplete legacy index (database=true metadata=false)"},
			{"legacy active with a write-ahead log", "the legacy index has an unapplied write-ahead log from an interrupted writer"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				baseDB := filepath.Join(t.TempDir(), "ws.db")
				files := []string{baseDB}
				if strings.Contains(tc.fact, "write-ahead") {
					files = append(files, sidecarPath(baseDB), baseDB+"-wal")
				}
				for _, p := range files {
					if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				built, err := build(baseDB, "workspace:legacy", false, nil)
				if _, ok := err.(*indexRebuildError); !ok {
					t.Fatalf("err = %T %v, want *indexRebuildError", err, err)
				}
				check(t, err, fmt.Sprintf(`golem: existing index is invalid (%v); run "golem index -full" to rebuild`, built.activeErr), nil,
					"the existing workspace index is invalid; "+tc.fact+"; "+full)
			})
		}
		t.Run("damaged pointer", func(t *testing.T) {
			baseDB, workspaceID := mutateFixture(t)
			if err := os.WriteFile(activePointerPath(baseDB), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, child := readActivePointer(context.Background(), baseDB)
			_, err := build(baseDB, workspaceID, true, nil)
			check(t, err, fmt.Sprintf("golem: refusing workspace rebuild: cannot verify damaged index for managed sources: %v; back up or remove the damaged index before rebuilding", child), child,
				"refusing workspace rebuild: cannot verify damaged index for managed sources; back up or remove the damaged index before rebuilding")
			if syntax := (*json.SyntaxError)(nil); !errors.As(err, &syntax) {
				t.Error("the refusal must keep its cause's chain")
			}
		})
		t.Run("damaged active with managed sources", func(t *testing.T) {
			baseDB, workspaceID, built := managedRebuildFixture(t)
			if err := os.Remove(built.generation.metadataPath); err != nil {
				t.Fatal(err)
			}
			_, err := build(baseDB, workspaceID, true, nil)
			check(t, err, `golem: refusing workspace rebuild: damaged active index contains managed sources that a fresh rebuild cannot preserve; restore its generation metadata, then remove them with "golem source rm"`, nil,
				`refusing workspace rebuild: damaged active index contains managed sources that a fresh rebuild cannot preserve; restore its generation metadata, then remove them with "golem source rm"`)
		})
		t.Run("active with managed sources", func(t *testing.T) {
			baseDB, workspaceID, _ := managedRebuildFixture(t)
			_, err := build(baseDB, workspaceID, true, nil)
			check(t, err, `golem: refusing workspace rebuild: active index contains managed sources that a fresh rebuild cannot preserve; remove them with "golem source rm" before rebuilding`, nil,
				`refusing workspace rebuild: active index contains managed sources that a fresh rebuild cannot preserve; remove them with "golem source rm" before rebuilding`)
		})
		t.Run("zero-chunk managed sources", func(t *testing.T) {
			_, err := build(filepath.Join(t.TempDir(), "ws.db"), "workspace:zero", false, func(ctx context.Context, indexer *rag.Indexer, store *rag.SQLiteStore) error {
				managed, err := rag.NewManagedSources(indexer, store)
				if err != nil {
					return err
				}
				if _, err := managed.IngestText(ctx, "kept.txt", "managed content", rag.DocumentOptions{}); err != nil {
					return err
				}
				_, err = store.DB().ExecContext(ctx, `DELETE FROM chunks`)
				return err
			})
			check(t, err, "golem: refusing to remove the last chunk-bearing source while zero-chunk managed sources remain; remove those sources first", nil,
				"refusing to remove the last chunk-bearing source while zero-chunk managed sources remain; remove those sources first")
		})
		t.Run("unusable generation", func(t *testing.T) {
			baseDB, workspaceID := mutateFixture(t)
			_, err := build(baseDB, workspaceID, false, func(ctx context.Context, _ *rag.Indexer, store *rag.SQLiteStore) error {
				_, err := store.DB().ExecContext(ctx, `INSERT INTO chunks (id, content, source, start_line, end_line, language, metadata, embedding, vector_space_id)
					SELECT id || '-2', content, source, start_line, end_line, language, metadata, embedding, 'z/space' FROM chunks LIMIT 1`)
				return err
			})
			check(t, err, "golem: refusing to publish an unusable index (sources=1, vector spaces=[test/space z/space], legacy=false); a generation must keep at least one source", nil,
				"refusing to publish an unusable index (sources=1, vector spaces=2, legacy=false); a generation must keep at least one source")
		})
		t.Run("incomplete legacy index", func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "ws.db")
			if err := os.WriteFile(dbPath, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:legacy")
			check(t, err, fmt.Sprintf(`golem: incomplete legacy index for %q (database=true metadata=false); run "golem index -full" to rebuild`, dbPath), nil,
				"incomplete legacy index (database=true metadata=false); "+full)
		})
		t.Run("legacy write-ahead log", func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "ws.db")
			for _, p := range []string{dbPath, sidecarPath(dbPath), dbPath + "-wal"} {
				if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := resolveActiveGeneration(context.Background(), dbPath, "workspace:legacy")
			check(t, err, fmt.Sprintf(`golem: legacy index %q has an unapplied write-ahead log from an interrupted writer; run "golem index -full" to rebuild`, dbPath), nil,
				"the legacy index has an unapplied write-ahead log from an interrupted writer; "+full)
		})
		t.Run("unsupported embedding format", func(t *testing.T) {
			baseDB := filepath.Join(t.TempDir(), "ws.db")
			gen := seedPublishedGeneration(t, baseDB, strings.Repeat("a", 32), "workspace:k", "test/space")
			db, err := sql.Open("sqlite", gen.dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`UPDATE chunks SET embedding = '[0.5,0.25]'`); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			err = validateGenerationDatabase(context.Background(), gen, false)
			check(t, err, fmt.Sprintf("golem: generation database embedding format %q is unsupported; rebuild as %s", rag.EmbeddingFormatLegacyJSON, rag.EmbeddingFormatPackedFloat32), nil,
				"the index database's embedding format is unsupported; rebuild as "+rag.EmbeddingFormatPackedFloat32)
		})
		t.Run("no indexable content", func(t *testing.T) {
			check(t, noIndexableContent(), errors.New("file produced no indexable content").Error(), nil, "the file produced no indexable content")
		})
	})

	t.Run("audit flags", func(t *testing.T) {
		const marks = "a\u0301\u0302\u0303"
		parseErr := func(args ...string) error {
			_, err := parseAuditFlags(args, io.Discard)
			switch err.(type) {
			case *auditFlagError, *auditFlagWrapError:
			default:
				t.Fatalf("parseAuditFlags(%q) = %T %v, want a golem audit flag type", args, err, err)
			}
			return err
		}
		envChild := agentflow.ValidateEnvNames([]string{"NAME=x"})
		for _, tc := range []struct {
			name  string
			err   error
			old   error
			human string
		}{
			{"flags", parseErr("-wat"), fmt.Errorf("golem audit: %w", errors.New(flagParseFailure(1))),
				flagParseFailure(1)},
			{"positional", parseErr("x", "y"), fmt.Errorf("golem audit: %d unexpected positional argument(s)", 2),
				"2 unexpected positional argument(s)"},
			{"empty root", parseErr("-root="), fmt.Errorf("golem audit: -root requires a non-empty value"), "-root requires a non-empty value"},
			{"empty scope", parseErr("-scope="), fmt.Errorf("golem audit: -scope requires a non-empty value"), "-scope requires a non-empty value"},
			{"empty source", parseErr("-agentflow-src="), fmt.Errorf("golem audit: -agentflow-src requires a non-empty value"), "-agentflow-src requires a non-empty value"},
			{"agentflow env", parseErr("-agentflow-env", "NAME=x"), fmt.Errorf("golem audit: -agentflow-env: %w", envChild),
				"-agentflow-env entry 1 is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names"},
			{"scope", parseErr("-scope", marks), fmt.Errorf("golem audit: invalid -scope %q (want all, workspace, memory, proofs, or decisions)", marks),
				`invalid -scope "a` + "\u0301\u0302" + `\u0303" (want all, workspace, memory, proofs, or decisions)`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.err.Error() != tc.old.Error() {
					t.Errorf("Error() = %q, want %q", tc.err, tc.old)
				}
				_, has := tc.err.(interface{ Unwrap() error })
				_, wantHas := tc.old.(interface{ Unwrap() error })
				if has != wantHas {
					t.Errorf("%T: Unwrap method %t, want %t as the replaced text had", tc.err, has, wantHas)
				}
				got, want := errors.Unwrap(tc.err), errors.Unwrap(tc.old)
				if (got == nil) != (want == nil) || got != nil && got.Error() != want.Error() {
					t.Errorf("unwrap = %v, want %v", got, want)
				}
				if errors.Is(tc.err, flag.ErrHelp) || exitCodeFor(tc.err) != 1 {
					t.Error("consumer targets or the exit code changed")
				}
				if got := describeFailure(tc.err).line("x"); got != tc.human {
					t.Errorf("human = %q, want %q", got, tc.human)
				}
			})
		}
		if _, err := parseAuditFlags([]string{"-h"}, io.Discard); err != flag.ErrHelp {
			t.Errorf("help = %v, want flag.ErrHelp itself", err)
		}
	})

	t.Run("index path", func(t *testing.T) {
		root := t.TempDir()
		_, _, err := indexDBPathForWorkspace(func(string) string { return "" }, root)
		var typed *dataPathError
		const old = "golem: cannot locate session data dir (HOME and XDG_DATA_HOME unset)"
		if !errors.As(err, &typed) || err.Error() != old || errors.Unwrap(err) == nil || errors.Unwrap(err).Error() != old {
			t.Fatalf("no data dir = %#v (%v), want a *dataPathError reading %q over its cause", err, err, old)
		}
		if !errors.Is(err, datadir.ErrNoDataDir) || errors.Is(err, pathguard.ErrInsideRoot) || exitCodeFor(err) != 1 ||
			storeIssueFor(os.Getenv, root, featureAutoIndex, "", err).cause != storeNoDataDir {
			t.Error("consumer targets or the exit code changed")
		}
		if got := describeFailure(err).line("x"); got != "the data directory could not be found; set HOME or XDG_DATA_HOME to an absolute path, then run golem again" {
			t.Errorf("human = %q", got)
		}
		getenv := testGetenv(root + "/data")
		path, _, err := indexDBPath(getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = indexDBPathForWorkspace(getenv, root)
		inside := validatePathOutsideWorkspace(path, root)
		if !errors.As(err, &typed) || typed.path != path || err.Error() != inside.Error() || errors.Unwrap(err).Error() != inside.Error() {
			t.Fatalf("inside = %#v (%v), want a *dataPathError reading %q over its cause", err, err, inside)
		}
		if !errors.Is(err, pathguard.ErrInsideRoot) || errors.Is(err, datadir.ErrNoDataDir) ||
			storeIssueFor(getenv, root, featureAutoIndex, path, err).cause != storeDataDirInside {
			t.Error("consumer targets changed")
		}
		// A path with no credential-shaped name keeps its cleaned bytes.
		if got, want := describeFailure(err).line("x"), dataPathFact(path)+" resolves inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"; got != want {
			t.Errorf("human = %q, want %q", got, want)
		}
	})

	t.Run("embedding chain", func(t *testing.T) {
		for _, tc := range []struct {
			cfg        *config.Config
			old, human string
		}{
			{nil, "no provider configured for embeddings", "no provider configured for embeddings"},
			{&config.Config{}, "no embedding model configured (set defaults.embedding in models.json)",
				"no embedding model configured; set defaults.embedding in models.json"},
		} {
			_, err := embeddingChain(tc.cfg)
			if _, ok := err.(*indexRefusalError); !ok || err.Error() != tc.old || errors.Unwrap(err) != nil || exitCodeFor(err) != 1 {
				t.Errorf("err = %T %q, want an *indexRefusalError reading %q with no chain", err, err, tc.old)
			}
			if got := describeFailure(err).line("x"); got != tc.human {
				t.Errorf("human = %q, want %q", got, tc.human)
			}
		}
		// A resolution failure keeps its %w chain; its text is config's.
		cfg := &config.Config{Defaults: map[string]string{"embedding": "missing"}}
		_, err := embeddingChain(cfg)
		_, child := cfg.RoleFallbackChain("embedding")
		if err == nil || child == nil || err.Error() != "resolve embedding chain: "+child.Error() || errors.Unwrap(err) == nil || errors.Unwrap(err).Error() != child.Error() {
			t.Errorf("err = %v, want the resolution error wrapped", err)
		}
	})
}

// TestSentinelTableComplete: every sentinel golem matches reads a fixed
// sentence, matched by type, never by its text.
func TestSentinelTableComplete(t *testing.T) {
	for _, s := range []error{
		agent.ErrContextExhausted, golemruntime.ErrInvalidRequest, golemruntime.ErrRunConflict, golemruntime.ErrClosed,
		golemruntime.ErrSessionPersistence, agent.ErrAdvisoryBlocked,
		&agent.BlockedError{Hook: agent.HookOutput, Findings: []agent.Finding{{Interceptor: "i", Rule: "r", Verdict: agent.VerdictBlock, Detail: hostileText}}},
		provider.ErrBudgetExceeded, provider.ErrBudgetAdaptationRequired, provider.ErrAllBreakersOpen, provider.ErrNoViableCandidate,
		provider.ErrRouterClosed, provider.ErrProviderMismatch, provider.ErrContentDenied, provider.ErrDestinationInvalid,
		agenttools.ErrSandboxPolicy, errInterruptedUndoPending, errCheckpointLeaseHeld,
		memory.ErrNotFound, memory.ErrAmbiguous, memory.ErrBadScope, memory.ErrRecordIntegrity, memory.ErrRecordNotFound, memory.ErrBadPromotion,
		conversation.ErrNotFound, &agentflow.EnvNotSetError{Name: "API_TOKEN"}, analysis.ErrSupportVerifyMalformed, rag.ErrDocumentChanged,
	} {
		got, ok := sentinelText(fmt.Errorf("%s: %w", hostileText, s))
		if !ok || got == "" {
			t.Errorf("sentinelText(%v) = %q, %v; want a sentence", s, got, ok)
		}
		assertNoHostile(t, got)
	}
	if got, _ := sentinelText(agent.ErrContextExhausted); !strings.Contains(got, "/compact or /new") {
		t.Errorf("context exhausted = %q, want the /compact or /new repair", got)
	}
	if got, _ := sentinelText(fmt.Errorf("rag: commit: %w", rag.ErrDocumentChanged)); got != "the managed source changed; retry" {
		t.Errorf("document changed = %q, want the retry sentence", got)
	}
	if got, _ := sentinelText(provider.ErrNoViableCandidate); got != noViableText {
		t.Errorf("no viable candidate = %q, want %q", got, noViableText)
	}
	if _, ok := sentinelText(errors.New(hostileText)); ok {
		t.Error("an unrecognized error matched a sentinel")
	}
	ruleless := &agent.BlockedError{Hook: agent.HookToolCall, Findings: []agent.Finding{{Interceptor: "egress", Verdict: agent.VerdictBlock}}}
	if got, _ := sentinelText(ruleless); got != "tool_call blocked by interceptor egress" {
		t.Errorf("rule-less block = %q, want no empty rule", got)
	}
}

// screenedField redacts a credential whatever escaping does to its boundary:
// the sandbox note and golem's data paths both go through it (#917 B2). A
// tab or escape before a token hides it from a scan of the cleaned spelling.
func TestScreenedFieldBothSpellings(t *testing.T) {
	secret := secretTestValue()
	for _, tc := range []struct{ name, raw, want string }{
		{"tab", "held back new git metadata: a\t" + secret + "/.git", `held back new git metadata: a\t[REDACTED_SECRET]/.git`},
		{"escape", "a\x1b" + secret, `a\x1b[REDACTED_SECRET]`},
		{"newline", "a\n" + secret, `a\n[REDACTED_SECRET]`},
		{"plain", "a " + secret, "a [REDACTED_SECRET]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, got := range map[string]string{
				"sandboxNoteText": sandboxNoteText(tc.raw),
				"dataPathField":   dataPathField(tc.raw),
			} {
				if got != tc.want || strings.Contains(got, secret[3:]) {
					t.Errorf("%s(%q) = %q, want %q", name, tc.raw, got, tc.want)
				}
			}
		})
	}
}

// TestDataPathFactBounded: a failure fact's data path is screened, then kept
// within the field cap without cutting a path partway (#917 I5): a long path
// prints as "…" and its file name, a long file name as a fixed description.
// dataPathField stays whole for the success lines that name a kept path.
func TestDataPathFactBounded(t *testing.T) {
	long := "/" + strings.Repeat("d", 120) + "/golem/signing/agent-ed25519.pem"
	short := "/home/u/.local/share/golem/checkpoints.db"
	secret := secretTestValue()
	for _, tc := range []struct{ name, path, want string }{
		{"short", short, short},
		{"long folder", long, "…/agent-ed25519.pem"},
		{"long folder with a secret", "/" + secret + "/" + strings.Repeat("d", 120) + "/telemetry.jsonl", "…/telemetry.jsonl"},
		{"secret in a short path", "/home/" + secret + "/golem/traces", "/home/[REDACTED_SECRET]/golem/traces"},
		{"long file name", "/tmp/" + strings.Repeat("f", 120), "(a path too long to show)"},
		// filepath.Base of both forms: a trailing separator keeps the name.
		{"trailing separator", "/" + strings.Repeat("d", 120) + "/cache/", "…/cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := dataPathFact(filepath.FromSlash(tc.path)); got != filepath.FromSlash(tc.want) {
				t.Errorf("dataPathFact = %q, want %q", got, tc.want)
			}
		})
	}
	if got := dataPathField(long); got != long {
		t.Errorf("dataPathField cut a path: %q", got)
	}
	// A credential assignment whose value runs across the last separator
	// (#917 NB1): the screen redacts it on the whole path, and the last
	// element alone holds no key, so it would pass a screen of its own.
	assign, err := secrettest.Generate("assignment", map[string]string{"key": "token", "len": "32", "seed": "917-nb1"})
	if err != nil {
		t.Fatal(err)
	}
	value := strings.TrimPrefix(assign, "token=")
	split := "/" + strings.Repeat("d", 110) + "/token=" + value[:16] + "/" + value[16:]
	if got := dataPathFact(filepath.FromSlash(split)); got != "(a path too long to show)" {
		t.Errorf("dataPathFact over a split assignment = %q, want the fixed description", got)
	}
	for _, part := range []string{value[:16], value[16:]} {
		if strings.Contains(dataPathFact(filepath.FromSlash(split)), part) {
			t.Errorf("the fact holds part of the value: %q", part)
		}
	}
	// A bearer token behind an earlier, rejected "Bearer" body that runs over
	// the separator and the next element's "Bearer" label (#917 round 3). The
	// whole-path scan used to step past that label, so only the element's own
	// screen found the token; since #934 both find it. Its body may cross a
	// "/", so this is POSIX-only.
	if filepath.Separator != '/' {
		return
	}
	low, err := secrettest.Generate("bearer", map[string]string{"len": "8", "entropy": "low", "seed": "917-r3-low"})
	if err != nil {
		t.Fatal(err)
	}
	high, err := secrettest.Generate("bearer", map[string]string{"len": "32", "entropy": "high", "seed": "917-r3-high"})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimPrefix(high, "Bearer ")
	bearer := "/" + strings.Repeat("d", 110) + "/" + low + "/" + high
	if strings.Contains(dataPathField(bearer), token) {
		t.Errorf("fixture %q: the whole-path screen left the token behind the earlier label", bearer)
	}
	if screenedField(high) == displayField(high) {
		t.Fatalf("fixture %q: the element's own screen does not find the token", bearer)
	}
	if got := dataPathFact(bearer); got != "(a path too long to show)" || strings.Contains(got, token) {
		t.Errorf("dataPathFact over a bearer token behind an earlier label = %q, want the fixed description", got)
	}
}

// The tools package quotes a name holding whitespace, a quote, a backslash or
// a non-graphic rune (strconv.QuoteToGraphic), so the note golem receives
// spells a tab before a token as backslash-t, gluing the "t" to it. A note
// with a finding in its bytes, its displayed form, a quoted name's spelling
// or a name read back has every quoted name withheld whole, a held name the
// note proves golem's keeping golem's suffix; a clean note keeps its bytes
// and nothing in it is redacted, and a name cut short or holding a spelling
// that does not decode is still screened (#917 K9).
func TestSandboxNoteQuotedNames(t *testing.T) {
	secret := secretTestValue()
	const lead, tail = "held back new git metadata: ", " (rename it back to restore)"
	const cutTail = "…[cut] (its name now ends in .golem-held-1a2b3c4d; rename it back to restore)"
	const checkLead, checkTail = "WARNING: could not check ", " for new git metadata (it could not be read); do not run git in it or below it until you have checked it"
	// A synthetic assignment value whose spelling carries an escaped tab.
	const crossHead, crossRest = "Ab3dEf7GhIjKl9MnOpQrS", "Tu8VwXyZ1a2B3c4D5e"
	const crossTab = crossHead + `\t` + crossRest
	// A combining-mark flood: displayField escapes every mark after the
	// second on a letter.
	var flood strings.Builder
	flood.WriteString("e")
	for i := range 54 {
		flood.WriteRune([]rune("\u0301\u0302\u0303\u0304\u0306\u0307\u0308")[i%7])
	}
	for _, tc := range []struct{ name, note, want string }{
		// The held name keeps golem's suffix, the handle for finding it.
		{"tab", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d"` + tail},
		{"held name with a collision number", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4d-2"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d-2"` + tail},
		// Inside a folder an earlier run held, only the name's own last
		// suffix is golem's handle for this rename.
		{"held name inside a held folder", lead + `"a\t` + secret + `.golem-held-aaaaaaaa/.git" → "a\t` + secret + `.golem-held-aaaaaaaa/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d"` + tail},
		// A tail that only looks like golem's suffix is the command's text.
		{"look-alike suffix", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-` + secret + `"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		{"look-alike suffix, not hex", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4g"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		// renameAside tries 100 names, numbering the second to the last 2
		// to 100: -1 and -101 are never golem's.
		{"last collision number", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4d-100"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d-100"` + tail},
		{"collision number past renameAside's range", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4d-101"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		{"collision number renameAside never gives", lead + `"a\t` + secret + `/.git" → "a\t` + secret + `/.git.golem-held-1a2b3c4d-1"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		// The suffix is golem's only on a held name that is the name before
		// it plus the suffix; elsewhere the command chose those bytes.
		{"held name that is not the first plus the suffix", lead + `"a\t` + secret + `/.git" → "b\t` + secret + `/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		{"one name with a look-alike suffix", checkLead + `"a\t` + secret + `.golem-held-deadbeef"` + checkTail,
			checkLead + `"[REDACTED_SECRET]"` + checkTail},
		// A value that is long enough to be one only once displayField
		// escapes its third combining mark.
		{"finding only once displayed", checkLead + `"a token=Ab3dEf7Gh` + "e\u0301\u0302\u0303" + `/x y"` + checkTail,
			checkLead + `"[REDACTED_SECRET]"` + checkTail},
		{"newline", lead + `"a\n` + secret + `/.git"`, lead + `"[REDACTED_SECRET]"`},
		{"escape", lead + `"a\x1b` + secret + `/.git"`, lead + `"[REDACTED_SECRET]"`},
		// The spelling itself holds a finding: the name is withheld whole.
		{"quote", lead + `"a\"` + secret + `/.git"`, lead + `"[REDACTED_SECRET]"`},
		{"backslash", lead + `"a\\` + secret + `/.git"`, lead + `"[REDACTED_SECRET]"`},
		// The spelling's finding runs across an escaped tab that the decoded
		// name splits at: redacting in decoded space would print the rest.
		{"value across an escape", lead + `"a/token=` + crossTab + `/.git"` + tail, lead + `"[REDACTED_SECRET]"` + tail},
		{"cut name whose spelling holds a finding", "held back new git metadata at " + `"a\"` + secret + `/` + strings.Repeat("x", 20) + cutTail,
			"held back new git metadata at " + `"[REDACTED_SECRET]` + cutTail},
		{"clean name keeps its bytes", lead + `"a\tb/.git" → "a\tb/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"a\tb/.git" → "a\tb/.git.golem-held-1a2b3c4d"` + tail},
		{"cut name", "held back new git metadata at " + `"a\t` + secret + `/` + strings.Repeat("x", 20) + cutTail,
			"held back new git metadata at " + `"[REDACTED_SECRET]` + cutTail},
		{"cut inside an escape", "held back new git metadata at " + `"a\t` + secret + `/x\x1` + cutTail,
			"held back new git metadata at " + `"[REDACTED_SECRET]` + cutTail},
		{"clean cut name keeps its bytes", "held back new git metadata at " + `"a\tb/x\x1` + cutTail,
			"held back new git metadata at " + `"a\tb/x\x1` + cutTail},
		// A cut right after a lone backslash: the cut marker survives whole.
		{"cut after a lone backslash", "held back new git metadata at " + `"a\t` + secret + `/x\` + cutTail,
			"held back new git metadata at " + `"[REDACTED_SECRET]` + cutTail},
		{"spelling that does not decode", lead + `"a\q` + secret + `/.git"`, lead + `"[REDACTED_SECRET]"`},
		// A quoted value that opens in the first name and closes in the
		// second, whose own finding alone would withhold only that name.
		// The second is not the first plus the suffix, so it keeps none.
		{"value across both names", lead + `"a token='` + crossHead + `/.git" → "` + crossRest + `' ` + secret + `/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET]"` + tail},
		// Only the whole note's scan sees that value: neither name holds a
		// finding of its own. Here the held name is the first plus the
		// suffix, as renameAside makes it.
		{"value across both clean names", lead + `"a token='` + crossHead + `/.git" → "a token='` + crossHead + `/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d"` + tail},
		// Only the note as it arrived shows that value: displayField escapes
		// the mark flood, and the escapes thin it below a credential's mix.
		{"value seen only before display", lead + `"a token='` + crossHead + flood.String() + `/.git" → "a token='` + crossHead + flood.String() + `/.git.golem-held-1a2b3c4d"` + tail,
			lead + `"[REDACTED_SECRET]" → "[REDACTED_SECRET].golem-held-1a2b3c4d"` + tail},
		// Only the spelling's scan sees it: in the note the opening quote
		// makes the key look quoted, and read back the tab leaves a value
		// too short to be one.
		{"key at a name's start", lead + `"token=` + crossHead[:14] + `\t` + crossRest + ` x/.git"` + tail, lead + `"[REDACTED_SECRET]"` + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sandboxNoteText(tc.note)
			if got != tc.want || strings.Contains(got, secret[3:]) || strings.Contains(got, crossHead[:6]) || strings.Contains(got, crossRest[:6]) {
				t.Errorf("sandboxNoteText(%q)\n = %q\nwant %q", tc.note, got, tc.want)
			}
			// No partial redaction inside quotes: either no quoted span holds
			// one, or every quoted span is a placeholder (with golem's suffix
			// or its cut marker).
			partial, whole := false, true
			for rest := got; ; {
				i := strings.IndexByte(rest, '"')
				if i < 0 {
					break
				}
				_, n, closed := readQuoted(rest[i+1:])
				spelling := strings.TrimSuffix(rest[i+1:i+1+n], `"`)
				if !closed {
					spelling = rest[i+1 : i+1+n]
				}
				after, held := strings.CutPrefix(spelling, withheldName)
				held = held && (closed && heldSuffix.FindString(after) == after || !closed && strings.HasPrefix(after, sandboxNoteCut))
				partial, whole = partial || strings.Contains(spelling, "[REDACTED"), whole && held
				rest = rest[i+1+n:]
			}
			if partial && !whole {
				t.Errorf("sandboxNoteText(%q) = %q redacts part of a quoted name", tc.note, got)
			}
		})
	}
	// A lone backslash before the cut marker reads as a space; the marker's
	// first byte is not skipped with it, so the name read back stays whole.
	if v, n, closed := readQuoted(`x\` + sandboxNoteCut); v != "x "+sandboxNoteCut || n != len(`x\`+sandboxNoteCut) || closed {
		t.Errorf("readQuoted after a lone backslash = %q, %d, %v", v, n, closed)
	}
	// The tools package's spelling of a name is strconv.QuoteToGraphic's.
	if q := strconv.QuoteToGraphic("a\t" + secret); q != `"a\t`+secret+`"` {
		t.Fatalf("QuoteToGraphic spelling = %q", q)
	}
}

// A field of user or file text is capped before it is interpolated, so the
// repair after it prints whole; Error() keeps every byte (#917 spec §5.2).
func TestFieldCapsKeepRepairs(t *testing.T) {
	flood := strings.Repeat("a", 1000) + hostileText
	quoted := `"` + strings.Repeat("a", fieldCapRunes-1) + fieldEllipsis + `"`
	t.Run("cut after a whole rune", func(t *testing.T) {
		for _, tc := range []struct{ got, want string }{
			{cappedField(strings.Repeat("b", fieldCapRunes)), strings.Repeat("b", fieldCapRunes)},
			{cappedField(strings.Repeat("b", fieldCapRunes+1)), strings.Repeat("b", fieldCapRunes-1) + fieldEllipsis},
			{cappedField(strings.Repeat("\x1b", 50)), strings.Repeat(`\x1b`, 24) + fieldEllipsis},
			{cappedQuotedField(strings.Repeat(`"`, 80)), `"` + strings.Repeat(`\"`, 49) + fieldEllipsis + `"`},
			{cappedQuotedField("ok"), `"ok"`},
		} {
			if tc.got != tc.want {
				t.Errorf("got %q, want %q", tc.got, tc.want)
			}
		}
	})
	_, toolErr := newAllowToolSet([]string{flood})
	want := strings.Join(allowToolNames, ", ")
	modelErr := &modelSetError{selector: flood, provider: flood}
	ambiguous := &modelSetError{selector: flood, providers: []string{flood, "b"}}
	for _, tc := range []struct {
		name, got, want string
		err             error
		oldError        string
	}{
		{"allow-tool", describeFailure(toolErr).line("x"), "unknown -allow-tool " + quoted + " (want one of: " + want + ")",
			toolErr, fmt.Sprintf("golem: unknown -allow-tool %q (want one of: %s)", flood, want)},
		{"model set provider", describeFailure(modelErr).line("x"), quoted + " has no model id after provider " + quoted + "; use provider/model",
			modelErr, fmt.Sprintf("golem: /model set %s: empty model id after provider %s; use provider/model", quotedField(flood), quotedField(flood))},
		{"model set providers", describeFailure(ambiguous).line("x"),
			quoted + " is ambiguous with 2 providers configured (" + strings.Repeat("a", fieldCapRunes-1) + fieldEllipsis + "); use provider/model",
			ambiguous, fmt.Sprintf("golem: /model set %s: ambiguous with 2 providers configured (%s); use provider/model", quotedField(flood), displayField(flood+", b"))},
		{"editor", editFailureText(&editorStartError{name: flood, cause: exec.ErrNotFound}), "editor " + quoted + " could not be started", nil, ""},
		{"session flag", partsText(invalidSessionProblem(flood).headline), "-session " + quoted + " is not a valid session id", nil, ""},
		// 80 runes of quotes and backslashes print as 160: the width is the
		// escaped form's.
		{"session flag of quotes and backslashes", partsText(invalidSessionProblem(strings.Repeat(`"\`, 40)).headline),
			`-session "` + strings.Repeat(`\"\\`, 24) + `\"` + fieldEllipsis + `" is not a valid session id`, nil, ""},
		{"session flag of quotes at the cap", partsText(invalidSessionProblem(strings.Repeat(`"`, fieldCapRunes/2)).headline),
			`-session "` + strings.Repeat(`\"`, fieldCapRunes/2) + `" is not a valid session id`, nil, ""},
		{"session flag of letters at the cap", partsText(invalidSessionProblem(strings.Repeat("a", fieldCapRunes)).headline),
			"-session " + strings.Repeat("a", fieldCapRunes) + " is not a valid session id", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("line = %q\nwant   %q", tc.got, tc.want)
			}
			if tc.err != nil && tc.err.Error() != tc.oldError {
				t.Errorf("Error() = %q, want %q", tc.err.Error(), tc.oldError)
			}
			assertNoHostile(t, tc.got)
		})
	}
	t.Run("stop", func(t *testing.T) {
		var out strings.Builder
		renderJobStopResult(&out, flood, agenttools.JobStatus{}, errors.New(hostileText))
		if want := "stop failed: job " + quoted + " could not be stopped; /jobs lists the handles\n"; out.String() != want {
			t.Errorf("line = %q, want %q", out.String(), want)
		}
	})
	t.Run("audit scope", func(t *testing.T) {
		var out, errOut strings.Builder
		_ = runAuditWith(t.Context(), []string{"-scope", flood}, &out, &errOut, auditScanners{})
		if want := "golem audit: invalid -scope " + quoted + " (want all, workspace, memory, proofs, or decisions)\n"; errOut.String() != want {
			t.Errorf("stderr = %q, want %q", errOut.String(), want)
		}
	})
	t.Run("destination", func(t *testing.T) {
		raw := "https://x.invalid/" + strings.Repeat("a", 200)
		denied := &provider.DestinationDeniedError{Provider: "p", Purpose: "agent", Destination: admDest(t, "p", raw)}
		long := &admissionDeniedError{denied: denied, allow: "p/" + raw}
		line := describeFailure(long).line("x")
		head, repair, ok := strings.Cut(line, " not admitted for agent; ")
		if !ok || utf8.RuneCountInString(head) > len("destination ")+fieldCapRunes || !strings.HasSuffix(head, fieldEllipsis) ||
			repair != `pass -allow-destination with this provider's name and canonical base URL ("<provider>/<base URL>") to permit it` {
			t.Errorf("line = %q; want the destination capped and the flag's form, not a cut value", line)
		}
		if want := fmt.Sprintf("%s; pass -allow-destination %q to permit it", denied.Error(), "p/"+raw); long.Error() != want {
			t.Errorf("Error() = %q, want %q", long.Error(), want)
		}
		short := &admissionDeniedError{denied: denied, allow: "p/https://x.invalid"}
		if got := short.repair(); got != `pass -allow-destination "p/https://x.invalid" to permit it` {
			t.Errorf("short repair = %q", got)
		}
	})
}

// listingProvider lists chat models with the context windows given; it
// answers nothing, which is enough to route.
type listingProvider struct {
	*routingEmbedProvider
	name  string
	infos []provider.ModelInfo
}

func (p *listingProvider) Name() string                      { return p.name }
func (p *listingProvider) Capabilities() provider.Capability { return provider.CapChat }
func (p *listingProvider) Models(context.Context) ([]provider.ModelInfo, error) {
	return p.infos, nil
}

// The router's budget and breaker refusals, produced by a real router in
// each mix of a paused candidate and one with no context window, read a
// sentence true for that mix (#917 L1): the paused 262,144-token model fits
// the request, so no sentence may say none fits, nor that all are paused.
func TestRouterRefusalSentences(t *testing.T) {
	providers := provider.NewRegistry()
	chat := []string{"chat"}
	for _, p := range []*listingProvider{
		{routingEmbedProvider: &routingEmbedProvider{}, name: "down", infos: []provider.ModelInfo{
			{Name: "a", Capabilities: chat, ContextWindow: 262_144}, {Name: "b", Capabilities: chat, ContextWindow: 262_144}}},
		{routingEmbedProvider: &routingEmbedProvider{}, name: "test", infos: []provider.ModelInfo{{Name: "nowin", Capabilities: chat}}},
	} {
		if err := providers.Register(p); err != nil {
			t.Fatal(err)
		}
		if err := providers.RefreshModels(t.Context(), p.name); err != nil {
			t.Fatal(err)
		}
	}
	models, err := provider.NewModelRegistry(providers, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := provider.NewRouter(models, providers)
	t.Cleanup(func() { _ = r.Close() })
	for range 3 {
		r.RecordFailure(provider.ModelKey{Provider: "down", Model: "a"}, &provider.HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"})
	}
	const (
		budget  = "a candidate model's context window is missing or too small for the request, and no other model could take it; check context_window in models.json"
		breaker = "a candidate model is paused after repeated failures, and no other model could take the request; try again shortly"
	)
	for _, tc := range []struct {
		name     string
		chain    []string
		strict   bool
		sentinel error
		want     string
	}{
		{"global, paused and windowless", nil, false, provider.ErrBudgetExceeded, budget},
		{"configured paused, tail windowless", []string{"down/a"}, false, provider.ErrAllBreakersOpen, breaker},
		{"configured windowless, tail paused", []string{"test/nowin"}, false, provider.ErrBudgetExceeded, budget},
		{"strict chain, paused and windowless", []string{"down/a", "down/b", "test/nowin"}, true, provider.ErrNoViableCandidate, "no configured model could take the request"},
		{"strict chain, all paused", []string{"down/a", "down/b"}, true, provider.ErrAllBreakersOpen, breaker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Route(t.Context(), provider.RoutingRequest{
				UseCase: "chat", RequiredCaps: provider.CapChat, PreferredChain: tc.chain, StrictChain: tc.strict,
				Messages: []provider.ChatMessage{{Role: "user", Content: strings.Repeat("x ", 20_000)}},
			})
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("Route error = %v, want errors.Is %v", err, tc.sentinel)
			}
			if got := describeFailure(err).line("x"); got != tc.want {
				t.Errorf("line = %q\nwant   %q", got, tc.want)
			}
		})
	}
}

func TestDescribeFailureProtocolSentinels(t *testing.T) {
	for _, s := range protocolSentinelSentences {
		t.Run(s.err.Error(), func(t *testing.T) {
			wrapped := fmt.Errorf("%s: %w", hostileText, s.err)
			got := describeFailure(wrapped).line("x")
			assertNoHostile(t, got)
			if got != s.text {
				t.Errorf("describeFailure(direct) = %q, want %q", got, s.text)
			}
			exhausted := provider.NewChainExhaustedError([]error{wrapped})
			gotEx := describeFailure(exhausted).line("x")
			assertNoHostile(t, gotEx)
			if gotEx != s.text {
				t.Errorf("describeFailure(chain exhausted) = %q, want %q", gotEx, s.text)
			}
		})
	}

	// Transport/cancel precedence: a timeout, cancel, or TCP reset during a
	// 2xx JSON body decode must keep its cancel/transport cause rather than
	// blaming malformed JSON.
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			name: "openaicompat decode canceled",
			err:  fmt.Errorf("%w: %w", openaicompat.ErrDecodeResponse, context.Canceled),
			want: "interrupted",
		},
		{
			name: "openaicompat decode timed out",
			err:  fmt.Errorf("%w: %w", openaicompat.ErrDecodeResponse, context.DeadlineExceeded),
			want: "timed out",
		},
		{
			name: "ollama decode transport reset",
			err:  fmt.Errorf("%w: %w", ollama.ErrDecodeResponse, &net.OpError{Op: "read", Net: "tcp", Err: errors.New(hostileText)}),
			want: "no response",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := describeFailure(tc.err).line("x")
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("line = %q, want %q", got, tc.want)
			}
		})
	}
}
