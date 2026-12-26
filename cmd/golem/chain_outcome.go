package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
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
	outcomeNoCandidate                         // recommendation found no candidate and has no specific check outcome
)

const recommendationUnconfirmed = "no recommended model could be confirmed to call tools"

// lookupKind classifies a failed request. lookupOther is the zero value.
type lookupKind uint8

const (
	lookupOther             lookupKind = iota // malformed replies, missing data, policy errors
	lookupTimeout                             // a deadline or a net.Error timeout
	lookupHTTP                                // the server answered with a status
	lookupTransport                           // a *net.OpError or *url.Error none of the below
	lookupRefused                             // the connection was refused (ECONNREFUSED)
	lookupHostNotFound                        // the resolver answered that the host does not exist (*net.DNSError.IsNotFound)
	lookupCertificate                         // the TLS handshake or certificate failed
	lookupProxy                               // the proxy dial failed or the proxy answered 407
	lookupTransportViaProxy                   // no provider response through a proxy; either hop may have failed
	lookupTimeoutViaProxy                     // the proxied request timed out; the failing hop is unknown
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
	check              provider.ToolCallEvidence // an inconclusive check's stored reason and cooldown
}

// settled reports whether o is a check that passed or a diagnosis an entry
// draws: every cause but a deferred one, which groupOutcomes drops from
// needs attention with the passed ones.
func (o chainOutcome) settled() bool { return o.cause != outcomeDeferred }

// display is the selector as shown: qualified whenever the provider is known,
// so a bare selector's per-provider outcome names its provider.
func (o chainOutcome) display() string {
	if o.key.Provider != "" {
		return o.key.String()
	}
	return o.selector
}

// shown is the outcome's model as a human line names it. A recommendation
// candidate's model name is the server's listing's, so the line names the
// configured provider instead (#917); every other outcome names its display
// selector.
func (o chainOutcome) shown() []textPart {
	if o.chain == chainRecommend && o.key.Provider != "" {
		return parts(cappedNamePart(o.key.Provider), "'s recommended model")
	}
	if o.cause == outcomeDeferred {
		return parts(field(o.display()))
	}
	return parts(cappedNamePart(o.display()))
}

// chainRoute is the chain a preflight checks. label is the frozen warning
// label (the use case for the active chain, dispatchPreflightLabel for
// dispatch). Human copy never uses label.
type chainRoute struct {
	chain []string
	roles [][]string // empty, or parallel to chain (BuildNetworkPlan enforces it)
	label string
	kind  chainKind
}

// classifyLookup gives a failed request's kind and, for an HTTP answer, its
// status. Every kind comes from Go's own error types, never from text. A
// failed proxy comes first: whatever failed inside it, timeouts included, is
// never the provider's fault, and only a proxy answers 407.
func classifyLookup(err error) (lookupKind, int) {
	if viaProxy(err) {
		return lookupProxy, 0
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return lookupTimeout, 0
	}
	var hs httpStatuser
	if errors.As(err, &hs) {
		if hs.HTTPStatusCode() == http.StatusProxyAuthRequired {
			return lookupProxy, 0
		}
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
	case errors.As(err, &dns) && dns.IsNotFound: // a resolver that could not answer says nothing about the name
		return lookupHostNotFound, 0
	case errors.As(err, &verify), errors.As(err, &record), errors.As(err, &unknown), errors.As(err, &host), errors.As(err, &invalid):
		return lookupCertificate, 0
	}
	// golem's own refusals (a denied destination, a refused redirect, an
	// invalid one) arrive inside *url.Error but are not the network's, and
	// neither is a URL that did not parse (url.Parse's Op is "parse"; a
	// request's is its method): a local typo such as a malformed SQLite URI.
	if errors.Is(err, provider.ErrDestinationDenied) || errors.Is(err, provider.ErrDestinationInvalid) {
		return lookupOther, 0
	}
	var oe *net.OpError
	var ue *url.Error
	if errors.As(err, &ue) && ue.Op == "parse" {
		return lookupOther, 0
	}
	// A listener's own failure (a workbench port, its Shutdown) is local,
	// never a remote outcome: its errno words name it.
	if errors.As(err, &oe) && (oe.Op == "listen" || oe.Op == "accept" || oe.Op == "close") {
		return lookupOther, 0
	}
	if errors.As(err, &oe) || errors.As(err, &ue) {
		return lookupTransport, 0
	}
	return lookupOther, 0
}

