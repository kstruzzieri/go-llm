package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync/atomic"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// lazyStartupPreflight holds the frozen startup inputs needed to run
// network-dependent provider preparation (backend discovery, provider
// inventory refresh, model capability/thinking/ceiling preflight, and dispatch
// preflight) lazily before the first interactive inference call (#946).
//
// It runs in two stages. The server stage (prepareLazyBackend) finds the
// servers and reads their model lists. The chain stage (ensurePreflight)
// checks the selected models. /model set runs only the first, because the
// startup chain can be the very thing the command is there to replace.
//
// Everything but the two atomics belongs to the session goroutine. The
// background index job reads those, and must never block here: the session
// goroutine joins that job from inside the preflight.
type lazyStartupPreflight struct {
	done atomic.Bool
	// indexYielded records that the index job stopped quietly because this
	// preflight was still to run; the preflight then starts it again.
	indexYielded atomic.Bool

	// backend is the committed server stage; nil until one commits.
	backend *lazyBackend
	// chainReported is set once /model set has checked and reported the chain
	// in plan, so the chain stage does not repeat those problems.
	chainReported bool

	cfg            *config.Config
	eff            *providerbootstrap.Effective
	bundle         *providerbootstrap.Bundle // the startup bundle, its model lists unread
	activeRoute    providerbootstrap.PlannedRoute
	plan           chainPlan // the chain the chain stage checks; /model set replaces it
	netPlan        *providerbootstrap.NetworkPlan
	f              flags
	origin         config.Origin
	loaded         bool
	explicitURL    string
	targetKey      string
	gate           *provider.DestinationGate
	adm            *destinationAdmission
	profileStore   fingerprint.Store
	evidenceLog    fingerprint.EvidenceStore
	observedLog    fingerprint.EvidenceStore
	capStatus      fingerprint.StoreStatus
	credStore      config.CredentialStore
	evidenceCfg    *atomic.Pointer[config.Config]
	droles         [][]string
	delegateChain  []string
	summarizeChain []string
	embChain       []string
	embChainErr    error
	autoErr        error
	usage          *usageLedger
	dispatchNotice *feedbackNotifier
	stderr         io.Writer
}

// markDone disables deferred startup preflight (for example after /use
// replaces the entire provider stack).
func (lp *lazyStartupPreflight) markDone() {
	if lp != nil {
		lp.done.Store(true)
	}
}

// pending reports whether deferred startup preflight still needs to run.
func (lp *lazyStartupPreflight) pending() bool {
	return lp != nil && !lp.done.Load()
}

// yieldIndex reports whether a failed background index job should stop
// quietly: the deferred preflight can still move or reach its server, and
// starts the job again when it completes. The store comes before the check so
// a preflight finishing at the same moment sees the yield.
func (lp *lazyStartupPreflight) yieldIndex() bool {
	if lp == nil {
		return false
	}
	lp.indexYielded.Store(true)
	return lp.pending()
}

// lazyBackend is a provider stack the server stage prepared: the startup
// bundle with its model lists read, or a new bundle on a discovered port.
type lazyBackend struct {
	res             backendResolution
	bundle          *providerbootstrap.Bundle
	rebuilt         bool
	resolveEndpoint endpointResolver
	resolver        toolCallResolver
	repairs         func() repairFacts
	rollback        func() // undoes an uncommitted stage
}

// selectionOn is sel routed through b's provider stack.
func (b *lazyBackend) selectionOn(sel modelSelection) modelSelection {
	sel.effective = b.bundle.Effective
	sel.models = b.bundle.Models
	sel.router = b.bundle.Router
	sel.resolveEndpoint = b.resolveEndpoint
	sel.resolver = b.resolver
	return sel
}

