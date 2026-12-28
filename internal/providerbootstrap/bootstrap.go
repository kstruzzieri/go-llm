// Package providerbootstrap assembles the config→providers→model-registry→router
// wiring shared by the MCP server and the golem CLI. It owns provider
// construction, capability overrides, and the fingerprint prober factory; it does
// NOT own RAG, transcripts, or the server's degraded-mode startup policy.
package providerbootstrap

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

// Options configures New. Config is optional; nil synthesizes a single default
// Ollama provider so callers can start with no discovered configuration.
type Options struct {
	Config           *config.Config
	FingerprintStore fingerprint.Store
	// FingerprintProfileStore supplies persisted profile enrichment without
	// enabling full profiling. FingerprintStore takes precedence when both are set.
	FingerprintProfileStore fingerprint.Store
	OllamaURLOverride       string
	RouterOptions           []provider.RouterOption

	// OpenAICompatURLOverrideProvider names the openai-compat provider whose
	// BaseURL is replaced by OpenAICompatURLOverride (provider keys are
	// arbitrary — "llamacpp", "local" — so a bare URL cannot address one).
	// Both fields must be set together; the named provider must exist in
	// Config with api_format "openai-compat". Unlike OllamaURLOverride, the
	// override is written into the returned Bundle.Config (on a copy — the
	// caller's Config is never mutated) so diagnostics read the same URL the
	// live client uses.
	OpenAICompatURLOverrideProvider string
	OpenAICompatURLOverride         string

	// CapabilityProbeStore wires capability-probe rows and on-demand
	// ResolveToolCall without enabling full fingerprint profiling. Golem
	// sets this and leaves FingerprintStore nil; MCP/full-profiler callers
	// can rely on FingerprintStore's SQLiteStore also satisfying
	// fingerprint.CapProbeStore (interface-assert fallback below).
	CapabilityProbeStore fingerprint.CapProbeStore

	// EvidenceLog, when non-nil, attaches the capability evidence log to the
	// model registry (provider.WithEvidenceLog) with a binder built from the
	// effective config, so a URL override is the endpoint answers are read and
	// written under. On-demand resolution then reads and writes only the log,
	// spends the registry's fixed automatic allowance, and needs no
	// CapabilityProbeStore; lookups never profile. nil keeps the legacy path.
	EvidenceLog fingerprint.EvidenceStore
	// CapabilityProbeProgress, when non-nil, receives automatic check progress
	// from a log-bound registry (provider.WithCapabilityProbeProgress).
	CapabilityProbeProgress func(provider.CapabilityProbeProgress)

	// DestinationGate arms the destination-admission boundary (#477). When
	// non-nil, every provider HTTP client — ollama, openai-compat, and the
	// slot-probe client — is wrapped by the destination guard bound to that
	// provider's effective destination, the Router stamps the gate onto
	// every plan it builds, and RefreshModels runs ONLY for ActiveProviders
	// with a model-refresh capability bound per call. A denial anywhere in
	// bootstrap is FATAL, never a Bundle warning: an unadmitted destination
	// must produce zero requests, not a degraded start.
	//
	// nil keeps the pre-#477 behavior for callers that have not yet
	// migrated; each entry point must make that choice deliberately (I18).
	DestinationGate *provider.DestinationGate
	// ActiveProviders is the sorted provider set from the mode's frozen
	// network plan: the providers active for startup I/O. Required when
	// DestinationGate is set: a gate with no active set would silently
	// refresh nothing, and a wiring bug should be loud.
	//
	// It is deliberately NARROWER than the set configured for lazy
	// governance (M3): every configured slot_discovery provider is wired
	// into the slot source, active or not, so a provider selected later in
	// the session is admission-counted by this same router without a second
	// provider stack. Configured-but-inactive costs nothing at startup —
	// constructing the source and reading cached capacity make no requests,
	// and every probe stays guarded by DestinationGate.
	ActiveProviders []string

	// ContentGuard installs Bundle.SecretMatcher as the outbound content guard
	// (#424) on every openai-compat client whose materialized destination is
	// not loopback: a request body carrying a configured credential is refused
	// before anything is sent. Loopback clients are exempt, and ollama clients
	// have no guard to install. Requires DestinationGate, whose client wrapper
	// refuses redirects and binds each request to its destination's origin;
	// without it a guarded body could be forwarded by a redirect, and New
	// fails before building anything.
	//
	// false keeps the pre-#424 clients byte-identical.
	ContentGuard bool

	// AdditionalContentGuard, when non-nil and ContentGuard is true, is unioned
	// with Bundle.SecretMatcher (match || AdditionalContentGuard) when
	// installing outbound request-body guards on non-loopback openai-compat
	// clients. Mid-session Model Profile switches (/use) pass the prior
	// session's matcher here so earlier profiles' configured credentials stay
	// blocked on outbound remote requests after switching profiles.
	AdditionalContentGuard func(string) bool

	// ProbeUsageObserver, when non-nil, receives the usage of every
	// successful model call an openai-compat fingerprint or tool-capability
	// probe makes, keyed by the probed provider/model. Probe results are
	// unchanged; ollama probes are not reported. Every prober the factory
	// builds shares it and probes for different keys run at once (route-time
	// ResolveToolCall), so it must be safe for concurrent use.
	ProbeUsageObserver func(key provider.ModelKey, u provider.Usage)

	// SkipInitialRefresh skips network model-list refreshes during New so
	// interactive callers can reach a prompt without blocking on slow or
	// unreachable backends (#946). Call Bundle.RefreshActiveProviders before
	// the first inference call to populate listings and warnings.
	SkipInitialRefresh bool

	// SlotProbeGate, when non-nil, is passed to provider.WithSlotProbeGate on
	// the config-derived OpenAICompatSlotSource so background /props probes
	// coordinate with foreground inference on shared local hosts (#946).
	SlotProbeGate func(ctx context.Context, key provider.ModelKey) (release func(), admitted bool)

	// ConfigOrigin records the discovery provenance of Config so
	// CredentialStore lookup can enforce the OriginWorkingDir exclusion (#690):
	// a ./models.json discovered from the working directory never consults the
	// OS credential store.
	ConfigOrigin config.OriginSource

	// CredentialStore, when non-nil, resolves empty provider api_key fields
	// after URL overrides using the Firn v1 endpoint-bound scheme (#690).
	// nil disables credential-store lookup (keeping unit tests hermetic with
	// zero OS Keychain calls).
	CredentialStore config.CredentialStore
}

