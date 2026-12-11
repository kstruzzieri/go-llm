package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/internal/opsbackend"
	"github.com/kstruzzieri/go-llm/internal/opsfixture"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
	"github.com/kstruzzieri/go-llm/internal/workbenchhttp"
	"github.com/kstruzzieri/go-llm/signing"

	_ "modernc.org/sqlite"
)

func parseDocJSON(t *testing.T, raw string) *config.Document {
	t.Helper()
	doc, err := config.ParseDocument([]byte(raw), config.Origin{Source: config.OriginExplicit, Path: "/tmp/models.json"}, config.DocumentOptions{})
	if err != nil {
		t.Fatalf("ParseDocument: %v", err)
	}
	return doc
}

func TestWorkbenchReloadGenerationFencingRevertAndHistoryPreservation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfgR1 := `{
		"providers": {"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`
	cfgR2SameSpecs := `{
		"providers": {"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}},
		"models": {
			"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"},
			"fast": {"provider": "local", "name": "qwen3:4b", "type": "dense"}
		},
		"defaults": {"chat": "fast"}
	}`
	cfgR3NewSpecs := `{
		"providers": {"local": {"base_url": "http://127.0.0.1:9090", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`

	docR1 := parseDocJSON(t, cfgR1)
	prov := newWorkbenchProvider(ctx, docR1, defaultWorkbenchDeps())
	defer prov.closeTicks()

	// Capture generation 1 tick target before reload.
	gen1, src1, tickCtx1 := prov.snapshotTickTarget()
	if gen1 != 1 {
		t.Fatalf("initial gen = %d, want 1", gen1)
	}

	// 1. Malformed edit keeps last-good (gen=1, docR1) and sets reloadDiag.
	_, badErr := config.ParseDocument([]byte(`{invalid json`), config.Origin{Source: config.OriginExplicit}, config.DocumentOptions{})
	prov.applyReloadResult(nil, badErr)
	if notice := prov.OpsConfigNotice(); notice == nil || notice.Tone != "warn" {
		t.Fatalf("expected reloadDiag warning notice after malformed edit, got %+v", notice)
	}
	if st := prov.state.Load(); st.gen != 1 || st.revision != docR1.Revision() {
		t.Fatalf("malformed edit must keep last-good gen=1 rev=%s, got gen=%d rev=%s", docR1.Revision(), st.gen, st.revision)
	}

	// 2. Reverting file back to exact original R1 bytes MUST clear reloadDiag!
	prov.applyReloadResult(parseDocJSON(t, cfgR1), nil)
	if notice := prov.OpsConfigNotice(); notice != nil {
		t.Fatalf("revert to R1 failed to clear reloadDiag: %+v", notice)
	}

	// 3. Reloading with unchanged backend specs preserves collector pointer while
	// bumping gen++ and swapping config/revision atomically.
	docR2 := parseDocJSON(t, cfgR2SameSpecs)
	resynced := prov.applyReloadResult(docR2, nil)
	if resynced {
		t.Fatal("specs-unchanged reload should preserve collector without resync")
	}
	st2 := prov.state.Load()
	if st2.gen != 2 || st2.revision != docR2.Revision() {
		t.Fatalf("after specs-unchanged reload: gen=%d rev=%s, want gen=2 rev=%s", st2.gen, st2.revision, docR2.Revision())
	}
	if st2.src.collector != src1.collector {
		t.Fatal("specs-unchanged reload constructed a new collector instead of preserving history")
	}

	// 4. Stale gen=1 tick commit MUST be discarded after gen bumped to 2.
	if prov.commitObservations(gen1, opsbackend.Observations{}) {
		t.Fatal("commitObservations accepted stale gen=1 tick after gen bumped to 2")
	}
	if !prov.commitObservations(st2.gen, st2.obs) {
		t.Fatal("commitObservations rejected matching gen=2 tick")
	}

	// 5. Reloading with changed backend specs cancels old tickCtx, swaps collector,
	// bumps gen++, and triggers resync.
	docR3 := parseDocJSON(t, cfgR3NewSpecs)
	if !prov.applyReloadResult(docR3, nil) {
		t.Fatal("specs-changed reload should trigger resync")
	}
	if tickCtx1.Err() == nil {
		t.Fatal("specs-changed reload must cancel superseded tickCtx")
	}
	st3 := prov.state.Load()
	if st3.gen != 3 || st3.src.collector == src1.collector {
		t.Fatalf("specs-changed reload: gen=%d sameCollector=%v, want gen=3 new collector", st3.gen, st3.src.collector == src1.collector)
	}
}

