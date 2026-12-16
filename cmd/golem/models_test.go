package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

// fakeModelsReg is a fake modelsRegistry: canned Lookup profiles and canned
// ExplainToolCall provenance. lookupErr and explainErr return a chosen error
// for a key.
type fakeModelsReg struct {
	profiles   map[provider.ModelKey]*provider.ModelProfile
	explain    map[provider.ModelKey]provider.ToolCallExplanation
	lookupErr  map[provider.ModelKey]error
	explainErr map[provider.ModelKey]error
}

func (f *fakeModelsReg) Lookup(_ context.Context, key provider.ModelKey) (*provider.ModelProfile, error) {
	if err := f.lookupErr[key]; err != nil {
		return nil, err
	}
	if p, ok := f.profiles[key]; ok {
		return p, nil
	}
	return nil, context.Canceled // an unclassified failure: the generic "lookup failed:" row, not "not listed"
}

func (f *fakeModelsReg) ExplainToolCall(_ context.Context, key provider.ModelKey) (provider.ToolCallExplanation, error) {
	if err := f.explainErr[key]; err != nil {
		return provider.ToolCallExplanation{}, err
	}
	return f.explain[key], nil
}

func keyOf(sel string) provider.ModelKey {
	p, m, _ := strings.Cut(sel, "/")
	return provider.ModelKey{Provider: p, Model: m}
}

func TestRunModels_ListsChainWithProvenance(t *testing.T) {
	ctx := context.Background()
	aKey := keyOf("llamacpp/gemma4:31b")
	bKey := keyOf("llamacpp/byo-model")
	reg := &fakeModelsReg{
		profiles: map[provider.ModelKey]*provider.ModelProfile{
			aKey: {Key: aKey, Caps: provider.CapChat | provider.CapGenerate | provider.CapStream | provider.CapToolCall},
			bKey: {Key: bKey, Caps: provider.CapChat | provider.CapGenerate | provider.CapStream},
		},
		explain: map[provider.ModelKey]provider.ToolCallExplanation{
			aKey: {Caps: provider.CapChat | provider.CapGenerate | provider.CapStream | provider.CapToolCall, Has: true, Source: "explicit"},
			bKey: {Caps: provider.CapChat | provider.CapGenerate | provider.CapStream, Has: false, Source: "probe", State: fingerprint.CapProbeNo, TestedAt: time.Now().Add(-2 * time.Hour)},
		},
	}
	var out, errOut bytes.Buffer
	chain := []string{"llamacpp/gemma4:31b", "llamacpp/byo-model"}
	cfg := &config.Config{Models: map[string]config.ModelConfig{
		"agent": {
			Provider: "llamacpp", Name: "gemma4:31b",
			Options: &config.SamplingOptions{
				Temperature: provider.Ptr(0.0),
				TopP:        provider.Ptr(0.9),
				TopK:        provider.Ptr(40),
			},
		},
	}}
	if err := runModelsWith(ctx, reg, chain, nil, cfg, nil, nil, &out, &errOut); err != nil {
		t.Fatalf("runModelsWith() error: %v", err)
	}
	got := out.String()
	// One line per entry, with caps rendered.
	if !strings.Contains(got, "llamacpp/gemma4:31b") || !strings.Contains(got, "llamacpp/byo-model") {
		t.Fatalf("output missing chain entries:\n%s", got)
	}
	// A carries tool_call with its provenance.
	if !strings.Contains(got, "tool_call=yes") || !strings.Contains(got, "explicit") {
		t.Fatalf("output missing A tool_call provenance:\n%s", got)
	}
	if !strings.Contains(got, "sampling=temperature=0,top_p=0.9,top_k=40") {
		t.Fatalf("output missing A sampling defaults:\n%s", got)
	}
	// B is flagged MISSING with the probe verdict.
	if !strings.Contains(got, "MISSING") {
		t.Fatalf("output missing MISSING flag for B:\n%s", got)
	}
	// The remediation hint appears under the MISSING entry.
	if !strings.Contains(got, remediationHint("llamacpp/byo-model")) {
		t.Fatalf("output missing remediation hint for B:\n%s", got)
	}
}

