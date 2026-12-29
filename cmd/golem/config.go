package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// chainPlan is the resolved routing strategy for ONE use case. Exactly one of
// chain or useRecommend is meaningful; both are zero only when the resolver
// also returns an error, so callers must check err before reading them.
//
// useCase travels WITH the chain because a process resolves exactly one active
// route (#476 D3) that then feeds destination admission, tool-capability
// preflight, input-ceiling derivation, and caller construction. Passing the
// chain alone to those seams and restating the use case at each one is what
// lets them silently disagree; carrying both on one value makes the mismatch
// unrepresentable (#476 I5).
type chainPlan struct {
	chain             []string   // strict PreferredChain when non-empty
	roles             [][]string // empty, or parallel to chain (BuildNetworkPlan enforces it): the roles that named each entry
	useRecommend      bool       // true => empty-Model recommend (no applicable default, or nil cfg)
	useCase           string     // the routing use case this plan was resolved FOR
	suppliedByUseCase string     // Defaults key that supplied the active role
}

// loadConfig applies golem's config-discovery rules and reports where the
// config came from. An explicit path that fails to load is fatal;
// auto-discovery that finds nothing returns (nil, Origin{}, nil) so the caller
// passes Config:nil to providerbootstrap.New (default Ollama). A relative
// winning path is made absolute before it is stored; "loaded" is cfg != nil.
func loadConfig(path string) (*config.Config, config.Origin, error) {
	if path != "" {
		cfg, err := config.Load(path)
		if err != nil {
			return nil, config.Origin{}, newIndexRefusal(configLoadFacts(path, err), "golem: load config %q: %w", path, err)
		}
		return cfg, config.Origin{Source: config.OriginExplicit, Path: absoluteConfigPath(path)}, nil
	}
	cfg, origin, err := config.DefaultWithOrigin()
	if err != nil {
		if errors.Is(err, config.ErrConfigNotFound) {
			return nil, config.Origin{}, nil
		}
		return nil, config.Origin{}, withKeyRefusalRemedy(newIndexRefusal(configLoadFacts("", err), "golem: discover config: %w", err))
	}
	origin.Path = absoluteConfigPath(origin.Path)
	return cfg, origin, nil
}

// literalAPIKeyWarnings returns one warning line per provider in cfg whose
// api_key is stored as plain text rather than a ${NAME} environment variable
// reference or resolved from the OS credential store, sorted by provider name.
// Provider names are sanitized for console display; key values never appear.
// Keyless providers, ${NAME} references, and OS credential store keys produce
// no warnings.
func literalAPIKeyWarnings(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[name]
		if p.APIKey == "" || len(cfg.APIKeyRefNames(name)) > 0 || cfg.APIKeyFromStore(name) {
			continue
		}
		lines = append(lines, fmt.Sprintf(
			"warning: provider %s uses a plain-text api_key in models.json; use a ${NAME} environment variable reference instead",
			cappedQuotedField(name),
		))
	}
	return lines
}

// credentialLookupWarnings formats secret-free stderr warnings for OS
// credential store lookup failures. Access-denied / locked-store errors always
// warn; unavailable-store errors warn only for remote (non-local) providers so
// keyless local backends on headless hosts stay quiet.
func credentialLookupWarnings(eff *providerbootstrap.Effective, errs []config.CredentialLookupError) []string {
	if len(errs) == 0 {
		return nil
	}
	var dests map[string]provider.Destination
	if eff != nil {
		dests = eff.Destinations()
	}
	var lines []string
	for _, e := range errs {
		isLocal := false
		if d, ok := dests[e.Provider]; ok && d.IsLocal() {
			isLocal = true
		}
		switch {
		case errors.Is(e.Err, config.ErrCredentialAccessDenied):
			lines = append(lines, fmt.Sprintf(
				"warning: provider %s could not read its api_key from the OS credential store (access denied or store locked); continuing without a stored key",
				cappedQuotedField(e.Provider),
			))
		case errors.Is(e.Err, config.ErrCredentialStoreUnavailable):
			if isLocal {
				continue
			}
			lines = append(lines, fmt.Sprintf(
				"warning: provider %s could not read its api_key because the OS credential store is unavailable; continuing without a stored key (set GO_LLM_NO_CREDENTIAL_STORE=1 to skip lookups)",
				cappedQuotedField(e.Provider),
			))
		default:
			if isLocal {
				continue
			}
			lines = append(lines, fmt.Sprintf(
				"warning: provider %s could not read its api_key from the OS credential store; continuing without a stored key",
				cappedQuotedField(e.Provider),
			))
		}
	}
	return lines
}