// A reload that keeps the collector must keep the clock it stamps with: a
// fresh clock beside the old collector reads every observation as a clock
// jump, and view() then drops every reading until restart.
func TestWorkbenchReloadKeepsCollectorClock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := `{
		"providers": {"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`
	cfgSameSpecs := `{
		"providers": {"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}},
		"models": {
			"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"},
			"fast": {"provider": "local", "name": "qwen3:4b", "type": "dense"}
		},
		"defaults": {"chat": "fast"}
	}`
	prov := newWorkbenchProvider(ctx, parseDocJSON(t, cfg), defaultWorkbenchDeps())
	defer prov.closeTicks()

	// Drive the first generation from a controllable clock.
	wall := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mono time.Duration
	clock := opsbackend.Clock{Wall: func() time.Time { return wall }, Mono: func() time.Duration { return mono }}
	st := prov.state.Load()
	src := *st.src
	src.clock = clock
	src.collector = opsbackend.NewCollector(st.specs, opsbackend.Options{Interval: src.interval, Clock: clock})
	next := *st
	next.src = &src
	next.obs = src.collector.InitialObservations()
	prov.state.Store(&next)

	// Time passes on that clock, well past the 1 s skew threshold.
	wall = wall.Add(10 * time.Second)
	mono += 10 * time.Second

	if prov.applyReloadResult(parseDocJSON(t, cfgSameSpecs), nil) {
		t.Fatal("specs-unchanged reload should not resync")
	}
	st2 := prov.state.Load()
	if st2.src.collector != src.collector {
		t.Fatal("specs-unchanged reload replaced the collector")
	}
	for name, obs := range map[string]opsbackend.Observations{
		"carried observation": st2.obs,
		"later observation":   st2.src.collector.InitialObservations(),
	} {
		if snap := st2.src.view(obs, opsview.ModeServe); snap.TimingUncertain {
			t.Errorf("%s after specs-unchanged reload is timing_uncertain: the reloaded source measures skew on a clock the reused collector never used", name)
		}
	}
}

func TestWorkbenchConfiglessToConfiguredTransitions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start configless (doc == nil).
	prov := newWorkbenchProvider(ctx, nil, defaultWorkbenchDeps())
	defer prov.closeTicks()

	if st := prov.state.Load(); st.doc != nil || st.revision != "" {
		t.Fatalf("expected configless initial state, got %+v", st)
	}
	if snap := prov.OpsSnapshot(); snap.Config.Ready {
		t.Fatal("expected OpsSnapshot.Config.Ready = false when configless")
	}

	// Transition configless -> configured.
	doc := parseDocJSON(t, `{
		"providers": {"local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}},
		"models": {"chat": {"provider": "local", "name": "qwen3:8b", "type": "dense"}},
		"defaults": {"chat": "chat"}
	}`)
	prov.applyReloadResult(doc, nil)
	if st := prov.state.Load(); st.doc == nil || st.revision != doc.Revision() || st.gen != 2 {
		t.Fatalf("configless -> configured failed: gen=%d rev=%s", st.gen, st.revision)
	}

	// Transition configured -> configless (doc == nil).
	prov.applyReloadResult(nil, nil)
	if st := prov.state.Load(); st.doc != nil || st.revision != "" || st.gen != 3 {
		t.Fatalf("configured -> configless failed: gen=%d doc=%v rev=%s", st.gen, st.doc, st.revision)
	}
}

