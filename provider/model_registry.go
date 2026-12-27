// provider/model_registry.go
package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

// capabilityToolCall is the canonical capability token persisted in
// capability_probes rows and resolved by ResolveToolCall.
const capabilityToolCall = "tool_call"

// ProviderResolver provides the subset of Registry methods needed by
// ModelRegistry to query providers and resolve model keys. This interface
// decouples ModelRegistry from the concrete Registry type for testability.
type ProviderResolver interface {
	// Resolve finds a provider by the ModelKey's Provider field.
	Resolve(key ModelKey) (Provider, error)

	// ProvidersForModel returns all providers that advertise the given model.
	ProvidersForModel(model string) ([]Provider, error)

	// All returns every registered provider.
	All() []Provider
}

// ModelRegistry maintains merged model profiles combining runtime provider
// data, static catalog knowledge, and fingerprint observations. It is the
// single source of truth for model capabilities and resource requirements.
//
// Profiles are cached by ModelKey after the first Lookup. The initial
// implementation returns the cached profile on cache hit without digest
// revalidation; callers that need freshness guarantees must use Refresh.
// With WithEvidenceLog, routing boundaries also drop cached profiles when the
// log's generation moves, and Lookup drops one whose evidence changes with time.
//
// Ownership: at most ONE live Router may attach to a ModelRegistry.
// NewRouter installs itself as the registry's probe-admission gate, and
// registry-global singleflight means a second live Router (or its Close)
// would silently route another Router's probes through the wrong gate.
// Sharing a registry across live Routers is unsupported; if that
// topology is ever needed, admission moves to a shared owner first.
type ModelRegistry struct {
	mu                     sync.RWMutex
	profiles               map[ModelKey]*ModelProfile
	catalog                *staticCatalog
	fpStore                fingerprint.Store
	fpProberFactory        FingerprintProberFactory
	fpReadOnly             bool
	providers              ProviderResolver
	capOverride            CapabilityOverride
	capFloor               CapabilityFloor
	thinkOverride          ThinkOverride
	contextOverride        ContextWindowOverride
	qualityCeilingOverride QualityCtxCeilingOverride
	overrideVersion        uint64 // bumped by policy setters, invalidateProfile and syncGeneration; guards stale cache writes in buildProfile
	rejectionHook          OverrideRejectionHook

	// Capability-probe resolution (ResolveToolCall). Both fields are set
	// only at construction via options and never mutated afterward, so
	// they are read without holding mu.
	capProbeStore fingerprint.CapProbeStore
	capProber     FingerprintProberFactory
	// destGate binds the registry's own metadata traffic (#477): live
	// model queries carry a model-refresh capability and active probes a
	// capability-probe one, so registry-initiated requests through guarded
	// provider clients authorize without every caller pre-binding. nil =
	// ungated passthrough.
	destGate        *DestinationGate
	capResolveGroup singleflight.Group

	// admitter, when non-nil, gates live capability probes through
	// slot-aware admission (#400/#401). Set post-construction by NewRouter
	// via setSlotAdmitter; guarded by mu. AT MOST ONE LIVE Router may own
	// admission for a registry -- see setSlotAdmitter.
	admitter slotAdmitter

	// Evidence log (#734). The store and binder are set only at construction by
	// WithEvidenceLog and read without mu; nil store means the legacy path.
	evidenceStore fingerprint.EvidenceStore
	evidenceBind  func(provider string) (EvidenceBinding, bool)
	now           func() time.Time
	// syncedGeneration is the log generation syncGeneration last acted on. The
	// store's starts at 0, so a zero here is the true state of a new store. Every
	// published profile was built at it or later, because moving it bumps
	// overrideVersion. Guarded by mu.
	syncedGeneration int64
	// profileDeadlines holds, for a cached profile whose evidence changes with
	// time, the first instant it does. Publication always overwrites a key's entry,
	// so one whose profile has gone is harmless. Guarded by mu.
	profileDeadlines map[ModelKey]time.Time
	// Successful metadata only, never a capability decision. Guarded by mu.
	readBackoff map[ModelKey]runtimeBackoff

	// Automatic capability checks on a log-bound registry. progress is set only
	// at construction; progressMu serializes its calls and is never held with mu.
	// budgetMu guards the allowance and the set of keys already reported as
	// refused it.
	progress        func(CapabilityProbeProgress)
	progressMu      sync.Mutex
	budgetMu        sync.Mutex
	budgetRemaining int
	budgetReported  map[ModelKey]bool

	// kept holds, for the registry's life, the rows of completed checks whose
	// append failed (keepUnsavedEvidence). A kept row's ID is
	// math.MinInt64 plus its index here. Guarded by mu.
	//
	// ponytail: never compacted, so it grows by at most three rows per failed
	// generation check and seven per failed native check, with no lifetime
	// bound on native checks. Every readEvidence makes one pass over all kept
	// rows under RLock, copying the matching ones, and the reduction and
	// NextReadingTransition (quadratic in a model's rows) then run outside it.
	// Upgrade path if it ever matters: drop a kept row only when another kept
	// row of the same slot is newer and, for an answer, does not expire before
	// it, and give IDs their own counter (they are derived from len(kept)).
	kept []fingerprint.EvidenceRow
}

// FingerprintProberSpec contains the model prober and digest identity the
// registry should use when refreshing a fingerprint profile.
type FingerprintProberSpec struct {
	Prober      fingerprint.ModelProber
	ModelDigest string
}

// FingerprintProberFactory builds the provider-specific ModelProber for a
// model. Returning nil means fingerprinting is unavailable for this provider.
// Factory CONSTRUCTION must be I/O-free — it may build clients and digests
// but must not touch the network; probing belongs exclusively to the
// returned Prober's methods (read-only paths such as ProjectListedModels
// invoke the factory and rely on this).
type FingerprintProberFactory func(ctx context.Context, key ModelKey, runtime *ModelInfo, p Provider) (*FingerprintProberSpec, error)

// ModelRegistryOption configures ModelRegistry construction.
type ModelRegistryOption func(*ModelRegistry)

// WithModelRegistryDestinationGate wires the destination-admission gate
// (#477) into the registry's own provider traffic: live model queries bind
// the model-refresh purpose and active capability probes bind
// capability-probe, per call, so the guarded transports under the provider
// clients see a fresh capability from the gate's current generation. Denial
// fails the specific lookup or probe closed; it never panics or bypasses.
func WithModelRegistryDestinationGate(g *DestinationGate) ModelRegistryOption {
	return func(r *ModelRegistry) {
		r.destGate = g
	}
}

// bindMetaPurpose attaches the named metadata capability when a gate is
// wired; without one the context passes through untouched.
func (r *ModelRegistry) bindMetaPurpose(ctx context.Context, purpose, providerName string) (context.Context, error) {
	if r.destGate == nil {
		return ctx, nil
	}
	return r.destGate.Bind(ctx, purpose, providerName)
}

// WithFingerprintProberFactory installs provider-aware fingerprint prober
// selection. The factory is used only when NewModelRegistry also receives a
// non-nil fingerprint.Store. With WithEvidenceLog a lookup never profiles: the
// factory still supplies the identity stored profiles are validated against,
// exactly as without the log, but EnsureProfile (DetectKind, ProbeChat) is not
// called.
func WithFingerprintProberFactory(fn FingerprintProberFactory) ModelRegistryOption {
	return func(r *ModelRegistry) {
		r.fpProberFactory = fn
	}
}

// WithReadOnlyFingerprintProfiles installs provider-aware fingerprint identity
// validation without allowing Lookup to run profiling probes.
func WithReadOnlyFingerprintProfiles(fn FingerprintProberFactory) ModelRegistryOption {
	return func(r *ModelRegistry) {
		r.fpProberFactory = fn
		r.fpReadOnly = true
	}
}

// WithCapabilityProbeStore installs the narrow cache used by ResolveToolCall
// and the read-only cap-probe merge layer. It is intentionally separate from
// the full fingerprint Store so Golem can persist capability verdicts without
// enabling full latency/embedding/chat profiling.
func WithCapabilityProbeStore(store fingerprint.CapProbeStore) ModelRegistryOption {
	return func(r *ModelRegistry) {
		r.capProbeStore = store
	}
}

// WithCapabilityProber installs provider-aware prober selection used ONLY
// for on-demand capability resolution (ResolveToolCall). Unlike
// WithFingerprintProberFactory it never triggers full profiling from
// Lookup: Lookup/Recommend stay pure, and active probes run only at the
// named call sites (golem preflight, router candidate resolution). Resolution
// needs this and either WithCapabilityProbeStore or WithEvidenceLog.
func WithCapabilityProber(fn FingerprintProberFactory) ModelRegistryOption {
	return func(r *ModelRegistry) {
		r.capProber = fn
	}
}

// CapabilityOverride returns the user-declared canonical capability tokens
// for a model key, or nil when no override is configured for the key. When
// non-nil and well-formed, the returned slice REPLACES the merge-derived
// Caps on the resulting ModelProfile so users can carve down capabilities
// below what the static catalog or runtime probe claims — e.g. removing
// "generate" for an OpenAI-compatible server that lacks /v1/completions.
//
// Tokens MUST be canonical single-bit names (see CanonicalCapabilityNames /
// ParseCapsStrict). Non-canonical tokens — unknowns AND catalog aliases
// that would expand to multiple bits like "completion" or the catalog
// shorthand "insert" → generate+stream+insert — are REJECTED at the apply
// site, not silently expanded. On rejection the merge-derived caps are
// preserved unchanged so a misconfigured override cannot cripple a model
// for every router gate downstream. Install an OverrideRejectionHook via
// SetOverrideRejectionHook to surface rejections; otherwise the drop is
// silent by design (preserves backward compatibility for callers that
// only set the override).
//
// Replacement is wholesale and applies AFTER every other merge layer,
// including the runtime-template-driven CapInsert toggle in merge(). An
// override that omits "insert" drops runtime-detected CapInsert by design
// (the user's declaration wins); this is a sharp interaction worth knowing.
//
// Return semantics:
//   - nil slice: no override applied for this key; merge-derived caps used
//   - empty []string: ignored (no zero-out)
//   - any non-canonical token: ignored (no silent expansion)
//   - parses to zero caps: ignored (same crippling hazard)
type CapabilityOverride func(key ModelKey) []string

