package configproj

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/internal/opsview"
)

func strPtr(s string) *string { return &s }

func TestBuildActiveConfigRouteHealthAndCredentialProjection(t *testing.T) {
	const envSecret = "SUPER_SECRET_ENV_VALUE_937"
	const envSecretB = "SUPER_SECRET_ENV_VALUE_937_B"
	const literalSecret = "sk-literal-secret-value-937"

	rawCfg := `{
		"providers": {
			"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"},
			"ollama": {"base_url": "http://localhost:11434", "api_format": "ollama"},
			"cloud_env": {"base_url": "https://api.example.com", "api_format": "openai-compat", "api_key": "${TEST_CLOUD_KEY_937}"},
			"cloud_multi": {"base_url": "https://multi.example.com", "api_format": "openai-compat", "api_key": "${TEST_CLOUD_KEY_937}:${TEST_CLOUD_KEY_937_B}"},
			"cloud_lit": {"base_url": "https://lit.example.com", "api_format": "openai-compat", "api_key": "` + literalSecret + `"}
		},
		"models": {
			"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense", "fallbacks": ["backup"]},
			"backup": {"provider": "ollama", "name": "llama3:latest", "type": "dense"},
			"remote_chat": {"provider": "cloud_env", "name": "gpt-test", "type": "dense"}
		},
		"defaults": {
			"chat": "chat",
			"review": "backup",
			"remote_only": "remote_chat"
		}
	}`

	lookupEnv := func(name string) (string, bool) {
		switch name {
		case "TEST_CLOUD_KEY_937":
			return envSecret, true
		case "TEST_CLOUD_KEY_937_B":
			return envSecretB, true
		default:
			return "", false
		}
	}
	doc, err := config.ParseDocument([]byte(rawCfg), config.Origin{Source: config.OriginExplicit, Path: "/tmp/models.json"}, config.DocumentOptions{LookupEnv: lookupEnv})
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}

	// Ops observes "local" unreachable and "ollama" reachable (unloaded model — must NOT be falsely none-eligible!),
	// and "cloud_env" as not_observed (remote).
	opsSnap := opsview.Snapshot{
		Backends: []opsview.Backend{
			{
				ID:           "local",
				Endpoint:     strPtr("http://127.0.0.1:8080"),
				Hosting:      "local",
				Runtime:      opsview.Runtime{Kind: "llama-swap"},
				Reachability: opsview.Reachability{State: opsview.ReachUnreachable},
			},
			{
				ID:           "ollama",
				Endpoint:     strPtr("http://localhost:11434"),
				Hosting:      "local",
				Runtime:      opsview.Runtime{Kind: "ollama"},
				Reachability: opsview.Reachability{State: opsview.ReachOK},
			},
			{
				ID:           "cloud_env",
				Endpoint:     strPtr("https://api.example.com"),
				Hosting:      "remote",
				Reachability: opsview.Reachability{State: opsview.StateNotObserved},
			},
		},
	}

	snap := Build(context.Background(), Input{
		Doc:           doc,
		Ops:           opsSnap,
		StoreRoot:     t.TempDir(),
		CommandsDir:   t.TempDir(),
		ConsultPath:   filepath.Join(t.TempDir(), "absent-consultants.json"),
		ConsultAbsent: true,
		LookupEnv:     lookupEnv,
		Now:           func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) },
	})

	if !snap.Active.Ready {
		t.Fatal("expected Active.Ready = true")
	}

	// Verify 3-state provider auth projection.
	provByName := map[string]ProviderView{}
	for _, p := range snap.Active.Profile.Providers {
		provByName[p.Name] = p
	}
	if provByName["local"].AuthKind != AuthKindNone || provByName["local"].AuthLabel != "None (loopback)" {
		t.Fatalf("local auth = %+v, want none / None (loopback)", provByName["local"])
	}
	if provByName["cloud_env"].AuthKind != AuthKindEnvRef || len(provByName["cloud_env"].EnvRefs) != 1 || !provByName["cloud_env"].EnvRefs[0].EnvSet || provByName["cloud_env"].EnvRefs[0].Name != "TEST_CLOUD_KEY_937" {
		t.Fatalf("cloud_env auth = %+v, want env_ref TEST_CLOUD_KEY_937 set=true", provByName["cloud_env"])
	}
	if provByName["cloud_multi"].AuthKind != AuthKindEnvRef || len(provByName["cloud_multi"].EnvRefs) != 2 ||
		provByName["cloud_multi"].EnvRefs[0].Name != "TEST_CLOUD_KEY_937" || provByName["cloud_multi"].EnvRefs[1].Name != "TEST_CLOUD_KEY_937_B" {
		t.Fatalf("cloud_multi auth = %+v, want env_ref with two refs", provByName["cloud_multi"])
	}
	if provByName["cloud_lit"].AuthKind != AuthKindLiteralRedacted || provByName["cloud_lit"].AuthLabel != "Literal key (redacted)" {
		t.Fatalf("cloud_lit auth = %+v, want literal_redacted", provByName["cloud_lit"])
	}

	// Verify Go-computed offline route health overlay & honest config-only resolution.
	roleByUC := map[string]RoleRouteView{}
	for _, r := range snap.Active.Profile.Roles {
		roleByUC[r.UseCase] = r
	}
	if roleByUC["chat"].Health != RouteHealthFallbackAvailable {
		t.Fatalf("chat health = %q, want fallback_available", roleByUC["chat"].Health)
	}
	if roleByUC["review"].Health != RouteHealthPrimaryReachable {
		t.Fatalf("review health = %q, want primary_reachable", roleByUC["review"].Health)
	}
	if roleByUC["review"].ConfigResolutionState == "none-eligible" {
		t.Fatalf("unloaded Ollama model must never be falsely classified none-eligible")
	}
	if roleByUC["remote_only"].Health != RouteHealthRemoteGrantRequired {
		t.Fatalf("remote_only health = %q, want remote_grant_required", roleByUC["remote_only"].Health)
	}

	// Zero secret leakage across entire JSON + Markdown.
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{envSecret, envSecretB, literalSecret} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("configproj snapshot leaked secret %q", secret)
		}
	}
}

