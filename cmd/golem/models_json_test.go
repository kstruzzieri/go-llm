package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
)

// tagReplacementTransport serves a different model for the same tag after its first listing.
type tagReplacementTransport struct {
	listings int
	shows    int
}

func (tr *tagReplacementTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Path {
	case "/api/tags":
		tr.listings++
		body = fmt.Sprintf(`{"models":[{"name":"test:latest","digest":"sha256:%d"}]}`, tr.listings)
	case "/api/show":
		tr.shows++
		body = `{"details":{"family":"original"},"capabilities":["completion"]}`
		if tr.listings > 1 {
			body = `{"details":{"family":"replacement"},"capabilities":["completion","tools"]}`
		}
	default:
		return nil, fmt.Errorf("unexpected inventory request to %s", req.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func TestBuildInventoryFromRegistry_OneListingPerProvider(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	handle := mcOpen(t, t.TempDir())
	defer func() { _ = handle.Close() }()

	const endpoint = "http://ollama.test"
	transport := &tagReplacementTransport{}
	client := ollama.NewClient(ollama.WithBaseURL(endpoint), ollama.WithHTTPClient(&http.Client{Transport: transport}))
	providers := provider.NewRegistry()
	if err := providers.Register(provider.NewOllamaProvider(client)); err != nil {
		t.Fatal(err)
	}
	binding, err := provider.EvidenceBindingFor(endpoint, "ollama")
	if err != nil {
		t.Fatal(err)
	}
	models, err := provider.NewModelRegistry(providers, nil, provider.WithEvidenceLog(handle.Log(), func(name string) (provider.EvidenceBinding, bool) {
		return binding, name == "ollama"
	}))
	if err != nil {
		t.Fatal(err)
	}
	models.SetContextWindowOverride(func(provider.ModelKey) int { return 32768 })
	models.SetQualityCtxCeilingOverride(func(provider.ModelKey) int { return 8192 })

	inv, err := buildInventoryFromRegistry(t.Context(), providers, models, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.CapChat | provider.CapGenerate | provider.CapStream
	want := configview.InventoryModel{
		Key: provider.ModelKey{Provider: "ollama", Model: "test:latest"}, Family: "original",
		Caps: caps, KnownMask: caps | provider.CapToolCall, ProfileSource: "merged",
		ContextWindow: 32768, QualityCtxCeiling: 8192,
	}
	if len(inv.Models) != 1 || inv.Models[0] != want {
		t.Errorf("inventory = %+v, want [%+v]", inv.Models, want)
	}
	if transport.listings != 1 || transport.shows != 1 {
		t.Errorf("requests: %d listings, %d shows; want one of each", transport.listings, transport.shows)
	}
}

func writeModelsJSON(t *testing.T, path, baseURL, model string) {
	t.Helper()
	data, err := json.Marshal(config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {BaseURL: baseURL, APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: model, Provider: "local", Type: "dense", Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{"agent": "agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGolemViewRequirementsShapes(t *testing.T) {
	req := golemViewRequirements()
	if req["agent"] != provider.CapChat|provider.CapStream|provider.CapToolCall {
		t.Fatalf("agent requirements = %v", req["agent"])
	}
	// Plan authoring always registers plan tools, so its shape is the
	// tool-bearing streamed-chat shape -- the same one the agent route
	// declares, calculated by the same helper the callers use.
	if req["planning"] != provider.CapChat|provider.CapStream|provider.CapToolCall {
		t.Fatalf("planning requirements = %v", req["planning"])
	}
	if req["code-review"] != provider.CapChat|provider.CapStream {
		t.Fatalf("code-review requirements = %v, want chat|stream", req["code-review"])
	}
	if _, ok := req["embedding"]; !ok {
		t.Fatal("embedding shape missing")
	}
}

// bindingByUseCase returns the projected binding for a use case, if any.
func bindingByUseCase(snap configview.Snapshot, useCase string) (configview.RoleBinding, bool) {
	for _, b := range snap.Bindings {
		if b.UseCase == useCase {
			return b, true
		}
	}
	return configview.RoleBinding{}, false
}

func TestModelsJSONProjectsAuthoredPlanningEligibility(t *testing.T) {
	// An explicit Capabilities list REPLACES every discovered set and its
	// omissions are definitive, so this model is provably missing tool_call.
	// Binding chat and planning to the SAME model is what makes the assertion
	// meaningful: if planning's requirement were not applied, both rows would
	// read eligible, and if everything were ineligible the chat row would say
	// so too.
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://localhost:8080"}},
		Models: map[string]config.ModelConfig{
			"planner": {Name: "big", Provider: "local", Type: "dense", Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{"planning": "planner", "chat": "planner"},
	}
	snap := configview.Build(configview.BuildInput{
		Doc:          configview.DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginExplicit, Path: "/x"}},
		Requirements: golemViewRequirements(),
	})

	planning, ok := bindingByUseCase(snap, "planning")
	if !ok {
		t.Fatalf("no planning binding projected for an authored defaults.planning; bindings = %+v", snap.Bindings)
	}
	if planning.Role != "planner" {
		t.Errorf("planning role = %q, want %q", planning.Role, "planner")
	}
	if len(planning.Candidates) == 0 {
		t.Fatal("planning binding has no candidates")
	}
	var planningVerdict configview.Eligibility
	var planningReasons []string
	for _, c := range planning.Candidates {
		if c.Selector == "local/big" {
			planningVerdict, planningReasons = c.Eligibility, c.Reasons
		}
	}
	if planningVerdict != configview.Eligibility(provider.CapIneligible) {
		t.Errorf("planning eligibility for local/big = %q, want ineligible (declares chat+stream, not tool_call)", planningVerdict)
	}
	if !slices.Contains(planningReasons, "missing_capability:tool_call") {
		t.Errorf("planning reasons = %v, want missing_capability:tool_call", planningReasons)
	}

	chat, ok := bindingByUseCase(snap, "chat")
	if !ok {
		t.Fatal("no chat binding projected")
	}
	chatFound := false
	for _, c := range chat.Candidates {
		if c.Selector == "local/big" {
			chatFound = true
			if c.Eligibility != configview.Eligibility(provider.CapEligible) {
				t.Errorf("chat eligibility for the same model = %q, want eligible; planning's verdict must come from its own requirement, not from a model nothing can satisfy", c.Eligibility)
			}
		}
	}
	if !chatFound {
		t.Fatal("chat binding has no local/big candidate")
	}
}

func TestModelsJSONProjectsAuthoredCodeReviewNonToolJudgeEligible(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://localhost:8080"}},
		Models: map[string]config.ModelConfig{
			"judge": {Name: "pure-judge", Provider: "local", Type: "dense", Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{config.UseCaseCodeReview: "judge", "agent": "judge"},
	}
	snap := configview.Build(configview.BuildInput{
		Doc:          configview.DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginExplicit, Path: "/x"}},
		Requirements: golemViewRequirements(),
	})

	review, ok := bindingByUseCase(snap, config.UseCaseCodeReview)
	if !ok {
		t.Fatalf("no code-review binding projected; bindings = %+v", snap.Bindings)
	}
	foundReview := false
	for _, c := range review.Candidates {
		if c.Selector == "local/pure-judge" {
			foundReview = true
			if c.Eligibility != configview.Eligibility(provider.CapEligible) {
				t.Errorf("code-review eligibility for local/pure-judge = %q, want eligible", c.Eligibility)
			}
		}
	}
	if !foundReview {
		t.Fatal("code-review binding missing local/pure-judge candidate")
	}
	agentRow, ok := bindingByUseCase(snap, "agent")
	if !ok {
		t.Fatal("no agent binding projected")
	}
	for _, c := range agentRow.Candidates {
		if c.Selector == "local/pure-judge" && c.Eligibility != configview.Eligibility(provider.CapIneligible) {
			t.Errorf("agent eligibility for local/pure-judge = %q, want ineligible", c.Eligibility)
		}
	}
}

func TestModelsJSONDoesNotSynthesizeAbsentPlanningBinding(t *testing.T) {
	// Golem declares a planning REQUIREMENT unconditionally, but a
	// requirement is not a binding. configview.Build projects authored
	// defaults only, so a config that never writes defaults.planning shows no
	// planning row -- even though planning WOULD resolve at runtime through
	// the reasoning/analysis/agent fallbacks. Surfacing effective fallback
	// destinations is #477's manifest, not this projection's job; synthesizing
	// a row here would claim the user authored something they did not.
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://localhost:8080"}},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "m1", Provider: "local", Type: "dense", Capabilities: []string{"chat", "stream", "tool_call"}},
		},
		Defaults: map[string]string{"agent": "agent"},
	}
	snap := configview.Build(configview.BuildInput{
		Doc:          configview.DocSnapshot{Config: cfg, Origin: config.Origin{Source: config.OriginExplicit, Path: "/x"}},
		Requirements: golemViewRequirements(),
	})
	if _, ok := bindingByUseCase(snap, "planning"); ok {
		t.Errorf("planning binding synthesized for a config that never authors it; bindings = %+v", snap.Bindings)
	}
	if _, ok := bindingByUseCase(snap, "agent"); !ok {
		t.Error("agent binding missing, so the absent-planning assertion above proves nothing")
	}
}

func TestRenderModelsJSON(t *testing.T) {
	in := configview.BuildInput{
		Doc: configview.DocSnapshot{Config: &config.Config{
			Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://localhost:8080"}},
			Models:    map[string]config.ModelConfig{"agent": {Name: "m1", Provider: "local", Type: "dense"}},
			Defaults:  map[string]string{"agent": "agent"},
		}, Origin: config.Origin{Source: config.OriginExplicit, Path: "/private/x"}},
		Requirements: golemViewRequirements(),
	}
	var buf bytes.Buffer
	if err := renderModelsJSON(&buf, in); err != nil {
		t.Fatal(err)
	}
	var snap configview.Snapshot
	if err := json.Unmarshal(buf.Bytes(), &snap); err != nil {
		t.Fatalf("output not valid JSON: %v", err)
	}
	if !snap.Ready || len(snap.Bindings) != 1 || snap.Bindings[0].UseCase != "agent" {
		t.Fatalf("snapshot shape wrong: ready=%v bindings=%d", snap.Ready, len(snap.Bindings))
	}
	if bytes.Contains(buf.Bytes(), []byte("/private/x")) {
		t.Fatal("json output leaks config path")
	}
}

// Configless mode parity with loadConfig: discovery finding nothing is
// (nil, nil), and the snapshot projects not-ready with config_missing.
func TestModelsJSONConfiglessParity(t *testing.T) {
	if prev, ok := os.LookupEnv("GO_LLM_CONFIG"); ok {
		t.Cleanup(func() { _ = os.Setenv("GO_LLM_CONFIG", prev) })
		if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(t.TempDir()) // no models.json in cwd
	doc, err := loadDocumentFor("")
	if err != nil {
		t.Fatalf("configless loadDocumentFor err = %v, want nil (loadConfig parity)", err)
	}
	// doc may be non-nil if the machine has a user-config/legacy models.json;
	// only the nil-doc projection is assertable portably.
	in := modelsJSONInput(nil, configview.Inventory{})
	snap := configview.Build(in)
	if snap.Ready {
		t.Fatal("nil-doc snapshot must not be ready")
	}
	found := false
	for _, d := range snap.Diagnostics {
		if d.Code == "config_missing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nil-doc snapshot missing config_missing diagnostic: %+v", snap.Diagnostics)
	}
	_ = doc
}

// -json refuses the active-probe switches: a view must not probe.
func TestModelsJSONRejectsProbeFlags(t *testing.T) {
	for _, args := range [][]string{
		{"-json", "-probe-all"},
		{"-json", "-reprobe"},
	} {
		var out, errOut bytes.Buffer
		err := runModels(context.Background(), args, &out, &errOut)
		if err == nil || !strings.Contains(err.Error(), "-json cannot be combined") {
			t.Fatalf("args %v: err = %v, want combination rejection", args, err)
		}
	}
}

func TestModelsJSONSkipsBackendDiscovery(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = fmt.Fprint(w, `{"data":[{"id":"m1"}]}`)
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	configPath := filepath.Join(root, "models.json")
	writeModelsJSON(t, configPath, server.URL, "m1")
	var out, errOut bytes.Buffer
	if err := runModels(context.Background(), []string{"-json", "-config", configPath, "-root", root}, &out, &errOut); err != nil {
		t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
	}

	if got := requests.Load(); got != 2 {
		t.Fatalf("backend requests = %d, want one bootstrap refresh and one inventory listing", got)
	}
}

func TestModelsJSONUsesOneConfigDocument(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "models.json")
	var server *httptest.Server
	var rewrites atomic.Int32
	rewriteErr := make(chan error, 1)
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if rewrites.Add(1) == 1 {
			data, err := json.Marshal(config.Config{
				Providers: map[string]config.ProviderConfig{
					"local": {BaseURL: server.URL, APIFormat: "openai-compat"},
				},
				Models: map[string]config.ModelConfig{
					"agent": {Name: "after", Provider: "local", Type: "dense"},
				},
				Defaults: map[string]string{"agent": "agent"},
			})
			if err == nil {
				err = os.WriteFile(configPath, data, 0o600)
			}
			if err != nil {
				rewriteErr <- err
				http.Error(w, "rewrite failed", http.StatusInternalServerError)
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"before"}]}`)
	}))
	t.Cleanup(server.Close)
	writeModelsJSON(t, configPath, server.URL, "before")

	var out, errOut bytes.Buffer
	commandErr := runModels(context.Background(), []string{"-json", "-config", configPath, "-root", root}, &out, &errOut)
	select {
	case err := <-rewriteErr:
		t.Fatalf("rewrite config: %v", err)
	default:
	}
	if commandErr != nil {
		t.Fatalf("runModels: %v\nstderr:\n%s", commandErr, errOut.String())
	}
	var snap configview.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	for _, model := range snap.Models {
		if model.Selector == "local/after" {
			t.Fatal("snapshot projected a config revision loaded after bootstrap")
		}
	}
}

func TestModelsJSONMissingConfigNeedsNoProvider(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	if previous, ok := os.LookupEnv("GO_LLM_CONFIG"); ok {
		t.Cleanup(func() { _ = os.Setenv("GO_LLM_CONFIG", previous) })
	}
	if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := runModels(context.Background(), []string{
		"-json", "-root", root, "-ollama-url", "http://127.0.0.1:1",
	}, &out, &errOut); err != nil {
		t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
	}
	var snap configview.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.Ready || len(snap.Diagnostics) != 1 || snap.Diagnostics[0].Code != "config_missing" {
		t.Fatalf("snapshot = %+v, want config_missing", snap)
	}
}

func TestModelsJSONRejectsPartialInventory(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"data":[{"id":"good-model"}]}`)
	}))
	t.Cleanup(good.Close)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "inventory unavailable", http.StatusServiceUnavailable)
	}))
	t.Cleanup(bad.Close)

	root := t.TempDir()
	configPath := filepath.Join(root, "models.json")
	data, err := json.Marshal(config.Config{
		Providers: map[string]config.ProviderConfig{
			"good": {BaseURL: good.URL, APIFormat: "openai-compat"},
			"bad":  {BaseURL: bad.URL, APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "good-model", Provider: "good", Type: "dense"},
			"other": {Name: "bad-model", Provider: "bad", Type: "dense"},
		},
		Defaults: map[string]string{"agent": "agent"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	err = runModels(context.Background(), []string{"-json", "-config", configPath, "-root", root}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), `provider "bad"`) {
		t.Fatalf("runModels error = %v, want partial-inventory error naming bad provider", err)
	}
}

func TestModelsJSONReturnsWholeListingWithoutPerModelLookups(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) > 2 {
			http.Error(w, "unexpected request after inventory listing", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[{"id":"m1"},{"id":"m2"}]}`)
	}))
	t.Cleanup(server.Close)

	root := t.TempDir()
	configPath := filepath.Join(root, "models.json")
	writeModelsJSON(t, configPath, server.URL, "m1")
	var out, errOut bytes.Buffer
	if err := runModels(t.Context(), []string{"-json", "-config", configPath, "-root", root}, &out, &errOut); err != nil {
		t.Fatalf("runModels: %v", err)
	}
	var snap configview.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	var selectors []string
	for _, m := range snap.Models {
		selectors = append(selectors, m.Selector)
	}
	if !slices.Equal(selectors, []string{"local/m1", "local/m2"}) {
		t.Errorf("model selectors = %v, want both listed models", selectors)
	}
	if got := requests.Load(); got != 2 {
		t.Errorf("backend requests = %d, want one bootstrap refresh and one inventory listing", got)
	}
}

// TestModelsJSONFailureFatalLineSafe: a provider whose listing fails the -json
// inventory still exits 1 with empty stdout, and main's final line names the
// provider and the failure in bounded words, never the server's reason phrase
// or body (#857).
func TestModelsJSONFailureFatalLineSafe(t *testing.T) {
	a := newMock857(t, "agent-model")
	bad, _ := reasonServer857c(t, "BODY-MARKER-T7\x1b[31mX", "REASON-MARKER-T7")
	cfg := twoProviders857c(t, a.URL, bad.URL, "other-model")
	dir := t.TempDir()
	files := make([]*os.File, 3)
	for i, name := range []string{"stdin", "stdout", "stderr"} {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		files[i] = f
	}
	exit := runGolemMainFiles(t, files[0], files[1], files[2], nil, "models", "-json", "-config", cfg, "-root", t.TempDir(), "-no-probe")
	stdout, err := os.ReadFile(files[1].Name())
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := os.ReadFile(files[2].Name())
	if err != nil {
		t.Fatal(err)
	}
	if exit != 1 || len(stdout) != 0 {
		t.Errorf("exit = %d, stdout = %q; want 1 and empty", exit, stdout)
	}
	// The admission manifest comes first; the final line is the failure's.
	want := "\ngolem: could not list provider b's models for the -json inventory: model list (GET /v1/models) at " + bad.URL + ": HTTP 500 Internal Server Error\n"
	if !strings.HasSuffix(string(stderr), want) || strings.Count(string(stderr), "golem: ") != 1 {
		t.Errorf("stderr =\n%q\nwant one golem line, ending it:\n%q", stderr, want)
	}
	if strings.Contains(string(stderr), "MARKER") || strings.Contains(string(stderr), "\x1b") {
		t.Errorf("server text or a raw ESC reached stderr: %q", stderr)
	}
	// The error itself is unchanged: the text and chain fmt.Errorf %w gave it.
	cause := errors.New("listing failed")
	typed, wrapped := &modelsInventoryError{provider: "bad", err: cause}, fmt.Errorf("list models for -json inventory from provider %q: %w", "bad", cause)
	if typed.Error() != wrapped.Error() || errors.Unwrap(typed) != errors.Unwrap(wrapped) {
		t.Errorf("typed error = %q unwrapping to %v; want %q unwrapping to %v", typed.Error(), errors.Unwrap(typed), wrapped.Error(), errors.Unwrap(wrapped))
	}
	// A failure with no bounded words reads as the fixed sentence, and the
	// provider's name is cleaned once.
	odd := &modelsInventoryError{provider: "b\x1b\nc", err: errors.New("RAW-MARKER")}
	if got, want := fatalLine(odd, repairFacts{}, consoleStyle{}), `golem: could not list provider "b\x1b\nc"'s models for the -json inventory: the model listing could not be determined`+"\n"; got != want {
		t.Errorf("fatal line = %q, want %q", got, want)
	}
	// A listing the gate denied names the listing and the denial's facts, each
	// cleaned once.
	denied := &modelsInventoryError{provider: "b\x1b", err: &provider.DestinationDeniedError{Provider: "b\x1b", Purpose: "model_refresh"}}
	if got, want := fatalLine(denied, repairFacts{}, consoleStyle{}), `golem: could not list provider "b\x1b"'s models for the -json inventory: destination provider b\x1b not admitted for model_refresh`+"\n"; got != want {
		t.Errorf("denied listing line = %q, want the denial's %q", got, want)
	}
}

