package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// These cover the provider, retrieval and MCP problems (#857 PR 3, rows
// C1-C15): each is a problem, a -v detail or an immediate line decided where
// golem knows the cause, and none prints a server's text.

// runMainEnv runs the real main with null stdin and extra environment
// entries, and returns the exit code, stdout and stderr.
func runMainEnv(t *testing.T, env []string, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	_, out, errOut := runTestFiles(t)
	exit = runGolemMainFiles(t, in, out, errOut, env, args...)
	return exit, readRunTestFile(t, out), readRunTestFile(t, errOut)
}

// ollamaPrimaryCfg is a config whose agent primary is on an ollama-format
// provider at url, so an explicit openai-compat override has nothing to apply
// to.
func ollamaPrimaryCfg(t *testing.T, url string) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "models.json")
	body := `{"providers":{"local":{"base_url":` + fmt.Sprintf("%q", url) + `,"api_format":"ollama","timeout":"5s"}},` +
		`"models":{"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":` + full857 + `}},` +
		`"defaults":{"agent":"agent"}}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// C1: an override that did not apply is a problem naming the source the user
// set, flushed before main's fatal line, which no longer repeats it.
func TestBaseURLIgnoredNamesItsSource(t *testing.T) {
	srv, _, _ := ollamaMock857c(t)
	cfg := ollamaPrimaryCfg(t, srv.URL)
	const rest = ", or set defaults.agent to a role on an openai-compat provider in "
	for _, tc := range []struct {
		name, source, fix string
		env, extra        []string
	}{
		{name: "env", source: "GO_LLM_BASE_URL", fix: "unset GO_LLM_BASE_URL" + rest + cfg, env: []string{"GO_LLM_BASE_URL=" + srv.URL}},
		{name: "flag", source: "-base-url", fix: "drop -base-url" + rest + cfg, extra: []string{"-base-url", srv.URL}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit, _, stderr := runMainEnv(t, tc.env, headless857(t, cfg, tc.extra...)...)
			if exit != 1 {
				t.Fatalf("exit = %d, want 1:\n%s", exit, stderr)
			}
			want := entryFlat(tc.source+" was ignored: the active primary is not an openai-compat agent provider",
				"Golem uses the configured URLs.", tc.fix)
			att := flat(attentionOf(stderr))
			if !strings.Contains(att, want) {
				t.Errorf("needs attention lacks\n%s\nstderr:\n%s", want, stderr)
			}
			if strings.Contains(stderr, tc.source+" ignored:") {
				t.Errorf("the legacy line is still printed:\n%s", stderr)
			}
			if i, j := strings.Index(stderr, "was ignored"), strings.Index(stderr, "golem: the agent chain failed"); i < 0 || j < 0 || i > j {
				t.Errorf("the problem is not flushed before main's fatal line:\n%s", stderr)
			}
		})
	}
	// A compatible fallback does not make the override apply: the active
	// primary decides. With no config file loaded the repair names none.
	t.Run("compatible fallback, no config file", func(t *testing.T) {
		cfg := &config.Config{
			Providers: map[string]config.ProviderConfig{
				"ol": {APIFormat: "ollama", BaseURL: "http://127.0.0.1:11434"},
				"oc": {APIFormat: "openai-compat", BaseURL: "http://127.0.0.1:8080"},
			},
			Models: map[string]config.ModelConfig{
				"agent-role": {Name: "m", Provider: "ol", Type: "dense", Fallbacks: []string{"fb"}},
				"fb":         {Name: "m2", Provider: "oc", Type: "dense"},
			},
			Defaults: map[string]string{"agent": "agent-role"},
		}
		fp := &fakeProber{}
		res, err := resolveBackend(context.Background(), cfg, backendResolveOpts{flagBaseURL: "http://127.0.0.1:8083", flagSet: true, lookupEnv: noEnv, prober: fp.probe})
		if err != nil || fp.calls != 0 {
			t.Fatalf("resolveBackend = %v, %d probes", err, fp.calls)
		}
		want := []backendIssue{{kind: backendOverrideIgnored, source: "-base-url", useCase: "agent"}}
		if !slices.Equal(res.issues, want) {
			t.Fatalf("issues = %+v, want %+v", res.issues, want)
		}
		const head = "-base-url was ignored: the active primary is not an openai-compat agent provider | Golem uses the configured URLs. | drop -base-url, or set defaults.agent to a role on an openai-compat provider"
		for _, tc := range []struct {
			rf   repairFacts
			want string
		}{
			{repairFacts{configPath: "~/.config/go-llm/models.json"}, head},
			{repairFacts{configPath: "~/proj/models.json", loaded: true}, head + " in ~/proj/models.json"},
		} {
			problems, details := backendProblems(res.issues, tc.rf)
			if len(problems) != 1 || problemText(problems[0]) != tc.want || len(details) != 0 {
				t.Errorf("loaded=%v: problems = %+v, details = %q; want %q", tc.rf.loaded, problems, details, tc.want)
			}
		}
	})
}

// C2 is always a -v detail, whatever the checks. C3 is a problem until the
// active route's check has an outcome for the model (Decision 3): a
// diagnosis says what is wrong, and a pass means the configured URL served
// after all.
func TestDiscoveryOutcomes(t *testing.T) {
	rf := repairFacts{configPath: "~/m.json", loaded: true}
	t.Run("keyed provider", func(t *testing.T) {
		res, err := resolveBackend(context.Background(), keyedConfig("k"), backendResolveOpts{lookupEnv: noEnv,
			prober: (&fakeProber{returnErr: errors.New("MARK down")}).probe})
		if err != nil {
			t.Fatal(err)
		}
		problems, details := backendProblems(res.issues, rf)
		if len(problems) != 0 || !slices.Equal(details, []string{"openai-compat discovery: port scan skipped for llamacpp (it has an api_key)"}) {
			t.Errorf("problems %+v, details %q", problems, details)
		}
		if problems, details := discoveryMisses(res.issues, nil); len(problems)+len(details) != 0 {
			t.Errorf("a scan skip is a discovery miss: %+v, %q", problems, details)
		}
	})
	res, err := resolveBackend(context.Background(), ocConfig("llamacpp", "gemma4:31b", "http://127.0.0.1:8080"), backendResolveOpts{lookupEnv: noEnv,
		prober: (&fakeProber{returnErr: errors.New("no candidate serves: MARK")}).probe})
	if err != nil {
		t.Fatal(err)
	}
	key := provider.ModelKey{Provider: "llamacpp", Model: "gemma4:31b"}
	const problem = "no local openai-compat server served gemma4:31b | Golem uses llamacpp's configured URL. | start the server, or pass -base-url with its address"
	const detail = "openai-compat discovery: no local server served gemma4:31b"
	for _, tc := range []struct {
		name  string
		chain []chainOutcome
		want  string // problemText, or "" for the detail
	}{
		{"no chain check", nil, problem},
		{"a diagnosis", []chainOutcome{{chain: chainAgent, key: key, cause: outcomeLookupFailed}}, ""},
		{"after recovery", []chainOutcome{{chain: chainAgent, key: key, cause: outcomePassed}}, ""},
		{"a deferred check", []chainOutcome{{chain: chainAgent, key: key, cause: outcomeDeferred}}, problem},
		{"another model", []chainOutcome{{chain: chainAgent, key: provider.ModelKey{Provider: "llamacpp", Model: "other"}, cause: outcomeLookupFailed}}, problem},
		{"the dispatch chain", []chainOutcome{{chain: chainDispatch, key: key, cause: outcomeLookupFailed}}, problem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if problems, details := backendProblems(res.issues, rf); len(problems)+len(details) != 0 {
				t.Fatalf("a discovery miss is a chain-free backend issue: %+v, %q", problems, details)
			}
			problems, details := discoveryMisses(res.issues, tc.chain)
			var got []string
			for _, p := range problems {
				got = append(got, problemText(p))
			}
			switch {
			case tc.want != "" && (!slices.Equal(got, []string{tc.want}) || len(details) != 0):
				t.Errorf("problems %q, details %q; want the problem", got, details)
			case tc.want == "" && (len(got) != 0 || !slices.Equal(details, []string{detail})):
				t.Errorf("problems %q, details %q; want the detail", got, details)
			}
		})
	}
}

// bootstrapMarkerCfg is a local agent role on the mock at agentURL and a
// summarize role on provider sum at sumURL.
func bootstrapMarkerCfg(t *testing.T, agentURL, sumURL string) string {
	t.Helper()
	return cfg857(t, prov857("local", agentURL)+","+prov857("sum", sumURL),
		model857("agent", "agent-model", "local", full857)+","+model857("summ", "sum-model", "sum", ""),
		`"agent":"agent","summarize":"summ"`)
}

// C5/C6 (Decision 4): a listing failure is a problem naming the provider's
// purposes, unless that provider's chain entry is itself a lookup failure;
// no server text reaches any line.
func TestBootstrapListingFailure(t *testing.T) {
	spacingEnv(t)
	t.Run("summarize-only provider", func(t *testing.T) {
		for _, verbose := range []bool{false, true} {
			m := newMock857(t, "agent-model")
			bad, hits := markerServer(t)
			args := viewArgs(bootstrapMarkerCfg(t, m.URL, bad.URL), t.TempDir())
			if verbose {
				args = append(args, "-v")
			}
			_, stderr, err := runView(t, "", noHooks, args...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			if hits.Load() == 0 {
				t.Fatal("the summarize provider was never listed")
			}
			att := flat(attentionOf(stderr))
			for _, want := range []string{"sum answered the model list (GET /v1/models) request for provider setup with HTTP 500",
				"Requests for summaries may fail.", "Fix: check that sum is running at http://127.0.0.1:"} {
				if !strings.Contains(att, want) {
					t.Errorf("v=%v: needs attention lacks %q:\n%s", verbose, want, stderr)
				}
			}
			if strings.Contains(stderr, "MARKBODY") || strings.Contains(stderr, "MARKREASON") || strings.Contains(stderr, "providerbootstrap") {
				t.Errorf("v=%v: server text or the legacy line reached stderr:\n%s", verbose, stderr)
			}
		}
	})
	t.Run("agent-chain provider", func(t *testing.T) {
		bad, _ := markerServer(t)
		for _, verbose := range []bool{false, true} {
			stderr := markedRun(t, bad.URL, verbose)
			att := flat(attentionOf(stderr))
			if strings.Count(att, "bad answered the model list") != 1 || strings.Contains(att, "for provider setup") {
				t.Errorf("v=%v: want the chain's entry alone for provider bad:\n%s", verbose, stderr)
			}
			if got := strings.Contains(detailsOf(stderr), "bootstrap: bad: model list (GET /v1/models) at http://127.0.0.1:"); got != verbose {
				t.Errorf("v=%v: bootstrap detail present = %v:\n%s", verbose, got, stderr)
			}
			// With no backend line, the bootstrap detail is the first: the
			// provider details come before the other fixed details.
			if lines := strings.Split(detailsOf(stderr), "\n"); verbose && (len(lines) < 3 || !strings.HasPrefix(lines[1], "bootstrap: bad: ")) {
				t.Errorf("the bootstrap detail is not the first detail:\n%s", stderr)
			}
			if strings.Contains(stderr, "MARKBODY") || strings.Contains(stderr, "MARKREASON") || strings.Contains(stderr, "providerbootstrap") {
				t.Errorf("v=%v: server text or the legacy line reached stderr:\n%s", verbose, stderr)
			}
		}
	})
}

// Dispatch chains count as chains (#857 Decision 4): a -dispatch-role
// provider whose failed check is a lookup failure is main's entry, not a
// second, flushed one.
func TestBootstrapListingDispatchChain(t *testing.T) {
	m := newMock857(t, "agent-model")
	bad, _ := markerServer(t)
	cfg := cfg857(t, prov857("local", m.URL)+","+prov857("dsp", bad.URL),
		model857("agent", "agent-model", "local", full857)+","+model857("analysis", "dispatch-model", "dsp", full857),
		`"agent":"agent","analysis":"analysis"`)
	exit, _, stderr := runMainOutputs(t, viewArgs(cfg, t.TempDir(), "-dispatch", "-dispatch-role", "analysis")...)
	_, fatal, ok := strings.Cut(stderr, "golem: the dispatch chain failed its tool-capability check")
	if exit != 1 || !ok || !strings.Contains(flat(fatal), "dsp answered the model list (GET /v1/models) request for dsp/dispatch-model with HTTP 500") ||
		strings.Contains(stderr, "for provider setup") || strings.Contains(stderr, "MARK") {
		t.Errorf("exit %d; want main's dispatch entry alone:\n%s", exit, stderr)
	}
}

// C4: a provider that could not be registered is a problem naming its entry;
// its cause shows only as safe detail. A destination denial is never a
// warning: providerbootstrap returns it as an error
// (TestNewGatedDenialIsFatalWithZeroRequests), and a startup denial stays
// main's fatal line with no provider problem.
// A bootstrap warning that is not a ProviderWarning is never dropped: it is
// a fixed-sentence problem with no error text.
func TestBootstrapUnknownWarningIsAProblem(t *testing.T) {
	warns := []error{errors.New("MARK unknown")}
	problems, details := bootstrapProblems(bootstrapIssues(warns, func(string) []string { return nil }, nil), nil, repairFacts{configPath: "~/m.json", loaded: true})
	const want = "provider setup reported a problem golem cannot describe | Some requests may fail. | check the providers in ~/m.json, then restart golem"
	if len(problems) != 1 || problemText(problems[0]) != want || problems[0].detail != "" || len(problems[0].reason) != 0 || len(details) != 0 {
		t.Errorf("problems %+v, details %q; want %q", problems, details, want)
	}
}

func TestBootstrapRegisterAndDenial(t *testing.T) {
	warns := []error{&providerbootstrap.ProviderWarning{Provider: "p x", Op: "register", Err: errors.New("MARK duplicate")}}
	problems, details := bootstrapProblems(bootstrapIssues(warns, func(string) []string { return nil }, nil), nil, repairFacts{configPath: "~/m.json", loaded: true})
	const want = `"p x" could not be set up | Requests routed to p x fail. | check "p x"'s entry in ~/m.json`
	if len(problems) != 1 || problemText(problems[0]) != want || problems[0].detail != "" || len(details) != 0 {
		t.Errorf("problems %+v, details %q; want %q", problems, details, want)
	}
	cfg := cfg857(t, prov857("opencode", "https://opencode.invalid/zen/go"), model857("agent", "remote-model", "opencode", full857), `"agent":"agent"`)
	exit, _, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe")...)
	if exit != 2 || !strings.Contains(stderr, "not admitted") || attentionOf(stderr) != "" {
		t.Errorf("exit %d; want 2 and the denial alone:\n%s", exit, stderr)
	}
}

