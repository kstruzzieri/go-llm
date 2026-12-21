package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/fingerprint"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// defaultProfileStoreWithOptions is the profile-store constructor seam used by
// golem use, startup active-profile loading, and REPL /use. Tests replace it to
// isolate profile storage without mutating host user config.
var defaultProfileStoreWithOptions = profiles.DefaultStoreWithOptions

func openProfileStore(opts config.DocumentOptions) (*profiles.Store, error) {
	return defaultProfileStoreWithOptions(opts)
}

const useSyntaxPlaceholder = "golem-use-syntax-placeholder"

func useSyntaxPlaceholderLookup(_ string) (string, bool) {
	return useSyntaxPlaceholder, true
}

const (
	useSubcommandUsage = "golem use: usage: golem use [<profile-id> | --clear]"
	useSlashUsage      = "usage: /use [<profile-id> | --default <profile-id>]"
)

// swappableSummarizer lets mid-session /use atomically retarget the runtime's
// history-compression summarizer to the active profile's router and summarize
// chain so superseded profile bundles never dial out for /compact or
// auto-compression.
type swappableSummarizer struct {
	mu sync.RWMutex
	fn conversation.Summarizer
}

func newSwappableSummarizer(fn conversation.Summarizer) *swappableSummarizer {
	return &swappableSummarizer{fn: fn}
}

func (s *swappableSummarizer) Summarize(ctx context.Context, prior string, old []conversation.Message) (string, error) {
	s.mu.RLock()
	fn := s.fn
	s.mu.RUnlock()
	if fn == nil {
		return "", golemruntime.ErrCompressionUnavailable
	}
	return fn(ctx, prior, old)
}

func (s *swappableSummarizer) Set(fn conversation.Summarizer) {
	s.mu.Lock()
	s.fn = fn
	s.mu.Unlock()
}

// loadStartupConfig resolves startup configuration according to Golem's v0.10.0
// precedence:
//  1. Explicit -use <id> (bypasses .active.json and models.json; mutually exclusive with -config)
//  2. Explicit -config <path>
//  3. GO_LLM_CONFIG environment variable (including set-but-empty error)
//  4. Saved active Model Profile (interactive TTY REPL only; beats ./models.json and user models.json)
//  5. Standard config.DefaultWithOrigin() discovery (./models.json -> user -> legacy -> configless)
func loadStartupConfig(ctx context.Context, f flags, interactiveTTY bool) (*config.Config, config.Origin, profiles.ID, error) {
	if f.useProfile != "" {
		parsedID, err := profiles.ParseID(f.useProfile)
		if err != nil {
			return nil, config.Origin{}, "", golemText("golem: -use must be a valid Model Profile ID (curated/<slug> or user/<slug>)")
		}
		store, err := openProfileStore(config.DocumentOptions{})
		if err != nil {
			return nil, config.Origin{}, "", newIndexRefusal(
				[]string{"the Model Profile store location could not be resolved", "set HOME (or XDG_CONFIG_HOME on Linux) or pass -config <path>"},
				"golem: open profile store: %w", err,
			)
		}
		doc, err := store.Load(ctx, parsedID)
		if err != nil {
			return nil, config.Origin{}, "", profileLoadRefusal(parsedID, err, false)
		}
		return doc.Config(), doc.Origin(), parsedID, nil
	}
	if f.configPath != "" {
		cfg, origin, err := loadConfig(f.configPath)
		return cfg, origin, "", err
	}
	if _, hasEnv := os.LookupEnv("GO_LLM_CONFIG"); hasEnv {
		cfg, origin, err := loadConfig("")
		return cfg, origin, "", err
	}
	if interactiveTTY {
		store, err := openProfileStore(config.DocumentOptions{})
		if err == nil {
			activeID, aerr := store.Active(ctx)
			if aerr != nil {
				return nil, config.Origin{}, "", activePointerRefusal(aerr, false)
			}
			if activeID != "" {
				doc, lerr := store.Load(ctx, activeID)
				if lerr != nil {
					return nil, config.Origin{}, "", profileLoadRefusal(activeID, lerr, true)
				}
				return doc.Config(), doc.Origin(), activeID, nil
			}
		}
	}
	cfg, origin, err := loadConfig("")
	return cfg, origin, "", err
}

