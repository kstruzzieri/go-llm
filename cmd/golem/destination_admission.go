package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
)

// consentChoice is the outcome of one interactive destination consent prompt.
type consentChoice int

const (
	consentDeny consentChoice = iota
	consentSession
	consentRemember
)

// destinationAdmissionConfig assembles a destinationAdmission. Edges come
// from the mode's frozen network plan; AllowFlags are the raw repeatable
// -allow-destination values; PromptYN / PromptChoice are the interactive seams
// (backed by the REPL's lineSource in production, absent in noninteractive modes).
type destinationAdmissionConfig struct {
	Gate         *provider.DestinationGate
	Edges        []provider.DestinationEdge
	AllowFlags   []string
	Interactive  bool
	PromptYN     func(ctx context.Context, prompt string) (bool, error)
	PromptChoice func(ctx context.Context, prompt string, allowRemember bool) (consentChoice, error)
	// Out receives the consent section until the REPL binds its own writer
	// with setReplOut: stderr at startup and for the subcommands.
	Out io.Writer
	// KeySources maps provider key -> the consent line saying where its key
	// comes from (see keySourceLines); nil renders none.
	KeySources map[string]string
	// NoColor is the command's -no-color; NO_COLOR, TERM=dumb and a
	// non-terminal writer turn color off without it.
	NoColor bool
	// Operation is "" for a session, or the subcommand ("models", "index",
	// "source") whose requests the section describes.
	Operation string
	// Spacer, when set, separates the startup consent section from the blocks
	// around it. Only the Out path uses it; nil leaves the section unspaced.
	Spacer *blockSpacer
	// RemoteIdentities records normalized api_format and structured credential
	// sources (keyless, pure ${ENV} variable names, or OS credential store;
	// literal and mixed literal/env keys excluded) per provider so /use and
	// TOFU only reuse consent when destination, protocol, and credential
	// source match exactly.
	RemoteIdentities map[string]remoteGrantIdentity
	// SeedGranted carries remote destinations already admitted earlier in this
	// interactive session (e.g. before a /use Model Profile switch) whose
	// destination, api_format, and credential source match exactly. Cleared on
	// revoke() (/grants clear) and narrowed to a.manifest inside ensure().
	SeedGranted []provider.Destination
	// TOFUEligible enables persistent interactive TOFU destination trust. Only
	// interactive TTY REPL sessions (isREPLMode && stdinTerm) may set this.
	TOFUEligible bool
	// TOFUStore backs persistent destination trust when TOFUEligible is true.
	TOFUStore *destinationTrustStore
	// TOFUStoreErr records a store construction failure when TOFUEligible is
	// true so ensure/extend fail closed with zero remembered trust and a safe
	// path-free warning.
	TOFUStoreErr error
	// TOFUOrigin is the verified config provenance bound to TOFU records.
	// Ineligible origins (working-dir, explicit -config, GO_LLM_CONFIG) leave
	// this zero and stay strictly session-only [y/N].
	TOFUOrigin destinationTrustOrigin
	// TOFUSuppressed is the process-local suppression flag set by /grants clear
	// so subsequent turns, /model set, and /use switches cannot silently
	// re-admit remembered destinations for the rest of that process.
	TOFUSuppressed *atomic.Bool
	// QuietCovered suppresses routine startup manifest rendering in ensure()
	// when every destination is already covered by local loopback, allow
	// flags, or remembered TOFU trust. Any uncovered remote still renders the
	// full manifest before prompting or refusing (fail-closed).
	QuietCovered bool
}

// remoteGrantIdentity captures the protocol and structured credential source
// bound to a provider for cross-profile session grant reuse (/use). Literal
// API keys are omitted so literal-key destinations are never seeded across
// profiles.
type remoteGrantIdentity struct {
	apiFormat string
	keyKind   string // "none", "env_ref", or "credential_store"
	envRefKey string // NUL-joined APIKeyRefNames in reference order
}

// remoteGrantKey binds a canonical remote Destination (provider + base URL) to
// its normalized api_format and structured credential source.
type remoteGrantKey struct {
	destination provider.Destination
	identity    remoteGrantIdentity
}

// remoteGrantIdentities builds the per-provider structured grant identity map
// from cfg as loaded. Plain-text literal and mixed literal/${ENV} API keys are
// deliberately omitted so they remain strictly session-only and are never
// reused across /use switches or persisted to TOFU destination trust.
func remoteGrantIdentities(cfg *config.Config) map[string]remoteGrantIdentity {
	if cfg == nil {
		return nil
	}
	out := make(map[string]remoteGrantIdentity, len(cfg.Providers))
	for key, p := range cfg.Providers {
		af := p.APIFormat
		if af == "" {
			af = "ollama"
		}
		if cfg.APIKeyHasLiteral(key) {
			continue
		}
		if names := cfg.APIKeyRefNames(key); len(names) > 0 {
			out[key] = remoteGrantIdentity{
				apiFormat: af,
				keyKind:   "env_ref",
				envRefKey: strings.Join(names, "\x00"),
			}
		} else if cfg.APIKeyFromStore(key) {
			out[key] = remoteGrantIdentity{
				apiFormat: af,
				keyKind:   "credential_store",
			}
		} else if p.APIKey == "" {
			out[key] = remoteGrantIdentity{
				apiFormat: af,
				keyKind:   "none",
			}
		}
	}
	return out
}

// tofuOriginForConfig resolves the verified persistent destination-trust origin
// for a loaded config. Only qualified Model Profiles (curated/<slug> or
// user/<slug>) and verified user-config files (OriginUserConfig / OriginLegacy)
// are eligible; OriginWorkingDir, explicit -config, GO_LLM_CONFIG, configless,
// and unsafe or workspace-contained user configs fail closed to zero.
func tofuOriginForConfig(origin config.Origin, activeProfileID profiles.ID, workspaceRoot string) destinationTrustOrigin {
	switch origin.Source {
	case config.OriginProfile:
		parsed, err := profiles.ParseID(string(activeProfileID))
		if err != nil || string(parsed) != string(activeProfileID) {
			return destinationTrustOrigin{}
		}
		if slug, ok := strings.CutPrefix(string(parsed), "curated/"); ok {
			if origin.Path != "embedded:"+slug {
				return destinationTrustOrigin{}
			}
			return destinationTrustOrigin{Kind: "profile", ID: string(parsed)}
		}
		if strings.HasPrefix(string(parsed), "user/") {
			if origin.Path == "" || !filepath.IsAbs(origin.Path) {
				return destinationTrustOrigin{}
			}
			if workspaceRoot != "" {
				if err := pathguard.ValidateOutside(origin.Path, workspaceRoot); err != nil {
					return destinationTrustOrigin{}
				}
			}
			return destinationTrustOrigin{Kind: "profile", ID: string(parsed)}
		}
		return destinationTrustOrigin{}
	case config.OriginUserConfig, config.OriginLegacy:
		if !verifyUserConfigOrigin(origin.Path, workspaceRoot) {
			return destinationTrustOrigin{}
		}
		return destinationTrustOrigin{Kind: string(origin.Source)}
	default:
		return destinationTrustOrigin{}
	}
}

