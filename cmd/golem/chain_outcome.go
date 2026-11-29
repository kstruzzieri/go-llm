package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// Chain-check outcomes (#857): every decision the tool-capability preflight
// makes, typed, beside the frozen warning strings machine output keeps. The
// human writers render them through groupOutcomes and outcomeEntry; nothing
// here performs I/O.

// chainKind names the chain a check ran on.
type chainKind uint8

const (
	chainAgent chainKind = iota // the active route
	chainDispatch
	chainRecommend
)

// outcomeCause is the bounded result of one chain check decision.
type outcomeCause uint8

const (
	outcomePassed          outcomeCause = iota // CapProbeYes, or a declared capability
	outcomeDeferred                            // a resolver, but probing is past the first capable entry
	outcomeNotListed                           // the lookup error wraps provider.ErrModelNotFound
	outcomeNoToolCall                          // CapProbeNo, from any source
	outcomeInconclusive                        // CapProbeInconclusive
	outcomeNotChecked                          // ErrAutomaticProbeBudgetExhausted
	outcomeNotDeclared                         // no resolver, zero profiles, or an empty state
	outcomeStoreUnreadable                     // ErrEvidenceUnreadable
	outcomeUnbound                             // ErrEvidenceUnbound
	outcomeLookupFailed                        // any other lookup error
	outcomeCheckFailed                         // any other resolver error
	outcomeNoCandidate                         // recommendation confirmed nothing; no check was refused or failed
)

// lookupKind classifies a failed request. lookupOther is the zero value.
type lookupKind uint8

const (
	lookupOther        lookupKind = iota // malformed replies, missing data, policy errors
	lookupTimeout                        // a deadline or a net.Error timeout
	lookupHTTP                           // the server answered with a status
	lookupTransport                      // a *net.OpError or *url.Error none of the below
	lookupRefused                        // the connection was refused (ECONNREFUSED)
	lookupHostNotFound                   // the host name did not resolve (*net.DNSError)
	lookupCertificate                    // the TLS handshake or certificate failed
)

// lookupDetail is a failed request's safe detail: a known operation, the
// numeric status and a canonical endpoint, never the server's text.
type lookupDetail struct {
	kind      lookupKind
	operation string // "model list (GET <path>)", "model detail" or "tool check"
	status    int
	endpoint  string // displayBaseURL of the provider's base_url, or ""
}

// chainOutcome is one decision about one chain entry. position is 0 for the
// primary, n for fallback n, and -1 for a recommendation-level outcome. An
// empty key.Provider makes it providerless.
type chainOutcome struct {
	chain              chainKind
	selector           string
	key                provider.ModelKey
	position, chainLen int
	roles              []string // the traversal roles that named the selector
	cause              outcomeCause
	lookup             lookupDetail
}

// display is the selector as shown: qualified whenever the provider is known,
// so a bare selector's per-provider outcome names its provider.
func (o chainOutcome) display() string {
	if o.key.Provider != "" {
		return o.key.String()
	}
	return o.selector
}

// chainRoute is the chain a preflight checks. label is the frozen warning
// label (the use case for the active chain, dispatchPreflightLabel for
// dispatch); useCase is the routing use case. Human copy never uses label.
type chainRoute struct {
	chain          []string
	roles          [][]string // parallel to chain
	useCase, label string
	kind           chainKind
}

// classifyLookup gives a failed request's kind and, for an HTTP answer, its
// status. Every kind comes from Go's own error types, never from text.
func classifyLookup(err error) (lookupKind, int) {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return lookupTimeout, 0
	}
	var hs httpStatuser
	if errors.As(err, &hs) {
		return lookupHTTP, hs.HTTPStatusCode()
	}
	var (
		dns     *net.DNSError
		verify  *tls.CertificateVerificationError
		record  tls.RecordHeaderError
		unknown x509.UnknownAuthorityError
		host    x509.HostnameError
		invalid x509.CertificateInvalidError
	)
	switch {
	// Windows reports a refused connection as WSAECONNREFUSED (10061).
	case errors.Is(err, syscall.ECONNREFUSED), runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10061)):
		return lookupRefused, 0
	case errors.As(err, &dns):
		return lookupHostNotFound, 0
	case errors.As(err, &verify), errors.As(err, &record), errors.As(err, &unknown), errors.As(err, &host), errors.As(err, &invalid):
		return lookupCertificate, 0
	}
	var oe *net.OpError
	var ue *url.Error
	if errors.As(err, &oe) || errors.As(err, &ue) {
		return lookupTransport, 0
	}
	return lookupOther, 0
}

