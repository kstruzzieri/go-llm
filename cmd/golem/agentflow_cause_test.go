package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestAgentflowFailureTextOrder: the failure view decides first (a protected
// run alone, then admission, golem's facts, cancellation); an AgentFlow-typed
// cause fills the main fact only when the view vouches for nothing, and the
// lifecycle facts still follow it.
func TestAgentflowFailureTextOrder(t *testing.T) {
	marker := &agentflow.CommandError{Cmd: "next-action", Exit: 2, Stderr: hostileText}
	canary := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: "canary", Verdict: agent.VerdictAbort}}}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"protected beside a command error", errors.Join(canary, marker), "run aborted: canary detected outside system instructions"},
		{"admission denial beside a command error", errors.Join(&provider.DestinationDeniedError{Provider: "cloud", Purpose: "agent"}, marker),
			"destination provider cloud not admitted for agent"},
		{"golem facts wrapping a command error", newIndexRefusal([]string{"golem's own words"}, "x: %w", marker), "golem's own words"},
		{"cancellation beside a command error", errors.Join(context.Canceled, marker), "interrupted"},
		{"command error beside a line-source close", errors.Join(marker, &lineSourceCloseError{cause: errors.New(hostileText)}),
			"agentflow next-action exited 2; the terminal may not have been restored"},
		{"wrapped command error", fmt.Errorf("agentflow unavailable (--version failed): %w", &agentflow.CommandError{Cmd: "--version", Exit: 1, Stderr: hostileText}),
			"agentflow --version exited 1"},
		{"malformed version", fmt.Errorf("x: %w", malformedVersionError(t)), "agentflow reported a version golem cannot read"},
		{"unset approved name", fmt.Errorf("x: %w", &agentflow.EnvNotSetError{Name: "API_TOKEN"}), `approved environment variable "API_TOKEN" is not set`},
		{"long unset approved name", &agentflow.EnvNotSetError{Name: strings.Repeat("A", 150)},
			`approved environment variable "` + strings.Repeat("A", fieldCapRunes-1) + fieldEllipsis + `" is not set`},
		{"blank-named incompatibility", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Upgrade: true}, "the fallback"},
		{"untyped", errors.New(hostileText), "the fallback"},
		{"lifecycle alone", &lineSourceCloseError{cause: errors.New(hostileText)}, "the fallback; the terminal may not have been restored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := agentflowFailureText(tc.err, "the fallback", false)
			assertNoHostile(t, got)
			if got != tc.want {
				t.Errorf("agentflowFailureText = %q, want %q", got, tc.want)
			}
		})
	}
}

// malformedVersionError is checkVersion's refusal of a version line holding
// the marker and an escape.
func malformedVersionError(t *testing.T) error {
	t.Helper()
	err := agentflow.NewClient(&recoveryRunner{version: "agentflow " + hostileText + "\n"}, t.TempDir()).CheckVersion(context.Background())
	if v := (*agentflow.VersionError)(nil); !errors.As(err, &v) || v.Kind != agentflow.VersionMalformed {
		t.Fatalf("CheckVersion = %v, want a malformed *agentflow.VersionError", err)
	}
	return err
}

// TestAgentflowTypedCause covers each typed AgentFlow cause and the
// incompatibility wording from its typed fields.
func TestAgentflowTypedCause(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"missing subcommands", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Missing: []string{"lock-plan", "next-step"}, Upgrade: true},
			"agentflow lacks lock-plan, next-step; upgrade AgentFlow"},
		{"missing flag", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Command: "record-review", Flag: "--manifest"},
			"agentflow lacks record-review --manifest"},
		{"unknown reason code", &agentflow.IncompatibleError{Problem: agentflow.UnknownReasonCode, Command: "next-step"}, agentflowUnknownReasonSentence},
		{"command error", fmt.Errorf("x: %w", &agentflow.CommandError{Cmd: "block-step", Exit: 3, Stderr: hostileText}), "agentflow block-step exited 3"},
		{"command name escaped and capped", &agentflow.CommandError{Cmd: "\x1b[31m" + strings.Repeat("c", 120), Exit: 1},
			`agentflow \x1b[31m` + strings.Repeat("c", 91) + "… exited 1"},
		{"missing name escaped and capped", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Missing: []string{"\x1b" + strings.Repeat("m", 120)}, Upgrade: true},
			`agentflow lacks \x1b` + strings.Repeat("m", 95) + "…; upgrade AgentFlow"},
		{"blank names", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Missing: []string{"", ""}, Upgrade: true}, ""},
		{"command without flag", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Command: "lock-plan"}, "agentflow lacks lock-plan"},
		{"blank missing beside a name", &agentflow.IncompatibleError{Problem: agentflow.MissingFeature, Missing: []string{"", "next-step"}}, "agentflow lacks next-step"},
		{"zero problem", &agentflow.IncompatibleError{Missing: []string{"lock-plan"}, Upgrade: true}, ""},
		{"future problem", &agentflow.IncompatibleError{Problem: 99, Missing: []string{"lock-plan"}, Upgrade: true}, ""},
		{"untyped", errors.New(hostileText), ""},
		{"nil", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentflowTypedCause(tc.err); got != tc.want {
				t.Errorf("agentflowTypedCause = %q, want %q", got, tc.want)
			}
		})
	}
	if agentflowUnknownReasonSentence != "agentflow reported a step reason golem does not know; update Golem" {
		t.Errorf("unknown-reason sentence = %q", agentflowUnknownReasonSentence)
	}
}

