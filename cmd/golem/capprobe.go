package main

import (
	"context"
	"fmt"
	"io"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

// openCapProbeStore opens the shared fingerprint/capability store through
// fingerprint.OpenSharedStore (hardened path, in-memory fallback, sidecar
// re-chmod on every write) and returns it with its disposition and problem
// (the zero issue when there is nothing to report). It returns a nil store
// when even the in-memory fallback failed. Never fatal. With capability
// probing on, golem reads and writes capability answers through Log(); it no
// longer writes the legacy probe table.
func openCapProbeStore(ctx context.Context, getenv func(string) string, root string) (*fingerprint.SharedStore, capStoreDisposition, storeIssue) {
	s, err := fingerprint.OpenSharedStore(ctx, getenv, root)
	if err != nil { // misuse only: a nil ctx or getenv
		return nil, capStoreDisabled, storeIssue{feature: featureCapDisabled, cause: storeOpen}
	}
	disp, si := capStoreOutcome(s.Status(), s.Cause(), getenv, root)
	if disp == capStoreDisabled {
		return nil, disp, si
	}
	return s, disp, si
}

// openModelsStore is how `golem models` opens the store: openCapProbeStore,
// replaced only by the test that needs a disabled store, which cannot be made
// from outside the fingerprint package.
var openModelsStore = openCapProbeStore

// automaticChecksUsedUp says why an automatic check was not sent: the run's
// allowance is spent. It holds for any chain, configured or recommended. It
// feeds the frozen preflight warnings; the progress line says
// automaticChecksUsedUpProgress instead.
const automaticChecksUsedUp = "the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain"

// automaticChecksUsedUpProgress is the one human wording of a spent
// allowance: the budget_exhausted progress line's reason, a self-contained
// fact since a route-time refusal has no command response after it, and, as
// automaticChecksUsedUpSentence, a not-checked entry's reason.
const (
	automaticChecksUsedUpProgress = "this run's automatic checks are used up"
	automaticChecksUsedUpSentence = "This run's automatic checks are used up."
)

// probeProgressPrinter renders a log-bound registry's automatic capability
// check progress on w, one line per event: before the check's first request,
// when it finishes or is cancelled, and when the run's allowance cannot fund
// it (once per model). Golem passes stderr, so none of it reaches stdout, a -p
// record or the headless stream. Output tokens are worded as a request to the
// server, not as a cost. The stage names are the provider's (unexported):
// each is rendered from the real registry by a test (started and finished by
// TestGolemAutomaticProgress_StderrOnlyAndBeforeHTTP, cancelled by
// TestGolemAutomaticCancel_StopsR2AndPreservesCommittedRows, budget_exhausted
// by TestGolemPreflight_SecondEntryRefusedThenNextRunSucceeds and
// TestGolemAutomaticBudget_SharedAcrossTurnsAndCandidates), so a rename fails
// one of them.
func probeProgressPrinter(w io.Writer) func(provider.CapabilityProbeProgress) {
	return func(p provider.CapabilityProbeProgress) {
		switch p.Stage {
		case "started":
			// The key and host come from config: cleaned and quoted, so no control rune reaches the terminal.
			_, _ = fmt.Fprintf(w, "capability check: %s at %s via %s: reserving %s, each requesting up to %d output tokens\n",
				quotedField(p.Key.String()), quotedField(p.EndpointHost), p.Method, plural(p.ReservedRequests, "request", "requests"), p.MaxOutputTokensPerRequest)
		case "finished", "cancelled":
			_, _ = fmt.Fprintf(w, "capability check: %s %s: %s sent\n", quotedField(p.Key.String()), p.Stage, plural(p.Requests, "request", "requests"))
		case "budget_exhausted":
			// A self-contained fact: a route-time refusal has no command response after it.
			_, _ = fmt.Fprintf(w, "capability check: %s not checked: %s\n", quotedField(p.Key.String()), automaticChecksUsedUpProgress)
		}
	}
}
