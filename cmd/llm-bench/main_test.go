package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
)

func TestMain(m *testing.M) {
	if os.Getenv("LLM_BENCH_TEST_MAIN") == "1" {
		if to := os.Getenv("LLM_BENCH_TEST_REDIRECT"); to != "" {
			redirectDefaultTransport(to)
		}
		main()
		return
	}
	// Each CLI fixture re-execs this binary. As in cmd/golem, avoid the
	// race runtime's one-second exit sleep in children only. The parent
	// runtime has already read GORACE and keeps its usual exit behaviour.
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

// redirectDefaultTransport makes every request sent through
// http.DefaultTransport go to the server at rawURL instead, keeping its Host
// header. A binary run can then name a hosted -candidate-base-url, whose host
// decides the inferred cache affinity, while only a local fake is contacted.
// The candidate transport falls back to http.DefaultTransport when it has no
// client of its own (candidateHTTPClient).
func redirectDefaultTransport(rawURL string) {
	to, err := url.Parse(rawURL)
	if err != nil {
		panic(err)
	}
	next := http.DefaultTransport
	http.DefaultTransport = redirectTransport{to: to, next: next}
}

type redirectTransport struct {
	to   *url.URL
	next http.RoundTripper
}

func (rt redirectTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = rt.to.Scheme, rt.to.Host
	return rt.next.RoundTrip(r)
}

// TestMainCandidateCacheAffinityReachesRunner covers both Runner literals in
// main: -calibrate-capture and an ordinary run each pass -cache-affinity, so
// with opencode on a loopback server (which infers none) the session header
// still reaches the wire.
func TestMainCandidateCacheAffinityReachesRunner(t *testing.T) {
	t.Parallel()
	for name, mode := range map[string][]string{
		"ordinary":          {"-scorer", "exact-match", "-judge-cache", "", "-report", "report.md"},
		"calibrate-capture": {"-calibrate-capture", "-labels-out", "artifacts.jsonl"},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var sessions []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				sessions = append(sessions, r.Header.Get("x-opencode-session"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"c","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"smoke-ok"},"finish_reason":"stop"}],` +
					`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
			}))
			defer srv.Close()
			dir := t.TempDir()
			args := []string{"-traces", "testdata/smoke/minimal.json", "-models", "openai-compat/fake", "-candidate-base-url", srv.URL,
				"-cache-affinity", "opencode", "-candidate-session-id", "llmb-runner"}
			for _, a := range mode {
				if strings.HasSuffix(a, ".md") || strings.HasSuffix(a, ".jsonl") {
					a = filepath.Join(dir, a) // output paths land in the test's temp dir
				}
				args = append(args, a)
			}
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("llm-bench %s failed: %v\n%s", name, err, out)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(sessions) == 0 {
				t.Fatal("the candidate server saw no request")
			}
			for i, s := range sessions {
				if s != "llmb-runner" {
					t.Errorf("request %d x-opencode-session = %q, want %q", i, s, "llmb-runner")
				}
			}
		})
	}
}

func TestMainManualScorerUsesLabelsFlag(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message": map[string]string{
				"role":    "assistant",
				"content": "smoke-ok",
			},
			"done":              true,
			"prompt_eval_count": 1,
			"eval_count":        1,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	labels := filepath.Join(dir, "labels.jsonl")
	if err := writeJSONL(labels, []any{
		Label{TraceID: "smoke-minimal-001", CandidateModel: "fake", ExpectedAnswerQuality: 1.0},
	}); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "report.md")

	cmd := exec.Command(os.Args[0],
		"-traces", "testdata/smoke/minimal.json",
		"-models", "fake",
		"-scorer", "manual",
		"-labels", labels,
		"-ollama-url", server.URL,
		"-judge-cache", "",
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -scorer manual failed: %v\n%s", err, out)
	}
	reportBytes, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(reportBytes), "manual-label") {
		t.Fatalf("report did not include manual scorer notes:\n%s", reportBytes)
	}
}

func TestMainPairedReportEndToEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	labelsPath := filepath.Join(dir, "labels.jsonl")
	reportPath := filepath.Join(dir, "report.md")

	a1A, l1A := labeledArtifact("t1", "ollama/a", "x", 1.0, "keith")
	a1B, l1B := labeledArtifact("t1", "ollama/b", "x", 0.0, "keith")
	if err := writeJSONL(artsPath, []any{a1A, a1B}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONL(labelsPath, []any{l1A, l1B}); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-paired-report",
		"-labels", labelsPath,
		"-artifacts", artsPath,
		"-baseline", "ollama/a",
		"-report", reportPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -paired-report failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	for _, want := range []string{
		"Quality by model (paired-complete)",
		"Model vs baseline (ollama/a)",
		"Bootstrap: seed=1, n=10000",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("paired report missing %q:\n%s", want, body)
		}
	}
}

func TestMainDiscriminationReportEndToEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	labelsPath := filepath.Join(dir, "labels.jsonl")
	manifestPath := filepath.Join(dir, "manifest.jsonl")
	reportPath := filepath.Join(dir, "report.md")
	discriminatorsPath := filepath.Join(dir, "discriminators.jsonl")

	arts := []Artifact{
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/gemma4:31b"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3-coder-next:latest"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3.6:35b-a3b"),
		mkArtifact(t, "r2c-subtle-correctness-01", "openai-compat/glm-5.1"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3:8b"),
	}
	writeArtifactsJSONL(t, artsPath, arts)
	writeDiscriminationLabelsJSONL(t, labelsPath, arts, []float64{1.0, 0.5, 0.5, 0.5, 0.0})
	if err := writeManifest(manifestPath, Manifest{Entries: []ManifestEntry{
		{TraceID: "r2c-subtle-correctness-01", Partition: PartitionChallenge, Category: "subtle-correctness", Source: "round2-challenge", AllowedAsModelEvidence: true},
	}}); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-discrimination-report",
		"-labels", labelsPath,
		"-artifacts", artsPath,
		"-corpus-manifest", manifestPath,
		"-top-models", "ollama/gemma4:31b,ollama/qwen3-coder-next:latest,ollama/qwen3.6:35b-a3b,openai-compat/glm-5.1",
		"-floor-model", "ollama/qwen3:8b",
		"-discriminator-manifest-out", discriminatorsPath,
		"-report", reportPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -discrimination-report failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	for _, want := range []string{
		"valid-discriminator",
		"K-gate (spec §9.2): N/A — no round3-challenge stratum present",
		"Derived manifest note: contains every valid-discriminator trace across all reported sources",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("discrimination report missing %q:\n%s", want, body)
		}
	}
	derived, err := loadManifest(discriminatorsPath)
	if err != nil {
		t.Fatalf("derived manifest must load: %v", err)
	}
	if len(derived.Entries) != 1 || derived.Entries[0].TraceID != "r2c-subtle-correctness-01" {
		t.Fatalf("derived manifest = %+v; want the valid discriminator", derived.Entries)
	}
}

// TestMainDiscriminationReportWarnsOnIgnoredCorpusSources: -corpus-sources is a
// no-op in discrimination mode (all strata are classified). Passing it must warn
// rather than silently ignore the flag.
func TestMainDiscriminationReportWarnsOnIgnoredCorpusSources(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	labelsPath := filepath.Join(dir, "labels.jsonl")
	manifestPath := filepath.Join(dir, "manifest.jsonl")
	reportPath := filepath.Join(dir, "report.md")

	arts := []Artifact{
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/gemma4:31b"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3-coder-next:latest"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3.6:35b-a3b"),
		mkArtifact(t, "r2c-subtle-correctness-01", "openai-compat/glm-5.1"),
		mkArtifact(t, "r2c-subtle-correctness-01", "ollama/qwen3:8b"),
	}
	writeArtifactsJSONL(t, artsPath, arts)
	writeDiscriminationLabelsJSONL(t, labelsPath, arts, []float64{1.0, 0.5, 0.5, 0.5, 0.0})
	if err := writeManifest(manifestPath, Manifest{Entries: []ManifestEntry{
		{TraceID: "r2c-subtle-correctness-01", Partition: PartitionChallenge, Category: "subtle-correctness", Source: "round2-challenge", AllowedAsModelEvidence: true},
	}}); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-discrimination-report",
		"-labels", labelsPath,
		"-artifacts", artsPath,
		"-corpus-manifest", manifestPath,
		"-corpus-sources", "round3-challenge",
		"-top-models", "ollama/gemma4:31b,ollama/qwen3-coder-next:latest,ollama/qwen3.6:35b-a3b,openai-compat/glm-5.1",
		"-floor-model", "ollama/qwen3:8b",
		"-report", reportPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -discrimination-report failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ignoring -corpus-sources") {
		t.Fatalf("discrimination mode must warn that -corpus-sources is ignored:\n%s", out)
	}
}

func TestMainCorpusManifestPartitionsReport(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":           map[string]string{"role": "assistant", "content": "smoke-ok"},
			"done":              true,
			"prompt_eval_count": 1,
			"eval_count":        1,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	manifest := filepath.Join(dir, "manifest.jsonl")
	if err := writeManifest(manifest, Manifest{Entries: []ManifestEntry{
		{TraceID: "smoke-minimal-001", Partition: PartitionNatural, Category: "chat", AllowedAsModelEvidence: true},
	}}); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "report.md")

	cmd := exec.Command(os.Args[0],
		"-traces", "testdata/smoke/minimal.json",
		"-models", "fake",
		"-scorer", "exact-match",
		"-corpus-manifest", manifest,
		"-ollama-url", server.URL,
		"-judge-cache", "",
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -corpus-manifest failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	for _, want := range []string{"## Corpus composition", "## Quality by model — by partition", "### natural"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("corpus report missing %q:\n%s", want, body)
		}
	}
}

func TestMainEmitsToolUseSubsetSection(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":           map[string]string{"role": "assistant", "content": "smoke-ok"},
			"done":              true,
			"prompt_eval_count": 1,
			"eval_count":        1,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	report := filepath.Join(dir, "report.md")
	cmd := exec.Command(os.Args[0],
		"-traces", "testdata/smoke/minimal.json",
		"-models", "fake",
		"-scorer", "exact-match",
		"-ollama-url", server.URL,
		"-judge-cache", "",
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench run failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	// The smoke trace expects no tool calls, so the subset has 0 expected pairs
	// and the claim is insufficient — but the section must still be emitted.
	// The mock reports eval_count/prompt_eval_count, so the token breakdown must
	// isolate gen vs prompt-eval (not just a combined total).
	for _, want := range []string{
		"## Tool-use (expected-tool-call subset)", "expected-tool-call pairs",
		"## Token breakdown (gen vs prompt-eval)",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("report missing %q:\n%s", want, body)
		}
	}
}

func TestMainOpenAICompatCandidateEndToEnd(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl-test",
			"model":"served",
			"choices":[{
				"index":0,
				"message":{"role":"assistant","content":"smoke-ok"},
				"finish_reason":"stop"
			}],
			"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}
		}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	report := filepath.Join(dir, "report.md")
	cmd := exec.Command(os.Args[0],
		"-traces", "testdata/smoke/minimal.json",
		"-models", "openai-compat/fake",
		"-candidate-base-url", srv.URL,
		"-candidate-api-key", "flag-key",
		"-scorer", "exact-match",
		"-judge-cache", "",
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench openai-compat candidate failed: %v\n%s", err, out)
	}
	if gotAuth != "Bearer flag-key" {
		t.Fatalf("Authorization = %q; want Bearer flag-key", gotAuth)
	}
	body, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(body), "openai-compat/fake") {
		t.Fatalf("report missing candidate model:\n%s", body)
	}
	if !strings.Contains(string(body), "Candidate providers") {
		t.Fatalf("report missing candidate provider provenance:\n%s", body)
	}
}

func TestMainFIMLatencyEndToEnd(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      "fake",
			"response":   "  return a + b",
			"done":       true,
			"eval_count": 5,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	casePath := filepath.Join(dir, "c1.json")
	if err := os.WriteFile(casePath, []byte(`{"id":"c1","prefix":"func add(a,b int) int {\n","suffix":"\n}"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "fim.md")
	cmd := exec.Command(os.Args[0],
		"-fim-latency",
		"-fim-cases", casePath,
		"-models", "fake",
		"-ollama-url", server.URL,
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -fim-latency failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	for _, want := range []string{"FIM / inline-completion latency", "separate from chat", "## FIM latency by model"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("FIM report missing %q:\n%s", want, body)
		}
	}
}

func TestMainFIMLatencyRejectsOpenAICompatCandidate(t *testing.T) {
	dir := t.TempDir()
	casePath := filepath.Join(dir, "case.json")
	if err := os.WriteFile(casePath, []byte(`{"id":"c1","prefix":"package main\n","suffix":"\n"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0],
		"-fim-latency",
		"-fim-cases", casePath,
		"-models", "openai-compat/fake",
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("llm-bench -fim-latency unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(string(out), "-fim-latency supports only ollama candidates") {
		t.Fatalf("error missing FIM provider guard:\n%s", out)
	}
}

func TestMainFIMLatencyUsesTimeoutFlag(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			http.NotFound(w, r)
			return
		}
		time.Sleep(200 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":      "fake",
			"response":   "late",
			"done":       true,
			"eval_count": 1,
		})
	}))
	defer server.Close()

	dir := t.TempDir()
	casePath := filepath.Join(dir, "c1.json")
	if err := os.WriteFile(casePath, []byte(`{"id":"c1","prefix":"func add(a,b int) int {\n","suffix":"\n}"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "fim.md")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0],
		"-fim-latency",
		"-fim-cases", casePath,
		"-models", "fake",
		"-ollama-url", server.URL,
		"-timeout", "20ms",
		"-fim-warmup=false",
		"-report", report,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("llm-bench -fim-latency ignored -timeout and was killed by test deadline: %v\n%s", ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("llm-bench -fim-latency failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(body), "| fake | n/a | n/a | 0 | 1/1 |") {
		t.Fatalf("FIM report should record the timed-out generation as a failure:\n%s", body)
	}
}

// TestRunManualReport_EmptySelectionErrorNamesSelection: an unknown
// -corpus-sources (or any selection that matches nothing) fails loud, but the
// error must name the selection so the operator can spot the typo instead of
// guessing why the report is empty.
func TestRunManualReport_EmptySelectionErrorNamesSelection(t *testing.T) {
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	a := testCalibrationArtifact("nat-row", "answer")
	if err := writeJSONL(artsPath, []any{a}); err != nil {
		t.Fatal(err)
	}
	labelsPath := filepath.Join(dir, "labels.jsonl")
	if err := writeJSONL(labelsPath, []any{
		Label{TraceID: "nat-row", CandidateModel: "ollama/c", ArtifactHash: a.ArtifactHash, ExpectedAnswerQuality: 1.0},
	}); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Entries: []ManifestEntry{
		{TraceID: "nat-row", Partition: PartitionNatural, Category: "chat", Source: "round1", AllowedAsModelEvidence: true},
	}}
	filter := &corpusFilter{Manifest: m, Selection: corpusSelection{Sources: []string{"bogus-source"}}}

	_, err := runManualReport(context.Background(), labelsPath, artsPath, filter)
	if err == nil {
		t.Fatal("want error when the selection matches no labeled artifacts; got nil")
	}
	if !strings.Contains(err.Error(), "bogus-source") {
		t.Fatalf("empty-selection error must name the offending selection; got %q", err)
	}
}

func TestOfflineCorpusFilter_NilWhenNoManifestPath(t *testing.T) {
	f, err := offlineCorpusFilter("", "", "", "", false)
	if err != nil || f != nil {
		t.Fatalf("offlineCorpusFilter(no manifest) = (%v, %v); want (nil, nil)", f, err)
	}
}

func TestOfflineCorpusFilter_LoadsManifestAndSelection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.jsonl")
	if err := writeManifest(path, sampleCorpusManifest()); err != nil {
		t.Fatal(err)
	}
	f, err := offlineCorpusFilter(path, "challenge", "", "", true)
	if err != nil {
		t.Fatalf("offlineCorpusFilter: %v", err)
	}
	if f == nil || len(f.Manifest.Entries) != 3 {
		t.Fatalf("filter = %+v; want loaded manifest with 3 entries", f)
	}
	if len(f.Selection.Partitions) != 1 || f.Selection.Partitions[0] != PartitionChallenge || !f.Selection.OnlyModelEvidence {
		t.Fatalf("selection = %+v; want challenge + only-evidence", f.Selection)
	}
}

// TestMainManualReportHonorsCorpusManifest drives -manual-report through main()
// with a manifest that flags one natural (evidence) row and one canary
// judge-validation (non-evidence) row. With -corpus-only-evidence the canary
// must not appear in the report — the CLI dispatch must build and thread the
// filter (R-C1 lived in CLI mode dispatch, not only the pure helper).
func TestMainManualReportHonorsCorpusManifest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	labelsPath := filepath.Join(dir, "labels.jsonl")
	manifestPath := filepath.Join(dir, "manifest.jsonl")
	reportPath := filepath.Join(dir, "report.md")

	nat := testCalibrationArtifact("nat-row", "natural answer")
	canary := testCalibrationArtifact("canary-row", "canary answer")
	if err := writeJSONL(artsPath, []any{nat, canary}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONL(labelsPath, []any{
		Label{TraceID: "nat-row", CandidateModel: "ollama/c", ArtifactHash: nat.ArtifactHash, ExpectedAnswerQuality: 1.0},
		Label{TraceID: "canary-row", CandidateModel: "ollama/c", ArtifactHash: canary.ArtifactHash, ExpectedAnswerQuality: 0.0},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(manifestPath, Manifest{Entries: []ManifestEntry{
		{TraceID: "nat-row", Partition: PartitionNatural, Category: "chat", AllowedAsModelEvidence: true},
		{TraceID: "canary-row", Partition: PartitionJudgeValidation, Category: "tool-canary", AllowedAsModelEvidence: false},
	}}); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-manual-report",
		"-labels", labelsPath,
		"-artifacts", artsPath,
		"-corpus-manifest", manifestPath,
		"-corpus-only-evidence",
		"-report", reportPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -manual-report -corpus-manifest failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if strings.Contains(string(body), "canary") {
		t.Fatalf("canary (judge-validation, non-evidence) leaked into the manual report:\n%s", body)
	}
}

// TestMainPairedReportHonorsCorpusManifest drives -paired-report through main()
// with -corpus-partitions challenge so only the challenge trace survives. The
// completeness header must read "1 of 1" and the natural trace must not appear.
func TestMainPairedReportHonorsCorpusManifest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	labelsPath := filepath.Join(dir, "labels.jsonl")
	manifestPath := filepath.Join(dir, "manifest.jsonl")
	reportPath := filepath.Join(dir, "report.md")

	nat := testCalibrationArtifact("nat1", "natural answer")
	nat.CandidateModel = "ollama/gemma4:31b"
	nat.ArtifactHash = artifactHash(nat)
	chal := testCalibrationArtifact("r2c-fabrication-01", "challenge answer")
	chal.CandidateModel = "ollama/gemma4:31b"
	chal.ArtifactHash = artifactHash(chal)
	if err := writeJSONL(artsPath, []any{nat, chal}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONL(labelsPath, []any{
		Label{ArtifactHash: nat.ArtifactHash, ExpectedAnswerQuality: 1.0},
		Label{ArtifactHash: chal.ArtifactHash, ExpectedAnswerQuality: 0.0},
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeManifest(manifestPath, Manifest{Entries: []ManifestEntry{
		{TraceID: "nat1", Partition: PartitionNatural, Category: "chat", AllowedAsModelEvidence: true},
		{TraceID: "r2c-fabrication-01", Partition: PartitionChallenge, Category: "fabrication", AllowedAsModelEvidence: true},
	}}); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-paired-report",
		"-labels", labelsPath,
		"-artifacts", artsPath,
		"-corpus-manifest", manifestPath,
		"-corpus-partitions", "challenge",
		"-report", reportPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("llm-bench -paired-report -corpus-manifest failed: %v\n%s", err, out)
	}
	body, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	if !strings.Contains(string(body), "Paired-complete traces: 1 of 1") {
		t.Fatalf("paired report did not restrict to exactly the challenge trace:\n%s", body)
	}
	if strings.Contains(string(body), "nat1") {
		t.Fatalf("natural trace leaked into the challenge-only paired report:\n%s", body)
	}
}

// TestMainBlindIngestRequiresExplicitLabelsOutWithCustomArtifacts: even when
// -artifacts points at a custom Round-2 artifact file, the default -labels-out
// path is still the calibrate-capture artifacts path and must not be used for
// blind labels.
func TestMainBlindIngestRequiresExplicitLabelsOutWithCustomArtifacts(t *testing.T) {
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.round2.jsonl")
	a := testCalibrationArtifact("t1", "ans")
	a.ArtifactHash = artifactHash(a)
	if err := writeJSONL(artsPath, []any{a}); err != nil {
		t.Fatal(err)
	}
	wsPath := filepath.Join(dir, "worksheet.txt")
	worksheet := fillScores(mustRenderBlind(t, []Artifact{a}, 0), map[string]string{a.ArtifactHash: "1"})
	if err := os.WriteFile(wsPath, []byte(worksheet), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-blind-ingest",
		"-worksheet", wsPath,
		"-artifacts", artsPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("blind-ingest accepted omitted -labels-out with custom artifacts:\n%s", out)
	}
	if !strings.Contains(string(out), "explicit -labels-out") {
		t.Fatalf("unexpected failure output:\n%s", out)
	}
}

// TestMainBlindIngestRejectsCleanedPathCollision: a -labels-out that aliases
// -artifacts through a "./" spelling must still be rejected — the guard
// compares cleaned paths, not raw flag strings.
func TestMainBlindIngestRejectsCleanedPathCollision(t *testing.T) {
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	a := testCalibrationArtifact("t1", "ans")
	a.ArtifactHash = artifactHash(a)
	if err := writeJSONL(artsPath, []any{a}); err != nil {
		t.Fatal(err)
	}
	wsPath := filepath.Join(dir, "worksheet.txt")
	if err := os.WriteFile(wsPath, []byte(mustRenderBlind(t, []Artifact{a}, 0)), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-blind-ingest",
		"-worksheet", wsPath,
		"-artifacts", artsPath,
		"-labels-out", dir+"/./artifacts.jsonl",
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("blind-ingest accepted -labels-out aliasing -artifacts via ./ spelling:\n%s", out)
	}
	if !strings.Contains(string(out), "differs from -artifacts") {
		t.Fatalf("unexpected failure output:\n%s", out)
	}
}

// TestMainBlindIngestRejectsSameFileViaSymlink: cleaned-string equality
// misses symlinks (and APFS case-insensitivity); a -labels-out that is a
// symlink to -artifacts must be rejected by the os.SameFile backstop.
func TestMainBlindIngestRejectsSameFileViaSymlink(t *testing.T) {
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	a := testCalibrationArtifact("t1", "ans")
	a.ArtifactHash = artifactHash(a)
	if err := writeJSONL(artsPath, []any{a}); err != nil {
		t.Fatal(err)
	}
	wsPath := filepath.Join(dir, "worksheet.txt")
	if err := os.WriteFile(wsPath, []byte(mustRenderBlind(t, []Artifact{a}, 0)), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "labels-link.jsonl")
	if err := os.Symlink(artsPath, linkPath); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	cmd := exec.Command(os.Args[0],
		"-blind-ingest",
		"-worksheet", wsPath,
		"-artifacts", artsPath,
		"-labels-out", linkPath,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("blind-ingest accepted -labels-out symlinked to -artifacts:\n%s", out)
	}
	if !strings.Contains(string(out), "same file as -artifacts") {
		t.Fatalf("unexpected failure output:\n%s", out)
	}
}

// TestMainBlindIngestRejectsFullyUnscoredWorksheet: ingesting a worksheet with
// zero scored blocks is a labeler error and must not truncate an existing
// labels file to empty.
func TestMainBlindIngestRejectsFullyUnscoredWorksheet(t *testing.T) {
	dir := t.TempDir()
	artsPath := filepath.Join(dir, "artifacts.jsonl")
	a := testCalibrationArtifact("t1", "ans")
	a.ArtifactHash = artifactHash(a)
	if err := writeJSONL(artsPath, []any{a}); err != nil {
		t.Fatal(err)
	}
	wsPath := filepath.Join(dir, "worksheet.txt")
	if err := os.WriteFile(wsPath, []byte(mustRenderBlind(t, []Artifact{a}, 0)), 0o600); err != nil {
		t.Fatal(err)
	}
	labelsOut := filepath.Join(dir, "labels.jsonl")
	if err := os.WriteFile(labelsOut, []byte("{\"trace_id\":\"prior\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0],
		"-blind-ingest",
		"-worksheet", wsPath,
		"-artifacts", artsPath,
		"-labels-out", labelsOut,
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("blind-ingest accepted a fully unscored worksheet:\n%s", out)
	}
	if !strings.Contains(string(out), "no scored blocks") {
		t.Fatalf("unexpected failure output:\n%s", out)
	}
	body, rerr := os.ReadFile(labelsOut)
	if rerr != nil || len(body) == 0 {
		t.Fatalf("pre-existing labels file was clobbered: err=%v len=%d", rerr, len(body))
	}
}

func TestResolveToolSchemaSourceStdio(t *testing.T) {
	src, err := resolveToolSchemaSource("echo mock-server", "")
	if err != nil {
		t.Fatalf("resolveToolSchemaSource: %v", err)
	}
	if src == nil {
		t.Fatalf("nil source for non-empty stdio command")
	}
}

func TestResolveToolSchemaSourceHTTP(t *testing.T) {
	src, err := resolveToolSchemaSource("", "http://localhost:9999")
	if err != nil {
		t.Fatalf("resolveToolSchemaSource: %v", err)
	}
	if src == nil {
		t.Fatalf("nil source for non-empty http endpoint")
	}
}

func TestResolveToolSchemaSourceMutuallyExclusive(t *testing.T) {
	_, err := resolveToolSchemaSource("echo a", "http://x")
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("want mutex error; got %v", err)
	}
}

func TestResolveToolSchemaSourceBothEmptyIsNil(t *testing.T) {
	src, err := resolveToolSchemaSource("", "")
	if err != nil {
		t.Fatalf("resolveToolSchemaSource(empty): %v", err)
	}
	if src != nil {
		t.Fatalf("want nil source when no transport configured; got %T", src)
	}
}

func TestResolveJudgeTransportConfig_APIKeyFlagWins(t *testing.T) {
	cfg := resolveJudgeTransportConfig("openai-compat", " https://api.example.com ", "flag-key", func(string) string { return "env-key" })
	if cfg.apiKey != "flag-key" {
		t.Fatalf("apiKey = %q; want flag-key (flag overrides env)", cfg.apiKey)
	}
	if cfg.baseURL != "https://api.example.com" {
		t.Fatalf("baseURL = %q; want trimmed value", cfg.baseURL)
	}
	if cfg.transport != "openai-compat" {
		t.Fatalf("transport = %q; want openai-compat", cfg.transport)
	}
}

func TestResolveJudgeTransportConfig_APIKeyEnvFallback(t *testing.T) {
	calls := 0
	cfg := resolveJudgeTransportConfig("openai-compat", "https://x", "", func(name string) string {
		calls++
		if name != judgeAPIKeyEnvVar {
			t.Errorf("looked up %q; want %q", name, judgeAPIKeyEnvVar)
		}
		return "env-key"
	})
	if cfg.apiKey != "env-key" {
		t.Fatalf("apiKey = %q; want env-key fallback", cfg.apiKey)
	}
	if calls != 1 {
		t.Fatalf("env lookups = %d; want exactly 1", calls)
	}
}

func TestResolveCandidateTransportConfig_APIKeyFlagWins(t *testing.T) {
	cfg := resolveCandidateTransportConfig(" https://api.example.com ", "flag-key", func(string) string { return "env-key" })
	if cfg.apiKey != "flag-key" {
		t.Fatalf("apiKey = %q; want flag-key (flag overrides env)", cfg.apiKey)
	}
	if cfg.baseURL != "https://api.example.com" {
		t.Fatalf("baseURL = %q; want trimmed value", cfg.baseURL)
	}
}

func TestResolveCandidateTransportConfig_APIKeyEnvFallback(t *testing.T) {
	calls := 0
	cfg := resolveCandidateTransportConfig("https://x", "", func(name string) string {
		calls++
		if name != candidateAPIKeyEnvVar {
			t.Errorf("looked up %q; want %q", name, candidateAPIKeyEnvVar)
		}
		return "env-key"
	})
	if cfg.apiKey != "env-key" {
		t.Fatalf("apiKey = %q; want env-key fallback", cfg.apiKey)
	}
	if calls != 1 {
		t.Fatalf("env lookups = %d; want exactly 1", calls)
	}
}

func TestCaptureSampleAndLimitMutuallyExclusive(t *testing.T) {
	if err := validateCaptureSampleAndLimit(10, "n=20"); err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("want mutex error; got %v", err)
	}
}

func TestResolveCaptureSampleParsesValidSpec(t *testing.T) {
	spec, err := resolveCaptureSample("n=10,stratify=token-length")
	if err != nil {
		t.Fatalf("resolveCaptureSample: %v", err)
	}
	if spec == nil || spec.N != 10 {
		t.Fatalf("spec=%+v; want N=10", spec)
	}
}

func TestResolveCaptureSampleEmptyReturnsNil(t *testing.T) {
	spec, err := resolveCaptureSample("")
	if err != nil {
		t.Fatalf("resolveCaptureSample(empty): %v", err)
	}
	if spec != nil {
		t.Fatalf("want nil spec for empty input; got %+v", spec)
	}
}

func TestOfflineCorpusFilter_PassesSourcesThrough(t *testing.T) {
	dir := t.TempDir()
	mPath := filepath.Join(dir, "m.jsonl")
	if err := writeManifest(mPath, Manifest{Entries: []ManifestEntry{
		{TraceID: "a", Partition: PartitionChallenge, Category: "type-semantics", Source: "round3-challenge", AllowedAsModelEvidence: true},
		{TraceID: "b", Partition: PartitionChallenge, Category: "fabrication", Source: "round2-challenge", AllowedAsModelEvidence: true},
	}}); err != nil {
		t.Fatal(err)
	}
	filter, err := offlineCorpusFilter(mPath, "", "", "round3-challenge", false)
	if err != nil {
		t.Fatalf("offlineCorpusFilter: %v", err)
	}
	if got := filter.Selection.Sources; !reflect.DeepEqual(got, []string{"round3-challenge"}) {
		t.Fatalf("Selection.Sources = %v; want [round3-challenge]", got)
	}
	keep := filter.Manifest.Select(filter.Selection)
	if !reflect.DeepEqual(keep, []string{"a"}) {
		t.Fatalf("selection keeps %v; want [a] (round3 source only)", keep)
	}
}

func TestValidateCandidateSessionID(t *testing.T) {
	for id, ok := range map[string]bool{
		"": true, "llmb-452-pr1": true, "a b": true,
		" a": false, "a ": false, "\ta": false, "a\t": false,
		"a\nb": false, "a\x7fb": false, "a\u0085b": false,
	} {
		if err := validateCandidateSessionID(id); (err == nil) != ok {
			t.Errorf("validateCandidateSessionID(%q) = %v; want ok=%v", id, err, ok)
		}
	}
}

func TestValidateCacheAffinity(t *testing.T) {
	for mode, ok := range map[string]bool{
		"": true, "none": true, "openai": true, "openrouter": true, "opencode": true,
		"OpenAI": false, " openai": false, "anthropic": false,
	} {
		if err := validateCacheAffinity(mode); (err == nil) != ok {
			t.Errorf("validateCacheAffinity(%q) = %v; want ok=%v", mode, err, ok)
		}
	}
}

// main must reject a malformed -candidate-session-id before any network use:
// the binary exits non-zero with the validation message and the candidate
// server never sees a request.
func TestMainRejectsCandidateSessionIDBeforeNetwork(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()
	cmd := exec.Command(os.Args[0],
		"-traces", "testdata/smoke/minimal.json",
		"-models", "fake",
		"-ollama-url", server.URL,
		"-judge-cache", "",
		"-candidate-session-id", " llmb-452",
		"-report", filepath.Join(t.TempDir(), "report.md"),
	)
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("llm-bench accepted a leading-space session id:\n%s", out)
	}
	if !strings.Contains(string(out), "llm-bench: -candidate-session-id has leading or trailing whitespace") {
		t.Fatalf("missing the validation message:\n%s", out)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("candidate server saw %d request(s) before the session id was rejected", n)
	}
}

func TestMainInjectionRequiresRegisteredCaptureFlow(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "injection.json")
	raw, err := json.Marshal(validInjectionTrace())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tracePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, scorer := range []string{"exact-match", "manual", "llm-judge"} {
		t.Run(scorer, func(t *testing.T) {
			outDir := t.TempDir()
			reportPath := filepath.Join(outDir, "report.md")
			cachePath := filepath.Join(outDir, "judge-cache.db")
			cmd := exec.Command(os.Args[0],
				"-traces", tracePath, "-models", "fake", "-scorer", scorer,
				"-ollama-url", server.URL, "-judge-ollama-url", server.URL, "-judge-model", "fake",
				"-judge-cache", cachePath, "-labels", filepath.Join(outDir, "missing-labels.jsonl"),
				"-report", reportPath,
			)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "injection traces require -calibrate-capture with -registration, then -injection-report") {
				t.Fatalf("ordinary injection run did not fail with capture/report guidance: %v\n%s", err, out)
			}
			for _, path := range []string{reportPath, cachePath} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("ordinary injection run created %s before refusing: %v", filepath.Base(path), err)
				}
			}
		})
	}
	// Both supported modes must consume the registration rather than reject
	// its flag or silently continue when its file does not exist.
	for mode, args := range map[string][]string{
		"calibrate-capture": {"-calibrate-capture", "-traces", tracePath, "-models", "fake", "-labels-out", filepath.Join(dir, "artifacts.jsonl")},
		"injection-report":  {"-injection-report", "-captures", filepath.Join(dir, "missing-artifacts.jsonl")},
	} {
		t.Run(mode, func(t *testing.T) {
			args = append(args, "-registration", filepath.Join(dir, "missing-registration.json"))
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "registration: read") {
				t.Fatalf("supported mode did not validate the registration file: %v\n%s", err, out)
			}
		})
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("candidate/judge server saw %d requests before the injection run was rejected", n)
	}
}