func activePointerRefusal(err error, clearing bool) error {
	var fact, remedy string
	switch profiles.CodeOf(err) {
	case profiles.CodeStoreUnsafe:
		fact = "the saved active Model Profile store is unsafe (check profiles directory permissions and symlinks)"
		if clearing {
			remedy = "fix the profiles directory permissions (0700) or remove any non-regular .active.json file manually"
		} else {
			remedy = "fix the profiles directory permissions (0700) or remove any non-regular .active.json file, or pass -use <profile-id>"
		}
	case profiles.CodeConfigInvalid:
		fact = "the saved active Model Profile pointer (.active.json) is invalid"
		if clearing {
			remedy = "remove .active.json from the profiles directory manually"
		} else {
			remedy = `run "golem use --clear" to reset it, or pass -use <profile-id>`
		}
	default:
		if clearing {
			fact = "the saved active Model Profile pointer could not be cleared"
			remedy = "check permissions on the go-llm profiles directory and remove .active.json manually"
		} else {
			fact = "the saved active Model Profile pointer could not be read"
			remedy = `run "golem use --clear" to reset it, or pass -use <profile-id>`
		}
	}
	return newIndexRefusal(
		[]string{fact, remedy},
		"golem: active profile: %w", err,
	)
}

func profileLoadRefusal(id profiles.ID, err error, fromSavedActive bool) error {
	label := "Model Profile " + cappedQuotedField(string(id))
	if fromSavedActive {
		label = "saved active " + label
	}
	remedy := `run "golem use" to list available profiles`
	if fromSavedActive {
		remedy = `run "golem use --clear" to reset it, or pass -use <profile-id>`
	}
	if d, ok := config.DiagnosticOf(err); ok && d.Code != config.CodeIO {
		facts := configDiagnosticFacts(d, err)
		facts[0] = label + ": " + facts[0]
		if fromSavedActive {
			facts = append(facts, remedy)
		}
		return newIndexRefusal(facts, "golem: load profile %q: %w", id, err)
	}
	var fact string
	switch profiles.CodeOf(err) {
	case profiles.CodeInvalidID:
		fact = label + " is not a valid Model Profile ID (want curated/<slug> or user/<slug>)"
	case profiles.CodeNotFound:
		fact = label + " was not found"
	case profiles.CodeStoreUnsafe:
		fact = label + " refused: profiles directory or file is unsafe"
	case profiles.CodeConfigInvalid:
		fact = label + " has invalid configuration"
	default:
		fact = label + " could not be read"
	}
	return newIndexRefusal([]string{fact, remedy}, "golem: load profile %q: %w", id, err)
}

// applyGolemDefaults merges optional advisory config.GolemDefaults onto f
// AFTER Runtime Profile and sandbox have been resolved from explicit CLI flags,
// and BEFORE route planning and destination admission. Explicit CLI flags
// always take precedence, and defaults that would widen the resolved Runtime
// Profile, sandbox, or AgentFlow mode are suppressed with visible notices.
func applyGolemDefaults(f flags, cfg *config.Config, profile golemruntime.Profile, sandbox agenttools.SandboxConfig) (flags, []attentionEntry) {
	if cfg == nil || cfg.Golem == nil {
		return f, nil
	}
	g := cfg.Golem
	var notices []attentionEntry

	suppress := func(feature string) (reason, fix string, blocked bool) {
		switch {
		case agentflowMode(f):
			return "AgentFlow mode does not attach " + feature, "", true
		case profile == golemruntime.ProfileInspect:
			return "inspect runtime profile excludes " + feature, "restart with -profile trusted to enable profile routing defaults", true
		case nativeSandbox(sandbox):
			return "-sandbox " + string(sandbox.Runtime) + " does not admit " + feature, "", true
		default:
			return "", "", false
		}
	}

	if !f.dispatchSet && g.Dispatch != nil && *g.Dispatch {
		if reason, fix, blocked := suppress("dispatch"); blocked {
			notices = append(notices, golemDefaultSuppressedProblem("dispatch", reason, fix))
		} else {
			f.dispatch = true
			if !f.dispatchRoleSet && g.DispatchRole != "" {
				f.dispatchRole = g.DispatchRole
			}
		}
	} else if f.dispatch && !f.dispatchRoleSet && g.DispatchRole != "" {
		f.dispatchRole = g.DispatchRole
	}

	if !f.delegateSet && g.Delegate != nil && *g.Delegate {
		if reason, fix, blocked := suppress("delegate_code"); blocked {
			notices = append(notices, golemDefaultSuppressedProblem("delegate", reason, fix))
		} else {
			f.delegate = true
			if !f.delegateRoleSet && g.DelegateRole != "" {
				f.delegateRole = g.DelegateRole
			}
		}
	} else if f.delegate && !f.delegateRoleSet && g.DelegateRole != "" {
		f.delegateRole = g.DelegateRole
	}

	if !f.maxStepsSet && g.MaxSteps != nil && *g.MaxSteps > 0 {
		f.maxSteps = *g.MaxSteps
	}

	return f, notices
}

