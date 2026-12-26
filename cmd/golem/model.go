package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// modelSetUseCase is the routing use case every /model set selection is
// planned under. The command switches the model this interactive agent runs
// on, so the use case is "agent" whatever the chosen ROLE is named -- a role
// called "coding" or "planning" still feeds the agent route, and stamping the
// role's name as a use case would make the planned route, the admitted
// destinations, and the constructed caller disagree (#476 I5).
const modelSetUseCase = "agent"

// resolveModelSelection turns a /model set argument into the ONE route the
// session would switch to, resolved against the process's frozen effective
// config (#376 M1). Pure: the only inputs are that frozen value and the
// user's text, so no registry, provider, or network access is reachable from
// here. Inventory and capability validation happen later, after the route's
// destinations have been admitted.
//
// Three rules, in order:
//
//  1. An exact configured role (a key of Config.Models) wins, and keeps its
//     complete ordered fallback chain including entries that are temporarily
//     unavailable -- availability is the Router's judgement, not the
//     selector's. A role literally named "recommend" is a role like any
//     other, never the recommend marker.
//  2. Otherwise, when the text before the FIRST slash is a configured
//     provider key, the entire remaining suffix is the model id: a slashed
//     id such as "meta-llama/Llama-3.3-70B-Instruct" survives whole.
//  3. Otherwise the whole input is a bare model id, qualified against the
//     sole configured provider. An unrecognized first segment is therefore
//     part of the id, NOT an unknown-provider error -- nothing here scans
//     model names or inventories to guess a provider, because Config.Models
//     keys are roles rather than aliases and a startup inventory would only
//     see providers that happened to refresh.
//
// The returned route is canonical before any shared parser sees it, which is
// what lets parseSelector/selectorProvider keep cutting at the first slash.
// Callers derive the CLI plan with chainPlanFor and feed this same value to
// network planning, so the consumed chain and the admitted one cannot
// diverge.
func resolveModelSelection(eff *providerbootstrap.Effective, input string) (providerbootstrap.PlannedRoute, selectorKind, error) {
	if eff == nil {
		return providerbootstrap.PlannedRoute{}, selectorUnset, fmt.Errorf("golem: /model set: no effective configuration")
	}
	sel := strings.TrimSpace(input)
	if sel == "" {
		return providerbootstrap.PlannedRoute{}, selectorUnset, fmt.Errorf("golem: /model set: empty selector")
	}
	cfg := eff.Config()

	if _, isRole := cfg.Models[sel]; isRole {
		route, err := providerbootstrap.PlanRoleRoute(cfg, sel, modelSetUseCase)
		if err != nil {
			return providerbootstrap.PlannedRoute{}, selectorUnset, fmt.Errorf("golem: /model set: %w", err)
		}
		return route, selectorRole, nil
	}

	if prov, model, qualified := strings.Cut(sel, "/"); qualified {
		if _, configured := cfg.Providers[prov]; configured {
			if model == "" {
				return providerbootstrap.PlannedRoute{}, selectorUnset, &modelSetError{selector: sel, provider: prov}
			}
			return providerbootstrap.PlannedRoute{UseCase: modelSetUseCase, Chain: []string{sel}}, selectorModel, nil
		}
	}

	// Materialize rejects a config with no providers, so the only ambiguity
	// left is "more than one".
	keys := make([]string, 0, len(cfg.Providers))
	for key := range cfg.Providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) != 1 {
		return providerbootstrap.PlannedRoute{}, selectorUnset, &modelSetError{selector: sel, providers: keys}
	}
	return providerbootstrap.PlannedRoute{UseCase: modelSetUseCase, Chain: []string{keys[0] + "/" + sel}}, selectorModel, nil
}

// modelSetError is /model set's refusal of a selector golem cannot route
// to one model, with the provider/model repair: a configured provider with no
// model id after it, or a bare id while several providers are configured.
// Its Error() is the text it replaced; it wraps nothing.
type modelSetError struct {
	selector  string
	provider  string   // the provider named before an empty model id
	providers []string // the configured providers, sorted, when the bare id is ambiguous; nil otherwise
}

