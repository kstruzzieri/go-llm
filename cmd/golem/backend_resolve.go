package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// validateBaseURLOverride normalizes and validates an explicit backend URL
// override (-base-url flag or GO_LLM_BASE_URL env). source names the origin
// for error messages. The value is the openai-compat server ROOT — the client
// appends /v1 paths itself — so a path that ends in /v1 is rejected with a
// hint; other path prefixes stay allowed for reverse-proxy setups. A query or
// fragment is rejected: the client builds requests by string concatenation
// (base + "/v1/..."), so "http://h:8080?x=1" would swallow the API path into
// the query string and every call would silently hit "/". URLs in error
// messages are in display form (displayBaseURL: no userinfo, query or
// fragment), and only a human reads them.
func validateBaseURLOverride(raw, source string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", golemText(fmt.Sprintf("golem: %s: value is empty; pass the openai-compat server root, e.g. http://127.0.0.1:8081", source))
	}
	u, err := url.ParseRequestURI(v)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", baseURLRefusal("golem: %s: URL %s must include scheme and host (server root, e.g. http://127.0.0.1:8081)", source, v)
	}
	// ParseRequestURI keeps "#" as a literal path byte (request-URIs carry no
	// fragment), but the client's own url.Parse of the final concatenated URL
	// WOULD treat it as a fragment delimiter — so check the raw value too.
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(v, "#") {
		return "", baseURLRefusal("golem: %s: URL %s (query and fragment not shown) must not carry a query or fragment (server root only, e.g. http://127.0.0.1:8081)", source, v)
	}
	if p := strings.TrimRight(u.Path, "/"); strings.HasSuffix(p, "/v1") {
		return "", baseURLRefusal("golem: %s: pass the server root without the /v1 suffix (the client appends API paths): got %s", source, v)
	}
	return v, nil
}

// baseURLRefusal is a rejected -base-url value's refusal: Error() names it
// whole in display form, as before; the human line names it capped (#917
// I5), since a path can be any length.
func baseURLRefusal(format, source, raw string) error {
	return newIndexRefusal([]string{fmt.Sprintf(strings.TrimPrefix(format, "golem: "), source, cappedBaseURL(raw))}, format, source, quotedBaseURL(raw))
}

// quotedBaseURL is a rejected -base-url value as shown: its display form in
// quotes (already escaped by displayBaseURL), or the bare placeholder, which
// must not read as what was typed.
func quotedBaseURL(raw string) string {
	if d := displayBaseURL(raw); d != invalidBaseURL {
		return `"` + d + `"`
	}
	return invalidBaseURL
}

// cappedBaseURL is quotedBaseURL capped to the field cap: the canonical form
// is cut after a whole rune before it is escaped, so the cut never falls
// inside an escape.
func cappedBaseURL(raw string) string {
	canonical, ok := canonicalBaseURL(raw)
	if !ok {
		return invalidBaseURL
	}
	return `"` + capCleaned(canonical, asciiEscaped) + `"`
}

const (

	// backendProbeTimeout bounds each discovery probe. Loopback-only targets,
	// so a short timeout keeps the worst case — up to 12 probes (configured
	// URL + 11-port band) x 800ms, ~10s worst case — paid only when the
	// configured backend is already broken.
	backendProbeTimeout = 800 * time.Millisecond

	// sourceFlagBaseURL and sourceEnvBaseURL are the explicit-override source
	// labels shared by explicitBaseURL, diagSource, and validateBaseURLOverride
	// call sites, so the label used in diagnostics cannot drift from the label
	// stored on backendResolution.
	sourceFlagBaseURL = "-base-url"
	sourceEnvBaseURL  = "GO_LLM_BASE_URL"
)

// backendProber matches openaicompat.DiscoverBaseURL. A seam so policy tests
// never open sockets.
// Scan band bounds. Variables, not constants, for exactly one reason: the
// end-to-end discovery test must aim the band at a listener it owns, and a
// fixed 8080..8090 band cannot be bound reliably in CI. Production never
// mutates them.
var (
	backendScanPortLow  = 8080
	backendScanPortHigh = 8090
)

type backendProber func(ctx context.Context, candidates []string, wantModel string, opts ...openaicompat.ClientOption) (string, error)

