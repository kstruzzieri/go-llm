package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configio"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

// modelsCheck is `golem models -probe-all` (unforced) or `-reprobe` (forced):
// an explicit check of the agent chain's provider/model entries for the agent
// capabilities, through configio.PlanCheck and RunCheck. It never touches the
// model registry or its automatic allowance, and deletes nothing.
type modelsCheck struct {
	cfg      *config.Config                  // the bootstrap's effective config
	store    fingerprint.EvidenceStore       // the shared store's evidence log
	listings map[string][]provider.ModelInfo // bootstrap listings, for runtime digests
	policy   provider.DestinationPolicy      // the destinations admission granted
	force    bool                            // -reprobe: fresh answers are checked too
	// memoryOnly is true when the shared store fell back to memory, so a
	// saved result lasts only for this command.
	memoryOnly bool
}

// errAllCheckPlansRefused follows the per-provider diagnostics. The listing
// can still be printed, then the command exits unsuccessfully.
var errAllCheckPlansRefused = errors.New("all provider check plans were refused")

// run checks the chain's qualified entries, grouped by provider, providers in
// sorted order; a bare selector names no provider and is not checked. For each
// provider it prints the plan, then one line per result, on errOut. A provider
// that cannot be checked is reported and the rest still run. Cancellation or
// a failure to display a plan stops the command before further checks.
func (c *modelsCheck) run(ctx context.Context, chain []string, errOut io.Writer) error {
	byProvider := make(map[string][]string)
	for _, sel := range chain {
		if key, ok := parseSelector(sel); ok {
			byProvider[key.Provider] = append(byProvider[key.Provider], key.Model)
		}
	}
	anyAccepted := false
	for _, name := range slices.Sorted(maps.Keys(byProvider)) {
		accepted, err := c.checkProvider(ctx, name, byProvider[name], errOut)
		if err != nil {
			return err
		}
		anyAccepted = anyAccepted || accepted
	}
	if len(byProvider) > 0 && !anyAccepted {
		return errAllCheckPlansRefused
	}
	return nil
}

// checkProvider reports whether the provider's plan was accepted. An empty
// plan and a run with individual model failures both count. Results arrive in
// completion order, so they are matched to the plan by model; a planned model
// with no result was skipped because its answers became fresh.
func (c *modelsCheck) checkProvider(ctx context.Context, name string, models []string, errOut io.Writer) (bool, error) {
	plan, err := configio.PlanCheck(ctx, name, models, agent.ModelCallCapabilities(true), configio.CheckOptions{
		Config: c.cfg, Store: c.store, Force: c.force,
		RuntimeDigests: runtimeDigests(c.cfg, name, models, c.listings[name]),
	})
	if err != nil {
		return false, reportCheckError(ctx, errOut, name, models, err)
	}
	if err := printCheckPlan(errOut, plan); err != nil {
		return false, newIndexRefusal([]string{withErrno("the check plan for provider "+cappedQuotedField(name)+" could not be written", err)},
			"write check plan for provider %s: %w", quotedField(name), err)
	}
	if len(plan.Items) == 0 {
		return true, nil
	}
	reported := make(map[string]bool, len(plan.Items))
	err = configio.RunCheck(ctx, plan, configio.RunOptions{
		Config: c.cfg, Store: c.store, Policy: c.policy,
		OnResult: func(r configio.CheckResult) {
			reported[r.Model] = true
			c.printResult(errOut, r)
		},
	})
	if err != nil {
		return false, reportCheckError(ctx, errOut, name, models, err)
	}
	for _, it := range plan.Items {
		if !reported[it.Model] {
			_, _ = fmt.Fprintf(errOut, "check result %s: not checked: answer became fresh\n", quotedField(it.Model))
		}
	}
	return true, nil
}

// runtimeDigests maps each of models to the content digest listing (the
// provider's bootstrap listing) reports for it: the member named exactly as
// the model, else the member under its other Ollama spelling, as routing's
// runtime query finds it. A member without a digest gives none.
func runtimeDigests(cfg *config.Config, providerName string, models []string, listing []provider.ModelInfo) map[string]string {
	pc, ok := cfg.Providers[providerName]
	if !ok || len(listing) == 0 {
		return nil
	}
	b, err := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
	if err != nil {
		return nil // PlanCheck refuses the provider itself
	}
	digests := make(map[string]string)
	for _, m := range models {
		for _, name := range append([]string{m}, provider.EvidenceModelNames(b.Adapter, m)...) {
			i := slices.IndexFunc(listing, func(info provider.ModelInfo) bool { return info.Name == name })
			if i < 0 {
				continue
			}
			if d := listing[i].Digest; d != "" {
				digests[m] = d
			}
			break
		}
	}
	return digests
}

// maxCheckBatch is configio's ceiling on distinct models in one check plan;
// configio does not export it, so TestCheckBatchCeiling pins this copy to
// PlanCheck's boundary (25 plans, 26 refuses).
const maxCheckBatch = 25