func TestProfilesInactiveUnsetEnvAndStoreUnsafeResilience(t *testing.T) {
	t.Run("inactive user profile with unset env var renders cleanly", func(t *testing.T) {
		root := t.TempDir()
		pdir := filepath.Join(root, "profiles")
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		profileJSON := `{
			"providers": {
				"remote": {"base_url": "https://api.example.com", "api_format": "openai-compat", "api_key": "${UNSET_CLOUD_TOKEN_937}"}
			},
			"models": {
				"chat": {"provider": "remote", "name": "m1", "type": "dense"}
			},
			"defaults": {
				"chat": "chat"
			}
		}`
		if err := os.WriteFile(filepath.Join(pdir, "cloud-draft.json"), []byte(profileJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		snap := Build(context.Background(), Input{
			StoreRoot:     root,
			CommandsDir:   t.TempDir(),
			ConsultAbsent: true,
			LookupEnv:     func(string) (string, bool) { return "", false },
		})

		var foundUser *ProfileView
		var foundCurated bool
		for i := range snap.Profiles.Profiles {
			p := &snap.Profiles.Profiles[i]
			if p.Provenance == ProvenanceCurated {
				foundCurated = true
			}
			if p.ID == "user/cloud-draft" {
				foundUser = p
			}
		}
		if !foundCurated {
			t.Fatal("expected curated profiles to be loaded")
		}
		if foundUser == nil {
			t.Fatalf("expected user/cloud-draft in catalog: %+v", snap.Profiles.Profiles)
		}
		if foundUser.LoadError != nil {
			t.Fatalf("unset env var broke inactive profile load: %+v", foundUser.LoadError)
		}
		if len(foundUser.Providers) != 1 || foundUser.Providers[0].AuthKind != AuthKindEnvRef || len(foundUser.Providers[0].EnvRefs) != 1 || foundUser.Providers[0].EnvRefs[0].EnvSet {
			t.Fatalf("expected env_ref with env_set=false, got %+v", foundUser.Providers)
		}
	})

	t.Run("loose profiles dir still serves curated profiles with store_unsafe diagnostic", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX mode check")
		}
		root := t.TempDir()
		pdir := filepath.Join(root, "profiles")
		if err := os.MkdirAll(pdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(pdir, 0o755); err != nil {
			t.Fatal(err)
		}

		snap := Build(context.Background(), Input{
			StoreRoot:     root,
			CommandsDir:   t.TempDir(),
			ConsultAbsent: true,
		})
		if snap.Profiles.StoreDiagnostic == nil || snap.Profiles.StoreDiagnostic.Code != "store_unsafe" {
			t.Fatalf("StoreDiagnostic = %+v, want store_unsafe", snap.Profiles.StoreDiagnostic)
		}
		curatedCount := 0
		for _, p := range snap.Profiles.Profiles {
			if p.Provenance == ProvenanceCurated {
				curatedCount++
			}
		}
		if curatedCount == 0 {
			t.Fatal("expected embedded curated profiles to survive CodeStoreUnsafe")
		}
	})
}

func TestRecipesRootedMetadataOnlyAndSymlinkRefusal(t *testing.T) {
	cmdDir := t.TempDir()
	const goalSecret = "SECRET_RECIPE_GOAL_TEMPLATE_937"
	const ctxSecret = "SECRET_RECIPE_CONTEXT_937"
	const defaultSecret = "SECRET_INPUT_DEFAULT_937"

	validRecipe := `{
		"version": 1,
		"name": "review-pr",
		"description": "Review a pull request",
		"read_only": true,
		"max_steps": 32,
		"inputs": [
			{"name": "target", "description": "Branch or ref", "default": "` + defaultSecret + `"},
			{"name": "focus", "description": "Focus area"}
		],
		"goal": "` + goalSecret + ` {{target}} {{focus}}",
		"context": "` + ctxSecret + `"
	}`
	if err := os.WriteFile(filepath.Join(cmdDir, "review-pr.recipe.json"), []byte(validRecipe), 0o600); err != nil {
		t.Fatal(err)
	}
	// Collision with built-in /status.
	collisionRecipe := `{"version":1,"name":"status","description":"Clashes","goal":"hi"}`
	if err := os.WriteFile(filepath.Join(cmdDir, "clash.recipe.json"), []byte(collisionRecipe), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink recipe must be rejected as not_regular.
	outside := filepath.Join(t.TempDir(), "outside.recipe.json")
	if err := os.WriteFile(outside, []byte(validRecipe), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cmdDir, "linked.recipe.json")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	snap := Build(context.Background(), Input{
		StoreRoot:     t.TempDir(),
		CommandsDir:   cmdDir,
		ConsultAbsent: true,
	})

	if snap.Recipes.State != RecipeStateOK {
		t.Fatalf("Recipes.State = %q, want ok", snap.Recipes.State)
	}
	if len(snap.Recipes.Recipes) != 1 || snap.Recipes.Recipes[0].Name != "review-pr" {
		t.Fatalf("Recipes = %+v, want [review-pr]", snap.Recipes.Recipes)
	}
	r0 := snap.Recipes.Recipes[0]
	if r0.Usage != "/review-pr [target] <focus>" {
		t.Fatalf("Usage = %q, want '/review-pr [target] <focus>'", r0.Usage)
	}
	if len(r0.Inputs) != 2 || r0.Inputs[0].Required || !r0.Inputs[1].Required {
		t.Fatalf("Inputs = %+v", r0.Inputs)
	}
	if !r0.ReadOnly || r0.MaxSteps != 32 {
		t.Fatalf("execution hints = {ReadOnly:%v MaxSteps:%d}, want {true 32}", r0.ReadOnly, r0.MaxSteps)
	}

	probByFile := map[string]RecipeProblemView{}
	for _, p := range snap.Recipes.Problems {
		probByFile[p.Filename] = p
	}
	if probByFile["clash.recipe.json"].Code != "collision" {
		t.Fatalf("clash problem = %+v, want collision", probByFile["clash.recipe.json"])
	}
	if probByFile["linked.recipe.json"].Code != "not_regular" {
		t.Fatalf("linked problem = %+v, want not_regular", probByFile["linked.recipe.json"])
	}

	raw, _ := json.Marshal(snap)
	for _, secret := range []string{goalSecret, ctxSecret, defaultSecret, cmdDir, outside} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("configproj snapshot leaked %q", secret)
		}
	}
}

