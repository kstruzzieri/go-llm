package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// modelsRegistry is the narrow slice of *provider.ModelRegistry that the
// listing needs: profile lookup and tool_call provenance. Checks never go
// through it.
type modelsRegistry interface {
	Lookup(ctx context.Context, key provider.ModelKey) (*provider.ModelProfile, error)
	ExplainToolCall(ctx context.Context, key provider.ModelKey) (provider.ToolCallExplanation, error)
}

// reportedModelsCancellation preserves the context error after a capability
// check or startup has printed its cancellation line.
type reportedModelsCancellation struct{ error }

func (e *reportedModelsCancellation) Unwrap() error { return e.error }

func capabilitySignalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

// runModels is the `golem models` entry point: resolve the agent chain and
// print each entry's capabilities + tool_call provenance, after checking the
// chain's entries with -probe-all (unforced) or -reprobe (forced). It runs
// under its own interrupt handling: Ctrl-C or SIGTERM cancels a check in
// flight, so nothing more is sent, and prints one "cancelled" line.
func runModels(ctx context.Context, args []string, out, errOut io.Writer) error {
	return runModelsWithStore(ctx, args, out, errOut, nil)
}

func runModelsWithStore(ctx context.Context, args []string, out, errOut io.Writer, credStore config.CredentialStore) error {
	ctx, stop := capabilitySignalContext(ctx)
	defer stop()
	err := runModelsCommand(ctx, args, out, errOut, credStore)
	if cancelled := ctx.Err(); cancelled != nil && (err == nil || errors.Is(err, cancelled)) {
		_, _ = fmt.Fprintln(errOut, "cancelled")
		return &reportedModelsCancellation{cancelled}
	}
	return err
}