// backendResolution is the single resolved backend value shared by provider
// bootstrap and preflight diagnostics, so client behavior and diagnostics
// cannot drift apart (spec: one small value used by both). A zero value means
// "use the configured URL as-is, nothing to report".
type backendResolution struct {
	providerKey string // openai-compat provider to override; "" => none
	baseURL     string // override URL; "" => none
	source      string // sourceFlagBaseURL | sourceEnvBaseURL | "discovered" | ""
	notice      string // positive startup line ("" => none)
	// warns are the non-fatal problems as machine text: the primary
	// preflight error carries them. issues are the same problems as facts,
	// for the human view: startup and golem models draw those (#857 C1-C3).
	warns  []string
	issues []backendIssue
}

// diagSource returns the source label preflight diagnostics should attach to
// the target provider's endpoint, naming explicit overrides only: a failing
// -base-url/GO_LLM_BASE_URL must be called out as such, while a discovered
// URL already got its own startup notice.
func (r backendResolution) diagSource() string {
	switch r.source {
	case sourceFlagBaseURL, sourceEnvBaseURL:
		return r.source
	}
	return ""
}

// backendResolveOpts carries resolveBackend's inputs. lookupEnv is
// os.LookupEnv in production (LookupEnv, not Getenv: a set-but-empty
// GO_LLM_BASE_URL must be a validation error, not silently ignored).
type backendResolveOpts struct {
	flagBaseURL string
	flagSet     bool
	noProbe     bool
	lookupEnv   func(string) (string, bool)
	prober      backendProber
	// activeRoute, when non-nil, is the mode's frozen ACTIVE route from the
	// network plan (#477 D8, #476 D3): the discovery target derives from the
	// active chain's primary instead of re-reading defaults.agent, so a mode
	// whose route differs from the default -- goal mode routing "planning" --
	// cannot discover the wrong backend. nil keeps the legacy defaults.agent
	// derivation.
	activeRoute *providerbootstrap.PlannedRoute
	// guardCandidate, when non-nil, supplies a per-candidate guarded HTTP
	// client and a context carrying the discovery capability (#477): the
	// scan then probes each candidate through its own bound, no-redirect
	// client. nil keeps the legacy shared unguarded probe client.
	guardCandidate func(candidate string) (*http.Client, context.Context, error)
}

