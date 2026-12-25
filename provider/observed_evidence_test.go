package provider_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

func openObservedTestStore(t *testing.T) (*fingerprint.SQLiteStore, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fingerprints.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	store, err := fingerprint.NewStore(context.Background(), db)
	if err != nil {
		t.Fatalf("fingerprint.NewStore: %v", err)
	}
	return store, db
}

func countEvidenceRows(t *testing.T, db *sql.DB, capName string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM capability_evidence WHERE capability = ?`, capName).Scan(&n); err != nil {
		t.Fatalf("count capability_evidence(%s): %v", capName, err)
	}
	return n
}

func countAccessRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM model_access`).Scan(&n); err != nil {
		t.Fatalf("count model_access: %v", err)
	}
	return n
}

func testToolReq(stream bool) provider.ChatRequest {
	return provider.ChatRequest{
		Model:  "gpt-test",
		Stream: stream,
		Messages: []provider.ChatMessage{
			{Role: "user", Content: "SECRET_PROMPT_SENTINEL_XYZ_987"},
		},
		Tools: []provider.Tool{{
			Type: "function",
			Function: provider.ToolFunction{
				Name:       "read_file",
				Parameters: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
			},
		}},
	}
}

func testToolResp(model string) *provider.ChatResponse {
	return &provider.ChatResponse{
		Model:   model,
		Done:    true,
		Content: "SECRET_REPLY_SENTINEL_ABC_123",
		ToolCalls: []provider.ToolCall{{
			ID:   "call_1",
			Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "read_file",
				Arguments: json.RawMessage(`{"path":"SECRET_ARG_SENTINEL.go"}`),
			},
		}},
		Usage: provider.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
	}
}

func explainFactByName(t *testing.T, exp configview.CapabilityExplanation, name string) provider.CapabilityFact {
	t.Helper()
	for _, f := range exp.Capabilities {
		if f.Capability == name {
			return f
		}
	}
	t.Fatalf("capability %q not found in %+v", name, exp.Capabilities)
	return provider.CapabilityFact{}
}

// Acceptance 8: The recorder's exported signature takes no account, key, or
// endpoint string from the host.
func TestRecordObservedRun_SignatureTakesNoAccountKeyOrEndpointString(t *testing.T) {
	fnType := reflect.TypeOf(provider.RecordObservedRun)
	if fnType.Kind() != reflect.Func || !fnType.IsVariadic() {
		t.Fatalf("RecordObservedRun must be a variadic function, got %v", fnType)
	}
	// Fixed params: (ctx, store, providerConfig, model, req, finalResp, callErr, ...opts)
	if fnType.NumIn() != 8 {
		t.Fatalf("NumIn = %d, want 8 (%v)", fnType.NumIn(), fnType)
	}
	stringParams := 0
	for i := 0; i < fnType.NumIn()-1; i++ {
		if fnType.In(i).Kind() == reflect.String {
			stringParams++
		}
	}
	// Only model (param index 3) is a string; endpoint, adapter, key, and
	// account HMAC are never separate host parameters.
	if stringParams != 1 || fnType.In(3).Kind() != reflect.String {
		t.Fatalf("expected exactly one string param (model at index 3), got %d strings in %v", stringParams, fnType)
	}
	var _ provider.ObservedProviderConfig = config.ProviderConfig{}
	var _ provider.ObservedProviderConfig = (*config.ProviderConfig)(nil)
}

// Acceptance 1: Completed streamed tool call appends at most one positive row a
// day per capability; incomplete/partial/errored stream appends nothing.
func TestRecordObservedRun_PositiveThrottlingAndIncompleteStream(t *testing.T) {
	store, db := openObservedTestStore(t)
	pc := config.ProviderConfig{
		BaseURL:   "https://api.example.test",
		APIFormat: "openai-compat",
		APIKey:    "sk-synthetic-key-1",
	}
	now := time.Now().UTC().Truncate(time.Second)
	clock := func() time.Time { return now }

	req := testToolReq(true)
	resp := testToolResp("gpt-test")

	// First completed streamed tool call -> appends chat, stream, tool_call yes.
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, resp, nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("first RecordObservedRun: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if got := countEvidenceRows(t, db, capName); got != 1 {
			t.Fatalf("after first run, %s rows = %d, want 1", capName, got)
		}
	}

	// Same day (+6h) -> throttled, zero new rows.
	now = now.Add(6 * time.Hour)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, resp, nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("second RecordObservedRun: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if got := countEvidenceRows(t, db, capName); got != 1 {
			t.Fatalf("same-day repeat %s rows = %d, want 1", capName, got)
		}
	}

	// Next day (+24h from first) -> appends one new row per capability.
	now = now.Add(18 * time.Hour)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, resp, nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("next-day RecordObservedRun: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if got := countEvidenceRows(t, db, capName); got != 2 {
			t.Fatalf("next-day %s rows = %d, want 2", capName, got)
		}
	}

	// Incomplete, partial, nil, vacuous, and errored streams append nothing.
	now = now.Add(48 * time.Hour)
	badCases := []struct {
		name string
		resp *provider.ChatResponse
		err  error
	}{
		{"nil resp", nil, nil},
		{"not done", &provider.ChatResponse{Done: false, Content: "hi"}, nil},
		{"partial", &provider.ChatResponse{Done: true, Partial: true, Content: "hi"}, nil},
		{"vacuous", &provider.ChatResponse{Done: true}, nil},
		{"transport error", resp, errors.New("connection reset")},
		{"canceled", resp, context.Canceled},
	}
	for _, tc := range badCases {
		if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, tc.resp, tc.err, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if got := countEvidenceRows(t, db, capName); got != 2 {
			t.Fatalf("after incomplete/errored runs, %s rows = %d, want 2", capName, got)
		}
	}
}

