package main

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
)

// Chain-resolution semantics (agent literal check, optional use-case
// fallbacks, fatal unresolvable roles) are owned and tested by the
// providerbootstrap planners -- the #477 network plan is the only place
// chains may be resolved. The tests here pin what cmd/golem adds on top:
// which route is ACTIVE for a mode, and that the derived chainPlan carries
// the planned route's chain, recommend marker, and use case unchanged.

func TestPlanActiveRoute_SelectsRouteByMode(t *testing.T) {
	// The single active route (#476 D3, I5). Goal mode authors plans and is
	// mutually exclusive with every execution mode, so one route per process
	// suffices -- but it must be the RIGHT one at every seam, which is why
	// the use case travels on the value rather than being restated.
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"ollama": {}},
		Models: map[string]config.ModelConfig{
			"planner": {Name: "big", Provider: "ollama"},
			"agentic": {Name: "fast", Provider: "ollama"},
		},
		Defaults: map[string]string{"planning": "planner", "agent": "agentic"},
	}
	goal, err := planActiveRoute(cfg, true)
	if err != nil {
		t.Fatalf("goal mode: %v", err)
	}
	if goal.UseCase != config.UseCasePlanning {
		t.Errorf("goal mode UseCase = %q, want %q", goal.UseCase, config.UseCasePlanning)
	}
	if !reflect.DeepEqual(goal.Chain, []string{"ollama/big"}) {
		t.Errorf("goal mode chain = %v, want the planning chain [ollama/big]", goal.Chain)
	}

	exec, err := planActiveRoute(cfg, false)
	if err != nil {
		t.Fatalf("execution mode: %v", err)
	}
	if exec.UseCase != "agent" {
		t.Errorf("execution UseCase = %q, want %q", exec.UseCase, "agent")
	}
	if !reflect.DeepEqual(exec.Chain, []string{"ollama/fast"}) {
		t.Errorf("execution chain = %v, want the agent chain [ollama/fast]", exec.Chain)
	}
}

func TestPlanActiveRoute_PlanningHopsAndSelectors(t *testing.T) {
	// Chains carry provider-qualified selectors and configured model
	// fallbacks, exactly as the agent chain does: whatever admission,
	// preflight, and the caller consume must be the full reachable set, not
	// the primary alone (#476 I2).
	models := map[string]config.ModelConfig{
		"planner":  {Name: "big", Provider: "ollama", Fallbacks: []string{"backup"}},
		"backup":   {Name: "small", Provider: "ollama"},
		"reasoner": {Name: "think", Provider: "openai"},
		"analyst":  {Name: "mid", Provider: "ollama"},
		"agentic":  {Name: "fast", Provider: "ollama"},
		"chatty":   {Name: "chat", Provider: "ollama"},
	}
	providers := map[string]config.ProviderConfig{"ollama": {}, "openai": {}}
	tests := []struct {
		name          string
		defaults      map[string]string
		wantChain     []string
		wantSource    string
		wantRecommend bool
	}{
		{"explicit planning wins, with its model fallbacks",
			map[string]string{"planning": "planner", "reasoning": "reasoner", "agent": "agentic"},
			[]string{"ollama/big", "ollama/small"}, "planning", false},
		{"reasoning hop",
			map[string]string{"reasoning": "reasoner", "analysis": "analyst", "agent": "agentic"},
			[]string{"openai/think"}, "reasoning", false},
		{"analysis hop",
			map[string]string{"analysis": "analyst", "agent": "agentic"},
			[]string{"ollama/mid"}, "analysis", false},
		{"agent hop",
			map[string]string{"agent": "agentic"},
			[]string{"ollama/fast"}, "agent", false},
		{"no applicable default falls back to recommendation",
			map[string]string{"chat": "chatty"},
			nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Providers: providers, Models: models, Defaults: tt.defaults}
			route, err := planActiveRoute(cfg, true)
			if err != nil {
				t.Fatalf("planActiveRoute: %v", err)
			}
			if route.Recommend != tt.wantRecommend {
				t.Errorf("Recommend = %v, want %v", route.Recommend, tt.wantRecommend)
			}
			if !reflect.DeepEqual(route.Chain, tt.wantChain) {
				t.Errorf("chain = %v, want %v", route.Chain, tt.wantChain)
			}
			if route.SuppliedByUseCase != tt.wantSource {
				t.Errorf("role source = %q, want %q", route.SuppliedByUseCase, tt.wantSource)
			}
			if route.UseCase != config.UseCasePlanning {
				t.Errorf("UseCase = %q, want %q", route.UseCase, config.UseCasePlanning)
			}
		})
	}
}

func TestPlanActiveRoute_NilConfigRecommendsUnderTheModeUseCase(t *testing.T) {
	// Recommendation mode still routes UNDER the mode's use case; the use
	// case is a property of the route, not of having a chain.
	goal, err := planActiveRoute(nil, true)
	if err != nil {
		t.Fatalf("goal: %v", err)
	}
	if !goal.Recommend || goal.UseCase != config.UseCasePlanning {
		t.Errorf("goal route = %+v, want recommend under planning", goal)
	}
	exec, err := planActiveRoute(nil, false)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !exec.Recommend || exec.UseCase != "agent" {
		t.Errorf("exec route = %+v, want recommend under agent", exec)
	}
}