// resolveBackend resolves the openai-compat backend URL for the primary agent
// model before provider bootstrap. Precedence is first-explicit-source-wins:
// -base-url flag, then GO_LLM_BASE_URL, both absolute (no probe, no scan);
// otherwise the configured base_url is left alone unless discovery (loopback
// scan 8080..8090, identity-validated) finds the backend elsewhere. A provider
// with an api_key never scans: only its configured URL is probed (guarded,
// with the key) and a miss yields a skip notice. All
// failures are non-fatal except explicit-override validation errors; a broken
// backend is ultimately diagnosed by the existing tool-capability preflight.
func resolveBackend(ctx context.Context, cfg *config.Config, o backendResolveOpts) (backendResolution, error) {
	explicitURL, source, err := explicitBaseURL(o.flagBaseURL, o.flagSet, o.lookupEnv)
	if err != nil {
		return backendResolution{}, err
	}

	var key, model string
	var ok bool
	// The active route's use case names the ignored-override warning: telling
	// a goal-mode user defaults.agent is the problem when the active route is
	// planning would send them to the wrong config key.
	routeUseCase := "agent"
	if o.activeRoute != nil {
		key, model, ok = openAICompatTargetFromRoute(cfg, *o.activeRoute)
		if o.activeRoute.UseCase != "" {
			routeUseCase = o.activeRoute.UseCase
		}
	} else {
		key, model, ok = openAICompatAgentTarget(cfg)
	}
	if !ok {
		var res backendResolution
		if explicitURL != "" {
			res.warns = append(res.warns, fmt.Sprintf(
				"%s ignored: no openai-compat %s provider to apply it to (no applicable %s route, unresolvable, or primary model's provider is not openai-compat)",
				source, routeUseCase, routeUseCase))
			res.issues = append(res.issues, backendIssue{kind: backendOverrideIgnored, source: source, useCase: routeUseCase})
		}
		return res, nil
	}

	if explicitURL != "" {
		return backendResolution{
			providerKey: key,
			baseURL:     explicitURL,
			source:      source,
			notice: fmt.Sprintf("openai-compat backend: using %s from %s (discovery disabled)",
				displayBaseURL(explicitURL), source),
		}, nil
	}

	pc := cfg.Providers[key]
	if o.noProbe || !isLoopbackURL(pc.BaseURL) {
		// -no-probe, or a remote/non-loopback configured URL: never fall
		// forward to a local scan (silently redirecting a hosted provider to
		// a local service with the same model id would mask misconfiguration).
		return backendResolution{}, nil
	}

	if pc.APIKey != "" {
		// A provider with a key never scans: the key would go to every port
		// in the band, and a hit would re-route the key there for good.
		// Probe only the configured URL; the user can pass -base-url.
		configured := strings.TrimRight(pc.BaseURL, "/")
		skip := backendResolution{warns: []string{fmt.Sprintf(
			"openai-compat backend discovery skipped: provider %q has an api_key; pass -base-url to use another port", key)},
			issues: []backendIssue{{kind: backendScanSkipped, provider: key}}}
		hc, pctx := &http.Client{Timeout: backendProbeTimeout}, ctx
		if o.guardCandidate != nil {
			// The configured URL goes through the same #477 guard a scan
			// candidate would: no-redirect client bound to this destination,
			// so the key cannot follow a redirect to another port.
			var gerr error
			if hc, pctx, gerr = o.guardCandidate(configured); gerr != nil {
				return skip, nil
			}
		}
		if _, derr := o.prober(pctx, []string{configured}, model,
			openaicompat.WithHTTPClient(hc),
			openaicompat.WithAPIKey(pc.APIKey)); derr != nil {
			return skip, nil
		}
		return backendResolution{}, nil
	}

	candidates := scanCandidates(pc.BaseURL)
	copts := []openaicompat.ClientOption{
		openaicompat.WithHTTPClient(&http.Client{Timeout: backendProbeTimeout}),
	}
	var hit string
	var derr error
	if o.guardCandidate != nil {
		// Guarded scan (#477): each candidate probes through its own bound
		// client, so discovery traffic carries the discovery capability and
		// can never leave the candidate's loopback origin.
		hit, derr = probeCandidatesGuarded(ctx, candidates, model, o)
	} else {
		hit, derr = o.prober(ctx, candidates, model, copts...)
	}
	if derr != nil {
		res := backendResolution{warns: []string{
			fmt.Sprintf("openai-compat backend discovery: %q", derr), // quoted: may carry a candidate server's text
		}}
		// A canceled scan stopped; it did not find that no server serves
		// the model, so no caller draws a miss with a start-the-server fix.
		if ctx.Err() == nil {
			res.issues = []backendIssue{{kind: backendNoServer, provider: key, model: model}}
		}
		return res, nil
	}
	if hit == strings.TrimRight(pc.BaseURL, "/") {
		return backendResolution{}, nil // configured URL serves; nothing to do
	}
	return backendResolution{
		providerKey: key,
		baseURL:     hit,
		source:      "discovered",
		notice: fmt.Sprintf("openai-compat backend: resolved to %s (configured %s did not serve %s)",
			displayBaseURL(hit), displayBaseURL(pc.BaseURL), quotedField(model)),
	}, nil
}

// probeCandidatesGuarded runs the discovery scan one candidate at a time,
// each through the guarded client and capability-bound context supplied by
// guardCandidate. The first candidate that serves the model wins, matching
// the shared-prober loop; a guard refusal for a candidate skips it the same
// way a probe failure would.
func probeCandidatesGuarded(ctx context.Context, candidates []string, model string, o backendResolveOpts) (string, error) {
	var errs []string
	for _, cand := range candidates {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		hc, bctx, err := o.guardCandidate(cand)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		copts := []openaicompat.ClientOption{openaicompat.WithHTTPClient(hc)}
		hit, err := o.prober(bctx, []string{cand}, model, copts...)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		return hit, nil
	}
	return "", fmt.Errorf("no candidate serves %q: %s", model, strings.Join(errs, "; "))
}

