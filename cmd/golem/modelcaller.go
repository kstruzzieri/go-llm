package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// chatStreamer is the minimal slice of *provider.RoutePlan the caller needs;
// mirrors agent.planExecutor (which is unexported, so we redeclare it here).
type chatStreamer interface {
	ExecuteChatStream(ctx context.Context, fn func(provider.ChatResponse) error) error
	Outcome() *provider.RouteOutcome
}

// observedWriteTimeout bounds passive real-run capability observation writes
// so a contended SQLite store cannot stall a completed turn.
const observedWriteTimeout = 1 * time.Second

// observedEvidenceRecorder records passive capability evidence and per-account
// model_access from completed or refused real model calls using the bundle's
// materialized effective config (post-URL-override, post-credential-resolution).
// All fields are immutable after construction, so record is safe for concurrent
// use across dispatched child agents.
type observedEvidenceRecorder struct {
	store fingerprint.EvidenceStore
	cfg   *config.Config
}

func newObservedEvidenceRecorder(store fingerprint.EvidenceStore, eff *providerbootstrap.Effective) *observedEvidenceRecorder {
	if store == nil || eff == nil {
		return nil
	}
	return newObservedEvidenceRecorderForConfig(store, eff.Config())
}

func newObservedEvidenceRecorderForConfig(store fingerprint.EvidenceStore, cfg *config.Config) *observedEvidenceRecorder {
	if store == nil || cfg == nil {
		return nil
	}
	return &observedEvidenceRecorder{store: store, cfg: cfg}
}

// record files what one executed plan proved or was refused. plan supplies the
// executed model's live content digest (executedDigest), outcome the provider
// and model the request reached.
func (r *observedEvidenceRecorder) record(plan chatStreamer, outcome *provider.RouteOutcome, req provider.ChatRequest, finalResp provider.ChatResponse, callErr error) {
	if r == nil || r.store == nil || r.cfg == nil || outcome == nil {
		return
	}
	var target provider.ModelKey
	if callErr == nil {
		target = outcome.ActualModel
	} else if n := len(outcome.Attempts); n > 0 {
		last := outcome.Attempts[n-1]
		if last.Status == provider.AttemptStatusUnknown {
			return
		}
		target = last.Key
	}
	if target.Provider == "" || target.Model == "" {
		return
	}
	pc, ok := r.cfg.Providers[target.Provider]
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), observedWriteTimeout)
	defer cancel()
	// Best-effort: passive observation never fails a completed turn or leaks
	// raw store/provider errors into human output (#741, #917).
	_ = provider.RecordObservedRun(ctx, r.store, pc, target.Model, req, &finalResp, callErr,
		provider.WithObservedDigest(executedDigest(plan, target)))
}

// executedDigest returns the content digest the registry profiled target under
// when it built plan: the identity it reads capability evidence at. Golem's
// startup refresh publishes no listing snapshot, so without it a native Ollama
// run's rows would be filed name-only and never read at the live digest. It is
// "" for a name-only model (openai-compat) and for a caller that is not a
// *provider.RoutePlan; RecordObservedRun then falls back to a stored listing.
func executedDigest(plan chatStreamer, target provider.ModelKey) string {
	rp, ok := plan.(*provider.RoutePlan)
	if !ok || rp == nil {
		return ""
	}
	if rp.Profile != nil && rp.Profile.Key == target {
		return rp.Profile.Digest
	}
	for i := range rp.Fallbacks {
		if p := rp.Fallbacks[i].Profile; p != nil && p.Key == target {
			return p.Digest
		}
	}
	return ""
}

// chainModelCaller is an agent.ModelCaller that routes strictly down a
// configured fallback chain. When chain is non-empty it pins
// RoutingRequest.PreferredChain + StrictChain so the Router never appends a
// global-recommend tail — a coding agent must know which model answered. When
// chain is empty it falls back to the empty-Model recommend behavior of
// agent.NewRouterModelCaller.
type chainModelCaller struct {
	chain   []string
	useCase string
	route   func(ctx context.Context, rr provider.RoutingRequest) (chatStreamer, error)
	obs     *observedEvidenceRecorder
}

// newActiveChainCaller builds the process's ONE orchestrator caller from the
// resolved active chainPlan (#476 D3): the chain and the use case arrive as
// the single value the network plan admitted, so the caller cannot route a
// different use case than the one whose destinations were consented.
func newActiveChainCaller(r *provider.Router, plan chainPlan) agent.ModelCaller {
	return newActiveChainCallerWithObserver(r, plan, nil)
}

func newActiveChainCallerWithObserver(r *provider.Router, plan chainPlan, obs *observedEvidenceRecorder) agent.ModelCaller {
	return newRouterChainCallerWithObserver(r, plan.chain, plan.useCase, obs)
}