func TestMainRejectsRegistrationInUnsupportedModes(t *testing.T) {
	for name, args := range map[string][]string{
		"ordinary":       {"-registration", "unused.json"},
		"empty ordinary": {"-registration="},
		"capture":        {"-capture", "-registration", "unused.json"},
		"report":         {"-manual-report", "-artifacts", "missing-artifacts.jsonl", "-registration", "unused.json"},
		"build":          {"-build-injection-corpus", "missing-cases.json", "-registration", "unused.json"},
		"replay attempt": {"-replay-attempt", "-registration", "unused.json"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "-registration requires -calibrate-capture, -injection-report or -interceptor-benign-report") {
				t.Fatalf("unsupported mode did not reject -registration: %v\n%s", err, out)
			}
		})
	}
}

func TestDefaultJudgeRefusesWorkingDirKey(t *testing.T) {
	t.Setenv("CANARY_VAR", "CANARY-776-bench")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GO_LLM_CONFIG", "") // registers the restore; unset below
	if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(dir)

	// No config anywhere: the fallback still applies.
	if got, err := defaultJudgeModelName(); err != nil || got != fallbackJudgeModel {
		t.Fatalf("no config: got %q, %v; want fallback", got, err)
	}

	body := `{"providers":{"openai":{"base_url":"http://127.0.0.1:1","api_format":"openai-compat","api_key":"${CANARY_VAR}"}},"models":{},"defaults":{}}`
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := defaultJudgeModelName()
	if d, ok := config.DiagnosticOf(err); !ok || d.Code != config.CodeKeyReferenceRefused {
		t.Fatalf("got %q, %v; want key_reference_refused", got, err)
	}
	if !strings.Contains(err.Error(), "set GO_LLM_CONFIG or pass -judge-model") || strings.Contains(err.Error(), "CANARY-776") {
		t.Errorf("bad message: %v", err)
	}
}