// TestRedirectOnFirstListingFatalLineSafe: a model server that answers the
// first listing with a redirect is refused by the destination guard, which
// returns provider.ErrRedirectRefused inside the *url.Error net/http
// builds from the server's Location header. main's final line, in golem
// models text and -json modes and at an ordinary startup, is a fixed sentence
// that repeats nothing the server sent; the exit code and empty stdout are
// unchanged (#857 X1).
func TestRedirectOnFirstListingFatalLineSafe(t *testing.T) {
	const marker = "LOCATION-MARKER-X1"
	var lists atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lists.Add(1)
		http.Redirect(w, r, "http://127.0.0.1:1/"+marker+"?token="+marker, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	cfg := cfg857(t, prov857("a", srv.URL), model857("agent", "agent-model", "a", full857), `"agent":"agent"`)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"models", []string{"models", "-config", cfg, "-root", t.TempDir(), "-no-probe"}},
		{"models -json", []string{"models", "-json", "-config", cfg, "-root", t.TempDir(), "-no-probe"}},
		// -no-probe: no port scan, so the first bootstrap listing is the mock's.
		{"startup", []string{"-p", "hi", "-config", cfg, "-root", t.TempDir(), "-no-auto-index", "-no-probe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := lists.Load()
			dir := t.TempDir()
			files := make([]*os.File, 3)
			for i, name := range []string{"stdin", "stdout", "stderr"} {
				f, err := os.Create(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = f.Close() }()
				files[i] = f
			}
			exit := runGolemMainFiles(t, files[0], files[1], files[2], nil, tc.args...)
			stdout, err := os.ReadFile(files[1].Name())
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := os.ReadFile(files[2].Name())
			if err != nil {
				t.Fatal(err)
			}
			if lists.Load() == before {
				t.Fatal("the server saw no request; the redirect path was not exercised")
			}
			if exit != 1 || len(stdout) != 0 {
				t.Errorf("exit = %d, stdout = %q; want 1 and empty", exit, stdout)
			}
			if strings.Contains(string(stderr), marker) {
				t.Errorf("the server's Location reached stderr:\n%s", stderr)
			}
			if want := "\ngolem: " + redirectRefusedText + "\n"; !strings.HasSuffix(string(stderr), want) {
				t.Errorf("stderr =\n%q\nwant it to end with %q", stderr, want)
			}
		})
	}
}