func verifyUserConfigOrigin(path, workspaceRoot string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	if workspaceRoot != "" {
		if err := pathguard.ValidateOutside(path, workspaceRoot); err != nil {
			return false
		}
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || !userConfigOriginOwnerModeOK(fi) {
		return false
	}
	parent := filepath.Dir(path)
	pfi, err := os.Lstat(parent)
	if err != nil || !pfi.IsDir() || !userConfigOriginOwnerModeOK(pfi) {
		return false
	}
	return true
}

// destinationAdmission is golem's consent surface for #477: it renders the
// decision-complete manifest, collects ONE batch decision for every remote
// destination (D11), installs the resulting generation on the shared gate,
// and owns the destination-grant lifetime (D12) — which is deliberately NOT
// the tool-grant lifetime: /new, /clear, and /resume reset conversations and
// tool grants but leave destination authority standing, while /grants clear
// revokes it atomically and the next goal re-runs this same batch gate.
type destinationAdmission struct {
	gate           *provider.DestinationGate
	manifest       *provider.DestinationManifest
	edges          []provider.DestinationEdge
	allowed        []provider.Destination
	interactive    bool
	promptYN       func(ctx context.Context, prompt string) (bool, error)
	promptChoice   func(ctx context.Context, prompt string, allowRemember bool) (consentChoice, error)
	out            io.Writer
	keySources     map[string]string
	noColor        bool
	operation      string
	spacer         *blockSpacer
	tofuEligible   bool
	tofuStore      *destinationTrustStore
	tofuStoreErr   error
	tofuOrigin     destinationTrustOrigin
	tofuSuppressed *atomic.Bool
	quietCovered   bool

	mu sync.Mutex
	// replOut is the REPL line source's writer once setReplOut binds it; the
	// consent section then renders there, beside the question.
	replOut  io.Writer
	admitted bool
	// granted is the policy the current generation was installed with —
	// always an EXACT set (D4), never allow-all: the gate's Narrow carries
	// the policy into later generations, and an allow-all here would
	// silently admit whatever a future manifest adds. Held for /grants
	// display and pinned by test.
	granted provider.DestinationPolicy
	// remembered tracks remotes admitted from or persisted to TOFU in this
	// generation so /grants and /status display "allowed (remembered)".
	remembered provider.DestinationPolicy
	// tofuAutoAdmitted maps each remote admitted silently from TOFU (without a
	// session prompt or -allow-destination flag) to the remembered data-bearing
	// purposes that authorized it. Used by extend() to require fresh consent on
	// purpose widening and by activeGrantedRemoteKeys() to avoid leaking one
	// profile's TOFU trust across /use to a different profile.
	tofuAutoAdmitted map[provider.Destination][]string
	// clearedNote says which command left the session unadmitted, and what the
	// next admission will ask about, in the /grants and /status listings.
	clearedNote string
	// tofuWarned prevents repeating the unsafe/corrupt store warning in one
	// admission instance.
	tofuWarned bool
	// remoteIdentities holds per-provider normalized api_format and structured
	// credential source metadata (literal and mixed keys excluded) for
	// cross-profile grant reuse and TOFU binding.
	remoteIdentities map[string]remoteGrantIdentity
	// seedGranted holds session-inherited remote approvals for ensure() before
	// first publication on a switched-profile admission; cleared on revoke().
	seedGranted []provider.Destination
	// effectiveCfg is the materialized config the edges derive from, held so
	// discovery consumers read the same URLs the manifest admitted. Set by
	// admitForSubcommand; main.go passes eff.Config() to discovery directly.
	effectiveCfg *config.Config
}

// newDestinationAdmission validates the allow flags and freezes the manifest.
// Both are pure: no I/O and no prompting until ensure.
func newDestinationAdmission(cfg destinationAdmissionConfig) (*destinationAdmission, error) {
	if cfg.Gate == nil {
		return nil, fmt.Errorf("golem: destination admission requires a gate")
	}
	m, err := provider.NewDestinationManifest(cfg.Edges...)
	if err != nil {
		return nil, err
	}
	allowed := make([]provider.Destination, 0, len(cfg.AllowFlags))
	for i, raw := range cfg.AllowFlags {
		d, err := provider.ParseDestinationFlag(raw)
		if err != nil {
			// Never echo the raw flag: it may carry the very credential the
			// destination identity refuses to hold. Its position is named.
			position := "-allow-destination value " + strconv.Itoa(i+1)
			fact := position + ` is not "<provider>/<base URL>"`
			var input *provider.DestinationInputError
			if errors.As(err, &input) {
				fact = position + ": " + input.Rule
			}
			return nil, newIndexRefusal([]string{fact,
				"pass the provider's name and canonical base URL, e.g. local/http://127.0.0.1:8081"},
				"golem: -allow-destination: %w", err)
		}
		allowed = append(allowed, d)
	}
	out := cfg.Out
	if out == nil {
		out = io.Discard
	}
	suppressed := cfg.TOFUSuppressed
	if suppressed == nil {
		suppressed = new(atomic.Bool)
	}
	return &destinationAdmission{
		gate:             cfg.Gate,
		manifest:         m,
		edges:            append([]provider.DestinationEdge(nil), cfg.Edges...),
		allowed:          allowed,
		interactive:      cfg.Interactive,
		promptYN:         cfg.PromptYN,
		promptChoice:     cfg.PromptChoice,
		out:              out,
		keySources:       cfg.KeySources,
		noColor:          cfg.NoColor,
		operation:        cfg.Operation,
		spacer:           cfg.Spacer,
		tofuEligible:     cfg.TOFUEligible,
		tofuStore:        cfg.TOFUStore,
		tofuStoreErr:     cfg.TOFUStoreErr,
		tofuOrigin:       cfg.TOFUOrigin,
		tofuSuppressed:   suppressed,
		quietCovered:     cfg.QuietCovered,
		remoteIdentities: maps.Clone(cfg.RemoteIdentities),
		seedGranted:      append([]provider.Destination(nil), cfg.SeedGranted...),
	}, nil
}

// keySourceLines maps each provider that sends a key to the consent line
// naming its source: the environment variable names (never values), the OS
// credential store, or a literal. Callers pass the post-override effective
// config (after ResolveCredentials) so store-resolved keys reflect the
// endpoint being dialed. Keyless providers are absent; a nil cfg yields nil.
func keySourceLines(cfg *config.Config) map[string]string {
	if cfg == nil {
		return nil
	}
	lines := make(map[string]string)
	for key, p := range cfg.Providers {
		if names := cfg.APIKeyRefNames(key); len(names) > 0 {
			lines[key] = "sends api_key from $" + strings.Join(names, ", $")
		} else if cfg.APIKeyFromStore(key) {
			lines[key] = "sends api_key from OS credential store"
		} else if p.APIKey != "" {
			lines[key] = "sends a literal api_key"
		}
	}
	return lines
}

// ensure admits the manifest if it is not already admitted this generation:
// render the manifest, auto-admit when every destination is local or covered
// by the exact allowlist, otherwise ask the one interactive batch question
// naming every uncovered remote, or fail closed noninteractively, naming an
// uncovered destination, a use case that reaches it, and the exact flag that
// would cover it (I6). A reader that answers on a cancelled context installs
// nothing. Idempotent after success; revoke re-arms it.
func (a *destinationAdmission) ensure(ctx context.Context) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.admitted {
		return nil
	}

	flags := provider.NewDestinationPolicy(a.allowed...)
	baseline := flags
	var baseDests []provider.Destination
	baseDests = append(baseDests, a.allowed...)
	if len(a.seedGranted) > 0 {
		inManifest := make(map[provider.Destination]bool, len(a.manifest.Destinations()))
		for _, d := range a.manifest.Destinations() {
			inManifest[d] = true
		}
		for _, d := range a.seedGranted {
			if inManifest[d] {
				baseDests = append(baseDests, d)
			}
		}
		if len(baseDests) > len(a.allowed) {
			baseline = provider.NewDestinationPolicy(baseDests...)
		}
	}

	rememberedDests, matchedPurposes, tofuHealthy := a.matchTOFULocked(ctx, a.manifest, baseline)
	var remembered provider.DestinationPolicy
	if len(rememberedDests) > 0 {
		remembered = provider.NewDestinationPolicy(rememberedDests...)
		baseline = provider.NewDestinationPolicy(append(baseDests, rememberedDests...)...)
	}

	var renderErr error
	if !a.quietCovered || a.replOut != nil || len(uncoveredAll(a.manifest.Destinations(), baseline)) > 0 {
		renderErr = a.renderForConsent(a.manifest, flags, remembered, baseline)
	}

	policy, uncovered, choice, err := a.consent(ctx, a.manifest, baseline, renderErr, tofuHealthy)
	if err != nil {
		return err
	}

	if err := a.gate.Install(policy, a.manifest); err != nil {
		return err
	}
	a.admitted = true
	a.granted = policy
	a.remembered = remembered
	a.tofuAutoAdmitted = matchedPurposes
	if choice == consentRemember && len(uncovered) > 0 {
		if a.persistTOFULocked(ctx, a.manifest, uncovered) {
			a.remembered = provider.NewDestinationPolicy(append(rememberedDests, uncovered...)...)
		}
	}
	return nil
}