func TestRecipesV2StripsCriteriaTextAndValidatesCriterionTemplates(t *testing.T) {
	cmdDir := t.TempDir()
	const criterionSecret = "SECRET_CRITERION_PROSE_853"

	v2Valid := `{
		"version": 2,
		"name": "implement-feature",
		"description": "Implement a scoped feature",
		"inputs": [{"name": "target", "description": "Package or file"}],
		"goal": "Implement {{inputs.target}}",
		"criteria": [
			{"id": "ac-1", "text": "` + criterionSecret + ` for {{inputs.target}}"}
		]
	}`
	if err := os.WriteFile(filepath.Join(cmdDir, "implement-feature.recipe.json"), []byte(v2Valid), 0o600); err != nil {
		t.Fatal(err)
	}
	v2BadTemplate := `{
		"version": 2,
		"name": "bad-criteria-template",
		"description": "Broken template inside criteria",
		"goal": "Do work",
		"criteria": [
			{"id": "ac-1", "text": "References {{inputs.undeclared}}"}
		]
	}`
	if err := os.WriteFile(filepath.Join(cmdDir, "bad-criteria-template.recipe.json"), []byte(v2BadTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	v1WithEmptyCriteria := `{
		"version": 1,
		"name": "v1-empty-criteria",
		"description": "V1 must reject criteria even when empty",
		"goal": "Do work",
		"criteria": []
	}`
	if err := os.WriteFile(filepath.Join(cmdDir, "v1-empty-criteria.recipe.json"), []byte(v1WithEmptyCriteria), 0o600); err != nil {
		t.Fatal(err)
	}

	snap := Build(context.Background(), Input{
		StoreRoot:     t.TempDir(),
		CommandsDir:   cmdDir,
		ConsultAbsent: true,
	})

	if snap.Recipes.State != RecipeStateOK {
		t.Fatalf("Recipes.State = %q, want ok", snap.Recipes.State)
	}
	if len(snap.Recipes.Recipes) != 1 || snap.Recipes.Recipes[0].Name != "implement-feature" {
		t.Fatalf("Recipes = %+v, want [implement-feature]", snap.Recipes.Recipes)
	}
	probByFile := map[string]RecipeProblemView{}
	for _, p := range snap.Recipes.Problems {
		probByFile[p.Filename] = p
	}
	if probByFile["bad-criteria-template.recipe.json"].Code != "invalid" {
		t.Fatalf("bad-criteria-template problem = %+v, want invalid", probByFile["bad-criteria-template.recipe.json"])
	}
	if probByFile["v1-empty-criteria.recipe.json"].Code != "invalid" {
		t.Fatalf("v1-empty-criteria problem = %+v, want invalid", probByFile["v1-empty-criteria.recipe.json"])
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), criterionSecret) || strings.Contains(snap.Display.MarkdownReport, criterionSecret) {
		t.Fatalf("configproj snapshot leaked criterion text %q", criterionSecret)
	}
}

func TestConsultStatusRedactsPathsAndDigests(t *testing.T) {
	t.Run("valid consultants withhold command path and sha256 digest", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		execPath := filepath.Join(dir, "secret-bin-claude-937")
		execBody := []byte("#!/bin/sh\necho ok\n")
		if err := os.WriteFile(execPath, execBody, 0o700); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(execBody)
		shaDigest := hex.EncodeToString(sum[:])
		consultPath := filepath.Join(dir, "consultants.json")
		cfgJSON := `{
			"version": 1,
			"consultants": [{
				"name": "claude-arch",
				"adapter": "claude",
				"command": ` + mustJSONStr(t, execPath) + `,
				"sha256": "` + shaDigest + `",
				"model": "opus",
				"trusted_process_egress": true
			}]
		}`
		if err := os.WriteFile(consultPath, []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}

		snap := Build(context.Background(), Input{
			StoreRoot:   t.TempDir(),
			CommandsDir: t.TempDir(),
			ConsultPath: consultPath,
		})
		if snap.Consult.Status != ConsultStatusOK || len(snap.Consult.Consultants) != 1 {
			t.Fatalf("Consult = %+v (diag=%+v), want ok with 1 consultant", snap.Consult, snap.Consult.Diagnostic)
		}
		c := snap.Consult.Consultants[0]
		if !c.SHA256Pinned || c.Transport != "exec" || c.Name != "claude-arch" {
			t.Fatalf("unexpected consultant projection: %+v", c)
		}
		raw, _ := json.Marshal(snap)
		for _, secret := range []string{execPath, shaDigest, consultPath} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("consult projection leaked %q", secret)
			}
		}
	})

	t.Run("unreadable consultants path redacted to consultants_unreadable", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "secret-missing-dir-937", "consultants.json")
		snap := Build(context.Background(), Input{
			StoreRoot:   t.TempDir(),
			CommandsDir: t.TempDir(),
			ConsultPath: missingPath,
		})
		if snap.Consult.Status != ConsultStatusError || snap.Consult.Diagnostic == nil || snap.Consult.Diagnostic.Rule != "consultants_unreadable" {
			t.Fatalf("Consult = %+v, want error with rule consultants_unreadable", snap.Consult)
		}
		raw, _ := json.Marshal(snap)
		if strings.Contains(string(raw), "secret-missing-dir-937") {
			t.Fatalf("consult error leaked path: %s", raw)
		}
	})
}