// lookupDetailFor builds the detail of a failed request to prov. An empty op
// is the model list, named with the provider's discovery path when known.
func lookupDetailFor(resolve endpointResolver, prov, op string, err error) lookupDetail {
	ep, ok := resolvePreflightEndpoint(resolve, prov)
	if op == "" {
		op = "model list"
		if ok && ep.ModelsPath != "" {
			op += " (GET " + ep.ModelsPath + ")"
		}
	}
	d := lookupDetail{operation: op}
	if ok && ep.BaseURL != "" {
		d.endpoint = displayBaseURL(ep.BaseURL)
	}
	d.kind, d.status = classifyLookup(err)
	return d
}

// lookupOutcome turns a Lookup or LookupAny error into o's outcome. A
// providerless o (an aggregate LookupAny error) stays lookupOther.
func lookupOutcome(o chainOutcome, resolve endpointResolver, err error) chainOutcome {
	if errors.Is(err, provider.ErrModelNotFound) {
		o.cause = outcomeNotListed
		return o
	}
	o.cause = outcomeLookupFailed
	var detail *provider.ModelDetailError
	if errors.As(err, &detail) {
		o.key = detail.Key
		o.lookup = lookupDetailFor(resolve, detail.Key.Provider, "model detail", detail.Err)
		return o
	}
	if o.key.Provider != "" {
		o.lookup = lookupDetailFor(resolve, o.key.Provider, "", err)
	}
	return o
}

// repairFacts is what a repair line may name: the config to edit, the
// override that set a provider's URL, a key's source (never its value), and
// which models the config declares or puts in the agent chain.
type repairFacts struct {
	configPath      string // shortHome(configRepairPath(origin, loaded))
	loaded          bool
	defaultsKey     string // defaults.agent, or defaults.planning for -goal
	overrideFor     func(provider string) string
	keySourceFor    func(provider string) (source string, literal bool) // env names, or a literal api_key in configPath
	explicitCapsFor func(provider.ModelKey) bool
	inAgentChain    func(provider.ModelKey) bool
	rolesFor        func(chainOutcome) []string
}

// The accessors below read repairFacts' function fields. A nil func is "no
// fact": no roles, no override, no key source, not explicit, not in the agent
// chain. So a zero repairFacts renders, naming nothing it cannot back.

func (rf repairFacts) roles(o chainOutcome) []string {
	if rf.rolesFor == nil {
		return nil
	}
	return rf.rolesFor(o)
}

func (rf repairFacts) override(p string) string {
	if rf.overrideFor == nil {
		return ""
	}
	return rf.overrideFor(p)
}

func (rf repairFacts) keySource(p string) (source string, literal bool) {
	if rf.keySourceFor == nil {
		return "", false
	}
	return rf.keySourceFor(p)
}

// probeAllPointer says the -probe-all pointer applies: an undeclared
// agent-chain model (the checker skips explicit declarations).
func (rf repairFacts) probeAllPointer(k provider.ModelKey) bool {
	return rf.inAgentChain != nil && rf.inAgentChain(k) && (rf.explicitCapsFor == nil || !rf.explicitCapsFor(k))
}