// CapabilityFloor returns baseline canonical capability tokens for a model
// key, or nil when none. Floor caps are OR-merged into the profile at the
// LOWEST precedence (with the static catalog layer): they guarantee a
// minimum capability set for models whose provider exposes no capability
// metadata (openai-compat), WITHOUT erasing catalog/fingerprint/runtime
// additions the way the REPLACE override does. Tokens must be canonical
// (ParseCapsStrict); invalid slices are dropped with the rejection hook
// fired and never zero or shrink the profile.
//
// CapInsert exception: the runtime layer sits ABOVE the floor and clears
// CapInsert (`&^= CapInsert`) when the model's template lacks suffix
// markers, so a floor-supplied "insert" bit may still be removed by
// runtime template detection. Every other floor bit is OR-only.
//
// With WithEvidenceLog the floor is the precedence core's type tier: a
// checked or provider-reported no beats a floor bit.
type CapabilityFloor func(key ModelKey) []string

// OverrideRejectionHook is called when a capability override returned a
// non-empty token slice that failed strict canonical-only parsing — i.e.
// the override was applied at the registry but had to be DROPPED because
// the tokens were unknown or were multi-bit aliases that would silently
// expand and violate the REPLACES contract.
//
// The merged profile preserves its pre-override caps in this case (fail
// safe), so the hook is the only signal the misconfiguration ever happened.
// Without it the override is silently swallowed and the operator sees
// router decisions that don't match the config they wrote.
//
// The hook also fires for rejected capability-floor slices: a floor whose
// tokens fail strict parsing is dropped wholesale (caps unchanged) with
// the same observability contract.
//
// Typical implementations log the rejection or emit a metric. Hooks MUST
// be cheap and non-blocking — they run inside merge() on every cache miss
// for the affected key until a Refresh clears the cached pre-override
// profile, so a slow hook would amplify into a hot-path stall.
type OverrideRejectionHook func(key ModelKey, tokens []string, err error)

// SetOverrideRejectionHook installs (or clears) the rejection-callback
// hook. Pass nil to disable. Safe for concurrent use.
//
// Unlike SetCapabilityOverride this does NOT invalidate the cache: the
// hook only fires when an override is rejected at merge time, and changing
// observability shouldn't churn the cache. Callers that need rejections
// surfaced for already-merged profiles must call Refresh themselves.
func (r *ModelRegistry) SetOverrideRejectionHook(fn OverrideRejectionHook) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rejectionHook = fn
}

// SetCapabilityOverride installs (or clears) the capability override hook.
// Pass nil to disable overrides. Safe for concurrent use.
//
// Installing or clearing an override invalidates the entire profile cache
// so the new policy applies to every subsequent Lookup, not just to
// previously-uncached keys. This matches the "Rebuild downstream objects
// when cache refreshes" principle that keeps the wiring sequence
// (build registry -> RefreshModels -> install override) correct regardless
// of which step warmed which entries.
//
// Concurrency model: cache invalidation alone is not enough. An in-flight
// buildProfile that read the OLD override before this call could otherwise
// finish, write the stale-policy profile to the freshly-cleared map, and
// shadow this swap until the next Refresh. To prevent that TOCTOU window
// the override version is bumped here; buildProfile snapshots the version
// alongside the override and only writes its result to the cache if the
// version is still current at write time. Stale results are returned to
// the caller (correct for that caller's snapshot) but never cached.
func (r *ModelRegistry) SetCapabilityOverride(fn CapabilityOverride) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capOverride = fn
	r.clearProfilesLocked()
}

// SetCapabilityFloor installs (or clears) the capability floor hook.
// Pass nil to disable. Safe for concurrent use.
//
// Shares SetCapabilityOverride's invalidation + version-guard semantics:
// the profile cache is flushed and the single policy version counter is
// bumped so an in-flight buildProfile that snapshotted the OLD floor
// cannot repopulate the cache with a stale-policy profile.
func (r *ModelRegistry) SetCapabilityFloor(fn CapabilityFloor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capFloor = fn
	r.clearProfilesLocked()
}

// ThinkOverride returns per-model think overrides from user config. A nil
// mode/tags pointer means "no override for that field" — the merged value
// is kept. Non-nil REPLACES the merged value wholesale (same contract as
// the capability override: config is the final word, per field).
type ThinkOverride func(key ModelKey) (mode *ThinkMode, tags *ThinkTags)

// ContextWindowOverride returns the configured context window for a model.
// A value <= 0 leaves the merged catalog, fingerprint, and runtime value intact.
type ContextWindowOverride func(key ModelKey) int

// SetThinkOverride installs (or clears) the think override hook.
// Pass nil to disable. Safe for concurrent use.
//
// Shares SetCapabilityOverride's invalidation + version-guard semantics:
// the profile cache is flushed and the single policy version counter is
// bumped so an in-flight buildProfile that snapshotted the OLD hook
// cannot repopulate the cache with a stale-policy profile.
func (r *ModelRegistry) SetThinkOverride(fn ThinkOverride) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.thinkOverride = fn
	r.clearProfilesLocked()
}

// SetContextWindowOverride installs (or clears) configured context windows.
// Config is authoritative, so the override applies after all discovery layers.
func (r *ModelRegistry) SetContextWindowOverride(fn ContextWindowOverride) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.contextOverride = fn
	r.clearProfilesLocked()
}

// QualityCtxCeilingOverride returns the configured trained-context ceiling
// for a model (models.json quality_ctx_ceiling, #479). A value <= 0 leaves
// the catalog value intact.
type QualityCtxCeilingOverride func(key ModelKey) int

// SetQualityCtxCeilingOverride installs (or clears) configured quality
// ceilings. Config is authoritative, so the override applies after all
// discovery layers. Same invalidation and version-guard semantics as
// SetContextWindowOverride.
func (r *ModelRegistry) SetQualityCtxCeilingOverride(fn QualityCtxCeilingOverride) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.qualityCeilingOverride = fn
	r.clearProfilesLocked()
}

// directModelInfoProvider is an optional provider capability that returns
// metadata for a specific model without relying on a full model-list scan.
// It is used as a resilience fallback when list queries fail or when the
// requested model name does not appear verbatim in the provider's tags list.
type directModelInfoProvider interface {
	ModelInfo(ctx context.Context, name string) (*ModelInfo, error)
}