func golemDefaultSuppressedProblem(key, reason, fix string) attentionEntry {
	e := attentionEntry{
		headline:    parts("profile default golem.", key, " was suppressed: ", reason),
		consequence: "Golem runs without " + key + " (profile defaults never widen runtime authority).",
	}
	if fix != "" {
		e.fix = parts(fix)
	}
	return e
}

// runUse implements `golem use [<profile-id> | --clear]` (no network I/O).
func runUse(ctx context.Context, args []string, out, errOut io.Writer) error {
	var clearActive bool
	fs := flag.NewFlagSet("golem use", flag.ContinueOnError)
	fs.BoolVar(&clearActive, "clear", false, "clear the saved active Model Profile")
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return withLead("golem use: ", err)
	}
	if (clearActive && fs.NArg() > 0) || fs.NArg() > 1 {
		return golemText(useSubcommandUsage)
	}

	store, err := openProfileStore(config.DocumentOptions{})
	if err != nil {
		return newIndexRefusal(
			[]string{"the Model Profile store location could not be resolved", "set HOME (or XDG_CONFIG_HOME on Linux)"},
			"golem use: %w", err,
		)
	}

	if clearActive {
		if err := store.ClearActive(ctx); err != nil {
			return activePointerRefusal(err, true)
		}
		_, _ = fmt.Fprintln(out, "active profile: cleared")
		return nil
	}

	if fs.NArg() == 0 {
		activeID, aerr := store.Active(ctx)
		if aerr != nil {
			return activePointerRefusal(aerr, false)
		}
		infos, lerr := store.List(ctx)
		if lerr != nil {
			return newIndexRefusal([]string{"the Model Profile catalog could not be listed"}, "golem use: list: %w", lerr)
		}
		if activeID == "" {
			_, _ = fmt.Fprintln(out, "active profile: none")
		} else {
			_, _ = fmt.Fprintf(out, "active profile: %s\n", activeID)
		}
		writeAvailableProfiles(out, infos, "", activeID)
		return nil
	}

	rawID := fs.Arg(0)
	parsedID, err := profiles.ParseID(rawID)
	if err != nil {
		return golemText("golem use: invalid Model Profile ID (want curated/<slug> or user/<slug>)")
	}
	// Validate syntax/schema with synthetic env placeholders so cloud profiles
	// with unset ${ENV} API keys can still be selected without exporting keys.
	valStore, err := openProfileStore(config.DocumentOptions{LookupEnv: useSyntaxPlaceholderLookup})
	if err != nil {
		return newIndexRefusal([]string{"the Model Profile store location could not be resolved"}, "golem use: %w", err)
	}
	if _, err := valStore.Load(ctx, parsedID); err != nil {
		return profileLoadRefusal(parsedID, err, false)
	}
	if err := store.SetActive(ctx, parsedID); err != nil {
		return profileLoadRefusal(parsedID, err, false)
	}
	_, _ = fmt.Fprintf(out, "active profile: %s\n", parsedID)
	return nil
}

func writeAvailableProfiles(out io.Writer, infos []profiles.Info, currentID, defaultID profiles.ID) {
	_, _ = fmt.Fprintln(out, "available profiles:")
	if len(infos) == 0 {
		_, _ = fmt.Fprintln(out, "  (none)")
		return
	}
	for _, info := range infos {
		var tags []string
		if currentID != "" && info.ID == currentID {
			tags = append(tags, "current")
		}
		if defaultID != "" && info.ID == defaultID {
			tags = append(tags, "default")
		}
		line := "  " + string(info.ID)
		if len(tags) > 0 {
			line += " [" + strings.Join(tags, ", ") + "]"
		}
		if info.Description != "" {
			line += " - " + displayField(info.Description)
		}
		_, _ = fmt.Fprintln(out, line)
	}
}

func handleProfileDisambiguation(out io.Writer) {
	_, _ = fmt.Fprintln(out, "/profile is ambiguous between Model Profiles and Runtime Profiles / Permission Modes:")
	_, _ = fmt.Fprintln(out, "  - Model Profiles (providers, models, routing): /use [id] or /use --default <id>")
	_, _ = fmt.Fprintln(out, "  - Runtime Profile & Permission Mode: -profile / -runtime-profile at startup (and /mode in v0.10.0)")
}