// grantedPolicy returns the destination policy the current generation was
// installed with.
func (a *destinationAdmission) grantedPolicy() provider.DestinationPolicy {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.granted
}

// revoke atomically drops destination authority (D12: the /grants clear
// path and superseded /use gate teardown) and re-arms ensure, so the next goal
// re-runs the same batch gate. Conversation resets never call this.
func (a *destinationAdmission) revoke() { a.revokeWithNote(clearedNote) }

// revokeWithNote is revoke for a command other than /grants clear: note is
// what the listings say about it until the next admission.
func (a *destinationAdmission) revokeWithNote(note string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.clearedNote = note
	a.gate.Clear()
	a.admitted = false
	a.granted = provider.DestinationPolicy{}
	a.seedGranted = nil
	a.remembered = provider.DestinationPolicy{}
	a.tofuAutoAdmitted = nil
}

// suppressTOFU marks remembered TOFU destinations suppressed for the remainder
// of this process (/grants clear).
func (a *destinationAdmission) suppressTOFU() {
	if a == nil || a.tofuSuppressed == nil {
		return
	}
	a.tofuSuppressed.Store(true)
}

func (a *destinationAdmission) isTOFUSuppressed() bool {
	return a != nil && a.tofuSuppressed != nil && a.tofuSuppressed.Load()
}