// newRepairFacts captures the repair facts for one run. keySources is the map
// the startup admission renders (keySourceLines); resolve supplies the
// OpenAI-compatible override source. ollamaOverride says -ollama-url was
// passed; it targets only a provider named ollama speaking the ollama format.
func newRepairFacts(cfg *config.Config, origin config.Origin, loaded bool, planning bool, ollamaOverride bool, keySources map[string]string, resolve endpointResolver) repairFacts {
	rf := repairFacts{configPath: shortHome(configRepairPath(origin, loaded)), loaded: loaded, defaultsKey: "defaults.agent"}
	if planning {
		rf.defaultsKey = "defaults.planning"
	}
	agentChain := map[provider.ModelKey]bool{}
	if route, err := providerbootstrap.PlanAgentRoute(cfg); err == nil {
		for _, sel := range route.Chain {
			if k, ok := parseSelector(sel); ok {
				agentChain[k] = true
			}
		}
	}
	explicit := map[provider.ModelKey]bool{}
	ollamaFormat := cfg == nil // configless runs default to an ollama provider named ollama
	if cfg != nil {
		for _, m := range cfg.Models {
			if len(m.Capabilities) > 0 {
				explicit[provider.ModelKey{Provider: m.Provider, Model: m.Name}] = true
			}
		}
		pc, ok := cfg.Providers["ollama"]
		ollamaFormat = ok && (pc.APIFormat == "" || pc.APIFormat == "ollama")
	}
	rf.overrideFor = func(p string) string {
		if ep, ok := resolvePreflightEndpoint(resolve, p); ok && ep.Source != "" {
			return ep.Source
		}
		if ollamaOverride && p == "ollama" && ollamaFormat {
			return "-ollama-url"
		}
		return ""
	}
	rf.keySourceFor = func(p string) (string, bool) {
		line := keySources[p]
		if names, ok := strings.CutPrefix(line, "sends api_key from "); ok {
			return names, false
		}
		return "", line == "sends a literal api_key"
	}
	rf.explicitCapsFor = func(k provider.ModelKey) bool { return explicit[k] }
	rf.inAgentChain = func(k provider.ModelKey) bool { return agentChain[k] }
	rf.rolesFor = func(o chainOutcome) []string { return o.roles }
	return rf
}

// preflightOutcomeError is the outermost wrapper of every preflight error. It
// keeps Error and Unwrap byte-identical and carries the outcomes, plus what a
// human writer needs to render them.
type preflightOutcomeError struct {
	err      error
	outcomes []chainOutcome
	legacy   []string // backend warnings folded into the fatal message
	noColor  bool
	facts    repairFacts
}

func (e *preflightOutcomeError) Error() string { return e.err.Error() }
func (e *preflightOutcomeError) Unwrap() error { return e.err }

// preflightOutcomesOf finds the outcome carrier in err's chain.
func preflightOutcomesOf(err error) (*preflightOutcomeError, bool) {
	var target *preflightOutcomeError
	ok := errors.As(err, &target)
	return target, ok
}

// repairAction is how a not-listed entry is repaired. Every other cause has
// its own action, actionOwn.
type repairAction uint8

const (
	actionOwn         repairAction = iota
	actionSetRole                  // a missing primary named by roles
	actionSetOrRemove              // a missing fallback named by roles
	actionPickListed               // a missing direct selector: no role to name
)

func repairActionOf(o chainOutcome, rf repairFacts) repairAction {
	switch {
	case o.cause != outcomeNotListed:
		return actionOwn
	case len(rf.roles(o)) == 0:
		return actionPickListed
	case o.position == 0:
		return actionSetRole
	default:
		return actionSetOrRemove
	}
}

// groupOutcomes groups outcomes for display (section 10), in first-seen
// order. Outcomes of a known provider group: not-listed ones by chain,
// provider and repair action, failed lookups by chain, provider and the
// failure (kind, status, operation), so a provider that is down is one entry.
// Every other outcome, a providerless one (a bare selector) included, stands
// alone. Passed is dropped, and deferred unless keepDeferred (the
// successful-switch writers).
func groupOutcomes(outs []chainOutcome, rf repairFacts, keepDeferred bool) [][]chainOutcome {
	type groupKey struct {
		chain    chainKind
		provider string
		cause    outcomeCause
		action   repairAction
		lookup   lookupDetail
	}
	var groups [][]chainOutcome
	at := map[groupKey]int{}
	for _, o := range outs {
		if o.cause == outcomePassed || (o.cause == outcomeDeferred && !keepDeferred) {
			continue
		}
		if (o.cause == outcomeNotListed || o.cause == outcomeLookupFailed) && o.key.Provider != "" {
			k := groupKey{o.chain, o.key.Provider, o.cause, repairActionOf(o, rf), o.lookup}
			if i, ok := at[k]; ok {
				groups[i] = append(groups[i], o)
				continue
			}
			at[k] = len(groups)
		}
		groups = append(groups, []chainOutcome{o})
	}
	return groups
}