func mustJSONStr(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestActiveConfigReadOnlyDuplicateKeysSurfaced(t *testing.T) {
	dupJSON := `{
		"providers": {
			"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"},
			"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}
		},
		"models": {
			"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"}
		},
		"defaults": {"chat": "chat"}
	}`
	doc, err := config.ParseDocument([]byte(dupJSON), config.Origin{Source: config.OriginExplicit}, config.DocumentOptions{})
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	snap := Build(context.Background(), Input{
		Doc:           doc,
		StoreRoot:     t.TempDir(),
		CommandsDir:   t.TempDir(),
		ConsultAbsent: true,
	})
	if !snap.Active.ReadOnly || snap.Active.ReadOnlyDiagnostic == nil || snap.Active.ReadOnlyDiagnostic.Code != string(config.CodeDuplicateKeys) {
		t.Fatalf("Active ReadOnly = %v (%+v), want true with duplicate_keys", snap.Active.ReadOnly, snap.Active.ReadOnlyDiagnostic)
	}
}

func TestRouteHealthHonestyWithUnobservedFallbacksAndEndpointPathMatching(t *testing.T) {
	rawActive := `{
		"providers": {
			"swap": {"base_url": "http://127.0.0.1:8080/", "api_format": "openai-compat"},
			"direct": {"base_url": "http://127.0.0.1:8081", "api_format": "openai-compat"},
			"dead": {"base_url": "http://127.0.0.1:8082", "api_format": "openai-compat"},
			"cloud": {"base_url": "https://api.example.com", "api_format": "openai-compat"}
		},
		"models": {
			"m_swap": {"provider": "swap", "name": "gemma4:31b", "type": "dense", "fallbacks": ["m_direct"]},
			"m_direct": {"provider": "direct", "name": "gemma4:9b", "type": "dense"},
			"m_dead_only": {"provider": "swap", "name": "gemma4:31b", "type": "dense", "fallbacks": ["m_dead"]},
			"m_dead": {"provider": "dead", "name": "qwen3:8b", "type": "dense"},
			"m_local_before_cloud": {"provider": "swap", "name": "gemma4:31b", "type": "dense", "fallbacks": ["m_direct", "m_cloud"]},
			"m_cloud_before_local": {"provider": "swap", "name": "gemma4:31b", "type": "dense", "fallbacks": ["m_cloud", "m_direct"]},
			"m_cloud": {"provider": "cloud", "name": "gpt-test", "type": "dense"}
		},
		"defaults": {
			"unobserved_fb": "m_swap",
			"all_down": "m_dead_only",
			"local_then_cloud": "m_local_before_cloud",
			"cloud_then_local": "m_cloud_before_local"
		}
	}`
	doc, err := config.ParseDocument([]byte(rawActive), config.Origin{Source: config.OriginExplicit}, config.DocumentOptions{})
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}

	storeRoot := t.TempDir()
	pdir := filepath.Join(storeRoot, "profiles")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Inactive profile A uses root http://127.0.0.1:8081 -> matches active "direct".
	// Inactive profile B uses path-prefixed http://127.0.0.1:8081/v1 -> must NOT match active root backend.
	profRoot := `{
		"providers": {"direct": {"base_url": "http://127.0.0.1:8081", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "direct", "name": "gemma4:9b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`
	profPrefixed := `{
		"providers": {"direct": {"base_url": "http://127.0.0.1:8081/v1", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "direct", "name": "gemma4:9b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`
	if err := os.WriteFile(filepath.Join(pdir, "root-match.json"), []byte(profRoot), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, "prefixed-mismatch.json"), []byte(profPrefixed), 0o600); err != nil {
		t.Fatal(err)
	}

	opsSnap := opsview.Snapshot{
		Backends: []opsview.Backend{
			{ID: "swap", Endpoint: strPtr("http://127.0.0.1:8080"), Hosting: "local", Reachability: opsview.Reachability{State: opsview.ReachUnreachable}},
			{ID: "direct", Endpoint: strPtr("http://127.0.0.1:8081"), Hosting: "local", Reachability: opsview.Reachability{State: opsview.StateNotObserved}},
			{ID: "dead", Endpoint: strPtr("http://127.0.0.1:8082"), Hosting: "local", Reachability: opsview.Reachability{State: opsview.ReachUnreachable}},
			{ID: "cloud", Endpoint: strPtr("https://api.example.com"), Hosting: "remote", Reachability: opsview.Reachability{State: opsview.StateNotObserved}},
		},
	}
	// Create a second opsSnap where "direct" is ReachOK to test root vs path-prefixed tuple matching.
	opsDirectOK := opsview.Snapshot{
		Backends: []opsview.Backend{
			{ID: "direct", Endpoint: strPtr("http://127.0.0.1:8081"), Hosting: "local", Reachability: opsview.Reachability{State: opsview.ReachOK}},
		},
	}

	snap := Build(context.Background(), Input{
		Doc:           doc,
		Ops:           opsSnap,
		StoreRoot:     storeRoot,
		CommandsDir:   t.TempDir(),
		ConsultAbsent: true,
	})
	roleByUC := map[string]RoleRouteView{}
	for _, r := range snap.Active.Profile.Roles {
		roleByUC[r.UseCase] = r
	}
	if got := roleByUC["unobserved_fb"].Health; got != RouteHealthUnknown {
		t.Fatalf("unobserved_fb health = %q, want %q (never Blocked when fallback is not_observed)", got, RouteHealthUnknown)
	}
	if got := roleByUC["all_down"].Health; got != RouteHealthBlocked {
		t.Fatalf("all_down health = %q, want %q", got, RouteHealthBlocked)
	}
	if got := roleByUC["local_then_cloud"].Health; got != RouteHealthUnknown {
		t.Fatalf("local_then_cloud health = %q, want %q", got, RouteHealthUnknown)
	}
	if got := roleByUC["cloud_then_local"].Health; got != RouteHealthRemoteGrantRequired {
		t.Fatalf("cloud_then_local health = %q, want %q", got, RouteHealthRemoteGrantRequired)
	}

	snapTuple := Build(context.Background(), Input{
		Doc:           doc,
		Ops:           opsDirectOK,
		StoreRoot:     storeRoot,
		CommandsDir:   t.TempDir(),
		ConsultAbsent: true,
	})
	profByID := map[string]ProfileView{}
	for _, p := range snapTuple.Profiles.Profiles {
		profByID[p.ID] = p
	}
	if !profByID["user/root-match"].Providers[0].OpsMatched || profByID["user/root-match"].Providers[0].OpsState != opsview.ReachOK {
		t.Fatalf("user/root-match provider = %+v, want OpsMatched=true state=ok", profByID["user/root-match"].Providers[0])
	}
	if profByID["user/prefixed-mismatch"].Providers[0].OpsMatched || profByID["user/prefixed-mismatch"].Providers[0].OpsState != "unknown" {
		t.Fatalf("path-prefixed inactive profile falsely matched root active backend: %+v", profByID["user/prefixed-mismatch"].Providers[0])
	}
}