// warnCredentialLookupErrors writes any credentialLookupWarnings lines to w.
func warnCredentialLookupErrors(w io.Writer, spacer *blockSpacer, eff *providerbootstrap.Effective, errs []config.CredentialLookupError) {
	if w == nil {
		return
	}
	lines := credentialLookupWarnings(eff, errs)
	if len(lines) == 0 {
		return
	}
	if spacer != nil {
		_ = spacer.writeBlock(w, strings.Join(lines, "\n")+"\n")
		return
	}
	_, _ = io.WriteString(w, strings.Join(lines, "\n")+"\n")
}

// bootstrapCredentialInput avoids duplicate OS credential store calls (and
// duplicate OS Keychain prompts) when backend discovery did not change any
// endpoint: effCfg already holds the resolved credentials and provenance.
// When discovery chose a new loopback endpoint, rawCfg and credStore are
// returned so providerbootstrap.New re-resolves against the discovered URL.
func bootstrapCredentialInput(rawCfg, effCfg *config.Config, discovered bool, credStore config.CredentialStore) (*config.Config, config.CredentialStore) {
	if discovered {
		return rawCfg, credStore
	}
	if effCfg != nil {
		return effCfg, nil
	}
	return rawCfg, nil
}

// warnBundleCredentialWarnings emits secret-free stderr warnings for any
// post-discovery Op=="credential" ProviderWarning entries on a bundle built by
// paths that do not route bundle.Warnings through bootstrapProblems (such as
// /escalate and golem models).
func warnBundleCredentialWarnings(w io.Writer, spacer *blockSpacer, eff *providerbootstrap.Effective, warns []error) {
	var errs []config.CredentialLookupError
	for _, warn := range warns {
		var pw *providerbootstrap.ProviderWarning
		if errors.As(warn, &pw) && pw.Op == "credential" {
			errs = append(errs, config.CredentialLookupError{Provider: pw.Provider, Err: pw.Err})
		}
	}
	warnCredentialLookupErrors(w, spacer, eff, errs)
}

// warnLiteralAPIKeys writes one stderr warning line per provider in cfg whose
// api_key is stored as plain text. When spacer is non-nil, the lines are
// written as a single startup block so surrounding blocks stay separated.
func warnLiteralAPIKeys(w io.Writer, spacer *blockSpacer, cfg *config.Config) {
	if w == nil {
		return
	}
	lines := literalAPIKeyWarnings(cfg)
	if len(lines) == 0 {
		return
	}
	_ = spacer.writeBlock(w, strings.Join(lines, "\n")+"\n")
}

// configName is the models.json a load failed on, as the user named it: the
// -config path, else GO_LLM_CONFIG's, else the discovered file.
func configName(path string) string {
	if path == "" {
		env, ok := os.LookupEnv("GO_LLM_CONFIG")
		if !ok {
			return "the discovered models.json"
		}
		path = env
	}
	return "models.json " + cappedQuotedField(path)
}

// configLoadFacts is a models.json load failure in golem's words: the file
// with errno words when it could not be read, else configDiagnosticFacts.
// Never the error's text, which can quote a base_url's password.
func configLoadFacts(path string, err error) []string {
	name := configName(path)
	d, ok := config.DiagnosticOf(err)
	if !ok || d.Code == config.CodeIO {
		return []string{withErrno(name+" could not be read", err)}
	}
	facts := configDiagnosticFacts(d, err)
	if d.Code != config.CodeConfigDiscoveryInvalid { // no file was named: the variable is the input
		facts[0] = name + ": " + facts[0]
	}
	return facts
}

// configRemedy is golem's repair for a config failure, "" when it has none:
// its flag for a refused key reference, and for a file that is not UTF-8
// (#899) the offset config found, since golem shows no parser text and tools
// such as jq accept such a file. The offset is a number, never file content.
func configRemedy(d config.Diagnostic, err error) string {
	var bad *config.InvalidUTF8Error
	switch {
	case d.Code == config.CodeKeyReferenceRefused:
		return keyRefusalRemedy
	case d.Code == config.CodeParseError && errors.As(err, &bad):
		return "not valid UTF-8 at byte offset " + strconv.Itoa(bad.Offset) + "; fix that byte or save the file as UTF-8"
	}
	return ""
}

// configDiagnosticText is a config diagnostic's bounded words for Error():
// its code, its subject, and golem's remedy (configRemedy).
func configDiagnosticText(d config.Diagnostic, err error) string {
	msg := string(d.Code)
	if d.Subject != "" { // already control-free and bounded by config
		msg += " " + d.Subject
	}
	if remedy := configRemedy(d, err); remedy != "" {
		msg += "; " + remedy
	}
	return msg
}