// Acceptance 2 & 3 & 5 & #issuecomment-6823090222:
// - 400/422 immediately appends unthrottled run_refused flags (never no) on used capabilities;
// - 401/403/404/429/500 flag nothing;
// - flag is cleared by next definitive direct answer (observed or probe), bypassing daily throttle;
// - probe-superseding observed answer also bypasses daily throttle;
// - explicit capability list still surfaces Flag in ExplainEvidence & ExplainCapabilities;
// - explicit sampling override flags "sampling", which stays flagged after a sampling-free retry clears chat/stream.
func TestRecordObservedRun_RefusalFlagsClearingAndExplicitList(t *testing.T) {
	store, db := openObservedTestStore(t)
	pc := config.ProviderConfig{
		BaseURL:   "https://api.example.test",
		APIFormat: "openai-compat",
		APIKey:    "sk-synthetic-flag-key",
	}
	binding, err := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}
	baseNow := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	now := baseNow
	clock := func() time.Time { return now }

	// Non-400/422 errors flag nothing and write no access row.
	for _, code := range []int{401, 403, 404, 429, 500, 503} {
		err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
			testToolReq(true), nil, &provider.HTTPStatusError{StatusCode: code}, provider.WithObservedNow(clock))
		if err != nil {
			t.Fatalf("HTTP %d RecordObservedRun: %v", code, err)
		}
	}
	if rows, err := store.EvidenceRows(context.Background(), binding.Endpoint, "gpt-test"); err != nil || len(rows) != 0 {
		t.Fatalf("non-400/422 rows = %d (err=%v), want 0", len(rows), err)
	}
	if got := countAccessRows(t, db); got != 0 {
		t.Fatalf("non-400/422 access rows = %d, want 0", got)
	}

	// Seed a positive observation at baseNow so daily throttle would normally suppress repeats.
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("seed positive: %v", err)
	}

	// Refused 400 with explicit Temperature (host_fixed_decoding case) + tools + stream.
	now = baseNow.Add(10 * time.Minute)
	refusedReq := testToolReq(true)
	refusedReq.Options.Temperature = provider.Ptr(0.2)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
		refusedReq, nil, &provider.HTTPStatusError{StatusCode: 400}, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("400 refusal: %v", err)
	}
	// Second 422 refusal 1 minute later -> never throttled, appends another set of flags.
	now = baseNow.Add(11 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
		refusedReq, nil, &provider.HTTPStatusError{StatusCode: 422}, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("422 refusal: %v", err)
	}

	// Never records a "no" row.
	rows, err := store.EvidenceRows(context.Background(), binding.Endpoint, "gpt-test")
	if err != nil {
		t.Fatalf("EvidenceRows: %v", err)
	}
	for _, r := range rows {
		if r.State == fingerprint.CapProbeNo {
			t.Fatalf("refusal unexpectedly recorded a 'no' row: %+v", r)
		}
	}
	// Two unthrottled flag rows + 1 initial positive row = 3 rows for chat/stream/tool_call; 2 flag rows for sampling.
	if got := countEvidenceRows(t, db, "tool_call"); got != 3 {
		t.Fatalf("tool_call rows = %d, want 3 (1 yes + 2 unthrottled flags)", got)
	}
	if got := countEvidenceRows(t, db, "sampling"); got != 2 {
		t.Fatalf("sampling rows = %d, want 2 (2 unthrottled flags)", got)
	}

	// Explicit capability list fixing tool_call STILL surfaces run_refused Flag in ExplainCapabilities (#741 acceptance 5).
	cfg := config.Config{
		Providers: map[string]config.ProviderConfig{"hosted": pc},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "gpt-test", Provider: "hosted", Type: "dense", Capabilities: []string{"chat", "stream", "tool_call"}},
		},
	}
	exp, err := configview.ExplainCapabilities(context.Background(), cfg, store, nil, provider.ModelKey{Provider: "hosted", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("ExplainCapabilities: %v", err)
	}
	toolFact := explainFactByName(t, exp, "tool_call")
	if toolFact.State != "yes" || toolFact.Source != "explicit" {
		t.Fatalf("tool_call fact = %+v, want state=yes source=explicit", toolFact)
	}
	if toolFact.Flag == nil || toolFact.Flag.Cause != fingerprint.DetailRunRefused || toolFact.Flag.Status != 422 {
		t.Fatalf("tool_call flag under explicit list = %+v, want cause=run_refused status=422", toolFact.Flag)
	}

	// Follow-up sampling-free request succeeds 5 minutes later (same day!):
	// bypasses daily throttle to clear chat, stream, tool_call flags while leaving sampling flagged!
	now = baseNow.Add(16 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("flag-clearing run: %v", err)
	}
	rows, _ = store.EvidenceRows(context.Background(), binding.Endpoint, "gpt-test")
	readings := fingerprint.ReadCapabilities(rows, binding.Adapter, "", now.Add(time.Second))
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if readings[capName].Flag != nil {
			t.Errorf("%s flag was not cleared by newer observed answer: %+v", capName, readings[capName].Flag)
		}
	}
	if readings["sampling"].Flag == nil || readings["sampling"].Flag.Detail != fingerprint.DetailRunRefused {
		t.Errorf("sampling flag should remain after sampling-free retry, got %+v", readings["sampling"].Flag)
	}

	// Probe-superseding observed answer bypasses daily throttle:
	// insert a newer probe answer at +20m, then observe a run at +25m (still same day).
	probeAt := baseNow.Add(20 * time.Minute)
	probeRow := fingerprint.EvidenceRow{
		KeyVersion: fingerprint.EvidenceKeyVersion, Endpoint: binding.Endpoint, Adapter: binding.Adapter,
		Model: "gpt-test", Capability: "tool_call",
		Source: fingerprint.EvidenceSourceProbe, Kind: fingerprint.EvidenceKindAnswer, State: fingerprint.CapProbeNo,
		Method: fingerprint.MethodChatStreamTools, MethodVersion: fingerprint.MethodVersion(fingerprint.MethodChatStreamTools),
		ObservedAt: probeAt,
	}
	probeRow.FreshUntil, probeRow.ExpiresAt = fingerprint.ExpiryFor(probeRow, 0)
	if err := store.AppendEvidence(context.Background(), probeRow); err != nil {
		t.Fatalf("AppendEvidence probe: %v", err)
	}
	now = baseNow.Add(25 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("probe-superseding run: %v", err)
	}
	exp, err = configview.ExplainCapabilities(context.Background(), config.Config{
		Providers: map[string]config.ProviderConfig{"hosted": pc},
	}, store, nil, provider.ModelKey{Provider: "hosted", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("ExplainCapabilities after probe supersede: %v", err)
	}
	toolFact = explainFactByName(t, exp, "tool_call")
	if toolFact.State != "yes" || toolFact.Source != "observed" {
		t.Fatalf("tool_call after superseding probe = %+v, want state=yes source=observed", toolFact)
	}
}