func (e *modelSetError) Error() string {
	if e.providers == nil {
		return fmt.Sprintf("golem: /model set %s: empty model id after provider %s; use provider/model", quotedField(e.selector), quotedField(e.provider))
	}
	return fmt.Sprintf("golem: /model set %s: ambiguous with %d providers configured (%s); use provider/model",
		quotedField(e.selector), len(e.providers), displayField(strings.Join(e.providers, ", ")))
}

// humanFacts is what is wrong with the selector, then the repair.
func (e *modelSetError) humanFacts() []string {
	what := cappedQuotedField(e.selector) + " has no model id after provider " + cappedQuotedField(e.provider)
	if e.providers != nil {
		what = cappedQuotedField(e.selector) + " is ambiguous with " + strconv.Itoa(len(e.providers)) +
			" providers configured (" + cappedField(strings.Join(e.providers, ", ")) + ")"
	}
	return []string{what, "use provider/model"}
}

// modelPreparation is the input to the ONE post-admission preparation
// sequence startup and /model set share (#376 M4 steps 3-5). Every field is
// process state that is already frozen by the time it is read: the bundle's
// registry and router, the plan whose destinations admission just consented
// to, and the flag-sourced settings. Nothing here is re-resolved, and nothing
// here may run before the destination gate is installed -- preparation reads
// model metadata and may probe, so calling it earlier would perform the very
// I/O admission exists to gate.
type modelPreparation struct {
	models capChecker       // bundle.Models: the one registry
	router *provider.Router // bundle.Router: the one router the caller routes through
	plan   chainPlan        // the admitted chain AND the use case it routes as

	resolveEndpoint endpointResolver          // provider base_url/discovery path for diagnostics
	resolver        toolCallResolver          // nil under -no-cap-probe: no active probing
	observed        *observedEvidenceRecorder // passive real-run capability recorder (stays active under -no-cap-probe)

	// think is the RESOLVER input, not a flag: startup passes -think, and a
	// mid-session switch passes thinkFlagValue of the accepted current
	// options so a rejected value is never resurrected.
	think string

	inputCeiling  int // -input-ceiling: explicit override, 0 => derive
	outputReserve int // -output-reserve
	pressureWarn  int // -pressure-warn percent, 0 disables the band
}

// preparedModel is everything the post-admission sequence resolves for one
// route. It deliberately stops short of the orchestrator and the runtime: a
// caller validates this whole value first and only then publishes, so a
// failed preparation installs nothing.
type preparedModel struct {
	plan         chainPlan              // the plan these outputs were resolved for
	warnings     []string               // per-entry preflight diagnostics, in chain order
	outcomes     []chainOutcome         // the same checks, typed, for the human writers
	thinkOpts    provider.ModelOptions  // ONLY Think/ThinkEffort are meaningful
	thinkIgnored *thinkIgnored          // set when thinking was cleared
	ceiling      inputCeilingResolution // value + source, for the startup/status line
	budget       agent.Budget           // derived from the ceiling, reserve, and warn percent
	caller       agent.ModelCaller      // strict chain caller for the orchestrator factory
}

// prepareModel runs the post-admission preparation for one already-admitted
// route: tool-capability preflight, thinking resolution, input-ceiling
// derivation, and the budget/caller the orchestrator factory consumes.
//
// The order matters. Preflight runs first so a chain that cannot route a
// tool-capable model fails before any ceiling or thinking decision is derived
// from it, and its error is returned UNWRAPPED so the caller's classification
// (isPreflightCapabilityError => caller misuse, anything else => provider
// pre-run failure) keeps working. Per-entry warnings are returned on the
// failure path too, because the caller folds them into its own warning list
// before returning.
func prepareModel(ctx context.Context, in modelPreparation) (preparedModel, error) {
	// newActiveChainCaller RETAINS the slice it is handed, so the caller this
	// function builds must never share backing storage with a chain its
	// caller still owns: a later switch that reused that array would reach
	// into a live caller. Every output below carries this owned copy.
	in.plan.chain = slices.Clone(in.plan.chain)
	warnings, outcomes, err := preflightToolCapable(ctx, in.models, chainRoute{
		chain: in.plan.chain, roles: in.plan.roles, label: in.plan.useCase, kind: chainAgent,
	}, in.resolveEndpoint, in.resolver)
	if err != nil {
		return preparedModel{plan: in.plan, warnings: warnings, outcomes: outcomes}, err
	}
	thinkOpts, ignored, err := resolveThinkOptions(ctx, in.models, in.plan.chain, in.think)
	if err != nil {
		return preparedModel{}, err
	}
	ceiling, err := resolveInputCeiling(ctx, in.models, in.plan.chain, in.plan.useCase,
		in.inputCeiling, in.outputReserve, in.resolver != nil)
	if err != nil {
		return preparedModel{}, err
	}
	budget := agent.Budget{InputCeiling: ceiling.ceiling, OutputReserve: in.outputReserve}
	if in.pressureWarn > 0 {
		// The agent package owns the band layout (single source of truth for
		// the monotonic clamp + defaults); golem only supplies the fraction.
		budget.Pressure = agent.PressureThresholdsForWarn(float64(in.pressureWarn) / 100)
	}
	return preparedModel{
		plan:         in.plan,
		warnings:     warnings,
		outcomes:     outcomes,
		thinkOpts:    thinkOpts,
		thinkIgnored: ignored,
		ceiling:      ceiling,
		budget:       budget,
		caller:       newActiveChainCallerWithObserver(in.router, in.plan, in.observed),
	}, nil
}