// callerKind is the human writer an entry is worded for.
type callerKind uint8

const (
	callerFatal callerKind = iota
	callerSwitchRefused
	callerSwitchWarned
	callerRecipeWarned
	callerRecipeRefused
)

// consequence says what the group's outcome means for this caller.
func (c callerKind) consequence(cause outcomeCause) string {
	switch c {
	case callerSwitchRefused:
		if cause == outcomeNotChecked {
			return "It may still work; golem keeps the current model."
		}
		return "Golem keeps the current model."
	case callerSwitchWarned:
		return "The chain passed its check; /model shows it."
	case callerRecipeWarned:
		return "The hinted chain passed its check for this goal."
	case callerRecipeRefused:
		return "The recipe's goal does not run; the current model stays."
	default:
		return "Golem does not start."
	}
}

// field is an untrusted name, cleaned and kept whole.
func field(s string) textPart { return keep(displayField(s)) }

// parts flattens strings (plain), parts and part slices into one line.
func parts(items ...any) []textPart {
	var out []textPart
	for _, it := range items {
		switch v := it.(type) {
		case string:
			out = append(out, plain(v))
		case textPart:
			out = append(out, v)
		case []textPart:
			out = append(out, v...)
		default:
			panic(fmt.Sprintf("parts: unsupported %T", it))
		}
	}
	return out
}

// outcomeEntry words one group for caller (the copy table, #857 18.5).
func outcomeEntry(group []chainOutcome, caller callerKind, rf repairFacts) attentionEntry {
	o := group[0]
	e := attentionEntry{consequence: caller.consequence(o.cause), detail: lookupDetailText(o.lookup)}
	sel := []textPart{field(o.display())}
	if o.chainLen > 1 {
		pos := " (primary)"
		if o.position > 0 {
			pos = fmt.Sprintf(" (fallback %d)", o.position)
		}
		sel = append(sel, plain(pos))
	}
	cfg, prov := field(rf.configPath), field(o.key.Provider)
	switch o.cause {
	case outcomeNotListed:
		e.headline, e.fix = notListedEntry(group, rf)
	case outcomeNoToolCall:
		e.headline, e.fix = parts(sel, " is recorded as not calling tools"), declareFix(o, rf)
	case outcomeDeferred:
		e.headline = parts(sel, " will be checked before golem first routes to it")
	case outcomeInconclusive:
		e.headline, e.reason, e.fix = parts(sel, " is not confirmed to call tools"), "The tool-call check was inconclusive.", declareFix(o, rf)
	case outcomeNotChecked:
		e.headline, e.reason, e.fix = parts(sel, " was not checked"), "This run's automatic checks are used up.", declareFix(o, rf)
	case outcomeNotDeclared:
		e.headline, e.fix = parts(sel, " is not declared with chat, stream and tool_call"), declareFix(o, rf)
	case outcomeStoreUnreadable:
		e.headline, e.fix = parts(sel, " was not checked: the capability store could not be read"), parts("run golem again")
	case outcomeUnbound:
		e.headline = parts(sel, " was not checked: ", prov, " has no evidence binding")
		if ov := rf.override(o.key.Provider); ov != "" {
			e.fix = parts("fix ", field(ov))
		} else {
			e.fix = parts("check ", prov, "'s base_url in ", cfg)
		}
	case outcomeLookupFailed:
		e.headline, e.fix = lookupEntry(group, sel, rf)
	case outcomeCheckFailed:
		if authFailure(o.lookup) {
			e.headline, e.fix = parts(prov, " refused the tool check for ", sel, " (", keep(fmt.Sprintf("HTTP %d", o.lookup.status)), ")"), keyFix(o, rf)
		} else {
			e.headline, e.fix = parts(sel, "'s tool-call check failed"), declareFixLed(o, rf, "run golem again; if it keeps failing and you know it calls tools")
		}
	case outcomeNoCandidate:
		e.headline = parts("no recommended model could be confirmed to call tools")
		e.fix = parts("set "+rf.defaultsKey+" in ", cfg, " to a role whose model calls tools")
	}
	return e
}

