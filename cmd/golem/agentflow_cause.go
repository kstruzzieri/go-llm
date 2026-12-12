package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/kstruzzieri/go-llm/agentflow"
)

// agentflowUnknownReasonSentence is golem's words for a step reason code a
// later AgentFlow may add. The code is AgentFlow's text, so it is not shown.
const agentflowUnknownReasonSentence = "agentflow reported a step reason golem does not know; update Golem"

// agentflowTypedCause is golem's words for the first AgentFlow-typed failure
// in err, or "" when it has none (#917): a rejected version from its typed
// fields, an incompatibility from golem's own command and flag names, and a
// failed command by its name and exit code, never its stderr or the text
// AgentFlow printed.
func agentflowTypedCause(err error) string {
	if v := (*agentflow.VersionError)(nil); errors.As(err, &v) && v != nil {
		switch v.Kind {
		case agentflow.VersionTooOld:
			return fmt.Sprintf("agentflow %d.%d is too old; need >= %d.%d", v.Major, v.Minor, v.MinMajor, v.MinMinor)
		case agentflow.VersionTooNew:
			return fmt.Sprintf("agentflow %d.%d is newer than this Golem supports; need %d.x", v.Major, v.Minor, v.MaxMajor)
		}
		return "agentflow reported a version golem cannot read"
	}
	if ie := (*agentflow.IncompatibleError)(nil); errors.As(err, &ie) && ie != nil {
		switch ie.Problem {
		case agentflow.UnknownReasonCode:
			return agentflowUnknownReasonSentence
		case agentflow.MissingFeature:
		default:
			return "" // a problem this golem does not know: the view or fallback speaks
		}
		lacks := cappedNames(", ", ie.Missing...)
		if lacks == "" {
			lacks = cappedNames(" ", ie.Command, ie.Flag)
		}
		if lacks == "" {
			return ""
		}
		if ie.Upgrade {
			lacks += "; upgrade AgentFlow"
		}
		return "agentflow lacks " + lacks
	}
	if ce := (*agentflow.CommandError)(nil); errors.As(err, &ce) && ce != nil {
		return "agentflow " + cappedField(ce.Cmd) + " exited " + strconv.Itoa(ce.Exit)
	}
	return ""
}

// cappedNames is each nonempty name, capped, joined with sep: "" when every
// name is blank.
func cappedNames(sep string, names ...string) string {
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if name != "" {
			kept = append(kept, cappedField(name))
		}
	}
	return strings.Join(kept, sep)
}

// interruptedCtx reports an interrupt's evidence: ctx was cancelled, not
// timed out (#917 R1).
func interruptedCtx(ctx context.Context) bool { return errors.Is(ctx.Err(), context.Canceled) }

// exitedOnItsOwn reports an AgentFlow command error in err that carries an
// exit of 0 or more (#917 R1, ruling R16). On Unix the runner kills a
// cancelled command's process group with SIGKILL, and a killed command
// reports exit -1 (agentflow/runner_unix.go, runner.go), so such an exit is
// the command's own, whenever an interrupt landed. A failure that carries no
// exit, such as finish-run's FinishRunError, cannot show that and reads
// "interrupted" after one, unless a more specific cause was chosen before
// this rule (a cap stop, an unrecorded edit, a fact the failure view vouches
// for). On Windows the cancel is TerminateProcess, whose
// exit 1 reads "exited 1", golem's wording there before #917.
func exitedOnItsOwn(err error) bool {
	ce := (*agentflow.CommandError)(nil)
	return errors.As(err, &ce) && ce != nil && ce.Exit >= 0
}

// interruptedCause reports whether "interrupted" is a failure's cause: the
// writer's context was cancelled (interrupted, never a deadline) and the
// failure is not an AgentFlow command error carrying its own exit. The exit
// code is the evidence, so an interrupt that lands after such a failure,
// during the block recording, the wait for parallel siblings or the lines
// printed before the failure, keeps the command's exit (#917 R1, R16).
func interruptedCause(err error, interrupted bool) bool {
	return interrupted && !exitedOnItsOwn(err)
}