// runModelsCommand builds the real providerbootstrap deps then delegates
// rendering to runModelsWith.
func runModelsCommand(ctx context.Context, args []string, out, errOut io.Writer, credStore config.CredentialStore) error {
	var (
		configPath string
		rootFlag   string
		baseURL    string
		baseURLSet bool
		ollamaURL  string
		noProbe    bool
		probeAll   bool
		reprobe    bool
		jsonOut    bool
	)
	fs := flag.NewFlagSet("golem models", flag.ContinueOnError)
	fs.StringVar(&configPath, "config", "", "path to models.json (default: auto-discover)")
	fs.StringVar(&rootFlag, "root", ".", "workspace root (scopes the cap-probe cache path guard)")
	fs.StringVar(&baseURL, "base-url", "", "override the openai-compat backend base URL (server root, without /v1); used as given, disables discovery")
	fs.BoolVar(&noProbe, "no-probe", false, "disable openai-compat backend port discovery; explicit and configured URLs are still used as resolved")
	fs.StringVar(&ollamaURL, "ollama-url", "", "override Ollama base URL")
	fs.BoolVar(&probeAll, "probe-all", false, "check every agent-chain entry without a fresh yes or no answer (inconclusive ones are checked again); prints the plan and results on stderr")
	fs.BoolVar(&reprobe, "reprobe", false, "check every agent-chain entry again, fresh answers included; deletes nothing")
	fs.BoolVar(&jsonOut, "json", false, "emit the configview snapshot as JSON (no probing; excludes -probe-all/-reprobe)")
	var allowDest stringSliceFlag
	fs.Var(&allowDest, "allow-destination", "admit a remote model destination: \"<provider>/<canonical base URL>\" (repeatable; this command never prompts)")
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return withLead("golem models: ", err)
	}
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == "base-url" {
			baseURLSet = true
		}
	})
	if jsonOut && (probeAll || reprobe) {
		return golemText("golem models: -json cannot be combined with -probe-all or -reprobe")
	}

	var doc *config.Document
	var cfg *config.Config
	var origin config.Origin
	var err error
	if jsonOut {
		doc, err = loadDocumentFor(configPath)
		if err != nil {
			// Typed here, not in loadDocumentFor: ops reaches that loader and
			// prints only the diagnostic (opsLoadError).
			return newIndexRefusal(configLoadFacts(configPath, err), "%w", err)
		}
		if doc == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			return renderModelsJSON(out, modelsJSONInput(nil, configview.Inventory{}))
		}
		cfg, origin = doc.Config(), doc.Origin()
		origin.Path = absoluteConfigPath(origin.Path) // as loadConfig does for the text listing
	} else {
		cfg, origin, err = loadConfig(configPath)
		if err != nil {
			return err
		}
	}
	warnLiteralAPIKeys(errOut, nil, cfg)

	root, err := filepath.Abs(rootFlag)
	if err != nil {
		return rootRefusal(rootFlag, err)
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return rootRefusal(rootFlag, err)
	}

	// #477: plan and admit BEFORE discovery and bootstrap. -json lists the
	// full inventory, so it activates every configured provider (a recommend
	// route); the normal listing activates the agent route's providers.
	var routes []providerbootstrap.PlannedRoute
	agentRoute, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		// Config validation refuses an unknown or circular agent role first,
		// so this is a backstop; its text may name a role.
		return modelsPhaseError("the agent model chain could not be resolved", "%w", err)
	}
	if jsonOut {
		routes = []providerbootstrap.PlannedRoute{{UseCase: "agent", Recommend: true}}
	} else {
		routes = []providerbootstrap.PlannedRoute{agentRoute}
	}
	explicitURL, urlSource, err := explicitBaseURL(baseURL, baseURLSet, os.LookupEnv)
	if err != nil {
		return err
	}
	targetKey, _, targetOK := openAICompatTargetFromRoute(cfg, agentRoute)
	var override compatURLOverride
	if explicitURL != "" && targetOK {
		override = compatURLOverride{provider: targetKey, url: explicitURL, source: urlSource}
	}
	gate, netPlan, adm, err := admitForSubcommandWithStore(ctx, cfg, origin.Source, credStore, routes,
		providerbootstrap.PlanOptions{CapabilityProbes: !jsonOut},
		allowDest, ollamaURL, override, "models", false, errOut)
	if err != nil {
		return err
	}

	backendRes, err := resolveBackend(ctx, adm.effectiveConfigForDiscovery(cfg), backendResolveOpts{
		flagBaseURL:    baseURL,
		flagSet:        baseURLSet,
		noProbe:        noProbe || jsonOut,
		lookupEnv:      os.LookupEnv,
		prober:         openaicompat.DiscoverBaseURL,
		activeRoute:    &agentRoute,
		guardCandidate: discoveryCandidateGuard(ctx, targetKey),
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err // canceled: runModels says so; no store or backend line first
	}
	if backendRes.source == "discovered" {
		pinned, perr := provider.NewDestination(backendRes.providerKey, backendRes.baseURL)
		if perr != nil {
			return fmt.Errorf("golem models: pin discovered backend: %w", perr)
		}
		if perr := adm.pinLoopback(backendRes.providerKey, pinned); perr != nil {
			return perr
		}
	}

	// The shared store's evidence log holds the answers the listing reads and
	// the checks write, mirroring run()'s handle lifecycle.
	var evidenceLog fingerprint.EvidenceStore
	capHandle, capIssue := openModelsStore(ctx, os.Getenv, root)
	if capHandle != nil {
		evidenceLog = capHandle.Log()
		defer func() { _ = capHandle.Close() }()
	}
	if capIssue.feature != 0 {
		// Rows B9-B11, drawn as one warning; no error text.
		_, _ = fmt.Fprintln(errOut, renderCommandResponse(responseStyle(errOut, false), "warning: ", "",
			rewordRestart([]attentionEntry{storeEntry([]storeIssue{capIssue})}, "then run golem models again"), false, false))
	}
	// Store fully unavailable (not even the in-memory fallback): a check could
	// save nothing. Tell the operator why nothing gets checked, then drop the
	// switches so runModelsWith renders what the runtime and config say.
	if evidenceLog == nil {
		if probeAll || reprobe {
			_, _ = fmt.Fprintln(errOut, "cannot probe: capability-probe store unavailable; showing cached provenance only")
			probeAll = false
			reprobe = false
		}
	}

	bootCfg, bootCredStore := bootstrapCredentialInput(cfg, adm.effectiveConfigForDiscovery(cfg), backendRes.source == "discovered", credStore)
	bundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:                          bootCfg,
		OllamaURLOverride:               ollamaURL,
		OpenAICompatURLOverrideProvider: backendRes.providerKey,
		OpenAICompatURLOverride:         backendRes.baseURL,
		EvidenceLog:                     evidenceLog,
		DestinationGate:                 gate,
		ActiveProviders:                 netPlan.ActiveProviders,
		ConfigOrigin:                    origin.Source,
		CredentialStore:                 bootCredStore,
	})
	if err != nil {
		return modelsPhaseError("the providers could not be started", "bootstrap providers: %w", err)
	}
	defer func() { _ = bundle.Close() }()
	warnBundleCredentialWarnings(errOut, nil, bundle.Effective, bundle.Warnings)

	// #477 D8: the agent chain comes from the frozen route, never
	// re-resolved after admission.
	plan := chainPlanFor(agentRoute)
	writeModelsBackend(errOut, backendRes, repairFacts{configPath: shortHome(origin.Path), loaded: cfg != nil})
	// Built from config alone (no request), so a -json listing failure can
	// carry its safe detail to main's final line.
	resolveEndpoint := newPreflightEndpointResolver(bundle.Config, ollamaURL, backendRes.providerKey, backendRes.diagSource())

	if jsonOut {
		inv, ierr := buildInventoryFromRegistry(ctx, bundle.Providers, bundle.Models,
			func(bctx context.Context, name string) (context.Context, error) {
				return gate.Bind(bctx, provider.DestinationPurposeModelRefresh, name)
			})
		if failed := (*modelsInventoryError)(nil); errors.As(ierr, &failed) {
			failed.lookup = lookupDetailFor(resolveEndpoint, failed.provider, "", failed.err)
		}
		if ierr != nil {
			return ierr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Retain document provenance, but describe the endpoint and credential
		// that actually produced this inventory, including URL overrides.
		in := modelsJSONInput(doc, inv)
		in.Doc.Config = bundle.Config
		return renderModelsJSON(out, in)
	}

	var checks *modelsCheck
	if probeAll || reprobe {
		checks = &modelsCheck{cfg: bundle.Config, store: evidenceLog, listings: bundle.Listings, policy: adm.grantedPolicy(), force: reprobe,
			memoryOnly: capHandle.Status() == fingerprint.StoreMemoryOnly}
	}
	return runModelsWith(ctx, bundle.Models, plan.chain, plan.roles, bundle.Config, resolveEndpoint, checks, out, errOut)
}