// viaProxy reports whether any *net.OpError in err's chain is the transport's
// failed proxy dial, which net/http marks with Op "proxyconnect".
func viaProxy(err error) bool {
	var oe *net.OpError
	for errors.As(err, &oe) {
		if oe.Op == "proxyconnect" {
			return true
		}
		err = oe.Err
	}
	return false
}

// proxiedKind records the route of an ambiguous transport failure. A timeout,
// a lost upstream connection and a rejected HTTPS CONNECT (which net/http
// may report without a typed cause) cannot identify the failing hop. A local
// destination bypasses the proxy even if the environment would select one.
func proxiedKind(kind lookupKind, baseURL string, proxy func(*http.Request) (*url.URL, error)) lookupKind {
	if (kind != lookupTransport && kind != lookupTimeout) || baseURL == "" || proxy == nil {
		return kind
	}
	if _, local, err := provider.CanonicalEndpoint(baseURL); err != nil || local {
		return kind
	}
	req, err := http.NewRequest(http.MethodGet, baseURL, nil)
	if err != nil {
		return kind
	}
	if u, err := proxy(req); err == nil && u != nil {
		if kind == lookupTimeout {
			return lookupTimeoutViaProxy
		}
		return lookupTransportViaProxy
	}
	return kind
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
	if ok {
		d.kind = proxiedKind(d.kind, ep.BaseURL, ep.Proxy)
	}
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

// repairFacts is what a repair line may name: the config to edit (only when
// one was loaded) or the file to create (a configless run), the configured
// providers and their endpoints, the override that set a provider's URL or
// the flag that can, a key's source (never its value), and which models the
// config declares or puts in the agent chain. A zero repairFacts names none
// of them, and no repair prints an empty slot for a missing fact.
type repairFacts struct {
	configPath      string // shortHome(configRepairPath(origin, loaded)); "" when unknown
	loaded          bool   // configPath was loaded; otherwise it is where golem would read one
	defaultsKey     string // defaults.agent, or defaults.planning for -goal
	providers       []string
	endpointFor     func(provider string) string // display endpoint, or ""
	overrideFor     func(provider string) string
	flagFor         func(provider string) string                        // the flag that sets the URL of a configless provider
	keySourceFor    func(provider string) (source string, literal bool) // env names, or a literal api_key in configPath
	explicitCapsFor func(provider.ModelKey) bool
	inAgentChain    func(provider.ModelKey) bool
	rolesFor        func(chainOutcome) []string
	// readsSaved and probeAllElsewhere decide whether golem models
	// -probe-all can help (repairRun).
	readsSaved        bool
	probeAllElsewhere []string
	// now is the display clock an inconclusive check's cooldown is judged
	// against; zero is the time the entry is drawn (displayNow).
	now time.Time
}

// repairRun is what a run or session adds to its repair facts beyond the
// config: its mode, the overrides it passed and what it reads.
type repairRun struct {
	planning       bool // a -goal run: the repair names defaults.planning
	ollamaOverride bool // -ollama-url was passed
	readsSaved     bool // readsSavedAnswers: a resolver and a store on disk
	// probeAllElsewhere lists providers where golem models -probe-all could
	// check a different endpoint from this run (probeAllElsewhere).
	probeAllElsewhere []string
}

// The accessors below read repairFacts' function fields. A nil func is "no
// fact": no roles, no endpoint, no override or flag, no key source, not
// explicit, not in the agent chain. So a zero repairFacts renders, naming
// nothing it cannot back.

// displayNow is the display clock now names: now itself, or the time it is
// drawn when now is zero. repairFacts.now and outcomeChainLine's now both
// read a zero this way.
func displayNow(now time.Time) time.Time {
	if now.IsZero() {
		return time.Now()
	}
	return now
}

func (rf repairFacts) roles(o chainOutcome) []string {
	if rf.rolesFor == nil {
		return nil
	}
	return rf.rolesFor(o)
}

func (rf repairFacts) endpoint(p string) string {
	if rf.endpointFor == nil {
		return ""
	}
	return rf.endpointFor(p)
}

func (rf repairFacts) override(p string) string {
	if rf.overrideFor == nil {
		return ""
	}
	return rf.overrideFor(p)
}

func (rf repairFacts) flag(p string) string {
	if rf.flagFor == nil {
		return ""
	}
	return rf.flagFor(p)
}

func (rf repairFacts) keySource(p string) (source string, literal bool) {
	if rf.keySourceFor == nil {
		return "", false
	}
	return rf.keySourceFor(p)
}

// edits says a loaded config can be named for an edit; creates says a
// configless run can name the file golem would read.
func (rf repairFacts) edits() bool   { return rf.loaded && rf.configPath != "" }
func (rf repairFacts) creates() bool { return !rf.loaded && rf.configPath != "" }

// probeAllPointer says the -probe-all pointer can help: a check it would
// redo (inconclusive, not checked or failed; a recorded no is fresh and is
// not checked again) of an undeclared agent-chain model (the checker skips
// explicit declarations), in a run that reads saved answers, where golem
// models reaches the model's provider at the same endpoint.
func (rf repairFacts) probeAllPointer(o chainOutcome) bool {
	switch o.cause {
	case outcomeInconclusive, outcomeNotChecked, outcomeCheckFailed:
	default:
		return false
	}
	return rf.readsSaved && !slices.Contains(rf.probeAllElsewhere, o.key.Provider) &&
		rf.inAgentChain != nil && rf.inAgentChain(o.key) && (rf.explicitCapsFor == nil || !rf.explicitCapsFor(o.key))
}

// readsSavedAnswers says a run reads the answers golem models -probe-all
// saves: it checks capabilities (a resolver, so not -no-cap-probe) and its
// capability store is on disk. A memory-only store would keep -probe-all's
// answer only until that command exits.
func readsSavedAnswers(resolver toolCallResolver, status fingerprint.StoreStatus) bool {
	return resolver != nil && status == fingerprint.StoreFile
}

// probeAllElsewhere names providers for which golem models -probe-all would
// use a different endpoint, or could discover one when scanning for the agent
// primary. An explicit override may be ignored by either route. Compare the
// endpoints that received it, including when one route has no target.
func probeAllElsewhere(cfg *config.Config, active providerbootstrap.PlannedRoute, run backendResolution, explicitURL string, noProbe bool) []string {
	agent, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		return nil // no agent-chain entry can qualify for a pointer
	}
	modelsTarget, modelsModel, _ := openAICompatTargetFromRoute(cfg, agent)
	var elsewhere []string
	if run.providerKey != "" && run.providerKey != modelsTarget && !sameProbeEndpoint(run.baseURL, cfg.Providers[run.providerKey].BaseURL) {
		// Only the active route changed this provider's endpoint.
		elsewhere = append(elsewhere, run.providerKey)
	}
	if modelsTarget == "" {
		return elsewhere
	}
	pc := cfg.Providers[modelsTarget]
	if explicitURL != "" {
		if run.providerKey != modelsTarget && !sameProbeEndpoint(explicitURL, pc.BaseURL) {
			// Only the models command applies the override to this provider.
			elsewhere = append(elsewhere, modelsTarget)
		}
		return elsewhere
	}
	// Discovery can relocate only a loopback provider with no key. It looks
	// for a specific model, so even two routes with the same primary
	// provider may find different servers when their primary models differ.
	if !noProbe && pc.APIKey == "" && isLoopbackURL(pc.BaseURL) {
		runTarget, runModel, _ := openAICompatTargetFromRoute(cfg, active)
		if runTarget != modelsTarget || runModel != modelsModel {
			elsewhere = append(elsewhere, modelsTarget)
		}
	}
	return elsewhere
}