// newRouterChainCallerFor builds a chainModelCaller that routes UseCase useCase
// strictly down chain. An empty useCase is treated as "agent". Used to pin a
// delegate caller to the coding role chain with UseCase "coding".
func newRouterChainCallerFor(r *provider.Router, chain []string, useCase string) agent.ModelCaller {
	return newRouterChainCallerWithObserver(r, chain, useCase, nil)
}

func newRouterChainCallerWithObserver(r *provider.Router, chain []string, useCase string, obs *observedEvidenceRecorder) agent.ModelCaller {
	return &chainModelCaller{
		chain:   chain,
		useCase: useCase,
		obs:     obs,
		route: func(ctx context.Context, rr provider.RoutingRequest) (chatStreamer, error) {
			plan, err := r.Route(ctx, rr)
			if err != nil {
				return nil, err // avoid wrapping a nil *RoutePlan in a non-nil interface
			}
			return plan, nil
		},
	}
}

func (m *chainModelCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	useCase := m.useCase
	if useCase == "" {
		useCase = "agent"
	}
	rr := provider.RoutingRequest{
		UseCase:        useCase,
		Messages:       req.Messages,
		Tools:          req.Tools,
		Options:        req.Options,
		ExpectedOutput: req.Options.NumPredict,
		RequiredCaps:   agent.ModelCallCapabilities(len(req.Tools) > 0),
		SessionID:      req.SessionID,
	}
	if req.Provider != "" && req.Model != "" {
		if strings.Contains(req.Provider, "/") {
			return agent.ModelResult{}, fmt.Errorf("golem: invalid pinned provider %q", req.Provider)
		}
		pinned := req.Provider + "/" + req.Model
		if len(m.chain) > 0 && !chainAdmitsPin(m.chain, req.Provider, req.Model) {
			return agent.ModelResult{}, fmt.Errorf("golem: pinned model %q is not in preferred chain", pinned)
		}
		rr.PreferredChain = []string{pinned}
		rr.StrictChain = true
	} else if len(m.chain) > 0 {
		rr.PreferredChain = m.chain
		rr.StrictChain = true
	}

	plan, err := m.route(ctx, rr)
	if err != nil {
		return agent.ModelResult{}, err
	}

	var outcome *provider.RouteOutcome
	wrapped, getFinal := provider.Collect(func(chunk provider.ChatResponse) error {
		if chunk.RouteOutcome != nil {
			outcome = chunk.RouteOutcome
		}
		if onToken != nil {
			return onToken(chunk)
		}
		return nil
	})
	execErr := plan.ExecuteChatStream(ctx, wrapped)
	// A clean EOF without Done still has a finalized route. Recovery needs
	// that route even when passive evidence recording is disabled.
	planOutcome := plan.Outcome()
	if execErr == nil && outcome == nil {
		outcome = planOutcome
	}
	final := getFinal()
	final.RouteOutcome = outcome
	if m.obs != nil {
		// Prefer plan.Outcome() over the chunk-captured outcome: if onToken
		// aborted on the Done chunk, ExecuteChatStream finalized the outcome
		// with AttemptStatusUnknown, whereas the pre-callback chunk carried
		// the pending AttemptStatusSucceeded outcome.
		recordOutcome := planOutcome
		if recordOutcome == nil {
			recordOutcome = outcome
		}
		sentReq := req
		sentReq.Stream = true
		if ep, ok := plan.(interface {
			ExecutedChatRequest() (provider.ChatRequest, bool)
		}); ok {
			if actualReq, hasReq := ep.ExecutedChatRequest(); hasReq {
				sentReq = actualReq
			}
		}
		m.obs.record(plan, recordOutcome, sentReq, final, execErr)
	}
	return agent.ModelResult{Response: final, RouteOutcome: outcome}, execErr
}

func chainAdmitsPin(chain []string, providerName, modelName string) bool {
	qualified := providerName + "/" + modelName
	for _, sel := range chain {
		if sel == qualified || (!strings.Contains(sel, "/") && sel == modelName) {
			return true
		}
	}
	return false
}

// capChecker is the narrow subset of *provider.ModelRegistry the preflight needs.
type capChecker interface {
	Lookup(ctx context.Context, key provider.ModelKey) (*provider.ModelProfile, error)
	LookupAny(ctx context.Context, model string) ([]*provider.ModelProfile, error)
	Recommend(ctx context.Context, opts provider.RecommendOpts) ([]*provider.ModelProfile, error)
}

// toolCallResolver is the narrow slice of *provider.ModelRegistry the preflight
// needs for active capability resolution. A nil resolver disables probing
// (-no-cap-probe or no store), in which case the preflight relies solely on the
// merged (catalog+floor+declared) profile capabilities.
type toolCallResolver interface {
	ResolveToolCall(ctx context.Context, key provider.ModelKey) (fingerprint.CapProbeState, error)
}