// selectorKind records what kind of name the selector was where the selection
// was made, so the status line never guesses a kind from the text later.
type selectorKind uint8

const (
	selectorUnset selectorKind = iota
	selectorRole
	selectorModel
)

// modelSelection is the CLI's private record of WHICH model this session runs
// on (#376 M4 step 8). It is initialized at startup from exactly the values
// startup itself used and replaced wholesale after a successful publication.
//
// chain is OWNED. newActiveChainCaller keeps the slice it is handed, so a
// selection that aliased a caller's slice would let a later switch reach into
// a live caller.
type modelSelection struct {
	requested     string             // the selector text: the configured role at startup, the /model set argument after a switch
	requestedKind selectorKind       // what requested names, recorded where it was chosen
	chain         []string           // canonical chain, owned copy; empty under useRecommend
	useCase       string             // the routing use case the chain is served under
	useRecommend  bool               // startup recommendation mode; the first successful set clears it for good
	ceilingSource inputCeilingSource // which rule produced the live input ceiling
	// The chain entries behind a default ceiling, as the ceiling line
	// names them; "" otherwise.
	ceilingFallbackFrom string
	// The default ceiling's cause, as inputCeilingResolution records it, so
	// /status and /model name its cause and repair (#857, #890).
	ceilingReason          fallbackReason
	ceilingSelectors       []string
	ceilingFailedLookups   []string
	ceilingHasUsableWindow bool
	ceilingExplicitReserve bool
	// checkOutcomes are this selection's last published tool-capability
	// check: what /status and the startup notes read (#857).
	checkOutcomes []chainOutcome

	// Frozen preparation inputs: the exact bundle and flag values startup
	// passed to BuildNetworkPlan, prepareModel, newDispatchTool, and
	// newOrchestratorFactory. A switch reuses them verbatim -- there is one
	// registry, one router, and one effective config for the process, and
	// re-resolving any of them could make the consumed route and the admitted
	// route disagree (#376 M2).
	effective       *providerbootstrap.Effective
	models          capChecker
	router          *provider.Router
	resolveEndpoint endpointResolver
	resolver        toolCallResolver          // nil under -no-cap-probe: no active probing
	observedLog     fingerprint.EvidenceStore // passive real-run capability evidence store (stays active under -no-cap-probe)
	readsSaved      bool                      // readsSavedAnswers at startup: -probe-all's saved answer reaches a later run
	planOpts        providerbootstrap.PlanOptions
	flags           flags
	orchVerifier    agent.Verifier // the REPL's VerifierSlot (#576), or nil outside the REPL
	dispatchNotify  func(string)   // newDispatchTool's completion-notice sink; nil when dispatch is off
}

// followsParentDispatch reports whether the default parent-following dispatch
// tool must be rebuilt for a new selection. An explicit -dispatch-role keeps
// its own independent startup route (#376 M5), so it is excluded.
func (s modelSelection) followsParentDispatch() bool {
	return s.flags.dispatch && s.flags.dispatchRole == ""
}

// startupSelector is the selector text the /model status echoes before any
// switch: the ROLE the active route resolved from, which is exactly what a
// user would type at /model set to reproduce it. Recommendation mode and a
// config-less run have no such role, so they report the empty string.
func startupSelector(cfg *config.Config, route providerbootstrap.PlannedRoute) string {
	if cfg == nil || route.Recommend || route.SuppliedByUseCase == "" {
		return ""
	}
	return cfg.Defaults[route.SuppliedByUseCase]
}