// NewModelRegistry creates a ModelRegistry backed by the given provider
// resolver and fingerprint store. The static catalog is loaded from the
// embedded catalog.json at construction time. The fingerprint store may
// be nil if fingerprint enrichment is not available.
func NewModelRegistry(providers ProviderResolver, fpStore fingerprint.Store, opts ...ModelRegistryOption) (*ModelRegistry, error) {
	catData, err := loadCatalog()
	if err != nil {
		return nil, fmt.Errorf("provider: new model registry: %w", err)
	}

	r := &ModelRegistry{
		profiles:         make(map[ModelKey]*ModelProfile),
		catalog:          newStaticCatalog(catData),
		fpStore:          fpStore,
		providers:        providers,
		now:              time.Now,
		profileDeadlines: make(map[ModelKey]time.Time),
		readBackoff:      make(map[ModelKey]runtimeBackoff),
		budgetRemaining:  automaticProbeAllowance,
		budgetReported:   make(map[ModelKey]bool),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r, nil
}

// ErrModelNotFound reports that a provider answered its model listing and the
// model was not on it. Lookup, Refresh and LookupAny wrap it; a provider that
// could not be reached returns a different error, since it may come back (#856).
var ErrModelNotFound = errors.New("provider: model not found")

// modelNotFoundError keeps the message users already see while matching
// ErrModelNotFound.
type modelNotFoundError struct{ key ModelKey }

func (e modelNotFoundError) Error() string {
	return fmt.Sprintf("model %q not found on %q", e.key.Model, e.key.Provider)
}

func (modelNotFoundError) Unwrap() error { return ErrModelNotFound }

// ModelDetailError reports a failed per-model metadata request after a successful
// listing. Its cause retains the provider's HTTP status or transport error.
type ModelDetailError struct {
	Key ModelKey
	Err error
}

// Error describes the model and provider whose detail request failed.
func (e *ModelDetailError) Error() string {
	return fmt.Sprintf("query model %q from %q: %v", e.Key.Model, e.Key.Provider, e.Err)
}

// Unwrap returns the underlying detail request error.
func (e *ModelDetailError) Unwrap() error { return e.Err }

// Lookup returns the merged ModelProfile for a provider-qualified model key.
// Results are cached by ModelKey. The initial implementation returns the cached
// profile on cache hit; callers that need digest revalidation must use Refresh.
// A cached profile whose deadline has arrived (see WithEvidenceLog) is not
// returned: it is rebuilt, and publishing the rebuild replaces it and its deadline.
func (r *ModelRegistry) Lookup(ctx context.Context, key ModelKey) (*ModelProfile, error) {
	if cached, ok := r.cachedProfile(key); ok {
		return cached, nil
	}

	return r.buildProfile(ctx, key)
}

// cachedProfile returns a valid in-memory cached profile for key without
// performing any network or store I/O.
func (r *ModelRegistry) cachedProfile(key ModelKey) (*ModelProfile, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	cached, ok := r.profiles[key]
	deadline := r.profileDeadlines[key]
	r.mu.RUnlock()
	if ok && (deadline.IsZero() || r.now().Before(deadline)) {
		return cached, true
	}
	return nil, false
}

// cachedReviewProfiles takes a snapshot of usable profiles without a live
// listing. A bare selector limits the snapshot to one advertised model.
func (r *ModelRegistry) cachedReviewProfiles(providers map[string]bool, model string) map[ModelKey]*ModelProfile {
	now := r.now()
	profiles := make(map[ModelKey]*ModelProfile)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for key, p := range r.profiles {
		if !providers[key.Provider] || (model != "" && key.Model != model) {
			continue
		}
		if deadline := r.profileDeadlines[key]; deadline.IsZero() || now.Before(deadline) {
			profiles[key] = p
		}
	}
	return profiles
}

// toolCallSettledNoWithoutProbe reports whether tool_call for key is already
// definitively ruled out (or in an active cooldown) without sending any network
// probe (#847). It reads only explicit overrides and local evidence/probe state.
func (r *ModelRegistry) toolCallSettledNoWithoutProbe(ctx context.Context, key ModelKey, digest string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	override := r.capOverride
	r.mu.RUnlock()
	if override != nil {
		if tokens := override(key); len(tokens) > 0 {
			if caps, err := ParseCapsStrict(tokens); err == nil && caps != 0 {
				return !caps.Has(CapToolCall)
			}
		}
	}
	if r.evidenceStore != nil {
		view := r.readEvidence(ctx, key.Provider, []string{key.Model})
		if view == nil || view.unbound || view.failed {
			return false
		}
		reading := view.readings(key.Model, digest)[capabilityToolCall]
		if answer := readingAnswer(reading); answer != nil {
			return answer.State == fingerprint.CapProbeNo
		}
		if attemptHolds(reading.Attempt, view.now) {
			return true
		}
		if log, ok := r.evidenceStore.(automaticBackoff); ok && view.adapter == fingerprint.AdapterOpenAICompat {
			if until, err := log.ProbeRetryAt(ctx, key.Provider, view.endpoint, key.Model, view.now); err == nil && !until.IsZero() {
				return true
			}
		}
		return false
	}
	if r.capProbeStore != nil {
		row := r.capProbeRow(ctx, key)
		if row == nil {
			return false
		}
		probeDigest := digest
		if probeDigest == "" {
			probeDigest = key.String()
		}
		if row.Valid(probeDigest, r.now()) {
			return row.State == fingerprint.CapProbeNo || row.State == fingerprint.CapProbeInconclusive
		}
	}
	return false
}

// canEliminateAuthorStatically reports whether a qualified authoring candidate
// can already be proven unviable for req using only in-memory and local store
// state, with zero network requests (#847). Returning false is conservative:
// under SelfReviewRefuse, a candidate that cannot be eliminated locally is
// refused immediately rather than probed or downgraded.
func (r *ModelRegistry) canEliminateAuthorStatically(
	ctx context.Context,
	key ModelKey,
	req RoutingRequest,
	availableRAM float64,
	budget *TokenBudgetValidator,
	breakerOpen bool,
) bool {
	if breakerOpen {
		return true
	}
	if r == nil || r.providers == nil {
		return true
	}
	if _, err := r.providers.Resolve(key); err != nil {
		return true
	}
	if cached, ok := r.cachedProfile(key); ok {
		if availableRAM > 0 && cached.Resources.RAMRequired > availableRAM {
			return true
		}
		if req.RequiredCaps != 0 && !profileSatisfiesRequiredCaps(cached, req.RequiredCaps) {
			missing := req.RequiredCaps &^ cached.Caps
			if req.RequiredCaps.Has(CapInsert) && cached.SupportsFIM() {
				missing &^= CapInsert
			}
			if missing != CapToolCall || !r.canResolveToolCall() || r.toolCallSettledNoWithoutProbe(ctx, key, cached.Digest) {
				return true
			}
		}
		if budget != nil && budget.Validate(req, cached).Decision != BudgetOK {
			return true
		}
		return false
	}

	r.mu.RLock()
	override := r.capOverride
	contextOverride := r.contextOverride
	qualityCeilingOverride := r.qualityCeilingOverride
	r.mu.RUnlock()

	if override != nil {
		if tokens := override(key); len(tokens) > 0 {
			if caps, err := ParseCapsStrict(tokens); err == nil && caps != 0 {
				if req.RequiredCaps != 0 && !caps.Has(req.RequiredCaps) {
					return true
				}
			}
		}
	}
	if req.RequiredCaps.Has(CapToolCall) && r.toolCallSettledNoWithoutProbe(ctx, key, "") {
		return true
	}
	static := r.catalogProfileFor(ParseModelName(key.Model), nil)
	if static != nil && availableRAM > 0 && static.Resources.RAMRequired > availableRAM {
		return true
	}
	if contextOverride != nil {
		if ctxWin := contextOverride(key); ctxWin > 0 && budget != nil {
			synth := &ModelProfile{ContextWindow: ctxWin}
			if static != nil {
				synth.QualityCtxCeiling = static.QualityCtxCeiling
			}
			if qualityCeilingOverride != nil {
				if ceiling := qualityCeilingOverride(key); ceiling > 0 {
					synth.QualityCtxCeiling = ceiling
				}
			}
			if budget.Validate(req, synth).Decision != BudgetOK {
				return true
			}
		}
	}
	return false
}

// Refresh forces a re-merge for the given model key, bypassing the cache.
// Used when the caller knows or suspects the model has been updated.
func (r *ModelRegistry) Refresh(ctx context.Context, key ModelKey) (*ModelProfile, error) {
	r.invalidateProfile(key)

	return r.buildProfile(ctx, key)
}

// ResolveToolCall resolves the tri-state tool-call capability for a model
// key on demand. Precedence:
//  1. Explicit capability override -- authoritative in both directions
//     (declared set contains tool_call => yes, otherwise no), no probe.
//  2. Merged profile already carries CapToolCall (catalog/floor/runtime/
//     cached probe row) => yes, no probe.
//  3. Resolution disabled (no prober, or neither a probe store nor an
//     evidence log) => "" (unknown) -- the empty state is never a claim.
//  4. Active probe, singleflight-deduplicated per key: valid cached row
//     wins, otherwise probe, persist the verdict, and invalidate the
//     cached profile so the next Lookup re-merges.
//
// On a registry with an evidence log (WithEvidenceLog), step 4 reads and
// writes only the log, never capability_probes: a definitive answer in the log
// returns with no request; an inconclusive attempt still before its ExpiresAt
// (inclusive) returns inconclusive with no request, which is the 24-hour
// cooldown, 5 minutes for a check_failed attempt; otherwise the prober must
// implement fingerprint.CapabilityProber (else ""), and every row the check
// produced is appended in one call. When
// that append fails the rows are kept in memory for the registry's life and
// read beside the log, so this process (a singleflight follower and later
// callers included) still sees the result; ExplainToolCall marks it Unsaved,
// another process never sees it, and the write is not retried. A
// generation check (openai-compat's chat-stream-tools) spends the registry's
// fixed allowance of 2 requests the check sends, shared by every caller and
// never refilled; a refused check returns ErrAutomaticProbeBudgetExhausted and
// sends nothing. A check that returns gives back what it reserved and did not
// send; a check that panics spends its whole reservation, since a request may
// already have gone out. Native ollama-show checks spend none. A provider the binder
// does not resolve returns ErrEvidenceUnbound and a log that cannot be read
// ErrEvidenceUnreadable; neither starts a check, writes or reserves anything
// (a runtime metadata request may still have been made).
//
// A non-nil error means the probe was transient (network/auth); the state
// is "" and the prober's result is not persisted. On a log-bound registry a
// generation check that sent a request and then failed on the server's side
// (an HTTP 5xx, its own timeout, a broken, malformed or oversized reply), its
// caller still live, records one fingerprint.DetailCheckFailed attempt that
// holds off the next automatic check for fingerprint.CapProbeCheckFailedTTL,
// kept in memory like any row whose append fails; a 1xx-4xx status, a
// destination denial, a done caller or a check that sent nothing records
// nothing in shared evidence. With SharedStore.AutomaticProbeLog, sent
// 401, 403, 404 and 429 failures with a live caller separately suppress
// automatic tools checks for the same credential and model for five minutes.
func (r *ModelRegistry) ResolveToolCall(ctx context.Context, key ModelKey) (fingerprint.CapProbeState, error) {
	state, _, err := r.ResolveToolCallEvidence(ctx, key)
	return state, err
}

// ToolCallEvidence is the stored row behind a tool_call state that
// ResolveToolCallEvidence returns: the answer or attempt that settled it. The
// zero value means no row did: a fast path, the no-log path, a resolution that
// returned an error, or no row at all.
type ToolCallEvidence struct {
	// Detail is the row's detail as a bounded code, never a provider's text:
	// a fingerprint.Detail* value, DetailCredentialCooldown or "", and
	// "other" for anything else (the projection ExplainToolCall uses).
	Detail string
	// ExpiresAt is when the row stops counting: an inconclusive attempt's
	// cooldown end. Zero when the row has none.
	ExpiresAt time.Time
	// Known reports a recognized inconclusive reason or credential
	// cooldown. A native attempt records no reason and leaves it false.
	Known bool
}

// ResolveToolCallEvidence is ResolveToolCall that also returns the row that
// settled the state: the answer or attempt the check that just ran wrote
// (whether or not its append succeeded), or the answer, attempt or private
// retry marker already held. A singleflight follower gets its leader's
// evidence. States, errors, requests
// and writes are ResolveToolCall's; every path that settles with no row,
// including a failed check's original error, returns the zero evidence.
func (r *ModelRegistry) ResolveToolCallEvidence(ctx context.Context, key ModelKey) (fingerprint.CapProbeState, ToolCallEvidence, error) {
	r.syncGeneration(ctx)

	// 1. Explicit declaration is authoritative both directions. A rejected
	// override (non-canonical tokens / zero caps) is a no-op here exactly
	// as it is in merge(): fall through rather than fabricate a verdict.
	r.mu.RLock()
	override := r.capOverride
	r.mu.RUnlock()
	if override != nil {
		if tokens := override(key); len(tokens) > 0 {
			if caps, err := ParseCapsStrict(tokens); err == nil && caps != 0 {
				if caps.Has(CapToolCall) {
					return fingerprint.CapProbeYes, ToolCallEvidence{}, nil
				}
				return fingerprint.CapProbeNo, ToolCallEvidence{}, nil
			}
		}
	}

	// 2. Merged profile short-circuit (cache READ only; Lookup never probes).
	profile, err := r.Lookup(ctx, key)
	if err != nil {
		return "", ToolCallEvidence{}, err
	}
	if profile.Caps.Has(CapToolCall) {
		return fingerprint.CapProbeYes, ToolCallEvidence{}, nil
	}

	// 3. Resolution disabled: unknown is never a claim.
	if !r.canResolveToolCall() {
		return "", ToolCallEvidence{}, nil
	}

	// 4. Deduplicated slow path. The singleflight fn holds no registry
	// locks; invalidateProfile takes mu only briefly after probe IO.
	// Flight key length-prefixes the provider so arbitrary provider/model
	// bytes cannot produce the same composite key.
	// Follower semantics: the leader's ctx governs the probe; followers
	// block until the shared flight completes and receive its result even
	// if their own ctx was canceled meanwhile.
	flightKey := strconv.Itoa(len(key.Provider)) + ":" + key.Provider + key.Model
	// The flight's value is the state and its evidence, so a follower
	// shares the leader's.
	v, err, _ := r.capResolveGroup.Do(flightKey, func() (interface{}, error) {
		if r.evidenceStore != nil {
			state, evidence, err := r.resolveToolCallFromLog(ctx, key)
			return toolCallResolution{state, evidence}, err
		}
		state, err := r.resolveToolCallSlow(ctx, key)
		return toolCallResolution{state: state}, err
	})
	if err != nil {
		return "", ToolCallEvidence{}, err
	}
	res := v.(toolCallResolution)
	return res.state, res.evidence, nil
}

// toolCallResolution is the value ResolveToolCallEvidence's singleflight
// shares.
type toolCallResolution struct {
	state    fingerprint.CapProbeState
	evidence ToolCallEvidence
}

// setSlotAdmitter installs the admission gate live probes acquire
// through (nil disables gating). Called by NewRouter; the singleflight
// leader acquires exactly one permit per live probe, after the cached-row
// check misses, releasing it as soon as the probe returns.
//
// AT MOST ONE LIVE Router per registry (see the ModelRegistry doc):
// installing a second live Router's gate is unsupported -- probes led by
// one Router's callers would consume the other's permits, and closing
// either Router would fail probes admitted through its gate.
func (r *ModelRegistry) setSlotAdmitter(a slotAdmitter) {
	r.mu.Lock()
	r.admitter = a
	r.mu.Unlock()
}

// resolveToolCallSlow is the probe path behind ResolveToolCall's
// singleflight on a registry without an evidence log: cache check,
// admission, active probe, persistence, and profile-cache invalidation.
// Must not be called while holding r.mu.
func (r *ModelRegistry) resolveToolCallSlow(ctx context.Context, key ModelKey) (fingerprint.CapProbeState, error) {
	// The active probe is capability-probe traffic (#477); queryRuntime
	// below re-binds its own model-refresh purpose over this for its one
	// listing call.
	ctx, err := r.bindMetaPurpose(ctx, DestinationPurposeCapabilityProbe, key.Provider)
	if err != nil {
		return "", err
	}
	p, err := r.providers.Resolve(key)
	if err != nil {
		return "", err
	}
	runtimeInfo, err := r.queryRuntime(ctx, key)
	if err != nil {
		return "", err
	}
	spec, err := r.capProber(ctx, key, runtimeInfo, p)
	if err != nil {
		return "", err
	}
	if spec == nil || spec.Prober == nil {
		return "", nil
	}
	prober, ok := spec.Prober.(fingerprint.ToolCallProber)
	if !ok {
		return "", nil
	}

	// Cap-probe rows deliberately IGNORE spec.ModelDigest: the real factory
	// (providerbootstrap's fingerprintDigestForModel) synthesizes
	// "config-caps:<caps>" digests when the runtime digest is empty --
	// exactly the openai-compat case -- and the read side (capProbeCaps:
	// runtimeInfo.Digest fallback key.String()) can never reproduce that
	// value. Rows keyed by it would never merge into profiles, and
	// synthetic-digest negatives would dodge the digestless TTL cap below.
	// Using runtimeInfo.Digest with the key fallback keeps the write and
	// read digests byte-symmetric by construction.
	digest := capProbeDigest(key, runtimeInfo)
	backendID := key.Provider // EnsureProfile's existing backend_id convention

	// TestedAt orders concurrent store writes by when this resolution
	// observed the cache. Capture it before the read so an older slow probe
	// cannot finish last and overwrite a newer verdict.
	testedAt := time.Now()
	cached, cacheErr := r.capProbeStore.GetCapProbe(ctx, backendID, key.Model, capabilityToolCall)
	if cacheErr == nil && cached != nil && validCapProbeState(cached.State) && cached.Valid(digest, time.Now()) {
		return cached.State, nil
	}

	// Admission (#401): a live probe is a model call against a possibly
	// governed backend, so the singleflight leader acquires one permit --
	// AFTER the valid-row miss (cached verdicts never gate) and only
	// around the probe itself. Denied admission means no probe, no
	// writes, no release. Latency under saturation is queue wait plus the
	// probe; the queue is not FIFO (release broadcasts race) and the
	// leader's ctx governs the wait.
	r.mu.RLock()
	admitter := r.admitter
	r.mu.RUnlock()
	release := noopRelease
	if admitter != nil {
		var aErr error
		release, aErr = admitter.acquireSlot(ctx, key)
		if aErr != nil {
			return "", aErr
		}
	}
	// Inner closure scopes the permit to the probe alone: release fires
	// the moment ProbeToolCall returns (panic included), never spanning
	// persistence or invalidation. release is sync.Once-guarded upstream.
	outcome, err := func() (fingerprint.CapProbeOutcome, error) {
		defer release()
		return prober.ProbeToolCall(ctx, key.Model)
	}()
	if err != nil {
		// Transient/diagnostic: never persisted, never a claim.
		return "", err
	}
	if !validCapProbeState(outcome.State) {
		return "", fmt.Errorf("provider: probe tool_call %v returned invalid state %q", key, outcome.State)
	}

	// Expiry remains anchored after the probe so admission queueing and probe
	// latency do not consume the persisted verdict's TTL.
	completedAt := time.Now()
	row := fingerprint.CapProbe{
		BackendID:    backendID,
		ModelName:    key.Model,
		Capability:   capabilityToolCall,
		State:        outcome.State,
		ModelDigest:  digest,
		ProbeVersion: fingerprint.CurrentToolProbeVersion,
		TestedAt:     testedAt,
	}
	if outcome.TTL > 0 {
		row.ExpiresAt = completedAt.Add(outcome.TTL)
	}
	// Digestless negatives expire: a wedged "no" keyed only by name would
	// silently block usage until a manual reprobe. A real digest keeps the
	// prober-chosen TTL (ollama's curated "no" stays unbounded).
	if outcome.State == fingerprint.CapProbeNo && digest == key.String() {
		row.ExpiresAt = completedAt.Add(fingerprint.CapProbeDigestlessNoTTL)
	}
	// Persistence failure is non-fatal: the verdict stands for this caller.
	_ = r.capProbeStore.SaveCapProbe(ctx, row)

	if outcome.State == fingerprint.CapProbeYes {
		r.invalidateProfile(key)
	}
	return outcome.State, nil
}

func validCapProbeState(state fingerprint.CapProbeState) bool {
	switch state {
	case fingerprint.CapProbeYes, fingerprint.CapProbeNo, fingerprint.CapProbeInconclusive:
		return true
	default:
		return false
	}
}

// clearProfilesLocked invalidates all cached profiles and metadata on a
// policy or evidence change. A single-key refresh fences in-flight writes
// with the same counter but leaves other keys' backoffs in force.
func (r *ModelRegistry) clearProfilesLocked() {
	clear(r.profiles)
	clear(r.readBackoff)
	r.overrideVersion++
}

// invalidateProfile drops one cached profile so the next Lookup re-merges.
//
// It also bumps the shared policy version counter: a buildProfile in
// flight for this key may have read the store BEFORE the probe row was
// saved; without the bump its cache write would pass the version guard
// and re-cache the stale no-toolcall profile permanently (ResolveToolCall's
// row-hit fast path never invalidates, so it would never self-heal).
// Bumping fences those in-flight writes exactly like
// SetCapabilityOverride/SetCapabilityFloor do.
func (r *ModelRegistry) invalidateProfile(key ModelKey) {
	r.mu.Lock()
	delete(r.profiles, key)
	delete(r.readBackoff, key)
	r.overrideVersion++
	r.mu.Unlock()
}

// canResolveToolCall reports whether on-demand tool-call resolution is
// fully wired: a prober factory AND either the probe store or an evidence log.
func (r *ModelRegistry) canResolveToolCall() bool {
	return r != nil && r.capProber != nil && (r.capProbeStore != nil || r.evidenceStore != nil)
}

// capResolveLimit bounds distinct unresolved-key resolution jobs within
// one EnsureToolCallResolved call. With U distinct keys, immediately
// available admission, and uniform probe durations, latency is
// approximately ceil(U/4) x ~30s; admission queueing and concurrent
// callers may extend it. The bound is per invocation -- not process-,
// registry-, or backend-wide (admission is per ModelKey) -- and all four
// workers may be waiting in admission at once, delaying later runnable
// candidates: an accepted cold-path head-of-line ceiling.
const capResolveLimit = 4

// EnsureToolCallResolved resolves tool_call for candidate profiles that
// lack CapToolCall, returning a slice where probe-yes candidates are
// replaced by their refreshed profiles. Candidates are NEVER removed --
// probe-no/inconclusive/error entries are returned unchanged so the
// caller's RequiredCaps gate stays the single rejection point. The input
// slice and its profiles are never modified; replacements land in a copy.
// No-op (input returned as-is) when resolution is disabled or required
// does not include CapToolCall.
//
// Resolution is bounded-parallel across DISTINCT unresolved keys
// (capResolveLimit); singleflight remains the cross-caller dedup layer.
// Within one invocation, unresolved occurrences sharing a ModelKey use
// one resolution job and receive the same state or transient error.
// Transient failures are not retried within that invocation and are not
// persisted; a later invocation may retry. Candidate order, pointer
// behavior, input immutability, and diagnostic ordering match the former
// serial implementation exactly; probe timing/attempt counts for
// duplicate transient failures intentionally do not.
//
// The returned errors are per-candidate probe diagnostics labeled with
// the model key (transient failures: network, auth, ...), in candidate
// index order. They are diagnostics ONLY -- never a rejection signal;
// the affected candidates stay in the returned slice unchanged -- so
// operators can distinguish "probe failed (e.g. 401)" from "genuinely
// not tool-capable" when a route comes up empty. Callers thread them
// into the route-failure error.
func (r *ModelRegistry) EnsureToolCallResolved(ctx context.Context, profiles []*ModelProfile, required Capability) ([]*ModelProfile, []error) {
	r.syncGeneration(ctx)
	out, diagAt := r.ensureToolCallResolvedIndexed(ctx, profiles, required)
	var diags []error
	for _, d := range diagAt {
		if d != nil {
			diags = append(diags, d)
		}
	}
	return out, diags
}

// ensureToolCallResolvedIndexed is EnsureToolCallResolved with
// index-addressed diagnostics: diagAt[i] is candidate i's probe
// diagnostic or nil. Chain batching consumes this form to repartition
// per-entry diagnostics without re-deriving order. diagAt is nil on the
// disabled/no-required fast path (input returned as-is).
//
// On a log-bound registry (WithEvidenceLog) distinct keys resolve serially in
// first-occurrence order, so a faster worker cannot take the allowance's only
// reservation from an earlier candidate; without a log they resolve
// bounded-parallel (capResolveLimit). First-occurrence order is the order
// candidates reach the resolver, which is one of three: chain order between
// qualified chain entries; within a bare model name, LookupAny's
// provider-index order, which is the order providers were last refreshed into
// the index; and for a recommendation, sortProfiles' order (quality, then
// speed, then provider and model). That order is fixed before route scoring,
// so it is not the route score. On the log path a yes is applied only through
// the refreshed profile; there is no patch.
func (r *ModelRegistry) ensureToolCallResolvedIndexed(ctx context.Context, profiles []*ModelProfile, required Capability) ([]*ModelProfile, []error) {
	return r.ensureToolCallResolvedSkipping(ctx, profiles, required, nil)
}

// ensureToolCallResolvedSkipping is ensureToolCallResolvedIndexed with an
// optional predicate that skips live capability probes for matching profiles
// (used under SelfReviewRefuse so authoring models are never probed before
// refusal).
func (r *ModelRegistry) ensureToolCallResolvedSkipping(
	ctx context.Context,
	profiles []*ModelProfile,
	required Capability,
	skip func(*ModelProfile) bool,
) ([]*ModelProfile, []error) {
	if !r.canResolveToolCall() || !required.Has(CapToolCall) {
		return profiles, nil
	}
	out := make([]*ModelProfile, len(profiles))
	copy(out, profiles)

	// Phase 1: distinct unresolved keys, first-occurrence order. Jobs
	// launch from the ordered slice, never from map iteration.
	type capResolution struct {
		state fingerprint.CapProbeState
		err   error
	}
	var keys []ModelKey
	results := make(map[ModelKey]*capResolution)
	for _, p := range out {
		if p == nil || p.Caps.Has(CapToolCall) {
			continue
		}
		if skip != nil && skip(p) {
			continue
		}
		if _, seen := results[p.Key]; seen {
			continue
		}
		results[p.Key] = &capResolution{}
		keys = append(keys, p.Key)
	}
	if len(keys) == 0 {
		return out, nil
	}

	// Phase 2: bounded resolution, one job per distinct key. Workers
	// touch only their own capResolution (the map is not mutated after
	// phase 1) and never fail the group -- per-key outcomes are data.
	// A single distinct key resolves inline: no goroutine overhead for
	// the common warm/qualified-selector case. The log path is serial (see
	// the doc comment).
	if len(keys) == 1 || r.evidenceStore != nil {
		for _, key := range keys {
			res := results[key]
			res.state, res.err = r.ResolveToolCall(ctx, key)
		}
	} else {
		var g errgroup.Group
		g.SetLimit(capResolveLimit)
		for _, key := range keys {
			res := results[key]
			g.Go(func() error {
				res.state, res.err = r.ResolveToolCall(ctx, key)
				return nil
			})
		}
		_ = g.Wait() // joins every worker; no goroutine outlives the call
	}

	// Phase 3: serial replay in input order. Lookup/buildProfile stay
	// out of the concurrent phase, diagnostics land per occurrence at
	// their candidate index, and the lost-write fallback clones each
	// original occurrence.
	diagAt := make([]error, len(out))
	for i, p := range out {
		if p == nil || p.Caps.Has(CapToolCall) {
			continue
		}
		res, ok := results[p.Key]
		if !ok {
			continue
		}
		if res.err != nil {
			diagAt[i] = fmt.Errorf("resolve tool_call %s: %w", p.Key, res.err)
			continue
		}
		if res.state != fingerprint.CapProbeYes {
			continue
		}
		if refreshed, lErr := r.Lookup(ctx, p.Key); lErr == nil && refreshed.Caps.Has(CapToolCall) {
			out[i] = refreshed
			continue
		}
		if r.evidenceStore != nil {
			// The log path never patches: a bit outside the merge could grant
			// what an override withholds, and chat and stream come only from
			// the log's rows.
			continue
		}
		// The probe said yes but the refreshed profile lacks the bit --
		// e.g. SaveCapProbe failed (swallowed as non-fatal) so the merge
		// layer had no row to read. A lost store write must not erase the
		// verdict for this caller: patch a copy, never the caller's input.
		cp := *p
		cp.Caps |= CapToolCall
		out[i] = &cp
	}
	return out, diagAt
}

// LookupAny returns merged profiles for an unqualified model name across
// all providers that advertise it. Returns one ModelProfile per provider. A
// refused redirect stops the lookup even if another provider returned a match.
func (r *ModelRegistry) LookupAny(ctx context.Context, model string) ([]*ModelProfile, error) {
	providers, err := r.providers.ProvidersForModel(model)
	if err != nil {
		return nil, err
	}

	var profiles []*ModelProfile
	var firstErr error

	for _, p := range providers {
		key := ModelKey{Provider: p.Name(), Model: model}
		profile, lookupErr := r.Lookup(ctx, key)
		if lookupErr != nil {
			if errors.Is(lookupErr, ErrRedirectRefused) {
				return nil, lookupErr
			}
			// The model is not found only if every provider said so: one
			// unreachable provider is the error to report (#856).
			if firstErr == nil || (errors.Is(firstErr, ErrModelNotFound) && !errors.Is(lookupErr, ErrModelNotFound)) {
				firstErr = lookupErr
			}
			continue
		}
		profiles = append(profiles, profile)
	}

	if len(profiles) == 0 {
		return nil, fmt.Errorf("provider: lookup any %q: all providers failed: %w", model, firstErr)
	}

	return profiles, nil
}

// All returns merged profiles for every model across every registered
// provider. Individual lookup errors are skipped to provide best-effort
// results, but a refused redirect or a failure of every provider returns an error.
func (r *ModelRegistry) All(ctx context.Context) ([]*ModelProfile, error) {
	allProviders := r.providers.All()
	if len(allProviders) == 0 {
		return nil, nil
	}

	var profiles []*ModelProfile
	var providerErrors int

	for _, p := range allProviders {
		pctx, bindErr := r.bindMetaPurpose(ctx, DestinationPurposeModelRefresh, p.Name())
		if bindErr != nil {
			// Unadmitted provider: fail-closed skip with zero requests —
			// the sweep lists what the session may reach, nothing more.
			providerErrors++
			continue
		}
		models, err := p.Models(pctx)
		if errors.Is(err, ErrRedirectRefused) {
			return nil, err
		}
		if err != nil {
			providerErrors++
			continue
		}
		for _, mi := range models {
			key := ModelKey{Provider: p.Name(), Model: mi.Name}
			profile, err := r.Lookup(ctx, key)
			if errors.Is(err, ErrRedirectRefused) {
				return nil, err
			}
			if err != nil {
				continue
			}
			profiles = append(profiles, profile)
		}
	}

	if len(profiles) == 0 && providerErrors == len(allProviders) {
		return nil, fmt.Errorf("provider: model registry: all %d providers failed", providerErrors)
	}

	return profiles, nil
}

// Recommend returns a ranked list of model profiles matching the given
// criteria. Results are filtered by required capabilities and available
// RAM, then sorted by quality tier descending. The Router makes the
// final selection from this candidate list.
//
// When opts.RestrictToProvider is non-empty, Recommend builds the initial
// candidate set from only the named provider (via recommendSourceProfiles)
// rather than walking All() and filtering after probing unrelated providers.
// An unknown RestrictToProvider value surfaces as a provider resolution
// error rather than degrading silently to an empty result.
func (r *ModelRegistry) Recommend(ctx context.Context, opts RecommendOpts) ([]*ModelProfile, error) {
	all, err := r.recommendSourceProfiles(ctx, opts.RestrictToProvider)
	if err != nil {
		return nil, fmt.Errorf("provider: recommend: %w", err)
	}

	var candidates []*ModelProfile

	for _, p := range all {
		// Filter by required capabilities.
		if opts.RequiredCaps != 0 && (p.Caps&opts.RequiredCaps) != opts.RequiredCaps {
			continue
		}

		// Filter by RAM.
		if opts.AvailableRAM > 0 {
			ramNeeded := p.Resources.RAMRequired
			if opts.ContextSize > 0 {
				ramNeeded = p.Resources.RAMAtContext(opts.ContextSize)
			}
			if ramNeeded > opts.AvailableRAM {
				continue
			}
		}

		// Filter by context size.
		if opts.ContextSize > 0 && p.ContextWindow > 0 && p.ContextWindow < opts.ContextSize {
			continue
		}

		candidates = append(candidates, p)
	}

	// Sort by quality descending, then speed descending for ties.
	sortProfiles(candidates)

	return candidates, nil
}

// recommendSourceProfiles produces the initial profile set Recommend will
// filter and rank. When providerName is empty, it returns the cross-provider
// All() view. When non-empty, it scopes to that single provider instance —
// resolving and probing only that provider, so unrelated provider outages
// cannot break a scoped recommendation. An unknown providerName surfaces
// as a provider resolution error.
func (r *ModelRegistry) recommendSourceProfiles(ctx context.Context, providerName string) ([]*ModelProfile, error) {
	if providerName == "" {
		return r.All(ctx)
	}

	prov, err := r.providers.Resolve(ModelKey{Provider: providerName})
	if err != nil {
		return nil, fmt.Errorf("restricted provider %q: %w", providerName, err)
	}

	ctx, err = r.bindMetaPurpose(ctx, DestinationPurposeModelRefresh, providerName)
	if err != nil {
		return nil, fmt.Errorf("query models from restricted provider %q: %w", providerName, err)
	}
	models, err := prov.Models(ctx)
	if err != nil {
		return nil, fmt.Errorf("query models from restricted provider %q: %w", providerName, err)
	}

	profiles := make([]*ModelProfile, 0, len(models))
	for _, mi := range models {
		profile, lookupErr := r.Lookup(ctx, ModelKey{Provider: providerName, Model: mi.Name})
		if errors.Is(lookupErr, ErrRedirectRefused) {
			return nil, lookupErr
		}
		if lookupErr != nil {
			continue
		}
		profiles = append(profiles, profile)
	}
	return profiles, nil
}

// FIMConfigFor returns the local FIM policy for a given model, or nil if no
// stop-token or budget overrides are known. Capability detection is resolved
// separately from runtime model metadata.
func (r *ModelRegistry) FIMConfigFor(ctx context.Context, key ModelKey) (*FIMConfig, error) {
	profile, err := r.Lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	return profile.FIM, nil
}

type runtimeBackoff struct {
	info  *ModelInfo
	until time.Time
}

func (b runtimeBackoff) current(now time.Time) *ModelInfo {
	if now.Before(b.until) {
		return b.info
	}
	return nil
}

// rememberRuntimeLocked keeps just the selected model. queryRuntime can
// return a pointer into a fresh listing for every key in All.
func (r *ModelRegistry) rememberRuntimeLocked(key ModelKey, info ModelInfo) {
	const ttl = 5 * time.Second
	info.Capabilities = slices.Clone(info.Capabilities)
	until := r.now().Add(ttl)
	r.readBackoff[key] = runtimeBackoff{info: &info, until: until}

	// Release even idle entries. A refresh may have replaced this deadline
	// before the timer runs. Reads enforce the deadline independently.
	time.AfterFunc(ttl, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.readBackoff[key].until.Equal(until) {
			delete(r.readBackoff, key)
		}
	})
}