// Acceptance 4: Plain reply to a request that offered tools appends chat/stream
// observed yes and nothing for tool_call; zero prompt/reply/key content stored.
func TestRecordObservedRun_PlainReplyWithOfferedToolsAndZeroContentStored(t *testing.T) {
	store, db := openObservedTestStore(t)
	apiKey := "sk-SUPER-SECRET-TOKEN-99999"
	pc := config.ProviderConfig{
		BaseURL:   "https://api.example.test",
		APIFormat: "openai-compat",
		APIKey:    apiKey,
	}
	req := testToolReq(true)
	plainResp := &provider.ChatResponse{
		Model:    "gpt-test",
		Done:     true,
		Content:  "SECRET_PLAIN_REPLY_CONTENT_777",
		Thinking: "SECRET_THINKING_TRACE_888",
		Usage:    provider.Usage{PromptTokens: 12, CompletionTokens: 8, TotalTokens: 20},
	}

	if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, plainResp, nil); err != nil {
		t.Fatalf("RecordObservedRun: %v", err)
	}
	if got := countEvidenceRows(t, db, "chat"); got != 1 {
		t.Fatalf("chat rows = %d, want 1", got)
	}
	if got := countEvidenceRows(t, db, "stream"); got != 1 {
		t.Fatalf("stream rows = %d, want 1", got)
	}
	if got := countEvidenceRows(t, db, "tool_call"); got != 0 {
		t.Fatalf("tool_call rows = %d, want 0 for plain reply", got)
	}

	// Also verify malformed tool call (missing ID or non-object args or unoffered tool) appends nothing for tool_call.
	badToolResps := []*provider.ChatResponse{
		{Model: "gpt-test", Done: true, ToolCalls: []provider.ToolCall{{ID: "", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`{}`)}}}},
		{Model: "gpt-test", Done: true, ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "read_file", Arguments: json.RawMessage(`"not-an-object"`)}}}},
		{Model: "gpt-test", Done: true, ToolCalls: []provider.ToolCall{{ID: "c1", Type: "function", Function: provider.ToolCallFunction{Name: "hallucinated_tool", Arguments: json.RawMessage(`{}`)}}}},
	}
	for _, bad := range badToolResps {
		if err := provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", req, bad, nil); err != nil {
			t.Fatalf("bad tool call RecordObservedRun: %v", err)
		}
	}
	if got := countEvidenceRows(t, db, "tool_call"); got != 0 {
		t.Fatalf("tool_call rows after malformed tool calls = %d, want 0", got)
	}

	// Scan every column of capability_evidence and model_access for secret/content leakage.
	forbidden := []string{"SECRET_PROMPT", "SECRET_PLAIN_REPLY", "SECRET_THINKING", "SECRET_ARG", apiKey}
	checkTable := func(query string, cols int) {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatalf("query %q: %v", query, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			vals := make([]any, cols)
			ptrs := make([]any, cols)
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatalf("scan: %v", err)
			}
			joined := fmt.Sprint(vals...)
			for _, bad := range forbidden {
				if strings.Contains(joined, bad) {
					t.Fatalf("stored row leaked %q: %s", bad, joined)
				}
			}
		}
	}
	checkTable(`SELECT endpoint, adapter, model_name, model_digest, capability, evidence, kind, state, method, detail FROM capability_evidence`, 10)
	checkTable(`SELECT endpoint, account, model_name, state FROM model_access`, 4)
}