// revokeDestination immediately invalidates live authority for d (used by REPL
// /destinations revoke <id>), preserving any other non-revoked session-granted
// remotes in seedGranted so the next goal forces fresh consent for d.
func (a *destinationAdmission) revokeDestination(d provider.Destination) bool {
	if a == nil || d.IsZero() {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	present := (a.admitted && (a.granted.Permits(d) || a.remembered.Permits(d))) || slices.Contains(a.seedGranted, d)
	if !present {
		return false
	}
	flags := provider.NewDestinationPolicy(a.allowed...)
	var keep []provider.Destination
	seen := make(map[provider.Destination]bool)
	addKeep := func(cand provider.Destination) {
		if cand.IsZero() || cand.IsLocal() || cand == d || flags.Permits(cand) || seen[cand] {
			return
		}
		seen[cand] = true
		keep = append(keep, cand)
	}
	if a.admitted && a.manifest != nil {
		for _, md := range a.manifest.Destinations() {
			if a.granted.Permits(md) {
				if _, tofuOnly := a.tofuAutoAdmitted[md]; !tofuOnly {
					addKeep(md)
				}
			}
		}
	}
	for _, sd := range a.seedGranted {
		addKeep(sd)
	}
	a.clearedNote = destinationRevokedNote
	a.gate.Clear()
	a.admitted = false
	a.granted = provider.DestinationPolicy{}
	a.seedGranted = keep
	a.remembered = provider.DestinationPolicy{}
	a.tofuAutoAdmitted = nil
	return true
}

// activeGrantedRemoteKeys returns the structured remote-grant keys currently
// permitted by this admission's active session grant, excluding literal/mixed
// key providers and remotes admitted silently via TOFU (which stay bound to
// their own Model Profile / user-config origin).
func (a *destinationAdmission) activeGrantedRemoteKeys() []remoteGrantKey {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.admitted || a.manifest == nil || len(a.remoteIdentities) == 0 {
		return nil
	}
	var out []remoteGrantKey
	for _, d := range a.manifest.Destinations() {
		if d.IsLocal() || !a.granted.Permits(d) {
			continue
		}
		if _, tofuOnly := a.tofuAutoAdmitted[d]; tofuOnly {
			continue
		}
		if id, ok := a.remoteIdentities[d.Provider()]; ok {
			out = append(out, remoteGrantKey{destination: d, identity: id})
		}
	}
	return out
}

// consent is THE destination-consent decision, shared by ensure and extend so
// the discipline cannot drift between the startup admission and a model
// switch: at most one question for the complete manifest, judged against
// baseline, naming exactly the remotes baseline does not permit: the set a
// yes admits. It reports the policy to publish with and whether approval
// added a remote the baseline did not already permit.
//
// Callers hold a.mu and render m before calling, so the user sees what each
// remote the question names is used for, and pass renderErr, the error that
// rendering returned: a question whose section failed to print is never asked,
// and the refusal wraps both provider.ErrDestinationDenied and
// errConsentNotShown. The write error counts only where golem would ask about
// an uncovered remote: a manifest the baseline covers in full (local and
// flag-covered servers, or an earlier grant) is admitted even if its section
// failed to print, as before, and a noninteractive refusal keeps its exact
// bytes.
func (a *destinationAdmission) consent(
	ctx context.Context,
	m *provider.DestinationManifest,
	baseline provider.DestinationPolicy,
	renderErr error,
	tofuHealthy bool,
) (provider.DestinationPolicy, []provider.Destination, consentChoice, error) {
	// No explicit local/remote split: DestinationPolicy.Permits auto-admits
	// literal loopback, so uncoveredAll can only ever surface remotes; a
	// separate filter would be a second copy of that rule.
	dests := m.Destinations()
	uncovered := uncoveredAll(dests, baseline)
	if len(uncovered) == 0 {
		return baseline, nil, consentDeny, nil
	}
	// The diagnostic names the first uncovered remote in manifest order, so
	// its bytes do not depend on how the question sorts.
	denied := &provider.DestinationDeniedError{
		Destination: uncovered[0],
		Purpose:     purposeReaching(m, uncovered[0]),
	}
	// Fail closed without reading anything: noninteractive modes do not ask
	// for consent, they name the destination, a use case that reaches it,
	// and the exact flag that would cover it (I6). consentMode is the same
	// test the rendering used for "needs your OK", so the screen and the
	// decision cannot disagree.
	if a.consentMode() != renderAsking {
		return baseline, nil, consentDeny, &admissionDeniedError{denied: denied, allow: uncovered[0].String()}
	}
	// Fail closed when the section did not print and golem would ask about an
	// uncovered remote: the user has not seen what a yes admits, and a
	// typed-ahead "y" must not answer for them. Nothing is read: the REPL ends
	// on errConsentNotShown rather than read the line typed for the question
	// as a goal, at startup the refusal ends the run, and run discards the
	// line from the terminal as golem exits.
	if renderErr != nil {
		return baseline, nil, consentDeny, fmt.Errorf("%w; the model-server section %w: %w", denied, errConsentNotShown, renderErr)
	}
	allowRemember := a.canRememberBatchLocked(m, uncovered, tofuHealthy)
	var choice consentChoice
	var err error
	if a.promptChoice != nil {
		choice, err = a.promptChoice(ctx, consentQuestionFor(uncovered, allowRemember), allowRemember)
	} else {
		var ok bool
		ok, err = a.promptYN(ctx, consentQuestion(uncovered))
		if ok {
			choice = consentSession
		}
	}
	if err != nil {
		return baseline, nil, consentDeny, err
	}
	// A reader that answers yes on a cancelled context (Ctrl-C racing a
	// newline) has consented to nothing.
	if err := ctx.Err(); err != nil {
		return baseline, nil, consentDeny, err
	}
	if choice == consentDeny {
		return baseline, nil, consentDeny, denied
	}
	if choice == consentRemember && !allowRemember {
		// Defense in depth: never persist when the batch is ineligible.
		return baseline, nil, consentDeny, denied
	}
	// The approval grants exactly the manifest's destination set — not
	// allow-all — plus whatever the flags already named.
	return provider.NewDestinationPolicy(append(dests, a.allowed...)...), uncovered, choice, nil
}

// matchTOFULocked loads remembered TOFU records for uncovered remotes in m when
// interactive TTY TOFU is active, eligible, and unsuppressed. Any store error
// fails closed to zero trust with a safe, path-free warning. Callers hold a.mu.
func (a *destinationAdmission) matchTOFULocked(
	ctx context.Context,
	m *provider.DestinationManifest,
	baseline provider.DestinationPolicy,
) (matched []provider.Destination, purposesByDest map[provider.Destination][]string, healthy bool) {
	if !a.tofuEligible || !a.tofuOrigin.eligible() {
		return nil, nil, false
	}
	uncovered := uncoveredAll(m.Destinations(), baseline)
	if len(uncovered) == 0 {
		return nil, nil, true
	}
	if a.isTOFUSuppressed() {
		return nil, nil, false
	}
	if a.tofuStoreErr != nil || a.tofuStore == nil {
		a.warnTOFUUnavailableLocked(a.tofuStoreErr)
		return nil, nil, false
	}
	records, err := a.tofuStore.List(ctx)
	if err != nil {
		a.warnTOFUUnavailableLocked(err)
		return nil, nil, false
	}
	for _, d := range uncovered {
		id, ok := a.remoteIdentities[d.Provider()]
		if !ok {
			continue
		}
		purposes := dataBearingPurposes(m, d)
		if len(purposes) == 0 {
			continue
		}
		for _, rec := range records {
			if rec.matches(d, id, a.tofuOrigin, purposes) {
				matched = append(matched, d)
				if purposesByDest == nil {
					purposesByDest = make(map[provider.Destination][]string)
				}
				purposesByDest[d] = slices.Clone(rec.Purposes)
				break
			}
		}
	}
	return matched, purposesByDest, true
}

func (a *destinationAdmission) canRememberBatchLocked(m *provider.DestinationManifest, uncovered []provider.Destination, tofuHealthy bool) bool {
	if !tofuHealthy || !a.tofuEligible || a.tofuStore == nil || a.tofuStoreErr != nil || a.promptChoice == nil || !a.tofuOrigin.eligible() || len(uncovered) == 0 {
		return false
	}
	for _, d := range uncovered {
		if d.IsLocal() {
			return false
		}
		if _, ok := a.remoteIdentities[d.Provider()]; !ok {
			return false
		}
		if len(dataBearingPurposes(m, d)) == 0 {
			return false
		}
	}
	return true
}

func (a *destinationAdmission) persistTOFULocked(ctx context.Context, m *provider.DestinationManifest, uncovered []provider.Destination) bool {
	if !a.tofuEligible || a.tofuStore == nil || !a.tofuOrigin.eligible() || len(uncovered) == 0 {
		return false
	}
	now := time.Now()
	records := make([]destinationTrustRecord, 0, len(uncovered))
	for _, d := range uncovered {
		id, ok := a.remoteIdentities[d.Provider()]
		if !ok {
			return false
		}
		purposes := dataBearingPurposes(m, d)
		rec, err := buildDestinationTrustRecord(d, id, a.tofuOrigin, purposes, now)
		if err != nil {
			a.writeConsentNoteLocked("warning: destination admitted for this session only (saved destination trust could not be updated)\n")
			return false
		}
		records = append(records, rec)
	}
	if err := a.tofuStore.Remember(ctx, records...); err != nil {
		cause := describeFailure(err).line("saved destination trust could not be updated")
		if errors.Is(err, errDestTrustDurability) {
			// The record may already be on disk, so "this session only" could
			// be false: a later session would then admit without asking.
			a.writeConsentNoteLocked("warning: destination admitted, but golem cannot tell whether it is remembered: " + cause + "; check with /destinations\n")
			return false
		}
		a.writeConsentNoteLocked("warning: destination admitted for this session only: " + cause + "\n")
		return false
	}
	a.writeConsentNoteLocked("remembered destination trust; manage with /destinations\n")
	return true
}

func (a *destinationAdmission) warnTOFUUnavailableLocked(err error) {
	if a.tofuWarned {
		return
	}
	a.tofuWarned = true
	a.writeConsentNoteLocked("warning: saved destination trust is unavailable or unsafe; ignoring saved destinations for this session\n" +
		"  cause: " + describeFailure(err).line("the store could not be opened") + "\n")
}

func (a *destinationAdmission) writeConsentNoteLocked(msg string) {
	if a.replOut != nil {
		_, _ = io.WriteString(a.replOut, msg)
		return
	}
	if a.spacer != nil {
		_ = a.spacer.writeBlock(a.out, msg)
		return
	}
	_, _ = io.WriteString(a.out, msg)
}

// extend admits a candidate model's destinations additively (#376). The
// proposal is the union of the session's stored edges with the candidate
// ones, validated, consented to, and published ONCE — never the old manifest
// first and the candidate after. While a generation is installed the
// publication is an Extend, which keeps the revocation token so a request
// already in flight is not killed by a model switch; after /grants clear
// there is no generation to extend, so the same complete proposal takes the
// Install publication ensure uses.
//
// newGrantAdmitted reports whether publication needed a REMOTE destination
// the prior baseline did not already permit. Everything here runs under the
// same mutex ensure uses, so revoke cannot land between the publication and
// the bookkeeping that records it.
func (a *destinationAdmission) extend(ctx context.Context, edges []provider.DestinationEdge) (newGrantAdmitted bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// The stored edges stay known after a revoke, so the proposal is the
	// complete session reachability graph either way. Validate it BEFORE any
	// publication: a malformed proposal changes nothing.
	m, err := provider.NewDestinationManifest(append(append([]provider.DestinationEdge(nil), a.edges...), edges...)...)
	if err != nil {
		return false, err
	}

	if a.admitted && manifestCovers(a.manifest, m) {
		// The installed generation already carries every proposed edge:
		// re-rendering and re-publishing would be noise, not authority.
		return false, nil
	}

	// The baseline both the prompt and the outcome are judged against. Once
	// revoked, granted is authority the user WITHDREW: reusing it would
	// silently re-admit a remote they cleared, so only the exact flags (and
	// the normal loopback rule inside Permits) survive a revoke.
	//
	// If a remote was admitted silently via TOFU (never explicitly prompted
	// this session) and the candidate adds a new data-bearing purpose outside
	// its remembered purposes, withhold it from the baseline so consent runs
	// fresh for the widened purpose set.
	flags := provider.NewDestinationPolicy(a.allowed...)
	baseline, nextAutoAdmitted := a.extendBaselineLocked(m)

	// Carry forward previously remembered remotes that remain covered, then
	// check TOFU for any uncovered remote in the candidate manifest.
	var rememberedList []provider.Destination
	if a.admitted {
		for _, d := range m.Destinations() {
			if !d.IsLocal() && baseline.Permits(d) && a.remembered.Permits(d) {
				rememberedList = append(rememberedList, d)
			}
		}
	}
	matchedTOFU, matchedPurposes, tofuHealthy := a.matchTOFULocked(ctx, m, baseline)
	if len(matchedTOFU) > 0 {
		rememberedList = append(rememberedList, matchedTOFU...)
		var baseDests []provider.Destination
		baseDests = append(baseDests, a.allowed...)
		for _, d := range m.Destinations() {
			if !d.IsLocal() && baseline.Permits(d) {
				baseDests = append(baseDests, d)
			}
		}
		baseDests = append(baseDests, matchedTOFU...)
		baseline = provider.NewDestinationPolicy(baseDests...)
		if nextAutoAdmitted == nil {
			nextAutoAdmitted = make(map[provider.Destination][]string, len(matchedPurposes))
		}
		for d, ps := range matchedPurposes {
			nextAutoAdmitted[d] = ps
		}
	}
	remembered := provider.NewDestinationPolicy(rememberedList...)

	// Rendered before the decision: the question names the remotes of the
	// PROPOSED manifest that need a yes, and the rendering shows their uses.
	renderErr := a.renderForConsent(m, flags, remembered, baseline)

	policy, uncovered, choice, err := a.consent(ctx, m, baseline, renderErr, tofuHealthy)
	if err != nil {
		return false, err
	}
	newGrant := len(uncovered) > 0

	// Last look before authority changes hands — and, on a proposal the
	// baseline already covers, the only cancellation guard, because that
	// path asks no question. Cancellation arriving AFTER this point does not
	// undo the grant: publication is what decides.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	publish := a.gate.Extend
	if !a.admitted {
		publish = a.gate.Install
	}
	if err := publish(policy, m); err != nil {
		return false, err
	}
	a.manifest = m
	a.edges = m.Edges()
	a.granted = policy
	a.remembered = remembered
	a.tofuAutoAdmitted = nextAutoAdmitted
	a.admitted = true
	if choice == consentRemember && len(uncovered) > 0 {
		if a.persistTOFULocked(ctx, m, uncovered) {
			a.remembered = provider.NewDestinationPolicy(append(rememberedList, uncovered...)...)
		}
	}
	return newGrant, nil
}

// extendBaselineLocked computes the baseline policy for an extend proposal m,
// withholding any TOFU-only auto-admitted remote whose candidate data-bearing
// purposes widen beyond the remembered purposes that admitted it.
func (a *destinationAdmission) extendBaselineLocked(m *provider.DestinationManifest) (provider.DestinationPolicy, map[provider.Destination][]string) {
	if !a.admitted {
		if len(a.seedGranted) == 0 {
			return provider.NewDestinationPolicy(a.allowed...), nil
		}
		inManifest := make(map[provider.Destination]bool, len(m.Destinations()))
		for _, d := range m.Destinations() {
			inManifest[d] = true
		}
		baseDests := append([]provider.Destination(nil), a.allowed...)
		for _, d := range a.seedGranted {
			if inManifest[d] {
				baseDests = append(baseDests, d)
			}
		}
		return provider.NewDestinationPolicy(baseDests...), nil
	}
	if len(a.tofuAutoAdmitted) == 0 {
		return a.granted, nil
	}
	var allowed []provider.Destination
	allowed = append(allowed, a.allowed...)
	keptAuto := make(map[provider.Destination][]string)
	for _, d := range a.manifest.Destinations() {
		if d.IsLocal() || !a.granted.Permits(d) {
			continue
		}
		if remPurposes, tofuOnly := a.tofuAutoAdmitted[d]; tofuOnly {
			candPurposes := dataBearingPurposes(m, d)
			covered := len(candPurposes) > 0
			for _, p := range candPurposes {
				if !slices.Contains(remPurposes, p) {
					covered = false
					break
				}
			}
			if !covered {
				continue
			}
			keptAuto[d] = slices.Clone(remPurposes)
		}
		allowed = append(allowed, d)
	}
	return provider.NewDestinationPolicy(allowed...), keptAuto
}

// manifestCovers reports whether every edge in proposed already appears in
// cur with the same purpose and destination. The fallback marking is display
// metadata, not authority (a reachable fallback is exactly as reachable as a
// primary), so it alone never makes an edge new.
func manifestCovers(cur, proposed *provider.DestinationManifest) bool {
	have := make(map[provider.DestinationEdge]struct{})
	for _, e := range cur.Edges() {
		e.IsFallback = false
		have[e] = struct{}{}
	}
	for _, e := range proposed.Edges() {
		e.IsFallback = false
		if _, ok := have[e]; !ok {
			return false
		}
	}
	return true
}

// setPrompt rebinds the interactive seam — the REPL installs its lineSource
// here once it exists, so post-startup re-admissions (after /grants clear)
// run through the same input discipline as every other prompt. setReplOut
// moves the section those questions sit under onto the same stream.
func (a *destinationAdmission) setPrompt(promptYN func(ctx context.Context, prompt string) (bool, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.promptYN = promptYN
	a.promptChoice = nil
	a.interactive = promptYN != nil
}

// setPromptChoice rebinds the interactive seam with [y/a/N] support when
// interactive TTY TOFU is active.
func (a *destinationAdmission) setPromptChoice(fn func(ctx context.Context, prompt string, allowRemember bool) (consentChoice, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.promptChoice = fn
	a.promptYN = nil
	a.interactive = fn != nil
}

// setReplOut binds the writer the REPL's line source prints to. Every consent
// section drawn after that (a /model set extension, the re-admission after
// /grants clear) renders there, on the stream its question is asked on, with
// color and width measured on it. Startup admission and the subcommands never
// call it and stay on Out.
func (a *destinationAdmission) setReplOut(out io.Writer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.replOut = out
}

// renderForConsent draws m before the consent decision on the writer the
// question is asked on (replOut once bound, else Out), asking when a question
// can be asked and refusing otherwise, and returns the write error for consent,
// which refuses on it only where golem would ask about an uncovered remote.
// Callers hold a.mu.
func (a *destinationAdmission) renderForConsent(m *provider.DestinationManifest, flags, remembered, baseline provider.DestinationPolicy) error {
	w := a.out
	if a.replOut != nil {
		w = a.replOut
	} else if a.spacer != nil {
		var b strings.Builder
		if err := renderManifest(&b, m, a.keySources, remoteStatesWithRemembered(m, flags, remembered, baseline, a.consentMode()),
			manifestOpts{style: styleFor(w, a.noColor), operation: a.operation}); err != nil {
			return err
		}
		return a.spacer.writeBlock(w, b.String())
	}
	return renderManifest(w, m, a.keySources, remoteStatesWithRemembered(m, flags, remembered, baseline, a.consentMode()),
		manifestOpts{style: styleFor(w, a.noColor), operation: a.operation})
}

// pinLoopback re-installs the current generation with one provider's
// destination replaced by the LOOPBACK destination discovery selected (#477
// D11). The granted policy carries over unchanged and the replacement must
// classify local, so no authority is added: the remote set is untouched and
// the new destination auto-admits under any policy. Rebuilding the manifest
// (rather than narrowing) is required because the edges must retarget the
// provider's admitted URL to the one the clients will actually dial —
// leaving the configured URL in place would deny every request to the
// discovered backend.
func (a *destinationAdmission) pinLoopback(providerKey string, d provider.Destination) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.admitted {
		return fmt.Errorf("golem: pin before admission")
	}
	if !d.IsLocal() {
		return fmt.Errorf("golem: refusing to pin non-loopback destination for %q", providerKey)
	}
	if d.Provider() != providerKey {
		return fmt.Errorf("golem: pin destination provider %q does not match %q", d.Provider(), providerKey)
	}
	edges := make([]provider.DestinationEdge, len(a.edges))
	for i, e := range a.edges {
		if e.Destination.Provider() == providerKey {
			e.Destination = d
		}
		edges[i] = e
	}
	m, err := provider.NewDestinationManifest(edges...)
	if err != nil {
		return err
	}
	if err := a.gate.Install(a.granted, m); err != nil {
		return err
	}
	a.manifest = m
	a.edges = edges
	_, _ = fmt.Fprintf(a.out, "destination pinned: %s -> %s (discovered)\n", destinationName(providerKey), destinationURL(d))
	return nil
}

// restoreLoopback silently reverts a loopback pin when a candidate lazy
// preflight fails or cancels before committing its rebuilt bundle (#946).
func (a *destinationAdmission) restoreLoopback(providerKey string, d provider.Destination) {
	if a == nil || !d.IsLocal() || d.Provider() != providerKey {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.admitted {
		return
	}
	edges := make([]provider.DestinationEdge, len(a.edges))
	for i, e := range a.edges {
		if e.Destination.Provider() == providerKey {
			e.Destination = d
		}
		edges[i] = e
	}
	m, err := provider.NewDestinationManifest(edges...)
	if err != nil {
		return
	}
	if err := a.gate.Install(a.granted, m); err != nil {
		return
	}
	a.manifest = m
	a.edges = edges
}

// providerLocal reports whether the admitted manifest's destination for the
// named provider is on this machine; known is false when the manifest has no
// destination for it, or there is no admission.
func (a *destinationAdmission) providerLocal(name string) (local, known bool) {
	if a == nil {
		return false, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.manifest.Destinations() {
		if d.Provider() == name {
			return d.IsLocal(), true
		}
	}
	return false, false
}

// purposeReaching returns one purpose in m whose edge reaches d —
// deterministic, for diagnostics that must name the use case that made the
// destination reachable. It takes the manifest rather than reading the
// admission's, because extend diagnoses a PROPOSED manifest the session has
// not stored yet.
func purposeReaching(m *provider.DestinationManifest, d provider.Destination) string {
	for _, e := range m.Edges() {
		if e.Destination == d {
			return e.Purpose
		}
	}
	return ""
}

// render writes the /grants listing of the session's manifest in style: every
// remote with its current state, plus the cleared note while /grants clear has
// left it unadmitted. Uses and fallback marks are as admitted, not as the
// routes now stand: a route switched away from stays listed, and a fallback a
// switch made primary can still read "(fallback)". It takes a.mu, so the
// states, the cleared note and the manifest come from one moment; ensure and
// extend hold a.mu and render through renderForConsent, never through this.
func (a *destinationAdmission) render(w io.Writer, style consoleStyle) {
	a.mu.Lock()
	defer a.mu.Unlock()
	flags := provider.NewDestinationPolicy(a.allowed...)
	baseline := a.baselineLocked()
	// A listing asks nothing, so a failed write admits nothing; like the rest
	// of the slash command's output, it is not reported.
	_ = renderManifest(w, a.manifest, a.keySources, remoteStatesWithRemembered(a.manifest, flags, a.remembered, baseline, renderListing),
		manifestOpts{style: style, cleared: !a.admitted, note: a.clearedNote})
}

// renderStatus writes /status's model-server section in style: every edge the
// session's manifest knows, each remote in its state as render shows it. The
// fallback marks come from current, the edges of the routes as they now
// stand: an edge current holds (by purpose and provider) takes its mark, and
// one no current route reaches shows none (Decision 13).
func (a *destinationAdmission) renderStatus(w io.Writer, style consoleStyle, current []provider.DestinationEdge) error {
	type key struct{ purpose, provider string }
	fallback := make(map[key]bool, len(current))
	for _, e := range current {
		fallback[key{e.Purpose, e.Destination.Provider()}] = e.IsFallback
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	edges := a.manifest.Edges()
	for i, e := range edges {
		edges[i].IsFallback = fallback[key{e.Purpose, e.Destination.Provider()}]
	}
	m, err := provider.NewDestinationManifest(edges...)
	if err != nil {
		return err
	}
	return renderManifest(w, m, a.keySources, remoteStatesWithRemembered(m, provider.NewDestinationPolicy(a.allowed...), a.remembered, a.baselineLocked(), renderListing),
		manifestOpts{style: style, cleared: !a.admitted, note: a.clearedNote})
}

// baselineLocked is the policy a consent decision and its rendering are judged
// against: the grant while admitted, else the exact allow flags (plus the
// loopback rule inside Permits) and the session approvals /destinations revoke
// kept, which the next admission reuses without asking. Once revoked, granted
// is authority the user withdrew, so it never counts, and /grants clear drops
// the kept approvals too. The caller holds a.mu.
func (a *destinationAdmission) baselineLocked() provider.DestinationPolicy {
	if a.admitted {
		return a.granted
	}
	return provider.NewDestinationPolicy(append(slices.Clone(a.allowed), a.seedGranted...)...)
}

// consentMode is the render mode for a manifest shown before the consent
// decision: asking when a question can be asked, refusing otherwise.
func (a *destinationAdmission) consentMode() renderMode {
	if a.interactive && (a.promptChoice != nil || a.promptYN != nil) {
		return renderAsking
	}
	return renderRefusing
}

func parseConsentAnswer(line string, allowRemember bool) consentChoice {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return consentSession
	case "a", "always":
		if allowRemember {
			return consentRemember
		}
		return consentDeny
	default:
		return consentDeny
	}
}

func readStartupConsentLine(in io.Reader, out io.Writer, prompt string) (string, error) {
	if _, err := fmt.Fprint(out, prompt); err != nil {
		return "", questionNotShown(err)
	}
	var line []byte
	buf := make([]byte, 1)
	for {
		n, err := in.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				break
			}
			line = append(line, buf[0])
		}
		if errors.Is(err, io.EOF) {
			return "", newIndexRefusal([]string{"the startup question got no answer before input ended"}, "%w", err)
		}
		if err != nil {
			return "", err
		}
	}
	return string(line), nil
}

// startupPromptYN is the pre-REPL consent reader: one line from stdin, read
// byte-at-a-time so no buffered read-ahead can steal bytes from the line
// editor that takes over the same descriptor moments later. A prompt that
// fails to print is an errConsentNotShown error, and nothing is read: a
// question whose prompt fails to write is never answered.
func startupPromptYN(in io.Reader, out io.Writer) func(context.Context, string) (bool, error) {
	return func(_ context.Context, prompt string) (bool, error) {
		line, err := readStartupConsentLine(in, out, prompt)
		if err != nil {
			return false, err
		}
		return parseConsentAnswer(line, false) == consentSession, nil
	}
}

// startupPromptChoice is the pre-REPL [y/a/N] / [y/N] consent reader sharing
// startupPromptYN's byte-at-a-time input discipline.
func startupPromptChoice(in io.Reader, out io.Writer) func(context.Context, string, bool) (consentChoice, error) {
	return func(_ context.Context, prompt string, allowRemember bool) (consentChoice, error) {
		line, err := readStartupConsentLine(in, out, prompt)
		if err != nil {
			return consentDeny, err
		}
		return parseConsentAnswer(line, allowRemember), nil
	}
}

// lineSourcePromptYN adapts the REPL lineSource to the admission prompt seam.
// EOF declines rather than admits.
func lineSourcePromptYN(src lineSource) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, prompt string) (bool, error) {
		choice, err := lineSourcePromptChoice(src)(ctx, prompt, false)
		if err != nil {
			return false, err
		}
		return choice == consentSession, nil
	}
}