// buildProfile performs the model metadata merge for a model key and caches
// the result. The merge layers in order of ascending precedence are:
//  1. Static catalog: FIM policy, think_mode, quality/speed tiers, RAM estimates
//  2. Fingerprint: capability probing data, context, benchmarked observations
//     (its capabilities do not count with WithEvidenceLog)
//  3. Runtime: context_window, parameter_size, quant_level, digest (freshest)
//  4. Config: explicit per-model overrides
func (r *ModelRegistry) buildProfile(ctx context.Context, key ModelKey) (*ModelProfile, error) {
	// Snapshot policy hooks and their shared version before any provider IO.
	// FIRST so the policy a single buildProfile applies is fixed at start,
	// and the cache write at the end can detect any concurrent
	// any policy setter (all bump the shared version counter). Reading
	// later (after slow IO like queryRuntime) would shrink the visible
	// TOCTOU window but also leave the same race against the cache write
	// itself; reading first keeps the contract simple: one buildProfile ->
	// one policy version.
	r.mu.RLock()
	override := r.capOverride
	floor := r.capFloor
	thinkOverride := r.thinkOverride
	contextOverride := r.contextOverride
	qualityCeilingOverride := r.qualityCeilingOverride
	overrideVer := r.overrideVersion
	backoff := r.readBackoff[key]
	rejectionHook := r.rejectionHook
	r.mu.RUnlock()

	// Read the log before the provider call: the snapshot's digest filter comes
	// from the runtime afterward, and a write during that call moves the generation
	// past this snapshot, which keeps the result from being published.
	log := r.readEvidence(ctx, key.Provider, []string{key.Model})

	// Retry the log on every miss. Only reuse metadata while the store
	// remains unreadable, never after recovery or a policy change.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var runtimeInfo *ModelInfo
	if saved := backoff.current(r.now()); saved != nil {
		if _, unreadable := r.evidenceUnchanged(ctx, log); unreadable {
			runtimeInfo = saved
		}
	}
	reused := runtimeInfo != nil
	if !reused {
		var err error
		runtimeInfo, err = r.queryRuntime(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("provider: lookup %v: %w", key, err)
		}
	}

	// Layer 2: Static catalog match.
	parsed := ParseModelName(key.Model)
	staticProfile := r.catalogProfileFor(parsed, runtimeInfo)

	// Layer 3: Fingerprint enrichment.
	fpProfile := r.fingerprintProfile(ctx, key, runtimeInfo)

	// Capabilities: READ ONLY -- never probes. Without the log a valid cached
	// "yes" cap-probe row ORs CapToolCall into the profile. With it the
	// precedence core decides the whole mask from this snapshot's view, the
	// same override and floor, and the live facts (ExplainEvidence), so a
	// checked no beats a catalog, type or runtime yes. Computed here (not in
	// merge) so merge stays IO-free and applies exactly what this buildProfile
	// observed.
	var capProbeCaps Capability
	var decided *Capability
	if log != nil {
		yes, _, _ := CapabilityMasks(r.logCapabilityFacts(log, key, runtimeInfo, staticProfile, override, floor))
		decided = &yes
	} else {
		capProbeCaps = r.capProbeCaps(ctx, key, runtimeInfo)
	}

	// Merge layers using the (override, floor, rejectionHook) snapshot
	// taken at function entry.
	profile := r.merge(key, runtimeInfo, staticProfile, fpProfile, parsed, override, floor, thinkOverride, contextOverride, qualityCeilingOverride, rejectionHook, capProbeCaps, decided)

	// Cache the result iff the override snapshot and the log's generation are
	// still current. The generation is store I/O, so it is read before the lock.
	deadline := log.deadline(key.Model, runtimeDigest(runtimeInfo))
	unchanged, unreadable := r.evidenceUnchanged(ctx, log)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.overrideVersion == overrideVer && unreadable && !reused && runtimeInfo != nil {
		r.rememberRuntimeLocked(key, *runtimeInfo)
	}
	if r.overrideVersion == overrideVer && unchanged && !reused {
		delete(r.readBackoff, key)
		r.profiles[key] = profile
		if deadline.IsZero() {
			delete(r.profileDeadlines, key)
		} else {
			r.profileDeadlines[key] = deadline
		}
	}
	r.mu.Unlock()

	return profile, nil
}