// configDiagnosticFacts is a config diagnostic's one human projection (#917
// I5, #934): golem's human words for the code and its subject through the
// console cleaner, then golem's remedy (configRemedy). config bounds the
// subject and drops controls, but lets line separators and mark floods
// through. A discovery refusal names no file: config's only one is a
// GO_LLM_CONFIG that is set but empty (config.discoverConfigPath), so golem
// names the variable and the repair.
func configDiagnosticFacts(d config.Diagnostic, err error) []string {
	if d.Code == config.CodeConfigDiscoveryInvalid {
		return []string{"GO_LLM_CONFIG is set but empty", "unset it, or set it to a models.json path"}
	}
	fact := configDiagnosticSentence(d, err)
	if remedy := configRemedy(d, err); remedy != "" {
		return []string{fact, remedy}
	}
	return []string{fact}
}

// configDiagnosticSentence renders a config.Diagnostic in golem's own words
// rather than raw diagnostic codes (#934). Subject is cleaned and bounded with
// cappedField; never reads err.Error().
func configDiagnosticSentence(d config.Diagnostic, err error) string {
	subj := ""
	if d.Subject != "" {
		subj = cappedField(d.Subject)
	}
	withSubj := func(base, with string) string {
		if subj == "" {
			return base
		}
		return strings.ReplaceAll(with, "%s", subj)
	}
	switch d.Code {
	case config.CodeConfigNotFound:
		return "file not found"
	case config.CodeIO:
		return withErrno("file could not be read", err)
	case config.CodeParseError:
		// The same code covers syntax, type mismatches and custom decoders
		// (e.g. durations). Their error text can contain file contents.
		var syntax *json.SyntaxError
		var badUTF8 *config.InvalidUTF8Error
		var wrongType *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syntax), errors.As(err, &badUTF8):
			return "invalid JSON"
		case errors.As(err, &wrongType):
			return "a configuration value has the wrong type"
		default:
			return "a configuration value could not be decoded"
		}
	case config.CodeRenderError:
		return "configuration could not be formatted"
	case config.CodeDuplicateKeys:
		return "duplicate JSON keys"
	case config.CodeProviderRequired:
		return "at least one provider is required"
	case config.CodeProviderNameInvalid:
		return withSubj("invalid provider name", "invalid provider name %s")
	case config.CodeProviderEndpointInvalid:
		return withSubj("invalid provider base_url", "provider %s has an invalid base_url")
	case config.CodeProviderFormatInvalid:
		return withSubj("invalid provider api_format", "provider %s has an invalid api_format")
	case config.CodeSlotPolicyInvalid:
		return withSubj("invalid slot policy", "invalid slot policy for %s")
	case config.CodeModelInvalid:
		return withSubj("invalid model entry", "invalid model %s")
	case config.CodeThinkInvalid:
		return withSubj("invalid thinking configuration", "invalid thinking configuration for %s")
	case config.CodeProviderNotFound:
		if d.SubjectKind == config.SubjectRole {
			return withSubj("a role refers to an unknown provider", "role %s refers to an unknown provider")
		}
		return withSubj("unknown provider", "unknown provider %s")
	case config.CodeDefaultsInvalid:
		if d.SubjectKind == config.SubjectRole {
			return withSubj("defaults refer to an unknown role", "defaults refer to unknown role %s")
		}
		return withSubj("invalid defaults", "invalid default for %s")
	case config.CodeKeyReferenceMalformed:
		return withSubj("malformed API key reference", "malformed API key reference for provider %s")
	case config.CodeKeyReferenceUnavailable:
		return withSubj("referenced API key is unavailable", "referenced API key is unavailable for provider %s")
	case config.CodeKeyReferenceRefused:
		return withSubj("API key reference refused", "API key reference refused for provider %s")
	case config.CodeInvalidArgument:
		return withSubj("invalid configuration value", "invalid configuration value for %s")
	case config.CodeRoleNotFound:
		return withSubj("unknown role", "unknown role %s")
	case config.CodeProviderExists:
		return withSubj("provider already exists", "provider %s already exists")
	case config.CodeProviderInUse:
		return withSubj("provider is in use", "provider %s is in use")
	case config.CodeEligibilityIneligible:
		return withSubj("model is not eligible", "model %s is not eligible")
	case config.CodeEligibilityUnknown:
		return withSubj("model eligibility is unknown", "model %s eligibility is unknown")
	case config.CodeSelectorConflict:
		return withSubj("conflicting model selector", "conflicting model selector %s")
	case config.CodeTargetExists:
		return withSubj("target already exists", "target %s already exists")
	case config.CodeRevisionConflict:
		return "configuration changed since it was read"
	case config.CodeDurabilityUncertain:
		return "configuration save durability could not be confirmed"
	case config.CodeRoleExists:
		return withSubj("role already exists", "role %s already exists")
	case config.CodeRoleInUse:
		return withSubj("role is in use", "role %s is in use")
	case config.CodeUseCaseNotFound:
		return withSubj("unknown use case", "unknown use case %s")
	case config.CodeDropConfirmationRequired:
		return withSubj("confirmation required to drop fields", "confirmation required to drop fields for %s")
	case config.CodeCredentialNotFound:
		return withSubj("credential not found", "credential not found for %s")
	case config.CodeCredentialStoreUnavailable:
		return "credential store is unavailable"
	case config.CodeCredentialAccessDenied:
		return "credential store access denied"
	default:
		return withSubj("invalid configuration", "invalid configuration for %s")
	}
}

