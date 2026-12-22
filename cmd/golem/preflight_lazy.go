package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"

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
type lazyStartupPreflight struct {
	mu   sync.Mutex
	done bool

	cfg            *config.Config
	eff            *providerbootstrap.Effective
	bundle         *providerbootstrap.Bundle
	activeRoute    providerbootstrap.PlannedRoute
	plan           chainPlan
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
	capStatus      fingerprint.StoreStatus
	dchain         []string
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
	if lp == nil {
		return
	}
	lp.mu.Lock()
	lp.done = true
	lp.mu.Unlock()
}

// pending reports whether deferred startup preflight still needs to run.
func (lp *lazyStartupPreflight) pending() bool {
	if lp == nil {
		return false
	}
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return !lp.done
}

// ensurePreflight completes deferred interactive provider preflight before the
// first model-bearing turn or provider-dependent slash command (#946). Headless
// (-p) and AgentFlow sessions never attach lazyStartupPreflight, so this is a
// no-op there. Errors are returned unwrapped so callers can render safe human
// messages without leaking raw provider errors.
func (s *replSession) ensurePreflight(ctx context.Context, out io.Writer) error {
	if s == nil || s.lazyPreflight == nil {
		return nil
	}
	lp := s.lazyPreflight
	lp.mu.Lock()
	defer lp.mu.Unlock()
	if lp.done {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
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
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	bundle := lp.bundle
	bundleRebuilt := false
	var (
		pinnedProvider string
		origDest       provider.Destination
		hadOrigPin     bool
	)
	rollback := func() {
		if bundleRebuilt && bundle != nil {
			_ = bundle.Close()
		}
		if hadOrigPin {
			lp.adm.restoreLoopback(pinnedProvider, origDest)
		}
		s.recomputeTurnGateContention()
	}

	if backendRes.source == "discovered" && backendRes.baseURL != "" {
		if origPC, ok := lp.eff.Config().Providers[backendRes.providerKey]; ok {
			if d, derr := provider.NewDestination(backendRes.providerKey, origPC.BaseURL); derr == nil && d.IsLocal() {
				pinnedProvider, origDest, hadOrigPin = backendRes.providerKey, d, true
			}
		}
		pinned, perr := provider.NewDestination(backendRes.providerKey, backendRes.baseURL)
		if perr != nil {
			return fmt.Errorf("golem: pin discovered backend: %w", perr)
		}
		if perr := lp.adm.pinLoopback(backendRes.providerKey, pinned); perr != nil {
			return perr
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
			SlotProbeGate: s.turnGate.TryAcquireProbe,
		})
		if berr != nil {
			rollback()
			return fmt.Errorf("bootstrap providers: %w", berr)
		}
		bundle = rebuilt
		bundleRebuilt = true
		// Discovery may have moved the provider onto a contended loopback port;
		// update contention and drain any in-flight background work before
		// sending prepareModel probes (#946).
		s.updateTurnGateContentionFor(bundle.Effective.Config())
		if derr := s.turnGate.DrainBackground(ctx); derr != nil {
			rollback()
			return derr
		}
	} else {
		warnings, listings, rerr := bundle.RefreshActiveProviders(ctx, lp.gate, lp.netPlan.ActiveProviders)
		if rerr != nil {
			return fmt.Errorf("bootstrap providers: %w", rerr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var retained []error
		for _, w := range bundle.Warnings {
			var pw *providerbootstrap.ProviderWarning
			if errors.As(w, &pw) && pw.Op == "register" {
				retained = append(retained, w)
			}
		}
		bundle.Warnings = append(retained, warnings...)
		bundle.Listings = listings
	}

	resolveEndpoint := newPreflightEndpointResolver(bundle.Config, lp.f.ollamaURL, backendRes.providerKey, backendRes.diagSource())
	var resolver toolCallResolver
	if !lp.f.noCapProbe && lp.evidenceLog != nil {
		resolver = bundle.Models
	}
	repairs := func() repairFacts {
		return newRepairFacts(bundle.Config, lp.origin, lp.loaded, repairRun{
			planning:          lp.f.goalSet,
			ollamaOverride:    lp.f.ollamaURL != "",
			readsSaved:        readsSavedAnswers(resolver, lp.capStatus),
			probeAllElsewhere: probeAllElsewhere(lp.cfg, lp.activeRoute, backendRes, lp.explicitURL, lp.f.noProbe),
		}, resolveEndpoint)
	}

	prep, err := prepareModel(ctx, modelPreparation{
		models:          bundle.Models,
		router:          bundle.Router,
		plan:            lp.plan,
		resolveEndpoint: resolveEndpoint,
		resolver:        resolver,
		think:           lp.f.think,
		inputCeiling:    lp.f.inputCeiling,
		outputReserve:   lp.f.outputReserve,
		pressureWarn:    lp.f.pressureWarn,
	})
	if err != nil {
		rollback()
		return err
	}
	if err := ctx.Err(); err != nil {
		rollback()
		return err
	}

	var dispatchOutcomes []chainOutcome
	childCeiling := prep.ceiling.ceiling
	if lp.f.dispatch && lp.f.dispatchRole != "" {
		_, douts, perr := preflightToolCapable(ctx, bundle.Models, chainRoute{
			chain: lp.dchain, roles: lp.droles, label: dispatchPreflightLabel, kind: chainDispatch,
		}, resolveEndpoint, resolver)
		if perr != nil {
			rollback()
			return perr
		}
		limit, lerr := resolveInputCeiling(ctx, bundle.Models, lp.dchain, dispatchUseCase, lp.f.inputCeiling, lp.f.outputReserve, resolver != nil)
		if lerr != nil {
			rollback()
			return lerr
		}
		dispatchOutcomes = douts
		childCeiling = limit.ceiling
	}

	nextTools := slices.Clone(s.tools)
	if lp.f.dispatch {
		for i, t := range nextTools {
			if t.Spec().Name == agenttools.DispatchToolName {
				fan := resolveDispatchFanout(bundle.Router.SlotCapacity, lp.dchain)
				caller := newRouterChainCallerFor(bundle.Router, lp.dchain, dispatchUseCase)
				childTools := nextTools[:i]
				dpt, derr := newDispatchTool(caller, lp.f, agent.Budget{InputCeiling: childCeiling, OutputReserve: lp.f.outputReserve}, fan, lp.dispatchNotice.notify, childTools, s.canary)
				if derr != nil {
					rollback()
					return derr
				}
				nextTools[i] = dpt
				break
			}
		}
	}
	if bundleRebuilt && lp.f.delegate {
		for i, t := range nextTools {
			if t.Spec().Name == "delegate_code" {
				dt, _, derr := buildDelegateTool(bundle.Router, lp.f.delegateRole, lp.delegateChain, nil, lp.usage)
				if derr != nil {
					rollback()
					return derr
				}
				nextTools[i] = dt
				break
			}
		}
	}

	nextFactory := newOrchestratorFactory(prep.caller, lp.f, s.selection.orchVerifier, s.canary)
	nextOrch := nextFactory()
	nextModelOpts := applyThinkOptions(s.runtime.ModelOptions(), prep.thinkOpts)
	if err := s.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
		System:       s.baseSystem,
		Tools:        nextTools[s.readToolCount:],
		ModelOptions: nextModelOpts,
		Orchestrator: nextOrch,
		Budget:       prep.budget,
	}); err != nil {
		rollback()
		return err
	}

	var rebindProblems []attentionEntry
	if bundleRebuilt {
		s.switchedBundles = append(s.switchedBundles, bundle)
		if s.summarizer != nil && !lp.f.noCompress {
			s.summarizer.Set(agent.NewRouterSummarizerWithUsage(bundle.Router, lp.summarizeChain, func(model string, u provider.Usage) {
				lp.usage.addSide("summarize", model, u)
			}))
		}
		s.prices = priceLookup(bundle.Prices)
		s.thinkModels = bundle.Models
		s.secretMatcher = bundle.SecretMatcher
		if s.canary != nil {
			if configured, cerr := interceptor.NewConfiguredSecrets(bundle.SecretMatcher); cerr == nil {
				s.canary.setConfigured(configured)
			}
		}
		indexing := autoIndexEnabled(lp.f, lp.autoErr, lp.embChainErr)
		target := indexTarget{cfg: bundle.Config, router: bundle.Router, embChain: lp.embChain}
		if lp.f.progressive && indexing {
			target.summarize = routerSourceSummaryGenerator(bundle.Router, lp.summarizeChain, lp.usage)
		}
		rebindProblems = s.rebindRetrieval(context.WithoutCancel(ctx), lp.f, target, indexing, repairs())
	}

	nextSel := s.selection
	nextSel.effective = bundle.Effective
	nextSel.models = bundle.Models
	nextSel.router = bundle.Router
	nextSel.resolveEndpoint = resolveEndpoint
	nextSel.resolver = resolver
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

	if s.startup != nil {
		pf := providerFacts{
			backendLine:   backendRes.notice,
			delegateChain: lp.delegateChain,
			dispatch:      dispatchOutcomes,
			backendIssues: backendRes.issues,
			bootstrap:     bootstrapIssues(bundle.Warnings, func(p string) []string { return edgePurposes(lp.netPlan.Edges, p) }, resolveEndpoint),
		}
		if lp.f.dispatch && lp.f.dispatchRole != "" {
			pf.dispatchChain = lp.dchain
		}
		s.startup.switchProvider(pf, prep.outcomes, repairs())
		s.startup.chain = prep.outcomes
		if prep.thinkIgnored != nil {
			s.startup.problems = append(s.startup.problems, prep.thinkIgnored.problem())
		}
		if prep.ceiling.source == inputCeilingDefault {
			s.startup.problems = append(s.startup.problems, prep.ceiling.problem(repairs()))
			s.startup.ceilingEntry = len(s.startup.problems)
		}
		if len(rebindProblems) > 0 {
			s.startup.problems = append(s.startup.problems, rebindProblems...)
		}
	}

	s.recomputeTurnGateContention()
	if out != nil {
		if len(rebindProblems) > 0 {
			if block := renderNeedsAttention(styleFor(s.stdoutFile, s.noColor), rebindProblems, false, ""); block != "" {
				_, _ = fmt.Fprintln(out, block)
			}
		}
		if notice := prep.thinkIgnored.notice(); notice != "" {
			_, _ = fmt.Fprintln(out, notice)
		}
	}
	lp.bundle = bundle
	lp.done = true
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
// optional temporary overrides such as recipe hints or future /escalate) and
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