// catalogProfileFor resolves the static-catalog profile for a parsed model
// name through the catalog ladder Catalog.ProfileFor applies, with the
// runtime-reported family as the hint. Returns nil when the catalog knows
// nothing about the model.
func (r *ModelRegistry) catalogProfileFor(parsed ParsedModel, runtimeInfo *ModelInfo) *ModelProfile {
	hint := ""
	if runtimeInfo != nil {
		hint = runtimeInfo.Family
	}
	return r.catalog.profileFor(parsed, hint)
}

// ToolCallExplanation is read-only provenance for one model's tool_call
// capability, consumed by Golem diagnostics and eligibility checks.
// Deliberately narrow -- not a general provenance API.
type ToolCallExplanation struct {
	Caps     Capability
	Has      bool
	Source   string                    // "explicit" | "catalog" | "runtime" | "probe" | "unknown" — configio.probeDurable matches these literals; keep in sync
	State    fingerprint.CapProbeState // cached probe state, "" if none
	TestedAt time.Time                 // zero when no probe row
	Valid    bool                      // cached probe matches current identity/version and is unexpired
	// Unsaved: the answer or attempt behind State was never stored. Its check
	// completed but the evidence log append failed, so the registry serves it
	// for its own life only and another process or a restart never sees it.
	Unsaved bool
	// EvidenceUnreadable: on a registry with an evidence log, this
	// explanation's read of the log failed, so it carries no log-derived fact
	// and a stored answer may be hidden behind what it shows. Always false
	// without a log, and for an explicit list, which reads nothing.
	EvidenceUnreadable bool
}