// startupSelectorKind is selectorRole exactly when startupSelector names one.
func startupSelectorKind(cfg *config.Config, route providerbootstrap.PlannedRoute) selectorKind {
	if startupSelector(cfg, route) != "" {
		return selectorRole
	}
	return selectorUnset
}

// chainLine renders the /model "chain:" line. Recommendation mode names the
// strategy rather than a head selector: calling a chain head the serving
// model is exactly the confusion M6 forbids.
func (s modelSelection) chainLine() string {
	if s.useRecommend || len(s.chain) == 0 {
		return fmt.Sprintf("model recommendation (use case: %s)", s.useCase)
	}
	return fmt.Sprintf("%s (strict; use case: %s)", strings.Join(s.chain, " -> "), s.useCase)
}

// modelStatusChainLine is the /model "chain:" line, cleaned as the role and
// model lines are.
func modelStatusChainLine(s modelSelection) string { return "chain: " + displayField(s.chainLine()) }

// modelStatusUsage is the single line every malformed /model form prints.
// Reaching it resolves nothing, so a malformed command performs no provider
// I/O (#376 M1).
const modelStatusUsage = "usage: /model [set <role|name>]"

// dispatchNotifySink adapts the late-bound dispatch notice sink for
// sess.selection. It is nil-safe because the notifier only exists when
// -dispatch is on, and a method value on a nil notifier would panic the first
// time a child finished.
func dispatchNotifySink(n *feedbackNotifier) func(string) {
	if n == nil {
		return nil
	}
	return n.notify
}

// destinationGrantRetainedNotice is appended to a /model set failure ONLY
// when the admission wrapper actually admitted new or renewed remote consent
// before that failure (#376 M6). Reusing an existing grant, a local
// destination, or an exact -allow-destination flag must not produce it:
// saying "a grant was retained" when none was taken teaches the user to run
// /grants clear for nothing.
const destinationGrantRetainedNotice = "destination grant retained for this session; use /grants clear to revoke"

// handleModel implements /model and /model set (#376 M6). The bare form is
// entirely read-only -- no lookup, probe, or model call -- and every
// malformed form stops at the usage line before anything is resolved.
func handleModel(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	switch {
	case len(fields) == 1:
		writeModelStatus(out, sess)
	case len(fields) == 3 && fields[1] == "set":
		handleModelSet(ctx, out, sess, fields[2])
	default:
		_, _ = fmt.Fprintln(out, modelStatusUsage)
	}
}

// modelSwitch is the fully prepared candidate one /model set publishes. Every
// field is allocated and validated BEFORE ReplaceConfiguration is called, so
// a failure anywhere above installs nothing and the bookkeeping that follows
// a successful publication is infallible (#376 M4 steps 7-8).
type modelSwitch struct {
	selection   modelSelection
	tools       []agent.Tool
	orch        *agent.Orchestrator
	newOrch     func() *agent.Orchestrator
	options     provider.ModelOptions
	budget      agent.Budget
	thinkNotice string
	// routes are the candidate's planned routes: the active route, then the
	// parent-following dispatch route when dispatch follows the parent.
	// handleModelSet publishes them to the session's route slots.
	routes []providerbootstrap.PlannedRoute
}