// toolCallEvidenceResolver is a toolCallResolver that also returns the stored
// row behind a state, as *provider.ModelRegistry does.
type toolCallEvidenceResolver interface {
	ResolveToolCallEvidence(ctx context.Context, key provider.ModelKey) (fingerprint.CapProbeState, provider.ToolCallEvidence, error)
}

// resolveToolCall resolves key through resolver, with the check's evidence when
// resolver can return it; otherwise it calls ResolveToolCall, so a resolver
// with only that method sees the same calls as before.
func resolveToolCall(ctx context.Context, resolver toolCallResolver, key provider.ModelKey) (fingerprint.CapProbeState, provider.ToolCallEvidence, error) {
	if r, ok := resolver.(toolCallEvidenceResolver); ok {
		return r.ResolveToolCallEvidence(ctx, key)
	}
	state, err := resolver.ResolveToolCall(ctx, key)
	return state, provider.ToolCallEvidence{}, err
}

// syncPreflight starts the same generation boundary as Router.Route.
func syncPreflight(ctx context.Context, reg capChecker) {
	if r, ok := reg.(interface{ SyncEvidenceGeneration(context.Context) }); ok {
		r.SyncEvidenceGeneration(ctx)
	}
}

// resolveAgentCapabilities never combines a new tool answer with chat and
// stream bits from an older profile. A probe can change all three.
func resolveAgentCapabilities(ctx context.Context, reg capChecker, resolver toolCallResolver, key provider.ModelKey) (fingerprint.CapProbeState, provider.ToolCallEvidence, error) {
	state, check, err := resolveToolCall(ctx, resolver, key)
	if err != nil || state != fingerprint.CapProbeYes {
		return state, check, err
	}
	syncPreflight(ctx, reg)
	p, err := reg.Lookup(ctx, key)
	if err != nil || !profileToolCapable(p) {
		return "", provider.ToolCallEvidence{}, err
	}
	return state, check, nil
}

// remediationCaps is the exact models.json fix fragment surfaced in remediation
// hints: the capability list a tool-capable model entry must declare.
const remediationCaps = `"capabilities": ["chat","generate","stream","tool_call"]`

// remediationHint renders the models.json fix line for a chain entry that
// resolved without tool_call, naming the selector and the exact capabilities
// fragment the user should add.
func remediationHint(sel string) string {
	return fmt.Sprintf("if it supports function calling, add %s to the model entry for %q in models.json", remediationCaps, sel)
}

// fallbackLabel names the active route and preserves "agent" for legacy
// callers that do not stamp a use case.
func fallbackLabel(useCase string) string {
	if useCase == "" {
		useCase = "agent"
	}
	return useCase + " fallback"
}

// notToolCapableWarn is the bare capability-gap warning for a selector that
// resolved (or matched no provider) without tool_call.
func notToolCapableWarn(useCase, sel string) string {
	return fmt.Sprintf("%s %q is not tool-capable (chat|stream|tool_call); %s", fallbackLabel(useCase), sel, remediationHint(sel))
}

// preflightEndpoint is the discovery endpoint a provider exposes. It is used
// only to build a human-facing connectivity diagnostic, never to make a call.
type preflightEndpoint struct {
	BaseURL    string // provider base_url from config ("" if unknown)
	ModelsPath string // "/v1/models" (openai-compat) or "/api/tags" (ollama)
	Source     string // explicit override source ("-base-url"/"GO_LLM_BASE_URL"); "" for config-sourced URLs
	// Proxy is the proxy func the provider's transport would use for a
	// remote destination (http.ProxyFromEnvironment); nil names none.
	Proxy func(*http.Request) (*url.URL, error)
}

// endpointResolver maps a provider name to its discovery endpoint. It returns
// ok=false when the provider is absent or the config is nil, in which case the
// diagnostic falls back to a base_url-free message.
type endpointResolver func(providerName string) (preflightEndpoint, bool)

// httpStatuser is satisfied by *openaicompat.statusError and *ollama.APIError,
// both preserved through ModelRegistry.Lookup's %w wrapping. The interface
// exposes only the numeric code; the status text is reconstructed locally.
type httpStatuser interface{ HTTPStatusCode() int }

// statusLabel renders an HTTP status code as "<code> <text>" (e.g.
// "404 Not Found"), falling back to "HTTP <code>" for codes without a known
// textual status.
func statusLabel(code int) string {
	if text := http.StatusText(code); text != "" {
		return fmt.Sprintf("%d %s", code, text)
	}
	return fmt.Sprintf("HTTP %d", code)
}

// invalidBaseURL is the value-free placeholder for a base_url that cannot be
// shown.
const invalidBaseURL = "<invalid base_url>"