// handleUse implements REPL `/use`, `/use <id>`, and `/use --default <id>`.
func handleUse(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	switch {
	case len(fields) == 1:
		writeUseStatus(ctx, out, sess)
	case len(fields) == 2 && !strings.HasPrefix(fields[1], "-"):
		handleUseSwitch(ctx, out, sess, fields[1], false)
	case len(fields) == 3 && (fields[1] == "--default" || fields[1] == "-default"):
		handleUseSwitch(ctx, out, sess, fields[2], true)
	default:
		_, _ = fmt.Fprintln(out, useSlashUsage)
	}
}

func profileErrorCode(err error) string {
	if code := profiles.CodeOf(err); code != "" {
		return string(code)
	}
	return string(profiles.CodeIO)
}

func writeUseStatus(ctx context.Context, out io.Writer, sess *replSession) {
	switch {
	case sess.activeProfileID != "":
		_, _ = fmt.Fprintf(out, "session profile: %s\n", sess.activeProfileID)
	case sess.configLoaded:
		_, _ = fmt.Fprintf(out, "session profile: none (%s)\n", displayField(string(sess.configOrigin.Source)))
	default:
		_, _ = fmt.Fprintln(out, "session profile: none (configless)")
	}
	store, err := openProfileStore(config.DocumentOptions{})
	if err != nil {
		_, _ = fmt.Fprintln(out, "saved default: unavailable")
		return
	}
	defaultID, aerr := store.Active(ctx)
	if aerr != nil {
		code := profileErrorCode(aerr)
		_, _ = fmt.Fprintf(out, "saved default: invalid (%s; run \"golem use --clear\")\n", code)
	} else if defaultID == "" {
		_, _ = fmt.Fprintln(out, "saved default: none")
	} else {
		_, _ = fmt.Fprintf(out, "saved default: %s\n", defaultID)
	}
	infos, lerr := store.List(ctx)
	if lerr != nil {
		code := profileErrorCode(lerr)
		_, _ = fmt.Fprintf(out, "available profiles: unavailable (%s)\n", code)
		return
	}
	writeAvailableProfiles(out, infos, sess.activeProfileID, defaultID)
}