// Review Focus 3: problems recorded before a setup step fails print once, in
// the failure flush, before main's fatal line.
func TestEarlyFailureFlushesRecordedProblems(t *testing.T) {
	t.Run("bootstrap listing, then a failed chain check", func(t *testing.T) {
		m := newMock857(t, "agent-model")
		m.probe = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "MARKBODY", http.StatusInternalServerError)
		}
		bad, _ := markerServer(t)
		cfg := cfg857(t, prov857("local", m.URL)+","+prov857("sum", bad.URL),
			model857("agent", "agent-model", "local", "")+","+model857("summ", "sum-model", "sum", ""),
			`"agent":"agent","summarize":"summ"`)
		args := dropFlags(viewArgs(cfg, t.TempDir()), "-no-cap-probe")
		exit, _, stderr := runMainEnv(t, nil, args...)
		if exit != 1 {
			t.Fatalf("exit = %d, want 1:\n%s", exit, stderr)
		}
		headline := "sum answered the model list (GET /v1/models) request for provider setup with HTTP 500"
		flushed, fatal, ok := strings.Cut(stderr, "golem: the agent chain failed its tool-capability check")
		if !ok || strings.Count(flat(flushed), headline) != 1 || strings.Contains(fatal, "sum answered") {
			t.Errorf("the bootstrap problem is not flushed once before the fatal line:\n%s", stderr)
		}
		for _, marker := range []string{"MARKBODY", "MARKREASON", "providerbootstrap"} {
			if strings.Contains(stderr, marker) {
				t.Errorf("stderr carries %q:\n%s", marker, stderr)
			}
		}
	})
	// Review Focus 3: a flag -p ignored, recorded before an MCP server -p
	// refuses, is flushed once before main's fatal line; the record and the
	// per-alias line keep their bytes.
	t.Run("ignored flag, then a refused MCP server", func(t *testing.T) {
		config, root := writeRunLifecycleConfig(t)
		f := newTrustHTTPFixture(t)
		exit, stdout, stderr := runMainEnv(t, nil, "-config", config, "-root", root, "-no-probe", "-no-cap-probe", "-no-git-context",
			"-no-project-context", "-no-rag", "-p", "hi", "-allow-write", "-output-format", "json", "-mcp-http", "fs="+f.url)
		if exit != 1 || stdout != mcpUntrustedRecord {
			t.Fatalf("exit %d, stdout %q:\n%s", exit, stdout, stderr)
		}
		entry := "-allow-write was ignored: -p cannot ask for approval"
		flushed, fatal, ok := strings.Cut(stderr, "golem: MCP catalog admission failed")
		if !ok || strings.Count(flat(flushed), entry) != 1 || strings.Contains(fatal, entry) ||
			!strings.Contains(flushed, "warning: mcp: server \"fs\": pin_missing") {
			t.Errorf("the -allow-write entry is not flushed once before the fatal line:\n%s", stderr)
		}
	})
	// Problems conclusive before the chain check are recorded before it, so
	// a check that fails flushes them once, ahead of main's fatal line: the
	// automatic index's data-directory problem, -progressive's missing
	// summarize route, and -grounding under -no-rag.
	t.Run("problems known before the check", func(t *testing.T) {
		m := newMock857(t, "agent-model", "embed-model")
		cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", weak857)+
			`,"embedding":{"name":"embed-model","provider":"local","type":"embedding","dimensions":768,"capabilities":["embed"]}`,
			`"agent":"agent","embedding":"embedding"`)
		for _, tc := range []struct {
			name  string
			args  func(root string) []string
			env   func(root string) []string
			entry string
		}{
			{"automatic index", func(root string) []string { return dropFlags(viewArgs(cfg, root, "-profile", "trusted"), "-no-rag") },
				func(root string) []string { return []string{"XDG_DATA_HOME=" + filepath.Join(root, "data")} },
				"Off: the automatic workspace index."},
			{"-progressive", func(root string) []string {
				return dropFlags(viewArgs(cfg, root, "-progressive"), "-no-rag", "-no-auto-index")
			}, nil, "-progressive is partial: no summarize model is configured"},
			{"-grounding -no-rag", func(root string) []string { return viewArgs(cfg, root, "-grounding") }, nil,
				"-grounding had no effect: retrieval is off"},
			// Store paths and flag values settle before any store opens.
			{"invalid -session", func(root string) []string {
				return dropFlags(viewArgs(cfg, root, "-session", "bad id!"), "-no-session")
			}, nil, `-session "bad id!" is not a valid session id`},
			{"session data directory", func(root string) []string { return dropFlags(viewArgs(cfg, root), "-no-session") },
				func(root string) []string { return []string{"XDG_DATA_HOME=" + filepath.Join(root, "data")} },
				"Off: saved sessions."},
			{"memory data directory", func(root string) []string { return dropFlags(viewArgs(cfg, root), "-no-memory") },
				func(root string) []string { return []string{"XDG_DATA_HOME=" + filepath.Join(root, "data")} },
				"Off: memory."},
			{"feedback data directory", func(root string) []string { return dropFlags(viewArgs(cfg, root, "-feedback"), "-no-rag") },
				func(root string) []string { return []string{"XDG_DATA_HOME=" + filepath.Join(root, "data")} },
				"Off: behavioral feedback"},
			{"-feedback-db inside the workspace", func(root string) []string {
				return dropFlags(viewArgs(cfg, root, "-feedback", "-feedback-db", filepath.Join(root, "fb.db")), "-no-rag")
			}, nil, "-feedback-db must name a file outside the workspace"},
			{"-feedback-db unusable", func(root string) []string {
				return dropFlags(viewArgs(cfg, root, "-feedback", "-feedback-db", ":memory:"), "-no-rag")
			}, nil, "behavioral feedback is off: -feedback-db could not be used"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				var env []string
				if tc.env != nil {
					env = tc.env(root)
				}
				exit, _, stderr := runMainEnv(t, env, tc.args(root)...)
				flushed, fatal, ok := strings.Cut(stderr, "golem: the agent chain failed its tool-capability check")
				if exit != 1 || !ok || strings.Count(flat(flushed), tc.entry) != 1 || strings.Contains(flat(fatal), tc.entry) {
					t.Errorf("exit %d; %q is not flushed once before the fatal line:\n%s", exit, tc.entry, stderr)
				}
			})
		}
	})
	// The failed check's own lookup entry is the one entry: the flush does
	// not repeat the same provider's listing failure (Decision 4).
	t.Run("the failed check is the listing", func(t *testing.T) {
		bad, _ := markerServer(t)
		cfg := cfg857(t, prov857("bad", bad.URL), model857("agent", "agent-model", "bad", full857), `"agent":"agent"`)
		exit, _, stderr := runMainOutputs(t, viewArgs(cfg, t.TempDir())...)
		_, fatal, ok := strings.Cut(stderr, "golem: the agent chain failed its tool-capability check")
		if exit != 1 || !ok || !strings.Contains(flat(fatal), "bad answered the model list (GET /v1/models) request for bad/agent-model") ||
			strings.Contains(stderr, "for provider setup") {
			t.Errorf("exit %d; want main's entry alone:\n%s", exit, stderr)
		}
	})
}