// absoluteConfigPath makes a relative config path absolute at load time. On
// POSIX it joins the working directory without Clean: filepath.Abs would fold
// ".." lexically, naming a different file than os.ReadFile read when the path
// crosses a symlink. Windows has drive-relative and root-relative forms only
// the OS resolves, so it uses filepath.Abs. On failure the path is returned
// unchanged.
func absoluteConfigPath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if runtime.GOOS == "windows" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	cwd, err := os.Getwd()
	if err != nil {
		return p
	}
	return strings.TrimSuffix(cwd, "/") + "/" + p
}

// configRepairPath names the file a config repair should edit: the loaded
// config's path, else where a new user config would go. A curated profile is
// built into golem: it has no file to edit, so its path is unknown ("").
func configRepairPath(origin config.Origin, loaded bool) string {
	if loaded {
		if origin.Source == config.OriginProfile && !filepath.IsAbs(origin.Path) {
			return ""
		}
		return origin.Path
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "go-llm/models.json in your user config directory"
	}
	return filepath.Join(dir, "go-llm", "models.json")
}

// shortHome shortens a path under the home directory to ~/rest. Only a true
// directory prefix counts: /home/userx is not under /home/user.
func shortHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if prefix := home + string(filepath.Separator); strings.HasPrefix(p, prefix) {
		return "~/" + filepath.ToSlash(strings.TrimPrefix(p, prefix))
	}
	return p
}

// planActiveRoute resolves the SINGLE model route this process runs on (#476
// D3): the planning route in -goal mode, the agent route otherwise.
//
// -goal (AgentFlow plan authoring) is mutually exclusive with every execution
// mode -- task plans, -p, write/exec, RAG, delegate, dispatch, MCP -- and
// exits after locking a plan. One live route per process is therefore
// sufficient, and a second orchestrator or a phase state machine would be
// machinery with nothing to select between.
//
// Resolution is delegated to the providerbootstrap planners because the #477
// network plan is the ONLY place chains may be resolved -- nothing after the
// plan may call RoleFallbackChain independently, or the consumed chain and
// the admitted chain could diverge. The planning route uses the optional
// use-case planner: an absent "planning" key resolves through the ordered
// fallbacks (reasoning, analysis, agent), and only when none of those is
// configured does planning degrade to recommendation, matching the agent
// route's own configless behavior. A resolvable use case whose ROLE is
// invalid or circular is fatal either way: a plan authored by an
// unresolvable route is worse than a startup error.
func planActiveRoute(cfg *config.Config, goalMode bool) (providerbootstrap.PlannedRoute, error) {
	if goalMode {
		return providerbootstrap.PlanOptionalUseCaseRoute(cfg, config.UseCasePlanning)
	}
	return providerbootstrap.PlanAgentRoute(cfg)
}

// recommendNotice renders the startup line for a mode whose active route
// resolved to recommendation. Parameterized by the active use case rather
// than duplicated per mode (#476 D5): the agent wording is byte-identical to
// the pre-#476 line, and goal mode names what was actually absent -- the
// planning key AND every one of its fallbacks, since RoleForUseCase walked
// them all before recommending.
func recommendNotice(useCase string) string {
	if useCase == config.UseCasePlanning {
		return "no defaults.planning configured (and no reasoning, analysis, or agent fallback); using model recommendation (run will route to the recommended model)"
	}
	return "no defaults.agent configured; using model recommendation (run will route to the recommended model)"
}

// chainPlanFor derives the cmd-local chainPlan from the planned active route.
// This is the ONLY chainPlan constructor wiring may use: deriving from the
// PlannedRoute that entered the network plan is what keeps the consumed
// chain, the admitted chain, and the stamped use case one value (#476 I5).
func chainPlanFor(route providerbootstrap.PlannedRoute) chainPlan {
	return chainPlan{
		chain:             route.Chain,
		roles:             route.Roles,
		useRecommend:      route.Recommend,
		useCase:           route.UseCase,
		suppliedByUseCase: route.SuppliedByUseCase,
	}
}
