package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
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
// reference, sorted by provider name. Provider names are sanitized for console
// display; key values never appear. Keyless providers and ${NAME} references
// produce no warnings.
func literalAPIKeyWarnings(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[name]
		if p.APIKey == "" || len(cfg.APIKeyRefNames(name)) > 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf(
			"warning: provider %s uses a plain-text api_key in models.json; use a ${NAME} environment variable reference instead",
			cappedQuotedField(name),
		))
	}
	return lines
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