// Bundle is the assembled provider stack. Warnings collects non-fatal,
// best-effort failures (e.g. a provider whose RefreshModels failed at startup).
type Bundle struct {
	Config *config.Config
	// Effective is the exact materialization New used: the same value whose
	// destinations built the bundle's (guarded) clients and whose config is
	// Config. Callers building a candidate network plan for a mid-session
	// change (#376 /model) must plan from THIS value, not a fresh
	// Materialize of their own config, or the planned destination and the
	// dialed one can diverge. It is shared, not owned: Materialize's
	// copy-on-write rule applies — never mutate through it.
	Effective *Effective
	Providers *provider.Registry
	Models    *provider.ModelRegistry
	Router    *provider.Router
	Warnings  []error
	// SecretMatcher is Config.SecretMatcher, frozen once per New from the
	// materialized effective config (#424). It is never nil: a config that
	// resolved no credential, including the nil-Config default, yields an
	// always-false matcher. New installs it as a client guard only when
	// Options.ContentGuard is set, and only on non-loopback openai-compat
	// clients; hosts that want exact configured-credential blocking elsewhere
	// install it from this value.
	SecretMatcher func(string) bool
	// Prices maps each priced provider/model selector to its configured token
	// prices (USD per 1,000,000 tokens), built once per New from the effective
	// config; a role with an empty provider is keyed "ollama". Selectors with
	// no configured price are absent: there is no built-in price table. It is
	// never nil (the nil-Config default yields an empty map). It is shared and
	// read-only: never mutate it, since its CachedInput/CacheWrite pointers
	// alias the config's.
	Prices map[provider.ModelKey]config.ModelPrice
	// Listings holds the model listing each refreshed provider returned during
	// New, keyed by provider name; a provider whose refresh failed, or that a
	// gate left inactive, is absent. It costs no request beyond the refresh. It
	// is read-only: never mutate it.
	Listings map[string][]provider.ModelInfo
}

// defaultOllamaURL is the fallback base URL for the nil-Config / default provider.
const defaultOllamaURL = "http://localhost:11434"

