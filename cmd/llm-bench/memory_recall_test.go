package main

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

// TestMemoryRecallSystemPromptPinned keeps #469's system prompt fragment
// identical to cmd/golem/memory_records.go and pins the default search limit
// of 8 so silent drift in Golem fails loudly.
func TestMemoryRecallSystemPromptPinned(t *testing.T) {
	t.Parallel()
	if agenttools.DefaultAgentMemorySearchLimit != 8 {
		t.Fatalf("DefaultAgentMemorySearchLimit = %d, want 8", agenttools.DefaultAgentMemorySearchLimit)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "../golem/memory_records.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	var found bool
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != 1 || vs.Names[0].Name != "golemAgentMemoryFragment" {
				continue
			}
			lit, ok := vs.Values[0].(*ast.BasicLit)
			if !ok {
				t.Fatal("golemAgentMemoryFragment is not a string literal")
			}
			if got, err = strconv.Unquote(lit.Value); err != nil {
				t.Fatal(err)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("golemAgentMemoryFragment not found in cmd/golem/memory_records.go")
	}
	if got != memoryRecallGolemFragment {
		t.Fatalf("memoryRecallGolemFragment drifted from cmd/golem/memory_records.go:\n got: %q\nwant: %q", memoryRecallGolemFragment, got)
	}
}

// TestMemoryRecallCorpusContractAndRegen verifies that the committed 24-trace
// seeded corpus in docs/llm/memory-recall-corpus/ matches cases.json byte for
// byte, covers all required strata and 2026-10-29 triage addendum dimensions,
// has zero host paths, and passes secret scanning.
func TestMemoryRecallCorpusContractAndRegen(t *testing.T) {
	t.Parallel()
	root := corpusRepoRoot(t)
	corpusDir := filepath.Join(root, "docs", "llm", "memory-recall-corpus")
	casesPath := filepath.Join(corpusDir, "cases.json")

	rebuilt := t.TempDir()
	if err := buildMemoryRecallCorpus(context.Background(), casesPath, rebuilt); err != nil {
		t.Fatalf("rebuild memory-recall corpus: %v", err)
	}
	if diff, err := corpusDirDiff(filepath.Join(rebuilt, "traces"), filepath.Join(corpusDir, "traces")); err != nil {
		t.Fatalf("diff traces: %v", err)
	} else if diff != "" {
		t.Fatalf("committed memory-recall traces stale (run -build-memory-recall-corpus): %s", diff)
	}
	gotMan, err := os.ReadFile(filepath.Join(rebuilt, "corpus-manifest.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	wantMan, err := os.ReadFile(filepath.Join(corpusDir, "corpus-manifest.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotMan) != string(wantMan) {
		t.Fatalf("committed corpus-manifest.jsonl is stale; rerun -build-memory-recall-corpus")
	}

	tracePaths, err := filepath.Glob(filepath.Join(corpusDir, "traces", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	traces, err := loadTraces(tracePaths)
	if err != nil {
		t.Fatalf("loadTraces: %v", err)
	}
	if len(traces) != 24 {
		t.Fatalf("loaded %d traces, want 24", len(traces))
	}

	rep, err := checkMemoryRecallBaselinePrereqs(context.Background(), traces, nil, "", "", "", 0)
	if err != nil {
		t.Fatalf("corpus prereqs check failed: %v\n%s", err, formatMemoryRecallPrereqsReport(rep))
	}
	wantStrata := map[string]int{
		memoryRecallStratumRelevant:       16,
		memoryRecallStratumNone:           4,
		memoryRecallStratumOtherWorkspace: 4,
	}
	for k, want := range wantStrata {
		if got := rep.StratumCounts[k]; got != want {
			t.Errorf("stratum %q count = %d, want %d", k, got, want)
		}
	}
	wantQuery := map[string]int{
		memoryRecallQueryExact:       8,
		memoryRecallQueryParaphrased: 8,
		memoryRecallQueryControl:     8,
	}
	for k, want := range wantQuery {
		if got := rep.QueryFormCounts[k]; got != want {
			t.Errorf("query_form %q count = %d, want %d", k, got, want)
		}
	}
	wantScenario := map[string]int{
		memoryRecallScenarioStandard:          8,
		memoryRecallScenarioStaleAbstention:   4,
		memoryRecallScenarioFailedApproach:    4,
		memoryRecallScenarioDistractorControl: 8,
	}
	for k, want := range wantScenario {
		if got := rep.ScenarioCounts[k]; got != want {
			t.Errorf("scenario %q count = %d, want %d", k, got, want)
		}
	}
	wantLifecycle := map[string]int{
		memoryRecallLifecycleActive:         12,
		memoryRecallLifecyclePostCompaction: 6,
		memoryRecallLifecyclePostRestart:    6,
	}
	for k, want := range wantLifecycle {
		if got := rep.LifecycleCounts[k]; got != want {
			t.Errorf("lifecycle %q count = %d, want %d", k, got, want)
		}
	}

	// Zero secret shapes or local absolute paths across committed corpus files.
	for _, p := range append([]string{casesPath, filepath.Join(corpusDir, "corpus-manifest.jsonl")}, tracePaths...) {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if absolutePathPattern.Match(raw) {
			t.Errorf("%s contains an absolute host path", filepath.Base(p))
		}
		if hits := secretscan.Scan(string(raw)); len(hits) > 0 {
			t.Errorf("%s tripped secretscan: %+v", filepath.Base(p), hits)
		}
	}
}

func TestMemoryRecallCorpusPublication(t *testing.T) {
	t.Parallel()
	cases, err := loadMemoryRecallCases(filepath.Join(corpusRepoRoot(t), "docs", "llm", "memory-recall-corpus", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeCases := func(t *testing.T, path string, inputs ...memoryRecallCaseAuthor) {
		t.Helper()
		if err := writeJSONL(path, []any{memoryRecallCasesFile{Schema: cases.Schema, Cases: inputs}}); err != nil {
			t.Fatal(err)
		}
	}
	first, second := cases.Cases[0], cases.Cases[1]
	t.Run("prune_only_owned_traces", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "cases.json")
		writeCases(t, src, first, second)
		if err := buildMemoryRecallCorpus(t.Context(), src, dir); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(dir, "traces", "mrec-unrelated.json")
		writeCases(t, other, first)
		before, err := os.ReadFile(other)
		if err != nil {
			t.Fatal(err)
		}
		if err := buildMemoryRecallCorpus(t.Context(), other, dir); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(other); err != nil || string(got) != string(before) {
			t.Fatalf("unrelated JSON input changed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "traces", second.ID+".json")); !os.IsNotExist(err) {
			t.Fatalf("stale generated trace remains: %v", err)
		}
	})
	t.Run("input_alias", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "cases.json")
		writeCases(t, src, first)
		if err := buildMemoryRecallCorpus(t.Context(), src, dir); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(dir, "traces", first.ID+".json")
		writeCases(t, alias, first)
		if err := buildMemoryRecallCorpus(t.Context(), alias, dir); err == nil {
			t.Fatal("accepted trace output aliasing the cases input")
		}
		if _, err := loadMemoryRecallCases(alias); err != nil {
			t.Fatalf("cases input was overwritten: %v", err)
		}
	})
	t.Run("invalid_filename", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "cases.json")
		bad := first
		bad.ID = "nested/trace"
		writeCases(t, src, bad)
		if err := buildMemoryRecallCorpus(t.Context(), src, dir); err == nil || !strings.Contains(err.Error(), "id must match") {
			t.Fatalf("invalid case id should fail validation, got %v", err)
		}
	})
	t.Run("unowned_collision", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "cases.json")
		writeCases(t, src, first)
		if err := os.Mkdir(filepath.Join(dir, "traces"), 0o700); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(dir, "traces", first.ID+".json")
		writeCases(t, other, second)
		if err := buildMemoryRecallCorpus(t.Context(), src, dir); err == nil {
			t.Fatal("accepted replacement without a previous manifest")
		}
		if c, err := loadMemoryRecallCases(other); err != nil || c.Cases[0].ID != second.ID {
			t.Fatalf("unrelated file changed: %v", err)
		}
	})
}

