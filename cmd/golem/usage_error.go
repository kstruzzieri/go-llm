package main

import (
	"errors"
	"fmt"
	"strings"
)

// usageError marks a failure that happened BEFORE the agent turn began: flag
// parsing, flag validation, input resolution, configuration, or authorization
// setup. main() maps it to exit 2 (#352). Everything else that reaches main()
// is a failure of a turn that had already started, and exits 1.
//
// The boundary is deliberately structural rather than message-based: a call
// site either wraps its error at a pre-run boundary or it does not. No error
// prose is ever parsed to classify an exit.
//
// human is golem's words for a failure built from a format: literals and
// cleaned fields, kept apart from the Error() text (#917). A wrapped error has
// none, so the failure view searches below it.
type usageError struct {
	err   error
	human []string
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// humanFacts is the usage error's human words, empty for a wrapped error.
func (e *usageError) humanFacts() []string { return e.human }

// newUsageError builds a pre-run failure from a format string, with human,
// golem's words for it.
func newUsageError(human []string, format string, args ...any) error {
	return &usageError{err: fmt.Errorf(format, args...), human: human}
}

// wrapUsageError marks an existing error as a pre-run failure, preserving it
// for errors.Is/errors.As.
func wrapUsageError(err error) error {
	if err == nil {
		return nil
	}
	return &usageError{err: err}
}

// exitCodeFor is the single exit-code decision (#352): 0 success, 2 pre-run
// (usage) failure, 1 everything else.
func exitCodeFor(err error) int {
	if err == nil {
		return 0
	}
	var ue *usageError
	if errors.As(err, &ue) {
		return 2
	}
	return 1
}

// maybeUsageError applies the #352 exit-2 classification only on the headless
// (-p) surface. Every other mode keeps its pre-#352 exit behavior, including
// -agentflow-status's shipped exit 2/3 semantics, which a binary-wide usage
// taxonomy would collide with.
func maybeUsageError(err error, headless bool) error {
	if !headless {
		return err
	}
	return wrapUsageError(err)
}

// headlessExitApplies reports whether the #352 exit taxonomy governs this
// invocation. Requiring -p is not enough: an Agentflow mode (-plan, -goal,
// -agentflow-status, -agentflow-resume) combined with -p is a mode conflict,
// and -agentflow-status consumers read exit 2 as "resume serially"
// (agentflow_recovery.go) — so the presence of any Agentflow mode flag always
// keeps the pre-#352 exit 1, and a mode-conflict bug fails loudly instead of
// impersonating a state-machine instruction (#934).
func headlessExitApplies(f flags) bool {
	return f.promptSet && !agentflowMode(f)
}

// argsRequestOneShot reports one-shot INTENT from raw argv, for the one moment
// the parsed flags are unknowable: a flag-parse failure. A literal -p token
// (in any of the flag package's accepted spellings) is the signal, vetoed by
// any Agentflow-mode token (-plan, -goal, -agentflow-status, -agentflow-resume)
// for the same reason headlessExitApplies vetoes the parsed flags. A "-p"
// appearing as another flag's value only matters when the parse FAILS, and
// misclassifying that pathological spelling costs nothing — the invocation is
// broken either way.
func argsRequestOneShot(args []string) bool {
	sawPrompt := false
	for _, a := range args {
		if a == "-p" || a == "--p" || strings.HasPrefix(a, "-p=") || strings.HasPrefix(a, "--p=") {
			sawPrompt = true
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(a, "-"), "-")
		switch trimmed {
		case "agentflow-status", "agentflow-resume", "plan", "goal":
			return false
		}
		for _, prefix := range []string{"agentflow-status=", "agentflow-resume=", "plan=", "goal="} {
			if strings.HasPrefix(trimmed, prefix) {
				return false
			}
		}
	}
	return sawPrompt
}
