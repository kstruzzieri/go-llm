package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	golemruntime "github.com/kstruzzieri/go-llm/golem"
)

func handleCompact(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if len(fields) != 1 {
		_, _ = fmt.Fprintln(out, "usage: /compact")
		return
	}
	if sess.session == nil {
		_, _ = fmt.Fprintln(out, "session disabled (--no-session)")
		return
	}
	if sess.runtime == nil {
		_, _ = fmt.Fprintln(out, "compact: runtime unavailable")
		return
	}
	if sess.noCompress {
		_, _ = fmt.Fprintln(out, "compact: compression unavailable")
		return
	}
	opCtx, cancel := interruptContext(ctx, sess.interrupts)
	defer cancel()
	var report golemruntime.CompactionReport
	var err error
	// The fallback names what failed: the destination question (its read
	// included) before compaction starts, or the summary.
	fallback := turnAdmissionLine.fallback
	if sess.destAdmission != nil {
		err = sess.destAdmission.ensure(opCtx)
	}
	var endTurn func()
	if err == nil {
		fallback = "the background index could not yield"
		endTurn, err = sess.turnGate.BeginTurn(opCtx)
		if endTurn != nil {
			defer endTurn()
		}
	}
	preflightErr := false
	if err == nil {
		fallback = "provider preflight failed"
		err = sess.ensurePreflight(opCtx, out)
		preflightErr = err != nil
	}
	if err == nil {
		fallback = "the summary could not be written"
		report, err = sess.runtime.CompactThread(opCtx, sess.session.id)
	}
	if err != nil {
		if errors.Is(err, errConsentNotShown) {
			sess.consentNotShown = &commandConsentError{command: "/compact", err: err} // runREPL ends the session
		}
		switch {
		case errors.Is(err, golemruntime.ErrCompressionUnavailable):
			_, _ = fmt.Fprintln(out, "compact: compression unavailable")
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			_, _ = fmt.Fprintln(out, "compact: canceled; session unchanged")
		case preflightErr:
			reportLazyPreflightError(opCtx, out, sess, err)
		default:
			_, _ = fmt.Fprintln(out, "compact failed: "+describeFailure(err).line(fallback))
		}
		return
	}
	state := "unchanged"
	if report.Changed {
		state = "changed"
	}
	_, _ = fmt.Fprintf(out, "compact: history token estimate %d -> %d (%s)\n", report.TokensBefore, report.TokensAfter, state)
	if report.Changed {
		if _, err := sess.session.switchTo(ctx, sess.session.id); err != nil {
			_, _ = fmt.Fprintln(out, turnSessionRefreshLine.failureText(err))
		}
	}
}