// New builds the provider stack. It errors only when no provider can be
// constructed/registered or the model registry/router cannot be built.
func New(ctx context.Context, opts Options) (*Bundle, error) {
	gate := opts.DestinationGate
	if opts.ContentGuard && gate == nil {
		return nil, errors.New("providerbootstrap: ContentGuard requires DestinationGate")
	}
	if gate != nil && len(opts.ActiveProviders) == 0 {
		return nil, fmt.Errorf("providerbootstrap: DestinationGate set without ActiveProviders; a gated bootstrap that refreshes nothing is a wiring bug, not a mode")
	}

	// effCfg is the synthetic config when opts.Config is nil; reuse it for the
	// prober factory, capability overrides, and Bundle.Config so all four see the
	// same providers New actually built.
	eff, err := Materialize(opts.Config, opts.OllamaURLOverride,
		opts.OpenAICompatURLOverrideProvider, opts.OpenAICompatURLOverride)
	if err != nil {
		return nil, err
	}
	var warnings []error
	for _, credErr := range eff.ResolveCredentials(opts.ConfigOrigin, opts.CredentialStore) {
		warnings = append(warnings, &ProviderWarning{Provider: credErr.Provider, Op: "credential", Err: credErr.Err})
	}
	effCfg := eff.cfg
	// One matcher per New: the guard on the clients and Bundle.SecretMatcher
	// are the same value, so they cannot disagree about the credential set.
	// When AdditionalContentGuard is supplied, the client guard unions it with
	// this bundle's matcher while Bundle.SecretMatcher remains this bundle's
	// own credentials.
	match := effCfg.SecretMatcher()
	var guard func(string) bool
	if opts.ContentGuard {
		if extra := opts.AdditionalContentGuard; extra != nil {
			guard = func(s string) bool { return match(s) || extra(s) }
		} else {
			guard = match
		}
	}
	provs, ollamaClients, err := constructProviders(eff, gate, guard)
	if err != nil {
		return nil, err
	}

	// Validate slot_discovery before any provider registration or
	// RefreshModels I/O: user config fails loud and fails FAST — an
	// invalid config must error without touching any server.
	slotBEs, err := slotBackends(effCfg)
	if err != nil {
		return nil, err
	}

	// Same fail-fast rule for prices: a conflicting or invalid price is a
	// config error that must not cost a single request.
	prices, err := buildPriceOverrides(effCfg)
	if err != nil {
		return nil, err
	}

	active := make(map[string]bool, len(opts.ActiveProviders))
	for _, name := range opts.ActiveProviders {
		if gate != nil {
			if _, ok := eff.cfg.Providers[name]; !ok {
				// A typo here would otherwise skip every refresh silently
				// and boot a bundle whose consent receipt covers providers
				// that were never touched.
				return nil, fmt.Errorf("providerbootstrap: ActiveProviders names unknown provider %q", name)
			}
		}
		active[name] = true
	}
	pReg := provider.NewRegistry()
	registered := 0
	listings := make(map[string][]provider.ModelInfo)
	for _, p := range provs {
		if err := pReg.Register(p); err != nil {
			warnings = append(warnings, &ProviderWarning{Provider: p.Name(), Op: "register", Err: err})
			continue
		}
		registered++
		if opts.SkipInitialRefresh {
			continue
		}
		// Gated bootstrap refreshes ONLY the active providers (I7) — this
		// is startup I/O, not governance: a provider merely configured for
		// lazy slot governance (below) is refreshed by nobody and stays
		// silent. Each call is bound to a model-refresh capability. A
		// denial — at the bind or surfacing through the guarded client —
		// is fatal (never a warning): it means the admitted manifest and
		// this refresh disagree, and degrading would start a session whose
		// consent receipt does not match its traffic.
		rctx := ctx
		if gate != nil {
			if !active[p.Name()] {
				continue
			}
			rctx, err = gate.Bind(ctx, provider.DestinationPurposeModelRefresh, p.Name())
			if err != nil {
				return nil, fmt.Errorf("providerbootstrap: refresh %q: %w", p.Name(), err)
			}
		}
		listed, err := pReg.RefreshModelsAndList(rctx, p.Name())
		if err != nil {
			if errors.Is(err, provider.ErrDestinationDenied) {
				return nil, fmt.Errorf("providerbootstrap: refresh %q: %w", p.Name(), err)
			}
			warnings = append(warnings, &ProviderWarning{Provider: p.Name(), Op: "refresh", Err: err})
			continue
		}
		listings[p.Name()] = listed
	}
	if registered == 0 {
		return nil, fmt.Errorf("providerbootstrap: no providers registered: %v", warnings)
	}

	mrOpts := []provider.ModelRegistryOption{}
	if gate != nil {
		// Registry-initiated traffic (live model queries during routing,
		// active capability probes) binds its own metadata purposes (#477).
		mrOpts = append(mrOpts, provider.WithModelRegistryDestinationGate(gate))
	}
	factory := proberFactory(effCfg, ollamaClients, opts.ProbeUsageObserver)
	if opts.FingerprintStore != nil {
		mrOpts = append(mrOpts, provider.WithFingerprintProberFactory(factory))
	} else if opts.FingerprintProfileStore != nil {
		mrOpts = append(mrOpts, provider.WithReadOnlyFingerprintProfiles(factory))
	}
	fpStore := opts.FingerprintStore
	if fpStore == nil {
		// Read persisted profiles without installing the full profiling factory.
		fpStore = opts.FingerprintProfileStore
	}
	// Capability-only resolution (ResolveToolCall): explicit store wins;
	// otherwise a FingerprintStore that also satisfies CapProbeStore (the
	// SQLite store does) provides it for free. The prober factory is shared —
	// WithCapabilityProber never triggers full profiling from Lookup.
	capProbeStore := opts.CapabilityProbeStore
	if capProbeStore == nil {
		if s, ok := opts.FingerprintStore.(fingerprint.CapProbeStore); ok {
			capProbeStore = s
		}
	}
	if capProbeStore != nil {
		mrOpts = append(mrOpts, provider.WithCapabilityProbeStore(capProbeStore))
	}
	binder := evidenceBinder(effCfg)
	mrOpts = append(mrOpts, provider.WithEvidenceBindings(binder))
	if opts.EvidenceLog != nil {
		mrOpts = append(mrOpts, provider.WithEvidenceLog(opts.EvidenceLog, binder))
	}
	if capProbeStore != nil || opts.EvidenceLog != nil {
		mrOpts = append(mrOpts, provider.WithCapabilityProber(factory))
	}
	if opts.CapabilityProbeProgress != nil {
		mrOpts = append(mrOpts, provider.WithCapabilityProbeProgress(opts.CapabilityProbeProgress))
	}
	mr, err := provider.NewModelRegistry(pReg, fpStore, mrOpts...)
	if err != nil {
		return nil, fmt.Errorf("providerbootstrap: model registry: %w", err)
	}
	if err := installContextWindowOverrides(mr, effCfg); err != nil {
		return nil, err
	}
	if err := installQualityCtxCeilingOverrides(mr, effCfg); err != nil {
		return nil, err
	}
	if err := installCapabilityOverrides(mr, effCfg); err != nil {
		return nil, err
	}
	if err := installCapabilityFloors(mr, effCfg); err != nil {
		return nil, err
	}
	if err := installThinkOverrides(mr, effCfg); err != nil {
		return nil, err
	}

	modelDefaults, err := buildModelDefaults(effCfg)
	if err != nil {
		return nil, err
	}
	routerOpts := make([]provider.RouterOption, 0, len(opts.RouterOptions)+2)
	if len(modelDefaults) > 0 {
		routerOpts = append(routerOpts, provider.WithModelDefaults(modelDefaults))
	}
	// A caller-supplied WithSlotSource (below, applied last) replaces the
	// config-derived source, which holds no goroutines until its RecordUse
	// is called and is simply collected — nothing to close.
	// M3: the source governs EVERY configured slot_discovery provider, not
	// just the active ones. Construction and cached-capacity reads perform
	// no I/O, so an inactive provider still sends zero requests at startup;
	// its first probe fires only after something uses it, and is guarded
	// like any other. Governing only the active set would instead leave a
	// provider selected mid-session ungoverned-unlimited.
	if len(slotBEs) > 0 {
		slotOverrides, err := buildSlotOverrides(effCfg, slotBEs)
		if err != nil {
			return nil, err
		}
		ssOpts := []provider.SlotSourceOption{}
		if len(slotOverrides) > 0 {
			ssOpts = append(ssOpts, provider.WithSlotCapacityOverrides(slotOverrides))
		}
		if gate != nil {
			// Slot probes are repository-owned metadata traffic (I14):
			// per-backend guarded clients, and a slot-probe capability
			// bound freshly per probe so re-admission after a revoke —
			// or an additive Extend admitting a newly selected provider —
			// restores probing instead of leaving a dead cached context.
			// eff.dests has an entry for every configured provider, so
			// the inactive ones get the same guarded client; it simply
			// denies until their edge is admitted.
			slotClients := make(map[string]*http.Client, len(slotBEs))
			for name := range slotBEs {
				gc, gerr := provider.GuardHTTPClient(gate, eff.dests[name],
					&http.Client{Timeout: defaultSlotProbeClientTimeout})
				if gerr != nil {
					return nil, fmt.Errorf("providerbootstrap: slot probe client %q: %w", name, gerr)
				}
				slotClients[name] = gc
			}
			ssOpts = append(ssOpts,
				provider.WithSlotClientFor(func(name string) *http.Client { return slotClients[name] }),
				provider.WithSlotProbeBinder(func(ctx context.Context, name string) (context.Context, error) {
					return gate.Bind(ctx, provider.DestinationPurposeSlotProbe, name)
				}),
			)
		}
		if opts.SlotProbeGate != nil {
			ssOpts = append(ssOpts, provider.WithSlotProbeGate(opts.SlotProbeGate))
		}
		routerOpts = append(routerOpts, provider.WithSlotSource(provider.NewOpenAICompatSlotSource(slotBEs, ssOpts...)))
	} else if _, err := buildSlotOverrides(effCfg, slotBEs); err != nil {
		// slots overrides with NO slot-discovery provider at all is the
		// same loud config error, not a silent no-op.
		return nil, err
	}
	if gate != nil {
		// Router plans bind per-attempt destination capabilities (#477).
		routerOpts = append(routerOpts, provider.WithDestinationGate(gate))
	}
	// Explicit constructor options apply last, so caller-supplied defaults
	// override config for matching model keys while preserving other config keys.
	routerOpts = append(routerOpts, opts.RouterOptions...)
	router := provider.NewRouter(mr, pReg, routerOpts...)

	return &Bundle{
		Config:        effCfg,
		Effective:     eff,
		Providers:     pReg,
		Models:        mr,
		Router:        router,
		Warnings:      warnings,
		SecretMatcher: match,
		Prices:        prices,
		Listings:      listings,
	}, nil
}