// prepareLazyBackend runs the server stage without publishing it. The caller
// commits the result or rolls it back. A committed stage is returned as is.
func (s *replSession) prepareLazyBackend(ctx context.Context, out io.Writer) (*lazyBackend, error) {
	lp := s.lazyPreflight
	if lp.backend != nil {
		return lp.backend, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	progressOut := out
	if progressOut == nil {
		progressOut = lp.stderr
	}
	progress := probeProgressPrinter(progressOut, configuredKeys(lp.cfg, lp.netPlan.Routes))
	activeRouteCopy := lp.activeRoute
	backendRes, err := resolveBackend(ctx, lp.eff.Config(), backendResolveOpts{
		flagBaseURL:    lp.f.baseURL,
		flagSet:        lp.f.baseURLSet,
		noProbe:        lp.f.noProbe,
		lookupEnv:      os.LookupEnv,
		prober:         openaicompat.DiscoverBaseURL,
		activeRoute:    &activeRouteCopy,
		guardCandidate: discoveryCandidateGuard(ctx, lp.targetKey),
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b := &lazyBackend{res: backendRes, bundle: lp.bundle, rollback: func() {}}
	if backendRes.source == "discovered" && backendRes.baseURL != "" {
		var (
			origDest   provider.Destination
			hadOrigPin bool
		)
		if origPC, ok := lp.eff.Config().Providers[backendRes.providerKey]; ok {
			if d, derr := provider.NewDestination(backendRes.providerKey, origPC.BaseURL); derr == nil && d.IsLocal() {
				origDest, hadOrigPin = d, true
			}
		}
		b.rollback = func() {
			if b.rebuilt {
				_ = b.bundle.Close()
			}
			if hadOrigPin {
				lp.adm.restoreLoopback(backendRes.providerKey, origDest)
			}
			s.recomputeTurnGateContention()
		}
		pinned, perr := provider.NewDestination(backendRes.providerKey, backendRes.baseURL)
		if perr != nil {
			return nil, fmt.Errorf("golem: pin discovered backend: %w", perr)
		}
		if perr := lp.adm.pinLoopback(backendRes.providerKey, pinned); perr != nil {
			return nil, perr
		}
		rebuilt, berr := providerbootstrap.New(ctx, providerbootstrap.Options{
			Config:                          lp.cfg,
			OllamaURLOverride:               lp.f.ollamaURL,
			OpenAICompatURLOverrideProvider: backendRes.providerKey,
			OpenAICompatURLOverride:         backendRes.baseURL,
			FingerprintProfileStore:         lp.profileStore,
			EvidenceLog:                     lp.evidenceLog,
			CapabilityProbeProgress:         progress,
			DestinationGate:                 lp.gate,
			ActiveProviders:                 lp.netPlan.ActiveProviders,
			ContentGuard:                    lp.f.interceptors,
			ProbeUsageObserver: func(k provider.ModelKey, u provider.Usage) {
				lp.usage.addSide("probe", k.String(), u)
			},
			SlotProbeGate:   s.turnGate.TryAcquireProbe,
			ConfigOrigin:    lp.origin.Source,
			CredentialStore: lp.credStore,
		})
		if berr != nil {
			b.rollback()
			return nil, fmt.Errorf("bootstrap providers: %w", berr)
		}
		b.bundle, b.rebuilt = rebuilt, true
		if lp.evidenceCfg != nil {
			lp.evidenceCfg.Store(rebuilt.Config)
		}
		// Discovery may have moved the provider onto a contended loopback port;
		// update contention and drain any in-flight background work before
		// sending prepareModel probes (#946).
		s.updateTurnGateContentionFor(rebuilt.Effective.Config())
		if derr := s.turnGate.DrainBackground(ctx); derr != nil {
			b.rollback()
			return nil, derr
		}
	} else {
		warnings, listings, rerr := b.bundle.RefreshActiveProviders(ctx, lp.gate, lp.netPlan.ActiveProviders)
		if rerr != nil {
			return nil, fmt.Errorf("bootstrap providers: %w", rerr)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var retained []error
		for _, w := range b.bundle.Warnings {
			var pw *providerbootstrap.ProviderWarning
			if errors.As(w, &pw) && (pw.Op == "register" || pw.Op == "credential") {
				retained = append(retained, w)
			}
		}
		b.bundle.Warnings = append(retained, warnings...)
		b.bundle.Listings = listings
	}

	b.resolveEndpoint = newPreflightEndpointResolver(b.bundle.Config, lp.f.ollamaURL, backendRes.providerKey, backendRes.diagSource())
	if !lp.f.noCapProbe && lp.evidenceLog != nil {
		b.resolver = b.bundle.Models
	}
	b.repairs = func() repairFacts {
		return newRepairFacts(b.bundle.Config, lp.origin, lp.loaded, repairRun{
			planning:          lp.f.goalSet,
			ollamaOverride:    lp.f.ollamaURL != "",
			readsSaved:        readsSavedAnswers(b.resolver, lp.capStatus),
			probeAllElsewhere: probeAllElsewhere(lp.cfg, lp.activeRoute, backendRes, lp.explicitURL, lp.f.noProbe),
		}, b.resolveEndpoint)
	}
	return b, nil
}

// commitLazyBackend moves the session onto b, once, and returns what the user
// must know about retrieval on the new stack. The caller has already published
// a configuration that uses b, so nothing here can fail.
func (s *replSession) commitLazyBackend(ctx context.Context, b *lazyBackend) []attentionEntry {
	lp := s.lazyPreflight
	if lp.backend == b {
		return nil
	}
	lp.backend = b
	s.selection = b.selectionOn(s.selection)
	if !b.rebuilt {
		return nil
	}
	s.switchedBundles = append(s.switchedBundles, b.bundle)
	if s.summarizer != nil && !lp.f.noCompress {
		s.summarizer.Set(agent.NewRouterSummarizerWithUsage(b.bundle.Router, lp.summarizeChain, func(model string, u provider.Usage) {
			lp.usage.addSide("summarize", model, u)
		}))
	}
	s.prices = priceLookup(b.bundle.Prices)
	s.thinkModels = b.bundle.Models
	s.secretMatcher = b.bundle.SecretMatcher
	if s.canary != nil {
		if configured, cerr := interceptor.NewConfiguredSecrets(b.bundle.SecretMatcher); cerr == nil {
			s.canary.setConfigured(configured)
		}
	}
	indexing := autoIndexEnabled(lp.f, lp.autoErr, lp.embChainErr)
	target := indexTarget{cfg: b.bundle.Config, router: b.bundle.Router, embChain: lp.embChain}
	if lp.f.progressive && indexing {
		target.summarize = routerSourceSummaryGenerator(b.bundle.Router, lp.summarizeChain, lp.usage)
	}
	// Join the old job before forgetting its yield: the job started below
	// answers for itself.
	s.indexer.stop()
	lp.indexYielded.Store(false)
	return s.rebindRetrieval(context.WithoutCancel(ctx), lp.f, target, indexing, b.repairs())
}

// ensurePreflight completes deferred interactive provider preflight before the
// first model-bearing turn or provider-dependent slash command (#946). Headless
// (-p) and AgentFlow sessions never attach lazyStartupPreflight, so this is a
// no-op there. Errors are returned unwrapped so callers can render safe human
// messages without leaking raw provider errors.
func (s *replSession) ensurePreflight(ctx context.Context, out io.Writer) error {
	if s == nil || !s.lazyPreflight.pending() {
		return nil
	}
	lp := s.lazyPreflight
	b, err := s.prepareLazyBackend(ctx, out)
	if err != nil {
		return err
	}
	committed := lp.backend == b // by an earlier /model set
	defer func() {
		if !committed {
			b.rollback()
		}
	}()
	bundle := b.bundle

	obs := newObservedEvidenceRecorder(lp.observedLog, bundle.Effective)
	prep, err := prepareModel(ctx, modelPreparation{
		models:          bundle.Models,
		router:          bundle.Router,
		plan:            lp.plan,
		resolveEndpoint: b.resolveEndpoint,
		resolver:        b.resolver,
		observed:        obs,
		// The live setting, never the startup flag: /think can have changed
		// it while this preflight was pending.
		think:         thinkFlagValue(s.runtime.ModelOptions()),
		inputCeiling:  lp.f.inputCeiling,
		outputReserve: lp.f.outputReserve,
		pressureWarn:  lp.f.pressureWarn,
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// s.dispatchChain, not the startup chain: a parent-following dispatch moved
	// with /model set.
	dchain := s.dispatchChain
	var dispatchOutcomes []chainOutcome
	childCeiling := prep.ceiling.ceiling
	if lp.f.dispatch && lp.f.dispatchRole != "" {
		_, douts, perr := preflightToolCapable(ctx, bundle.Models, chainRoute{
			chain: dchain, roles: lp.droles, label: dispatchPreflightLabel, kind: chainDispatch,
		}, b.resolveEndpoint, b.resolver)
		if perr != nil {
			return perr
		}
		limit, lerr := resolveInputCeiling(ctx, bundle.Models, dchain, dispatchUseCase, lp.f.inputCeiling, lp.f.outputReserve, b.resolver != nil)
		if lerr != nil {
			return lerr
		}
		dispatchOutcomes = douts
		childCeiling = limit.ceiling
	}

	nextTools := slices.Clone(s.tools)
	if lp.f.dispatch {
		for i, t := range nextTools {
			if t.Spec().Name == agenttools.DispatchToolName {
				fan := resolveDispatchFanout(bundle.Router.SlotCapacity, dchain)
				caller := newRouterChainCallerWithObserver(bundle.Router, dchain, dispatchUseCase, obs)
				childTools := nextTools[:i]
				dpt, derr := newDispatchTool(caller, lp.f, agent.Budget{InputCeiling: childCeiling, OutputReserve: lp.f.outputReserve}, fan, lp.dispatchNotice.notify, childTools, s.canary)
				if derr != nil {
					return derr
				}
				nextTools[i] = dpt
				break
			}
		}
	}
	if b.rebuilt && lp.f.delegate {
		for i, t := range nextTools {
			if t.Spec().Name == "delegate_code" {
				dt, _, derr := buildDelegateToolWithObserver(bundle.Router, lp.f.delegateRole, lp.delegateChain, nil, lp.usage, obs)
				if derr != nil {
					return derr
				}
				nextTools[i] = dt
				break
			}
		}
	}

	nextFactory := newOrchestratorFactory(prep.caller, lp.f, s.selection.orchVerifier, s.canary)
	nextOrch := nextFactory()
	if err := s.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
		System:       s.baseSystem,
		Tools:        nextTools[s.readToolCount:],
		ModelOptions: applyThinkOptions(s.runtime.ModelOptions(), prep.thinkOpts),
		Orchestrator: nextOrch,
		Budget:       prep.budget,
	}); err != nil {
		return err
	}

	committed = true
	rebindProblems := s.commitLazyBackend(ctx, b)
	nextSel := s.selection
	nextSel.checkOutcomes = prep.outcomes
	nextSel.ceilingSource = prep.ceiling.source
	nextSel.ceilingFallbackFrom = prep.ceiling.fallbackFrom
	nextSel.ceilingReason = prep.ceiling.fallbackReason
	nextSel.ceilingSelectors = prep.ceiling.fallbackSelectors
	nextSel.ceilingFailedLookups = prep.ceiling.failedLookups
	nextSel.ceilingHasUsableWindow = prep.ceiling.hasUsableWindow
	nextSel.ceilingExplicitReserve = prep.ceiling.explicitReserve
	s.selection = nextSel
	s.tools = nextTools
	s.orch = nextOrch
	s.newOrchestrator = nextFactory
	s.recomputeTurnGateContention()

	// Everything a synchronous startup would have drawn as needing attention
	// is news now: the startup view was drawn before any of it was checked.
	var problems []attentionEntry
	if s.startup != nil {
		pf := providerFacts{
			backendLine:   b.res.notice,
			delegateChain: lp.delegateChain,
			dispatch:      dispatchOutcomes,
			backendIssues: b.res.issues,
			bootstrap:     bootstrapIssues(bundle.Warnings, func(p string) []string { return edgePurposes(lp.netPlan.Edges, p) }, b.resolveEndpoint),
		}
		if lp.f.dispatch && lp.f.dispatchRole != "" {
			pf.dispatchChain = dchain
		}
		problems = s.startup.switchProvider(pf, prep.outcomes, b.repairs())
		s.startup.chain = prep.outcomes
		if prep.thinkIgnored != nil {
			s.startup.problems = append(s.startup.problems, prep.thinkIgnored.problem())
		}
		if prep.ceiling.source == inputCeilingDefault {
			s.startup.problems = append(s.startup.problems, prep.ceiling.problem(b.repairs()))
			s.startup.ceilingEntry = len(s.startup.problems)
		}
		s.startup.problems = append(s.startup.problems, rebindProblems...)
	}
	problems = append(problems, rebindProblems...)
	if !lp.chainReported {
		if prep.ceiling.source == inputCeilingDefault {
			problems = append(problems, prep.ceiling.problem(b.repairs()))
		}
		problems = append(problems, outcomeEntries(groupOutcomes(configuredOutcomes(prep.outcomes), b.repairs(), false), callerStartup, b.repairs())...)
	}
	problems = append(problems, outcomeEntries(groupOutcomes(dispatchOutcomes, b.repairs(), false), callerStartupDispatch, b.repairs())...)
	if out != nil {
		if block := renderNeedsAttention(styleFor(s.stdoutFile, s.noColor), problems, false, ""); block != "" {
			_, _ = fmt.Fprintln(out, block)
		}
		if notice := prep.thinkIgnored.notice(); notice != "" {
			_, _ = fmt.Fprintln(out, notice)
		}
	}

	lp.markDone()
	if lp.indexYielded.Load() {
		s.indexer.restart()
	}
	return nil
}

// reportLazyPreflightError prints a bounded, safe message when deferred
// interactive preflight fails or is cancelled, without leaking raw provider
// error strings (#917, #946).
func reportLazyPreflightError(ctx context.Context, out io.Writer, sess *replSession, err error) {
	if out == nil || err == nil {
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		_, _ = fmt.Fprintln(out, "canceled")
		return
	}
	if _, ok := preflightOutcomesOf(err); ok {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "preflight failed: ", "the agent chain failed its tool-capability check", callerSwitchRefused, err))
		return
	}
	var denied *provider.DestinationDeniedError
	if errors.As(err, &denied) {
		_, _ = fmt.Fprintln(out, "preflight failed: "+describeFailure(err).line(destinationNotAdmittedText))
		return
	}
	_, _ = fmt.Fprintln(out, "preflight failed: "+describeFailure(err).line("provider preflight failed"))
}

// recomputeTurnGateContention recomputes same-host loopback contention between
// active foreground chains (including reachable dispatch/delegate models and
// optional temporary overrides such as recipe hints) and
// the background auto-index chains (#946).
func (s *replSession) recomputeTurnGateContention(extraForegroundChains ...[]string) {
	if s == nil || s.turnGate == nil || s.selection.effective == nil {
		return
	}
	s.updateTurnGateContentionFor(s.selection.effective.Config(), extraForegroundChains...)
}

func (s *replSession) updateTurnGateContentionFor(cfg *config.Config, extraForegroundChains ...[]string) {
	if s == nil || s.turnGate == nil || cfg == nil {
		return
	}
	fgChains := make([][]string, 0, 3+len(extraForegroundChains))
	if s.selection.useRecommend {
		fgChains = append(fgChains, nil)
	} else if len(s.selection.chain) > 0 {
		fgChains = append(fgChains, s.selection.chain)
	}
	if s.selection.flags.dispatch {
		if s.selection.followsParentDispatch() {
			if s.selection.useRecommend {
				fgChains = append(fgChains, nil)
			} else if len(s.selection.chain) > 0 {
				fgChains = append(fgChains, s.selection.chain)
			}
		} else if len(s.dispatchChain) > 0 {
			fgChains = append(fgChains, s.dispatchChain)
		}
	}
	if s.selection.flags.delegate && len(s.delegateChain) > 0 {
		fgChains = append(fgChains, s.delegateChain)
	}
	fgChains = append(fgChains, extraForegroundChains...)

	var bgChains [][]string
	if len(s.autoIndexEmbChain) > 0 {
		bgChains = append(bgChains, s.autoIndexEmbChain)
	}
	if s.mixed && len(s.autoIndexSummarizeChain) > 0 {
		bgChains = append(bgChains, s.autoIndexSummarizeChain)
	}

	contended := detectSameHostContention(cfg, fgChains, bgChains)
	fgKeys, fgWildcards := foregroundModelKeys(cfg, fgChains)
	bgKeys := backgroundModelKeys(cfg, bgChains)
	s.turnGate.SetContended(contended, fgKeys, fgWildcards, bgKeys)
}

// recomputeTurnGateContentionForConfig recomputes same-host loopback contention
// between a temporary foreground profile's config/chains (such as /escalate)
// and the primary session's background auto-index config/chains (#946, #943).
func (s *replSession) recomputeTurnGateContentionForConfig(fgCfg *config.Config, fgChains [][]string) {
	if s == nil || s.turnGate == nil || fgCfg == nil {
		return
	}
	var bgCfg *config.Config
	if s.selection.effective != nil {
		bgCfg = s.selection.effective.Config()
	}
	var bgChains [][]string
	if len(s.autoIndexEmbChain) > 0 {
		bgChains = append(bgChains, s.autoIndexEmbChain)
	}
	if s.mixed && len(s.autoIndexSummarizeChain) > 0 {
		bgChains = append(bgChains, s.autoIndexSummarizeChain)
	}
	contended := detectSameHostContentionConfigs(fgCfg, fgChains, bgCfg, bgChains)
	fgKeys, fgWildcards := foregroundModelKeys(fgCfg, fgChains)
	bgKeys := backgroundModelKeys(bgCfg, bgChains)
	s.turnGate.SetContended(contended, fgKeys, fgWildcards, bgKeys)
}