// ExplainToolCall reports where a model's tool_call bit comes from (or why it
// is absent). READ-ONLY: it consults the explicit override, a fresh projection
// of current runtime/static/fingerprint knowledge, and the cap-probe cache --
// it never triggers an active probe or writes either profile store. Precedence
// mirrors ResolveToolCall / merge():
//  1. explicit override => "explicit" (present or absent per the declared set).
//  2. fresh projection carries CapToolCall => catalog / probe / runtime,
//     distinguished by re-running the pure catalog lookup, cached-row
//     validation, and the fresh read-only projection.
//  3. projection lacks tool_call but a recognized probe row exists => "probe".
//  4. otherwise => "unknown".
//
// For non-explicit sources, State, TestedAt, and Valid are populated whenever a
// cap-probe row exists so callers can distinguish stale verdicts. With
// WithEvidenceLog the provenance comes from the log, not cap-probe rows, and
// Caps and Has from the precedence core merge uses there (ExplainEvidence), so
// a checked no beats a catalog, type or runtime yes. A live provider no has
// Source "runtime" even when State and TestedAt describe an older inconclusive
// check. This path runs no merge and reads no fingerprint store; a failed log
// read sets EvidenceUnreadable.
func (r *ModelRegistry) ExplainToolCall(ctx context.Context, key ModelKey) (ToolCallExplanation, error) {
	r.syncGeneration(ctx)

	// 1. Explicit override is authoritative in both directions.
	r.mu.RLock()
	override := r.capOverride
	r.mu.RUnlock()
	if override != nil {
		if tokens := override(key); len(tokens) > 0 {
			if caps, err := ParseCapsStrict(tokens); err == nil && caps != 0 {
				return ToolCallExplanation{
					Caps:   caps,
					Has:    caps.Has(CapToolCall),
					Source: "explicit",
				}, nil
			}
		}
	}

	runtimeInfo, err := r.queryRuntime(ctx, key)
	if err != nil {
		return ToolCallExplanation{}, err
	}
	if r.evidenceStore != nil {
		return r.explainToolCallFromLog(ctx, key, runtimeInfo)
	}
	// Projection and provenance share one row/time snapshot so a concurrent
	// expiry or replacement cannot turn a probe bit into a runtime claim.
	row := r.capProbeRow(ctx, key)
	now := time.Now()
	probeYes, known := legacyProbeBits(row, capProbeDigest(key, runtimeInfo), now)
	facts := r.projectListedModel(ctx, key, *runtimeInfo, probeYes, known, nil, r.snapshotListedProjectionPolicy())
	if err := ctx.Err(); err != nil {
		return ToolCallExplanation{}, err
	}

	exp := ToolCallExplanation{Caps: facts.Caps, Has: facts.Caps.Has(CapToolCall)}
	if row != nil {
		exp.State = row.State
		exp.TestedAt = row.TestedAt
		exp.Valid = row.Valid(capProbeDigest(key, runtimeInfo), now)
	}

	if exp.Has {
		// Distinguish catalog vs probe vs runtime for a present bit. The catalog
		// lookup is a pure in-memory read (no probe); if the catalog profile
		// carries tool_call, that is the source.
		parsed := ParseModelName(key.Model)
		if static := r.catalogProfileFor(parsed, runtimeInfo); static != nil && static.Caps.Has(CapToolCall) {
			exp.Source = "catalog"
			return exp, nil
		}
		// "probe" only when the row is the one the merge layer would actually
		// honor: a VALID "yes" (same digest + probe version, unexpired). A stale
		// yes row cannot be the source of a live bit -- that came from floor /
		// fingerprint / runtime -- so gate on Valid() exactly like capProbeCaps,
		// using the identical digest fallback (runtimeInfo.Digest -> key.String()).
		if row != nil && row.State == fingerprint.CapProbeYes && exp.Valid {
			exp.Source = "probe"
			return exp, nil
		}
		// The fresh projection proved a remaining floor/fingerprint/runtime bit.
		exp.Source = "runtime"
		return exp, nil
	}

	// Bit absent: a probe row (no/inconclusive) is still a "probe" source so
	// operators can see the verdict that blocked it.
	if row != nil {
		exp.Source = "probe"
		return exp, nil
	}
	exp.Source = "unknown"
	return exp, nil
}