func TestRunModels_ReadsCachedProbeOnPlainListing(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"mystery"}]}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	root := filepath.Join(dir, "workspace")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	mcSeed(t, root, mcToolAnswers(t, srv.URL, "mystery", fingerprint.CapProbeYes, time.Now())...)

	cfgPath := filepath.Join(dir, "models.json")
	if err := os.WriteFile(cfgPath, []byte(`{
		"providers": {"llamacpp": {"base_url": "`+srv.URL+`", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "mystery", "provider": "llamacpp", "type": "dense"}},
		"defaults": {"agent": "agent"}
	}`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out, errOut bytes.Buffer
	if err := runModels(ctx, []string{"-config", cfgPath, "-root", root, "-no-probe"}, &out, &errOut); err != nil {
		t.Fatalf("runModels() error: %v\nstderr:\n%s", err, errOut.String())
	}
	got := out.String()
	if !strings.Contains(got, "tool_call=yes (probe)") {
		t.Fatalf("output = %q, want cached probe provenance", got)
	}
}

func TestRunModels_LiveOllamaNoBesideInconclusiveAttempts(t *testing.T) {
	srv := newMCServer(t)
	srv.tags = []mcTag{{"current", "sha256:c"}, {"expired", "sha256:e"}}
	srv.caps = `["completion"]`
	e := newMCEnv(t, mcConfig(srv.URL, "ollama", "current", "expired"))
	attempt := fingerprint.ProbeAnswer{
		Capability: "tool_call", Source: fingerprint.EvidenceSourceProvider,
		Kind: fingerprint.EvidenceKindAttempt, State: fingerprint.CapProbeInconclusive,
	}
	now := time.Now()
	for i, age := range []time.Duration{time.Hour, 48 * time.Hour} {
		tag := srv.tags[i]
		mcSeed(t, e.root, mcAnswers(t, srv.URL, "ollama", tag.name, tag.digest, fingerprint.MethodOllamaShow, now.Add(-age), attempt)...)
	}
	out, _ := e.mustRun(t, srv)
	for _, tag := range srv.tags {
		want := "\"lc/" + tag.name + "\"\tcaps=chat|generate|stream\ttool_call=MISSING (runtime)"
		if !strings.Contains(out.String(), want) {
			t.Errorf("listing missing %q:\n%s", want, out)
		}
	}
}

func TestRunModels_SharedKeyNamesDeclaringRole(t *testing.T) {
	ctx := context.Background()
	// The agent chain uses key llamacpp/shared with NO explicit caps of its
	// own; role "chat" in cfg declares tool_call for the SAME key.
	key := keyOf("llamacpp/shared")
	reg := &fakeModelsReg{
		profiles: map[provider.ModelKey]*provider.ModelProfile{
			key: {Key: key, Caps: provider.CapChat | provider.CapStream | provider.CapToolCall},
		},
		explain: map[provider.ModelKey]provider.ToolCallExplanation{
			key: {Caps: provider.CapChat | provider.CapStream | provider.CapToolCall, Has: true, Source: "explicit"},
		},
	}
	cfg := &config.Config{
		Models: map[string]config.ModelConfig{
			"chat":  {Name: "shared", Provider: "llamacpp", Type: "dense", Capabilities: []string{"chat", "stream", "tool_call"}},
			"agent": {Name: "shared", Provider: "llamacpp", Type: "dense"},
		},
	}
	var out, errOut bytes.Buffer
	if err := runModelsWith(ctx, reg, []string{"llamacpp/shared"}, nil, cfg, nil, nil, &out, &errOut); err != nil {
		t.Fatalf("runModelsWith() error: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, `declared by model entry "chat"`) {
		t.Fatalf("output missing shared-key declaring-role annotation:\n%s", got)
	}
}

// TestGolemModels_OutputUnchangedForEachSource pins what `golem models` prints,
// as text and as -json, for a real registry reading the evidence log in front
// of each source of the tool_call verdict. Answers are log rows; one fixture
// keeps a legacy capability_probes row to show it no longer counts. The goldens
// under testdata/models_baseline were reviewed by hand. Relative probe ages and the test
// server's address are replaced before comparing. Fixtures declare no shared
// roles: their annotations follow map order, and the parity tests cover them.
//
// To rewrite the goldens after a reviewed change: temporarily add
// os.WriteFile(path, []byte(got), 0o644) before the os.ReadFile below, run this
// test once, read `git diff testdata/models_baseline`, then remove the line.
func TestGolemModels_OutputUnchangedForEachSource(t *testing.T) {
	type fixture struct {
		name   string
		model  string
		apiFmt string // provider api_format; "ollama" serves /api/tags and /api/show
		ollama string // capabilities /api/show reports
		extra  string // extra JSON members of the model entry
		row    fingerprint.CapProbeState
		rowOld bool // row filed under a digest the runtime does not report, which reads unknown
		legacy bool // row is a legacy capability_probes verdict, which no longer counts
	}
	fixtures := []fixture{
		{name: "explicit", model: "mystery", apiFmt: "openai-compat", extra: `, "capabilities": ["chat", "stream", "tool_call"]`},
		{name: "catalog", model: "qwen3:8b", apiFmt: "openai-compat"},
		{name: "probe_yes", model: "mystery", apiFmt: "openai-compat", row: fingerprint.CapProbeYes},
		{name: "probe_yes_other_digest", model: "mystery", apiFmt: "openai-compat", row: fingerprint.CapProbeYes, rowOld: true},
		{name: "probe_no", model: "mystery", apiFmt: "openai-compat", row: fingerprint.CapProbeNo},
		{name: "probe_inconclusive", model: "mystery", apiFmt: "openai-compat", row: fingerprint.CapProbeInconclusive},
		{name: "catalog_beside_probe_no", model: "qwen3:8b", apiFmt: "openai-compat", row: fingerprint.CapProbeNo},
		{name: "legacy_row_ignored", model: "mystery", apiFmt: "openai-compat", row: fingerprint.CapProbeYes, legacy: true},
		{name: "runtime", model: "mystery", apiFmt: "ollama", ollama: `["completion","tools"]`},
		{name: "runtime_no", model: "mystery", apiFmt: "ollama", ollama: `["completion"]`},
		{name: "unknown", model: "mystery", apiFmt: "openai-compat"},
	}
	age := regexp.MustCompile(`\d+[hms] ago`)

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			ctx := t.Context()
			// A developer's own endpoint settings must not leak into the output.
			for _, env := range []string{"GO_LLM_BASE_URL", "GO_LLM_CONFIG"} {
				if previous, ok := os.LookupEnv(env); ok {
					t.Cleanup(func() { _ = os.Setenv(env, previous) })
				}
				if err := os.Unsetenv(env); err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					_, _ = w.Write([]byte(`{"data":[{"id":"` + fx.model + `"}]}`))
				case "/api/tags":
					_, _ = w.Write([]byte(`{"models":[{"name":"` + fx.model + `"}]}`))
				case "/api/show":
					_, _ = w.Write([]byte(`{"details":{"family":"mystery","parameter_size":"8B"},"capabilities":` + fx.ollama + `}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			dir := t.TempDir()
			t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
			root := filepath.Join(dir, "workspace")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			switch {
			case fx.row == "":
			case fx.legacy:
				h := mcOpen(t, root)
				if err := h.Probes().SaveCapProbe(ctx, fingerprint.CapProbe{
					BackendID: "llamacpp", ModelName: fx.model, Capability: "tool_call", State: fx.row,
					ModelDigest: "llamacpp/" + fx.model, ProbeVersion: fingerprint.CurrentToolProbeVersion,
					TestedAt: time.Now().Add(-2 * time.Hour),
				}); err != nil {
					t.Fatal(err)
				}
				if err := h.Close(); err != nil {
					t.Fatal(err)
				}
			default:
				digest := ""
				if fx.rowOld {
					digest = "sha256:old"
				}
				answer := fingerprint.ProbeAnswer{Capability: "tool_call", Source: fingerprint.EvidenceSourceProbe, Kind: fingerprint.EvidenceKindAnswer, State: fx.row}
				if fx.row == fingerprint.CapProbeInconclusive {
					answer.Kind = fingerprint.EvidenceKindAttempt
				}
				mcSeed(t, root, mcAnswers(t, srv.URL, fx.apiFmt, fx.model, digest, fingerprint.MethodChatStreamTools, time.Now().Add(-2*time.Hour), answer)...)
			}
			cfgPath := filepath.Join(dir, "models.json")
			if err := os.WriteFile(cfgPath, []byte(`{
				"providers": {"llamacpp": {"base_url": "`+srv.URL+`", "api_format": "`+fx.apiFmt+`"}},
				"models": {"agent": {"name": "`+fx.model+`", "provider": "llamacpp", "type": "dense"`+fx.extra+`}},
				"defaults": {"agent": "agent"}
			}`), 0o600); err != nil {
				t.Fatal(err)
			}

			normalize := func(b []byte) string {
				out := strings.ReplaceAll(string(b), srv.URL, "<url>")
				return age.ReplaceAllString(out, "<age>")
			}
			var text, jsonOut, errOut bytes.Buffer
			if err := runModels(ctx, []string{"-config", cfgPath, "-root", root, "-no-probe"}, &text, &errOut); err != nil {
				t.Fatalf("runModels text: %v\nstderr:\n%s", err, errOut.String())
			}
			errOut.Reset()
			if err := runModels(ctx, []string{"-json", "-config", cfgPath, "-root", root}, &jsonOut, &errOut); err != nil {
				t.Fatalf("runModels -json: %v\nstderr:\n%s", err, errOut.String())
			}
			for ext, got := range map[string]string{"txt": normalize(text.Bytes()), "json": normalize(jsonOut.Bytes())} {
				path := filepath.Join("testdata", "models_baseline", fx.name+"."+ext)
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if got != string(want) {
					t.Errorf("%s output changed\n got:\n%s\nwant:\n%s", ext, got, want)
				}
			}
		})
	}
}

// TestGolemEvidenceActivation_AllCommandPathsUseLog pins that startup, the
// listing and -reprobe agree on the evidence log: startup's check lands there,
// the listing reads it without a check, -reprobe appends to it, the next
// startup sends nothing, and the legacy table gets nothing throughout.
func TestGolemEvidenceActivation_AllCommandPathsUseLog(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"mystery"}
	e := newMCEnv(t, mcConfig(srv.URL, "openai-compat", "mystery"))
	rows := func() int { return len(mcRows(t, e.root, srv.URL, "openai-compat", "mystery")) }

	if stderr, err := autoRun(t, e, nil, stopWhenReady); !errors.Is(err, errAutoReady) || srv.totalChecks() != 1 || rows() != 3 {
		t.Fatalf("startup: run = %v, %d checks, %d rows; want ready, 1, 3\nstderr:\n%s", err, srv.totalChecks(), rows(), stderr)
	}
	if stdout, _ := e.mustRun(t, srv); !strings.Contains(stdout.String(), "tool_call=yes (probe)") || srv.totalChecks() != 1 {
		t.Fatalf("listing: %d checks\n%s", srv.totalChecks(), stdout)
	}
	if _, _ = e.mustRun(t, srv, "-reprobe"); srv.totalChecks() != 2 || rows() != 6 {
		t.Fatalf("-reprobe: %d checks, %d rows; want 2, 6", srv.totalChecks(), rows())
	}
	if stderr, err := autoRun(t, e, nil, stopWhenReady); !errors.Is(err, errAutoReady) || srv.totalChecks() != 2 {
		t.Fatalf("second startup: run = %v, %d checks; want ready, 2\nstderr:\n%s", err, srv.totalChecks(), stderr)
	}
	h := mcOpen(t, e.root)
	defer func() { _ = h.Close() }()
	if _, err := h.Probes().GetCapProbe(context.Background(), "lc", "mystery", "tool_call"); !errors.Is(err, fingerprint.ErrNotFound) {
		t.Fatalf("legacy row lookup = %v; want none", err)
	}
}

// modelsGeneric is the row golem models prints for a lookup failure it has no
// bounded words for.
const modelsGeneric = "lookup failed: the model listing could not be determined"

// TestModelsTextNotListedAndSafe pins golem models' error rows (#857 spec
// section 13): a model its provider does not list is marked "not listed by"
// it with the roles that named it, a failed lookup gives bounded words, and
// no row carries a server's or an error's text. Every selector, role and the
// remediation line is cleaned once.
func TestModelsTextNotListedAndSafe(t *testing.T) {
	t.Run("real registry", func(t *testing.T) {
		a := newMock857(t, "agent-model")
		bad, _ := reasonServer857c(t, "BODY-MARKER-T7\x1b[31mX", "REASON-MARKER-T7")
		// HTTP 200 with no listing: reached, answered without an error, and
		// still no listing to read (#857 X7).
		empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
		t.Cleanup(empty.Close)
		models := `"agent":{"name":"agent-model","provider":"a","type":"dense","context_window":32768,"capabilities":` + full857 + `,"fallbacks":["fb","gone","empty"]},` +
			model857("fb", "other-model", "b", full857) + "," + model857("gone", "missing-model", "a", full857) + "," + model857("empty", "empty-model", "c", full857)
		cfg := cfg857(t, prov857("a", a.URL)+","+prov857("b", bad.URL)+","+prov857("c", empty.URL), models, `"agent":"agent"`)
		var out, errOut bytes.Buffer
		if err := runModels(context.Background(), []string{"-config", cfg, "-root", t.TempDir(), "-no-probe"}, &out, &errOut); err != nil {
			t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
		}
		for _, want := range []string{
			"\"b/other-model\"\tlookup failed: model list (GET /v1/models) at " + bad.URL + ": HTTP 500 Internal Server Error\n",
			"\"a/missing-model\"\tnot listed by a (role \"gone\")\n",
			"\"c/empty-model\"\t" + modelsGeneric + "\n",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("listing missing %q:\n%s", want, out.String())
			}
		}
		for _, b := range []string{out.String(), errOut.String()} {
			if strings.Contains(b, "MARKER") || strings.Contains(b, "\x1b") {
				t.Errorf("server text or a raw ESC reached the output:\n%q", b)
			}
		}
	})
	t.Run("fake registry", func(t *testing.T) {
		okKey, detailKey, goneKey := keyOf("p/ok\x1bX"), keyOf("p/detail"), keyOf("p/gone")
		reg := &fakeModelsReg{
			profiles: map[provider.ModelKey]*provider.ModelProfile{okKey: {Key: okKey, Caps: provider.CapChat}},
			explain:  map[provider.ModelKey]provider.ToolCallExplanation{okKey: {Caps: provider.CapChat, Source: "runtime"}},
			lookupErr: map[provider.ModelKey]error{
				// An Ollama detail failure with no HTTP status: its text was quoted into the row.
				detailKey: &provider.ModelDetailError{Key: detailKey, Err: errors.New("DETAIL-MARKER\x1b[31m\nnext")},
				goneKey:   fmt.Errorf("provider: lookup p/gone: %w", provider.ErrModelNotFound),
			},
		}
		chain := []string{"bare\"\\\x1b", "p/ok\x1bX", "p/detail", "p/gone"}
		roles := [][]string{{"r0"}, {"r1"}, {"r2"}, {"gone\nx", "also"}}
		var out, errOut bytes.Buffer
		if err := runModelsWith(context.Background(), reg, chain, roles, nil, nil, nil, &out, &errOut); err != nil {
			t.Fatal(err)
		}
		want := `"bare\"\\\x1b"` + "\t(bare selector; resolved across providers at route time)\n" +
			`"p/ok\x1bX"` + "\tcaps=chat\ttool_call=MISSING (runtime)\n" +
			`  if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "p/ok\x1bX" in models.json` + "\n" +
			"\"p/detail\"\t" + modelsGeneric + "\n" +
			`"p/gone"` + "\tnot listed by p (role " + `"gone\nx", "also")` + "\n"
		if got := out.String(); got != want {
			t.Errorf("listing =\n%s\nwant\n%s", got, want)
		}
	})
}

// TestModelsTextSharedSelectorNamesBothRoles: one chain entry two fallback
// roles name is marked with both, from the plan's roles.
func TestModelsTextSharedSelectorNamesBothRoles(t *testing.T) {
	a := newMock857(t, "agent-model")
	models := `"agent":{"name":"agent-model","provider":"a","type":"dense","context_window":32768,"capabilities":` + full857 + `,"fallbacks":["x","y"]},` +
		model857("x", "missing-model", "a", full857) + "," + model857("y", "missing-model", "a", full857)
	cfg := cfg857(t, prov857("a", a.URL), models, `"agent":"agent"`)
	var out, errOut bytes.Buffer
	if err := runModels(context.Background(), []string{"-config", cfg, "-root", t.TempDir(), "-no-probe"}, &out, &errOut); err != nil {
		t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
	}
	if want := "\"a/missing-model\"\tnot listed by a (role \"x\", \"y\")\n"; !strings.Contains(out.String(), want) {
		t.Errorf("listing missing %q:\n%s", want, out.String())
	}
}

// TestModelsTextUnknownErrorHasSentence: a failure with no bounded words reads
// as the fixed sentence in both the lookup and the provenance arm, never the
// error's text, and a model gone by the provenance query is not listed.
func TestModelsTextUnknownErrorHasSentence(t *testing.T) {
	lookupKey, explainKey, goneKey := keyOf("p/a"), keyOf("p/b"), keyOf("q\x1b/c")
	reg := &fakeModelsReg{
		profiles:  map[provider.ModelKey]*provider.ModelProfile{explainKey: {Key: explainKey}, goneKey: {Key: goneKey}},
		lookupErr: map[provider.ModelKey]error{lookupKey: errors.New("RAW-MARKER lookup")},
		explainErr: map[provider.ModelKey]error{
			explainKey: errors.New("RAW-MARKER explain"),
			goneKey:    fmt.Errorf("provider: query q/c: %w", provider.ErrModelNotFound),
		},
	}
	var out, errOut bytes.Buffer
	if err := runModelsWith(context.Background(), reg, []string{"p/a", "p/b", "q\x1b/c"}, nil, nil, nil, nil, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	want := "\"p/a\"\t" + modelsGeneric + "\n\"p/b\"\t" + modelsGeneric + "\n" + `"q\x1b/c"` + "\tnot listed by " + `"q\x1b"` + "\n"
	if got := out.String(); got != want {
		t.Errorf("listing =\n%s\nwant\n%s", got, want)
	}
}

// TestModelsBackendWarningsSafe pins golem models' backend lines (#857 C1-C3):
// an ignored override and a discovery that found no server are warnings in
// the typed wording, a skipped port scan is one neutral line, and a model
// name's control character is escaped once.
func TestModelsBackendWarningsSafe(t *testing.T) {
	raw := []string{"warning: openai-compat backend discovery", "ignored: no openai-compat"}
	noRaw := func(t *testing.T, stderr string) {
		t.Helper()
		for _, r := range raw {
			if strings.Contains(stderr, r) {
				t.Errorf("stderr carries the raw warning %q:\n%s", r, stderr)
			}
		}
	}
	t.Run("C2 keyed provider, text", func(t *testing.T) {
		k := newMock857(t, "other-model")
		cfg := cfg857(t, fmt.Sprintf(`"k":{"base_url":%q,"api_format":"openai-compat","api_key":"synthetic-test-key","timeout":"5s"}`, k.URL),
			model857("agent", "agent-model", "k", full857), `"agent":"agent"`)
		var out, errOut bytes.Buffer
		if err := runModels(context.Background(), []string{"-config", cfg, "-root", t.TempDir()}, &out, &errOut); err != nil {
			t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
		}
		// One plain line of its own, without "warning: " (the admission manifest comes first).
		if want := "\nopenai-compat discovery: port scan skipped for k (it has an api_key)\n"; !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, errOut.String())
		}
		noRaw(t, errOut.String())
	})
	t.Run("C3 no server, text", func(t *testing.T) {
		res, err := resolveBackend(context.Background(), ocConfig("llamacpp", "m\x1bX", "http://127.0.0.1:8080"), backendResolveOpts{lookupEnv: noEnv,
			prober: (&fakeProber{returnErr: errors.New("no candidate serves: MARKER")}).probe})
		if err != nil {
			t.Fatal(err)
		}
		var errOut bytes.Buffer
		writeModelsBackend(&errOut, res, repairFacts{})
		want := `warning: no local openai-compat server served "m\x1bX"` + "\n" +
			"   Golem uses llamacpp's configured URL.\n" +
			"   Fix: start the server, or pass -base-url with its address\n"
		if got := errOut.String(); got != want {
			t.Errorf("stderr =\n%q\nwant\n%q", got, want)
		}
		noRaw(t, errOut.String())
	})
	t.Run("C1 ignored override, json", func(t *testing.T) {
		srv := newMCServer(t)
		srv.tags = []mcTag{{"agent-model", "sha256:a"}}
		// A relative -config: the repair names the file absolute, as text mode does.
		t.Chdir(t.TempDir())
		if err := os.WriteFile("models.json", []byte(mcConfig(srv.URL, "ollama", "agent-model")), 0o600); err != nil {
			t.Fatal(err)
		}
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(wd, "models.json")
		var out, errOut bytes.Buffer
		if err := runModels(context.Background(), []string{"-json", "-config", "models.json", "-root", t.TempDir(), "-base-url", "http://127.0.0.1:1"}, &out, &errOut); err != nil {
			t.Fatalf("runModels: %v\nstderr:\n%s", err, errOut.String())
		}
		want := "warning: -base-url was ignored: the agent route has no openai-compat primary\n" +
			"   Golem uses the configured URLs.\n" +
			"   Fix: drop -base-url, or set defaults.agent to a role on an openai-compat provider in " + cfg + "\n"
		// The admission manifest comes first.
		if got := errOut.String(); !strings.HasSuffix(got, want) {
			t.Errorf("stderr =\n%q\nwant it to end with\n%q", got, want)
		}
		noRaw(t, errOut.String())
	})
}

// TestModelsCanceledScanPrintsOnlyCancelled: golem models canceled during
// backend discovery stops there. It prints "cancelled", not a discovery miss
// telling the user to start a server, nor a store repair, and sends no
// request (#857 X5).
func TestModelsCanceledScanPrintsOnlyCancelled(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(srv.Close)
	cfg := cfg857(t, prov857("a", srv.URL), model857("agent", "agent-model", "a", full857), `"agent":"agent"`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "data"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out, errOut bytes.Buffer
	err := runModels(ctx, []string{"-config", cfg, "-root", t.TempDir()}, &out, &errOut)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := errOut.String(); strings.Contains(got, "no local openai-compat server") || strings.Contains(got, "Fix:") || !strings.HasSuffix(got, "cancelled\n") {
		t.Errorf("stderr =\n%s\nwant no discovery miss and no repair, ending with cancelled", got)
	}
	if out.Len() != 0 || requests.Load() != 0 {
		t.Errorf("stdout = %q, requests = %d; want none", out.String(), requests.Load())
	}
}