// handleModelSet runs the whole switch synchronously inside slash dispatch
// (#376 M6): the next goal is read only after this returns, under whichever
// configuration won. Ctrl-C scopes to this operation through interruptContext,
// whose deferred cancel joins the watcher before the prompt comes back.
//
// Publication decides success. A cancellation observed before
// ReplaceConfiguration preserves the old tuple; one arriving afterwards must
// not misreport a committed switch as a rollback, so nothing below the
// publication can fail.
func handleModelSet(ctx context.Context, out io.Writer, sess *replSession, arg string) {
	ctx, cancel := interruptContext(ctx, sess.interrupts)
	defer cancel()

	endTurn, gateErr := sess.turnGate.BeginTurn(ctx)
	if gateErr != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "model unchanged: ", "the background index could not yield", callerSwitchRefused, gateErr))
		return
	}
	defer endTurn()

	// Before the first goal the servers are still to be found and read, but
	// the startup chain is not checked: a chain that fails its check is what
	// this command repairs (#946). The candidate is prepared on that stack,
	// which the session keeps only if the switch succeeds.
	var backend *lazyBackend
	if sess.lazyPreflight.pending() {
		var berr error
		if backend, berr = sess.prepareLazyBackend(ctx, out); berr != nil {
			reportLazyPreflightError(ctx, out, sess, berr)
			return
		}
		before := sess.selection
		sess.selection = backend.selectionOn(sess.selection)
		defer func() {
			if sess.lazyPreflight.backend != backend { // never committed
				sess.selection = before
				backend.rollback()
			}
		}()
	}

	sw, newGrantAdmitted, err := prepareModelSwitch(ctx, sess, arg)
	if err == nil {
		// Last look before authority changes hands. ReplaceConfiguration
		// rechecks under its own publication lock; this check keeps a
		// cancellation raised during preparation from reaching it at all.
		if err = ctx.Err(); err == nil {
			err = sess.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
				System:       sess.baseSystem,
				Tools:        sw.tools[sess.readToolCount:],
				ModelOptions: sw.options,
				Orchestrator: sw.orch,
				Budget:       sw.budget,
			})
		}
	}
	if err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "model unchanged: ", "the chain failed its tool-capability check", callerSwitchRefused, err))
		if newGrantAdmitted {
			_, _ = fmt.Fprintln(out, destinationGrantRetainedNotice)
		}
		if errors.Is(err, errConsentNotShown) {
			sess.consentNotShown = &commandConsentError{command: "/model set", err: err} // runREPL ends the session
		}
		return
	}
	// Infallible CLI bookkeeping, in the synchronous handler, before the next
	// prompt (#376 M4 step 8).
	sess.selection = sw.selection
	if sess.selection.followsParentDispatch() {
		sess.dispatchChain = slices.Clone(sess.selection.chain)
	}
	sess.routes = switchedRoutes(sess, sw.routes)
	sess.tools = sw.tools
	sess.orch = sw.orch
	sess.newOrchestrator = sw.newOrch
	sess.pressure = nil // the old sample described a request the old model assembled
	sess.lastModel = "" // nothing has routed on the new selection yet
	if backend != nil {
		// The rest of the deferred preflight (an explicit dispatch chain, the
		// tools bound to the startup stack) still runs before the first goal,
		// now over the chain this command just checked and reports below.
		problems := sess.commitLazyBackend(ctx, backend)
		sess.lazyPreflight.plan, sess.lazyPreflight.chainReported = chainPlanFor(sw.routes[0]), true
		if block := renderNeedsAttention(styleFor(sess.stdoutFile, sess.noColor), problems, false, ""); block != "" {
			_, _ = fmt.Fprintln(out, block)
		}
	}
	sess.recomputeTurnGateContention()
	if sw.thinkNotice != "" {
		_, _ = fmt.Fprintln(out, sw.thinkNotice)
	}
	if report := renderSwitchOutcomes(responseStyle(sess.stdoutFile, sess.noColor), "", sw.selection.checkOutcomes, sess.repairFacts(), callerSwitchWarned); report != "" {
		_, _ = fmt.Fprintln(out, report)
	}
	writeModelStatus(out, sess)
}

// recipeHintRefusedLead is what a refused recipe model hint's line says
// before the failure view.
const recipeHintRefusedLead = "recipe model hint refused: "

// refusalText is a refused command's response after lead, newline included.
// A consent surface that could not be shown reads the failure view's facts on
// one line (#917). A check the user interrupted says so in a fixed line: its outcomes
// would misreport the interrupt, and its error can carry an earlier server's
// text. Chain outcomes are drawn as entries worded for caller, styled on the
// session's stdout; a destination denial reads the failure view; a refused
// redirect is a fixed sentence. A recipe's refusal says its hint was refused
// before each of these; anything else reads the view, or the fallback that
// names what the caller could not do.
func refusalText(ctx context.Context, sess *replSession, lead, summary string, caller callerKind, err error) string {
	return refusalTextFor(ctx, sess, sess.repairFacts, lead, summary, caller, err)
}