func TestWorkbenchEndToEndPrivacySentinelsAndQueryFreeRoutes(t *testing.T) {
	// Unique planted sentinels covering every §4.7 sensitive source.
	const (
		privateModelPath      = "/models/private-test-dir/workbench.gguf"
		sentinelGoal          = "SENTINEL_CHECKPOINT_GOAL_937_DO_NOT_LEAK"
		sentinelPriorContent  = "SENTINEL_PRIOR_FILE_BYTES_937_DO_NOT_LEAK"
		sentinelRelPath       = "secret_dir_937/private_vault_file_937.go"
		sentinelTracePrompt   = "SENTINEL_TRACE_REQUEST_GOAL_937_DO_NOT_LEAK"
		sentinelTraceSystem   = "SENTINEL_TRACE_SYSTEM_937_DO_NOT_LEAK"
		sentinelTraceToolOut  = "SENTINEL_TRACE_TOOL_OUTPUT_937_DO_NOT_LEAK"
		sentinelEnvSecret     = "SENTINEL_EXPANDED_ENV_KEY_937_DO_NOT_LEAK"
		sentinelLiteralKey    = "sk-SENTINEL_LITERAL_API_KEY_937_DO_NOT_LEAK"
		sentinelRecipeGoal    = "SENTINEL_RECIPE_GOAL_937_DO_NOT_LEAK"
		sentinelRecipeContext = "SENTINEL_RECIPE_CONTEXT_937_DO_NOT_LEAK"
		sentinelRecipeDefault = "SENTINEL_RECIPE_DEFAULT_937_DO_NOT_LEAK"
		sentinelConsultBin    = "SENTINEL_CONSULT_EXEC_937_DO_NOT_LEAK"
	)

	rootTmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rootTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(rootTmp, "data")
	wsDir := filepath.Join(rootTmp, "workspace")
	storeRoot := filepath.Join(rootTmp, "cfgroot")
	commandsDir := filepath.Join(rootTmp, "commands")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(commandsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "golem", "traces"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Telemetry.jsonl + content-full trace file with trace sentinels.
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	telBytes, _ := json.Marshal(map[string]any{
		"schema_version": agenttrace.SchemaVersion,
		"run_id":         "run-privacy-1",
		"span_id":        "run-privacy-1-run",
		"kind":           "run",
		"started_at":     t0.Format(time.RFC3339Nano),
		"duration_ms":    420,
		"steps":          1,
		"status":         "completed",
		"stop_reason":    "completed",
	})
	modelStep := mustMarshal(t, map[string]any{
		"schema_version": agenttrace.SchemaVersion, "run_id": "run-privacy-1", "kind": "model_step",
		"span_id": "run-privacy-step", "model": "local/" + privateModelPath, "planned_model": "local/" + privateModelPath,
	})
	telBytes = append(telBytes, '\n')
	telBytes = append(telBytes, modelStep...)
	if err := os.WriteFile(filepath.Join(dataDir, "golem", "telemetry.jsonl"), append(telBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	traceJSON := `{"request":{"goal":"` + sentinelTracePrompt + `","system":"` + sentinelTraceSystem + `"},"tool_output":"` + sentinelTraceToolOut + `"}`
	if err := os.WriteFile(filepath.Join(dataDir, "golem", "traces", "run-privacy-1.json"), []byte(traceJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Signed checkpoint DB + Ed25519 key with goal, prior_content, and relative path sentinels.
	canonWS, err := agenttools.CanonicalWorkspaceRoot(wsDir)
	if err != nil {
		t.Fatal(err)
	}
	wsHash := agenttools.ContentHash([]byte(canonWS))
	dbPath := filepath.Join(dataDir, "golem", "checkpoints", wsHash[:16]+".db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	signer, _, err := signing.LoadOrCreateEd25519(filepath.Join(dataDir, "golem", "signing", "agent-ed25519.pem"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE checkpoints (id INTEGER PRIMARY KEY AUTOINCREMENT, created_at TEXT NOT NULL, goal TEXT NOT NULL, state TEXT NOT NULL)`,
		`CREATE TABLE checkpoint_files (id INTEGER PRIMARY KEY AUTOINCREMENT, checkpoint_id INTEGER NOT NULL, path TEXT NOT NULL, prior_content BLOB, prior_hash TEXT NOT NULL, existed INTEGER NOT NULL, after_hash TEXT NOT NULL, summary TEXT NOT NULL, at TEXT NOT NULL, applied INTEGER NOT NULL, restored INTEGER NOT NULL, after_mode INTEGER, forward_mutation_id TEXT, inverse_mutation_id TEXT)`,
		`CREATE TABLE mutation_receipts (sequence INTEGER PRIMARY KEY AUTOINCREMENT, mutation_id TEXT NOT NULL UNIQUE, intent_json TEXT NOT NULL, applied_json TEXT)`,
		`PRAGMA user_version = 3`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	hBefore := agenttools.ContentHash([]byte(sentinelPriorContent))
	hAfter := agenttools.ContentHash([]byte("after"))
	mutID := rand.Text()
	body := agenttools.MutationReceiptBody{
		Kind: "intent", MutationID: mutID, WorkspaceHash: wsHash, Path: sentinelRelPath,
		BeforeHash: hBefore, AfterHash: hAfter, Timestamp: t0.Format(time.RFC3339Nano), AgentID: signer.KeyID(),
	}
	intentRec, err := agenttools.SignMutationReceipt(context.Background(), signer, body)
	if err != nil {
		t.Fatal(err)
	}
	body.Kind = "applied"
	body.Timestamp = t0.Add(time.Second).Format(time.RFC3339Nano)
	appliedRec, err := agenttools.SignMutationReceipt(context.Background(), signer, body)
	if err != nil {
		t.Fatal(err)
	}
	ib, _ := json.Marshal(intentRec)
	ab, _ := json.Marshal(appliedRec)
	if _, err := db.Exec(`INSERT INTO checkpoints(created_at, goal, state) VALUES (?, ?, 'completed')`, t0.Format(time.RFC3339), sentinelGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO checkpoint_files(checkpoint_id, path, prior_content, prior_hash, existed, after_hash, summary, at, applied, restored) VALUES (1, ?, ?, ?, 1, ?, 'edit', ?, 1, 0)`,
		sentinelRelPath, []byte(sentinelPriorContent), hBefore, hAfter, t0.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO mutation_receipts(mutation_id, intent_json, applied_json) VALUES (?, ?, ?)`, mutID, string(ib), string(ab)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// 3. Recipe with goal, context, default sentinels.
	recipeJSON := `{"version":1,"name":"audit-check","description":"Check repo","inputs":[{"name":"branch","description":"Ref","default":"` + sentinelRecipeDefault + `"}],"goal":"` + sentinelRecipeGoal + ` {{branch}}","context":"` + sentinelRecipeContext + `"}`
	if err := os.WriteFile(filepath.Join(commandsDir, "audit-check.recipe.json"), []byte(recipeJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. Consultants file with command path & SHA256 digest sentinels.
	consultExec := filepath.Join(rootTmp, sentinelConsultBin)
	consultExecBody := []byte("#!/bin/sh\necho ok\n")
	if err := os.WriteFile(consultExec, consultExecBody, 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(consultExecBody)
	sentinelConsultSHA := hex.EncodeToString(sum[:])
	consultPath := filepath.Join(rootTmp, "consultants.json")
	consultJSON := `{"version":1,"consultants":[{"name":"claude-arch","adapter":"claude","command":` + string(mustMarshal(t, consultExec)) + `,"sha256":"` + sentinelConsultSHA + `","model":"opus","trusted_process_egress":true}]}`
	if err := os.WriteFile(consultPath, []byte(consultJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. models.json with local fixture + env-ref secret + literal api_key secret.
	f := opsfixture.NewLlamaSwap(t)
	cfgPath := filepath.Join(rootTmp, "models.json")
	cfgBody := `{
		"providers": {
			"local": {"base_url": ` + string(mustMarshal(t, f.URL())) + `, "api_format": "openai-compat"},
			"cloud_env": {"base_url": "https://api.example.com", "api_format": "openai-compat", "api_key": "${WORKBENCH_ENV_SECRET_937}"},
			"cloud_lit": {"base_url": "https://lit.example.com", "api_format": "openai-compat", "api_key": "` + sentinelLiteralKey + `"}
		},
		"models": {
			"chat": {"provider": "local", "name": "` + privateModelPath + `", "type": "dense"}
		},
		"defaults": {"chat": "chat"}
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	lookupEnv := func(name string) (string, bool) {
		if name == "WORKBENCH_ENV_SECRET_937" {
			return sentinelEnvSecret, true
		}
		return "", false
	}
	loadDoc := func(p string) (*config.Document, error) {
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil, rerr
		}
		return config.ParseDocument(raw, config.Origin{Source: config.OriginExplicit, Path: p}, config.DocumentOptions{LookupEnv: lookupEnv})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &safeBuffer{}
	errOut := &safeBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runWorkbenchWithDeps(ctx, cfgPath, strings.NewReader(""), out, errOut, workbenchDeps{
			outIsTTY:       func(io.Writer) bool { return true },
			inIsTTY:        func(io.Reader) bool { return false },
			interval:       200 * time.Millisecond,
			reloadInterval: 200 * time.Millisecond,
			dataDirBase:    dataDir,
			workspaceRoot:  wsDir,
			storeRoot:      storeRoot,
			commandsDir:    commandsDir,
			consultPath:    consultPath,
			lookupEnv:      lookupEnv,
			loadDoc:        loadDoc,
		})
	}()

	links := waitForLinks(t, out, 1)
	base, secret := parseBaseAndSecret(t, links[0][0])
	client := workbenchTestClient()
	status, token, redeemBody := workbenchRedeem(t, client, base, secret)
	if status != http.StatusCreated || token == "" {
		t.Fatalf("redeem status=%d body=%s", status, string(redeemBody))
	}

	// Query-free enforcement on new endpoints.
	for _, badPath := range []string{"/api/v1/runs?run=1", "/api/v1/config?profile=active"} {
		req, _ := http.NewRequest(http.MethodGet, base+badPath, nil)
		req.Header.Set("Origin", base)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set(workbenchhttp.HeaderSession, token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s status = %d, want 400 (query-free)", badPath, resp.StatusCode)
		}
	}

	sentinels := []string{
		privateModelPath,
		sentinelGoal,
		sentinelPriorContent,
		sentinelRelPath,
		sentinelTracePrompt,
		sentinelTraceSystem,
		sentinelTraceToolOut,
		sentinelEnvSecret,
		sentinelLiteralKey,
		sentinelRecipeGoal,
		sentinelRecipeContext,
		sentinelRecipeDefault,
		sentinelConsultBin,
		sentinelConsultSHA,
		"BEGIN PRIVATE KEY",
		rootTmp,
	}

	// Fetch every route and scan all responses + stderr for zero sentinel leaks.
	for _, route := range []string{"/", "/api/v1/meta", "/api/v1/ops/snapshot", "/api/v1/ops/board", "/api/v1/runs", "/api/v1/config"} {
		req, _ := http.NewRequest(http.MethodGet, base+route, nil)
		if strings.HasPrefix(route, "/api/") {
			req.Header.Set("Origin", base)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set(workbenchhttp.HeaderSession, token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", route, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", route, resp.StatusCode, string(body))
		}
		text := string(body)
		switch route {
		case "/api/v1/ops/snapshot", "/api/v1/ops/board", "/api/v1/runs", "/api/v1/config":
			if !strings.Contains(text, "local/"+workbenchfmt.Model(privateModelPath)) {
				t.Errorf("%s missing shared model alias", route)
			}
		}
		for _, s := range sentinels {
			if strings.Contains(text, s) {
				t.Fatalf("route %s leaked sentinel %q", route, s)
			}
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runWorkbench shutdown error: %v", err)
	}
	stderrText := errOut.String()
	for _, s := range sentinels {
		if strings.Contains(stderrText, s) {
			t.Fatalf("stderr leaked sentinel %q", s)
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWorkbenchReadsSignedCheckpointWriter(t *testing.T) {
	fx := newAuditWorkspaceFixture(t)
	ctx := t.Context()
	path, before, goal := "fixture/synthetic-receipt-path.go", "synthetic-prior-content-942", "synthetic-goal-942"
	afterHash := agenttools.ContentHash([]byte("after"))
	for _, apply := range []bool{true, false} {
		body := fx.body(path, agenttools.ContentHash([]byte(before)), afterHash)
		rec := agenttools.MutationRecord{Path: path, PriorContent: []byte(before), Existed: true, AfterHash: afterHash, At: testNow}
		_, ref, err := fx.store.prepareSignedIntent(ctx, goal, testNow, rec, fx.raw(body))
		if err != nil {
			t.Fatal(err)
		}
		if apply {
			body.Kind = "applied"
			if err := fx.store.commitSignedIntent(ctx, ref, fx.raw(body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := fx.store.Close(); err != nil {
		t.Fatal(err)
	}
	r := runview.NewReader(runview.Options{DataDirBase: os.Getenv("XDG_DATA_HOME"), WorkspaceRoot: fx.root})
	ledger := r.Snapshot(ctx, opsview.Snapshot{}).Receipts
	if ledger.State != runview.LedgerStateOK || ledger.Counts.VerifiedApplied != 1 || ledger.Counts.VerifiedIntentOnly != 1 {
		t.Fatalf("state=%s key=%s counts=%+v (hash=%s expected=%s)", ledger.State, ledger.KeyState, ledger.Counts, ledger.WorkspaceHashShort, fx.store.workspaceHash[:12])
	}
	b, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	for _, str := range []string{path, before, goal} {
		if strings.Contains(string(b), str) {
			t.Fatal("private fixture field in ledger")
		}
	}

	if runtime.GOOS != "windows" {
		keyDir := filepath.Dir(fx.key)
		for _, tc := range []struct {
			mode     os.FileMode
			state    string
			verified int
		}{{0755, runview.KeyStateUnsafe, 0}, {0700, runview.KeyStateAvailable, 1}} {
			if err := os.Chmod(keyDir, tc.mode); err != nil {
				t.Fatal(err)
			}
			next := r.Snapshot(ctx, opsview.Snapshot{}).Receipts
			if next.KeyState != tc.state || next.Counts.VerifiedApplied != tc.verified {
				t.Fatalf("after chmod %o, key %s, counts %+v", tc.mode, next.KeyState, next.Counts)
			}
		}
	}
}