// displayBaseURL is the one display form of a raw base_url: userinfo, query
// and fragment dropped, then validated and canonicalized by
// provider.CanonicalEndpoint, which refuses what url.Parse accepts (other
// schemes, no host, dot segments). Non-ASCII is escaped as destinationURL
// does. Anything that fails is the value-free placeholder.
func displayBaseURL(raw string) string {
	canonical, ok := canonicalBaseURL(raw)
	if !ok {
		return invalidBaseURL
	}
	return asciiEscaped(canonical)
}

// canonicalBaseURL is displayBaseURL's form before escaping, and whether raw
// has one.
func canonicalBaseURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if raw == "" || err != nil {
		return "", false
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	canonical, _, err := provider.CanonicalEndpoint(u.String())
	if err != nil {
		return "", false
	}
	return canonical, true
}

// asciiEscaped is s with non-ASCII and non-printable runes escaped, rune by
// rune, as strconv.QuoteToASCII spells them, without the quotes.
func asciiEscaped(s string) string {
	q := strconv.QuoteToASCII(s)
	return q[1 : len(q)-1]
}

// redactBaseURL strips any userinfo (user:pass@) from a base_url before it is
// printed in a diagnostic, so credentials never leak into logs. A string that
// fails to parse and looks userinfo-shaped (contains "@") is replaced wholesale
// rather than printed raw.
//
// This logic is mirrored in provider/openaicompat/discover.go's
// redactURLUserinfo (that package cannot import cmd/golem). Keep the two in
// sync when either changes.
func redactBaseURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "@") {
			return "<invalid base_url>"
		}
		return raw
	}
	if strings.Contains(raw, "@") && u.User == nil && u.Host == "" {
		return "<invalid base_url>"
	}
	u.User = nil
	return u.String()
}

// newPreflightEndpointResolver builds an endpointResolver from a config. It
// mirrors providerbootstrap's ollama base-URL override (providers.go), which is
// applied to the live client but not written back into the returned Config, so
// the resolver re-applies it to avoid printing a stale ollama base_url under
// `golem -ollama-url ...`. The openai-compat override IS written into the
// bundle config by providerbootstrap, so no URL overlay is needed for it; the
// resolver only stamps the explicit-source label (ocSourceProvider/ocSource)
// so connectivity diagnostics can name a failing -base-url/GO_LLM_BASE_URL.
func newPreflightEndpointResolver(cfg *config.Config, ollamaURLOverride, ocSourceProvider, ocSource string) endpointResolver {
	return func(name string) (preflightEndpoint, bool) {
		if cfg == nil {
			return preflightEndpoint{}, false
		}
		pc, ok := cfg.Providers[name]
		if !ok {
			return preflightEndpoint{}, false
		}
		apiFormat := pc.APIFormat
		if apiFormat == "" {
			apiFormat = "ollama"
		}
		if name == "ollama" && apiFormat == "ollama" && ollamaURLOverride != "" {
			pc.BaseURL = ollamaURLOverride
		}
		path := "/api/tags"
		if apiFormat == "openai-compat" {
			path = "/v1/models"
		}
		ep := preflightEndpoint{BaseURL: pc.BaseURL, ModelsPath: path, Proxy: http.ProxyFromEnvironment}
		if name == ocSourceProvider && ocSource != "" {
			ep.Source = ocSource
		}
		return ep, true
	}
}

// resolvePreflightEndpoint guards a nil resolver before invoking it, so callers
// (and tests) can pass nil to mean "no endpoint metadata available."
func resolvePreflightEndpoint(resolve endpointResolver, providerName string) (preflightEndpoint, bool) {
	if resolve == nil || providerName == "" {
		return preflightEndpoint{}, false
	}
	return resolve(providerName)
}

func providerDiscoveryFailure(err error) bool {
	var hs httpStatuser
	if errors.As(err, &hs) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return true
	}
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &typeErr)
}