// capProbeDigest returns the digest a cap-probe row is keyed by: the runtime
// content digest, or key.String() when the runtime is digestless (the
// openai-compat case). Write side (resolveToolCallSlow) and read sides
// (capProbeCaps, ExplainToolCall) MUST agree byte-for-byte, so the convention
// lives in one place.
func capProbeDigest(key ModelKey, runtimeInfo *ModelInfo) string {
	if runtimeInfo != nil && runtimeInfo.Digest != "" {
		return runtimeInfo.Digest
	}
	return key.String()
}

// capProbeRow reads a valid-state persisted tool-call probe row for a key, or
// nil when the store is absent, has no row, or contains a corrupt state. Uses
// the same digest-agnostic read the merge layer uses: stale rows are returned so
// callers can surface State/TestedAt; identity validity is the caller's concern.
// Pure cache read.
func (r *ModelRegistry) capProbeRow(ctx context.Context, key ModelKey) *fingerprint.CapProbe {
	if r.capProbeStore == nil {
		return nil
	}
	row, err := r.capProbeStore.GetCapProbe(ctx, key.Provider, key.Model, capabilityToolCall)
	if err != nil || row == nil || !validCapProbeState(row.State) {
		return nil
	}
	return row
}

func (r *ModelRegistry) fingerprintProfile(ctx context.Context, key ModelKey, runtimeInfo *ModelInfo) *fingerprint.Profile {
	return r.fingerprintProfileMode(ctx, key, runtimeInfo, r.fpReadOnly)
}

// fingerprintProfileMode is fingerprintProfile with the profiling switch
// explicit. readOnly=true NEVER calls EnsureProfile -- no probing, no
// fingerprint-store writes -- regardless of how the registry was built.
// The projection path forces readOnly=true. Prober-factory CONSTRUCTION
// is assumed I/O-free (it builds clients and digests; EnsureProfile is
// where probing happens), as required by FingerprintProberFactory's contract.
func (r *ModelRegistry) fingerprintProfileMode(ctx context.Context, key ModelKey, runtimeInfo *ModelInfo, readOnly bool) *fingerprint.Profile {
	if r.fpStore == nil {
		return nil
	}

	modelDigest := ""
	if r.fpProberFactory != nil {
		if p, err := r.providers.Resolve(key); err == nil {
			spec, err := r.fpProberFactory(ctx, key, runtimeInfo, p)
			if err == nil && spec != nil {
				modelDigest = spec.ModelDigest
				if modelDigest == "" && runtimeInfo != nil {
					modelDigest = runtimeInfo.Digest
				}
				if modelDigest == "" {
					modelDigest = key.String()
				}
				// A log-bound registry never profiles from a lookup; stored
				// profiles are still validated below exactly as without it.
				if !readOnly && r.evidenceStore == nil && spec.Prober != nil {
					probeCtx, bindErr := r.bindMetaPurpose(ctx, DestinationPurposeCapabilityProbe, key.Provider)
					if bindErr == nil {
						profile, err := fingerprint.NewProfiler(r.fpStore, spec.Prober).EnsureProfile(probeCtx, key.Provider, key.Model, modelDigest)
						if err == nil {
							return profile
						}
					}
				}
			}
		}
	}

	fpProfile, _ := r.fpStore.Get(ctx, key.Provider, key.Model)
	if (readOnly || modelDigest != "") && !currentFingerprintProfile(fpProfile, modelDigest) {
		return nil
	}
	// Ignore errors -- fingerprint is optional enrichment.
	return fpProfile
}

func currentFingerprintProfile(profile *fingerprint.Profile, modelDigest string) bool {
	return profile != nil && modelDigest != "" && profile.ModelDigest == modelDigest && profile.ProfileVersion >= fingerprint.CurrentProfileVersion
}

// capProbeCaps reads the persisted tool-call probe verdict for a key and
// returns the capability bits it contributes to the merge (CapToolCall for
// a valid "yes" row, zero otherwise). The no-log path only: with the evidence
// log the precedence core decides the mask. Pure cache read; never probes.
func (r *ModelRegistry) capProbeCaps(ctx context.Context, key ModelKey, runtimeInfo *ModelInfo) Capability {
	digest := capProbeDigest(key, runtimeInfo)
	row := r.capProbeRow(ctx, key)
	if row == nil {
		return 0
	}
	if row.State == fingerprint.CapProbeYes && row.Valid(digest, time.Now()) {
		return CapToolCall
	}
	return 0
}

// queryRuntime asks the provider for model information by resolving the
// provider and scanning its model list.
func (r *ModelRegistry) queryRuntime(ctx context.Context, key ModelKey) (*ModelInfo, error) {
	p, err := r.providers.Resolve(key)
	if err != nil {
		return nil, err
	}
	ctx, err = r.bindMetaPurpose(ctx, DestinationPurposeModelRefresh, key.Provider)
	if err != nil {
		return nil, fmt.Errorf("query models from %q: %w", key.Provider, err)
	}
	direct, _ := p.(directModelInfoProvider)

	models, err := p.Models(ctx)
	if err != nil {
		if direct != nil && !errors.Is(err, ErrRedirectRefused) {
			detail, detailErr := direct.ModelInfo(ctx, key.Model)
			if errors.Is(detailErr, ErrRedirectRefused) {
				return nil, detailErr
			}
			if detailErr == nil {
				return detail, nil
			}
		}
		return nil, fmt.Errorf("query models from %q: %w", key.Provider, err)
	}

	for i := range models {
		if models[i].Name == key.Model {
			return &models[i], nil
		}
	}
	if direct != nil {
		detail, err := direct.ModelInfo(ctx, key.Model)
		if err == nil {
			return detail, nil
		}
		if code, ok := httpStatusCode(err); ok && code == http.StatusNotFound {
			return nil, modelNotFoundError{key: key}
		}
		return nil, &ModelDetailError{Key: key, Err: err}
	}
	if models == nil {
		// The response had no listing key: not a listing (see
		// Provider.Models), so the model's absence from it proves nothing.
		return nil, fmt.Errorf("query models from %q: the response carried no model listing", key.Provider)
	}

	return nil, modelNotFoundError{key: key}
}