// reportCheckError prints why provider name was not checked and returns nil,
// or returns ctx's error once the caller cancelled. The error is quoted and
// cleaned: it can name config values. models is what the check was asked to
// plan: a refused batch counts its distinct IDs as PlanCheck does.
func reportCheckError(ctx context.Context, errOut io.Writer, name string, models []string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The code is configio's bounded word; the cause is the failure view's,
	// never the error's own text (#917).
	code, _ := configio.CodeOf(err)
	head := "check: provider " + cappedQuotedField(name) + " not checked"
	switch {
	case code == configio.CodeBatchTooLarge:
		distinct := len(slices.Compact(slices.Sorted(slices.Values(models))))
		_, _ = fmt.Fprintf(errOut, "%s (%s): %s; keep fewer of its models in the agent chain\n", head, code,
			describeFailure(err).line(fmt.Sprintf("%d distinct models; one check takes at most %d", distinct, maxCheckBatch)))
	case errors.Is(err, provider.ErrEvidenceUnreadable):
		_, _ = fmt.Fprintf(errOut, "%s: %s\n", head, evidenceUnreadableReason)
	case code != "":
		_, _ = fmt.Fprintf(errOut, "%s (%s): %s\n", head, code, describeFailure(err).line("the check could not complete"))
	default:
		_, _ = fmt.Fprintf(errOut, "%s: %s\n", head, describeFailure(err).line("the check could not complete"))
	}
	return nil
}

// printCheckPlan shows what a check will send: its provider and endpoint
// host, then per model the method, the capabilities it asks, the requests it
// usually and at most sends, the output tokens each requests of the server,
// the time and response bytes each may take, and what it may load: nothing for
// a metadata read, the model once at a loopback endpoint, and whatever a
// remote server decides.
func printCheckPlan(out io.Writer, plan configio.CheckPlan) error {
	var buf bytes.Buffer
	head := "check plan: provider " + quotedField(plan.Provider) + " at " + quotedField(plan.EndpointHost) // the host comes from config: cleaned and quoted, so no control rune reaches the terminal
	if plan.Force {
		head += " (forced)"
	}
	summary := "nothing to check"
	if len(plan.Items) > 0 {
		summary = plural(len(plan.Items), "model", "models") + " to check"
	}
	_, _ = fmt.Fprintf(&buf, "%s: %s\n", head, summary)
	for _, it := range plan.Items {
		output := "generates nothing"
		if it.MaxOutputTokensPerRequest > 0 {
			output = fmt.Sprintf("requests up to %d output tokens per request", it.MaxOutputTokensPerRequest)
		}
		load := "the server may load the model" // a remote server's loads cannot be predicted
		switch {
		case it.MaxOutputTokensPerRequest == 0:
			load = "loads no model" // a metadata read generates nothing
		case it.ModelLoads > 0:
			load = "may load the model once"
		}
		_, _ = fmt.Fprintf(&buf, "  %s: %s, %s; usually %s, at most %d; %s; up to %s and %d response bytes per request; %s\n",
			quotedField(it.Model), strings.Join(it.Methods, "+"), strings.Join(it.Capabilities, "|"),
			plural(it.UsualRequests, "request", "requests"), it.MaxRequests, output, it.RequestTimeout, it.MaxResponseBytes, load)
	}
	_, err := buf.WriteTo(out) // includes a partial write without an underlying error
	return err
}

// printResult shows one model's result: its code or its answers, the requests
// it sent, and whether it was saved: only in memory when the store fell back to
// memory, and "store write failed" for a completed check a store did not keep,
// so that is not mistaken for a failed check.
func (c *modelsCheck) printResult(w io.Writer, r configio.CheckResult) {
	outcome := string(r.Code)
	switch r.Code {
	case configio.CodeRefused:
		if r.Method == fingerprint.MethodOllamaShow {
			outcome += " (check the name with ollama list and pull the model if missing)"
		} else {
			outcome += " (check the model name, API key access and tool support)"
		}
	case "":
		parts := make([]string, 0, len(r.Answers))
		for _, a := range r.Answers {
			part := a.Capability + "=" + a.State
			if a.Detail != "" {
				part += " (" + a.Detail + ")"
			}
			parts = append(parts, part)
		}
		outcome = strings.Join(parts, " ")
	}
	saved := "not saved"
	switch {
	case r.Persisted && c.memoryOnly:
		saved = "saved (memory only)"
	case r.Persisted:
		saved = "saved"
	case r.Code == "" && len(r.Answers) > 0 && c.store != nil:
		saved = "not saved (store write failed)"
	}
	quoteName := quotedField
	if r.Code != "" {
		quoteName = cappedQuotedField
	}
	_, _ = fmt.Fprintf(w, "check result %s: %s; %s sent; %s\n", quoteName(r.Model), outcome, plural(r.Requests, "request", "requests"), saved)
}