func TestReportEscapesModelAndUseCase(t *testing.T) {
	raw := `{"providers":{"local":{"base_url":"http://localhost:8081"}},"models":{"chat":{"provider":"local","name":"model` + "\x60" + `v2","type":"dense"}},"defaults":{"primary\nbackup":"chat"}}`
	doc, err := config.ParseDocument([]byte(raw), config.Origin{Source: config.OriginExplicit}, config.DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	snap := Build(t.Context(), Input{Doc: doc, StoreRoot: store, CommandsDir: store, ConsultAbsent: true, Ops: opsview.Snapshot{
		Backends: []opsview.Backend{{ID: "local", Reachability: opsview.Reachability{State: opsview.ReachUnreachable}}},
	}})
	report := snap.Display.MarkdownReport
	if strings.Contains(report, "primary\nbackup") {
		t.Error("valid use-case name splits the shared finding across lines")
	}
	if !strings.Contains(report, "\x60\x60local/model\x60v2\x60\x60") {
		t.Error("literal backtick in valid model ID ends code span early")
	}
}

func TestProfileRedactsModelPaths(t *testing.T) {
	const path = "/Users/synthetic-user/workspace/models/example.gguf"
	store := t.TempDir()
	raw := `{"providers":{"local":{"base_url":"http://localhost:8081","api_format":"openai-compat"}},"models":{"chat":{"provider":"local","name":"` + path + `","type":"dense"}},"defaults":{"chat":"chat"}}`
	doc, err := config.ParseDocument([]byte(raw), config.Origin{Source: config.OriginExplicit}, config.DocumentOptions{})
	if err != nil {
		t.Fatal(err)
	}
	result := Build(t.Context(), Input{Doc: doc, StoreRoot: store, CommandsDir: store, ConsultAbsent: true})
	body, err := json.Marshal(result.Active.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), path) {
		t.Error("absolute model file path reached active profile JSON")
	}
	if strings.Contains(result.Display.MarkdownReport, path) {
		t.Error("absolute model file path reached Profiles Share report")
	}
}