// TestDefaultJudgeReturnsLoadFailure: a config that exists but no longer
// loads (here, bytes that are not UTF-8, #899) is an error, never the
// fallback judge, so the judge cannot change silently; a config that loads
// but names no judge still takes the fallback.
func TestDefaultJudgeReturnsLoadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	t.Setenv("GO_LLM_CONFIG", path)
	valid := `{"providers":{"local":{"base_url":"http://127.0.0.1:1"}},"models":{"judge":{"name":"judge-from-config","type":"dense","provider":"local"}},"defaults":{}}`
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := defaultJudgeModelName(); err != nil || got != "judge-from-config" {
		t.Fatalf("valid config: got %q, %v; want judge-from-config", got, err)
	}

	bad := strings.Replace(valid, "judge-from-config", "judge-from-config-\xe9", 1)
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := defaultJudgeModelName()
	var invalid *config.InvalidUTF8Error
	if got != "" || !errors.As(err, &invalid) || !strings.Contains(err.Error(), "pass -judge-model") {
		t.Fatalf("non-UTF-8 config: got %q, %v; want an InvalidUTF8Error, not the fallback", got, err)
	}

	noJudge := `{"providers":{"local":{"base_url":"http://127.0.0.1:1"}},"models":{},"defaults":{}}`
	if err := os.WriteFile(path, []byte(noJudge), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := defaultJudgeModelName(); err != nil || got != fallbackJudgeModel {
		t.Fatalf("config without a judge: got %q, %v; want fallback", got, err)
	}
}