// preflightConnectivityWarn builds the bare warning string for a chain entry
// whose registry lookup errored — a connectivity/config failure rather than a
// capability gap. A per-model detail error identifies the failed operation.
// For a listing failure with a known endpoint it names the provider +
// base_url + discovery path (and the HTTP status, when the underlying error
// carries one). With no endpoint, or when the lookup error is not a discovery
// failure, it surfaces the underlying error under a neutral "provider lookup
// failed" framing. The error and the base_url are quoted: either can carry a
// server's body or config text, control characters included.
// The returned string is bare: golem models prints it in its own column, and
// the preflight error joins it, one per line, under its fixed first line.
func preflightConnectivityWarn(useCase, sel, providerName string, resolve endpointResolver, lookupErr error) string {
	var detail *provider.ModelDetailError
	if errors.As(lookupErr, &detail) {
		ep, epOK := resolvePreflightEndpoint(resolve, detail.Key.Provider)
		operation := "model detail lookup"
		if epOK && ep.ModelsPath == "/api/tags" {
			operation = "POST /api/show"
		}
		message := fmt.Sprintf("%s %q: %s failed on %q", fallbackLabel(useCase), sel, operation, detail.Key.Provider)
		var hs httpStatuser
		if errors.As(detail, &hs) {
			return fmt.Sprintf("%s (%s)", message, statusLabel(hs.HTTPStatusCode()))
		}
		return fmt.Sprintf("%s: %q", message, detail.Err)
	}
	ep, epOK := resolvePreflightEndpoint(resolve, providerName)
	if !epOK || ep.BaseURL == "" || !providerDiscoveryFailure(lookupErr) {
		return fmt.Sprintf("%s %q: provider lookup failed: %q", fallbackLabel(useCase), sel, lookupErr)
	}
	addr := strconv.Quote(redactBaseURL(ep.BaseURL))
	if ep.Source != "" {
		// A failing explicit override must be named as such: the fix is the
		// flag/env value the user passed, not models.json.
		addr += " (from " + ep.Source + ")"
	}
	var hs httpStatuser
	if errors.As(lookupErr, &hs) {
		return fmt.Sprintf("%s %q: cannot reach provider %q at %s (GET %s -> %s); check server/base_url",
			fallbackLabel(useCase), sel, providerName, addr, ep.ModelsPath, statusLabel(hs.HTTPStatusCode()))
	}
	return fmt.Sprintf("%s %q: cannot reach provider %q at %s (GET %s): %q",
		fallbackLabel(useCase), sel, providerName, addr, ep.ModelsPath, lookupErr)
}

func profileToolCapable(p *provider.ModelProfile) bool {
	return p != nil && p.Caps.Has(agent.ModelCallCapabilities(true))
}

func parseSelector(sel string) (provider.ModelKey, bool) {
	pname, model, ok := strings.Cut(sel, "/")
	if !ok {
		return provider.ModelKey{}, false
	}
	return provider.ModelKey{Provider: pname, Model: model}, true
}

// preflightCapabilityError marks a deterministic configured capability gap.
// Provider lookup and active-probe failures deliberately remain ordinary
// errors so one-shot callers can distinguish bad config from backend failure.
type preflightCapabilityError struct{ err error }

func (e *preflightCapabilityError) Error() string { return e.err.Error() }
func (e *preflightCapabilityError) Unwrap() error { return e.err }

func isPreflightCapabilityError(err error) bool {
	var target *preflightCapabilityError
	return errors.As(err, &target)
}

// preflightToolCapable verifies the active chain can route a tool-capable model.
// For each configured entry it classifies the outcome as capable,
// not-tool-capable (resolved but lacks tool_call), or lookup-errored
// (provider unreachable / config failure). It returns a bare warning per
// non-capable entry, and an error when no entry (or recommended model) can
// satisfy chat|stream|tool_call. That error inlines the per-entry diagnostics
// because the caller returns on failure. A refused redirect immediately
// returns ErrRedirectRefused without the server's address. A failure made entirely of
// resolved capability gaps is marked preflightCapabilityError; any lookup or
// active-probe dependency keeps it an ordinary provider failure. Pure registry
// lookup unless a resolver is supplied; never makes a live chat call. resolveEndpoint supplies
// provider base_url + discovery path for connectivity diagnostics; a nil
// resolver disables active capability probing (a nil endpointResolver yields
// base_url-free messages).
//
// Bounded-eager: active probing runs only until the FIRST capable entry. Startup
// proves ONE usable model then stops loading fallbacks (llama-swap load cost);
// unknown entries reached after that resolve lazily at route time, reported here
// as a non-fatal "probed on first use" line.
//
// Beside the warnings it returns one typed outcome per decision, in decision
// order, for the human writers (#857). A chain failure is wrapped in a
// *preflightOutcomeError carrying the problem outcomes. Cancellation keeps
// that wrapper so a model switch can report that the old model stayed active.
func preflightToolCapable(ctx context.Context, reg capChecker, route chainRoute, resolveEndpoint endpointResolver, resolver toolCallResolver) (warnings []string, outcomes []chainOutcome, err error) {
	// If already cancelled no check was interrupted. Preserve the ordinary
	// command cancellation, distinct from cancellation during preflight.
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	syncPreflight(ctx, reg)
	if len(route.chain) == 0 {
		warnings, outcomes, err = preflightRecommendToolCapable(ctx, reg, resolveEndpoint, resolver)
		if ctx.Err() != nil {
			return nil, nil, withOutcomes(ctx.Err(), nil)
		}
		if errors.Is(err, provider.ErrRedirectRefused) {
			return nil, nil, provider.ErrRedirectRefused
		}
		if err != nil {
			err = withOutcomes(err, recommendationProblems(outcomes))
		}
		return warnings, outcomes, err
	}

	capable := 0
	providerDependent := false
	for i, sel := range route.chain {
		if err := ctx.Err(); err != nil {
			return nil, nil, withOutcomes(err, nil)
		}
		// Probe only until the first capable entry is proven; later unknowns
		// are deferred to route time.
		allowProbe := capable == 0
		base := chainOutcome{chain: route.kind, selector: sel, position: i, chainLen: len(route.chain)}
		if len(route.roles) > 0 { // empty or parallel to chain (BuildNetworkPlan)
			base.roles = route.roles[i]
		}
		res := evalChainEntry(ctx, reg, base, route.label, resolveEndpoint, resolver, allowProbe)
		if err := ctx.Err(); err != nil {
			return nil, nil, withOutcomes(err, nil)
		}
		if res.refusedRedirect {
			return nil, nil, provider.ErrRedirectRefused
		}
		outcomes = append(outcomes, res.outcomes...)
		if res.capable {
			capable++
			continue
		}
		providerDependent = providerDependent || res.providerDependent
		warnings = append(warnings, res.warning)
	}
	if capable == 0 {
		err := fmt.Errorf("golem: tool-capability preflight failed:\n%s", strings.Join(warnings, "\n"))
		if !providerDependent {
			err = &preflightCapabilityError{err: err}
		}
		return warnings, outcomes, withOutcomes(err, outcomes)
	}
	return warnings, outcomes, nil
}