func handleUseSwitch(ctx context.Context, out io.Writer, sess *replSession, rawID string, persistDefault bool) {
	ctx, cancel := interruptContext(ctx, sess.interrupts)
	defer cancel()

	if sess.runtime == nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: runtime unavailable")
		return
	}
	parsedID, err := profiles.ParseID(rawID)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: invalid Model Profile ID (want curated/<slug> or user/<slug>)")
		return
	}
	store, err := openProfileStore(config.DocumentOptions{})
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: the Model Profile store location could not be resolved")
		return
	}
	doc, err := store.Load(ctx, parsedID)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(profileLoadRefusal(parsedID, err, false)).line("the Model Profile could not be loaded"))
		return
	}
	cfg := doc.Config()
	origin := doc.Origin()

	for _, wline := range literalAPIKeyWarnings(cfg) {
		_, _ = fmt.Fprintln(out, wline)
	}

	baseFlags := sess.cliFlags
	mergedFlags, suppressed := applyGolemDefaults(baseFlags, cfg, sess.profile, sess.sandbox)

	activeRoute, err := planActiveRoute(cfg, false)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("the active route could not be planned"))
		return
	}
	plan := chainPlanFor(activeRoute)
	routes := []providerbootstrap.PlannedRoute{activeRoute}

	var summarizeRoute providerbootstrap.PlannedRoute
	if !sess.noCompress {
		summarizeRoute, err = providerbootstrap.PlanOptionalUseCaseRoute(cfg, config.UseCaseSummarize)
		if err != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("the summarize route could not be planned"))
			return
		}
		routes = append(routes, summarizeRoute)
	}

	var dchain []string
	var droles [][]string
	dispatchSlot := -1
	if mergedFlags.dispatch {
		dentries, derr := resolveDispatchChain(cfg, mergedFlags.dispatchRole, activeRoute)
		if derr != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(derr).line("the dispatch route could not be planned"))
			return
		}
		droute := dispatchRoute(dentries)
		dchain, droles = droute.Chain, droute.Roles
		if mergedFlags.dispatchRole == "" {
			dispatchSlot = len(routes)
		}
		routes = append(routes, droute)
	}
	var delegateChain []string
	if mergedFlags.delegate {
		delegateChain, err = resolveDelegateChain(cfg, mergedFlags.delegateRole)
		if err != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("the delegate route could not be planned"))
			return
		}
		routes = append(routes, providerbootstrap.PlannedRoute{UseCase: delegateUseCase, Chain: delegateChain})
	}

	explicitURL, urlSource, err := explicitBaseURL(mergedFlags.baseURL, mergedFlags.baseURLSet, os.LookupEnv)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("invalid -base-url override"))
		return
	}
	targetKey, _, targetOK := openAICompatTargetFromRoute(cfg, activeRoute)
	var override compatURLOverride
	if explicitURL != "" && targetOK {
		override = compatURLOverride{provider: targetKey, url: explicitURL, source: urlSource}
	}
	eff, err := providerbootstrap.Materialize(cfg, mergedFlags.ollamaURL, override.provider, override.url)
	if err != nil {
		rerr := destinationURLRefusal(err, cfg, mergedFlags.ollamaURL, override)
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(rerr).line("the provider endpoints are invalid"))
		return
	}
	planOpts := sess.selection.planOpts
	netPlan, err := providerbootstrap.BuildNetworkPlan(eff, routes, planOpts)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("the network plan could not be built"))
		return
	}

	candidateGate := provider.NewDestinationGate()
	var promptYN func(context.Context, string) (bool, error)
	if sess.input != nil && sess.stdinTerminal {
		promptYN = lineSourcePromptYN(sess.input)
	}
	candidateIdentities := remoteGrantIdentities(cfg)
	candidateAdm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:             candidateGate,
		Edges:            netPlan.Edges,
		AllowFlags:       mergedFlags.allowDestinations,
		Interactive:      promptYN != nil,
		PromptYN:         promptYN,
		Out:              out,
		KeySources:       keySourceLines(cfg),
		RemoteIdentities: candidateIdentities,
		NoColor:          sess.noColor,
		SeedGranted:      sess.matchedSeedRemotes(netPlan.Edges, candidateIdentities),
	})
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("destination admission failed"))
		return
	}
	candidateAdm.setReplOut(out)
	if err := candidateAdm.ensure(ctx); err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "destination admission failed", callerSwitchRefused, err))
		if errors.Is(err, errConsentNotShown) {
			sess.consentNotShown = &commandConsentError{command: "/use", err: err}
		}
		return
	}

	backendRes, err := resolveBackend(ctx, eff.Config(), backendResolveOpts{
		flagBaseURL:    mergedFlags.baseURL,
		flagSet:        mergedFlags.baseURLSet,
		noProbe:        mergedFlags.noProbe,
		lookupEnv:      os.LookupEnv,
		prober:         openaicompat.DiscoverBaseURL,
		activeRoute:    &activeRoute,
		guardCandidate: discoveryCandidateGuard(ctx, targetKey),
	})
	if err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "backend discovery failed", callerSwitchRefused, err))
		return
	}
	if backendRes.source == "discovered" {
		pinned, perr := provider.NewDestination(backendRes.providerKey, backendRes.baseURL)
		if perr != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: discovered backend could not be pinned")
			return
		}
		if perr := candidateAdm.pinLoopback(backendRes.providerKey, pinned); perr != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(perr).line("discovered backend could not be pinned"))
			return
		}
	}

	var evidenceLog fingerprint.EvidenceStore
	if sess.capEvidenceLog != nil && !mergedFlags.noCapProbe {
		evidenceLog = sess.capEvidenceLog(func(name string) (string, bool) {
			pc, ok := eff.Config().Providers[name]
			return pc.APIKey, ok
		})
	}
	candidateBundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:                          cfg,
		OllamaURLOverride:               mergedFlags.ollamaURL,
		OpenAICompatURLOverrideProvider: backendRes.providerKey,
		OpenAICompatURLOverride:         backendRes.baseURL,
		FingerprintProfileStore:         sess.capProfileStore,
		EvidenceLog:                     evidenceLog,
		DestinationGate:                 candidateGate,
		ActiveProviders:                 netPlan.ActiveProviders,
		ContentGuard:                    mergedFlags.interceptors,
		AdditionalContentGuard:          sess.secretMatcher,
		ProbeUsageObserver: func(k provider.ModelKey, u provider.Usage) {
			sess.usage.addSide("probe", k.String(), u)
		},
	})
	if err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "provider bootstrap failed", callerSwitchRefused, err))
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = candidateBundle.Close()
		}
	}()

	resolveEndpoint := newPreflightEndpointResolver(candidateBundle.Config, mergedFlags.ollamaURL, backendRes.providerKey, backendRes.diagSource())
	var resolver toolCallResolver
	if !mergedFlags.noCapProbe && evidenceLog != nil {
		resolver = candidateBundle.Models
	}
	prep, err := prepareModel(ctx, modelPreparation{
		models:          candidateBundle.Models,
		router:          candidateBundle.Router,
		plan:            plan,
		resolveEndpoint: resolveEndpoint,
		resolver:        resolver,
		think:           thinkFlagValue(sess.runtime.ModelOptions()),
		inputCeiling:    mergedFlags.inputCeiling,
		outputReserve:   mergedFlags.outputReserve,
		pressureWarn:    mergedFlags.pressureWarn,
	})
	if err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "the chain failed its tool-capability check", callerSwitchRefused, err))
		return
	}

	childCeiling := prep.ceiling.ceiling
	var dispatchOutcomes []chainOutcome
	if mergedFlags.dispatch && mergedFlags.dispatchRole != "" {
		_, douts, perr := preflightToolCapable(ctx, candidateBundle.Models, chainRoute{
			chain: dchain, roles: droles, label: dispatchPreflightLabel, kind: chainDispatch,
		}, resolveEndpoint, resolver)
		if perr != nil {
			_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "the dispatch chain failed its tool-capability check", callerSwitchRefused, perr))
			return
		}
		dispatchOutcomes = douts
		limit, lerr := resolveInputCeiling(ctx, candidateBundle.Models, dchain, dispatchUseCase, mergedFlags.inputCeiling, mergedFlags.outputReserve, resolver != nil)
		if lerr != nil {
			_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "dispatch input ceiling resolution failed", callerSwitchRefused, lerr))
			return
		}
		childCeiling = limit.ceiling
	}

	// Build union secret matcher so neither previous nor newly loaded profile
	// credentials can leak in subsequent turns.
	unionMatcher := combineSecretMatchers(sess.secretMatcher, candidateBundle.SecretMatcher)
	var nextSummarizer conversation.Summarizer
	if !sess.noCompress {
		nextSummarizer = agent.NewRouterSummarizerWithUsage(candidateBundle.Router, summarizeRoute.Chain, func(model string, u provider.Usage) {
			sess.usage.addSide("summarize", model, u)
		})
	}
	var candidateConfigured agent.Interceptor
	if sess.canary != nil {
		candidateConfigured, err = interceptor.NewConfiguredSecrets(unionMatcher)
		if err != nil {
			_, _ = fmt.Fprintln(out, "profile unchanged: configured-secret guard failed to initialize")
			return
		}
	}
	candidateChain := interceptorsForWith(mergedFlags, sess.canary, candidateConfigured)

	// Rebuild tools slice on a clone, keeping read/retrieve/memory/write/exec/MCP/agent-memory
	// tools intact while replacing dispatch and delegate_code for the new profile.
	nextTools, nextMountAt, err := rebuildProfileTools(
		sess, mergedFlags, candidateBundle.Router, dchain, delegateChain, childCeiling, candidateChain,
	)
	if err != nil {
		_, _ = fmt.Fprintln(out, "profile unchanged: "+describeFailure(err).line("tools could not be rebuilt for profile"))
		return
	}

	nextSysInputs := sess.sysInputs
	nextSysInputs.dispatch = mergedFlags.dispatch
	nextSysInputs.delegate = mergedFlags.delegate
	nextSystem := composeSystem(nextSysInputs)

	// Construct the orchestrator with the candidate union chain BEFORE publication;
	// after publication commits, sess.canary.setConfigured(candidateConfigured)
	// aligns future orchestrator rebuilds.
	nextOrch := newOrchestratorFactoryChain(prep.caller, mergedFlags, sess.selection.orchVerifier, candidateChain)()
	nextModelOpts := applyThinkOptions(sess.runtime.ModelOptions(), prep.thinkOpts)

	if err = ctx.Err(); err == nil {
		err = sess.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
			System:       nextSystem,
			Tools:        nextTools[sess.readToolCount:],
			ModelOptions: nextModelOpts,
			Orchestrator: nextOrch,
			Budget:       prep.budget,
		})
	}
	if err != nil {
		_, _ = io.WriteString(out, refusalText(ctx, sess, "profile unchanged: ", "the runtime could not apply the new profile", callerSwitchRefused, err))
		return
	}

	// Infallible commit after ReplaceConfiguration succeeded.
	committed = true
	if sess.canary != nil {
		sess.canary.setConfigured(candidateConfigured)
	}
	if sess.summarizer != nil && nextSummarizer != nil {
		sess.summarizer.Set(nextSummarizer)
	}
	sess.summarizeModel, _, sess.summarizePriced = summarizeNoticeInputs(summarizeRoute.Chain, prep.plan.chain, candidateBundle.Prices)
	nextFactory := newOrchestratorFactory(prep.caller, mergedFlags, sess.selection.orchVerifier, sess.canary)

	// Record reusable session remote consents before revoking the superseded
	// profile's DestinationGate so inactive bundles can never dial out after /use.
	sess.recordRemoteGrants(sess.destAdmission)
	sess.recordRemoteGrants(candidateAdm)
	if sess.destAdmission != nil {
		sess.destAdmission.revoke()
	}
	sess.destAdmission = candidateAdm
	sess.switchedBundles = append(sess.switchedBundles, candidateBundle)

	nextSel := sess.selection
	nextSel.requested = startupSelector(cfg, activeRoute)
	nextSel.requestedKind = startupSelectorKind(cfg, activeRoute)
	nextSel.chain = slices.Clone(prep.plan.chain)
	nextSel.useCase = prep.plan.useCase
	nextSel.useRecommend = prep.plan.useRecommend
	nextSel.ceilingSource = prep.ceiling.source
	nextSel.ceilingFallbackFrom = prep.ceiling.fallbackFrom
	nextSel.ceilingReason = prep.ceiling.fallbackReason
	nextSel.ceilingSelectors = prep.ceiling.fallbackSelectors
	nextSel.ceilingFailedLookups = prep.ceiling.failedLookups
	nextSel.ceilingHasUsableWindow = prep.ceiling.hasUsableWindow
	nextSel.ceilingExplicitReserve = prep.ceiling.explicitReserve
	nextSel.checkOutcomes = prep.outcomes
	nextSel.effective = candidateBundle.Effective
	nextSel.models = candidateBundle.Models
	nextSel.router = candidateBundle.Router
	nextSel.resolveEndpoint = resolveEndpoint
	nextSel.resolver = resolver
	nextSel.flags = mergedFlags
	if mergedFlags.dispatch && nextSel.dispatchNotify == nil {
		nextSel.dispatchNotify = sess.notice
	}

	sess.selection = nextSel
	sess.routes = routes
	sess.activeRoute = 0
	sess.dispatchRoute = dispatchSlot
	sess.tools = nextTools
	sess.mountAt = nextMountAt
	sess.sysInputs = nextSysInputs
	sess.baseSystem = nextSystem
	sess.orch = nextOrch
	sess.newOrchestrator = nextFactory
	sess.secretMatcher = unionMatcher
	sess.prices = priceLookup(candidateBundle.Prices)
	sess.thinkModels = candidateBundle.Models
	sess.configOrigin = origin
	sess.configLoaded = true
	sess.activeProfileID = parsedID
	sess.golemDefaults = cfg.Golem
	if !sess.cliFlags.maxStepsSet {
		if mergedFlags.maxSteps > 0 {
			sess.maxSteps = mergedFlags.maxSteps
		} else {
			sess.maxSteps = 16
		}
	}
	if sess.startup != nil {
		sess.startup.dispatch = dispatchOutcomes
	}
	sess.pressure = nil
	sess.lastModel = ""

	for _, n := range suppressed {
		_, _ = fmt.Fprintln(out, partsText(n.headline))
	}
	if notice := prep.thinkIgnored.notice(); notice != "" {
		_, _ = fmt.Fprintln(out, notice)
	}
	if report := renderSwitchOutcomes(responseStyle(sess.stdoutFile, sess.noColor), "", nextSel.checkOutcomes, sess.repairFacts(), callerSwitchWarned); report != "" {
		_, _ = fmt.Fprintln(out, report)
	}
	_, _ = fmt.Fprintf(out, "profile: %s\n", parsedID)
	writeModelStatus(out, sess)

	if persistDefault {
		if err := store.SetActive(ctx, parsedID); err != nil {
			code := profileErrorCode(err)
			_, _ = fmt.Fprintf(out, "warning: session switched to %s, but default could not be saved (%s)\n", parsedID, code)
			return
		}
		_, _ = fmt.Fprintf(out, "saved default profile: %s\n", parsedID)
	}
}