// Decision 4 in /status: a provider's bootstrap listing failure gives way to
// the current selection's lookup entry for that provider, as it gives way to
// the startup check's, so one cause is one entry.
func TestStatusBootstrapListingGivesWayToCheck(t *testing.T) {
	m := newMock857(t, "agent-model")
	bad, _ := markerServer(t)
	cfg := cfg857(t, prov857("local", m.URL)+","+prov857("sum", bad.URL),
		model857("agent", "agent-model", "local", full857)+","+model857("summ", "sum-model", "sum", full857)+","+
			fallbacks857(model857("swing", "sum-model", "sum", full857), "agent"),
		`"agent":"agent","summarize":"summ"`)
	stdout, stderr, err := runView(t, "/model set swing\n/status\n", noHooks, viewArgs(cfg, t.TempDir())...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	const listing, detail = "sum answered the model list (GET /v1/models) request for", "bootstrap: sum: model list (GET /v1/models) at http://127.0.0.1:"
	if got := strings.Count(flat(attentionOf(stderr)), listing); got != 1 {
		t.Fatalf("setup: startup lists the sum listing failure %d times:\n%s", got, stderr)
	}
	// /status after the switch: the check's entry for sum alone, and the
	// listing failure its detail.
	att := flat(attentionOf(stdout))
	if strings.Count(att, listing) != 1 || !strings.Contains(att, listing+" sum/sum-model (primary) with HTTP 500") {
		t.Errorf("/status does not list the sum listing failure once, as the check's entry:\n%s", stdout)
	}
	if strings.Count(stdout, detail) != 1 {
		t.Errorf("/status does not hold the listing failure as one detail:\n%s", stdout)
	}
	// The other way: a startup check explained the listing failure, the
	// switch leaves it unexplained, so /status lists it as a problem and not
	// also as the startup detail.
	cfg = cfg857(t, prov857("local", m.URL)+","+prov857("sum", bad.URL),
		model857("agent", "agent-model", "local", full857)+","+model857("summ", "sum-model", "sum", full857)+","+
			fallbacks857(model857("swing", "sum-model", "sum", full857), "agent"),
		`"agent":"swing","summarize":"summ"`)
	stdout, stderr, err = runView(t, "/model set agent\n/status\n", noHooks, append(viewArgs(cfg, t.TempDir()), "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if strings.Count(flat(attentionOf(stderr)), listing+" provider setup") != 0 || strings.Count(detailsOf(stderr), detail) != 1 {
		t.Fatalf("setup: startup does not hold the listing failure as a detail alone:\n%s", stderr)
	}
	if att := flat(attentionOf(stdout)); strings.Count(att, listing) != 1 || !strings.Contains(att, listing+" provider setup with HTTP 500") || strings.Contains(stdout, detail) {
		t.Errorf("/status does not list the listing failure once, as a problem:\n%s", stdout)
	}
}

// Decision 4 with a passing -dispatch-role check: its lookup entry for a
// provider is the one entry, and the bootstrap listing failure its detail.
func TestBootstrapListingPassingDispatchChain(t *testing.T) {
	m := newMock857(t, "agent-model")
	bad, _ := markerServer(t)
	cfg := cfg857(t, prov857("local", m.URL)+","+prov857("dsp", bad.URL),
		model857("agent", "agent-model", "local", full857)+","+fallbacks857(model857("analysis", "dispatch-model", "dsp", full857), "agent"),
		`"agent":"agent","analysis":"analysis"`)
	_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir(), "-dispatch", "-dispatch-role", "analysis", "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	att := flat(attentionOf(stderr))
	if strings.Count(att, "dsp answered the model list") != 1 || !strings.Contains(att, "dsp answered the model list (GET /v1/models) request for dsp/dispatch-model") ||
		strings.Count(detailsOf(stderr), "bootstrap: dsp: model list") != 1 {
		t.Errorf("want the dispatch check's entry alone and the listing as its detail:\n%s", stderr)
	}
}

// Decision 3 in /status: a discovery that found no server (C3) is weighed
// against the check /status draws, as at startup against the startup check,
// so one cause is one entry or one detail, never both. The miss is seeded on
// the view: real discovery scans fixed localhost ports.
func TestStatusDiscoveryMissFollowsCheck(t *testing.T) {
	const ghost = `"ghost": {"name": "ghost-model", "provider": "primary", "type": "dense", "context_window": 32768,
      "fallbacks": ["agent"], "capabilities": ["chat", "generate", "stream", "tool_call"]}`
	problem := func(m string) string { return "no local openai-compat server served " + m }
	detail := func(m string) string { return "openai-compat discovery: no local server served " + m }
	t.Run("a problem at startup, then a check that diagnoses it", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.addRoles(t, ghost)
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			sess.startup.backendIssues = []backendIssue{{kind: backendNoServer, provider: "primary", model: "ghost-model"}}
			if out := statusOut(t, sess); strings.Count(flat(attentionOf(out)), problem("ghost-model")) != 1 || strings.Contains(out, detail("ghost-model")) {
				t.Fatalf("setup: /status before the switch:\n%s", out)
			}
			if got := slash(t, sess, "/model set ghost"); !strings.Contains(got, "role: ghost\n") {
				t.Fatalf("setup: /model set ghost = %q", got)
			}
			out := statusOut(t, sess)
			if att := flat(attentionOf(out)); strings.Contains(att, problem("ghost-model")) || !strings.Contains(att, "ghost-model") || strings.Count(out, detail("ghost-model")) != 1 {
				t.Errorf("/status after the switch: want the check's entry and the miss as one detail:\n%s", out)
			}
		})
	})
	// A deferred fallback has neither passed its check nor been diagnosed:
	// the miss stays a problem (Decision 3).
	t.Run("a problem at startup, then a check that defers its model", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.addRoles(t, `"lead": {"name": "agent-model-b", "provider": "primary", "type": "dense", "context_window": 8192,
      "fallbacks": ["weak"], "capabilities": ["chat", "generate", "stream", "tool_call"]}`)
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			sess.startup.backendIssues = []backendIssue{{kind: backendNoServer, provider: "primary", model: "weak-model"}}
			sess.selection.resolver = &fakeToolResolver{}
			if got := slash(t, sess, "/model set lead"); !strings.Contains(got, "role: lead\n") {
				t.Fatalf("setup: /model set lead = %q", got)
			}
			if !slices.ContainsFunc(sess.selection.checkOutcomes, func(o chainOutcome) bool {
				return o.key.Model == "weak-model" && o.cause == outcomeDeferred
			}) {
				t.Fatalf("setup: weak-model's check is not deferred: %+v", sess.selection.checkOutcomes)
			}
			out := statusOut(t, sess)
			if strings.Count(flat(attentionOf(out)), problem("weak-model")) != 1 || strings.Contains(out, detail("weak-model")) {
				t.Errorf("/status after the switch: want the miss as one problem and no detail:\n%s", out)
			}
		})
	})
	t.Run("a detail at startup, then a check that leaves it", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			sess.startup.backendIssues = []backendIssue{{kind: backendNoServer, provider: "primary", model: "agent-model"}}
			if out := statusOut(t, sess); strings.Contains(flat(attentionOf(out)), problem("agent-model")) || strings.Count(out, detail("agent-model")) != 1 {
				t.Fatalf("setup: /status before the switch:\n%s", out)
			}
			if got := slash(t, sess, "/model set swap"); !strings.HasPrefix(got, "role: swap\n") {
				t.Fatalf("setup: /model set swap = %q", got)
			}
			out := statusOut(t, sess)
			if strings.Count(flat(attentionOf(out)), problem("agent-model")) != 1 || strings.Contains(out, detail("agent-model")) {
				t.Errorf("/status after the switch: want the miss as one problem and no stale detail:\n%s", out)
			}
		})
	})
}