// refusalTextFor is refusalText with its own repairs: a refused /use
// checked another profile's chain, so its repairs name that profile's file.
func refusalTextFor(ctx context.Context, sess *replSession, repairs func() repairFacts, lead, summary string, caller callerKind, err error) string {
	refused := lead
	if caller == callerRecipeRefused {
		refused += recipeHintRefusedLead
	}
	if errors.Is(err, errConsentNotShown) {
		return refused + describeFailure(err).line(consentNotShownText) + "\n"
	}
	if oe, ok := preflightOutcomesOf(err); ok {
		if ctx.Err() != nil {
			// Any cause but outcomeNotChecked: the caller's plain consequence.
			return lead + "the check was interrupted. " + caller.consequenceFor(outcomeCheckFailed, 1) + "\n"
		}
		rf := repairs()
		if groups := groupOutcomes(oe.outcomes, rf, false); len(groups) > 0 {
			return renderCommandResponse(responseStyle(sess.stdoutFile, sess.noColor), lead, summary, outcomeEntries(groups, caller, rf), false, false) + "\n"
		}
	}
	var denied *provider.DestinationDeniedError
	if errors.As(err, &denied) {
		return refused + describeFailure(err).line(destinationNotAdmittedText) + "\n"
	}
	if errors.Is(err, provider.ErrRedirectRefused) {
		return refused + redirectRefusedText + "\n"
	}
	fallback := "the model could not be switched"
	if caller == callerRecipeRefused {
		fallback = "the hinted model could not be applied"
	}
	return refused + describeFailure(err).line(fallback) + "\n"
}

// renderSwitchOutcomes is what a successful switch reports about its chain
// check (no trailing newline): the problem entries worded for caller, then a
// note per deferred entry. A clean switch reports nothing.
func renderSwitchOutcomes(style consoleStyle, lead string, outs []chainOutcome, rf repairFacts, caller callerKind) string {
	var problems [][]chainOutcome
	var lines []string
	// Chain entries, by position: a not-listed group holds several, and a bare
	// selector checked on two providers is one entry with two outcomes.
	entries := map[int]bool{}
	for _, g := range groupOutcomes(outs, rf, true) {
		if g[0].cause != outcomeDeferred {
			problems = append(problems, g)
			for _, o := range g {
				entries[o.position] = true
			}
			continue
		}
		note := append([]textPart{plain("note: ")}, outcomeEntry(g, caller, rf).headline...)
		lines = append(lines, wrapParts(note, style.width, "", "   ")...)
	}
	if len(problems) > 0 {
		summary := plural(len(entries), "chain entry needs attention", "chain entries need attention")
		lines = append([]string{renderCommandResponse(style, lead, summary, outcomeEntries(problems, caller, rf), false, false)}, lines...)
	}
	return strings.Join(lines, "\n")
}

// prepareModelSwitch resolves, admits, and builds a complete candidate
// without touching the session. The returned boolean is the admission
// wrapper's newGrantAdmitted: it is retained through every later step so a
// failure can say whether a remote grant is now standing.
func prepareModelSwitch(ctx context.Context, sess *replSession, arg string) (modelSwitch, bool, error) {
	if sess.runtime == nil {
		return modelSwitch{}, false, errors.New("golem: /model set: runtime unavailable")
	}

	// 1. Selector -> the ONE planned route everything downstream consumes.
	route, kind, err := resolveModelSelection(sess.selection.effective, arg)
	if err != nil {
		return modelSwitch{}, false, err
	}

	return prepareModelRoute(ctx, sess, route, arg, kind)
}