func TestPlanActiveRoute_UnresolvablePlanningRoleFatal(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
	}{
		{"unknown model fallback", &config.Config{
			Models:   map[string]config.ModelConfig{"planner": {Name: "big", Provider: "ollama", Fallbacks: []string{"ghost"}}},
			Defaults: map[string]string{"planning": "planner"},
		}},
		{"empty role mapping", &config.Config{
			Models:   map[string]config.ModelConfig{"planner": {Name: "big", Provider: "ollama"}},
			Defaults: map[string]string{"planning": ""},
		}},
		{"circular fallbacks", &config.Config{
			Models: map[string]config.ModelConfig{
				"planner": {Name: "big", Provider: "ollama", Fallbacks: []string{"other"}},
				"other":   {Name: "mid", Provider: "ollama", Fallbacks: []string{"planner"}},
			},
			Defaults: map[string]string{"planning": "planner"},
		}},
		{"role reached via a fallback hop is unresolvable", &config.Config{
			Models:   map[string]config.ModelConfig{"reasoner": {Name: "think", Provider: "ollama", Fallbacks: []string{"ghost"}}},
			Defaults: map[string]string{"reasoning": "reasoner"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := planActiveRoute(tt.cfg, true); err == nil {
				t.Fatal("err = nil, want a fatal startup error")
			}
		})
	}
}

func TestChainPlanFor_CarriesTheRouteUnchanged(t *testing.T) {
	// chainPlanFor is the only chainPlan constructor wiring may use: the
	// consumed chain, the admitted chain, and the stamped use case must be
	// one value (#476 I5). Dropping any field here silently detaches a seam
	// from the admitted plan.
	strict := providerbootstrap.PlannedRoute{
		UseCase:           config.UseCasePlanning,
		SuppliedByUseCase: "analysis",
		Chain:             []string{"ollama/big", "ollama/small"},
	}
	got := chainPlanFor(strict)
	if !reflect.DeepEqual(got.chain, strict.Chain) || got.useRecommend || got.useCase != config.UseCasePlanning || got.suppliedByUseCase != "analysis" {
		t.Errorf("chainPlanFor(strict) = %+v, want chain/useCase carried and no recommend", got)
	}

	rec := providerbootstrap.PlannedRoute{UseCase: "agent", Recommend: true}
	got = chainPlanFor(rec)
	if got.chain != nil || !got.useRecommend || got.useCase != "agent" {
		t.Errorf("chainPlanFor(recommend) = %+v, want recommend under agent with nil chain", got)
	}
}

func TestRecommendNotice_NamesTheActiveUseCase(t *testing.T) {
	// The agent wording is pinned byte-identical to the pre-#476 line (I9);
	// goal mode names what was actually absent -- the planning key AND every
	// fallback RoleForUseCase walked before recommending.
	agentWant := "no defaults.agent configured; using model recommendation (run will route to the recommended model)"
	if got := recommendNotice("agent"); got != agentWant {
		t.Errorf("recommendNotice(agent) = %q, want the pre-#476 line %q", got, agentWant)
	}
	got := recommendNotice(config.UseCasePlanning)
	for _, want := range []string{"defaults.planning", "reasoning", "analysis", "agent", "model recommendation"} {
		if !strings.Contains(got, want) {
			t.Errorf("recommendNotice(planning) = %q, missing %q", got, want)
		}
	}
	if got == agentWant {
		t.Error("planning notice must not claim defaults.agent was the absent key")
	}
}

func TestLoadConfig_ExplicitBadPathFatal(t *testing.T) {
	if _, _, err := loadConfig("/nonexistent/path/models.json"); err == nil {
		t.Fatal("err = nil for nonexistent explicit config path, want fatal")
	}
}

const originTestConfig = `{"providers":{"local":{"base_url":"http://127.0.0.1:1"}},"models":{"m":{"name":"x","provider":"local","type":"dense"}},"defaults":{"agent":"m"}}`

func isolateConfigEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	t.Setenv("AppData", filepath.Join(home, "appdata"))
	t.Setenv("GO_LLM_CONFIG", "") // registers restore of the developer's value
	_ = os.Unsetenv("GO_LLM_CONFIG")
	return home
}

func TestLoadConfigOrigin(t *testing.T) {
	isolateConfigEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "c.json"), []byte(originTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cfg, o, err := loadConfig("c.json")
	if err != nil || cfg == nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if o.Source != config.OriginExplicit || !filepath.IsAbs(o.Path) || filepath.Base(o.Path) != "c.json" {
		t.Fatalf("origin = %+v, want explicit absolute path to c.json", o)
	}

	empty := t.TempDir()
	t.Chdir(empty)
	cfg, o, err = loadConfig("")
	if cfg != nil || o != (config.Origin{}) || err != nil {
		t.Fatalf("config present = %t, origin = %+v, err = %v; want absent config, Origin{}, nil", cfg != nil, o, err)
	}
}

