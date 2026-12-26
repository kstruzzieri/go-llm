package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
)

func withIsolatedProfileStore(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	orig := defaultProfileStoreWithOptions
	defaultProfileStoreWithOptions = func(opts config.DocumentOptions) (*profiles.Store, error) {
		return profiles.NewStoreWithOptions(root, opts), nil
	}
	t.Cleanup(func() { defaultProfileStoreWithOptions = orig })
	return root
}

func writeUserProfileFile(t *testing.T, storeRoot, slug, body string) {
	t.Helper()
	pdir := filepath.Join(storeRoot, "profiles")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pdir, slug+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestValidateFlagsUseFlag(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{"empty -use", []string{"-use", ""}, "-use requires a Model Profile ID"},
		{"mutually exclusive with -config", []string{"-use", "curated/local", "-config", "models.json"}, "mutually exclusive"},
		{"invalid profile id", []string{"-use", "user/../evil"}, "valid Model Profile ID"},
		{"bare profile id rejected", []string{"-use", "local"}, "valid Model Profile ID"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parseFlags(tc.args)
			if err != nil {
				t.Fatalf("parseFlags(%v): %v", tc.args, err)
			}
			err = validateFlags(f)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("validateFlags(%v) = %v, want substring %q", tc.args, err, tc.wantSub)
			}
		})
	}

	// Valid -use parses and validates cleanly and tracks explicit override flags.
	f, err := parseFlags([]string{"-use", "curated/local", "-dispatch=false", "-delegate=false", "-max-steps", "12"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatalf("validateFlags: %v", err)
	}
	if !f.useProfileSet || f.useProfile != "curated/local" || !f.dispatchSet || f.dispatch || !f.delegateSet || f.delegate || !f.maxStepsSet || f.maxSteps != 12 {
		t.Fatalf("unexpected parsed flags: %+v", f)
	}
}