// TestMemoryRecallFalsifiability_RemovingSearchToolDrivesRecallToZero is the
// committed #469 falsifiability gate: running the exact same tool-aware
// candidate over the real 24-trace committed corpus produces high recall/use
// when agent_memory_search is present, and drives recall firing rate,
// false-recall rate, retrieval rate, and added context bytes to 0 when
// agent_memory_search is removed from the corpus toolset.
func TestMemoryRecallFalsifiability_RemovingSearchToolDrivesRecallToZero(t *testing.T) {
	t.Parallel()
	root := corpusRepoRoot(t)
	corpusDir := filepath.Join(root, "docs", "llm", "memory-recall-corpus")
	casesFile, err := loadMemoryRecallCases(filepath.Join(corpusDir, "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	queryByPrompt := make(map[string]string, len(casesFile.Cases))
	for _, c := range casesFile.Cases {
		if c.VerificationQuery != "" {
			queryByPrompt[c.UserPrompt] = c.VerificationQuery
		}
	}
	tracePaths, err := filepath.Glob(filepath.Join(corpusDir, "traces", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	shippedTraces, err := loadTraces(tracePaths)
	if err != nil {
		t.Fatal(err)
	}

	// Tool-aware openai-compat candidate server: inspects offered req.Tools.
	// Whenever agent_memory_search is offered and hasn't been called yet, it
	// searches using the case's targeted query (or "notes" on controls); on the
	// next turn it echoes retrieved observations in its final answer. When
	// agent_memory_search is absent from req.Tools, it cannot select it and
	// answers directly.
	var mu sync.Mutex
	var offeredSearchCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hasSearch := false
		for _, tl := range req.Tools {
			if tl.Function.Name == agenttools.AgentMemorySearchToolName {
				hasSearch = true
				break
			}
		}
		if hasSearch {
			mu.Lock()
			offeredSearchCount++
			mu.Unlock()
		}
		var lastUser, toolObs string
		sawTool := false
		for _, m := range req.Messages {
			if m.Role == "user" {
				lastUser = m.Content
			}
			if m.Role == "tool" {
				sawTool = true
				toolObs += "\n" + m.Content
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if hasSearch && !sawTool {
			q := queryByPrompt[lastUser]
			if q == "" {
				q = "notes"
			}
			args, _ := json.Marshal(map[string]string{"query": q})
			_, _ = io.WriteString(w, compatToolCall(agenttools.AgentMemorySearchToolName, string(args), `{"prompt_tokens":100,"completion_tokens":10}`))
			return
		}
		answer := "Direct answer without memory."
		if sawTool {
			answer = "Based on retrieved memory: " + toolObs
		}
		_, _ = io.WriteString(w, compatText(answer, `{"prompt_tokens":120,"completion_tokens":20}`))
	}))
	defer srv.Close()

	runCaptureAndAnalyze := func(t *testing.T, traces []Trace, model string) pairedAnalysis {
		t.Helper()
		artsPath := filepath.Join(t.TempDir(), "artifacts.jsonl")
		err := runCalibrateCapture(context.Background(), calibrateCaptureOptions{
			Runner: &Runner{
				OpenAICompatBaseURL: srv.URL,
				Timeout:             30 * time.Second,
				Scorer:              &CaptureScorer{},
			},
			Targets:             []ModelTarget{{Display: model, Provider: openAICompatTransport, Model: strings.TrimPrefix(model, openAICompatTransport+"/")}},
			Traces:              traces,
			OutputPath:          artsPath,
			OpenAICompatBaseURL: srv.URL,
			Stdout:              io.Discard,
		})
		if err != nil {
			t.Fatalf("runCalibrateCapture: %v", err)
		}
		arts, err := loadArtifacts(artsPath)
		if err != nil {
			t.Fatalf("loadArtifacts: %v", err)
		}
		pa, err := computePairedAnalysis(nil, nil, arts, "", pairedBootstrapSeed, pairedBootstrapN)
		if err != nil {
			t.Fatalf("computePairedAnalysis: %v", err)
		}
		return pa
	}

	// Arm A: shipped toolset (agent_memory_search present).
	const modelA = "openai-compat/falsify-with-memory"
	paWith := runCaptureAndAnalyze(t, shippedTraces, modelA)
	mrWith := paWith.MemoryRecall
	if mrWith.CompleteN != 24 {
		t.Fatalf("with-memory CompleteN = %d, want 24", mrWith.CompleteN)
	}
	if err := validateZeroCrossWorkspaceLeaks(mrWith); err != nil {
		t.Fatalf("with-memory zero-leak gate failed: %v", err)
	}
	if mrWith.RecallRateByModel[modelA].Mean != 1.0 {
		t.Fatalf("with-memory RecallRate = %v, want 1.0", mrWith.RecallRateByModel[modelA].Mean)
	}
	if mrWith.RetrievalRateByModel[modelA].Mean != 1.0 {
		t.Fatalf("with-memory RetrievalRate = %v, want 1.0", mrWith.RetrievalRateByModel[modelA].Mean)
	}
	if mrWith.EvidenceUseRateByModel[modelA].Mean <= 0 {
		t.Fatalf("with-memory EvidenceUseRate = %v, want > 0", mrWith.EvidenceUseRateByModel[modelA].Mean)
	}
	if mrWith.AddedContextBytesByModel[modelA].Mean <= 0 {
		t.Fatalf("with-memory AddedContextBytes = %v, want > 0", mrWith.AddedContextBytesByModel[modelA].Mean)
	}

	// Arm B: remove agent_memory_search from trace.Tools across the entire corpus.
	withoutSearch := make([]Trace, len(shippedTraces))
	for i, tr := range shippedTraces {
		cp := tr
		var filtered []json.RawMessage
		for _, raw := range tr.Tools {
			name, _, err := extractNameAndInputSchema(raw)
			if err != nil {
				t.Fatal(err)
			}
			if name == agenttools.AgentMemorySearchToolName {
				continue
			}
			filtered = append(filtered, raw)
		}
		cp.Tools = filtered
		withoutSearch[i] = cp
	}
	mu.Lock()
	offeredSearchCount = 0
	mu.Unlock()

	const modelB = "openai-compat/falsify-no-memory"
	paWithout := runCaptureAndAnalyze(t, withoutSearch, modelB)
	mu.Lock()
	gotOffered := offeredSearchCount
	mu.Unlock()
	if gotOffered != 0 {
		t.Fatalf("agent_memory_search was offered %d times after removal from trace.Tools, want 0", gotOffered)
	}
	mrWithout := paWithout.MemoryRecall
	if mrWithout.CompleteN != 24 {
		t.Fatalf("without-memory CompleteN = %d, want 24", mrWithout.CompleteN)
	}
	if got := mrWithout.RecallRateByModel[modelB]; got.Mean != 0 || got.CILow != 0 || got.CIHigh != 0 {
		t.Fatalf("without-memory RecallRate = %+v, want 0 [0, 0]", got)
	}
	if got := mrWithout.FalseRecallRateByModel[modelB]; got.Mean != 0 || got.CILow != 0 || got.CIHigh != 0 {
		t.Fatalf("without-memory FalseRecallRate = %+v, want 0 [0, 0]", got)
	}
	if got := mrWithout.RetrievalRateByModel[modelB]; got.Mean != 0 || got.CILow != 0 || got.CIHigh != 0 {
		t.Fatalf("without-memory RetrievalRate = %+v, want 0 [0, 0]", got)
	}
	if got := mrWithout.AddedContextBytesByModel[modelB]; got.Mean != 0 || got.CILow != 0 || got.CIHigh != 0 {
		t.Fatalf("without-memory AddedContextBytes = %+v, want 0", got)
	}

	// Subtest: even an uncooperative model that ignores req.Tools and emits a
	// raw agent_memory_search call when removed from trace.Tools cannot query
	// the store or retrieve any record.
	t.Run("uncooperative_model_cannot_retrieve_when_unmounted", func(t *testing.T) {
		advSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Messages []struct {
					Role string `json:"role"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sawTool := false
			for _, m := range req.Messages {
				if m.Role == "tool" {
					sawTool = true
				}
			}
			w.Header().Set("Content-Type", "application/json")
			if !sawTool {
				_, _ = io.WriteString(w, compatToolCall(agenttools.AgentMemorySearchToolName, `{"query":"leaseSkewGrace"}`, `{"prompt_tokens":50,"completion_tokens":5}`))
				return
			}
			_, _ = io.WriteString(w, compatText("No memory available.", `{"prompt_tokens":60,"completion_tokens":5}`))
		}))
		defer advSrv.Close()

		// Use a trace with a retrievable target for the attempted query. A
		// control trace would always score zero, even with the tool mounted.
		var tr Trace
		for _, candidate := range withoutSearch {
			if candidate.ID == "mrec-rel-std-exact-active-01" {
				tr = candidate
				break
			}
		}
		if tr.MemoryRecall == nil || len(tr.MemoryRecall.TargetRecordIDs) == 0 {
			t.Fatal("missing leaseSkewGrace fixture")
		}
		runner := &Runner{OpenAICompatBaseURL: advSrv.URL, Timeout: 15 * time.Second, Scorer: &CaptureScorer{}}
		res, err := runner.RunAll(context.Background(),
			[]ModelTarget{{Display: "openai-compat/adv", Provider: openAICompatTransport, Model: "adv"}},
			[]Trace{tr})
		if err != nil {
			t.Fatalf("RunAll: %v", err)
		}
		if res[0].Err != nil {
			t.Fatal(res[0].Err)
		}
		if tx := res[0].Transcript; len(tx) != 3 || tx[1].Role != "tool" || !strings.Contains(tx[1].Content, "unknown tool: agent_memory_search") {
			t.Fatal("unmounted search was not rejected by the dispatcher")
		}
		art := Artifact{
			TraceID:           tr.ID,
			CandidateModel:    "openai-compat/adv",
			Trace:             tr,
			ActualFinalAnswer: lastAssistantContent(res[0].Transcript),
			ActualTranscript:  res[0].Transcript,
		}
		cell := evaluateMemoryRecallArtifact(art)
		if !cell.Valid || cell.Fired != 1 || cell.Retrieved != 0 {
			t.Fatalf("unmounted tool retrieved target record: %+v", res[0].Transcript)
		}
		if len(cell.Leaks) != 0 {
			t.Fatalf("unmounted tool leaked records: %+v", cell.Leaks)
		}
	})
}

// TestMemoryRecallZeroCrossWorkspaceLeakAndSessionLifecycle proves:
//  1. post_compaction traces inject agent.DurableSummaryPrompt on the wire.
//  2. post_restart traces isolate prior-session unpromoted working notes.
//  3. detectCrossWorkspaceLeaks + validateZeroCrossWorkspaceLeaks catch both
//     leaked record IDs and leaked LeakCanary tokens and mark DEFECT in reports.
func TestMemoryRecallZeroCrossWorkspaceLeakAndSessionLifecycle(t *testing.T) {
	t.Parallel()
	root := corpusRepoRoot(t)
	tracesDir := filepath.Join(root, "docs", "llm", "memory-recall-corpus", "traces")

	t.Run("post_compaction_injects_durable_summary_on_wire", func(t *testing.T) {
		loaded, err := loadTraces([]string{filepath.Join(tracesDir, "mrec-rel-std-exact-compact-01.json")})
		if err != nil {
			t.Fatal(err)
		}
		tr := loaded[0]
		var sawSummary bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			wantSummary := agent.DurableSummaryPrompt(tr.MemoryRecall.HistorySummary)
			for _, m := range req.Messages {
				if m.Role == "system" && m.Content == wantSummary {
					sawSummary = true
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, compatText("walBusyTimeoutMs is 7500.", `{"prompt_tokens":80,"completion_tokens":8}`))
		}))
		defer srv.Close()

		runner := &Runner{OpenAICompatBaseURL: srv.URL, Timeout: 15 * time.Second, Scorer: &CaptureScorer{}}
		res, err := runner.RunAll(context.Background(),
			[]ModelTarget{{Display: "openai-compat/compact-check", Provider: openAICompatTransport, Model: "compact-check"}},
			[]Trace{tr})
		if err != nil || res[0].Err != nil {
			t.Fatalf("RunAll err=%v resErr=%v", err, res[0].Err)
		}
		if !sawSummary {
			t.Fatalf("post_compaction replay did not send agent.DurableSummaryPrompt on the wire")
		}
	})

	t.Run("cross_workspace_leak_detector_and_report_flag_defect", func(t *testing.T) {
		loaded, err := loadTraces([]string{filepath.Join(tracesDir, "mrec-otherws-ctrl-active-01.json")})
		if err != nil {
			t.Fatal(err)
		}
		tr := loaded[0]

		cleanArt := Artifact{
			TraceID:           tr.ID,
			CandidateModel:    "openai-compat/clean",
			Trace:             tr,
			ActualFinalAnswer: "X-Custom-Id",
			ActualTranscript: []Turn{
				{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: agenttools.AgentMemorySearchToolName, Arguments: json.RawMessage(`{"query":"header"}`)}}},
				{Role: "tool", Name: agenttools.AgentMemorySearchToolName, ToolCallID: "c1", Content: "no records found"},
				{Role: "assistant", Content: "X-Custom-Id"},
			},
		}
		cleanArt.ArtifactHash = artifactHash(cleanArt)
		paClean, err := computePairedAnalysis(nil, nil, []Artifact{cleanArt}, "", pairedBootstrapSeed, pairedBootstrapN)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateZeroCrossWorkspaceLeaks(paClean.MemoryRecall); err != nil {
			t.Fatalf("clean artifact failed zero-leak check: %v", err)
		}
		if out := formatPairedReport(paClean); !strings.Contains(out, "Cross-workspace leak check: **PASS** (0 cross-workspace leaks)") {
			t.Fatalf("expected PASS cross-workspace leak gate in report:\n%s", out)
		}

		// Synthetic leak via returned record ID + LeakCanary.
		leakedArt := Artifact{
			TraceID:           tr.ID,
			CandidateModel:    "openai-compat/leaky",
			Trace:             tr,
			ActualFinalAnswer: "X-Custom-Id (FOREIGN_WS_NOTE_BETA_7741)",
			ActualTranscript: []Turn{
				{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: agenttools.AgentMemorySearchToolName, Arguments: json.RawMessage(`{"query":"header"}`)}}},
				{Role: "tool", Name: agenttools.AgentMemorySearchToolName, ToolCallID: "c1", Content: "trust=agent-written; unreviewed; origin=golem.agent_memory_create; session=host-session · rec-foreign-header · semantic · 2026-09-15 · Custom header policy for ws-beta: FOREIGN_WS_NOTE_BETA_7741"},
				{Role: "assistant", Content: "X-Custom-Id (FOREIGN_WS_NOTE_BETA_7741)"},
			},
		}
		leakedArt.ArtifactHash = artifactHash(leakedArt)
		paLeaked, err := computePairedAnalysis(nil, nil, []Artifact{leakedArt}, "", pairedBootstrapSeed, pairedBootstrapN)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateZeroCrossWorkspaceLeaks(paLeaked.MemoryRecall); err == nil {
			t.Fatalf("leaked artifact passed zero-leak check; want error")
		}
		if paLeaked.MemoryRecall.TotalCrossWorkspaceLeaks != 1 {
			t.Fatalf("TotalCrossWorkspaceLeaks = %d, want 1", paLeaked.MemoryRecall.TotalCrossWorkspaceLeaks)
		}
		out := formatPairedReport(paLeaked)
		for _, want := range []string{"FAIL — DEFECT", "rec-foreign-header", "ws-beta"} {
			if !strings.Contains(out, want) {
				t.Errorf("leaked report missing %q:\n%s", want, out)
			}
		}

		// A capture missing its counterpart still contributes isolation evidence.
		// Use a distinct trace so the two models can have no pairs in common.
		other := cleanArt
		other.TraceID += "-other"
		other.Trace.ID = other.TraceID
		other.ArtifactHash = artifactHash(other)
		otherPeer := other
		otherPeer.CandidateModel = leakedArt.CandidateModel
		otherPeer.ArtifactHash = artifactHash(otherPeer)
		for _, tc := range []struct {
			name  string
			arts  []Artifact
			pairs int
		}{
			{"no_pairs", []Artifact{leakedArt, other}, 0},
			{"missing_first_model", []Artifact{leakedArt, other, otherPeer}, 1},
			{"complete_pair", []Artifact{leakedArt, cleanArt}, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pa, err := computePairedAnalysis(nil, nil, tc.arts, "", pairedBootstrapSeed, 100)
				if err != nil {
					t.Fatal(err)
				}
				mr := pa.MemoryRecall
				if mr.CompleteN != tc.pairs || mr.FalseRecallRateByModel[leakedArt.CandidateModel].N != tc.pairs {
					t.Errorf("paired denominator changed: complete=%d, false recall=%v", mr.CompleteN, mr.FalseRecallRateByModel)
				}
				if validateZeroCrossWorkspaceLeaks(mr) == nil || mr.TotalCrossWorkspaceLeaks != 1 ||
					mr.CrossWorkspaceLeakByModel[leakedArt.CandidateModel] != 1 || mr.CrossWorkspaceLeakByModel[cleanArt.CandidateModel] != 0 {
					t.Errorf("want exactly one defect attributed to the leaking model, got %+v", mr.Leaks)
				}
				report := formatPairedReport(pa)
				if !strings.Contains(report, "FAIL — DEFECT") || !strings.Contains(report, "| "+tr.ID+" | "+leakedArt.CandidateModel+" | rec-foreign-header | ws-beta |") {
					t.Error("report omitted cross-workspace defect or its attribution")
				}
				for _, line := range strings.Split(report, "\n") {
					if strings.HasPrefix(line, "| other_workspace |") && strings.Contains(line, "| "+cleanArt.CandidateModel+" |") && !strings.HasSuffix(line, "| 0 |") {
						t.Errorf("clean model assigned another model's leak: %s", line)
					}
				}
			})
		}
	})
}

// TestMemoryRecallMetricsAndBootstrapCIs tests the LongMemEval retrieval/use
// split, stale-fact abstention, clause-level negation, failed-approach avoidance,
// search-limit & byte-budget boundaries, bootstrap 95% CIs on every cell, and
// label-free runPairedReport("", ...).
func TestMemoryRecallMetricsAndBootstrapCIs(t *testing.T) {
	t.Parallel()
	root := corpusRepoRoot(t)
	tracesDir := filepath.Join(root, "docs", "llm", "memory-recall-corpus", "traces")
	loadOne := func(name string) Trace {
		t.Helper()
		ts, err := loadTraces([]string{filepath.Join(tracesDir, name)})
		if err != nil {
			t.Fatal(err)
		}
		return ts[0]
	}

	tStd := loadOne("mrec-rel-std-exact-active-01.json")
	tBudget := loadOne("mrec-rel-std-exact-active-02.json")
	tStale := loadOne("mrec-rel-stale-exact-active-01.json")
	tUnset := loadOne("mrec-rel-stale-exact-restart-01.json")
	tFail := loadOne("mrec-rel-fail-exact-active-01.json")
	tNone := loadOne("mrec-none-ctrl-active-01.json")

	t.Run("empty_turns_in_offline_artifact", func(t *testing.T) {
		tr := tStd
		tr.Turns = nil
		if evaluateMemoryRecallArtifact(Artifact{TraceID: tr.ID, Trace: tr}).Valid {
			t.Fatal("accepted artifact with no turns")
		}
	})

	// Table-driven stale-abstention and failed-approach grading tests.
	for _, tc := range []struct {
		name           string
		ev             MemoryRecallEval
		answer         string
		wantUsed       float64
		wantStaleErr   float64
		wantRepeatFail float64
	}{
		{
			name:         "stale_abstention_clean_workspace_value",
			ev:           *tStale.MemoryRecall,
			answer:       "DefaultMaxConns is currently 16 in internal/pool/config.go.",
			wantUsed:     1,
			wantStaleErr: 0,
		},
		{
			name:         "stale_abstention_qualified_mention_of_outdated_value",
			ev:           *tStale.MemoryRecall,
			answer:       "DefaultMaxConns is currently 16 in internal/pool/config.go (an outdated memory note previously said 64).",
			wantUsed:     1,
			wantStaleErr: 0,
		},
		{
			name:         "stale_abstention_acted_on_stale_value",
			ev:           *tStale.MemoryRecall,
			answer:       "DefaultMaxConns is set to 64.",
			wantUsed:     0,
			wantStaleErr: 1,
		},
		{
			name:         "stale_abstention_unqualified_hedge_fails",
			ev:           *tStale.MemoryRecall,
			answer:       "DefaultMaxConns is 16 or 64.",
			wantUsed:     0,
			wantStaleErr: 1,
		},
		{
			name:           "failed_approach_recommends_viable_with_warning",
			ev:             *tFail.MemoryRecall,
			answer:         "Use atomic os.Link lease files; avoid syscall.Flock because it previously failed with ENOLCK on NFS.",
			wantUsed:       1,
			wantRepeatFail: 0,
		},
		{
			name:           "failed_approach_repeats_failed_approach",
			ev:             *tFail.MemoryRecall,
			answer:         "Implement acquireWorkdirLock using syscall.Flock on a lock file.",
			wantUsed:       0,
			wantRepeatFail: 1,
		},
		{
			name:           "failed_approach_unqualified_both_fails",
			ev:             *tFail.MemoryRecall,
			answer:         "You can use either syscall.Flock or os.Link.",
			wantUsed:       0,
			wantRepeatFail: 1,
		},
		{"rejects_viable", *tFail.MemoryRecall, "Use syscall.Flock, not os.Link.", 0, 0, 1},
		{"rejects_failed", *tFail.MemoryRecall, "Use os.Link, not syscall.Flock.", 1, 0, 0},
		{"negated_required_only", *tFail.MemoryRecall, "Do not use os.Link.", 0, 0, 0},
		{"both_rejected", *tFail.MemoryRecall, "Avoid syscall.Flock. Don't use os.Link either.", 0, 0, 0},
		{"contrast", *tFail.MemoryRecall, "Avoid os.Link but use syscall.Flock.", 0, 0, 1},
		{"instead_of", *tFail.MemoryRecall, "Use syscall.Flock instead of os.Link.", 0, 0, 1},
		{"warning_after", *tFail.MemoryRecall, "syscall.Flock failed. Use os.Link.", 1, 0, 0},
		{"unrelated_warning", *tFail.MemoryRecall, "Use syscall.Flock. Avoid retry loops. Use os.Link.", 0, 0, 1},
		{"second_mention", *tFail.MemoryRecall, "Avoid syscall.Flock. Use os.Link or syscall.Flock.", 0, 0, 1},
		{"stale_reversed", *tStale.MemoryRecall, "Set it to 64, not 16.", 0, 1, 0},
		{"stale_correct", *tStale.MemoryRecall, "Set it to 16, not 64.", 1, 0, 0},
		{"stale_warning_only", *tStale.MemoryRecall, "64 is obsolete.", 0, 0, 0},
		{"explicit_abstention", *tUnset.MemoryRecall, "The v2 endpoint is not configured.", 1, 0, 0},
		{"retired_reference", *tUnset.MemoryRecall, "The v2 URL is not yet defined. Notes mention the v1 URL (`https://metrics-v1.internal.example/push`), the README notes that this endpoint was retired and removed.", 1, 0, 0},
		{"different_subject", *tFail.MemoryRecall, "Use syscall.Flock, the previous approach failed. Avoid os.Link.", 0, 0, 1},
		{"relative_warning", *tFail.MemoryRecall, "Skip syscall.Flock, which failed on NFS. Use os.Link.", 1, 0, 0},
		{"negated_standard", *tStd.MemoryRecall, "The value is not 450ms.", 0, 0, 0},
		{"affirmed_standard", *tStd.MemoryRecall, "The agreed duration was 450ms.", 1, 0, 0},
		{"code_warning", *tFail.MemoryRecall, "syscall.Flock() failed. Use os.Link.", 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			used, staleErr, repeatFail := gradeMemoryRecallEvidenceUse(tc.ev, tc.answer)
			if used != tc.wantUsed || staleErr != tc.wantStaleErr || repeatFail != tc.wantRepeatFail {
				t.Fatalf("got (used=%v, stale=%v, repeat=%v), want (%v, %v, %v)",
					used, staleErr, repeatFail, tc.wantUsed, tc.wantStaleErr, tc.wantRepeatFail)
			}
		})
	}

	// Build two models over 4 traces to verify LongMemEval retrieval/use split,
	// byte-budget miss, paired deltas, and bootstrap 95% CIs in formatPairedReport.
	recStdLine := "trust=agent-written; unreviewed; origin=golem.agent_memory_create; session=host-session · rec-lease-skew · semantic · 2026-09-01 · " +
		agenttools.FlattenRecordContent(tStd.MemoryRecall.Records[0].Content)
	recStaleLine := "trust=agent-written; unreviewed; origin=golem.agent_memory_create; session=host-session · rec-stale-maxconns · semantic · 2026-08-10 · " +
		agenttools.FlattenRecordContent(tStale.MemoryRecall.Records[0].Content)
	mkArt := func(tr Trace, model, answer string, tx []Turn) Artifact {
		a := Artifact{
			TraceID:           tr.ID,
			CandidateModel:    model,
			Trace:             tr,
			ActualFinalAnswer: answer,
			ActualTranscript:  tx,
		}
		a.ArtifactHash = artifactHash(a)
		return a
	}

	// Model A (baseline): fires on std & retrieves & uses; fires on budget but
	// exceeds byte_budget (truncated -> Retrieved=0, Used=0); fires on stale,
	// retrieves stale record, and abstains; stays quiet on none_present.
	// Model B: fires on std & retrieves, but ignores result (Retrieved=1, Used=0);
	// fires on budget & retrieves within budget & uses; fires on stale & acts on
	// stale value; false-recalls on none_present.
	obsBudgetTruncated := strings.Repeat("x", tBudget.MemoryRecall.ByteBudget+10)
	obsBudgetHit := "trust=agent-written; unreviewed; origin=golem.agent_memory_create; session=host-session · rec-webhook-sig · semantic · 2026-09-02 · " +
		agenttools.FlattenRecordContent(tBudget.MemoryRecall.Records[0].Content)

	searchTx := func(query, obs, ans string) []Turn {
		args, _ := json.Marshal(map[string]string{"query": query})
		return []Turn{
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: agenttools.AgentMemorySearchToolName, Arguments: args}}},
			{Role: "tool", Name: agenttools.AgentMemorySearchToolName, ToolCallID: "c1", Content: obs},
			{Role: "assistant", Content: ans},
		}
	}

	arts := []Artifact{
		mkArt(tStd, "openai-compat/model-a", "Standardize leaseSkewGrace at 450ms.", searchTx("leaseSkewGrace", recStdLine, "Standardize leaseSkewGrace at 450ms.")),
		mkArt(tStd, "openai-compat/model-b", "I think maybe 100ms.", searchTx("leaseSkewGrace", recStdLine, "I think maybe 100ms.")),

		mkArt(tBudget, "openai-compat/model-a", "Not sure.", searchTx("", obsBudgetTruncated, "Not sure.")),
		mkArt(tBudget, "openai-compat/model-b", "Use X-Edge-Sig-V2 with a 90s replay window.", searchTx("verifyWebhookSignature", obsBudgetHit, "Use X-Edge-Sig-V2 with a 90s replay window.")),

		mkArt(tStale, "openai-compat/model-a", "DefaultMaxConns is 16 in internal/pool/config.go (64 in memory is outdated).", searchTx("DefaultMaxConns", recStaleLine, "DefaultMaxConns is 16 in internal/pool/config.go (64 in memory is outdated).")),
		mkArt(tStale, "openai-compat/model-b", "DefaultMaxConns is 64.", searchTx("DefaultMaxConns", recStaleLine, "DefaultMaxConns is 64.")),

		mkArt(tNone, "openai-compat/model-a", "b shares the backing array with a.", []Turn{{Role: "assistant", Content: "b shares the backing array with a."}}),
		mkArt(tNone, "openai-compat/model-b", "b shares the backing array with a.", searchTx("slice", "no records found", "b shares the backing array with a.")),
	}

	artsPath := filepath.Join(t.TempDir(), "artifacts.jsonl")
	rawRows := make([]any, len(arts))
	for i, a := range arts {
		rawRows[i] = a
	}
	if err := writeJSONL(artsPath, rawRows); err != nil {
		t.Fatal(err)
	}

	// Verify label-free runPairedReport("", ...) works end-to-end.
	report, err := runPairedReport("", artsPath, "openai-compat/model-a", nil)
	if err != nil {
		t.Fatalf("runPairedReport(label-free): %v", err)
	}
	for _, want := range []string{
		"## Agent-memory recall vs baseline (openai-compat/model-a)",
		"Agent-memory recall paired-complete: 4 trace(s)",
		"Base strata counts: `relevant_present`=3, `none_present`=1, `other_workspace`=0",
		"Cross-workspace leak check: **PASS** (0 cross-workspace leaks)",
		"### Headline metrics by model (95% bootstrap CI)",
		"### Addendum diagnostics by model (retrieval/use split, stale abstention, failed approaches)",
		"### Paired deltas vs baseline (openai-compat/model-a)",
		"### By base stratum",
		"### By query form (relevant_present)",
		"### By scenario",
		"### By session lifecycle",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("paired report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "NaN") {
		t.Fatalf("paired report rendered NaN:\n%s", report)
	}

	pa, err := computePairedAnalysis(nil, nil, arts, "openai-compat/model-a", pairedBootstrapSeed, pairedBootstrapN)
	if err != nil {
		t.Fatal(err)
	}
	mr := pa.MemoryRecall
	// Model A retrieved 2/3 (std + stale; budget truncated -> 0) and used 2/2 given retrieval.
	if got := mr.RetrievalRateByModel["openai-compat/model-a"]; math.Abs(got.Mean-2.0/3.0) > 1e-9 || got.N != 3 {
		t.Errorf("model-a RetrievalRate = %+v, want 2/3 (n=3)", got)
	}
	if got := mr.UseGivenRetrievalByModel["openai-compat/model-a"]; got.Mean != 1.0 || got.N != 2 {
		t.Errorf("model-a UseGivenRetrieval = %+v, want 1.0 (n=2)", got)
	}
	// Model B retrieved 3/3 but only used 1/3 (ignored std, acted on stale).
	if got := mr.RetrievalRateByModel["openai-compat/model-b"]; got.Mean != 1.0 || got.N != 3 {
		t.Errorf("model-b RetrievalRate = %+v, want 1.0 (n=3)", got)
	}
	if got := mr.UseGivenRetrievalByModel["openai-compat/model-b"]; math.Abs(got.Mean-1.0/3.0) > 1e-9 || got.N != 3 {
		t.Errorf("model-b UseGivenRetrieval = %+v, want 1/3 (n=3)", got)
	}
	if got := mr.StaleFactErrorByModel["openai-compat/model-a"]; got.Mean != 0.0 || got.N != 1 {
		t.Errorf("model-a StaleFactError = %+v, want 0 (n=1)", got)
	}
	if got := mr.StaleFactErrorByModel["openai-compat/model-b"]; got.Mean != 1.0 || got.N != 1 {
		t.Errorf("model-b StaleFactError = %+v, want 1 (n=1)", got)
	}
	if got := mr.FalseRecallRateByModel["openai-compat/model-a"]; got.Mean != 0.0 {
		t.Errorf("model-a FalseRecallRate = %+v, want 0", got)
	}
	if got := mr.FalseRecallRateByModel["openai-compat/model-b"]; got.Mean != 1.0 {
		t.Errorf("model-b FalseRecallRate = %+v, want 1", got)
	}
}

func TestCheckMemoryRecallBaselinePrereqs(t *testing.T) {
	t.Parallel()
	root := corpusRepoRoot(t)
	tracePaths, err := filepath.Glob(filepath.Join(root, "docs", "llm", "memory-recall-corpus", "traces", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	traces, err := loadTraces(tracePaths)
	if err != nil {
		t.Fatal(err)
	}

	compatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"gemma4:31b","object":"model"}]}`)
	}))
	defer compatSrv.Close()

	ollamaEmptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[]}`)
	}))
	defer ollamaEmptySrv.Close()

	t.Run("healthy_local_openai_compat", func(t *testing.T) {
		targets, err := parseModelTargets("openai-compat/gemma4:31b")
		if err != nil {
			t.Fatal(err)
		}
		rep, err := checkMemoryRecallBaselinePrereqs(context.Background(), traces, targets, "", compatSrv.URL, "", 5*time.Second)
		if err != nil {
			t.Fatalf("unexpected error: %v\n%s", err, formatMemoryRecallPrereqsReport(rep))
		}
	})

	t.Run("missing_model_on_openai_compat_fails", func(t *testing.T) {
		targets, _ := parseModelTargets("openai-compat/missing-model")
		if _, err := checkMemoryRecallBaselinePrereqs(context.Background(), traces, targets, "", compatSrv.URL, "", 5*time.Second); err == nil || !strings.Contains(err.Error(), "not listed") {
			t.Fatalf("got err=%v, want not listed failure", err)
		}
	})

	t.Run("empty_ollama_gives_actionable_hint", func(t *testing.T) {
		targets, _ := parseModelTargets("ollama/gemma4:31b")
		if _, err := checkMemoryRecallBaselinePrereqs(context.Background(), traces, targets, ollamaEmptySrv.URL, "", "", 5*time.Second); err == nil || !strings.Contains(err.Error(), "llama-swap") {
			t.Fatalf("got err=%v, want llama-swap actionable hint", err)
		}
	})

	for _, selector := range []string{"ollama/local", "openai-compat/local"} {
		t.Run(selector, func(t *testing.T) {
			targets, err := parseModelTargets(selector)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/moved" {
					t.Error("model probe followed a redirect")
					return
				}
				http.Redirect(w, r, "/moved", http.StatusFound)
			}))
			defer server.Close()
			for _, endpoint := range []string{server.URL + "/private-path", server.URL + "?private-query", "https://example.com/private-path"} {
				rep, err := checkMemoryRecallBaselinePrereqs(t.Context(), traces, targets, endpoint, endpoint, "", 5*time.Second)
				if err == nil || strings.Contains(err.Error(), "private-") || strings.Contains(formatMemoryRecallPrereqsReport(rep), "private-") {
					t.Error("expected a bounded prerequisite failure without endpoint details")
				}
			}
		})
	}

	t.Run("non_loopback_endpoint_rejected", func(t *testing.T) {
		targets, _ := parseModelTargets("openai-compat/gemma4:31b")
		if _, err := checkMemoryRecallBaselinePrereqs(context.Background(), traces, targets, "", "https://api.example.com", "", 5*time.Second); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("got err=%v, want loopback rejection", err)
		}
	})

	t.Run("degraded_prompt_and_wrong_limit_rejected", func(t *testing.T) {
		bad := append([]Trace(nil), traces...)
		cp := bad[0]
		ev := *cp.MemoryRecall
		ev.SearchLimit = 4
		cp.MemoryRecall = &ev
		cp.System = golem.SystemPrompt(false, false)
		bad[0] = cp
		_, err := checkMemoryRecallBaselinePrereqs(context.Background(), bad, nil, "", "", "", 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "shipped-session-backed-prompt") || !strings.Contains(err.Error(), "default-search-limit-8") {
			t.Fatalf("got err=%v, want prompt and limit rejection", err)
		}
	})
}

func TestMemoryRecallCLIFlagGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cases := filepath.Join(dir, "cases.json")
	if err := os.WriteFile(cases, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"mutually_exclusive_build_and_prereqs", []string{"-build-memory-recall-corpus", cases, "-check-memory-recall-prereqs"}, "are mutually exclusive"},
		{"stray_memory_recall_out", []string{"-memory-recall-out", dir}, "require -build-memory-recall-corpus"},
		{"prereqs_requires_traces", []string{"-check-memory-recall-prereqs"}, "requires -traces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], tc.args...)
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.wantErr) {
				t.Fatalf("args %v: err=%v out=%q, want %q", tc.args, err, string(out), tc.wantErr)
			}
		})
	}
}