// prepareModelRoute admits and prepares an already resolved interactive route.
func prepareModelRoute(ctx context.Context, sess *replSession, route providerbootstrap.PlannedRoute, requested string, kind selectorKind) (modelSwitch, bool, error) {
	if sess.runtime == nil {
		return modelSwitch{}, false, errors.New("golem: /model set: runtime unavailable")
	}
	sel := sess.selection

	// 2. Candidate reachability, then ONE additive admission decision for the
	// complete proposal -- before any candidate metadata I/O.
	routes := []providerbootstrap.PlannedRoute{route}
	if sel.followsParentDispatch() {
		// Children follow the parent, so the dispatch purpose must be
		// admitted in the SAME decision; asking about it later would split
		// one consent question in two.
		routes = append(routes, providerbootstrap.PlannedRoute{UseCase: dispatchUseCase, Chain: route.Chain, Roles: route.Roles})
	}
	netPlan, err := providerbootstrap.BuildNetworkPlan(sel.effective, routes, sel.planOpts)
	if err != nil {
		return modelSwitch{}, false, err
	}
	newGrantAdmitted := false
	if sess.destAdmission != nil {
		if newGrantAdmitted, err = sess.destAdmission.extend(ctx, netPlan.Edges); err != nil {
			return modelSwitch{}, newGrantAdmitted, err
		}
	}

	// 3. The shared post-admission sequence. The thinking input is the
	// ACCEPTED current state, never the startup flag, so a value the session
	// rejected cannot come back with a new chain.
	prep, err := prepareModel(ctx, modelPreparation{
		models:          sel.models,
		router:          sel.router,
		plan:            chainPlanFor(route),
		resolveEndpoint: sel.resolveEndpoint,
		resolver:        sel.resolver,
		observed:        newObservedEvidenceRecorder(sel.observedLog, sel.effective),
		think:           thinkFlagValue(sess.runtime.ModelOptions()),
		inputCeiling:    sel.flags.inputCeiling,
		outputReserve:   sel.flags.outputReserve,
		pressureWarn:    sel.flags.pressureWarn,
	})
	if err != nil {
		return modelSwitch{}, newGrantAdmitted, err
	}

	// 4. Parent-following dispatch, replaced IN PLACE so every other tool
	// keeps its index and readToolCount/mountAt/writeToolCount still describe
	// the slice.
	newTools := sess.tools
	if sel.followsParentDispatch() {
		if newTools, err = rebuildDispatchTool(sess, prep.plan.chain, prep.ceiling.ceiling); err != nil {
			return modelSwitch{}, newGrantAdmitted, err
		}
	}

	// 5. The orchestrator factory, rebound so no later rebuild can revive the
	// startup caller.
	newOrch := newOrchestratorFactory(prep.caller, sel.flags, sel.orchVerifier, sess.canary)

	next := sel
	next.requested = requested
	next.requestedKind = kind
	// A THIRD copy, not prep.plan.chain: that array is already retained by the
	// caller prepareModel built and, under default dispatch, by the child
	// caller rebuildDispatchTool built from it. The selection is the one
	// holder a later command can be tempted to rewrite in place, so it owns
	// its own (#376 M4 step 8).
	next.chain = slices.Clone(prep.plan.chain)
	next.useCase = prep.plan.useCase
	next.useRecommend = false // the first successful set is strict for the process lifetime
	next.ceilingSource = prep.ceiling.source
	next.ceilingFallbackFrom = prep.ceiling.fallbackFrom
	next.ceilingReason = prep.ceiling.fallbackReason
	next.ceilingSelectors = prep.ceiling.fallbackSelectors
	next.ceilingFailedLookups = prep.ceiling.failedLookups
	next.ceilingHasUsableWindow = prep.ceiling.hasUsableWindow
	next.ceilingExplicitReserve = prep.ceiling.explicitReserve
	next.checkOutcomes = prep.outcomes
	return modelSwitch{
		selection:   next,
		tools:       newTools,
		orch:        newOrch(),
		newOrch:     newOrch,
		options:     applyThinkOptions(sess.runtime.ModelOptions(), prep.thinkOpts),
		budget:      prep.budget,
		thinkNotice: prep.thinkIgnored.notice(),
		routes:      routes,
	}, newGrantAdmitted, nil
}

// switchedRoutes is sess.routes with the active route's slot, and the
// parent-following dispatch route's when there is one (never the active
// slot), replaced by a published switch's routes: a fresh slice, so nothing
// sharing the old one changes. A session without route slots keeps its
// routes.
func switchedRoutes(sess *replSession, routes []providerbootstrap.PlannedRoute) []providerbootstrap.PlannedRoute {
	i, j := sess.activeRoute, sess.dispatchRoute
	if i < 0 || i >= len(sess.routes) || len(routes) == 0 {
		return sess.routes
	}
	next := slices.Clone(sess.routes)
	next[i] = routes[0]
	if j >= 0 && j < len(next) && j != i && len(routes) > 1 {
		next[j] = routes[1]
	}
	return next
}