// outcomeEntries words every group for caller.
func outcomeEntries(groups [][]chainOutcome, caller callerKind, rf repairFacts) []attentionEntry {
	entries := make([]attentionEntry, len(groups))
	for i, g := range groups {
		entries[i] = outcomeEntry(g, caller, rf)
	}
	return entries
}

func authFailure(l lookupDetail) bool {
	return l.kind == lookupHTTP && (l.status == http.StatusUnauthorized || l.status == http.StatusForbidden)
}

// atEndpoint is " at <endpoint>", or nothing when the endpoint is unknown.
func atEndpoint(ep string) []textPart {
	if ep == "" {
		return nil
	}
	return parts(" at ", keep(ep))
}

// lookupEntry words a group of lookup failures by its kind, naming the
// affected models once.
func lookupEntry(group []chainOutcome, sel []textPart, rf repairFacts) (headline, fix []textPart) {
	o := group[0]
	cfg := field(rf.configPath)
	if o.key.Provider == "" {
		headline = parts("model recommendation could not list any models")
		if o.position >= 0 {
			headline = parts("no configured provider could look up ", sel)
		}
		return headline, parts("check that the model servers in ", cfg, " are running")
	}
	subject := sel
	if len(group) > 1 {
		var models []textPart
		for i, m := range group {
			if i > 0 {
				models = append(models, plain(", "))
			}
			models = append(models, field(m.key.Model))
		}
		subject = parts(fmt.Sprintf("%d models: ", len(group)), models)
	}
	l, prov := o.lookup, field(o.key.Provider)
	switch {
	case authFailure(l):
		return parts(prov, " refused the "+l.operation+" request for ", subject, " (", keep(fmt.Sprintf("HTTP %d", l.status)), ")"), keyFix(o, rf)
	case l.kind == lookupRefused:
		return parts(prov, " refused the connection", atEndpoint(l.endpoint), " for ", subject), parts("check that ", prov, " is running", atEndpoint(l.endpoint))
	case l.kind == lookupHostNotFound:
		headline = parts(prov, "'s host was not found", atEndpoint(l.endpoint), " for ", subject)
		if ov := rf.override(o.key.Provider); ov != "" {
			return headline, parts("check the host name in ", field(ov))
		}
		return headline, parts("check the host name in ", prov, "'s base_url")
	case l.kind == lookupCertificate:
		return parts(prov, "'s certificate was not accepted", atEndpoint(l.endpoint), " for ", subject), parts("check ", prov, "'s certificate or base_url scheme")
	case l.kind == lookupHTTP && l.status == http.StatusNotFound && strings.HasPrefix(l.operation, "model list"):
		headline = parts(prov, " has no model list", atEndpoint(l.endpoint), " for ", subject)
	case l.kind == lookupHTTP:
		headline = parts(prov, " answered the "+l.operation+" request for ", subject, " with ", keep(fmt.Sprintf("HTTP %d", l.status)))
	case l.kind == lookupTimeout:
		headline = parts(prov, " did not answer the "+l.operation+" request for ", subject, " in time")
	case l.kind == lookupTransport:
		headline = parts(prov, " could not be reached", atEndpoint(l.endpoint), " for ", subject)
	default:
		server := parts("check the server", atEndpoint(l.endpoint))
		if l.endpoint == "" {
			server = parts("check ", prov, "'s server")
		}
		return parts(prov, "'s "+l.operation+" for ", subject, " failed"), parts(server, ", or run golem again")
	}
	fix = parts("check that ", prov, " is running", atEndpoint(l.endpoint), ", or fix ")
	if ov := rf.override(o.key.Provider); ov != "" {
		return headline, parts(fix, field(ov))
	}
	return headline, parts(fix, "its base_url in ", cfg)
}

// keyFix names where the provider's api key comes from, never its value.
func keyFix(o chainOutcome, rf repairFacts) []textPart {
	switch src, literal := rf.keySource(o.key.Provider); {
	case literal:
		return parts("check its api key (the literal api_key in ", field(rf.configPath), ")")
	case src == "":
		return parts("check its api key in ", field(rf.configPath))
	default:
		return parts("check its api key (", field(src), ")")
	}
}