// merge combines runtime, static, fingerprint, and config data into a single
// ModelProfile. Precedence (lowest to highest):
//   - Static catalog: FIM policy, think_mode, quality/speed tiers, RAM estimates
//   - Fingerprint: capability probing data (not counted on the log path),
//     benchmarked resource observations
//   - Runtime: context_window, dimensions, parameter_size, quant_level (freshest)
//   - Config: explicit per-model overrides
//
// decided is nil without the evidence log, and every layer ORs or replaces
// capabilities as below. On the log path it is the precedence core's yes mask,
// written to Caps last, after the override; every other field is merged as
// without the log.
func (r *ModelRegistry) merge(
	key ModelKey,
	runtime *ModelInfo,
	static *ModelProfile,
	fp *fingerprint.Profile,
	parsed ParsedModel,
	override CapabilityOverride,
	floor CapabilityFloor,
	thinkOverride ThinkOverride,
	contextOverride ContextWindowOverride,
	qualityCeilingOverride QualityCtxCeilingOverride,
	rejectionHook OverrideRejectionHook,
	capProbeCaps Capability,
	decided *Capability,
) *ModelProfile {
	profile := &ModelProfile{
		Key:       key,
		Name:      key.Model,
		Provider:  key.Provider,
		Source:    SourceMerged,
		UpdatedAt: time.Now(),
	}

	// Start with static catalog (lowest precedence).
	if static != nil {
		profile.Family = static.Family
		profile.FIM = static.FIM
		profile.ThinkMode = static.ThinkMode
		profile.ThinkTags = static.ThinkTags
		profile.Quality = static.Quality
		profile.Speed = static.Speed
		profile.Caps = static.Caps
		profile.Dimensions = static.Dimensions
		profile.Resources = static.Resources

		if static.ContextWindow > 0 {
			profile.ContextWindow = static.ContextWindow
		}

		// The trained context (#479). Only the catalog and the config
		// override (applied after all discovery layers) write it: fingerprint
		// and runtime layers carry no trained-length signal.
		profile.QualityCtxCeiling = static.QualityCtxCeiling
	}

	// Capability floor (lowest precedence, OR-merge). Guarantees baseline
	// caps for providers that expose no capability metadata without the
	// REPLACE override's erasure semantics. Invalid tokens are dropped
	// wholesale with the rejection hook fired — a floor must never zero,
	// shrink, or partially apply to the profile. Passed in by buildProfile
	// (not read from r) for the same TOCTOU reason as the override.
	if floor != nil {
		if floorTokens := floor(key); len(floorTokens) > 0 {
			floorCaps, err := ParseCapsStrict(floorTokens)
			switch {
			case err != nil:
				if rejectionHook != nil {
					rejectionHook(key, floorTokens, err)
				}
			case floorCaps != 0:
				profile.Caps |= floorCaps
			}
		}
	}

	// Apply fingerprint enrichment (medium precedence).
	if fp != nil {
		fpCaps := parseCaps(fp.Capabilities)
		if fpCaps != 0 {
			profile.Caps |= fpCaps
		}
		if fp.PeakMemoryMB > 0 {
			// Fingerprint observed actual memory -- more accurate than catalog estimate.
			observedGB := float64(fp.PeakMemoryMB) / 1024.0
			if observedGB > profile.Resources.RAMRequired {
				profile.Resources.RAMRequired = observedGB
			}
		}
		if fp.EffectiveContext > 0 {
			profile.ContextWindow = fp.EffectiveContext
		}
	}

	// Cap-probe verdict (read-only layer, computed by buildProfile). OR-only
	// like the floor; the REPLACE override below still wins both directions.
	profile.Caps |= capProbeCaps

	// Apply runtime data (highest precedence).
	if runtime != nil {
		if runtime.Family != "" && profile.Family == "" {
			profile.Family = strings.ToLower(runtime.Family)
		}
		if runtime.ParameterSize != "" {
			profile.Resources.ParameterSize = runtime.ParameterSize
		}
		if runtime.QuantLevel != "" {
			profile.Resources.QuantLevel = runtime.QuantLevel
		}
		if runtime.ContextWindow > 0 {
			profile.ContextWindow = runtime.ContextWindow
		}
		if runtime.Digest != "" {
			profile.Digest = runtime.Digest
		}
		if runtime.Template != "" {
			profile.Template = runtime.Template
		}

		// Merge runtime capabilities.
		rtCaps := parseCaps(runtime.Capabilities)
		if rtCaps != 0 {
			profile.Caps |= rtCaps
		}
		if runtime.Template != "" {
			if templateUsesSuffix(runtime.Template) {
				profile.Caps |= CapInsert
			} else {
				profile.Caps &^= CapInsert
			}
		}
	}

	if contextOverride != nil {
		if configured := contextOverride(key); configured > 0 {
			profile.ContextWindow = configured
		}
	}
	if qualityCeilingOverride != nil {
		if configured := qualityCeilingOverride(key); configured > 0 {
			profile.QualityCtxCeiling = configured
		}
	}

	// Dynamic inference fallback for unknown models.
	if static == nil {
		inferred := inferProfile(runtime)
		if inferred != nil {
			if profile.FIM == nil {
				profile.FIM = inferred.FIM
			}
			if profile.ThinkMode == ThinkNone {
				profile.ThinkMode = inferred.ThinkMode
			}
			if profile.Quality == TierBasic && inferred.Quality > TierBasic {
				profile.Quality = inferred.Quality
			}
			if profile.Speed == TierBasic && inferred.Speed > TierBasic {
				profile.Speed = inferred.Speed
			}
		}

		// Estimate resources if catalog didn't provide them.
		if profile.Resources.RAMRequired == 0 && runtime != nil {
			profile.Resources = estimateResources(runtime.ParameterSize, runtime.QuantLevel)
			profile.Resources.ParameterSize = runtime.ParameterSize
			profile.Resources.QuantLevel = runtime.QuantLevel
		}
	}

	// Set family from parsed name if still empty.
	if profile.Family == "" {
		profile.Family = parsed.NormalizedFamily()
	}

	// Config capability override (final precedence). A non-nil, non-empty
	// result that parses to a non-zero bitmask REPLACES the merged Caps
	// wholesale — this is the escape hatch the design contract guarantees,
	// e.g. ["chat", "stream"] genuinely removes CapGenerate even if the
	// static catalog or runtime template detection claims it.
	//
	// Three corner cases are deliberately ignored rather than applied:
	//   1. Non-nil but empty slice — would silently zero out the profile.
	//      Treated as anomaly; keep merged caps and skip the replace.
	//   2. Non-canonical tokens (catalog aliases like "completion" or
	//      "insert"-as-FIM-shorthand) — these would silently expand to
	//      multiple bits and defeat the REPLACES contract. ParseCapsStrict
	//      rejects them; on error we keep merged caps and skip the replace.
	//   3. Non-empty slice that parses to zero (theoretically reachable
	//      only via a programmatic bypass) — same crippling hazard as
	//      case 1. Refuse the replacement rather than zero the profile.
	//
	// ParseCapsStrict (canonical-only) is used here so the parser at the
	// apply site matches the parser at the validation site (config.validate
	// also routes through ParseCapsStrict). Using lenient parseCaps would
	// re-introduce alias expansion for tokens like "insert" (single bit
	// under strict, three bits under lenient), reopening the contract gap
	// that motivated the canonical-only split in the first place.
	//
	// The override is passed in by buildProfile (not read here from r)
	// so the merge applies the SAME override the caller version-checks
	// at cache-write time. Reading r.capOverride here would reintroduce
	// the TOCTOU window SetCapabilityOverride's version counter exists
	// to close.
	if override != nil {
		if cfgCaps := override(key); len(cfgCaps) > 0 {
			parsedCaps, err := ParseCapsStrict(cfgCaps)
			switch {
			case err != nil:
				// Non-canonical tokens (e.g. catalog aliases that would
				// expand to multiple bits) — fire the rejection hook so
				// the operator can see the misconfiguration. Without this
				// signal the drop is silent and the only symptom is router
				// decisions that don't match the config.
				if rejectionHook != nil {
					rejectionHook(key, cfgCaps, err)
				}
			case parsedCaps != 0:
				profile.Caps = parsedCaps
			}
		}
	}

	// The log path's decision (ExplainEvidence) is the last write to Caps. It
	// already honors the override above, so the two never disagree.
	if decided != nil {
		profile.Caps = *decided
		profile.capsDecided = true
	}

	// Config think override (final precedence, #220). Per-field REPLACE:
	// a nil pointer keeps the merged value; non-nil replaces it. Unlike
	// capabilities there is no parse step to reject — config.validate
	// already rejected bad enum strings at load time. Passed in by
	// buildProfile (not read from r) for the same TOCTOU reason as the
	// capability override. Touches ThinkMode/ThinkTags only — never Caps.
	if thinkOverride != nil {
		if mode, tags := thinkOverride(key); mode != nil || tags != nil {
			if mode != nil {
				profile.ThinkMode = *mode
			}
			if tags != nil {
				tagsCopy := *tags
				profile.ThinkTags = &tagsCopy
			}
		}
	}

	return profile
}

// inferProfile generates a basic ModelProfile from runtime model info for
// models not found in the static catalog. It uses heuristics based on
// family name patterns and capabilities.
func inferProfile(info *ModelInfo) *ModelProfile {
	if info == nil {
		return nil
	}

	p := &ModelProfile{}

	// Infer think mode from family patterns.
	family := strings.ToLower(info.Family)
	switch {
	case strings.Contains(family, "deepseek") && strings.Contains(family, "r1"):
		p.ThinkMode = ThinkAlways
	case strings.HasPrefix(family, "qwen3") || strings.HasPrefix(family, "gemma3"):
		p.ThinkMode = ThinkToggle
	default:
		p.ThinkMode = ThinkAuto // safe default for unknown models
	}

	// Estimate quality tier from parameter count.
	paramCount := parseParamCount(info.ParameterSize)
	switch {
	case paramCount >= 30:
		p.Quality = TierGreat
		p.Speed = TierBasic // slow
	case paramCount >= 7:
		p.Quality = TierGood
		p.Speed = TierGood // medium
	default:
		p.Quality = TierBasic
		p.Speed = TierGreat // fast
	}

	return p
}

// estimateResources estimates RAM requirements from parameter size and
// quantization level for models not in the catalog.
//
// RAM formula: bytes_per_param * param_count_billions * 1.2 (overhead for
// KV cache and runtime buffers).
//
// Quantization multipliers (bytes per parameter):
//   - Q4_K_M: ~0.55
//   - Q8_0:   ~1.0
//   - FP16:   ~2.0
//   - Default: ~0.55 (most Ollama models are Q4)
func estimateResources(paramSize, quantLevel string) ResourceProfile {
	paramCount := parseParamCount(paramSize) // billions
	if paramCount == 0 {
		return ResourceProfile{}
	}

	bytesPerParam := quantBytesPerParam(quantLevel)
	const overhead = 1.2

	ramGB := paramCount * bytesPerParam * overhead
	recommendedGB := ramGB * 1.3

	return ResourceProfile{
		ParameterSize:  paramSize,
		QuantLevel:     quantLevel,
		RAMRequired:    math.Round(ramGB*10) / 10,
		RAMRecommended: math.Round(recommendedGB*10) / 10,
	}
}

// parseParamCount extracts the numeric parameter count in billions from
// strings like "8B", "70B", "8x7b", "3.8B", "137M".
func parseParamCount(s string) float64 {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0
	}

	// Handle MoE format: "8x7b" -> 56
	if idx := strings.Index(s, "x"); idx > 0 {
		experts, _ := strconv.ParseFloat(s[:idx], 64)
		rest := strings.TrimSuffix(s[idx+1:], "b")
		perExpert, _ := strconv.ParseFloat(rest, 64)
		if experts > 0 && perExpert > 0 {
			return experts * perExpert
		}
	}

	// Handle millions: "137M" -> 0.137
	if strings.HasSuffix(s, "m") {
		val, err := strconv.ParseFloat(strings.TrimSuffix(s, "m"), 64)
		if err == nil {
			return val / 1000.0
		}
	}

	// Handle billions: "8B", "3.8B", "70B"
	s = strings.TrimSuffix(s, "b")
	val, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return val
}

// quantBytesPerParam returns the approximate bytes per parameter for a
// given quantization level.
func quantBytesPerParam(quant string) float64 {
	quant = strings.ToLower(strings.TrimSpace(quant))
	switch {
	case strings.HasPrefix(quant, "q4"):
		return 0.55
	case strings.HasPrefix(quant, "q5"):
		return 0.7
	case strings.HasPrefix(quant, "q6"):
		return 0.8
	case strings.HasPrefix(quant, "q8"):
		return 1.0
	case quant == "fp16" || quant == "f16":
		return 2.0
	case quant == "fp32" || quant == "f32":
		return 4.0
	default:
		return 0.55 // default to Q4 (most common on Ollama)
	}
}

// sortProfiles sorts profiles by quality descending, then speed descending,
// then provider and model name ascending, so exact ties land the same way on
// every run although the input starts from map iteration.
func sortProfiles(profiles []*ModelProfile) {
	sort.Slice(profiles, func(i, j int) bool {
		a, b := profiles[i], profiles[j]
		if a.Quality != b.Quality {
			return a.Quality > b.Quality
		}
		if a.Speed != b.Speed {
			return a.Speed > b.Speed
		}
		if a.Key.Provider != b.Key.Provider {
			return a.Key.Provider < b.Key.Provider
		}
		return a.Key.Model < b.Key.Model
	})
}