// Close releases router resources. Safe to call on a nil/zero Bundle.
func (b *Bundle) Close() error {
	if b == nil || b.Router == nil {
		return nil
	}
	return b.Router.Close()
}

// RefreshActiveProviders refreshes model listings for the active providers on a
// bundle built with Options.SkipInitialRefresh (#946). A destination denial is
// fatal; per-provider refresh errors are returned as ProviderWarning entries.
func (b *Bundle) RefreshActiveProviders(ctx context.Context, gate *provider.DestinationGate, activeProviders []string) ([]error, map[string][]provider.ModelInfo, error) {
	if b == nil || b.Providers == nil || b.Effective == nil {
		return nil, nil, errors.New("providerbootstrap: refresh on uninitialized bundle")
	}
	if gate != nil && len(activeProviders) == 0 {
		return nil, nil, fmt.Errorf("providerbootstrap: DestinationGate set without ActiveProviders")
	}
	active := make(map[string]bool, len(activeProviders))
	for _, name := range activeProviders {
		if gate != nil {
			if _, ok := b.Effective.cfg.Providers[name]; !ok {
				return nil, nil, fmt.Errorf("providerbootstrap: ActiveProviders names unknown provider %q", name)
			}
		}
		active[name] = true
	}
	var warnings []error
	listings := make(map[string][]provider.ModelInfo)
	for _, name := range b.Effective.sortedProviderKeys() {
		if err := ctx.Err(); err != nil {
			return warnings, listings, err
		}
		if _, ok := b.Providers.Get(name); !ok {
			continue
		}
		rctx := ctx
		if gate != nil {
			if !active[name] {
				continue
			}
			var err error
			rctx, err = gate.Bind(ctx, provider.DestinationPurposeModelRefresh, name)
			if err != nil {
				return nil, nil, fmt.Errorf("providerbootstrap: refresh %q: %w", name, err)
			}
		}
		listed, err := b.Providers.RefreshModelsAndList(rctx, name)
		if err != nil {
			if errors.Is(err, provider.ErrDestinationDenied) {
				return nil, nil, fmt.Errorf("providerbootstrap: refresh %q: %w", name, err)
			}
			warnings = append(warnings, &ProviderWarning{Provider: name, Op: "refresh", Err: err})
			continue
		}
		listings[name] = listed
	}
	return warnings, listings, nil
}

// evidenceBinder maps each provider of the frozen effective config to its
// evidence binding. A provider whose base URL or format has no binding is
// unbound. The map is built once and never written, so the binder does no I/O
// and is safe for concurrent use.
func evidenceBinder(cfg *config.Config) func(string) (provider.EvidenceBinding, bool) {
	bindings := make(map[string]provider.EvidenceBinding, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		if b, err := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat); err == nil {
			bindings[name] = b
		}
	}
	return func(name string) (provider.EvidenceBinding, bool) {
		b, ok := bindings[name]
		return b, ok
	}
}

// ProviderWarning is a non-fatal bootstrap failure of one provider. Op is
// "register", "refresh", or "credential".
type ProviderWarning struct {
	Provider string
	Op       string
	Err      error
}

// Error returns providerbootstrap: <op> "<provider>": <err>.
func (w *ProviderWarning) Error() string {
	return fmt.Sprintf("providerbootstrap: %s %q: %v", w.Op, w.Provider, w.Err)
}

// Unwrap returns the underlying failure.
func (w *ProviderWarning) Unwrap() error { return w.Err }