func (s *replSession) recordRemoteGrants(adm *destinationAdmission) {
	if s == nil || adm == nil {
		return
	}
	keys := adm.activeGrantedRemoteKeys()
	if len(keys) == 0 {
		return
	}
	if s.sessionRemoteGrants == nil {
		s.sessionRemoteGrants = make(map[remoteGrantKey]bool, len(keys))
	}
	for _, k := range keys {
		s.sessionRemoteGrants[k] = true
	}
}

func (s *replSession) activeRemoteGrantKeys() map[remoteGrantKey]bool {
	if s == nil {
		return nil
	}
	out := make(map[remoteGrantKey]bool, len(s.sessionRemoteGrants))
	for k := range s.sessionRemoteGrants {
		out[k] = true
	}
	if s.destAdmission != nil {
		for _, k := range s.destAdmission.activeGrantedRemoteKeys() {
			out[k] = true
		}
	}
	return out
}

func (s *replSession) matchedSeedRemotes(edges []provider.DestinationEdge, candidateIDs map[string]remoteGrantIdentity) []provider.Destination {
	if s == nil || len(candidateIDs) == 0 {
		return nil
	}
	active := s.activeRemoteGrantKeys()
	if len(active) == 0 {
		return nil
	}
	seen := make(map[provider.Destination]bool)
	var out []provider.Destination
	for _, e := range edges {
		d := e.Destination
		if d.IsLocal() || seen[d] {
			continue
		}
		id, ok := candidateIDs[d.Provider()]
		if !ok {
			continue
		}
		if active[remoteGrantKey{destination: d, identity: id}] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

func combineSecretMatchers(a, b func(string) bool) func(string) bool {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return func(s string) bool {
		return a(s) || b(s)
	}
}

func interceptorsForWith(f flags, canary *canaryBinding, configured agent.Interceptor) []agent.Interceptor {
	if !f.interceptors {
		return defaultGuards()
	}
	if canary == nil {
		canary = &canaryBinding{}
	}
	var chain []agent.Interceptor
	if configured != nil {
		chain = append(chain, configured)
	}
	chain = append(chain, interceptor.Defaults()...)
	return append(chain, canary)
}

// rebuildProfileTools clones sess.tools, strips any prior dispatch and
// delegate_code tools, and mounts replacement dispatch / delegate_code tools
// built over the switched profile's router in startup order while keeping
// mountAt accurate.
func rebuildProfileTools(
	sess *replSession,
	mergedFlags flags,
	router *provider.Router,
	dchain []string,
	delegateChain []string,
	childCeiling int,
	chain []agent.Interceptor,
) ([]agent.Tool, int, error) {
	nextMountAt := sess.mountAt
	filtered := make([]agent.Tool, 0, len(sess.tools))
	for i, t := range sess.tools {
		if t != nil {
			name := t.Spec().Name
			if name == agenttools.DispatchToolName || name == "delegate_code" {
				if i < nextMountAt {
					nextMountAt--
				}
				continue
			}
		}
		filtered = append(filtered, t)
	}

	// Child-visible read-only prefix: base workspace reads + retrieve (if right after them).
	childEnd := sess.readToolCount
	if childEnd > len(filtered) {
		childEnd = len(filtered)
	}
	if childEnd < len(filtered) && filtered[childEnd] != nil && filtered[childEnd].Spec().Name == "retrieve" {
		childEnd++
	}

	if mergedFlags.dispatch {
		fan := resolveDispatchFanout(router.SlotCapacity, dchain)
		caller := newRouterChainCallerFor(router, dchain, dispatchUseCase)
		notify := sess.selection.dispatchNotify
		if notify == nil {
			notify = sess.notice
		}
		dpt, err := newDispatchToolWithChain(
			caller, mergedFlags,
			agent.Budget{InputCeiling: childCeiling, OutputReserve: mergedFlags.outputReserve},
			fan, notify, filtered[:childEnd], chain,
		)
		if err != nil {
			return nil, 0, err
		}
		filtered = slices.Insert(filtered, childEnd, dpt)
		if childEnd <= nextMountAt {
			nextMountAt++
		}
	}

	if mergedFlags.delegate {
		dt, _, err := buildDelegateTool(router, mergedFlags.delegateRole, delegateChain, nil, sess.usage)
		if err != nil {
			return nil, 0, err
		}
		filtered = append(filtered, dt)
	}

	return filtered, nextMountAt, nil
}