// agentflowFailureText is the failure view's line for an AgentFlow failure:
// the view decides first (a protected run alone, then admission, golem's own
// facts), and an AgentFlow-typed cause fills its main fact only when it
// vouches for nothing, outside the lifecycle failures and unless the work was
// interrupted. interrupted is the writer's own knowledge that an interrupt
// cancelled its context: on Unix the runner kills a running AgentFlow and
// reports its exit (-1) with no context.Canceled in the chain
// (agentflow/runner.go), so the chain alone cannot say so (#917 F3);
// interruptedCause decides whether it replaces the cause. Lifecycle facts
// still follow; fallback names what failed.
func agentflowFailureText(err error, fallback string, interrupted bool) string {
	v := describeFailure(err)
	if v.recognized() {
		return v.line(fallback)
	}
	primary, _ := withoutLifecycle(err)
	if interruptedCause(primary, interrupted) {
		v.main = causeFact(context.Canceled)
	} else if primary != nil && !errors.Is(primary, context.Canceled) {
		if cause := agentflowTypedCause(primary); cause != "" {
			v.main = cause
		}
	}
	return v.line(fallback)
}

// The block outcomes golem knows, and its words for an edit it could not
// confirm. A failed block-step may still have recorded the block
// (agentflow/client.go BlockStep), so its words claim neither outcome.
const (
	attemptBlockedText          = "the attempt was recorded as blocked"
	attemptBlockUnconfirmedText = "golem could not confirm the attempt was recorded as blocked"
	unreceiptedEditText         = "golem could not confirm an edit the model made was recorded, so the run stopped"
)

// unconfirmedBlockFacts is a failed block's words: golem could not confirm
// it, then AgentFlow's typed cause when it names one.
func unconfirmedBlockFacts(blockErr error) []string {
	facts := []string{attemptBlockUnconfirmedText}
	if cause := agentflowTypedCause(blockErr); cause != "" {
		facts = append(facts, cause)
	}
	return facts
}

// agentflowTaskFailureText is the task and resume lines' text (#917). A
// protected run anywhere in err prints its fixed text alone. Otherwise the
// main fact comes from the failed attempt's own error when blockAttempt
// closed one (else from err), outside lifecycle subtrees: golem's words for
// an edit it could not confirm or a run that stopped at a cap, matched before
// the nested command exit or cancellation, else agentflowFailureText's fact
// (interrupted as interruptedCause says), else fallback. The block's outcome
// follows, then err's lifecycle facts.
func agentflowTaskFailureText(err error, fallback string, interrupted bool) string {
	whole := describeFailure(err)
	if whole.protected != "" {
		return whole.protected
	}
	source := err
	var outcome []string
	walkErrors(err, func(e error) bool {
		switch b := e.(type) {
		case *attemptBlockedError:
			source, outcome = b.inner, []string{attemptBlockedText}
		case *attemptBlockFailedError:
			source, outcome = b.inner, unconfirmedBlockFacts(b.blockErr)
		default:
			return false
		}
		return true
	})
	source, _ = withoutLifecycle(source)
	var main string
	unreceipted, stopped := (*unreceiptedEditError)(nil), (*runStoppedError)(nil)
	switch {
	case errors.As(source, &unreceipted):
		main = unreceiptedEditText
	case errors.As(source, &stopped):
		main = "the agent run stopped: " + stopped.reason.String() // StopReason's fixed tokens
	default:
		main = agentflowFailureText(source, fallback, interrupted)
	}
	return strings.Join(slices.Concat([]string{main}, outcome, whole.lifecycle), "; ")
}

// agentflowProbeSentence is a failed probe's human words: what is
// unavailable, then "interrupted" when interruptedCause says so (a killed
// AgentFlow reports only its exit, #917 F3), else AgentFlow's typed cause,
// else the failure view's cause, when any names one.
func agentflowProbeSentence(ctx context.Context, what string, err error) string {
	if interruptedCause(err, interruptedCtx(ctx)) {
		return what + ": " + causeFact(context.Canceled)
	}
	cause := agentflowTypedCause(err)
	if cause == "" {
		cause = describeFailure(err).main
	}
	if cause == "" {
		return what
	}
	return what + ": " + cause
}