// declareFix is the model-level declaration repair, plus the -probe-all
// pointer for an undeclared agent-chain model. It names no role.
func declareFix(o chainOutcome, rf repairFacts) []textPart {
	return declareFixLed(o, rf, "if you know it calls tools")
}

// declareFixLed is declareFix with its condition clause replaced by lead.
func declareFixLed(o chainOutcome, rf repairFacts, lead string) []textPart {
	fix := parts(lead+`, declare "chat", "stream" and "tool_call" for `, field(o.display()),
		" in ", field(rf.configPath), ", then restart golem (see docs/golem.md, Capability checks)")
	if rf.probeAllPointer(o.key) {
		fix = parts(fix, "; or have golem test it: ", keep("golem models -probe-all"),
			", run with the same config and server flags (see docs/golem.md, Capability checks)")
	}
	return fix
}

// notListedEntry words a group of models a provider does not list.
func notListedEntry(group []chainOutcome, rf repairFacts) (headline, fix []textPart) {
	o := group[0]
	var models []textPart
	var roleNames []string
	for i, m := range group {
		if i > 0 {
			models = append(models, plain(", "))
		}
		models = append(models, field(m.key.Model))
		for _, r := range rf.roles(m) {
			if !slices.Contains(roleNames, r) {
				roleNames = append(roleNames, r)
			}
		}
	}
	var roles []textPart
	for i, r := range roleNames {
		switch {
		case i == 0:
		case i == len(roleNames)-1:
			roles = append(roles, plain(" and "))
		default:
			roles = append(roles, plain(", "))
		}
		roles = append(roles, field(r))
	}
	action := repairActionOf(o, rf)
	var names []textPart
	switch {
	case len(group) > 1 && action == actionSetOrRemove:
		names = parts(fmt.Sprintf("%d fallback models: ", len(group)), models)
	case len(group) > 1:
		names = parts(fmt.Sprintf("%d models: ", len(group)), models)
	case o.chainLen <= 1: // a one-entry chain (such as a direct /model set p/m; a role selector walks its fallbacks) has no primary to speak of
		names = parts("model ", models)
	case o.position <= 0:
		names = parts("the primary model ", models)
	default:
		names = parts("fallback model ", models)
	}
	lister := field(o.key.Provider)
	headline = parts(lister, " doesn't list ", names)
	if o.key.Provider == "" { // providerless: never an empty name
		lister = plain("one of the configured providers")
		headline = parts("no configured provider lists ", names)
	}
	cfg := field(rf.configPath)
	switch {
	case action == actionSetRole:
		fix = parts("in ", cfg, ", set ", roles, " to a model name ", lister, " lists")
	case action == actionSetOrRemove && len(roleNames) == 1:
		fix = parts("in ", cfg, ", set ", roles, " to a model name ", lister, " lists, or remove it from the fallback lists")
	case action == actionSetOrRemove:
		fix = parts("in ", cfg, ", set ", roles, " to model names ", lister, " lists, or remove them from the fallback lists")
	default:
		fix = parts("pick a model name ", lister, " lists")
	}
	return headline, fix
}

// lookupDetailText is the -v detail of a failed request, from bounded facts only.
func lookupDetailText(l lookupDetail) string {
	var tail string
	switch l.kind {
	case lookupHTTP:
		tail = strings.TrimSpace("HTTP " + strconv.Itoa(l.status) + " " + http.StatusText(l.status))
	case lookupTimeout:
		tail = "timed out"
	case lookupTransport:
		tail = "no response"
	case lookupRefused:
		tail = "connection refused"
	case lookupHostNotFound:
		tail = "host not found"
	case lookupCertificate:
		tail = "certificate not accepted"
	default:
		return ""
	}
	if l.endpoint != "" {
		return l.operation + " at " + l.endpoint + ": " + tail
	}
	return l.operation + ": " + tail
}

// automaticChecksUsedUpProgress is the budget_exhausted progress line's
// reason: a self-contained fact, since a route-time refusal has no command
// response after it. automaticChecksUsedUp still feeds the frozen warnings.
const automaticChecksUsedUpProgress = "this run's automatic checks are used up"