// dispatchToolIndex locates the single registered dispatch tool. Exactly one
// must exist when the feature is enabled: zero means the candidate would
// publish a tool set the orchestrator's invocation limit names but cannot
// find, and two means an earlier rebuild appended instead of replacing.
func dispatchToolIndex(tools []agent.Tool) (int, error) {
	idx, found := -1, 0
	for i, t := range tools {
		if t != nil && t.Spec().Name == agenttools.DispatchToolName {
			found++
			if idx < 0 {
				idx = i
			}
		}
	}
	if found != 1 {
		return 0, fmt.Errorf("golem: /model set: dispatch is enabled but %d dispatch tools are registered; expected exactly one", found)
	}
	return idx, nil
}

// rebuildDispatchTool returns a CLONE of the session tools with the dispatch
// entry replaced at its own index by one built for the new chain: new caller,
// the parent's ceiling, and fan-out re-derived from the router's cached slot
// capacity. The child-visible tool set is the exact prefix that preceded
// dispatch at startup -- the read-only tools, before memory, write, exec,
// delegate, and MCP were appended -- so children keep seeing what they saw
// and nothing else.
//
// childCeiling is the PARENT's resolved ceiling, not a second resolution.
// modelSetUseCase and dispatchUseCase are the same constant, so a recompute
// over the same chain, models, and flags could only ever reproduce the value
// prepareModel already derived; startup follows the same rule for the
// parent-following case. Passing it keeps the child's ceiling and the child's
// route (which uses dispatchUseCase below) one decision.
func rebuildDispatchTool(sess *replSession, chain []string, childCeiling int) ([]agent.Tool, error) {
	idx, err := dispatchToolIndex(sess.tools)
	if err != nil {
		return nil, err
	}
	sel := sess.selection
	fan := resolveDispatchFanout(sel.router.SlotCapacity, chain)
	caller := newRouterChainCallerWithObserver(sel.router, chain, dispatchUseCase, newObservedEvidenceRecorder(sel.observedLog, sel.effective))
	dpt, err := newDispatchTool(caller, sel.flags,
		agent.Budget{InputCeiling: childCeiling, OutputReserve: sel.flags.outputReserve},
		fan, sel.dispatchNotify, sess.tools[:idx], sess.canary)
	if err != nil {
		return nil, err
	}
	next := slices.Clone(sess.tools)
	next[idx] = dpt
	return next, nil
}

// writeModelStatus renders the M6 status block. Each line comes from the
// authority that owns it: the selection for the requested selector, canonical
// chain, use case, strictness, and ceiling SOURCE; the runtime's current
// snapshot for the ceiling VALUE and the thinking mode; and the session for
// the last model actually routed. Reading the ceiling value from the runtime
// rather than from a remembered resolution is what keeps the display honest
// after a switch.
func writeModelStatus(out io.Writer, sess *replSession) {
	if sess.runtime == nil {
		// Same shape as /think and /context in a runtime-less session: one
		// line, no half-rendered block.
		_, _ = fmt.Fprintln(out, "model: runtime unavailable")
		return
	}
	sel := sess.selection
	// Selector text comes from models.json or the /model set argument, and
	// the last routed name from the provider: render each as one inert line.
	switch {
	case sel.requested == "":
		// Startup recommendation mode: no role was configured, so there is no
		// selector text to echo.
		_, _ = fmt.Fprintln(out, "model: none configured")
	case sel.requestedKind == selectorRole:
		_, _ = fmt.Fprintf(out, "role: %s\n", displayField(sel.requested))
	default:
		_, _ = fmt.Fprintf(out, "model: %s\n", displayField(sel.requested))
	}
	_, _ = fmt.Fprintln(out, modelStatusChainLine(sel))
	_, _ = fmt.Fprintln(out, inputCeilingResolution{
		ceiling:           sess.runtime.Budget().InputCeiling,
		source:            sel.ceilingSource,
		fallbackFrom:      sel.ceilingFallbackFrom,
		fallbackReason:    sel.ceilingReason,
		fallbackSelectors: sel.ceilingSelectors,
		failedLookups:     sel.ceilingFailedLookups,
		hasUsableWindow:   sel.ceilingHasUsableWindow,
		explicitReserve:   sel.ceilingExplicitReserve,
	}.line())
	_, _ = fmt.Fprintln(out, formatThinkOptions(sess.runtime.ModelOptions()))
	last := sess.lastModel
	if last == "" {
		last = "not yet routed"
	}
	_, _ = fmt.Fprintf(out, "last routed: %s\n", displayField(last))
}