// lineSourcePromptChoice adapts the REPL lineSource to the [y/a/N] / [y/N]
// consent seam. EOF declines rather than admits.
func lineSourcePromptChoice(src lineSource) func(context.Context, string, bool) (consentChoice, error) {
	return func(ctx context.Context, prompt string, allowRemember bool) (consentChoice, error) {
		line, ok, err := src.ReadAnswer(ctx, prompt)
		if errors.Is(err, errInterrupted) {
			return consentDeny, context.Canceled
		}
		if err != nil {
			return consentDeny, err
		}
		if !ok {
			return consentDeny, nil
		}
		return parseConsentAnswer(line, allowRemember), nil
	}
}

// discoveryCandidateGuard builds the per-candidate guard for the loopback
// scan (#477): each candidate gets its own single-edge gate — the candidate
// destination under the discovery purpose — a guarded no-redirect client
// bound to it, and a context carrying the discovery capability. A candidate
// that is not literal loopback cannot even construct a gate here, so the
// scan structurally cannot leave the host.
func discoveryCandidateGuard(ctx context.Context, providerKey string) func(candidate string) (*http.Client, context.Context, error) {
	return func(candidate string) (*http.Client, context.Context, error) {
		d, err := provider.NewDestination(providerKey, candidate)
		if err != nil {
			return nil, nil, err
		}
		// No explicit IsLocal check: the zero policy below denies every
		// remote destination at Install, so a non-loopback candidate cannot
		// produce a client — proven equivalent by mutation, so the second
		// copy of the rule is deleted rather than tested.
		g := provider.NewDestinationGate()
		m, err := provider.NewDestinationManifest(provider.DestinationEdge{
			Purpose:     provider.DestinationPurposeDiscovery,
			Destination: d,
		})
		if err != nil {
			return nil, nil, err
		}
		var loopbackOnly provider.DestinationPolicy
		if err := g.Install(loopbackOnly, m); err != nil {
			return nil, nil, err
		}
		hc, err := provider.GuardHTTPClient(g, d, &http.Client{Timeout: backendProbeTimeout})
		if err != nil {
			return nil, nil, err
		}
		bctx, err := g.Bind(ctx, provider.DestinationPurposeDiscovery, providerKey)
		if err != nil {
			return nil, nil, err
		}
		return hc, bctx, nil
	}
}