func TestProfileCatalogProjectsActiveProfileIDAndDiagnostic(t *testing.T) {
	ctx := context.Background()

	t.Run("valid active profile", func(t *testing.T) {
		storeRoot := t.TempDir()
		pdir := filepath.Join(storeRoot, "profiles")
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, ".active.json"), []byte(`{"version":1,"active_profile":"curated/local"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		snap := Build(ctx, Input{StoreRoot: storeRoot, CommandsDir: t.TempDir(), ConsultAbsent: true})
		if snap.Profiles.ActiveProfileID != "curated/local" {
			t.Fatalf("ActiveProfileID = %q, want curated/local", snap.Profiles.ActiveProfileID)
		}
		if snap.Profiles.ActiveProfileDiagnostic != nil {
			t.Fatalf("unexpected ActiveProfileDiagnostic: %+v", snap.Profiles.ActiveProfileDiagnostic)
		}
		if !strings.Contains(snap.Display.MarkdownReport, "active default: `curated/local`") {
			t.Fatalf("report missing active default:\n%s", snap.Display.MarkdownReport)
		}
	})

	t.Run("corrupt active pointer surfaces bounded diagnostic", func(t *testing.T) {
		storeRoot := t.TempDir()
		pdir := filepath.Join(storeRoot, "profiles")
		if err := os.MkdirAll(pdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, ".active.json"), []byte(`{corrupt`), 0o600); err != nil {
			t.Fatal(err)
		}
		snap := Build(ctx, Input{StoreRoot: storeRoot, CommandsDir: t.TempDir(), ConsultAbsent: true})
		if snap.Profiles.ActiveProfileID != "" {
			t.Fatalf("ActiveProfileID = %q, want empty", snap.Profiles.ActiveProfileID)
		}
		if snap.Profiles.ActiveProfileDiagnostic == nil || snap.Profiles.ActiveProfileDiagnostic.Code != "config_invalid" {
			t.Fatalf("ActiveProfileDiagnostic = %+v, want config_invalid", snap.Profiles.ActiveProfileDiagnostic)
		}
		raw, _ := json.Marshal(snap)
		if strings.Contains(string(raw), storeRoot) {
			t.Fatal("snapshot leaked storeRoot path")
		}
	})
}

func TestProjectAuthCredentialStore(t *testing.T) {
	kind, label, refs := projectAuth(configview.ProviderSummary{
		Name:      "hosted",
		HasKey:    true,
		KeySource: configview.KeySourceCredentialStore,
	}, false, func(string) (string, bool) { return "", false })
	if kind != AuthKindCredentialStore || label != "OS credential store" || refs != nil {
		t.Fatalf("projectAuth(credential_store) = (%q, %q, %v), want (%q, %q, nil)",
			kind, label, refs, AuthKindCredentialStore, "OS credential store")
	}
}
