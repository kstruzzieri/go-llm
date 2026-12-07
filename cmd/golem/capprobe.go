package main

import (
	"context"
	"fmt"
	"io"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// openCapProbeStore opens the shared fingerprint/capability store through
// fingerprint.OpenSharedStore (hardened path, in-memory fallback, sidecar
// re-chmod on every write) and returns it with its problem (the zero issue
// when there is nothing to report). It returns a nil store, and a
// featureCapDisabled issue, when even the in-memory fallback failed. Never
// fatal. With capability probing on, golem reads and writes capability
// answers through Log(); it no longer writes the legacy probe table.
func openCapProbeStore(ctx context.Context, getenv func(string) string, root string) (*fingerprint.SharedStore, storeIssue) {
	s, err := fingerprint.OpenSharedStore(ctx, getenv, root)
	if err != nil { // misuse only: a nil ctx or getenv
		return nil, storeIssue{feature: featureCapDisabled, cause: storeOpen}
	}
	si := capStoreOutcome(s.Status(), s.Cause(), getenv, root)
	if si.feature == featureCapDisabled {
		return nil, si
	}
	return s, si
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
//
// configured reports a key golem's config names. Any other key is a
// recommendation candidate whose model name came from a server's listing, so
// its lines name only the provider, which config names (#917); a nil
// configured treats every key that way.
func probeProgressPrinter(w io.Writer, configured func(provider.ModelKey) bool) func(provider.CapabilityProbeProgress) {
	return func(p provider.CapabilityProbeProgress) {
		// The provider and host come from config, the model name only when
		// config names it; each is cleaned and quoted, so no control rune
		// reaches the terminal.
		quoteName := quotedField
		if p.Stage == "budget_exhausted" {
			quoteName = cappedQuotedField
		}
		model := "a model on " + quoteName(p.Key.Provider)
		if configured != nil && configured(p.Key) {
			model = quoteName(p.Key.String())
		}
		switch p.Stage {
		case "started":
			_, _ = fmt.Fprintf(w, "capability check: %s at %s via %s: reserving %s, each requesting up to %d output tokens\n",
				model, quotedField(p.EndpointHost), p.Method, plural(p.ReservedRequests, "request", "requests"), p.MaxOutputTokensPerRequest)
		case "finished", "cancelled":
			_, _ = fmt.Fprintf(w, "capability check: %s %s: %s sent\n", model, p.Stage, plural(p.Requests, "request", "requests"))
		case "budget_exhausted":
			// A self-contained fact: a route-time refusal has no command response after it.
			_, _ = fmt.Fprintf(w, "capability check: %s not checked: %s\n", model, automaticChecksUsedUpProgress)
		}
	}
}

// configuredKeys reports whether a key's model name is one golem's config
// wrote: a configured role's model, or a selector of a planned route's chain.
// A role with no provider matches its name on any provider. Any other key is
// a recommendation candidate a server's listing named.
func configuredKeys(cfg *config.Config, routes []providerbootstrap.PlannedRoute) func(provider.ModelKey) bool {
	keys := map[provider.ModelKey]bool{}
	anyProvider := map[string]bool{}
	for _, r := range routes {
		for _, sel := range r.Chain {
			if k, ok := parseSelector(sel); ok {
				keys[k] = true
			}
		}
	}
	if cfg != nil {
		for _, m := range cfg.Models {
			if m.Provider == "" {
				anyProvider[m.Name] = true
			}
			keys[provider.ModelKey{Provider: m.Provider, Model: m.Name}] = true
		}
	}
	return func(k provider.ModelKey) bool { return keys[k] || anyProvider[k.Model] }
}