// effectiveConfigForDiscovery returns the config discovery should read.
// The admission was built from the EFFECTIVE config's edges; discovery must
// see the same base URLs, so a caller that only holds the raw config asks
// here rather than re-materializing. Falls back to the raw config when the
// admission carries no effective copy (never the case for subcommands).
func (a *destinationAdmission) effectiveConfigForDiscovery(raw *config.Config) *config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.effectiveCfg != nil {
		return a.effectiveCfg
	}
	return raw
}

// compatURLOverride records which configured endpoint an explicit override
// replaces and which flag or environment variable supplied it.
type compatURLOverride struct {
	provider, url, source string
}

// destinationURLRefusal describes a failure to materialize the configured
// destinations. An invalid URL override names its source. For models.json,
// name the provider only when a single effective entry is invalid: the map
// iteration in Materialize does not identify which of several failed first.
func destinationURLRefusal(err error, cfg *config.Config, ollamaURL string, override compatURLOverride) error {
	if cfg != nil && len(cfg.Providers) == 0 {
		return newIndexRefusal([]string{"models.json configures no providers"}, "%w", err)
	}
	if !errors.Is(err, provider.ErrDestinationInvalid) {
		return err
	}
	// Name the override only when Materialize actually rejected its URL.
	var input *provider.DestinationInputError
	if override.provider != "" && errors.As(err, &input) && input.URLProvider == override.provider {
		return withHumanFacts([]string{override.source + ": " + input.Rule}, err)
	}
	ollamaApplies := ollamaURL != ""
	if cfg != nil && ollamaApplies {
		pc, ok := cfg.Providers["ollama"]
		ollamaApplies = ok && (pc.APIFormat == "" || pc.APIFormat == "ollama")
	}
	if ollamaApplies {
		if _, derr := provider.NewDestination("ollama", ollamaURL); derr != nil {
			return newIndexRefusal([]string{"-ollama-url is not a valid server URL", "pass the server root, e.g. http://127.0.0.1:11434"}, "%w", err)
		}
	}
	if cfg == nil {
		return err
	}
	// effectiveURL is the URL Materialize gives name (effective.go).
	effectiveURL := func(name string) string {
		switch {
		case override.provider != "" && name == override.provider:
			return override.url
		case name == "ollama" && ollamaApplies:
			return ollamaURL
		}
		return cfg.Providers[name].BaseURL
	}
	var failed []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		if _, derr := provider.NewDestination(name, effectiveURL(name)); derr != nil {
			failed = append(failed, name)
		}
	}
	const entryRepair = "fix this provider's entry in models.json"
	switch len(failed) {
	case 0:
		return err
	case 1:
	default:
		return newIndexRefusal([]string{"a provider in models.json: its name or base_url is not a valid destination", entryRepair}, "%w", err)
	}
	name := failed[0]
	raw := effectiveURL(name)
	why, repair := "its name or base_url is not a valid destination", entryRepair
	if u, perr := url.Parse(raw); perr == nil && u.User != nil {
		why, repair = "its base_url must not carry a user name or password", "fix its base_url in models.json"
	} else if _, derr := provider.NewDestination("provider", raw); derr != nil {
		why, repair = "its base_url is not a valid destination", "fix its base_url in models.json"
	}
	return newIndexRefusal([]string{"provider " + cappedQuotedField(name) + ": " + why, repair}, "%w", err)
}