// Acceptance 6: model_access per-key isolation, immediate refusal override, and
// same-day answered repeat throttling.
func TestRecordObservedRun_ModelAccessPerKeyAndThrottling(t *testing.T) {
	store, db := openObservedTestStore(t)
	pcA := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-key-A"}
	pcB := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-key-B"}
	binding, err := provider.EvidenceBindingFor(pcA.BaseURL, pcA.APIFormat)
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}

	baseNow := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	now := baseNow
	clock := func() time.Time { return now }

	// Seed refused access rows for both Key A and Key B.
	if err := store.RecordModelAccess(context.Background(), binding.Endpoint, pcA.APIKey, "gpt-test", fingerprint.AccessRefused, 403, baseNow); err != nil {
		t.Fatalf("seed refused A: %v", err)
	}
	if err := store.RecordModelAccess(context.Background(), binding.Endpoint, pcB.APIKey, "gpt-test", fingerprint.AccessRefused, 403, baseNow); err != nil {
		t.Fatalf("seed refused B: %v", err)
	}

	// Key A completes a run -> appends answered immediately; Key B stays refused.
	now = baseNow.Add(5 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pcA, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("Key A run: %v", err)
	}
	expA, err := configview.ExplainCapabilities(context.Background(), config.Config{
		Providers: map[string]config.ProviderConfig{"p": pcA},
	}, store, nil, provider.ModelKey{Provider: "p", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("ExplainCapabilities A: %v", err)
	}
	if expA.Access == nil || expA.Access.State != "answered" {
		t.Fatalf("Key A access = %+v, want answered", expA.Access)
	}
	expB, err := configview.ExplainCapabilities(context.Background(), config.Config{
		Providers: map[string]config.ProviderConfig{"p": pcB},
	}, store, nil, provider.ModelKey{Provider: "p", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("ExplainCapabilities B: %v", err)
	}
	if expB.Access == nil || expB.Access.State != "refused" {
		t.Fatalf("Key B access = %+v, want refused", expB.Access)
	}

	// Same key (Key A), same day: two successes in a row append only ONE answered row.
	beforeCount := countAccessRows(t, db)
	now = baseNow.Add(15 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pcA, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("Key A second success: %v", err)
	}
	if got := countAccessRows(t, db); got != beforeCount {
		t.Fatalf("two consecutive successes on one day appended extra access row: got %d, want %d", got, beforeCount)
	}

	// Same key (Key A), same day: check saves model_refused, then another success -> reports answered!
	now = baseNow.Add(20 * time.Minute)
	if err := store.RecordModelAccess(context.Background(), binding.Endpoint, pcA.APIKey, "gpt-test", fingerprint.AccessRefused, 404, now); err != nil {
		t.Fatalf("record model_refused: %v", err)
	}
	now = baseNow.Add(25 * time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pcA, "gpt-test",
		testToolReq(true), testToolResp("gpt-test"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("Key A recovery success: %v", err)
	}
	expA, err = configview.ExplainCapabilities(context.Background(), config.Config{
		Providers: map[string]config.ProviderConfig{"p": pcA},
	}, store, nil, provider.ModelKey{Provider: "p", Model: "gpt-test"})
	if err != nil {
		t.Fatalf("ExplainCapabilities A after recovery: %v", err)
	}
	if expA.Access == nil || expA.Access.State != "answered" {
		t.Fatalf("Key A access after success->refused->success = %+v, want answered", expA.Access)
	}

	// Unresolved ${ENV} key records capability evidence without writing model_access or failing.
	pcUnresolved := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "${UNSET_KEY}"}
	accessBefore := countAccessRows(t, db)
	if err := provider.RecordObservedRun(context.Background(), store, pcUnresolved, "other-model",
		testToolReq(true), testToolResp("other-model"), nil, provider.WithObservedNow(clock)); err != nil {
		t.Fatalf("unresolved key RecordObservedRun: %v", err)
	}
	if got := countAccessRows(t, db); got != accessBefore {
		t.Fatalf("unresolved key wrote access row: got %d, want %d", got, accessBefore)
	}
}

// End-to-end fixed-caller (no Router) test: mock HTTP server -> openaicompat.Provider ->
// provider.Collect -> provider.RecordObservedRun -> SQLiteStore -> configview.ExplainCapabilities.
func TestRecordObservedRun_FixedCallerEndToEndMockHTTP(t *testing.T) {
	mode := "tool"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if mode == "refuse400" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"tools not supported"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`{"id":"1","model":"live-model","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_live","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]},"finish_reason":null}]}`,
			`{"id":"1","model":"live-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"id":"1","model":"live-model","choices":[],"usage":{"prompt_tokens":15,"completion_tokens":7,"total_tokens":22}}`,
			`[DONE]`,
		}
		for _, ev := range events {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	store, _ := openObservedTestStore(t)
	pc := config.ProviderConfig{BaseURL: srv.URL, APIFormat: "openai-compat", APIKey: "sk-fixed-caller"}
	prov := openaicompat.NewProvider(openaicompat.NewClient(pc.BaseURL, openaicompat.WithAPIKey(pc.APIKey)))

	req := testToolReq(true)
	req.Model = "live-model"
	wrapped, getFinal := provider.Collect(nil)
	callErr := prov.ChatStream(context.Background(), req, wrapped)
	final := getFinal()
	if callErr != nil {
		t.Fatalf("ChatStream: %v", callErr)
	}
	if err := provider.RecordObservedRun(context.Background(), store, pc, "live-model", req, &final, callErr); err != nil {
		t.Fatalf("RecordObservedRun success: %v", err)
	}

	cfg := config.Config{Providers: map[string]config.ProviderConfig{"fixed": pc}}
	exp, err := configview.ExplainCapabilities(context.Background(), cfg, store, nil, provider.ModelKey{Provider: "fixed", Model: "live-model"})
	if err != nil {
		t.Fatalf("ExplainCapabilities: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		f := explainFactByName(t, exp, capName)
		if f.State != "yes" || f.Source != "observed" || f.Method != fingerprint.MethodObservedRun {
			t.Errorf("%s = %+v, want yes/observed/%s", capName, f, fingerprint.MethodObservedRun)
		}
	}
	if exp.Access == nil || exp.Access.State != "answered" {
		t.Fatalf("Access = %+v, want answered", exp.Access)
	}

	// Now server refuses with HTTP 400 -> run_refused flag lands on chat, stream, tool_call.
	mode = "refuse400"
	wrapped, getFinal = provider.Collect(nil)
	callErr = prov.ChatStream(context.Background(), req, wrapped)
	final = getFinal()
	if callErr == nil {
		t.Fatal("expected HTTP 400 error")
	}
	if err := provider.RecordObservedRun(context.Background(), store, pc, "live-model", req, &final, callErr); err != nil {
		t.Fatalf("RecordObservedRun 400: %v", err)
	}
	exp, err = configview.ExplainCapabilities(context.Background(), cfg, store, nil, provider.ModelKey{Provider: "fixed", Model: "live-model"})
	if err != nil {
		t.Fatalf("ExplainCapabilities after 400: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		f := explainFactByName(t, exp, capName)
		if f.Flag == nil || f.Flag.Cause != fingerprint.DetailRunRefused || f.Flag.Status != 400 {
			t.Errorf("%s flag = %+v, want run_refused/400", capName, f.Flag)
		}
	}
}

// Ollama adapter: native tool calls without ID and listing digest resolution.
func TestRecordObservedRun_OllamaAdapterAndListingDigest(t *testing.T) {
	store, _ := openObservedTestStore(t)
	pc := config.ProviderConfig{BaseURL: "http://127.0.0.1:11434", APIFormat: "ollama"}
	binding, err := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if err := store.PublishListings(context.Background(), []fingerprint.ListingPublish{{
		Endpoint:  binding.Endpoint,
		Adapter:   binding.Adapter,
		StartedAt: now.Add(-time.Minute),
		Members:   []fingerprint.ListingMember{{Model: "qwen3:latest", Digest: "sha256:ollama123"}},
	}}); err != nil {
		t.Fatalf("PublishListings: %v", err)
	}

	req := testToolReq(true)
	req.Model = "qwen3"
	resp := &provider.ChatResponse{
		Model: "qwen3",
		Done:  true,
		ToolCalls: []provider.ToolCall{{
			// Native Ollama omits ID.
			Type: "function",
			Function: provider.ToolCallFunction{
				Name:      "read_file",
				Arguments: json.RawMessage(`{"path":"main.go"}`),
			},
		}},
		Usage: provider.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15},
	}
	if err := provider.RecordObservedRun(context.Background(), store, pc, "qwen3", req, resp, nil, provider.WithObservedNow(func() time.Time { return now })); err != nil {
		t.Fatalf("RecordObservedRun ollama: %v", err)
	}

	cfg := config.Config{Providers: map[string]config.ProviderConfig{"ollama": pc}}
	exp, err := configview.ExplainCapabilities(context.Background(), cfg, store, nil, provider.ModelKey{Provider: "ollama", Model: "qwen3"})
	if err != nil {
		t.Fatalf("ExplainCapabilities ollama: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		f := explainFactByName(t, exp, capName)
		if f.State != "yes" || f.Source != "observed" || f.Identity != "content-digest" {
			t.Errorf("ollama %s = %+v, want yes/observed/content-digest", capName, f)
		}
	}

	// A refusal's flags resolve the same listing digest, or the explanation,
	// which reads at that digest, never shows them.
	now = now.Add(time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "qwen3", req, nil,
		&provider.HTTPStatusError{StatusCode: 400}, provider.WithObservedNow(func() time.Time { return now })); err != nil {
		t.Fatalf("RecordObservedRun ollama 400: %v", err)
	}
	exp, err = configview.ExplainCapabilities(context.Background(), cfg, store, nil, provider.ModelKey{Provider: "ollama", Model: "qwen3"})
	if err != nil {
		t.Fatalf("ExplainCapabilities ollama after 400: %v", err)
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if f := explainFactByName(t, exp, capName); f.Flag == nil || f.Flag.Status != 400 {
			t.Errorf("ollama %s flag = %+v, want run_refused/400 at the listing digest", capName, f.Flag)
		}
	}
}

// An explicit digest is the identity the rows are filed under, on both paths:
// a host that knows the live digest (a registry profile) must not have it
// replaced by a stored listing's, which can be older or absent.
func TestRecordObservedRun_ExplicitDigestOverridesListing(t *testing.T) {
	store, _ := openObservedTestStore(t)
	pc := config.ProviderConfig{BaseURL: "http://127.0.0.1:11434", APIFormat: "ollama"}
	binding, err := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
	if err != nil {
		t.Fatalf("EvidenceBindingFor: %v", err)
	}
	const listed, live = "sha256:listed-old", "sha256:live-new"
	now := time.Now().UTC().Truncate(time.Second)
	clock := provider.WithObservedNow(func() time.Time { return now })
	if err := store.PublishListings(context.Background(), []fingerprint.ListingPublish{{
		Endpoint: binding.Endpoint, Adapter: binding.Adapter, StartedAt: now.Add(-time.Minute),
		Members: []fingerprint.ListingMember{{Model: "qwen3", Digest: listed}},
	}}); err != nil {
		t.Fatalf("PublishListings: %v", err)
	}
	req := provider.ChatRequest{Model: "qwen3", Stream: true}
	resp := &provider.ChatResponse{Model: "qwen3", Done: true, Content: "hi", Usage: provider.Usage{TotalTokens: 3}}

	if err := provider.RecordObservedRun(context.Background(), store, pc, "qwen3", req, resp, nil, clock, provider.WithObservedDigest(live)); err != nil {
		t.Fatalf("success: %v", err)
	}
	now = now.Add(time.Minute)
	if err := provider.RecordObservedRun(context.Background(), store, pc, "qwen3", req, nil,
		&provider.HTTPStatusError{StatusCode: 422}, clock, provider.WithObservedDigest(live)); err != nil {
		t.Fatalf("refusal: %v", err)
	}
	rows, err := store.EvidenceRows(context.Background(), binding.Endpoint, "qwen3")
	if err != nil || len(rows) != 4 {
		t.Fatalf("EvidenceRows = %d rows (err=%v), want 2 answers and 2 flags", len(rows), err)
	}
	for _, r := range rows {
		if r.Digest != live {
			t.Errorf("%s %s row filed under %q, want the explicit digest %q", r.Capability, r.Kind, r.Digest, live)
		}
	}

	if err := provider.RecordObservedRun(context.Background(), store, pc, "qwen3", req, resp, nil, provider.WithObservedDigest("sha256:a\x00b")); err == nil {
		t.Error("a digest holding a NUL was accepted")
	}
}

// Runs that finish together must not each pass the throttle: one positive row
// per capability and one answered access row, however many callers.
func TestRecordObservedRun_ConcurrentFirstRunsAppendOneRow(t *testing.T) {
	store, db := openObservedTestStore(t)
	pc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-concurrent"}
	now := time.Now().UTC().Truncate(time.Second)
	clock := provider.WithObservedNow(func() time.Time { return now })

	const callers = 16
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = provider.RecordObservedRun(context.Background(), store, pc, "gpt-test", testToolReq(true), testToolResp("gpt-test"), nil, clock)
		}()
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	for _, capName := range []string{"chat", "stream", "tool_call"} {
		if got := countEvidenceRows(t, db, capName); got != 1 {
			t.Errorf("%s rows after %d concurrent first runs = %d, want 1", capName, callers, got)
		}
	}
	if got := countAccessRows(t, db); got != 1 {
		t.Errorf("access rows after %d concurrent first runs = %d, want 1", callers, got)
	}
}

// Regression tests for review findings 1, 4, 5:
//   - RepeatPenalty only counts for sampling on ollama (not openai-compat).
//   - thinking flag uses thinkToggleActive (Think: false suppresses ThinkEffort)
//     and is cleared by a successful thinking reply (Thinking != "" or ReasoningTokens > 0).
//   - Non-streaming request with tools does not flag tool_call.
//   - Future-skewed flag does not cause unbounded duplicate observed yes writes.
func TestRecordObservedRun_ReviewEdgeCases(t *testing.T) {
	t.Run("RepeatPenalty sampling only on ollama", func(t *testing.T) {
		store, db := openObservedTestStore(t)
		oc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-1"}
		ol := config.ProviderConfig{BaseURL: "http://127.0.0.1:11434", APIFormat: "ollama"}
		req := provider.ChatRequest{
			Model:   "m",
			Stream:  true,
			Options: provider.ModelOptions{RepeatPenalty: provider.Ptr(1.2)},
		}
		if err := provider.RecordObservedRun(context.Background(), store, oc, "m", req, nil, &provider.HTTPStatusError{StatusCode: 400}); err != nil {
			t.Fatalf("oc 400: %v", err)
		}
		if got := countEvidenceRows(t, db, "sampling"); got != 0 {
			t.Fatalf("openai-compat RepeatPenalty-only wrote %d sampling rows, want 0", got)
		}
		if err := provider.RecordObservedRun(context.Background(), store, ol, "m", req, nil, &provider.HTTPStatusError{StatusCode: 400}); err != nil {
			t.Fatalf("ol 400: %v", err)
		}
		if got := countEvidenceRows(t, db, "sampling"); got != 1 {
			t.Fatalf("ollama RepeatPenalty wrote %d sampling rows, want 1", got)
		}
	})

	t.Run("thinking flag respects thinkToggleActive and clears on observed thinking", func(t *testing.T) {
		store, db := openObservedTestStore(t)
		pc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-1"}
		binding, _ := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
		now := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return now }

		// Think: false overrides ThinkEffort: "high" -> must NOT flag thinking.
		disabledReq := provider.ChatRequest{
			Model:   "m",
			Stream:  true,
			Options: provider.ModelOptions{Think: provider.Ptr(false), ThinkEffort: "high"},
		}
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", disabledReq, nil, &provider.HTTPStatusError{StatusCode: 400}, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("disabled think 400: %v", err)
		}
		if got := countEvidenceRows(t, db, "thinking"); got != 0 {
			t.Fatalf("Think=false + ThinkEffort=high flagged thinking (%d rows), want 0", got)
		}

		// Bare ThinkEffort: "high" (Think == nil) -> flags thinking on 400.
		enabledReq := provider.ChatRequest{
			Model:   "m",
			Stream:  true,
			Options: provider.ModelOptions{ThinkEffort: "high"},
		}
		now = now.Add(time.Minute)
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", enabledReq, nil, &provider.HTTPStatusError{StatusCode: 400}, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("enabled think 400: %v", err)
		}
		rows, _ := store.EvidenceRows(context.Background(), binding.Endpoint, "m")
		if r := fingerprint.ReadCapabilities(rows, binding.Adapter, "", now.Add(time.Second))["thinking"]; r.Flag == nil {
			t.Fatalf("expected thinking flag after 400")
		}

		// Subsequent completed reply with Thinking output clears the thinking flag.
		now = now.Add(2 * time.Minute)
		resp := &provider.ChatResponse{Model: "m", Done: true, Content: "answer", Thinking: "reasoning", Usage: provider.Usage{TotalTokens: 10}}
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", enabledReq, resp, nil, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("thinking success: %v", err)
		}
		rows, _ = store.EvidenceRows(context.Background(), binding.Endpoint, "m")
		r := fingerprint.ReadCapabilities(rows, binding.Adapter, "", now.Add(time.Second))["thinking"]
		if r.Flag != nil || r.Observed == nil || r.Observed.State != fingerprint.CapProbeYes {
			t.Fatalf("thinking reading after recovery = %+v, want observed yes and nil flag", r)
		}
	})

	t.Run("non-streaming tools refusal does not flag tool_call", func(t *testing.T) {
		store, db := openObservedTestStore(t)
		pc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-1"}
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", testToolReq(false), nil, &provider.HTTPStatusError{StatusCode: 400}); err != nil {
			t.Fatalf("non-streaming 400: %v", err)
		}
		if got := countEvidenceRows(t, db, "chat"); got != 1 {
			t.Fatalf("chat rows = %d, want 1", got)
		}
		if got := countEvidenceRows(t, db, "tool_call"); got != 0 {
			t.Fatalf("non-streaming tool_call rows = %d, want 0", got)
		}
	})

	t.Run("future-skewed flag does not bypass daily throttle", func(t *testing.T) {
		store, db := openObservedTestStore(t)
		pc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-1"}
		binding, _ := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
		now := time.Now().UTC().Truncate(time.Second)
		clock := func() time.Time { return now }

		// Seed initial observed yes at T0.
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", testToolReq(true), testToolResp("m"), nil, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("seed yes: %v", err)
		}
		// Insert a flag dated 30m in the future (within maxClockSkew).
		futureFlag := fingerprint.EvidenceRow{
			KeyVersion: fingerprint.EvidenceKeyVersion, Endpoint: binding.Endpoint, Adapter: binding.Adapter,
			Model: "m", Capability: "chat", Source: fingerprint.EvidenceSourceObserved,
			Kind: fingerprint.EvidenceKindFlag, State: fingerprint.CapProbeFlagged,
			Method: fingerprint.MethodObservedRun, MethodVersion: fingerprint.MethodVersion(fingerprint.MethodObservedRun),
			Detail: fingerprint.DetailRunRefused, HTTPStatus: 400, ObservedAt: now.Add(30 * time.Minute),
		}
		if err := store.AppendEvidence(context.Background(), futureFlag); err != nil {
			t.Fatalf("AppendEvidence future flag: %v", err)
		}
		// Running at T0+1m cannot clear the T0+30m flag -> must stay throttled.
		now = now.Add(time.Minute)
		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", testToolReq(true), testToolResp("m"), nil, provider.WithObservedNow(clock)); err != nil {
			t.Fatalf("same-day run under future flag: %v", err)
		}
		if got := countEvidenceRows(t, db, "chat"); got != 2 {
			t.Fatalf("chat rows = %d (1 yes + 1 future flag), want 2 (no duplicate yes while flag is in future)", got)
		}
	})

	t.Run("a newer probe answer clears a run_refused flag", func(t *testing.T) {
		store, _ := openObservedTestStore(t)
		pc := config.ProviderConfig{BaseURL: "https://api.example.test", APIFormat: "openai-compat", APIKey: "sk-1"}
		binding, _ := provider.EvidenceBindingFor(pc.BaseURL, pc.APIFormat)
		cfg := config.Config{Providers: map[string]config.ProviderConfig{"hosted": pc}}
		key := provider.ModelKey{Provider: "hosted", Model: "m"}
		flaggedAt := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

		if err := provider.RecordObservedRun(context.Background(), store, pc, "m", testToolReq(true), nil,
			&provider.HTTPStatusError{StatusCode: 400}, provider.WithObservedNow(func() time.Time { return flaggedAt })); err != nil {
			t.Fatalf("400 refusal: %v", err)
		}
		exp, err := configview.ExplainCapabilities(context.Background(), cfg, store, nil, key)
		if err != nil {
			t.Fatalf("ExplainCapabilities: %v", err)
		}
		if f := explainFactByName(t, exp, "tool_call"); f.Flag == nil {
			t.Fatal("no tool_call flag after the refusal")
		}

		probe := fingerprint.EvidenceRow{
			KeyVersion: fingerprint.EvidenceKeyVersion, Endpoint: binding.Endpoint, Adapter: binding.Adapter,
			Model: "m", Capability: "tool_call",
			Source: fingerprint.EvidenceSourceProbe, Kind: fingerprint.EvidenceKindAnswer, State: fingerprint.CapProbeYes,
			Method: fingerprint.MethodChatStreamTools, MethodVersion: fingerprint.MethodVersion(fingerprint.MethodChatStreamTools),
			Detail: fingerprint.DetailToolCalled, ObservedAt: flaggedAt.Add(time.Minute),
		}
		probe.FreshUntil, probe.ExpiresAt = fingerprint.ExpiryFor(probe, 0)
		if err := store.AppendEvidence(context.Background(), probe); err != nil {
			t.Fatalf("AppendEvidence probe: %v", err)
		}
		exp, err = configview.ExplainCapabilities(context.Background(), cfg, store, nil, key)
		if err != nil {
			t.Fatalf("ExplainCapabilities after the probe: %v", err)
		}
		if f := explainFactByName(t, exp, "tool_call"); f.Flag != nil || f.State != "yes" || f.Source != "probe" {
			t.Errorf("tool_call after a newer probe yes = %+v, want yes/probe and no flag", f)
		}
		// The probe answered tool_call only: chat keeps its flag.
		if f := explainFactByName(t, exp, "chat"); f.Flag == nil {
			t.Error("the probe's tool_call answer cleared the chat flag")
		}
	})
}