// recommendationProblems keeps the first candidate for each distinct provider failure.
// An inconclusive check's stored reason and exact cooldown end are part of the
// failure: two ends within one minute still draw differently at an instant
// between them. If all candidates simply lack tool support, the repair is to
// configure a role. Only the human writers read the result.
func recommendationProblems(outcomes []chainOutcome) []chainOutcome {
	type causeAt struct {
		cause    outcomeCause
		provider string
		lookup   lookupDetail
		reason   string
		cooldown int64
	}
	seen := map[causeAt]bool{}
	var problems []chainOutcome
	for _, o := range outcomes {
		k := causeAt{o.cause, o.key.Provider, o.lookup, inconclusiveWords(o.check), 0}
		if !o.check.ExpiresAt.IsZero() {
			k.cooldown = o.check.ExpiresAt.UnixNano()
		}
		if o.cause == outcomeNoToolCall || o.cause == outcomeNotDeclared || seen[k] {
			continue
		}
		seen[k] = true
		problems = append(problems, o)
	}
	if len(problems) == 0 {
		return []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeNoCandidate}}
	}
	return problems
}

// withOutcomes makes the outcome carrier the outermost wrapper of err.
func withOutcomes(err error, outcomes []chainOutcome) error {
	if err == nil {
		return nil
	}
	return &preflightOutcomeError{err: err, outcomes: outcomes}
}