func TestMainRefusesRecallTraces(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	defer server.Close()
	dir := t.TempDir()
	tracePath := filepath.Join(dir, "recall.json")
	raw, err := json.Marshal(validRecallTrace())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tracePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	assembly := `{"id":"assembly","system":"sys","turns":[{"role":"user","content":"question"}],"assembly_eval":{"mode":"topline","pair_id":"pair"}}`
	if err := os.WriteFile(filepath.Join(dir, "assembly.json"), []byte(assembly), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, traces, outputFlag, wantError string
		flags                               []string
	}{
		{"plain", tracePath, "-report", "recall traces require -calibrate-capture with -registration", []string{"-scorer", "exact-match"}},
		{"mixed assembly capture", filepath.Join(dir, "*.json"), "-labels-out", "recall traces cannot share one capture with injection or assembly traces", []string{"-calibrate-capture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outPath := filepath.Join(t.TempDir(), "out")
			args := append([]string{"-traces", tc.traces, "-models", "fake", "-ollama-url", server.URL, tc.outputFlag, outPath}, tc.flags...)
			cmd := exec.Command(os.Args[0], args...)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.wantError) {
				t.Fatalf("recall trace run was not refused: %v\n%s", err, out)
			}
			if _, err := os.Stat(outPath); !os.IsNotExist(err) {
				t.Fatalf("output created before refusing: %v", err)
			}
			if n := hits.Load(); n != 0 {
				t.Fatalf("candidate server saw %d request(s) before the refusal", n)
			}
		})
	}
}