// openAICompatTargetFromRoute is the plan-derived twin of
// openAICompatAgentTarget (#477 D8): the target is the ROUTE's primary
// selector, so discovery follows whatever chain the mode actually runs on. A
// recommend route has no single primary and disables discovery, exactly as
// an absent defaults.agent does on the legacy path.
func openAICompatTargetFromRoute(cfg *config.Config, route providerbootstrap.PlannedRoute) (providerKey, model string, ok bool) {
	if cfg == nil || route.Recommend || len(route.Chain) == 0 {
		return "", "", false
	}
	mk, selOK := parseSelector(route.Chain[0])
	if !selOK {
		return "", "", false
	}
	pc, present := cfg.Providers[mk.Provider]
	if !present || pc.APIFormat != "openai-compat" {
		return "", "", false
	}
	return mk.Provider, mk.Model, true
}

// explicitBaseURL applies the explicit-override precedence: -base-url flag
// first, then GO_LLM_BASE_URL. Returns ("", "", nil) when neither is set.
//
// Validation is deliberately fatal even when no openai-compat target exists
// to apply the value to (where a VALID value is merely warn-and-ignored): a
// malformed override is a misconfiguration the user should notice, not one
// that starts failing only on the day the config gains an openai-compat
// provider.
func explicitBaseURL(flagVal string, flagSet bool, lookupEnv func(string) (string, bool)) (val, source string, err error) {
	if flagSet {
		v, err := validateBaseURLOverride(flagVal, sourceFlagBaseURL)
		if err != nil {
			return "", "", err
		}
		return v, sourceFlagBaseURL, nil
	}
	if raw, ok := lookupEnv(sourceEnvBaseURL); ok {
		v, err := validateBaseURLOverride(raw, sourceEnvBaseURL)
		if err != nil {
			return "", "", err
		}
		return v, sourceEnvBaseURL, nil
	}
	return "", "", nil
}

// openAICompatAgentTarget resolves the primary agent-chain model to its
// openai-compat provider: defaults.agent -> RoleFallbackChain[0] -> provider
// key + wire model name. ok=false (discovery and -base-url no-op) when cfg is
// nil, defaults.agent is absent (recommend mode), the chain cannot resolve,
// or the primary's provider is not api_format "openai-compat". Chain errors
// are NOT reported here — resolveAgentChain runs later on the effective
// config and stays the authority on fatal chain problems.
func openAICompatAgentTarget(cfg *config.Config) (providerKey, model string, ok bool) {
	if cfg == nil {
		return "", "", false
	}
	if _, present := cfg.Defaults["agent"]; !present {
		return "", "", false
	}
	chain, err := cfg.RoleFallbackChain("agent")
	if err != nil || len(chain) == 0 {
		return "", "", false
	}
	mk, selOK := parseSelector(chain[0])
	if !selOK {
		return "", "", false
	}
	pc, present := cfg.Providers[mk.Provider]
	if !present || pc.APIFormat != "openai-compat" {
		return "", "", false
	}
	return mk.Provider, mk.Model, true
}

// isLoopbackURL reports whether the URL's host is loopback. Only a literal
// qualifies: "localhost" or an IP for which IsLoopback holds. No DNS lookups
// — a hostname that merely resolves to 127.0.0.1 does not arm the scan.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname() // strips port and IPv6 brackets
	if strings.EqualFold(host, "localhost") {
		// Hostnames are case-insensitive (RFC 4343); "Localhost" must arm
		// the scan the same as "localhost".
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// scanCandidates builds the discovery candidate list: the configured URL
// first (it may serve after a transient failure), then the loopback scan
// band. String-deduped and order-preserving; equivalent hosts spelled
// differently (localhost vs 127.0.0.1) probe twice, which is harmless.
func scanCandidates(configured string) []string {
	seen := make(map[string]bool, backendScanPortHigh-backendScanPortLow+2)
	out := make([]string, 0, backendScanPortHigh-backendScanPortLow+2)
	add := func(u string) {
		u = strings.TrimRight(u, "/")
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	add(configured)
	for p := backendScanPortLow; p <= backendScanPortHigh; p++ {
		add(fmt.Sprintf("http://127.0.0.1:%d", p))
	}
	return out
}