// preflightRecommendToolCapable handles the empty-chain case: no explicit
// fallback chain, so the gate asks the registry to recommend a tool-capable
// model. With no resolver it requires the declared tool_call capability up
// front. With a resolver it relaxes the recommend query (drops CapToolCall so
// undeclared-but-probeable models are considered) and probes candidates,
// passing on the first that already declares tool_call or probes yes. When no
// candidate does and any resolution was refused (resolutionRefusals), the error
// gives those reasons instead of claiming no tool-capable model exists.
// resolveEndpoint names a failed check's endpoint in its outcome.
func preflightRecommendToolCapable(ctx context.Context, reg capChecker, resolveEndpoint endpointResolver, resolver toolCallResolver) ([]string, []chainOutcome, error) {
	// Recommendation-level outcomes have no position; a candidate's names its key.
	base := chainOutcome{chain: chainRecommend, position: -1}
	if resolver == nil {
		profs, rerr := reg.Recommend(ctx, provider.RecommendOpts{RequiredCaps: agent.ModelCallCapabilities(true)})
		if rerr != nil {
			return nil, base.as(outcomeLookupFailed), fmt.Errorf("golem: tool-capability preflight (recommend): %w", rerr)
		}
		if len(profs) == 0 {
			return nil, base.as(outcomeNoCandidate), &preflightCapabilityError{err: fmt.Errorf("golem: no tool-capable model available (require chat|stream|tool_call)")}
		}
		return nil, nil, nil
	}

	profs, rerr := reg.Recommend(ctx, provider.RecommendOpts{RequiredCaps: agent.ModelCallCapabilities(false)})
	if rerr != nil {
		return nil, base.as(outcomeLookupFailed), fmt.Errorf("golem: tool-capability preflight (recommend): %w", rerr)
	}
	// Two passes, deliberately not fused: exhaust the cheap declared-capability
	// check across ALL candidates before doing any probe I/O, so a later
	// already-capable model is preferred over probing an earlier one.
	for _, p := range profs {
		if profileToolCapable(p) {
			base.key = p.Key
			return nil, base.as(outcomePassed), nil
		}
	}
	var outcomes []chainOutcome
	var refused [len(resolutionRefusals)]bool
	for _, p := range profs {
		o := base
		o.key = p.Key
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		state, check, err := resolveAgentCapabilities(ctx, reg, resolver, p.Key)
		if err == nil {
			switch state {
			case fingerprint.CapProbeYes:
				o.cause = outcomePassed
				return nil, append(outcomes, o), nil
			case fingerprint.CapProbeNo:
				o.cause = outcomeNoToolCall
			case fingerprint.CapProbeInconclusive:
				o.cause, o.check = outcomeInconclusive, check
			default:
				o.cause = outcomeNotDeclared
			}
			outcomes = append(outcomes, o)
			continue
		}
		if errors.Is(err, provider.ErrRedirectRefused) {
			return nil, nil, provider.ErrRedirectRefused
		}
		o.cause = outcomeCheckFailed
		for i, r := range resolutionRefusals {
			if errors.Is(err, r.err) {
				refused[i] = true
				if o.cause == outcomeCheckFailed {
					o.cause = r.cause
				}
			}
		}
		if o.cause == outcomeCheckFailed {
			o.lookup = lookupDetailFor(resolveEndpoint, p.Key.Provider, "tool check", err)
		}
		outcomes = append(outcomes, o)
	}
	var reasons []string
	for i, r := range resolutionRefusals {
		if refused[i] {
			reasons = append(reasons, r.reason)
		}
	}
	if len(reasons) > 0 {
		return nil, outcomes, fmt.Errorf("golem: no recommended model could be confirmed tool-capable: %s", strings.Join(reasons, "; "))
	}
	if len(outcomes) == 0 {
		outcomes = base.as(outcomeNoCandidate)
	}
	return nil, outcomes, fmt.Errorf("golem: no tool-capable model available (require chat|stream|tool_call)")
}

// evidenceUnreadableReason says why nothing could be resolved or checked while
// the capability store cannot be read.
const evidenceUnreadableReason = "the capability store could not be read; run again"

// resolutionRefusals are the resolution errors that say nothing about a
// model's capabilities, each with the reason preflight gives for it. They are
// ordinary errors, never a configured capability gap.
var resolutionRefusals = [...]struct {
	err    error
	reason string
	cause  outcomeCause
}{
	{provider.ErrAutomaticProbeBudgetExhausted, automaticChecksUsedUp, outcomeNotChecked},
	{provider.ErrEvidenceUnreadable, evidenceUnreadableReason, outcomeStoreUnreadable},
	{provider.ErrEvidenceUnbound, "the provider has no evidence binding; check its base_url", outcomeUnbound},
}

// evalChainEntry classifies one active-chain selector. It returns capable=true
// when the selector resolves to a tool-capable model; otherwise it returns a
// bare warning string: a connectivity diagnostic when the registry lookup
// errored, or a capability message (possibly a probe outcome) when the model
// resolved without a declared tool_call. allowProbe gates active probing per the
// bounded-eager policy. base carries the entry's chain, selector, position and
// roles into each outcome: one per provider decided, in decision order.
func evalChainEntry(ctx context.Context, reg capChecker, base chainOutcome, label string, resolveEndpoint endpointResolver, resolver toolCallResolver, allowProbe bool) entryResult {
	sel := base.selector
	if key, parsed := parseSelector(sel); parsed {
		base.key = key
		p, lerr := reg.Lookup(ctx, key)
		if lerr != nil {
			return failedChainLookup(base, label, resolveEndpoint, lerr)
		}
		if profileToolCapable(p) {
			return entryResult{capable: true, outcomes: base.as(outcomePassed)}
		}
		return classifyToolCapability(ctx, reg, base, label, resolveEndpoint, resolver, allowProbe)
	}

	// A bare selector has no provider of its own. A detail error still
	// identifies the provider that handled the request; until then the
	// outcome is providerless.
	base.key = provider.ModelKey{Model: sel}
	profs, lerr := reg.LookupAny(ctx, sel)
	if lerr != nil {
		return failedChainLookup(base, label, resolveEndpoint, lerr)
	}
	for _, p := range profs {
		if profileToolCapable(p) {
			base.key = p.Key
			return entryResult{capable: true, outcomes: base.as(outcomePassed)}
		}
	}
	if len(profs) == 0 {
		// No matching provider: nothing to probe, and no single provider to name.
		return entryResult{warning: notToolCapableWarn(label, sel), outcomes: base.as(outcomeNotDeclared)}
	}
	res := entryResult{warning: notToolCapableWarn(label, sel)}
	for _, p := range profs {
		if p == nil {
			continue
		}
		base.key = p.Key
		r := classifyToolCapability(ctx, reg, base, label, resolveEndpoint, resolver, allowProbe)
		if r.refusedRedirect || ctx.Err() != nil {
			return r
		}
		res.outcomes = append(res.outcomes, r.outcomes...)
		if r.capable {
			return entryResult{capable: true, outcomes: res.outcomes}
		}
		res.providerDependent = res.providerDependent || r.providerDependent
		if r.warning != "" {
			res.warning = r.warning
		}
	}
	return res
}