// sameProbeEndpoint compares the canonical endpoint used to bind saved answers.
func sameProbeEndpoint(a, b string) bool {
	ac, _, aerr := provider.CanonicalEndpoint(a)
	bc, _, berr := provider.CanonicalEndpoint(b)
	return aerr == nil && berr == nil && ac == bc
}

// urlFix is how p's URL is changed: the override that set it, its base_url
// in the loaded config, or the flag a configless run takes; nil when no fact
// backs one.
func (rf repairFacts) urlFix(p string) []textPart {
	switch ov := rf.override(p); {
	case ov != "":
		return parts("fix ", field(ov))
	case rf.edits():
		return parts("fix its base_url in ", cleanPart(rf.configPath))
	case rf.flag(p) != "":
		return parts("pass ", field(rf.flag(p)))
	}
	return nil
}

// runningFix asks for p to be running at ep, or its URL fixed.
func (rf repairFacts) runningFix(p, ep string) []textPart {
	return rf.orURLFix(p, parts("check that ", cappedNamePart(p), " is running", atEndpoint(ep)))
}

// orURLFix is fix, then ", or " and p's urlFix when a fact backs one.
func (rf repairFacts) orURLFix(p string, fix []textPart) []textPart {
	if u := rf.urlFix(p); u != nil {
		return parts(fix, ", or ", u)
	}
	return fix
}