// TestRedirectRefusalWritersFixedSentence: every human writer that renders a
// destination denial (main's final line, a refused /model set or recipe hint)
// prints the fixed sentence for a refused redirect, whose error text holds
// the server's Location, and names the facts of golem's own typed denial.
// The error itself is not touched (#857 X1).
func TestRedirectRefusalWritersFixedSentence(t *testing.T) {
	const marker = "LOCATION-MARKER-X1"
	redirect := fmt.Errorf("bootstrap providers: %w", &url.Error{Op: "Get", URL: "http://x/" + marker,
		Err: provider.ErrRedirectRefused})
	typed := fmt.Errorf("refresh: %w", &provider.DestinationDeniedError{Provider: "b", Purpose: "model_refresh"})
	for _, tc := range []struct {
		err        error
		want, lead string
	}{
		{redirect, redirectRefusedText, ""},
		{typed, "destination provider b not admitted for model_refresh", ""},
	} {
		if got, want := fatalLine(tc.err, repairFacts{}, consoleStyle{}), "golem: "+tc.want+"\n"; got != want {
			t.Errorf("fatalLine(%q) = %q, want %q", tc.err, got, want)
		}
		if got, want := refusalText(t.Context(), nil, "model unchanged: ", "", callerSwitchRefused, tc.err), "model unchanged: "+tc.want+"\n"; got != want {
			t.Errorf("refusalText(%q) = %q, want %q", tc.err, got, want)
		}
	}
	if !strings.Contains(redirect.Error(), marker) || !errors.Is(redirect, provider.ErrDestinationDenied) {
		t.Errorf("redirect error = %q; the fixture must carry the Location and the sentinel", redirect)
	}
}