// writeModelsBackend prints the backend resolution's outcomes for golem models
// from their facts (#857 C1-C3): an ignored override and a discovery that
// found no server are warnings, and a skipped port scan is one plain line, the
// only word on why no scan ran. No chain check is drawn beside them, so every
// discovery miss is a warning. res.warns stay machine text.
func writeModelsBackend(errOut io.Writer, res backendResolution, rf repairFacts) {
	problems, details := backendProblems(res.issues, rf)
	misses, _ := discoveryMisses(res.issues, nil)
	style := responseStyle(errOut, false)
	for _, e := range rewordRestart(append(problems, misses...), "then run golem models again") {
		_, _ = fmt.Fprintln(errOut, renderCommandResponse(style, "warning: ", "", []attentionEntry{e}, false, false))
	}
	for _, d := range details {
		_, _ = fmt.Fprintln(errOut, d)
	}
}

// runModelsWith renders the models listing against injectable deps so the
// output logic is unit-testable without standing up providerbootstrap. reg
// supplies lookup + provenance; roles is empty or parallel to chain (the roles
// that named each entry); resolveEndpoint gives a failed lookup the same
// bounded detail the startup check uses. A non-nil checks runs first, so the
// listing shows what it wrote. A failed plan write stops the checks, and
// caller cancellation stops both the checks and the listing.
func runModelsWith(
	ctx context.Context,
	reg modelsRegistry,
	chain []string,
	roles [][]string,
	cfg *config.Config,
	resolveEndpoint endpointResolver,
	checks *modelsCheck,
	out, errOut io.Writer,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(chain) == 0 {
		_, _ = fmt.Fprintln(out, "no defaults.agent configured; the run will route to the model recommendation.")
		_, _ = fmt.Fprintln(out, "configure a defaults.agent chain in models.json to list per-entry capabilities.")
		return nil
	}
	var checkErr error
	if checks != nil {
		checkErr = checks.run(ctx, chain, errOut)
		if checkErr != nil && !errors.Is(checkErr, errAllCheckPlansRefused) {
			return checkErr
		}
	}

	now := time.Now()
	for i, sel := range chain {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, parsed := parseSelector(sel)
		if !parsed {
			// Bare selector: no single provider/model to explain per-entry.
			_, _ = fmt.Fprintf(out, "%s\t(bare selector; resolved across providers at route time)\n", quotedField(sel))
			continue
		}
		entry := chainOutcome{selector: sel, key: key}
		if len(roles) > 0 { // empty or parallel to chain (BuildNetworkPlan)
			entry.roles = roles[i]
		}

		// Lookup first so a connectivity/config failure renders the same
		// bounded detail the startup check uses, rather than a bare zero row.
		var exp provider.ToolCallExplanation
		_, err := reg.Lookup(ctx, key)
		if err == nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			exp, err = reg.ExplainToolCall(ctx, key)
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if errors.Is(err, provider.ErrRedirectRefused) {
			return provider.ErrRedirectRefused
		}
		if err != nil {
			_, _ = fmt.Fprintln(out, modelsFailedRow(lookupOutcome(entry, resolveEndpoint, err)))
			continue
		}
		_, _ = fmt.Fprintln(out, renderModelLine(sel, key, exp, cfg, now))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return checkErr
}

// modelsLookupText is a failed request's bounded detail, or a fixed sentence
// when it has none: never the error's text. The sentence claims no network
// outcome: an HTTP 200 without a listing and a local failure that sent no
// request both reach it.
func modelsLookupText(l lookupDetail) string {
	if detail := lookupDetailText(l); detail != "" {
		return detail
	}
	return "the model listing could not be determined"
}

// modelsFailedRow is the row of an entry whose lookup failed (#857 spec
// section 13): a model its provider does not list is "not listed by" it, with
// the roles that named it when known; any other failure gives its bounded
// detail, or a fixed sentence. Each field is cleaned once.
func modelsFailedRow(o chainOutcome) string {
	row := cappedQuotedField(o.selector) + "\t"
	if o.cause != outcomeNotListed {
		return row + "lookup failed: " + modelsLookupText(o.lookup)
	}
	row += "not listed by " + cappedNamePart(o.key.Provider).s
	if len(o.roles) > 0 {
		quoted := make([]string, len(o.roles))
		for i, r := range o.roles {
			quoted[i] = cappedQuotedField(r)
		}
		row += " (role " + strings.Join(quoted, ", ") + ")"
	}
	return row
}

// renderModelLine formats one chain entry: selector, capabilities, and
// tool_call provenance. A MISSING entry appends the shared-key annotation (when
// another role declares caps for the same key) and a remediation hint line.
// The selector is cleaned once.
func renderModelLine(sel string, key provider.ModelKey, exp provider.ToolCallExplanation, cfg *config.Config, now time.Time) string {
	line := fmt.Sprintf("%s\tcaps=%s\t%s", quotedField(sel), exp.Caps.String(), toolCallField(exp, now))
	if opts := samplingDefaultsForKey(cfg, key); opts != nil {
		if field := samplingDefaultsField(opts); field != "" {
			line += "\t" + field
		}
	}

	if role, ok := declaringRole(cfg, key); ok {
		line += " (declared by model entry " + quotedField(role) + ")"
	}
	if !exp.Has {
		// remediationHint's %q is machine text in the preflight warnings;
		// this human line quotes the selector cleaned (same bytes for a plain
		// one). Keep the two sentences in step: the goldens pin both.
		line += "\n  if it supports function calling, add " + remediationCaps + " to the model entry for " + cappedQuotedField(sel) + " in models.json"
	}
	return line
}

func samplingDefaultsForKey(cfg *config.Config, key provider.ModelKey) *config.SamplingOptions {
	if cfg == nil {
		return nil
	}
	roles := make([]string, 0, len(cfg.Models))
	for role := range cfg.Models {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	for _, role := range roles {
		model := cfg.Models[role]
		if model.Provider == key.Provider && model.Name == key.Model && model.Options != nil {
			return model.Options
		}
	}
	return nil
}

func samplingDefaultsField(opts *config.SamplingOptions) string {
	parts := make([]string, 0, 3)
	if opts.Temperature != nil {
		parts = append(parts, fmt.Sprintf("temperature=%g", *opts.Temperature))
	}
	if opts.TopP != nil {
		parts = append(parts, fmt.Sprintf("top_p=%g", *opts.TopP))
	}
	if opts.TopK != nil {
		parts = append(parts, fmt.Sprintf("top_k=%d", *opts.TopK))
	}
	if len(parts) == 0 {
		return ""
	}
	return "sampling=" + strings.Join(parts, ",")
}

// toolCallField renders the tool_call verdict + its provenance source. A
// present bit reads "tool_call=yes (<source>)"; an absent bit reads
// "tool_call=MISSING" with its source. A probe verdict includes its age.
func toolCallField(exp provider.ToolCallExplanation, now time.Time) string {
	if exp.Has {
		return fmt.Sprintf("tool_call=yes (%s)", exp.Source)
	}
	if exp.State == "" || (exp.Source == "runtime" && exp.State == fingerprint.CapProbeInconclusive) {
		return "tool_call=MISSING (" + exp.Source + ")"
	}
	return fmt.Sprintf("tool_call=MISSING (probe: %s, %s)", exp.State, relAge(exp.TestedAt, now))
}

// relAge renders a coarse "Nh ago" / "Nm ago" / "Ns ago" age for a probe
// timestamp. Zero time yields "unknown time".
func relAge(t, now time.Time) string {
	if t.IsZero() {
		return "unknown time"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	default:
		return fmt.Sprintf("%ds ago", int(d/time.Second))
	}
}

// declaringRole walks cfg.Models for a config entry whose explicit
// Capabilities declare this key (same provider+name). It names the entry that
// declared the caps, which may be the chain entry itself (self-declaration) --
// still useful, since it tells the operator the caps are config-declared rather
// than catalog/probe-derived. Returns the first such role name found, or
// ok=false when no entry declares explicit caps for the key.
func declaringRole(cfg *config.Config, key provider.ModelKey) (string, bool) {
	if cfg == nil {
		return "", false
	}
	for role, m := range cfg.Models {
		if len(m.Capabilities) == 0 {
			continue
		}
		if m.Provider == key.Provider && m.Name == key.Model {
			return role, true
		}
	}
	return "", false
}

// modelsPhaseError is a golem models phase that failed: the phase, then
// whatever the cause's failure view names (#917 I4-D5, D9). Error() is
// format's text over err, its one %w.
func modelsPhaseError(phase, format string, err error) error {
	return newIndexRefusal([]string{phaseFailureText(err, phase)}, format, err)
}