// failedChainLookup keeps ordinary lookup errors eligible for fallback. A
// refused redirect stops preflight before the next entry and before any
// diagnostic can include the address carried by net/http's error.
func failedChainLookup(base chainOutcome, label string, resolveEndpoint endpointResolver, err error) entryResult {
	if errors.Is(err, provider.ErrRedirectRefused) {
		return entryResult{refusedRedirect: true}
	}
	return entryResult{
		warning:           preflightConnectivityWarn(label, base.selector, base.key.Provider, resolveEndpoint, err),
		providerDependent: true,
		outcomes:          []chainOutcome{lookupOutcome(base, resolveEndpoint, err)},
	}
}

// as is o decided with cause, as a one-outcome slice.
func (o chainOutcome) as(cause outcomeCause) []chainOutcome {
	o.cause = cause
	return []chainOutcome{o}
}

// classifyToolCapability resolves a chain entry that looked up cleanly but does
// not declare tool_call. With no resolver, or when probing is not allowed for
// this entry (bounded-eager: a capable entry already found), it reports a
// non-fatal / capability-gap message rather than making a call. Otherwise it
// probes and maps the tri-state verdict to a capable flag + diagnostic; a
// refused resolution (resolutionRefusals) leaves the capability unknown and
// says why.
func classifyToolCapability(ctx context.Context, reg capChecker, base chainOutcome, label string, resolveEndpoint endpointResolver, resolver toolCallResolver, allowProbe bool) entryResult {
	sel := base.selector
	if resolver == nil {
		return entryResult{warning: notToolCapableWarn(label, sel), outcomes: base.as(outcomeNotDeclared)}
	}
	if !allowProbe {
		return entryResult{warning: fmt.Sprintf("%s %q: tool capability unknown; probed on first use", fallbackLabel(label), sel), outcomes: base.as(outcomeDeferred)}
	}
	state, check, err := resolveAgentCapabilities(ctx, reg, resolver, base.key)
	if errors.Is(err, provider.ErrRedirectRefused) {
		return entryResult{refusedRedirect: true}
	}
	for _, r := range resolutionRefusals {
		if errors.Is(err, r.err) {
			return entryResult{warning: fmt.Sprintf("%s %q: tool capability unknown: %s", fallbackLabel(label), sel, r.reason), providerDependent: true, outcomes: base.as(r.cause)}
		}
	}
	switch {
	case err != nil:
		base.lookup = lookupDetailFor(resolveEndpoint, base.key.Provider, "tool check", err)
		// Quoted: the error may carry a server's body, control characters included.
		return entryResult{warning: fmt.Sprintf("%s %q: tool-capability probe failed: %q; %s", fallbackLabel(label), sel, err, remediationHint(sel)), providerDependent: true, outcomes: base.as(outcomeCheckFailed)}
	case state == fingerprint.CapProbeYes:
		return entryResult{capable: true, providerDependent: true, outcomes: base.as(outcomePassed)}
	case state == fingerprint.CapProbeNo:
		return entryResult{warning: fmt.Sprintf("%s %q: model did not produce a tool call when probed; %s", fallbackLabel(label), sel, remediationHint(sel)), providerDependent: true, outcomes: base.as(outcomeNoToolCall)}
	case state == fingerprint.CapProbeInconclusive:
		base.check = check
		return entryResult{warning: fmt.Sprintf("%s %q: tool-capability check was inconclusive; golem models -probe-all checks the configured agent chain, or declare capabilities to override: %s", fallbackLabel(label), sel, remediationHint(sel)), providerDependent: true, outcomes: base.as(outcomeInconclusive)}
	default: // "" unknown: resolution disabled for this provider (no prober/store)
		return entryResult{warning: notToolCapableWarn(label, sel), providerDependent: true, outcomes: base.as(outcomeNotDeclared)}
	}
}

// entryResult is one chain entry's verdict: the frozen warning for machine
// messages and the typed outcomes the human writers render.
type entryResult struct {
	refusedRedirect   bool
	capable           bool
	warning           string
	providerDependent bool
	outcomes          []chainOutcome
}
