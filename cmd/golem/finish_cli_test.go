package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestFinishCLIMatchesMain pins main's final writer (#917): every exit path
// writes its bytes and returns today's code; an error golem cannot name reads
// "golem stopped".
func TestFinishCLIMatchesMain(t *testing.T) {
	plain := errors.New("boom")
	cases := []struct {
		name string
		err  error
		want string
		code int
	}{
		{"nil", nil, "", 0},
		{"help", flag.ErrHelp, "", 0},
		{"wrapped help", fmt.Errorf("x: %w", flag.ErrHelp), "", 0},
		{"status exit with diagnostic", &agentflowStatusExit{code: 3, diagnostic: "state odd"}, "golem: state odd\n", 3},
		{"status exit without diagnostic", &agentflowStatusExit{code: 2}, "", 2},
		{"audit exit", newAuditExitError(1), "", 1},
		{"index failed", errIndexFailed, "", 1},
		{"one-shot failed", errOneShotFailed, "", 1},
		{"agentflow task failed", errAgentflowTaskFailed, "", 1},
		{"source failed", errSourceFailed, "", 1},
		{"reported models cancellation", &reportedModelsCancellation{}, "", 1},
		{"unrecognized", plain, "golem: golem stopped\n", 1},
		{"usage error", wrapUsageError(plain), "golem: golem stopped\n", 2},
		{"golem facts", errors.Join(plain, newUsageError([]string{"-p requires a non-empty prompt"}, "golem: -p requires a non-empty prompt")),
			"golem: -p requires a non-empty prompt\n", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			code := finishCLI(tc.err, fatalContext{}, &buf)
			if code != tc.code || buf.String() != tc.want {
				t.Errorf("finishCLI = (%d, %q), want (%d, %q)", code, buf.String(), tc.code, tc.want)
			}
		})
	}
}

// admissionEdges917 is one uncovered remote agent destination.
func admissionEdges917(t *testing.T) []provider.DestinationEdge {
	return []provider.DestinationEdge{{Purpose: "agent", Destination: admDest(t, "cloud", "https://x.invalid/v1")}}
}

// TestConsentDiscardFinalLine: the interactive admission error, whose render
// error holds the marker, joined with a failed typed-ahead discard, prints the
// denial, the consent sentence and the discard sentence on main's one line.
func TestConsentDiscardFinalLine(t *testing.T) {
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate: provider.NewDestinationGate(), Edges: admissionEdges917(t), Interactive: true,
		PromptYN: (&fakePrompt{answer: true}).ask, Out: hostileWriter{},
	})
	if err != nil {
		t.Fatal(err)
	}
	consent := adm.ensure(t.Context())
	if !errors.Is(consent, errConsentNotShown) || !strings.Contains(consent.Error(), hostileMarker) {
		t.Fatalf("ensure = %v, want a consent surface not shown with the render error", consent)
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	joined := discardIfConsentNotShown(consent, stdin, func(int) bool { return true }, func(*os.File) error { return errors.New(hostileText) })
	var buf bytes.Buffer
	code := finishCLI(joined, fatalContext{}, &buf)
	const want = "golem: destination cloud/https://x.invalid/v1 not admitted for agent; the question could not be shown, so no answer was accepted; typed-ahead input could not be discarded and may reach the shell\n"
	if code != 1 || buf.String() != want {
		t.Errorf("finishCLI = (%d, %q), want (1, %q)", code, buf.String(), want)
	}
}

// TestDenialRepairFinalLine: the noninteractive admission error prints the
// denial and its -allow-destination repair on main's one line, as a run error
// and as the headless usage error that wraps it.
func TestDenialRepairFinalLine(t *testing.T) {
	adm, _ := newTestAdmission(t, admissionEdges917(t), nil, false, &fakePrompt{})
	denied := adm.ensure(t.Context())
	const want = `golem: destination cloud/https://x.invalid/v1 not admitted for agent; pass -allow-destination "cloud/https://x.invalid/v1" to permit it` + "\n"
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"run error", denied, 1},
		{"headless usage error", wrapUsageError(denied), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			code := finishCLI(tc.err, fatalContext{}, &buf)
			if code != tc.code || buf.String() != want {
				t.Errorf("finishCLI = (%d, %q), want (%d, %q)", code, buf.String(), tc.code, want)
			}
		})
	}
}

// TestFatalFactsBranch: main's line prints golem's facts when the failure view
// vouches for them, whatever rides beside; an error golem cannot name reads
// "golem stopped", never its own text.
func TestFatalFactsBranch(t *testing.T) {
	facts := newUsageError([]string{"-p requires a non-empty prompt"}, "golem: -p requires a non-empty prompt")
	canary := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: "canary", Verdict: agent.VerdictAbort, Detail: hostileText}}}
	for _, tc := range []struct {
		name string
		err  error
		want string
		code int
	}{
		{"golem facts beside foreign text", errors.Join(errors.New(hostileText), facts), "golem: -p requires a non-empty prompt\n", 2},
		{"golem facts with a lifecycle failure", errors.Join(facts, &lineSourceCloseError{cause: errors.New(hostileText)}),
			"golem: -p requires a non-empty prompt; the terminal may not have been restored\n", 2},
		{"protected run", errors.Join(canary, errors.New(hostileText)), "golem: run aborted: canary detected outside system instructions\n", 1},
		{"unrecognized", errors.New(hostileText), "golem: golem stopped\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			code := finishCLI(tc.err, fatalContext{}, &buf)
			if code != tc.code || buf.String() != tc.want {
				t.Errorf("finishCLI = (%d, %q), want (%d, %q)", code, buf.String(), tc.code, tc.want)
			}
		})
	}
}