// newRepairFacts captures the repair facts for one run. cfg is the effective
// config (a configless run's default provider included); its providers, model
// declarations and key references back the repairs. resolve supplies each
// provider's endpoint and the OpenAI-compatible override source. run says
// what the run passed and reads; -ollama-url targets only a provider named
// ollama speaking the ollama format.
func newRepairFacts(cfg *config.Config, origin config.Origin, loaded bool, run repairRun, resolve endpointResolver) repairFacts {
	rf := repairFacts{configPath: shortHome(configRepairPath(origin, loaded)), loaded: loaded, defaultsKey: "defaults.agent",
		readsSaved: run.readsSaved, probeAllElsewhere: run.probeAllElsewhere}
	ollamaOverride := run.ollamaOverride
	if run.planning {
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
		rf.providers = slices.Sorted(maps.Keys(cfg.Providers))
	}
	rf.endpointFor = func(p string) string {
		if ep, ok := resolvePreflightEndpoint(resolve, p); ok && ep.BaseURL != "" {
			return displayBaseURL(ep.BaseURL)
		}
		return ""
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
	rf.flagFor = func(p string) string {
		if !loaded && p == "ollama" && ollamaFormat {
			return "-ollama-url"
		}
		return ""
	}
	// From the config itself, as keySourceLines reads it, never from the
	// consent lines' wording.
	rf.keySourceFor = func(p string) (string, bool) {
		if names := cfg.APIKeyRefNames(p); len(names) > 0 {
			return "$" + strings.Join(names, ", $"), false
		}
		if cfg.APIKeyFromStore(p) {
			return "the OS credential store", false
		}
		return "", cfg != nil && cfg.Providers[p].APIKey != ""
	}
	rf.explicitCapsFor = func(k provider.ModelKey) bool { return explicit[k] }
	rf.inAgentChain = func(k provider.ModelKey) bool { return agentChain[k] }
	rf.rolesFor = func(o chainOutcome) []string { return o.roles }
	return rf
}

// preflightOutcomeError is the outermost wrapper of every preflight error. It
// keeps Error and Unwrap byte-identical and carries the outcomes. The repair
// facts and the style are the renderer's arguments, never the error's.
type preflightOutcomeError struct {
	err      error
	outcomes []chainOutcome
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
	callerStartup         // a startup that goes on: the agent chain
	callerStartupDispatch // a startup that goes on: the -dispatch-role chain
)

// consequenceFor says what a group's outcome means for this caller. members
// is how many models the group names; only the startup callers read it.
func (c callerKind) consequenceFor(cause outcomeCause, members int) string {
	switch c {
	case callerStartup, callerStartupDispatch:
		works := "Golem works"
		if c == callerStartupDispatch {
			works = "Dispatched children work"
		}
		switch {
		case cause == outcomeNotChecked:
			return works + "; golem may refuse it when it first routes to it."
		case members >= 2:
			return works + " without them."
		}
		return works + " without it."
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

// field is an untrusted name, cleaned and kept whole. A name that could read
// as part of the sentence around it (a space, a quote, a comma, or any rune
// outside letters, digits and -_.:/@+) is quoted.
func field(s string) textPart {
	clean := displayField(s)
	if strings.IndexFunc(clean, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_.:/@+", r)
	}) >= 0 {
		return keep(quotedField(s))
	}
	return keep(clean)
}

// cappedNamePart is field(s) for user text, capped (#917 spec §5.2): a name
// longer than the cap is quoted and cut. The width is the quoted form's, as
// field quotes any name holding a quote or backslash.
func cappedNamePart(s string) textPart {
	if quotedFieldFits(s) {
		return field(s)
	}
	return keep(cappedQuotedField(s))
}

// cleanPart is config-authored text (a config path, environment variable
// names): cleaned and kept whole, never quoted.
func cleanPart(s string) textPart { return keep(displayField(s)) }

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
	e := attentionEntry{consequence: caller.consequenceFor(o.cause, len(group)), detail: lookupDetailText(o.lookup)}
	sel := o.shown()
	if o.chainLen > 1 {
		pos := " (primary)"
		if o.position > 0 {
			pos = fmt.Sprintf(" (fallback %d)", o.position)
		}
		sel = append(sel, plain(pos))
	}
	prov := cappedNamePart(o.key.Provider)
	if o.key.Provider == "" { // providerless: never an empty name
		prov = plain("its provider")
	}
	switch o.cause {
	case outcomeNotListed:
		e.headline, e.fix = notListedEntry(group, rf)
	case outcomeNoToolCall:
		e.headline, e.fix = parts(sel, " is recorded as not calling tools"), declareFix(o, rf)
	case outcomeDeferred:
		e.headline = parts(sel, " will be checked before golem first routes to it")
	case outcomeInconclusive:
		e.headline, e.reason, e.fix = parts(sel, " is not confirmed to call tools"), inconclusiveReason(o.check, displayNow(rf.now)), declareFix(o, rf)
	case outcomeNotChecked:
		e.headline, e.reason, e.fix = parts(sel, " was not checked"), parts(automaticChecksUsedUpSentence), declareFix(o, rf)
	case outcomeNotDeclared:
		e.headline, e.fix = parts(sel, " is not declared with chat, stream and tool_call"), declareFix(o, rf)
	case outcomeStoreUnreadable:
		e.headline, e.fix = parts(sel, " was not checked: the capability store could not be read"), parts("run golem again")
	case outcomeUnbound:
		e.headline = parts(sel, " was not checked: ", prov, " has no evidence binding")
		switch u := rf.urlFix(o.key.Provider); {
		case rf.override(o.key.Provider) == "" && rf.edits():
			e.fix = parts("check ", prov, "'s base_url in ", cleanPart(rf.configPath))
		case u != nil:
			e.fix = u
		default:
			e.fix = parts("check ", prov, "'s base_url")
		}
	case outcomeLookupFailed:
		e.headline, e.fix = lookupEntry(group, sel, rf)
	case outcomeCheckFailed:
		switch {
		case authFailure(o.lookup):
			e.headline, e.fix = parts(prov, " refused the tool check for ", sel, " (", keep(fmt.Sprintf("HTTP %d", o.lookup.status)), ")"), keyFix(o, rf)
		case o.lookup.kind == lookupHTTP:
			e.headline = parts(sel, "'s tool-call check failed (", keep(fmt.Sprintf("HTTP %d", o.lookup.status)), ")")
			switch status := o.lookup.status; {
			case status == http.StatusTooManyRequests:
				e.fix = parts("wait for ", prov, "'s rate limit to reset, then try again")
			case status == http.StatusRequestTimeout || status >= 500:
				e.fix = parts("check ", prov, "'s service status, then retry the tool check")
			default:
				e.fix = parts("check that ", prov, " accepts tool-call requests for ", o.shown())
			}
		case o.lookup.kind != lookupOther:
			e.headline, e.fix = lookupEntry(group, sel, rf)
		default:
			e.headline, e.fix = parts(sel, "'s tool-call check failed"), declareFixLed(o, rf, "run golem again; if it keeps failing and you know it calls tools")
		}
	case outcomeNoCandidate:
		e.headline = parts(recommendationUnconfirmed)
		switch dk := rf.defaultsKey; {
		case dk != "" && rf.edits():
			e.fix = parts("set "+dk+" in ", cleanPart(rf.configPath), " to a role whose model calls tools")
		case dk != "" && rf.creates():
			e.fix = parts("create ", cleanPart(rf.configPath), " with a role whose model calls tools and set "+dk+" to it")
		default:
			e.fix = parts("set a default role whose model calls tools")
		}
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
	if o.key.Provider == "" {
		headline = parts("model recommendation could not list any models")
		if o.position >= 0 {
			headline = parts("no configured provider could look up ", sel)
		}
		// Each configured provider, at its endpoint, with its own URL fix.
		for i, p := range rf.providers {
			if i > 0 {
				fix = append(fix, plain("; "))
			}
			fix = append(fix, rf.runningFix(p, rf.endpoint(p))...)
		}
		if fix == nil {
			fix = parts("check that the model servers are running")
		}
		return headline, fix
	}
	subject := sel
	if len(group) > 1 {
		var models []textPart
		for i, m := range group {
			if i > 0 {
				models = append(models, plain(", "))
			}
			models = append(models, cappedNamePart(m.key.Model))
		}
		subject = parts(fmt.Sprintf("%d models: ", len(group)), models)
	}
	l, prov := o.lookup, cappedNamePart(o.key.Provider)
	if l.operation == "" {
		l.operation = "lookup"
	}
	switch {
	case authFailure(l):
		return parts(prov, " refused the "+l.operation+" request for ", subject, " (", keep(fmt.Sprintf("HTTP %d", l.status)), ")"), keyFix(o, rf)
	case l.kind == lookupProxy:
		return parts(prov, " could not be reached through the proxy", atEndpoint(l.endpoint), " for ", subject), parts("check the proxy settings (HTTPS_PROXY, HTTP_PROXY, NO_PROXY)")
	case l.kind == lookupTransportViaProxy, l.kind == lookupTimeoutViaProxy:
		result := " received no response"
		if l.kind == lookupTimeoutViaProxy {
			result = " timed out"
		}
		return parts("the "+l.operation+" request for ", subject, result+" through the proxy"), parts("check that ", prov, atEndpoint(l.endpoint), " is reachable through the configured proxy")
	case l.kind == lookupRefused:
		return parts(prov, " refused the connection", atEndpoint(l.endpoint), " for ", subject), rf.runningFix(o.key.Provider, l.endpoint)
	case l.kind == lookupHostNotFound:
		headline = parts(prov, "'s host was not found", atEndpoint(l.endpoint), " for ", subject)
		switch ov := rf.override(o.key.Provider); {
		case ov != "":
			return headline, parts("check the host name in ", field(ov))
		case rf.edits():
			return headline, parts("check the host name in ", prov, "'s base_url")
		}
		return headline, rf.orURLFix(o.key.Provider, parts("check ", prov, "'s host name"))
	case l.kind == lookupCertificate:
		headline = parts(prov, "'s certificate was not accepted", atEndpoint(l.endpoint), " for ", subject)
		switch ov := rf.override(o.key.Provider); {
		case ov != "":
			return headline, parts("check ", prov, "'s certificate or the URL scheme in ", field(ov))
		case rf.edits():
			return headline, parts("check ", prov, "'s certificate or base_url scheme")
		}
		return headline, rf.orURLFix(o.key.Provider, parts("check ", prov, "'s certificate"))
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
	return headline, rf.runningFix(o.key.Provider, l.endpoint)
}

// keyFix names where the provider's api key comes from, never its value.
func keyFix(o chainOutcome, rf repairFacts) []textPart {
	switch src, literal := rf.keySource(o.key.Provider); {
	case literal && rf.edits():
		return parts("check its api key (the literal api_key in ", cleanPart(rf.configPath), ")")
	case src != "":
		return parts("check its api key (", cleanPart(src), ")")
	case rf.edits():
		return parts("check its api key in ", cleanPart(rf.configPath))
	case rf.creates():
		return parts("create ", cleanPart(rf.configPath), " with ", cappedNamePart(o.key.Provider), "'s api_key")
	default:
		return parts("check its api key")
	}
}

// declareFix is the model-level declaration repair, plus the -probe-all
// pointer for an undeclared agent-chain model. It names no role.
func declareFix(o chainOutcome, rf repairFacts) []textPart {
	return declareFixLed(o, rf, "if you know it calls tools")
}

// declareFixLed is declareFix with its condition clause replaced by lead.
func declareFixLed(o chainOutcome, rf repairFacts, lead string) []textPart {
	const caps = `"chat", "stream" and "tool_call"`
	var fix []textPart
	switch {
	case rf.edits():
		fix = parts(lead+", declare "+caps+" for ", o.shown(), " in ", cleanPart(rf.configPath))
	case rf.creates():
		fix = parts(lead+", create ", cleanPart(rf.configPath), " declaring "+caps+" for ", o.shown())
	default:
		fix = parts(lead+", declare "+caps+" for ", o.shown(), " in your models.json")
	}
	fix = parts(fix, ", then restart golem (see docs/golem.md, Capability checks)")
	if rf.probeAllPointer(o) {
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
		models = append(models, cappedNamePart(m.key.Model))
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
		roles = append(roles, cappedNamePart(r))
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
	lister := cappedNamePart(o.key.Provider)
	headline = parts(lister, " doesn't list ", names)
	if o.key.Provider == "" { // providerless: never an empty name
		lister = plain("one of the configured providers")
		headline = parts("no configured provider lists ", names)
	}
	var in []textPart // the loaded config, when one was
	if rf.edits() {
		in = parts("in ", cleanPart(rf.configPath), ", ")
	}
	switch {
	case action == actionSetRole:
		fix = parts(in, "set ", roles, " to a model name ", lister, " lists")
	case action == actionSetOrRemove && len(roleNames) == 1:
		fix = parts(in, "set ", roles, " to a model name ", lister, " lists, or remove it from the fallback lists")
	case action == actionSetOrRemove:
		fix = parts(in, "set ", roles, " to model names ", lister, " lists, or remove them from the fallback lists")
	default:
		fix = parts("pick a model name ", lister, " lists")
	}
	return headline, fix
}

// outcomeChainLine is one -v line of a startup chain check: the entry's
// position padded to 11 columns, its roles and selector (each cleaned; " · "
// only when a role names it; a recommendation candidate is "model on" its
// provider), then the outcome's short code. An inconclusive
// code adds its stored reason and, while it holds at now, its cooldown's end;
// a zero now is the time the line is drawn (displayNow).
func outcomeChainLine(o chainOutcome, now time.Time) string {
	pos := "primary"
	switch {
	case o.position < 0:
		pos = "recommended"
	case o.position > 0:
		pos = "fallback " + strconv.Itoa(o.position)
	}
	showName := cappedField
	if o.cause == outcomePassed || o.cause == outcomeDeferred {
		showName = displayField
	}
	var roles []string
	for _, r := range o.roles {
		roles = append(roles, showName(r))
	}
	who := showName(o.display())
	if o.chain == chainRecommend && o.key.Provider != "" { // never the listing's name (#917)
		who = "model on " + showName(o.key.Provider)
	}
	if len(roles) > 0 {
		who = strings.Join(roles, ", ") + " · " + who
	}
	code := outcomeCode(o.cause)
	if o.cause == outcomeInconclusive {
		if words := inconclusiveWords(o.check); words != "" {
			code += ": " + words
		}
		if at := cooldownAt(o.check.ExpiresAt, displayNow(now)); at != "" {
			code += "; cooldown expires at " + at
		}
	}
	// A position as wide as the column ("recommended", "fallback 10") still
	// keeps one space before the name.
	return "  " + pos + strings.Repeat(" ", max(1, 11-len(pos))) + who + "  " + code
}

// inconclusiveReason is an inconclusive entry's reason: the check's stored
// reason when the provider knows it, then when its cooldown ends while it
// holds at now.
func inconclusiveReason(check provider.ToolCallEvidence, now time.Time) []textPart {
	reason := parts("The tool-call check was inconclusive.")
	if words := inconclusiveWords(check); words != "" {
		reason = parts("The tool-call check was inconclusive: " + words + ".")
	}
	if at := cooldownAt(check.ExpiresAt, now); at != "" {
		reason = append(reason, plain(" Its cooldown expires at "), keep(at), plain("."))
	}
	return reason
}

// inconclusiveWords says what an inconclusive check found, "" unless the
// provider marked its stored reason known and golem has words for it.
func inconclusiveWords(check provider.ToolCallEvidence) string {
	if !check.Known {
		return ""
	}
	switch check.Detail {
	case fingerprint.DetailToolIgnored:
		return "the model did not call the test tool"
	case fingerprint.DetailToolNotCalled:
		return "the model did not call the test tool on the retried request"
	case fingerprint.DetailRequestRejected:
		return "the server rejected both test requests"
	case fingerprint.DetailCutOff:
		return "the reply hit its length limit before a complete call"
	case fingerprint.DetailToolCallInvalid:
		return "the model's call did not match the check's rules"
	case fingerprint.DetailCheckFailed:
		return "the check request failed before it settled anything"
	case provider.DetailCredentialCooldown:
		return "an earlier request with this credential failed, so this check was skipped"
	}
	return ""
}

// cooldownAt is when a check's cooldown ends, in now's time zone (local
// time, since every writer's clock is time.Now()): "15:04" on now's calendar
// day, "Jan 2 15:04" on another. It is "" when the cooldown has no end or
// does not end after now. A stored expiry may be in another zone, so it is
// moved into now's before the day is compared.
func cooldownAt(expires, now time.Time) string {
	if expires.IsZero() || !expires.After(now) {
		return ""
	}
	e := expires.In(now.Location())
	ey, em, ed := e.Date()
	if ny, nm, nd := now.Date(); ey == ny && em == nm && ed == nd {
		return e.Format("15:04")
	}
	return e.Format("Jan 2 15:04")
}

// outcomeCode is a cause's short form for the -v chain listing.
func outcomeCode(c outcomeCause) string {
	switch c {
	case outcomePassed:
		return "passed"
	case outcomeDeferred:
		return "deferred"
	case outcomeNotListed:
		return "not listed"
	case outcomeNoToolCall:
		return "no tool call"
	case outcomeInconclusive:
		return "inconclusive"
	case outcomeNotChecked:
		return "not checked"
	case outcomeNotDeclared:
		return "not declared"
	case outcomeStoreUnreadable:
		return "store unreadable"
	case outcomeUnbound:
		return "no evidence binding"
	case outcomeLookupFailed:
		return "lookup failed"
	case outcomeCheckFailed:
		return "check failed"
	default:
		return "no candidate"
	}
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
	case lookupProxy:
		tail = "proxy connection failed"
	case lookupTransportViaProxy:
		tail = "no response through the proxy"
	case lookupTimeoutViaProxy:
		tail = "timed out through the proxy"
	default:
		return ""
	}
	if l.endpoint != "" {
		return l.operation + " at " + l.endpoint + ": " + tail
	}
	return l.operation + ": " + tail
}