// admitForSubcommand is the shared noninteractive admission sequence for the
// semantic one-shot subcommands (models/index/source): materialize, plan,
// render, admit via the exact -allow-destination set — NEVER a prompt (D10;
// these commands do not read stdin for consent). A remote destination outside
// the allowlist fails closed with the diagnostic naming it and the flag that
// would cover it. The section on errOut describes operation (the subcommand's
// name) and honors noColor.
func admitForSubcommand(
	ctx context.Context,
	cfg *config.Config,
	routes []providerbootstrap.PlannedRoute,
	opts providerbootstrap.PlanOptions,
	allow []string,
	ollamaOverride string,
	override compatURLOverride,
	operation string,
	noColor bool,
	errOut io.Writer,
) (*provider.DestinationGate, *providerbootstrap.NetworkPlan, *destinationAdmission, error) {
	return admitForSubcommandWithStore(ctx, cfg, "", nil, routes, opts, allow, ollamaOverride, override, operation, noColor, errOut)
}

func admitForSubcommandWithStore(
	ctx context.Context,
	cfg *config.Config,
	origin config.OriginSource,
	credStore config.CredentialStore,
	routes []providerbootstrap.PlannedRoute,
	opts providerbootstrap.PlanOptions,
	allow []string,
	ollamaOverride string,
	override compatURLOverride,
	operation string,
	noColor bool,
	errOut io.Writer,
) (*provider.DestinationGate, *providerbootstrap.NetworkPlan, *destinationAdmission, error) {
	eff, err := providerbootstrap.Materialize(cfg, ollamaOverride, override.provider, override.url)
	if err != nil {
		return nil, nil, nil, destinationURLRefusal(err, cfg, ollamaOverride, override)
	}
	warnCredentialLookupErrors(errOut, nil, eff, eff.ResolveCredentials(origin, credStore))
	netPlan, err := providerbootstrap.BuildNetworkPlan(eff, routes, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	gate := provider.NewDestinationGate()
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:       gate,
		Edges:      netPlan.Edges,
		AllowFlags: allow,
		Out:        errOut,
		KeySources: keySourceLines(eff.Config()),
		NoColor:    noColor,
		Operation:  operation,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	adm.effectiveCfg = eff.Config()
	if err := adm.ensure(ctx); err != nil {
		return nil, nil, nil, err
	}
	return gate, netPlan, adm, nil
}