// TestModelsJSONProviderKeySourceAndLiteralWarning pins #816 end-to-end on
// `golem models -json`: stdout emits key_source and key_ref_names for literal,
// env_ref, and keyless providers, stderr warns only for the literal provider,
// and neither stream leaks any synthetic key value.
func TestModelsJSONProviderKeySourceAndLiteralWarning(t *testing.T) {
	const (
		synthLiteral = "SYNTHETIC-816-MODELS-LITERAL-KEY"
		synthEnvA    = "SYNTHETIC-816-MODELS-ENV-ALPHA"
		synthEnvB    = "SYNTHETIC-816-MODELS-ENV-BRAVO"
	)
	t.Setenv("MODELS_816_A", synthEnvA)
	t.Setenv("MODELS_816_B", synthEnvB)

	srv := newMock857(t, "agent-model")
	cfgPath := filepath.Join(t.TempDir(), "models.json")
	cfgBody := fmt.Sprintf(`{
  "providers": {
    "keyless": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"},
    "lit": {"base_url": %q, "api_format": "openai-compat", "api_key": %q, "timeout": "5s"},
    "ref": {"base_url": %q, "api_format": "openai-compat", "api_key": "${MODELS_816_A}:${MODELS_816_B}", "timeout": "5s"}
  },
  "models": {
    "agent": {"name": "agent-model", "provider": "keyless", "type": "dense", "capabilities": ["chat", "stream", "tool_call"]}
  },
  "defaults": {"agent": "agent"}
}`, srv.URL, srv.URL, synthLiteral, srv.URL)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if err := runModels(context.Background(), []string{"-json", "-config", cfgPath, "-root", t.TempDir(), "-no-probe"}, &out, &errOut); err != nil {
		t.Fatalf("runModels -json: %v\nstderr:\n%s", err, errOut.String())
	}

	for streamName, text := range map[string]string{"stdout": out.String(), "stderr": errOut.String()} {
		for _, secret := range []string{synthLiteral, synthEnvA, synthEnvB} {
			if strings.Contains(text, secret) {
				t.Fatalf("%s leaked secret token", streamName)
			}
		}
	}

	var snap configview.Snapshot
	if err := json.Unmarshal(out.Bytes(), &snap); err != nil {
		t.Fatalf("stdout not valid configview.Snapshot: %v\n%s", err, out.String())
	}
	byName := map[string]configview.ProviderSummary{}
	for _, p := range snap.Providers {
		byName[p.Name] = p
	}
	stderr := errOut.String()
	cases := []struct {
		provider      string
		wantHasKey    bool
		wantKeySource configview.KeySource
		wantRefNames  []string
		wantWarn      string
	}{
		{
			provider:      "keyless",
			wantHasKey:    false,
			wantKeySource: configview.KeySourceNone,
		},
		{
			provider:      "lit",
			wantHasKey:    true,
			wantKeySource: configview.KeySourceLiteral,
			wantWarn:      `warning: provider "lit" uses a plain-text api_key in models.json; use a ${NAME} environment variable reference instead`,
		},
		{
			provider:      "ref",
			wantHasKey:    true,
			wantKeySource: configview.KeySourceEnvRef,
			wantRefNames:  []string{"MODELS_816_A", "MODELS_816_B"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			p, ok := byName[tc.provider]
			if !ok {
				t.Fatalf("provider %q missing from snapshot", tc.provider)
			}
			if p.HasKey != tc.wantHasKey || p.KeySource != tc.wantKeySource || !slices.Equal(p.KeyRefNames, tc.wantRefNames) {
				t.Errorf("%s = %+v, want HasKey=%v KeySource=%q KeyRefNames=%v",
					tc.provider, p, tc.wantHasKey, tc.wantKeySource, tc.wantRefNames)
			}
			if tc.wantWarn != "" {
				if got := strings.Count(stderr, tc.wantWarn); got != 1 {
					t.Errorf("stderr count for %q = %d, want 1:\n%s", tc.wantWarn, got, stderr)
				}
			} else if strings.Contains(stderr, fmt.Sprintf("provider %q", tc.provider)) {
				t.Errorf("stderr unexpectedly warned for %q:\n%s", tc.provider, stderr)
			}
		})
	}
}