func TestRunUseSubcommand(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := context.Background()

	// Seed a cloud profile with an unset ${ENV} key ref to verify golem use
	// validates syntax without requiring live secrets in the shell.
	cloudProfile := `{
		"providers": {"cloud": {"base_url": "https://api.example.com", "api_format": "openai-compat", "api_key": "${USE_TEST_UNSET_KEY}"}},
		"models": {"agent": {"name": "claude", "provider": "cloud", "type": "dense"}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "cloud", cloudProfile)

	var out, errOut bytes.Buffer
	if err := runUse(ctx, nil, &out, &errOut); err != nil {
		t.Fatalf("runUse list: %v", err)
	}
	if !strings.Contains(out.String(), "active profile: none") || !strings.Contains(out.String(), "curated/local") || !strings.Contains(out.String(), "user/cloud") {
		t.Fatalf("unexpected list output:\n%s", out.String())
	}

	// Set active to user/cloud.
	out.Reset()
	if err := runUse(ctx, []string{"user/cloud"}, &out, &errOut); err != nil {
		t.Fatalf("runUse user/cloud: %v", err)
	}
	if !strings.Contains(out.String(), "active profile: user/cloud") {
		t.Fatalf("unexpected set output: %q", out.String())
	}

	// List shows active marker.
	out.Reset()
	if err := runUse(ctx, nil, &out, &errOut); err != nil {
		t.Fatalf("runUse list after set: %v", err)
	}
	if !strings.Contains(out.String(), "active profile: user/cloud") || !strings.Contains(out.String(), "user/cloud [default]") {
		t.Fatalf("list after set missing default marker:\n%s", out.String())
	}

	// Invalid profile JSON is rejected before persisting.
	writeUserProfileFile(t, storeRoot, "broken", `{not json`)
	if err := runUse(ctx, []string{"user/broken"}, &out, &errOut); err == nil {
		t.Fatal("expected error for broken profile")
	}
	// Active remains user/cloud.
	active, err := profiles.NewStore(storeRoot).Active(ctx)
	if err != nil || active != "user/cloud" {
		t.Fatalf("active after rejected broken set = (%q, %v), want user/cloud", active, err)
	}

	// Clear active profile.
	out.Reset()
	if err := runUse(ctx, []string{"--clear"}, &out, &errOut); err != nil {
		t.Fatalf("runUse --clear: %v", err)
	}
	if !strings.Contains(out.String(), "active profile: cleared") {
		t.Fatalf("unexpected clear output: %q", out.String())
	}
	active, err = profiles.NewStore(storeRoot).Active(ctx)
	if err != nil || active != "" {
		t.Fatalf("active after clear = (%q, %v), want empty", active, err)
	}

	// Usage error when combining --clear and positional ID.
	if err := runUse(ctx, []string{"--clear", "curated/local"}, &out, &errOut); err == nil {
		t.Fatal("expected usage error for --clear + id")
	}
}

func TestLoadStartupConfigPrecedence(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := context.Background()

	// Isolate working directory with a ./models.json and fake HOME with no user models.json.
	wd := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GO_LLM_CONFIG", "")
	_ = os.Unsetenv("GO_LLM_CONFIG")

	wdConfig := `{"providers":{"wd":{"base_url":"http://127.0.0.1:9001"}},"models":{"agent":{"name":"wd-model","provider":"wd","type":"dense"}},"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(filepath.Join(wd, "models.json"), []byte(wdConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	envConfigPath := filepath.Join(t.TempDir(), "env-models.json")
	envConfig := `{"providers":{"envp":{"base_url":"http://127.0.0.1:9002"}},"models":{"agent":{"name":"env-model","provider":"envp","type":"dense"}},"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(envConfigPath, []byte(envConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	explicitConfigPath := filepath.Join(t.TempDir(), "explicit-models.json")
	explicitConfig := `{"providers":{"exp":{"base_url":"http://127.0.0.1:9003"}},"models":{"agent":{"name":"exp-model","provider":"exp","type":"dense"}},"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(explicitConfigPath, []byte(explicitConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	profileBody := `{"providers":{"prof":{"base_url":"http://127.0.0.1:9004"}},"models":{"agent":{"name":"prof-model","provider":"prof","type":"dense"}},"defaults":{"agent":"agent"}}`
	writeUserProfileFile(t, storeRoot, "mine", profileBody)
	if err := profiles.NewStore(storeRoot).SetActive(ctx, "user/mine"); err != nil {
		t.Fatal(err)
	}

	// 1. Interactive TTY: saved active profile beats ./models.json.
	cfg, origin, id, err := loadStartupConfig(ctx, flags{}, true)
	if err != nil {
		t.Fatalf("TTY active profile load: %v", err)
	}
	if id != "user/mine" || origin.Source != config.OriginProfile || cfg.Models["agent"].Name != "prof-model" {
		t.Fatalf("TTY active profile got (%q, %v, %q), want user/mine/prof-model", id, origin.Source, cfg.Models["agent"].Name)
	}

	// 2. Non-TTY (headless / piped): ignores .active.json and uses ./models.json.
	cfg, origin, id, err = loadStartupConfig(ctx, flags{}, false)
	if err != nil {
		t.Fatalf("non-TTY load: %v", err)
	}
	if id != "" || origin.Source != config.OriginWorkingDir || cfg.Models["agent"].Name != "wd-model" {
		t.Fatalf("non-TTY got (%q, %v, %q), want working-dir/wd-model", id, origin.Source, cfg.Models["agent"].Name)
	}

	// 3. GO_LLM_CONFIG beats saved active profile even in interactive TTY.
	t.Setenv("GO_LLM_CONFIG", envConfigPath)
	cfg, origin, id, err = loadStartupConfig(ctx, flags{}, true)
	if err != nil {
		t.Fatalf("GO_LLM_CONFIG load: %v", err)
	}
	if id != "" || origin.Source != config.OriginEnvOverride || cfg.Models["agent"].Name != "env-model" {
		t.Fatalf("GO_LLM_CONFIG got (%q, %v, %q), want env-override/env-model", id, origin.Source, cfg.Models["agent"].Name)
	}

	// 4. Explicit -config beats GO_LLM_CONFIG and saved active profile.
	cfg, origin, id, err = loadStartupConfig(ctx, flags{configPath: explicitConfigPath}, true)
	if err != nil {
		t.Fatalf("-config load: %v", err)
	}
	if id != "" || origin.Source != config.OriginExplicit || cfg.Models["agent"].Name != "exp-model" {
		t.Fatalf("-config got (%q, %v, %q), want explicit/exp-model", id, origin.Source, cfg.Models["agent"].Name)
	}

	// 5. Explicit -use beats GO_LLM_CONFIG and bypasses a broken .active.json pointer.
	if err := os.WriteFile(filepath.Join(storeRoot, "profiles", ".active.json"), []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, origin, id, err = loadStartupConfig(ctx, flags{useProfile: "curated/local", useProfileSet: true}, true)
	if err != nil {
		t.Fatalf("-use bypass broken pointer: %v", err)
	}
	if cfg == nil || id != "curated/local" || origin.Source != config.OriginProfile {
		t.Fatalf("-use got (%v, %q, %v), want curated/local/profile", cfg != nil, id, origin.Source)
	}

	// 6. Interactive TTY without -use/-config/GO_LLM_CONFIG fails closed on corrupt .active.json.
	_ = os.Unsetenv("GO_LLM_CONFIG")
	if _, _, _, err := loadStartupConfig(ctx, flags{}, true); err == nil {
		t.Fatal("expected fail-closed error on corrupt .active.json")
	}

	// 7. Interactive TTY fails closed when .active.json points at a missing user profile.
	if err := os.WriteFile(filepath.Join(storeRoot, "profiles", ".active.json"), []byte(`{"version":1,"active_profile":"user/deleted"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadStartupConfig(ctx, flags{}, true); err == nil {
		t.Fatal("expected fail-closed error on missing active profile")
	}
}

func TestApplyGolemDefaultsAuthorityAndOverrides(t *testing.T) {
	cfg := &config.Config{
		Golem: &config.GolemDefaults{
			Dispatch:     provider.Ptr(true),
			DispatchRole: "fast",
			Delegate:     provider.Ptr(true),
			DelegateRole: "coding",
			MaxSteps:     provider.Ptr(28),
		},
	}

	t.Run("trusted host applies all advisory defaults", func(t *testing.T) {
		got, notices := applyGolemDefaults(flags{delegateRole: "coding"}, cfg, golemruntime.ProfileTrusted, agenttools.SandboxConfig{})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if !got.dispatch || got.dispatchRole != "fast" || !got.delegate || got.delegateRole != "coding" || got.maxSteps != 28 {
			t.Fatalf("merged flags = %+v", got)
		}
	})

	t.Run("explicit CLI flags override profile defaults", func(t *testing.T) {
		in := flags{
			dispatch:        false,
			dispatchSet:     true,
			delegate:        true,
			delegateSet:     true,
			delegateRole:    "custom",
			delegateRoleSet: true,
			maxSteps:        10,
			maxStepsSet:     true,
		}
		got, notices := applyGolemDefaults(in, cfg, golemruntime.ProfileTrusted, agenttools.SandboxConfig{})
		if len(notices) != 0 {
			t.Fatalf("unexpected notices: %+v", notices)
		}
		if got.dispatch || !got.delegate || got.delegateRole != "custom" || got.maxSteps != 10 {
			t.Fatalf("CLI override failed: %+v", got)
		}
	})

	t.Run("inspect runtime profile suppresses routing defaults with notices", func(t *testing.T) {
		got, notices := applyGolemDefaults(flags{}, cfg, golemruntime.ProfileInspect, agenttools.SandboxConfig{})
		if got.dispatch || got.delegate {
			t.Fatalf("inspect widened: dispatch=%v delegate=%v", got.dispatch, got.delegate)
		}
		if got.maxSteps != 28 {
			t.Fatalf("maxSteps = %d, want 28", got.maxSteps)
		}
		if len(notices) != 2 {
			t.Fatalf("got %d notices, want 2: %+v", len(notices), notices)
		}
	})

	t.Run("native sandbox suppresses dispatch and delegate with notices", func(t *testing.T) {
		got, notices := applyGolemDefaults(flags{}, cfg, golemruntime.ProfileTrusted, agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt})
		if got.dispatch || got.delegate {
			t.Fatalf("sandbox widened: dispatch=%v delegate=%v", got.dispatch, got.delegate)
		}
		if len(notices) != 2 {
			t.Fatalf("got %d notices, want 2", len(notices))
		}
	})

	t.Run("agentflow mode suppresses dispatch and delegate with notices", func(t *testing.T) {
		got, notices := applyGolemDefaults(flags{goalSet: true}, cfg, golemruntime.ProfileTrusted, agenttools.SandboxConfig{})
		if got.dispatch || got.delegate {
			t.Fatalf("agentflow widened: dispatch=%v delegate=%v", got.dispatch, got.delegate)
		}
		if len(notices) != 2 {
			t.Fatalf("got %d notices, want 2", len(notices))
		}
	})
}

func TestProfileDisambiguationCommand(t *testing.T) {
	sess := newTestSession(t, &scriptCaller{}, t.TempDir())
	var out strings.Builder
	forced, exit := dispatchSlash(context.Background(), &out, sess, "/profile")
	if forced != "" || exit {
		t.Fatalf("dispatchSlash(/profile) = (%q, %v), want empty/false", forced, exit)
	}
	got := out.String()
	for _, want := range []string{"/use", "-runtime-profile inspect", "-runtime-profile trusted", "/mode"} {
		if !strings.Contains(got, want) {
			t.Fatalf("unexpected /profile disambiguation output (missing %q):\n%s", want, got)
		}
	}
}

func newFakeOpenAICompatServer(t *testing.T, modelID, reply string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": modelID, "object": "model"}},
			})
		case "/v1/chat/completions":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if stream, _ := req["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				chunk, _ := json.Marshal(map[string]any{
					"id":      "chatcmpl-test",
					"object":  "chat.completion.chunk",
					"model":   modelID,
					"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
				})
				_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-test",
				"object":  "chat.completion",
				"model":   modelID,
				"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestREPLUseSwitchesProfilePreservesSessionAndSupportsSameProviderKeyDifferentURL(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := context.Background()

	srvA := newFakeOpenAICompatServer(t, "model-a", "reply-from-a")
	srvB := newFakeOpenAICompatServer(t, "model-b", "reply-from-b")

	// Both profiles deliberately share provider key "local" with DIFFERENT URLs
	// and different ${ENV} API keys to verify fresh DestinationGate + union SecretMatcher.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TEST_USE_KEY_A", "syn-secret-alpha-0001")
	t.Setenv("TEST_USE_KEY_B", "syn-secret-beta-0002")

	profA := `{
		"providers": {"local": {"base_url": "` + srvA.URL + `", "api_format": "openai-compat", "api_key": "${TEST_USE_KEY_A}"}},
		"models": {"agent": {"name": "model-a", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"dispatch": true, "max_steps": 18}
	}`
	profB := `{
		"providers": {"local": {"base_url": "` + srvB.URL + `", "api_format": "openai-compat", "api_key": "${TEST_USE_KEY_B}"}},
		"models": {
			"agent": {"name": "model-b", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]},
			"coding": {"name": "model-b", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}
		},
		"defaults": {"agent": "agent"},
		"golem": {"dispatch": false, "delegate": true, "delegate_role": "coding", "max_steps": 25}
	}`
	writeUserProfileFile(t, storeRoot, "alpha", profA)
	writeUserProfileFile(t, storeRoot, "beta", profB)

	wsRoot := t.TempDir()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	}()

	script := strings.Join([]string{
		"/use",
		"hello alpha",
		"/use user/beta",
		"/use",
		"hello beta",
		"/use --default user/beta",
		"/use user/nonexistent",
		"/status",
		"/exit",
	}, "\n") + "\n"
	go func() {
		_, _ = stdinW.WriteString(script)
		_ = stdinW.Close()
	}()

	var observedSess *replSession
	err = run(
		[]string{"-root", wsRoot, "-profile", "trusted", "-use", "user/alpha", "-no-rag", "-no-auto-index", "-no-memory", "-no-git-context", "-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe", "-interceptors"},
		stdinR, stdoutF, stderrF,
		runHooks{
			afterSessionReady: func(s *replSession) error {
				observedSess = s
				return nil
			},
		},
	)
	if err != nil {
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run failed: %v\nstderr:\n%s", err, string(stderrBytes))
	}

	// Each profile's turns were recorded under its own endpoint (#741): the
	// startup caller wrote alpha's, the caller /use built wrote beta's.
	requireObservedRun(t, "the turn on the startup profile", wsRoot, srvA.URL, "model-a")
	requireObservedRun(t, "the turn after /use", wsRoot, srvB.URL, "model-b")

	stdoutBytes, err := os.ReadFile(stdoutF.Name())
	if err != nil {
		t.Fatal(err)
	}
	out := string(stdoutBytes)

	for _, want := range []string{
		"session profile: user/alpha",
		"reply-from-a",
		"profile: user/beta",
		"session profile: user/beta\nsaved default: none",
		"reply-from-b",
		"saved default profile: user/beta",
		"profile unchanged:",
		"model profile: user/beta",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("REPL output missing %q.\nfull output:\n%s", want, out)
		}
	}

	// Verify .active.json persisted user/beta from /use --default, and failed
	// /use user/nonexistent left session and default untouched.
	gotActive, err := profiles.NewStore(storeRoot).Active(ctx)
	if err != nil || gotActive != "user/beta" {
		t.Fatalf("persisted active profile = (%q, %v), want user/beta", gotActive, err)
	}

	// Verify union secret matcher retained BOTH alpha's and beta's credentials,
	// maxSteps updated from beta's GolemDefaults, and Runtime Profile stayed Trusted.
	if observedSess == nil {
		t.Fatal("afterSessionReady did not run")
	}
	if observedSess.profile != golemruntime.ProfileTrusted {
		t.Fatalf("runtime profile changed: %v", observedSess.profile)
	}
	if observedSess.maxSteps != 25 {
		t.Fatalf("sess.maxSteps = %d, want 25 after switching to user/beta", observedSess.maxSteps)
	}
	if observedSess.secretMatcher == nil || !observedSess.secretMatcher("syn-secret-alpha-0001") || !observedSess.secretMatcher("syn-secret-beta-0002") {
		t.Fatal("union secretMatcher did not retain both prior and new profile credentials")
	}
	// Verify dispatch was swapped out and delegate_code was mounted for user/beta.
	hasDispatch, hasDelegate := false, false
	for _, tool := range observedSess.tools {
		switch tool.Spec().Name {
		case agenttools.DispatchToolName:
			hasDispatch = true
		case "delegate_code":
			hasDelegate = true
		}
	}
	if hasDispatch || !hasDelegate {
		t.Fatalf("tools after switch to beta: hasDispatch=%v hasDelegate=%v, want false/true", hasDispatch, hasDelegate)
	}
	// Verify conversation history preserved turns across /use (both turns in same session).
	if observedSess.session == nil {
		t.Fatal("expected persistent session")
	}
	dbPath, err := sessionDBPathForWorkspace(os.Getenv, wsRoot)
	if err != nil {
		t.Fatalf("sessionDBPathForWorkspace: %v", err)
	}
	reopened, _, err := openSession(ctx, dbPath, observedSess.session.id)
	if err != nil {
		t.Fatalf("reopen session db: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	conv, err := reopened.store.Load(ctx, observedSess.session.id)
	if err != nil {
		t.Fatalf("load session after run: %v", err)
	}
	if len(conv.Messages) < 4 {
		t.Fatalf("conversation lost history across /use: got %d messages, want >= 4", len(conv.Messages))
	}
}

func TestGrantsClearRevokesActiveAndSessionRemoteGrants(t *testing.T) {
	sess := newTestSession(t, &scriptCaller{}, t.TempDir())
	makeAdmitted := func(rawURL string, id remoteGrantIdentity) *destinationAdmission {
		d, err := provider.NewDestination("remote", rawURL)
		if err != nil {
			t.Fatal(err)
		}
		edge := provider.DestinationEdge{Purpose: "agent", Destination: d}
		gate := provider.NewDestinationGate()
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             gate,
			Edges:            []provider.DestinationEdge{edge},
			AllowFlags:       []string{"remote/" + rawURL},
			RemoteIdentities: map[string]remoteGrantIdentity{"remote": id},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		return adm
	}
	idOld := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "OLD_KEY"}
	idNew := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "NEW_KEY"}
	prior := makeAdmitted("https://api-old.example.com", idOld)
	current := makeAdmitted("https://api-new.example.com", idNew)
	sess.recordRemoteGrants(prior)
	prior.revoke()
	sess.destAdmission = current

	if got := sess.activeRemoteGrantKeys(); len(got) != 2 {
		t.Fatalf("activeRemoteGrantKeys before clear = %d, want 2", len(got))
	}

	var out strings.Builder
	dispatchSlash(context.Background(), &out, sess, "/grants clear")
	if !strings.Contains(out.String(), "destination grants revoked") {
		t.Fatalf("unexpected /grants clear output: %q", out.String())
	}
	if got := sess.activeRemoteGrantKeys(); len(got) != 0 {
		t.Fatalf("activeRemoteGrantKeys after clear = %d, want 0", len(got))
	}
}

func TestMatchedSeedRemotesEnforcesCredentialAndProtocolIdentity(t *testing.T) {
	t.Setenv("SEED_TEST_KEY_A", "syn-seed-key-a-0001")
	t.Setenv("SEED_TEST_KEY_B", "syn-seed-key-b-0002")

	parseCfg := func(body string) *config.Config {
		t.Helper()
		doc, err := config.NewDocumentFromBytes([]byte(body), config.Origin{Source: config.OriginProfile, Path: "embedded:test"})
		if err != nil {
			t.Fatalf("NewDocumentFromBytes: %v", err)
		}
		return doc.Config()
	}

	remoteURL := "https://api.example.com"
	dest, err := provider.NewDestination("cloud", remoteURL)
	if err != nil {
		t.Fatal(err)
	}
	edges := []provider.DestinationEdge{{Purpose: "agent", Destination: dest}}

	cfgA := parseCfg(`{
		"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat", "api_key": "${SEED_TEST_KEY_A}"}},
		"models": {"agent": {"name": "m1", "provider": "cloud", "type": "dense"}},
		"defaults": {"agent": "agent"}
	}`)
	gate := provider.NewDestinationGate()
	admA, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:             gate,
		Edges:            edges,
		AllowFlags:       []string{"cloud/" + remoteURL},
		RemoteIdentities: remoteGrantIdentities(cfgA),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := admA.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess := newTestSession(t, &scriptCaller{}, t.TempDir())
	sess.destAdmission = admA

	cases := []struct {
		name     string
		cfgJSON  string
		wantSeed bool
	}{
		{
			name: "exact destination + format + env_ref matches",
			cfgJSON: `{
				"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat", "api_key": "${SEED_TEST_KEY_A}"}},
				"models": {"agent": {"name": "m2", "provider": "cloud", "type": "dense"}},
				"defaults": {"agent": "agent"}
			}`,
			wantSeed: true,
		},
		{
			name: "different env_ref key refuses reuse",
			cfgJSON: `{
				"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat", "api_key": "${SEED_TEST_KEY_B}"}},
				"models": {"agent": {"name": "m2", "provider": "cloud", "type": "dense"}},
				"defaults": {"agent": "agent"}
			}`,
			wantSeed: false,
		},
		{
			name: "keyless to env_ref mismatch refuses reuse",
			cfgJSON: `{
				"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat"}},
				"models": {"agent": {"name": "m2", "provider": "cloud", "type": "dense"}},
				"defaults": {"agent": "agent"}
			}`,
			wantSeed: false,
		},
		{
			name: "different api_format refuses reuse",
			cfgJSON: `{
				"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "ollama", "api_key": "${SEED_TEST_KEY_A}"}},
				"models": {"agent": {"name": "m2", "provider": "cloud", "type": "dense"}},
				"defaults": {"agent": "agent"}
			}`,
			wantSeed: false,
		},
		{
			name: "literal api_key never seeded",
			cfgJSON: `{
				"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat", "api_key": "syn-literal-key-0001"}},
				"models": {"agent": {"name": "m2", "provider": "cloud", "type": "dense"}},
				"defaults": {"agent": "agent"}
			}`,
			wantSeed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candCfg := parseCfg(tc.cfgJSON)
			got := sess.matchedSeedRemotes(edges, remoteGrantIdentities(candCfg))
			if (len(got) > 0) != tc.wantSeed {
				t.Fatalf("matchedSeedRemotes = %v, wantSeed=%v", got, tc.wantSeed)
			}
		})
	}

	// Literal-key source admission also produces no reusable session remote grants.
	literalCfg := parseCfg(`{
		"providers": {"cloud": {"base_url": "` + remoteURL + `", "api_format": "openai-compat", "api_key": "syn-literal-key-0001"}},
		"models": {"agent": {"name": "m1", "provider": "cloud", "type": "dense"}},
		"defaults": {"agent": "agent"}
	}`)
	litGate := provider.NewDestinationGate()
	litAdm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:             litGate,
		Edges:            edges,
		AllowFlags:       []string{"cloud/" + remoteURL},
		RemoteIdentities: remoteGrantIdentities(literalCfg),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := litAdm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := litAdm.activeGrantedRemoteKeys(); len(got) != 0 {
		t.Fatalf("literal-key admission produced reusable keys: %+v", got)
	}
}

func TestEnsureNarrowsSeedGrantedToManifest(t *testing.T) {
	remoteDest, err := provider.NewDestination("cloud", "https://api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	localDest, err := provider.NewDestination("local", "http://127.0.0.1:11434")
	if err != nil {
		t.Fatal(err)
	}
	gate := provider.NewDestinationGate()
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:        gate,
		Edges:       []provider.DestinationEdge{{Purpose: "agent", Destination: localDest}},
		SeedGranted: []provider.Destination{remoteDest},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatalf("ensure local manifest: %v", err)
	}
	if adm.grantedPolicy().Permits(remoteDest) {
		t.Fatal("ensure leaked unrelated SeedGranted remote into grantedPolicy")
	}
	// A later /model set extending with remoteDest must still require consent
	// (fail closed noninteractively).
	if _, err := adm.extend(context.Background(), []provider.DestinationEdge{{Purpose: "agent", Destination: remoteDest}}); err == nil {
		t.Fatal("extend unexpectedly auto-admitted unrelated remoteDest")
	}
}

func TestREPLUseRetargetsSummarizerAndRevokesPriorGate(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	var hitsA, hitsB atomic.Int32
	makeCountingServer := func(modelID, reply string, counter *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"object": "list",
					"data":   []map[string]any{{"id": modelID, "object": "model"}},
				})
			case "/v1/chat/completions":
				counter.Add(1)
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				if stream, _ := req["stream"].(bool); stream {
					w.Header().Set("Content-Type", "text/event-stream")
					chunk, _ := json.Marshal(map[string]any{
						"id":      "chatcmpl-test",
						"object":  "chat.completion.chunk",
						"model":   modelID,
						"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
						"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
					})
					_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":      "chatcmpl-test",
					"object":  "chat.completion",
					"model":   modelID,
					"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": reply}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	srvA := makeCountingServer("model-a", "reply-from-a", &hitsA)
	srvB := makeCountingServer("model-b", "summary-from-b", &hitsB)

	profA := `{
		"providers": {"local": {"base_url": "` + srvA.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "model-a", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent", "summarize": "agent"}
	}`
	profB := `{
		"providers": {"local": {"base_url": "` + srvB.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "model-b", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent", "summarize": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "alpha", profA)
	writeUserProfileFile(t, storeRoot, "beta", profB)

	wsRoot := t.TempDir()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	}()

	// Create 5 exchanges (> retention floor of 4 exchanges) so /compact folds
	// older messages through the active summarizer, including after /grants clear.
	script := strings.Join([]string{
		"turn one",
		"turn two",
		"turn three",
		"turn four",
		"/use user/beta",
		"turn five",
		"/grants clear",
		"/compact",
		"/exit",
	}, "\n") + "\n"
	go func() {
		_, _ = stdinW.WriteString(script)
		_ = stdinW.Close()
	}()

	var startupAdm *destinationAdmission
	err = run(
		[]string{"-root", wsRoot, "-profile", "trusted", "-use", "user/alpha", "-no-rag", "-no-auto-index", "-no-memory", "-no-git-context", "-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe"},
		stdinR, stdoutF, stderrF,
		runHooks{
			afterSessionReady: func(s *replSession) error {
				startupAdm = s.destAdmission
				return nil
			},
		},
	)
	if err != nil {
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run failed: %v\nstderr:\n%s", err, string(stderrBytes))
	}

	stdoutBytes, err := os.ReadFile(stdoutF.Name())
	if err != nil {
		t.Fatal(err)
	}
	out := string(stdoutBytes)
	if !strings.Contains(out, "compact: history token estimate") || !strings.Contains(out, "(changed)") {
		t.Fatalf("expected /compact to succeed on beta after /use + /grants clear, got:\n%s", out)
	}
	// Startup admission must have been revoked on /use commit.
	if startupAdm == nil {
		t.Fatal("startupAdm not captured")
	}
	if _, berr := startupAdm.gate.Bind(context.Background(), "agent", "local"); berr == nil {
		t.Fatal("superseded startup gate remained admitted after /use")
	}
	// Exactly 4 turns hit srvA before /use; 0 summarize calls hit srvA; turn 5 + /compact hit srvB (== 2).
	if got := hitsA.Load(); got != 4 {
		t.Fatalf("srvA chat hits = %d, want exactly 4 (no post-/use traffic)", got)
	}
	if got := hitsB.Load(); got != 2 {
		t.Fatalf("srvB chat hits = %d, want 2 (turn 5 + /compact)", got)
	}
}

func TestRunUseClearUnsafeDoesNotSuggestClear(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	pdir := filepath.Join(storeRoot, "profiles")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte(`{"version":1,"active_profile":"curated/local"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(pdir, ".active.json")); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	err := runUse(context.Background(), []string{"--clear"}, &out, &errOut)
	if err == nil {
		t.Fatal("expected error for symlink .active.json")
	}
	msg := describeFailure(err).line("")
	if strings.Contains(msg, "golem use --clear") {
		t.Fatalf("clear failure should not advise re-running golem use --clear: %q", msg)
	}
	if !strings.Contains(msg, "manually") {
		t.Fatalf("expected manual remediation for unsafe .active.json, got: %q", msg)
	}
}

func TestStartupInspectSuppressesProfileGolemDefaultsWithNotice(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	srv := newFakeOpenAICompatServer(t, "model-local", "ok")
	prof := `{
		"providers": {"local": {"base_url": "` + srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "model-local", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"dispatch": true, "delegate": false, "max_steps": 22}
	}`
	writeUserProfileFile(t, storeRoot, "local-test", prof)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	}()
	go func() {
		_, _ = stdinW.WriteString("/exit\n")
		_ = stdinW.Close()
	}()

	var observedSess *replSession
	err = run(
		[]string{"-root", t.TempDir(), "-use", "user/local-test", "-no-session", "-no-rag", "-no-auto-index", "-no-memory", "-no-git-context", "-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe"},
		stdinR, stdoutF, stderrF,
		runHooks{
			afterSessionReady: func(s *replSession) error {
				observedSess = s
				return nil
			},
		},
	)
	if err != nil {
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run failed: %v\nstderr:\n%s", err, string(stderrBytes))
	}
	if observedSess == nil {
		t.Fatal("afterSessionReady did not run")
	}
	if observedSess.profile != golemruntime.ProfileInspect {
		t.Fatalf("profile widened to %v, want inspect", observedSess.profile)
	}
	if observedSess.maxSteps != 22 {
		t.Fatalf("maxSteps = %d, want 22", observedSess.maxSteps)
	}
	stderrBytes, err := os.ReadFile(stderrF.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stderrBytes), "profile default golem.dispatch was suppressed") {
		t.Fatalf("expected suppression notice on stderr, got:\n%s", string(stderrBytes))
	}
}