// TestLoadConfigKeepsCredentialBytes pins that an auto-discovered config's
// env-expanded api_key reaches golem byte for byte: a non-UTF-8 byte must not
// become U+FFFD, or the key sent and the secret matcher's components change.
func TestLoadConfigKeepsCredentialBytes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX environment values carry raw bytes")
	}
	isolateConfigEnv(t)
	t.Chdir(t.TempDir())
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Skip("no user config dir")
	}
	path := filepath.Join(dir, "go-llm", "models.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const raw = `{"providers":{"p":{"base_url":"http://127.0.0.1:1","api_format":"openai-compat","api_key":"${GOLEM_857_RAW_KEY}"}},` +
		`"models":{"m":{"name":"x","provider":"p","type":"dense"}},"defaults":{"agent":"m"}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	const key = "sk-synthetic-\xff\xfe-857"
	t.Setenv("GOLEM_857_RAW_KEY", key)
	cfg, o, err := loadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if o.Source != config.OriginUserConfig {
		t.Fatalf("origin = %+v, want the user config", o)
	}
	if got := cfg.Providers["p"].APIKey; got != key {
		t.Errorf("api_key bytes = %q, want %q", got, key)
	}
}

func TestLoadConfigRelativeOrigins(t *testing.T) {
	isolateConfigEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(originTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "env.json"), []byte(originTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	t.Setenv("GO_LLM_CONFIG", "env.json")
	_, o, err := loadConfig("")
	if err != nil || o.Source != config.OriginEnvOverride || !filepath.IsAbs(o.Path) {
		t.Fatalf("env: origin = %+v, err = %v, want absolute env path", o, err)
	}

	_ = os.Unsetenv("GO_LLM_CONFIG")
	_, o, err = loadConfig("")
	if err != nil || o.Source != config.OriginWorkingDir || !filepath.IsAbs(o.Path) || filepath.Base(o.Path) != "models.json" {
		t.Fatalf("working dir: origin = %+v, err = %v, want absolute models.json", o, err)
	}

	if runtime.GOOS == "windows" {
		return
	}
	// A path through a symlinked directory with ".." keeps its "..": Clean
	// would name a different file than the one ReadFile opened.
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "sub", "m.json"), []byte(originTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(real, "sub", "deep"), link); err != nil {
		t.Fatal(err)
	}
	_, o, err = loadConfig("link/../m.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(o.Path, "/link/../m.json") || !filepath.IsAbs(o.Path) {
		t.Fatalf("path = %q, want absolute with link/../ preserved", o.Path)
	}
}

func TestLoadConfigRelativeOriginsWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("drive-relative and root-relative paths are Windows-only")
	}
	isolateConfigEnv(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "models.json")
	if err := os.WriteFile(file, []byte(originTestConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	vol := filepath.VolumeName(dir)
	for _, p := range []string{vol + "models.json", strings.TrimPrefix(file, vol)} {
		_, o, err := loadConfig(p)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		a, _ := os.Stat(o.Path)
		b, _ := os.Stat(file)
		if a == nil || !os.SameFile(a, b) {
			t.Fatalf("%s -> %q is not the loaded file", p, o.Path)
		}
	}
}

func TestConfigRepairPath(t *testing.T) {
	isolateConfigEnv(t)
	loaded := config.Origin{Source: config.OriginExplicit, Path: "/etc/x/models.json"}
	if got := configRepairPath(loaded, true); got != loaded.Path {
		t.Errorf("loaded: got %q, want %q", got, loaded.Path)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := configRepairPath(config.Origin{}, false), filepath.Join(dir, "go-llm", "models.json"); got != want {
		t.Errorf("configless: got %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("HOME", "")
		const want = "go-llm/models.json in your user config directory"
		if got := configRepairPath(config.Origin{}, false); got != want {
			t.Errorf("UserConfigDir failure: got %q, want %q", got, want)
		}
	}
}

func TestShortHome(t *testing.T) {
	home := isolateConfigEnv(t)
	sep := string(filepath.Separator)
	if got := shortHome(home + sep + "a" + sep + "m.json"); got != "~/a/m.json" {
		t.Errorf("under home: got %q", got)
	}
	if got := shortHome(home + "x" + sep + "m.json"); got != home+"x"+sep+"m.json" {
		t.Errorf("sibling directory must not shorten: got %q", got)
	}
	if got := shortHome(home); got != "~" {
		t.Errorf("exact home: got %q, want ~", got)
	}
}

func TestAbsoluteConfigPathRootCwd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX join")
	}
	t.Chdir("/")
	if got := absoluteConfigPath("models.json"); got != "/models.json" {
		t.Fatalf("got %q, want /models.json", got)
	}
}