// The same through the real run: discovery finds no server for the agent
// model (the scan band aimed at a listener this test owns, serving no
// models), the startup check diagnoses that model so the miss is a -v
// detail, and after /model set to another provider /status lists it as one
// problem with no stale detail.
func TestStatusDiscoveryMissThroughRun(t *testing.T) {
	empty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(empty.Close)
	port := empty.Listener.Addr().(*net.TCPAddr).Port
	oldLow, oldHigh := backendScanPortLow, backendScanPortHigh
	backendScanPortLow, backendScanPortHigh = port, port
	t.Cleanup(func() { backendScanPortLow, backendScanPortHigh = oldLow, oldHigh })
	alt := newMock857(t, "alt-model")
	cfg := cfg857(t, prov857("lc", "http://127.0.0.1:1")+","+prov857("alt", alt.URL),
		fallbacks857(model857("agent", "agent-model", "lc", full857), "swap")+","+model857("swap", "alt-model", "alt", full857),
		`"agent":"agent"`)
	stdout, stderr, err := runView(t, "/model set swap\n/status\n", noHooks, append(dropFlags(viewArgs(cfg, t.TempDir()), "-no-probe"), "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	const problem, detail = "no local openai-compat server served agent-model", "openai-compat discovery: no local server served agent-model"
	if strings.Contains(flat(attentionOf(stderr)), problem) || strings.Count(detailsOf(stderr), detail) != 1 {
		t.Fatalf("setup: startup does not hold the miss as one detail:\n%s", stderr)
	}
	if strings.Count(flat(attentionOf(stdout)), problem) != 1 || strings.Contains(stdout, detail) {
		t.Errorf("/status after the switch: want the miss as one problem and no stale detail:\n%s", stdout)
	}
}