// TestVersionWordsKept: golem's words for a too-old or too-new AgentFlow are
// today's, byte for byte (the version rows of
// TestAgentflowStatus_RejectsUnsupportedVersionBeforeNextAction).
func TestVersionWordsKept(t *testing.T) {
	for _, tt := range []struct{ version, want string }{
		{"agentflow 0.4.0\n", "agentflow 0.4 is too old; need >= 1.3"},
		{"agentflow 1.2.2\n", "agentflow 1.2 is too old; need >= 1.3"},
		{"agentflow 2.0.0\n", "agentflow 2.0 is newer than this Golem supports; need 1.x"},
	} {
		err := agentflow.NewClient(&recoveryRunner{version: tt.version}, t.TempDir()).CheckVersion(context.Background())
		if err == nil || err.Error() != tt.want || agentflowTypedCause(err) != tt.want {
			t.Errorf("%q: Error() = %v, typed cause = %q, want both %q", tt.version, err, agentflowTypedCause(err), tt.want)
		}
	}
}

// TestVersionErrorThreeKindsAllModes: a zero-exit AgentFlow that prints a
// malformed version holding the marker, a too-old one or a too-new one reads
// golem's fixed words in human status, JSON status's stderr diagnostic and
// -goal's final line, with exit 3, 3 and 1. JSON status stays silent on an
// unrelated runner failure.
func TestVersionErrorThreeKindsAllModes(t *testing.T) {
	for _, tt := range []struct{ name, version, cause string }{
		{"malformed", "agentflow " + hostileText + "\n", "agentflow reported a version golem cannot read"},
		{"too old", "agentflow 1.2.2\n", "agentflow 1.2 is too old; need >= 1.3"},
		{"too new", "agentflow 2.0.0\n", "agentflow 2.0 is newer than this Golem supports; need 1.x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := func() *recoveryRunner {
				return &recoveryRunner{version: tt.version, payload: []byte(`{"state":"complete"}`)}
			}

			var human bytes.Buffer
			err := runAgentflowStatusWithRunner(context.Background(), &human, t.TempDir(), false, runner())
			var exit *agentflowStatusExit
			if !errors.As(err, &exit) || exit.ExitCode() != 3 || exit.diagnostic != "" {
				t.Fatalf("human status err = %v, want exit 3 with no diagnostic", err)
			}
			assertNoHostile(t, human.String())
			if want := "agentflow status unavailable: " + tt.cause + "\n"; human.String() != want {
				t.Errorf("human status = %q, want %q", human.String(), want)
			}

			var jsonOut, jsonErr bytes.Buffer
			err = runAgentflowStatusWithRunner(context.Background(), &jsonOut, t.TempDir(), true, runner())
			if code := finishCLI(err, fatalContext{}, &jsonErr); code != 3 || jsonOut.Len() != 0 {
				t.Fatalf("JSON status = exit %d stdout %q, want exit 3 and no stdout", code, jsonOut.String())
			}
			assertNoHostile(t, jsonErr.String())
			if want := "golem: " + tt.cause + "\n"; jsonErr.String() != want {
				t.Errorf("JSON status stderr = %q, want %q", jsonErr.String(), want)
			}

			root := t.TempDir()
			sess := newTestSession(t, &scriptCaller{}, root)
			err = runAgentflowAuthorWithClient(context.Background(), io.Discard, io.Discard, nil, sess, flags{goal: "x", goalSet: true},
				root, agentflow.NewClient(runner(), root), nil)
			var goalErr bytes.Buffer
			if code := finishCLI(err, fatalContext{}, &goalErr); code != 1 {
				t.Fatalf("-goal exit = %d (err %v), want 1", code, err)
			}
			assertNoHostile(t, goalErr.String())
			if want := "golem: agentflow is unavailable: " + tt.cause + "\n"; goalErr.String() != want {
				t.Errorf("-goal stderr = %q, want %q", goalErr.String(), want)
			}
		})
	}

	t.Run("unrelated runner failure", func(t *testing.T) {
		var out, stderr bytes.Buffer
		err := runAgentflowStatusWithRunner(context.Background(), &out, t.TempDir(), true, versionLaunchFailRunner{})
		if code := finishCLI(err, fatalContext{}, &stderr); code != 3 || out.Len() != 0 || stderr.Len() != 0 {
			t.Fatalf("JSON status = exit %d stdout %q stderr %q, want a silent exit 3", code, out.String(), stderr.String())
		}
	})
}
