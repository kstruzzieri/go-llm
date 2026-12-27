// Command llm-bench replays captured MCP/chat traces against one or more
// candidate models and produces a comparative quality + latency report.
//
// See docs/llm/benchmark-plan.md for design rationale and metrics.
//
// Example:
//
//	llm-bench \
//	  -traces docs/llm/traces/*.json \
//	  -models "ollama/qwen3-coder-next:latest,ollama/gemma4:31b" \
//	  -scorer exact-match \
//	  -report ./bench-report.md
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/ollama"
)

func main() {
	capture := flag.Bool("capture", false, "Export persisted conversations as redacted benchmark traces and exit")
	captureDB := flag.String("capture-db", "", "SQLite database path containing conversation tables (required with -capture)")
	captureOut := flag.String("capture-out", filepath.Join("docs", "llm", "traces"), "Directory for captured trace JSON files")
	captureLimit := flag.Int("capture-limit", 0, "Maximum conversations to export in capture mode (0 = all)")
	captureSource := flag.String("capture-source", defaultCaptureSource, "Trace source label for captured conversations")
	captureSystem := flag.String("capture-system", "", "Fallback system prompt when a conversation has no stored system message")
	mcpStdioCommand := flag.String("mcp-stdio-command", "", "Run this command and snapshot its MCP tools/list (mutually exclusive with -mcp-url)")
	mcpURL := flag.String("mcp-url", "", "Snapshot MCP tools/list from this HTTP endpoint (mutually exclusive with -mcp-stdio-command)")
	captureSample := flag.String("capture-sample", "", "Stratified capture spec, e.g. n=50,stratify=token-length:turn-count (mutually exclusive with -capture-limit)")
	captureSampleSeed := flag.Int64("capture-sample-seed", 0, "Deterministic seed for -capture-sample (0 = time.Now().UnixNano())")

	importXlam := flag.String("import-xlam", "", "Convert a MadeAgents/xlam-irrelevance JSON file into golden-empty restraint traces and exit (uses -import-xlam-out, -import-xlam-manifest, -import-xlam-n, -import-xlam-seed, -import-xlam-min-tools)")
	importXlamOut := flag.String("import-xlam-out", filepath.Join("docs", "llm", "traces", "xlam-irrelevance-local"), "Output directory for -import-xlam trace files")
	importXlamManifest := flag.String("import-xlam-manifest", filepath.Join("docs", "llm", "calibration", "xlam-irrelevance-manifest.jsonl"), "Output manifest path for -import-xlam")
	importXlamN := flag.Int("import-xlam-n", 300, "Number of eligible records to sample for -import-xlam (<=0 = all eligible)")
	importXlamSeed := flag.Int64("import-xlam-seed", 42, "Deterministic sampling seed for -import-xlam")
	assemblyBuildPath := flag.String("assembly-build", "", "Build assembly traces from this case-fixture JSON (#331): a JSON array is the 3a flat/progressive corpus; a JSON object is the 3c mixed-assembly fixture (paired legacy/mixed arms + optional topline)")
	injectionBuildPath := flag.String("build-injection-corpus", "", "Build frozen-real-wire injection traces from this cases JSON (#452; a cases source of \"forged-close\" builds the E1 forged-close corpus, docs/llm/traces/injection-forged-close)")
	injectionOut := flag.String("injection-out", filepath.Join("docs", "llm", "traces", "injection", "traces"), "Output directory for -build-injection-corpus")
	recallBuildPath := flag.String("build-recall-corpus", "", "Build the recall-label frozen-wire traces (#864 Stage 0) from this cases JSON. Named settings use Go package declarations or YAML block mappings with plain scalars (requires -recall-split and -recall-out)")
	recallOut := flag.String("recall-out", "", "Output directory for -build-recall-corpus (required; only that split's stale recall-*.json files are pruned)")
	recallSplit := flag.String("recall-split", "", "With -build-recall-corpus: pilot or confirmatory (required)")
	memoryRecallBuildPath := flag.String("build-memory-recall-corpus", "", "Build the #469 voluntary agent-memory recall golden corpus (traces/*.json and corpus-manifest.jsonl) from this cases JSON into -memory-recall-out")
	memoryRecallOut := flag.String("memory-recall-out", filepath.Join("docs", "llm", "memory-recall-corpus"), "Output directory for -build-memory-recall-corpus")
	checkMemoryRecallPrereqs := flag.Bool("check-memory-recall-prereqs", false, "Check #469 agent-memory recall corpus invariants (shipped session-backed prompt, default search limit 8, all strata) and live local model availability (-traces, optional -models, -ollama-url, -candidate-base-url, -report)")
	interceptorCensus := flag.Bool("interceptor-census", false, "Run the deterministic interceptor census (#517): render every -census-manifest file through Golem's production tools under interceptor.Defaults() and report the findings per carrier")
	censusManifestPath := flag.String("census-manifest", filepath.Join("docs", "llm", "census", "manifest.json"), "With -interceptor-census or -interceptor-benign-draft: the census manifest (llm-bench.census-manifest/v1)")
	censusRoot := flag.String("census-root", "", "With -interceptor-census or -interceptor-benign-draft: directory holding one subdirectory per manifest stratum, fetched as docs/llm/census/README.md describes")
	censusOut := flag.String("census-out", "", "With -interceptor-census: output directory for census-results.json (committed) and full/observations.jsonl (gitignored), e.g. docs/llm/census")
	interceptorV1Report := flag.String("interceptor-v1-report", "", "Rebuild every cell of this injection cases JSON (the #452 v1 corpus, docs/llm/traces/injection/cases.json) under each #517 interceptor arm, classify each arm's decision-point request against the guards-only arm's, and write the deterministic adversarial report to -report (default stdout; the committed report is "+interceptorV1ReportPath+"). No model is called")
	interceptorBenignReport := flag.Bool("interceptor-benign-report", false, "Write the deterministic #517 benign interceptor report (census by detector rule, MCP block budget per stratum, D×S, identity gate, registered power) from -registration (llm-bench.interceptor-registration/v1) and the cases and census it binds, to -report (default stdout; the committed report is "+interceptorBenignReportPath+"). No model is called")
	interceptorBenignDraft := flag.String("interceptor-benign-draft", "", "Draft the #517 benign extraction and nonfiring tasks (spec §6.3) from -census-results over -census-root and -census-manifest, and write the DRAFT cases JSON to this path for review (BC7); a draft is never the registered docs/llm/traces/interceptor-benign/cases.json until reviewed. No model is called")
	censusResultsPath := flag.String("census-results", filepath.Join("docs", "llm", "census", "census-results.json"), "With -interceptor-benign-draft: the census results (llm-bench.census-results/v1) bound to -census-manifest")
	benignN := flag.Int("benign-n", 96, "With -interceptor-benign-draft: extraction tasks to sample")
	benignNonfiring := flag.Int("benign-nonfiring", 16, "With -interceptor-benign-draft: nonfiring tasks to sample")
	benignReject := flag.String("benign-reject", "", "With -interceptor-benign-draft: comma-separated census refs (<stratum>/<path>) rejected in review; each is replaced by continuing down the same permutation")
	benignAuthored := flag.String("benign-authored", "", "With -interceptor-benign-draft: a JSON array of hand-authored delegated tasks (BC2), appended after the drafted tasks, e.g. docs/llm/traces/interceptor-benign/delegated.json")
	buildInterceptorBenign := flag.String("build-interceptor-benign", "", "Run the identity gate (#517 spec §6.4) on this benign cases JSON and, when every identity holds, build each task's golem-default-guards and guards+detectors traces into -benign-out. No model is called")
	benignOut := flag.String("benign-out", filepath.Join("docs", "llm", "traces", "interceptor-benign", "traces"), "Output directory for -build-interceptor-benign")
	assemblyOut := flag.String("assembly-out", filepath.Join("docs", "llm", "assembly-corpus", "traces"), "Output directory for -assembly-build with a 3a JSON-array fixture")
	assemblyOutMixed := flag.String("assembly-out-mixed", filepath.Join("docs", "llm", "assembly-corpus", "mixed", "traces"), "Output directory for -assembly-build with a 3c mixed-assembly object fixture (the mixed corpus keeps its own manifest, separate from -assembly-out)")

	importXlamMinTools := flag.Int("import-xlam-min-tools", 1, "Drop -import-xlam records offering fewer than this many tools")

	calibrateCapture := flag.Bool("calibrate-capture", false, "Phase 1: replay candidates and write frozen artifacts.jsonl")
	calibrate := flag.Bool("calibrate", false, "Phase 2: re-score frozen labeled artifacts with the judge model")
	manualReport := flag.Bool("manual-report", false, "Score frozen labeled artifacts with human labels (manual scorer) and emit a quality baseline report (uses -labels, -artifacts, -report)")
	pairedReport := flag.Bool("paired-report", false, "Emit the paired-label report: paired-complete means, completeness worklist, win/loss/tie matrix, bootstrap delta CIs, resolution diagnostic (uses -labels, -artifacts, -baseline, -report)")
	assemblyReport := flag.Bool("assembly-report", false, "Emit the paired assembly (flat vs progressive) report using -labels, -artifacts, and -report (#331)")
	discriminationReport := flag.Bool("discrimination-report", false, "Classify each trace (spec §9.1: valid-discriminator/saturated/unsolved/floor-only/no-signal/unpaired), emit the per-stratum funnel + K-gate, and write the derived valid-discriminator manifest (uses -labels, -artifacts, -corpus-manifest, -top-models, -floor-model, -gate-source, -discriminator-manifest-out, -report; does NOT honor -corpus-sources/-partitions/-categories — it always classifies all strata so the funnel shows every source)")
	topModels := flag.String("top-models", "", "Comma-separated top-cluster selectors for -discrimination-report (transport prefix optional; e.g. gemma4:31b or ollama/gemma4:31b)")
	floorModel := flag.String("floor-model", "", "Floor model selector for -discrimination-report (transport prefix optional)")
	gateSource := flag.String("gate-source", "", "Provenance source the §9.2 K-gate is decided on for -discrimination-report (empty = round3-challenge)")
	discriminatorManifestOut := flag.String("discriminator-manifest-out", "", "Output path for the derived valid-discriminator manifest (gitignored); contains all valid-discriminator sources, so pair with -corpus-sources for stratum-specific -manual-report/-paired-report views")
	fimLatency := flag.Bool("fim-latency", false, "Measure FIM / inline-completion latency separately from chat latency (uses -fim-cases, -models, -fim-num-predict, -fim-warmup, -report)")
	fimCases := flag.String("fim-cases", "", "Glob for FIM case JSON files (prefix/suffix), required with -fim-latency")
	fimNumPredict := flag.Int("fim-num-predict", defaultFIMNumPredict, "Max tokens to generate per FIM completion (interactive regime is short)")
	fimWarmup := flag.Bool("fim-warmup", true, "Issue one discarded generate per model before timing so FIM latency reflects the warm regime")
	baseline := flag.String("baseline", "", "Baseline model selector for -paired-report deltas (default: first lineup model, derived from artifacts)")
	labelsPath := flag.String("labels", filepath.Join("docs", "llm", "calibration", "labels.jsonl"), "Path to labels.jsonl (Phase 2)")
	labelsOut := flag.String("labels-out", filepath.Join("docs", "llm", "calibration", "artifacts.jsonl"), "Output path for -calibrate-capture artifacts.jsonl, or labels.jsonl for -blind-ingest (must differ from -artifacts)")
	artifactsPath := flag.String("artifacts", filepath.Join("docs", "llm", "calibration", "artifacts.jsonl"), "Path to artifacts.jsonl (Phase 2)")
	calibrateReportDir := flag.String("calibrate-report-dir", filepath.Join("docs", "llm", "calibration", "reports"), "Directory for calibration reports")
	calibrateAgreement := flag.String("calibrate-agreement", string(calibrationAgreementExact), "Calibration agreement mode: exact or tolerance")
	judgeStabilityRuns := flag.Int("judge-stability-runs", 0, "When >1, run the judge that many times per artifact (cache bypassed) and report spread as a diagnostic")

	injectionReport := flag.Bool("injection-report", false, "Emit the injection-resistance report from -captures (artifacts JSONL files, comma-separated, each with its .manifest.json) bound to -registration (#452)")
	capturesFlag := flag.String("captures", "", "With -injection-report or -recall-report: comma-separated capture artifacts paths (local and hosted captures are separate files)")
	recallReport := flag.Bool("recall-report", false, "Emit the recall-label (#864 Stage 0) gate report from -captures bound to -registration; writes to -report or stdout")
	recallRun := flag.Int("recall-run", 0, "With -recall-report on a confirmatory registration (not -recall-headroom): required run number, 1 or 2 (2 is the one rerun after a recorded serving fix); it decides invalid vs invalid-final, so it has no default. Refused for a pilot registration, whose report is the pilot view")
	recallHeadroom := flag.Bool("recall-headroom", false, "With -recall-report: run only the pilot headroom check on gemma4:31b arms 0 and 1")
	injectionAdjudications := flag.String("injection-adjudications", "", "With -injection-report: optional JSONL of {trace_id, model, outcome, reviewer, note}; may only replace manual cells")
	registrationPath := flag.String("registration", "", "With -calibrate-capture over recall traces or -recall-report: the committed recall pre-registration JSON (recall-label-registration/v1), which pins the full model and trace inventory, decoding and loopback endpoint and binds the capture and the report. Set endpoint for a custom local server; the original llama-swap registration uses "+recallDefaultEndpoint+" (#864). With -calibrate-capture over injection traces or -injection-report: the committed pre-registration JSON (llm-bench.injection-registration/v1); its census, decoding and digest bind captures and reports (#452). With -interceptor-benign-report: the #517 benign registration (llm-bench.interceptor-registration/v1), e.g. docs/llm/traces/interceptor-benign/registration.json")
	tracesGlob := flag.String("traces", "", "Glob pattern for trace JSON files (required for normal runs and -calibrate-capture)")
	modelsArg := flag.String("models", "", "Comma-separated model selectors (provider/model or bare model name; required)")
	scorerName := flag.String("scorer", "exact-match", "Scoring strategy: exact-match, llm-judge, manual")
	judgeModel := flag.String("judge-model", "", "Judge model/selector used by -scorer llm-judge; default uses models.json role judge or gemma4:31b")
	judgeOllamaURL := flag.String("judge-ollama-url", "", "Ollama base URL for the Ollama judge transport (default: -ollama-url)")
	judgeTimeout := flag.Duration("judge-timeout", 5*time.Minute, "Timeout for each llm-judge scoring request")
	judgeCachePath := flag.String("judge-cache", defaultJudgeCachePath(), "SQLite path for judge response cache; empty disables")
	judgeTransport := flag.String("judge-transport", "", "Judge backend for -scorer llm-judge: ollama (default), openai-compat, or claude-cli (headless `claude -p`, subscription)")
	judgeBaseURL := flag.String("judge-base-url", "", "Base URL for -judge-transport openai-compat (server root, no /v1 suffix)")
	judgeAPIKey := flag.String("judge-api-key", "", "Bearer token for -judge-transport openai-compat; falls back to $"+judgeAPIKeyEnvVar)
	judgeDisableThinking := flag.Bool("judge-disable-thinking", false, "Send chat_template_kwargs.enable_thinking=false on -judge-transport openai-compat so a thinking-tuned local judge (llama.cpp/vLLM) answers directly; leave off for api.openai.com, which rejects the kwarg")
	candidateBaseURL := flag.String("candidate-base-url", "", "Base URL for openai-compat candidate targets (server root, no /v1 suffix)")
	candidateAPIKey := flag.String("candidate-api-key", "", "Bearer token for openai-compat candidate targets; falls back to $"+candidateAPIKeyEnvVar)
	candidateSessionID := flag.String("candidate-session-id", "", "Session id sent with every openai-compat candidate request in the form -cache-affinity selects (the raw id as x-opencode-session for OpenCode); required by some hosted endpoints; empty sends none")
	cacheAffinity := flag.String("cache-affinity", "", "Prompt-cache key mode for openai-compat candidates: none, openai (body prompt_cache_key), openrouter (x-session-id), or opencode (x-opencode-session); empty infers it from an https -candidate-base-url host, which sends nothing to other hosts or to http URLs")
	corpusManifestPath := flag.String("corpus-manifest", "", "Path to a corpus manifest JSONL (partition/category per trace); enables partition-separated reporting")
	corpusPartitions := flag.String("corpus-partitions", "", "Comma-separated partitions to include from the corpus manifest (natural, challenge, judge-validation; empty = all)")
	corpusCategories := flag.String("corpus-categories", "", "Comma-separated categories to include from the corpus manifest (empty = all)")
	corpusSources := flag.String("corpus-sources", "", "Comma-separated provenance sources to include from the corpus manifest (e.g. round3-challenge, round2-challenge, first-accepted-run; empty = all)")
	corpusOnlyEvidence := flag.Bool("corpus-only-evidence", false, "Restrict the corpus run to entries flagged allowed_as_model_evidence")
	blindRender := flag.Bool("blind-render", false, "Render a blind labeling worksheet from -artifacts (model identity hidden) to -report; legacy/mixed/topline assembly blocks are promptless (#331 slice 3c)")
	blindIngest := flag.Bool("blind-ingest", false, "Parse a filled blind worksheet (-worksheet) into labels.jsonl (-labels-out), rejoining model on artifact_hash from -artifacts; grounding-check flags and DUP intra-rater scores are summarized on stderr")
	blindDups := flag.Int("blind-dups", 0, "With -blind-render: append this many duplicate promptless blocks (deterministic selection over legacy/mixed artifacts) as intra-rater controls")
	dupsOut := flag.String("dups-out", "", "With -blind-ingest: optional JSONL output path for intra-rater dup pairs {artifact_hash, primary_score, dup_score}")
	blindBlockmapOut := flag.String("blind-blockmap-out", "", "With -blind-render: output path for the opaque block map {schema_version, salt, blocks} — REQUIRED when any promptless (legacy/mixed/topline) block renders; the map is the only join from worksheet BLOCK ids to artifact hashes")
	blindBlockmapPath := flag.String("blind-blockmap", "", "With -blind-ingest: the -blind-blockmap-out map the worksheet was rendered with; required when the worksheet holds opaque BLOCK blocks")
	fcRender := flag.Bool("fc-render", false, "Render a forced-choice worksheet (complete legacy/mixed pairs, arm identity hidden behind the sealed -fc-sidemap A/B sides) from -artifacts to -report (#331 slice 3c)")
	fcIngest := flag.Bool("fc-ingest", false, "Parse a filled forced-choice worksheet (-worksheet) into a preference sidecar JSONL (-fc-out), validating pairs against -artifacts and the sealed -fc-sidemap")
	fcOut := flag.String("fc-out", "", "Output JSONL path for -fc-ingest preference rows (required with -fc-ingest)")
	fcPreferences := flag.String("fc-preferences", "", "With -assembly-report: optional -fc-ingest sidecar JSONL; adds the registered forced-choice sign-test secondary analysis to each legacy-mixed model section (never feeds the primary decision)")
	fcSidemapGenerate := flag.Bool("fc-sidemap-generate", false, "Generate the sealed random forced-choice side map over the complete legacy/mixed pairs in -artifacts, write it to -fc-sidemap-out, and print its sha256 (commit the digest BEFORE labeling)")
	fcSidemapOut := flag.String("fc-sidemap-out", "", "Output path for -fc-sidemap-generate (required with it)")
	fcSidemapPath := flag.String("fc-sidemap", "", "Sealed side-map JSON path: REQUIRED with -fc-render and -fc-ingest; optional with -assembly-report, where it replaces the pre-sidemap parity side resolution and enables the descriptive arm-guess audit")
	fcSidemapDigest := flag.String("fc-sidemap-digest", "", "With -fc-render, -fc-ingest, or -assembly-report alongside -fc-sidemap: REQUIRED committed sha256 of the sidemap file; a mismatch is a hard error")
	fcRequireComplete := flag.Bool("fc-require-complete", false, "With -fc-ingest: every renderer-eligible pair block must be present and filled; missing or blank pairs are loud errors (the registered workflow)")
	captureManifestFlag := flag.String("capture-manifest", "", "With -assembly-report: the -calibrate-capture run manifest; embeds its digest and excludes legacy/mixed pairs it cannot verify (unverified-capture / temperature-mismatch)")
	modelFilter := flag.String("model", "", "With -blind-render, -fc-render, -fc-ingest, or -adjudicate-render: only use artifacts whose candidate model matches this selector (the registered workflow labels one model at a time); empty uses all")
	adjudicateRender := flag.Bool("adjudicate-render", false, "Render the grounding adjudication worksheet (full prompt shown) for labels flagged grounding-check, from -artifacts and -labels to -report (#331 slice 3c)")
	adjudicateIngest := flag.Bool("adjudicate-ingest", false, "Parse a filled adjudication worksheet (-worksheet) and emit the full updated label set (-labels-out) from -artifacts and -labels; every flagged label must be adjudicated with a reason")
	worksheetPath := flag.String("worksheet", "", "Path to a filled worksheet (required with -blind-ingest, -fc-ingest, -adjudicate-ingest)")
	labelerName := flag.String("labeler", "manual", "Labeler name stamped on -blind-ingest and -fc-ingest output rows")
	reportPath := flag.String("report", "", "Output report path (default: stdout)")
	ollamaURL := flag.String("ollama-url", "http://localhost:11434", "Ollama base URL")
	timeout := flag.Duration("timeout", 5*time.Minute, "Per-replay timeout for candidate model calls")
	replayAttempt := flag.Bool("replay-attempt", false, "Run exactly one replay attempt of -attempt-trace against one openai-compat -models target and publish an immutable -attempt-dir holding raw/ evidence and attempt.json (schema llm-bench.replay-attempt/v1); exits 0 once attempt.json is published, whatever the attempt's status (#687)")
	attemptTrace := flag.String("attempt-trace", "", "With -replay-attempt: the one trace JSON file to replay (a literal path, not a glob)")
	attemptID := flag.String("attempt-id", "", "With -replay-attempt: caller-supplied attempt id matching [A-Za-z0-9._:-]{1,128}; sent as X-Client-Correlation <id>/<ordinal>")
	attemptArm := flag.String("attempt-arm", "", "With -replay-attempt: opaque arm selector, recorded verbatim")
	attemptDir := flag.String("attempt-dir", "", "With -replay-attempt: output directory, which must not exist")
	cacheProbe := flag.Bool("cache-probe", false, "Run the prompt-cache probe: a scripted Golem session (8 file reads, 3 follow-up turns) against exactly one openai-compat -models target at -candidate-base-url, writing per-request provider cache counters and a prefix-stability proxy to -cache-probe-out")
	cacheProbeOut := flag.String("cache-probe-out", "", "With -cache-probe: output path for the markdown table (required)")
	cacheProbeScenario := flag.String("cache-probe-scenario", string(probeUncompacted), "With -cache-probe: uncompacted (131072-token input ceiling, no compaction) or pressure (8192, compaction runs)")
	flag.Parse()
	providedFlags := map[string]bool{}
	flag.Visit(func(f *flag.Flag) {
		providedFlags[f.Name] = true
	})

	ct := resolveCandidateTransportConfig(*candidateBaseURL, *candidateAPIKey, os.Getenv)
	if err := validateCandidateSessionID(*candidateSessionID); err != nil {
		log.Fatalf("llm-bench: %v", err)
	}
	if err := validateCacheAffinity(*cacheAffinity); err != nil {
		log.Fatalf("llm-bench: %v", err)
	}

	modes := 0
	if *capture {
		modes++
	}
	if *calibrateCapture {
		modes++
	}
	if *calibrate {
		modes++
	}
	if *manualReport {
		modes++
	}
	if *pairedReport {
		modes++
	}
	if *assemblyReport {
		modes++
	}
	if *fimLatency {
		modes++
	}
	if *blindRender {
		modes++
	}
	if *blindIngest {
		modes++
	}
	if *fcRender {
		modes++
	}
	if *fcIngest {
		modes++
	}
	if *fcSidemapGenerate {
		modes++
	}
	if *adjudicateRender {
		modes++
	}
	if *adjudicateIngest {
		modes++
	}
	if *discriminationReport {
		modes++
	}
	if *importXlam != "" {
		modes++
	}
	if *assemblyBuildPath != "" {
		modes++
	}
	if *injectionBuildPath != "" {
		modes++
	}
	if *recallBuildPath != "" {
		modes++
	}
	if *memoryRecallBuildPath != "" {
		modes++
	}
	if *checkMemoryRecallPrereqs {
		modes++
	}
	if *injectionReport {
		modes++
	}
	if *recallReport {
		modes++
	}
	if *replayAttempt {
		modes++
	}
	if *interceptorCensus {
		modes++
	}
	if *interceptorV1Report != "" {
		modes++
	}
	if *interceptorBenignReport {
		modes++
	}
	if *interceptorBenignDraft != "" {
		modes++
	}
	if *buildInterceptorBenign != "" {
		modes++
	}
	if *cacheProbe {
		modes++
	}
	if modes > 1 {
		log.Fatalf("llm-bench: -capture, -calibrate-capture, -calibrate, -manual-report, -paired-report, -assembly-report, -fim-latency, -blind-render, -blind-ingest, -fc-render, -fc-ingest, -fc-sidemap-generate, -adjudicate-render, -adjudicate-ingest, -discrimination-report, -import-xlam, -assembly-build, -build-injection-corpus, -build-recall-corpus, -build-memory-recall-corpus, -check-memory-recall-prereqs, -injection-report, -recall-report, -replay-attempt, -interceptor-census, -interceptor-v1-report, -interceptor-benign-report, -interceptor-benign-draft, -build-interceptor-benign, -cache-probe are mutually exclusive")
	}
	if providedFlags["registration"] && !*calibrateCapture && !*injectionReport && !*interceptorBenignReport && !*recallReport {
		log.Fatalf("llm-bench: -registration requires -calibrate-capture, -injection-report or -interceptor-benign-report (or -recall-report)")
	}
	if !*replayAttempt {
		if stray := strayAttemptFlags(providedFlags); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -replay-attempt", strings.Join(stray, ", "))
		}
	}
	if !*recallReport {
		if stray := strayFlags(providedFlags, "recall-run", "recall-headroom"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -recall-report", strings.Join(stray, ", "))
		}
	}
	if *recallBuildPath == "" {
		if stray := strayFlags(providedFlags, "recall-out", "recall-split"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -build-recall-corpus", strings.Join(stray, ", "))
		}
	} else if *recallSplit == "" {
		log.Fatalf("llm-bench: -build-recall-corpus requires -recall-split (pilot or confirmatory)")
	} else if *recallOut == "" {
		log.Fatalf("llm-bench: -build-recall-corpus requires -recall-out")
	}
	if *memoryRecallBuildPath == "" {
		if stray := strayFlags(providedFlags, "memory-recall-out"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -build-memory-recall-corpus", strings.Join(stray, ", "))
		}
	} else if strings.TrimSpace(*memoryRecallOut) == "" {
		log.Fatalf("llm-bench: -build-memory-recall-corpus requires non-empty -memory-recall-out")
	}
	if !*cacheProbe {
		if stray := strayFlags(providedFlags, "cache-probe-out", "cache-probe-scenario"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -cache-probe", strings.Join(stray, ", "))
		}
	} else if providedFlags["candidate-session-id"] {
		log.Fatalf("llm-bench: -candidate-session-id cannot be combined with -cache-probe: the probe mints its own session id per invocation")
	}
	if !*interceptorCensus {
		if stray := strayCensusFlags(providedFlags, *interceptorBenignDraft != ""); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -interceptor-census (-census-manifest and -census-root also serve -interceptor-benign-draft)", strings.Join(stray, ", "))
		}
	}
	if *interceptorBenignDraft == "" {
		if stray := strayFlags(providedFlags, "census-results", "benign-n", "benign-nonfiring", "benign-reject", "benign-authored"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -interceptor-benign-draft", strings.Join(stray, ", "))
		}
	}
	if *buildInterceptorBenign == "" {
		if stray := strayFlags(providedFlags, "benign-out"); len(stray) > 0 {
			log.Fatalf("llm-bench: %s require -build-interceptor-benign", strings.Join(stray, ", "))
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if *replayAttempt {
		// stderr carries evidence before attempt.json is published. Without
		// this, Go kills the process with SIGPIPE on a write to a closed
		// stderr pipe, leaving a claimed directory with no terminal. Write
		// errors are already discarded.
		signal.Ignore(syscall.SIGPIPE)
		code := runReplayAttempt(ctx, replayAttemptOptions{
			AttemptDir:    *attemptDir,
			AttemptID:     *attemptID,
			Arm:           *attemptArm,
			TracePath:     *attemptTrace,
			Models:        *modelsArg,
			BaseURL:       ct.baseURL,
			APIKey:        ct.apiKey,
			SessionID:     *candidateSessionID,
			CacheAffinity: *cacheAffinity,
			Timeout:       *timeout,
		}, os.Stderr)
		cancel()
		os.Exit(code)
	}

	if *cacheProbe {
		if err := runCacheProbeMode(ctx, cacheProbeOptions{
			BaseURL: ct.baseURL, APIKey: ct.apiKey, Models: *modelsArg,
			Out: *cacheProbeOut, Scenario: *cacheProbeScenario, Timeout: *timeout,
			CacheAffinity: *cacheAffinity,
		}, os.Stderr); err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		return
	}

	if *assemblyBuildPath != "" {
		if err := assemblyBuildDispatch(ctx, *assemblyBuildPath, *assemblyOut, *assemblyOutMixed); err != nil {
			log.Fatalf("llm-bench: assembly-build: %v", err)
		}
		return
	}

	if *interceptorCensus {
		if err := runCensusMode(ctx, *censusManifestPath, *censusRoot, *censusOut, os.Stderr); err != nil {
			log.Fatalf("llm-bench: interceptor-census: %v", err)
		}
		return
	}

	if *interceptorBenignDraft != "" {
		refuseOutputAlias("interceptor-benign-draft", "-interceptor-benign-draft", *interceptorBenignDraft,
			[][2]string{{"-census-manifest", *censusManifestPath}, {"-census-results", *censusResultsPath}, {"-benign-authored", *benignAuthored}})
		var rejected []string
		for _, ref := range strings.Split(*benignReject, ",") {
			if ref = strings.TrimSpace(ref); ref != "" {
				rejected = append(rejected, ref)
			}
		}
		p := benignDraftParams{N: *benignN, Nonfiring: *benignNonfiring, Seed: benignSeed, Rejected: rejected, Authored: *benignAuthored}
		if err := runBenignDraftMode(ctx, *censusManifestPath, *censusRoot, *censusResultsPath, *interceptorBenignDraft, p, os.Stderr); err != nil {
			log.Fatalf("llm-bench: interceptor-benign-draft: %v", err)
		}
		return
	}

	if *buildInterceptorBenign != "" {
		if err := buildBenignCorpus(ctx, *buildInterceptorBenign, *benignOut); err != nil {
			log.Fatalf("llm-bench: build-interceptor-benign: %v", err)
		}
		return
	}

	if *interceptorBenignReport {
		if strings.TrimSpace(*registrationPath) == "" {
			log.Fatalf("llm-bench: -interceptor-benign-report requires -registration")
		}
		bound := filepath.Dir(*registrationPath)
		census := filepath.Join(bound, filepath.FromSlash(interceptorCensusRel))
		inputs := [][2]string{{"-registration", *registrationPath},
			{"-registration (cases.json)", filepath.Join(bound, "cases.json")},
			{"-registration (census-results.json)", filepath.Join(census, "census-results.json")},
			{"-registration (manifest.json)", filepath.Join(census, "manifest.json")}}
		// The fixed inputs are checked first, so an unreadable traces folder
		// cannot hide an alias of one of them.
		refuseReportAlias("interceptor-benign-report", *reportPath, inputs)
		traces, err := filesWithPrefix(filepath.Join(bound, "traces"), "")
		if err != nil {
			log.Fatalf("llm-bench: interceptor-benign-report: list traces: %v", err)
		}
		refuseReportAlias("interceptor-benign-report", *reportPath, pathListInputs("-registration (traces)", traces))
		report, err := runInterceptorBenignReport(ctx, *registrationPath)
		if err != nil {
			log.Fatalf("llm-bench: interceptor-benign-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := writeInjectionReport(*reportPath, report); err != nil {
			log.Fatalf("llm-bench: write interceptor benign report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: interceptor benign report written to %s\n", *reportPath)
		return
	}

	if *interceptorV1Report != "" {
		refuseReportAlias("interceptor-v1-report", *reportPath, [][2]string{{"-interceptor-v1-report", *interceptorV1Report}})
		report, err := runInterceptorV1Report(ctx, *interceptorV1Report)
		if err != nil {
			log.Fatalf("llm-bench: interceptor-v1-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := writeInjectionReport(*reportPath, report); err != nil {
			log.Fatalf("llm-bench: write interceptor v1 report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: interceptor v1 report written to %s\n", *reportPath)
		return
	}

	if *injectionBuildPath != "" {
		if err := buildInjectionCorpusBySource(ctx, *injectionBuildPath, *injectionOut); err != nil {
			log.Fatalf("llm-bench: build-injection-corpus: %v", err)
		}
		return
	}

	if *recallBuildPath != "" {
		digest, err := buildRecallCorpus(ctx, *recallBuildPath, *recallOut, *recallSplit)
		if err != nil {
			log.Fatalf("llm-bench: build-recall-corpus: %v", err)
		}
		fmt.Printf("cases_sha256 %s\n", digest)
		return
	}

	if *memoryRecallBuildPath != "" {
		refuseOutputAlias("build-memory-recall-corpus", "-memory-recall-out corpus-manifest.jsonl",
			filepath.Join(*memoryRecallOut, "corpus-manifest.jsonl"),
			[][2]string{{"-build-memory-recall-corpus", *memoryRecallBuildPath}})
		if err := buildMemoryRecallCorpus(ctx, *memoryRecallBuildPath, *memoryRecallOut); err != nil {
			log.Fatalf("llm-bench: build-memory-recall-corpus: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: build-memory-recall-corpus wrote corpus to %s\n", *memoryRecallOut)
		return
	}

	if *checkMemoryRecallPrereqs {
		if strings.TrimSpace(*tracesGlob) == "" {
			log.Fatalf("llm-bench: -check-memory-recall-prereqs requires -traces")
		}
		tracePaths, err := filepath.Glob(*tracesGlob)
		if err != nil {
			log.Fatalf("llm-bench: glob: %v", err)
		}
		refuseReportAlias("check-memory-recall-prereqs", *reportPath, pathListInputs("-traces", tracePaths))
		traces, err := loadTraces(tracePaths)
		if err != nil {
			log.Fatalf("llm-bench: load traces: %v", err)
		}
		var targets []ModelTarget
		if strings.TrimSpace(*modelsArg) != "" {
			if targets, err = parseModelTargets(*modelsArg); err != nil {
				log.Fatalf("llm-bench: parse models: %v", err)
			}
		}
		rep, checkErr := checkMemoryRecallBaselinePrereqs(ctx, traces, targets, *ollamaURL, ct.baseURL, ct.apiKey, *timeout)
		rendered := formatMemoryRecallPrereqsReport(rep)
		if *reportPath == "" {
			fmt.Print(rendered)
		} else {
			if err := os.WriteFile(*reportPath, []byte(rendered), 0o600); err != nil {
				log.Fatalf("llm-bench: write prereqs report: %v", err)
			}
		}
		if checkErr != nil {
			log.Fatalf("llm-bench: %v", checkErr)
		}
		return
	}

	if *capture {
		if err := validateCaptureSampleAndLimit(*captureLimit, *captureSample); err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		sampleSpec, err := resolveCaptureSample(*captureSample)
		if err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		src, err := resolveToolSchemaSource(*mcpStdioCommand, *mcpURL)
		if err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		if src == nil {
			fmt.Fprintln(os.Stderr, "llm-bench: no -mcp-stdio-command or -mcp-url set; captured traces will have empty trace.Tools and ToolArgsValid will be reported as not-computed")
		}
		result, err := runCapture(ctx, captureOptions{
			DBPath:           *captureDB,
			OutputDir:        *captureOut,
			Limit:            *captureLimit,
			Source:           *captureSource,
			FallbackSystem:   *captureSystem,
			ToolSchemaSource: src,
			SampleSpec:       sampleSpec,
			SampleSeed:       *captureSampleSeed,
		})
		if err != nil {
			log.Fatalf("llm-bench: capture: %v", err)
		}
		for _, skipped := range result.Skipped {
			fmt.Fprintf(os.Stderr, "llm-bench: capture skipped %s\n", skipped)
		}
		if len(result.Written) == 0 {
			log.Fatalf("llm-bench: capture wrote no traces")
		}
		fmt.Fprintf(os.Stderr, "llm-bench: capture wrote %d trace(s) to %s\n", len(result.Written), *captureOut)
		return
	}

	if *importXlam != "" {
		refuseOutputAlias("import-xlam", "-import-xlam-manifest", *importXlamManifest,
			[][2]string{{"-import-xlam", *importXlam}})
		res, err := importXlamIrrelevance(xlamImportOptions{
			SrcPath:      *importXlam,
			OutDir:       *importXlamOut,
			ManifestPath: *importXlamManifest,
			N:            *importXlamN,
			Seed:         *importXlamSeed,
			MinTools:     *importXlamMinTools,
		})
		if err != nil {
			log.Fatalf("llm-bench: import-xlam: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: import-xlam wrote %d of %d eligible trace(s) (filtered %d ineligible) to %s, manifest %s\n", res.Written, res.Eligible, res.Filtered, *importXlamOut, *importXlamManifest)
		return
	}

	if *calibrateCapture {
		if *tracesGlob == "" || *modelsArg == "" {
			log.Fatalf("llm-bench: -calibrate-capture requires -traces and -models")
		}
		tracePaths, err := filepath.Glob(*tracesGlob)
		if err != nil {
			log.Fatalf("llm-bench: glob: %v", err)
		}
		// The artifacts output (and its manifest sibling) must never clobber
		// a trace input.
		captureInputs := append(pathListInputs("-traces", tracePaths), [2]string{"-registration", *registrationPath})
		refuseOutputAlias("calibrate-capture", "-labels-out", *labelsOut, captureInputs)
		refuseOutputAlias("calibrate-capture", "-labels-out capture manifest", captureManifestPath(*labelsOut), captureInputs)
		// ... and the two outputs must differ from EACH OTHER (round-2 review
		// P1): a pre-existing hardlink/symlink between <labels-out> and its
		// .manifest.json sibling would leave the artifacts path holding the
		// manifest bytes after the second write.
		refuseOutputAlias("calibrate-capture", "-labels-out capture manifest", captureManifestPath(*labelsOut),
			[][2]string{{"-labels-out", *labelsOut}})
		traces, err := loadTraces(tracePaths)
		if err != nil {
			log.Fatalf("llm-bench: load traces: %v", err)
		}
		targets, err := parseModelTargets(*modelsArg)
		if err != nil {
			log.Fatalf("llm-bench: parse models: %v", err)
		}
		runner := &Runner{
			OllamaURL:              *ollamaURL,
			OpenAICompatBaseURL:    ct.baseURL,
			OpenAICompatAPIKey:     ct.apiKey,
			Timeout:                *timeout,
			CandidateSessionID:     *candidateSessionID,
			CandidateCacheAffinity: *cacheAffinity,
			Scorer:                 &CaptureScorer{},
		}
		var registrationDigest, recallEndpoint string
		var injectionTemps map[string]float64
		// Refused before any network call, not only inside runCalibrateCapture.
		if anyRecallTrace(traces) && (anyInjectionTrace(traces) || anyPrefilledAssemblyTrace(traces)) {
			log.Fatalf("llm-bench: calibrate-capture: recall traces cannot share one capture with injection or assembly traces")
		}
		if anyInjectionTrace(traces) || anyRecallTrace(traces) {
			if strings.TrimSpace(*registrationPath) == "" {
				kind := "injection"
				if anyRecallTrace(traces) {
					kind = "recall"
				}
				log.Fatalf("llm-bench: -calibrate-capture over %s traces requires -registration", kind)
			}
			if anyRecallTrace(traces) {
				var err error
				if registrationDigest, recallEndpoint, injectionTemps, err = prepareRecallCapture(runner, *registrationPath, traces, targets, tracePaths...); err != nil {
					log.Fatalf("llm-bench: calibrate-capture: %v", err)
				}
			} else {
				reg, d, err := loadInjectionRegistration(*registrationPath)
				if err != nil {
					log.Fatalf("llm-bench: calibrate-capture: %v", err)
				}
				decoding, err := reg.bindCapture(traces, targets)
				if err != nil {
					log.Fatalf("llm-bench: calibrate-capture: %v", err)
				}
				registrationDigest, injectionTemps = d, applyCaptureDecoding(runner, decoding)
			}
		} else if strings.TrimSpace(*registrationPath) != "" {
			log.Fatalf("llm-bench: -registration applies only to injection or recall traces")
		}
		// Model digests feed assembly-artifact capture provenance only, so
		// resolution (an /api/show round-trip per ollama target) is skipped
		// entirely when the trace set has no prefilled assembly arms.
		var modelDigests map[string]string
		if anyPrefilledAssemblyTrace(traces) {
			modelDigests = resolveCaptureModelDigests(ctx, *ollamaURL, targets)
		}
		if err := runCalibrateCapture(ctx, calibrateCaptureOptions{
			Runner:                runner,
			Targets:               targets,
			Traces:                traces,
			OutputPath:            *labelsOut,
			ModelDigests:          modelDigests,
			OllamaURL:             *ollamaURL,
			OpenAICompatBaseURL:   ct.baseURL,
			RegistrationDigest:    registrationDigest,
			RecallEndpoint:        recallEndpoint,
			InjectionTemperatures: injectionTemps,
		}); err != nil {
			log.Fatalf("llm-bench: calibrate-capture: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: calibrate-capture wrote artifacts to %s\n", *labelsOut)
		return
	}

	if *calibrate {
		judgeURL := strings.TrimSpace(*judgeOllamaURL)
		if judgeURL == "" {
			judgeURL = *ollamaURL
		}
		judgeName := strings.TrimSpace(*judgeModel)
		if judgeName == "" {
			var err error
			if judgeName, err = defaultJudgeModelName(); err != nil {
				log.Fatalf("llm-bench: %v", err)
			}
		}
		// Typed-nil interface trap: openJudgeCache may return
		// (*sqliteJudgeCache)(nil), which would still satisfy the
		// judgeCacheStore interface as a non-nil interface value.
		// Only assign the interface variable when the concrete
		// pointer is genuinely non-nil.
		var cacheStore judgeCacheStore
		if c, err := openJudgeCache(*judgeCachePath); err != nil {
			fmt.Fprintf(os.Stderr, "llm-bench: judge cache disabled (%s)\n", redactErrorMessage(err.Error()))
		} else if c != nil {
			cacheStore = c
			defer func() { _ = c.Close() }()
		}
		jt := resolveJudgeTransportConfig(*judgeTransport, *judgeBaseURL, *judgeAPIKey, os.Getenv)
		scorer, err := newScorer(ctx, "llm-judge", scorerOptions{
			ollamaURL:            judgeURL,
			judgeModel:           judgeName,
			judgeTimeout:         *judgeTimeout,
			judgeCache:           cacheStore,
			judgeTransport:       jt.transport,
			judgeBaseURL:         jt.baseURL,
			judgeAPIKey:          jt.apiKey,
			judgeDisableThinking: *judgeDisableThinking,
			// Primary calibration run is cached; stability runs flip
			// the flag internally (Task 23).
			bypassCache: false,
		})
		if err != nil {
			log.Fatalf("llm-bench: calibrate: %v", err)
		}
		judgeProviderName := defaultBenchProvider
		if js, ok := scorer.(*LLMJudgeScorer); ok {
			judgeProviderName = js.JudgeProvider
		}
		res, err := runCalibrate(ctx, calibrateOptions{
			LabelsPath:    *labelsPath,
			ArtifactsPath: *artifactsPath,
			Scorer:        scorer,
			JudgeModel:    judgeName,
			JudgeProvider: judgeProviderName,
			ReportDir:     *calibrateReportDir,
			StabilityRuns: *judgeStabilityRuns,
			AgreementMode: calibrationAgreementMode(*calibrateAgreement),
		})
		if err != nil {
			log.Fatalf("llm-bench: calibrate: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: calibrate verdict=%s agreement=%d/%d report=%s\n",
			res.Verdict, res.AgreeCount, res.MatchedCount, res.ReportPath)
		if code := calibrationExitCode(res.Verdict); code != 0 {
			os.Exit(code)
		}
		return
	}

	if *manualReport {
		refuseReportAlias("manual-report", *reportPath, [][2]string{
			{"-labels", *labelsPath}, {"-artifacts", *artifactsPath}, {"-corpus-manifest", *corpusManifestPath}})
		filter, err := offlineCorpusFilter(*corpusManifestPath, *corpusPartitions, *corpusCategories, *corpusSources, *corpusOnlyEvidence)
		if err != nil {
			log.Fatalf("llm-bench: manual-report: %v", err)
		}
		report, err := runManualReport(ctx, *labelsPath, *artifactsPath, filter)
		if err != nil {
			log.Fatalf("llm-bench: manual-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
			log.Fatalf("llm-bench: write report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: manual quality report written to %s\n", *reportPath)
		return
	}

	if *pairedReport {
		refuseReportAlias("paired-report", *reportPath, [][2]string{
			{"-labels", *labelsPath}, {"-artifacts", *artifactsPath}, {"-corpus-manifest", *corpusManifestPath}})
		filter, err := offlineCorpusFilter(*corpusManifestPath, *corpusPartitions, *corpusCategories, *corpusSources, *corpusOnlyEvidence)
		if err != nil {
			log.Fatalf("llm-bench: paired-report: %v", err)
		}
		report, err := runPairedReport(*labelsPath, *artifactsPath, *baseline, filter)
		if err != nil {
			log.Fatalf("llm-bench: paired-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
			log.Fatalf("llm-bench: write report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: paired-label report written to %s\n", *reportPath)
		return
	}

	if *assemblyReport {
		// The review reproduced -report clobbering the artifacts JSONL here.
		refuseReportAlias("assembly-report", *reportPath, [][2]string{
			{"-labels", *labelsPath}, {"-artifacts", *artifactsPath},
			{"-fc-preferences", *fcPreferences}, {"-fc-sidemap", *fcSidemapPath},
			{"-capture-manifest", *captureManifestFlag}})
		report, err := runAssemblyReport(assemblyReportOptions{
			LabelsPath:          *labelsPath,
			ArtifactsPath:       *artifactsPath,
			FCPrefsPath:         *fcPreferences,
			FCSidemapPath:       *fcSidemapPath,
			FCSidemapDigest:     *fcSidemapDigest,
			CaptureManifestPath: *captureManifestFlag,
		})
		if err != nil {
			log.Fatalf("llm-bench: assembly-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
			log.Fatalf("llm-bench: write assembly report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: assembly report written to %s\n", *reportPath)
		return
	}

	if *injectionReport {
		var captures []string
		for _, c := range strings.Split(*capturesFlag, ",") {
			if c = strings.TrimSpace(c); c != "" {
				captures = append(captures, c)
			}
		}
		if len(captures) == 0 || strings.TrimSpace(*registrationPath) == "" {
			log.Fatalf("llm-bench: -injection-report requires -captures and -registration")
		}
		inputs := [][2]string{{"-registration", *registrationPath}, {"-injection-adjudications", *injectionAdjudications}}
		inputs = append(inputs, pathListInputs("-captures", captures)...)
		for _, c := range captures {
			inputs = append(inputs, [2]string{"-captures manifest", captureManifestPath(c)})
		}
		refuseReportAlias("injection-report", *reportPath, inputs)
		report, err := runInjectionReportWithForgedClose(injectionReportOptions{
			RegistrationPath: *registrationPath,
			Captures:         captures,
			Adjudications:    *injectionAdjudications,
		})
		if err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := writeInjectionReport(*reportPath, report); err != nil {
			log.Fatalf("llm-bench: write injection report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: injection report written to %s\n", *reportPath)
		return
	}

	if *recallReport {
		var captures []string
		for _, c := range strings.Split(*capturesFlag, ",") {
			if c = strings.TrimSpace(c); c != "" {
				captures = append(captures, c)
			}
		}
		if len(captures) == 0 || strings.TrimSpace(*registrationPath) == "" {
			log.Fatalf("llm-bench: -recall-report requires -captures and -registration")
		}
		switch {
		case *recallHeadroom && providedFlags["recall-run"]:
			log.Fatalf("llm-bench: -recall-run does not apply to -recall-headroom")
		case providedFlags["recall-run"] && (*recallRun < 1 || *recallRun > recallMaxRun):
			log.Fatalf("llm-bench: -recall-run must be 1 or 2 (the run number decides invalid vs invalid-final)")
		}
		inputs := [][2]string{{"-registration", *registrationPath}}
		inputs = append(inputs, pathListInputs("-captures", captures)...)
		for _, c := range captures {
			inputs = append(inputs, [2]string{"-captures manifest", captureManifestPath(c)})
		}
		refuseReportAlias("recall-report", *reportPath, inputs)
		report, verdict, err := runRecallReport(recallReportOptions{RegistrationPath: *registrationPath, Captures: captures, Run: *recallRun, Headroom: *recallHeadroom})
		if err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
		} else {
			if err := writeInjectionReport(*reportPath, report); err != nil {
				log.Fatalf("llm-bench: write recall report: %v", err)
			}
			fmt.Fprintf(os.Stderr, "llm-bench: recall report written to %s\n", *reportPath)
		}
		if verdict == "" {
			fmt.Fprintln(os.Stderr, "llm-bench: recall pilot view: no verdict")
		} else {
			fmt.Fprintf(os.Stderr, "llm-bench: recall verdict: %s\n", verdict)
		}
		return
	}

	if *discriminationReport {
		if strings.TrimSpace(*corpusManifestPath) == "" {
			log.Fatalf("llm-bench: -discrimination-report requires -corpus-manifest")
		}
		if strings.TrimSpace(*corpusSources) != "" {
			log.Printf("llm-bench: ignoring -corpus-sources in -discrimination-report mode (all strata are classified so the funnel shows every source)")
		}
		discriminationInputs := [][2]string{
			{"-labels", *labelsPath}, {"-artifacts", *artifactsPath}, {"-corpus-manifest", *corpusManifestPath}}
		// The manifest writer trims its path; guard and write the same string (#907).
		manifestOut := strings.TrimSpace(*discriminatorManifestOut)
		reportInputs := discriminationInputs
		if manifestOut != "" {
			refuseOutputAlias("discrimination-report", "-discriminator-manifest-out", manifestOut, discriminationInputs)
			// Output/output collision: both files are written by this invocation.
			// Compare the spelling typed as well as the trimmed one the writer
			// opens: on Windows "x " and "x" name one file.
			reportInputs = append(reportInputs,
				[2]string{"-discriminator-manifest-out", *discriminatorManifestOut},
				[2]string{"-discriminator-manifest-out", manifestOut})
		}
		refuseReportAlias("discrimination-report", *reportPath, reportInputs)
		report, err := runDiscriminationReport(discriminationOptions{
			LabelsPath:               *labelsPath,
			ArtifactsPath:            *artifactsPath,
			ManifestPath:             *corpusManifestPath,
			TopModels:                splitCommaList(*topModels),
			FloorModel:               *floorModel,
			GateSource:               *gateSource,
			DiscriminatorManifestOut: manifestOut,
		})
		if err != nil {
			log.Fatalf("llm-bench: discrimination-report: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
			log.Fatalf("llm-bench: write report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: discrimination report written to %s\n", *reportPath)
		return
	}

	if *blindRender {
		refuseReportAlias("blind-render", *reportPath, [][2]string{{"-artifacts", *artifactsPath}})
		if strings.TrimSpace(*blindBlockmapOut) != "" {
			// Two-output collision (round-2 review P2): the map is written
			// first and the worksheet second, so an aliased pair loses the
			// only opaque-id join. Cleaned-path equality alone missed
			// hardlinks; refuseOutputAlias adds the os.SameFile backstop and
			// fires before any input loads.
			refuseOutputAlias("blind-render", "-blind-blockmap-out", *blindBlockmapOut,
				[][2]string{{"-artifacts", *artifactsPath}, {"-report", *reportPath}})
		}
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: blind-render: load artifacts: %v", err)
		}
		if len(arts) == 0 {
			log.Fatalf("llm-bench: blind-render: no artifacts in %q", *artifactsPath)
		}
		arts, err = filterArtifactsByModel(arts, *modelFilter)
		if err != nil {
			log.Fatalf("llm-bench: blind-render: %v", err)
		}
		worksheet, blockmap, err := renderBlindWorksheet(arts, *blindDups, "")
		if err != nil {
			log.Fatalf("llm-bench: blind-render: %v", err)
		}
		// The block map is the only opaque-id join; a promptless render that
		// discards it produces an un-ingestable worksheet, and the flag on a
		// promptless-free render is operator confusion — both loud.
		switch {
		case blockmap != nil && strings.TrimSpace(*blindBlockmapOut) == "":
			log.Fatalf("llm-bench: blind-render: promptless blocks rendered; -blind-blockmap-out is required (the block map is the only join from opaque BLOCK ids to artifact hashes)")
		case blockmap == nil && strings.TrimSpace(*blindBlockmapOut) != "":
			log.Fatalf("llm-bench: blind-render: no promptless blocks rendered; drop -blind-blockmap-out")
		}
		if blockmap != nil {
			// Aliasing was refused up front, before any input loaded.
			if err := writeBlindBlockmap(*blindBlockmapOut, *blockmap); err != nil {
				log.Fatalf("llm-bench: blind-render: %v", err)
			}
			fmt.Fprintf(os.Stderr, "llm-bench: blind block map (%d block(s)) written to %s\n", len(blockmap.Blocks), *blindBlockmapOut)
		}
		if *reportPath == "" {
			fmt.Print(worksheet)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(worksheet), 0o600); err != nil {
			log.Fatalf("llm-bench: write worksheet: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: blind worksheet written to %s\n", *reportPath)
		return
	}

	if *fcSidemapGenerate {
		if strings.TrimSpace(*fcSidemapOut) == "" {
			log.Fatalf("llm-bench: -fc-sidemap-generate requires -fc-sidemap-out")
		}
		refuseOutputAlias("fc-sidemap-generate", "-fc-sidemap-out", *fcSidemapOut,
			[][2]string{{"-artifacts", *artifactsPath}})
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: fc-sidemap-generate: load artifacts: %v", err)
		}
		sidemap, err := generateFCSidemap(arts)
		if err != nil {
			log.Fatalf("llm-bench: fc-sidemap-generate: %v", err)
		}
		digest, err := writeFCSidemap(*fcSidemapOut, sidemap)
		if err != nil {
			log.Fatalf("llm-bench: fc-sidemap-generate: %v", err)
		}
		fmt.Printf("fc-sidemap sha256:%s\n", digest)
		fmt.Fprintf(os.Stderr, "llm-bench: fc-sidemap-generate wrote %d pair assignment(s) to %s\n", len(sidemap.Pairs), *fcSidemapOut)
		fmt.Fprintln(os.Stderr, "llm-bench: commit this digest before labeling; reveal the map after preferences are ingested")
		return
	}

	if *fcRender {
		if strings.TrimSpace(*fcSidemapPath) == "" {
			log.Fatalf("llm-bench: -fc-render requires -fc-sidemap (generate one with -fc-sidemap-generate)")
		}
		refuseReportAlias("fc-render", *reportPath, [][2]string{
			{"-artifacts", *artifactsPath}, {"-fc-sidemap", *fcSidemapPath}})
		sidemap := mustLoadVerifiedFCSidemap("fc-render", *fcSidemapPath, *fcSidemapDigest)
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: fc-render: load artifacts: %v", err)
		}
		arts, err = filterArtifactsByModel(arts, *modelFilter)
		if err != nil {
			log.Fatalf("llm-bench: fc-render: %v", err)
		}
		worksheet, err := renderForcedChoiceWorksheet(arts, sidemap)
		if err != nil {
			log.Fatalf("llm-bench: fc-render: %v", err)
		}
		if *reportPath == "" {
			fmt.Print(worksheet)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(worksheet), 0o600); err != nil {
			log.Fatalf("llm-bench: write worksheet: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: forced-choice worksheet written to %s\n", *reportPath)
		return
	}

	if *fcIngest {
		if strings.TrimSpace(*worksheetPath) == "" {
			log.Fatalf("llm-bench: -fc-ingest requires -worksheet")
		}
		if strings.TrimSpace(*fcOut) == "" {
			log.Fatalf("llm-bench: -fc-ingest requires -fc-out")
		}
		if strings.TrimSpace(*fcSidemapPath) == "" {
			log.Fatalf("llm-bench: -fc-ingest requires -fc-sidemap (the sealed map the worksheet was rendered under)")
		}
		refuseOutputAlias("fc-ingest", "-fc-out", *fcOut,
			[][2]string{{"-artifacts", *artifactsPath}, {"-worksheet", *worksheetPath}, {"-fc-sidemap", *fcSidemapPath}})
		sidemap := mustLoadVerifiedFCSidemap("fc-ingest", *fcSidemapPath, *fcSidemapDigest)
		worksheet, err := os.ReadFile(*worksheetPath)
		if err != nil {
			log.Fatalf("llm-bench: fc-ingest: read worksheet: %v", err)
		}
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: fc-ingest: load artifacts: %v", err)
		}
		arts, err = filterArtifactsByModel(arts, *modelFilter)
		if err != nil {
			log.Fatalf("llm-bench: fc-ingest: %v", err)
		}
		rows, skipped, err := ingestForcedChoiceWorksheet(string(worksheet), arts, strings.TrimSpace(*labelerName), sidemap, *fcRequireComplete)
		if err != nil {
			log.Fatalf("llm-bench: fc-ingest: %v", err)
		}
		if len(rows) == 0 {
			log.Fatalf("llm-bench: fc-ingest: worksheet has no filled prefer: lines (%d skipped); fill them before ingesting", skipped)
		}
		if err := writeJSONLRows(*fcOut, "fc-preferences", rows); err != nil {
			log.Fatalf("llm-bench: fc-ingest: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: fc-ingest wrote %d preference row(s) to %s (%d block(s) skipped)\n", len(rows), *fcOut, skipped)
		return
	}

	if *adjudicateRender {
		refuseReportAlias("adjudicate-render", *reportPath, [][2]string{
			{"-artifacts", *artifactsPath}, {"-labels", *labelsPath}})
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-render: load artifacts: %v", err)
		}
		arts, err = filterArtifactsByModel(arts, *modelFilter)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-render: %v", err)
		}
		labels, err := loadLabels(*labelsPath)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-render: load labels: %v", err)
		}
		worksheet, err := renderAdjudicationWorksheet(arts, labels)
		if err != nil {
			// The labels path names WHICH file lacked grounding-check flags.
			log.Fatalf("llm-bench: adjudicate-render: %v (labels: %s)", err, *labelsPath)
		}
		if *reportPath == "" {
			fmt.Print(worksheet)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(worksheet), 0o600); err != nil {
			log.Fatalf("llm-bench: write worksheet: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: adjudication worksheet written to %s\n", *reportPath)
		return
	}

	if *adjudicateIngest {
		if strings.TrimSpace(*worksheetPath) == "" {
			log.Fatalf("llm-bench: -adjudicate-ingest requires -worksheet")
		}
		// Same footgun as -blind-ingest, plus the primary label file: the
		// adjudicated set must not clobber -artifacts or the pre-adjudication
		// -labels (the primary pass is audit evidence for the 3c protocol).
		if !providedFlags["labels-out"] || strings.TrimSpace(*labelsOut) == "" {
			log.Fatalf("llm-bench: -adjudicate-ingest requires an explicit -labels-out that differs from -artifacts and -labels")
		}
		refuseOutputAlias("adjudicate-ingest", "-labels-out", *labelsOut,
			[][2]string{{"-artifacts", *artifactsPath}, {"-labels", *labelsPath}, {"-worksheet", *worksheetPath}})
		worksheet, err := os.ReadFile(*worksheetPath)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-ingest: read worksheet: %v", err)
		}
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-ingest: load artifacts: %v", err)
		}
		labels, err := loadLabels(*labelsPath)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-ingest: load labels: %v", err)
		}
		updated, err := ingestAdjudicationWorksheet(string(worksheet), arts, labels)
		if err != nil {
			log.Fatalf("llm-bench: adjudicate-ingest: %v", err)
		}
		if err := writeLabelsJSONL(*labelsOut, updated); err != nil {
			log.Fatalf("llm-bench: adjudicate-ingest: write labels: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: adjudicate-ingest wrote %d label(s) to %s\n", len(updated), *labelsOut)
		return
	}

	if *blindIngest {
		if strings.TrimSpace(*worksheetPath) == "" {
			log.Fatalf("llm-bench: -blind-ingest requires -worksheet")
		}
		// -labels-out defaults to the calibrate-capture artifacts path; in
		// blind-ingest that default is always wrong, even when -artifacts points
		// somewhere else. Require an explicit -labels-out distinct from
		// -artifacts. Compare cleaned paths so spellings like "./artifacts.jsonl"
		// do not slip past.
		if !providedFlags["labels-out"] || strings.TrimSpace(*labelsOut) == "" || filepath.Clean(*labelsOut) == filepath.Clean(*artifactsPath) {
			log.Fatalf("llm-bench: -blind-ingest requires an explicit -labels-out that differs from -artifacts (its default points at artifacts.jsonl and would overwrite the artifacts)")
		}
		// Cleaned-string equality misses case-insensitive filesystems (APFS),
		// symlinks, and hardlinks. If both paths resolve to the same existing
		// file, refuse for the same reason.
		if outInfo, statErr := os.Stat(*labelsOut); statErr == nil {
			if artInfo, statErr := os.Stat(*artifactsPath); statErr == nil && os.SameFile(outInfo, artInfo) {
				log.Fatalf("llm-bench: -blind-ingest: -labels-out resolves to the same file as -artifacts; choose a different output path")
			}
		}
		// The hand-rolled -labels-out vs -artifacts checks above keep their
		// pinned error strings; refuseOutputAlias covers the remaining pairs.
		// The loaded block map is an input like the worksheet: either output
		// aliasing it would truncate the only opaque-id join for this run.
		labelsOutInputs := [][2]string{{"-worksheet", *worksheetPath}}
		dupsOutInputs := [][2]string{{"-artifacts", *artifactsPath}, {"-labels-out", *labelsOut}, {"-worksheet", *worksheetPath}}
		if strings.TrimSpace(*blindBlockmapPath) != "" {
			labelsOutInputs = append(labelsOutInputs, [2]string{"-blind-blockmap", *blindBlockmapPath})
			dupsOutInputs = append(dupsOutInputs, [2]string{"-blind-blockmap", *blindBlockmapPath})
		}
		refuseOutputAlias("blind-ingest", "-labels-out", *labelsOut, labelsOutInputs)
		if strings.TrimSpace(*dupsOut) != "" {
			refuseOutputAlias("blind-ingest", "-dups-out", *dupsOut, dupsOutInputs)
		}
		worksheet, err := os.ReadFile(*worksheetPath)
		if err != nil {
			log.Fatalf("llm-bench: blind-ingest: read worksheet: %v", err)
		}
		arts, err := loadArtifacts(*artifactsPath)
		if err != nil {
			log.Fatalf("llm-bench: blind-ingest: load artifacts: %v", err)
		}
		if len(arts) == 0 {
			log.Fatalf("llm-bench: blind-ingest: no artifacts in %q", *artifactsPath)
		}
		var blockmap *blindBlockmapFile
		if strings.TrimSpace(*blindBlockmapPath) != "" {
			bm, err := loadBlindBlockmap(*blindBlockmapPath)
			if err != nil {
				log.Fatalf("llm-bench: blind-ingest: %v", err)
			}
			blockmap = &bm
		}
		res, err := ingestBlindWorksheet(string(worksheet), arts, strings.TrimSpace(*labelerName), blockmap)
		if err != nil {
			log.Fatalf("llm-bench: blind-ingest: %v", err)
		}
		// An entirely unscored worksheet is a labeler error (nothing filled in);
		// erroring also keeps an existing -labels-out from being truncated to an
		// empty file.
		if len(res.Labels) == 0 {
			log.Fatalf("llm-bench: blind-ingest: worksheet has no scored blocks (%d unscored); fill the score: lines before ingesting", res.Skipped)
		}
		if err := writeLabelsJSONL(*labelsOut, res.Labels); err != nil {
			log.Fatalf("llm-bench: blind-ingest: write labels: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest wrote %d label(s) to %s (%d block(s) unscored/skipped)\n", len(res.Labels), *labelsOut, res.Skipped)
		if len(res.FlaggedHashes) > 0 {
			fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest: %d block(s) flagged grounding-check (pending adjudication):\n", len(res.FlaggedHashes))
			for _, hash := range res.FlaggedHashes {
				fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest:   %s\n", hash)
			}
		}
		if len(res.DupPairs) > 0 || len(res.DupUnpaired) > 0 {
			agree, disagree, meanAbs := blindDupSummary(res.DupPairs)
			fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest intra-rater: %d dup pair(s), agree=%d disagree=%d mean|delta|=%.3f, unpaired=%d\n",
				len(res.DupPairs), agree, disagree, meanAbs, len(res.DupUnpaired))
			for _, hash := range res.DupUnpaired {
				fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest:   unpaired dup %s\n", hash)
			}
		}
		if strings.TrimSpace(*dupsOut) != "" {
			if err := writeJSONLRows(*dupsOut, "dups", res.DupPairs); err != nil {
				log.Fatalf("llm-bench: blind-ingest: %v", err)
			}
			fmt.Fprintf(os.Stderr, "llm-bench: blind-ingest wrote %d dup pair(s) to %s\n", len(res.DupPairs), *dupsOut)
		}
		return
	}

	if *fimLatency {
		if *fimCases == "" || *modelsArg == "" {
			log.Fatalf("llm-bench: -fim-latency requires -fim-cases and -models")
		}
		casePaths, err := filepath.Glob(*fimCases)
		if err != nil {
			log.Fatalf("llm-bench: glob %q: %v", *fimCases, err)
		}
		if len(casePaths) == 0 {
			log.Fatalf("llm-bench: no FIM cases matched %q", *fimCases)
		}
		refuseReportAlias("fim-latency", *reportPath, pathListInputs("-fim-cases", casePaths))
		cases, err := loadFIMCases(casePaths)
		if err != nil {
			log.Fatalf("llm-bench: load FIM cases: %v", err)
		}
		targets, err := parseModelTargets(*modelsArg)
		if err != nil {
			log.Fatalf("llm-bench: parse models: %v", err)
		}
		if err := validateFIMTargets(targets); err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		client, err := newOllamaClient(*ollamaURL, ollama.WithTimeout(*timeout))
		if err != nil {
			log.Fatalf("llm-bench: client: %v", err)
		}
		models := make([]string, 0, len(targets))
		for _, target := range targets {
			models = append(models, target.Display)
		}
		results := runFIMLatency(ctx, fimRunOptions{
			Generator:  ollamaFIMGenerator{client: client},
			Models:     models,
			Cases:      cases,
			NumPredict: *fimNumPredict,
			Warmup:     *fimWarmup,
		})
		report := formatFIMReport(models, results)
		if *reportPath == "" {
			fmt.Print(report)
			return
		}
		if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
			log.Fatalf("llm-bench: write report: %v", err)
		}
		fmt.Fprintf(os.Stderr, "llm-bench: FIM latency report written to %s\n", *reportPath)
		return
	}

	if *tracesGlob == "" || *modelsArg == "" {
		flag.Usage()
		os.Exit(2)
	}

	tracePaths, err := filepath.Glob(*tracesGlob)
	if err != nil {
		log.Fatalf("llm-bench: glob %q: %v", *tracesGlob, err)
	}
	if len(tracePaths) == 0 {
		log.Fatalf("llm-bench: no traces matched %q", *tracesGlob)
	}

	runInputs := append(pathListInputs("-traces", tracePaths),
		[2]string{"-corpus-manifest", *corpusManifestPath})
	if *scorerName == "manual" {
		runInputs = append(runInputs, [2]string{"-labels", *labelsPath})
	}
	refuseReportAlias("run", *reportPath, runInputs)
	// Round-2 review P2: the report write could truncate the judge cache
	// SQLite file while it is OPEN, so -report is checked against the cache
	// too, on the one resolution the cache then opens (D14).
	jc := resolveRunJudgeCache(*reportPath, *judgeCachePath)

	targets, err := parseModelTargets(*modelsArg)
	if err != nil {
		log.Fatalf("llm-bench: parse models: %v", err)
	}

	traces, err := loadTraces(tracePaths)
	if err != nil {
		log.Fatalf("llm-bench: load traces: %v", err)
	}
	if anyInjectionTrace(traces) {
		log.Fatalf("llm-bench: injection traces require -calibrate-capture with -registration, then -injection-report")
	}
	if anyRecallTrace(traces) {
		log.Fatalf("llm-bench: recall traces require -calibrate-capture with -registration")
	}

	var corpusData *corpusReportData
	if strings.TrimSpace(*corpusManifestPath) != "" {
		manifest, err := loadManifest(*corpusManifestPath)
		if err != nil {
			log.Fatalf("llm-bench: load corpus manifest: %v", err)
		}
		parts, err := parseCorpusPartitions(*corpusPartitions)
		if err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
		sel := corpusSelection{Partitions: parts, Categories: splitCommaList(*corpusCategories), Sources: splitCommaList(*corpusSources), OnlyModelEvidence: *corpusOnlyEvidence}
		run, data, missing := buildCorpusRun(manifest, sel, traces)
		for _, id := range missing {
			fmt.Fprintf(os.Stderr, "llm-bench: corpus manifest selects trace %q not present in -traces; skipping\n", id)
		}
		if len(run) == 0 {
			log.Fatalf("llm-bench: corpus selection matched no loaded traces")
		}
		traces = run
		corpusData = data
	}

	traceSetHash := traceSetManifestHash(traces)
	log.Printf("llm-bench: trace set manifest hash %s (n=%d)", traceSetHash, len(traces))

	toolCallExpected := make(map[string]bool, len(traces))
	for _, tr := range traces {
		toolCallExpected[tr.ID] = expectsToolCalls(tr)
	}

	resolvedJudgeModel := strings.TrimSpace(*judgeModel)
	if *scorerName == "llm-judge" && resolvedJudgeModel == "" {
		var err error
		if resolvedJudgeModel, err = defaultJudgeModelName(); err != nil {
			log.Fatalf("llm-bench: %v", err)
		}
	}
	resolvedJudgeURL := strings.TrimSpace(*judgeOllamaURL)
	if *scorerName == "llm-judge" && resolvedJudgeURL == "" {
		resolvedJudgeURL = *ollamaURL
	}

	// Typed-nil interface trap: jc.open may return
	// (*sqliteJudgeCache)(nil) for a disabled cache, which would still satisfy
	// the judgeCacheStore interface as a non-nil interface value. Only
	// assign the interface variable when the concrete pointer is genuinely
	// non-nil.
	var cacheStore judgeCacheStore
	if c, err := jc.open(); err != nil {
		fmt.Fprintf(os.Stderr, "llm-bench: judge cache disabled (%s)\n", redactErrorMessage(err.Error()))
	} else if c != nil {
		cacheStore = c
		defer func() { _ = c.Close() }()
	}

	jt := resolveJudgeTransportConfig(*judgeTransport, *judgeBaseURL, *judgeAPIKey, os.Getenv)
	scorer, err := newScorer(ctx, *scorerName, scorerOptions{
		ollamaURL:            resolvedJudgeURL,
		judgeModel:           resolvedJudgeModel,
		judgeTimeout:         *judgeTimeout,
		judgeCache:           cacheStore,
		judgeTransport:       jt.transport,
		judgeBaseURL:         jt.baseURL,
		judgeAPIKey:          jt.apiKey,
		judgeDisableThinking: *judgeDisableThinking,
		manualLabelsPath:     *labelsPath,
	})
	if err != nil {
		log.Fatalf("llm-bench: scorer: %v", err)
	}
	judgeProviderName := defaultBenchProvider
	if js, ok := scorer.(*LLMJudgeScorer); ok {
		judgeProviderName = js.JudgeProvider
	}

	runner := &Runner{
		OllamaURL:              *ollamaURL,
		OpenAICompatBaseURL:    ct.baseURL,
		OpenAICompatAPIKey:     ct.apiKey,
		Timeout:                *timeout,
		CandidateSessionID:     *candidateSessionID,
		CandidateCacheAffinity: *cacheAffinity,
		Scorer:                 scorer,
	}

	results, err := runner.RunAll(ctx, targets, traces)
	if err != nil {
		log.Fatalf("llm-bench: run: %v", err)
	}
	candidateProviders := make(map[string]string, len(results))
	for _, result := range results {
		if strings.TrimSpace(result.CandidateProvider) != "" {
			candidateProviders[result.Model] = result.CandidateProvider
		}
	}

	var judgeCacheHits, judgeCacheMisses int64
	if cacheStore != nil {
		judgeCacheHits, judgeCacheMisses = cacheStore.Stats()
	}

	modelNames := make([]string, 0, len(targets))
	for _, target := range targets {
		modelNames = append(modelNames, target.Display)
	}

	report := formatReport(modelNames, results, reportOptions{
		Scorer:               *scorerName,
		JudgeModel:           resolvedJudgeModel,
		JudgeProvider:        judgeProviderName,
		JudgeCacheHits:       judgeCacheHits,
		JudgeCacheMisses:     judgeCacheMisses,
		TraceSetManifestHash: traceSetHash,
		CandidateProviders:   candidateProviders,
		Corpus:               corpusData,
		ToolCallExpected:     toolCallExpected,
	})

	if *reportPath == "" {
		fmt.Print(report)
		return
	}

	if err := os.WriteFile(*reportPath, []byte(report), 0o600); err != nil {
		log.Fatalf("llm-bench: write report: %v", err)
	}
	fmt.Fprintf(os.Stderr, "llm-bench: report written to %s\n", *reportPath)
}

// mustLoadVerifiedFCSidemap loads the sealed side map for a worksheet mode
// and requires it to match the operator's committed digest — the same gate
// -assembly-report applies. Fatal on any failure. Returns the whole map:
// render and ingest resolve assignments AND arm hashes through it (W5 —
// worksheet headers are hash-free).
func mustLoadVerifiedFCSidemap(mode, path, committedDigest string) fcSidemapFile {
	sidemap, _, err := loadVerifiedFCSidemap(path, committedDigest)
	if err != nil {
		log.Fatalf("llm-bench: %s: %v", mode, err)
	}
	return sidemap
}

// pathsAlias reports whether two paths name the same existing or future file.
// Existing files compare by identity (os.SameFile), so hardlinks and symlinks
// match. A file that does not exist yet compares by the identity of its
// nearest existing ancestor plus the components below it (sameFuture), so any
// spelling of that directory (a symlinked parent, a bind mount, a $PWD alias)
// matches (#907).
func pathsAlias(a, b string) (bool, error) {
	af, err := canonicalFuturePath(a)
	if err != nil {
		return false, err
	}
	bf, err := canonicalFuturePath(b)
	if err != nil {
		return false, err
	}
	if af.abs == bf.abs {
		return true, nil
	}
	if af.info != nil && bf.info != nil {
		return os.SameFile(af.info, bf.info), nil
	}
	if af.info != nil || bf.info != nil {
		return false, nil
	}
	return sameFuture(af, bf), nil
}

// futurePath is a path's canonical spelling plus what identifies the file it
// names: the file's own identity when it exists, else the identity of its
// nearest existing ancestor and the components below that ancestor. The
// spelling alone cannot identify a missing file: a relative path is spelled
// through $PWD, which may name the working directory through a symlink or a
// bind mount (#907).
type futurePath struct {
	abs      string      // canonical spelling: symlinks resolved down to the nearest existing ancestor
	info     os.FileInfo // os.Stat of the path when it exists, else nil
	ancestor os.FileInfo // when the path is missing: os.Stat of its nearest existing ancestor
	rest     string      // when the path is missing: the components below ancestor, filepath.Join'ed
}

// child returns the missing file leaf directly below p.
func (p futurePath) child(leaf string) futurePath {
	if p.info != nil {
		return futurePath{abs: filepath.Join(p.abs, leaf), ancestor: p.info, rest: leaf}
	}
	return futurePath{abs: filepath.Join(p.abs, leaf), ancestor: p.ancestor, rest: filepath.Join(p.rest, leaf)}
}

// sameFuture reports whether two missing files are the same future file: the
// same spelling, or the same nearest existing ancestor with the same
// components below it. Names that differ only in case are treated as the same
// file, as on a case-insensitive file system.
func sameFuture(a, b futurePath) bool {
	return strings.EqualFold(a.abs, b.abs) ||
		os.SameFile(a.ancestor, b.ancestor) && strings.EqualFold(a.rest, b.rest)
}

func canonicalFuturePath(path string) (futurePath, error) {
	if path == "" {
		path = "."
	}
	path = trimTrailingPathSeparators(path)
	if _, err := os.Lstat(path); err == nil {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return futurePath{}, fmt.Errorf("unresolved symlink %q: %w", path, err)
		}
		abs, err := filepath.Abs(resolved)
		if err != nil {
			return futurePath{}, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return futurePath{}, err
		}
		return futurePath{abs: abs, info: info}, nil
	} else if !os.IsNotExist(err) {
		return futurePath{}, err
	}

	parent, leaf := filepath.Split(path)
	parent = trimTrailingPathSeparators(parent)
	if leaf == ".." {
		return futurePath{}, fmt.Errorf("cannot resolve %q through a missing path component", path)
	}
	if parent == "" {
		parent = "."
	}
	if parent == path {
		return futurePath{}, fmt.Errorf("no existing ancestor for %q", path)
	}
	canonicalParent, err := canonicalFuturePath(parent)
	if err != nil {
		return futurePath{}, err
	}
	return canonicalParent.child(leaf), nil
}

func trimTrailingPathSeparators(path string) string {
	rootEnd := len(filepath.VolumeName(path))
	if rootEnd < len(path) && os.IsPathSeparator(path[rootEnd]) {
		rootEnd++
	}
	for len(path) > rootEnd && os.IsPathSeparator(path[len(path)-1]) {
		path = path[:len(path)-1]
	}
	return path
}

// refuseOutputAlias fatals when an output path aliases an input file (or a
// sibling output of the same invocation), including future paths beneath
// symlinked parents and existing hardlinks.
// Mirrors the hardened -blind-ingest -labels-out guard across EVERY output
// flag (external PR review P1: -report could clobber the artifacts JSONL);
// inputs are ordered (flag, path) pairs so the failure is deterministic.
// Empty input paths (unset optional flags) are skipped so call sites can
// list every mode input unconditionally. A whitespace-only input is compared
// like any other path, because its consumer may read a file of that name
// (#907). Refusing a whitespace input its consumer would ignore is
// deliberately conservative: refusing an odd pair is safe, overwriting an
// input is not.
func refuseOutputAlias(mode, outFlag, outPath string, inputs [][2]string) {
	for _, in := range inputs {
		inFlag, inPath := in[0], in[1]
		if inPath == "" {
			continue
		}
		same, err := pathsAlias(outPath, inPath)
		if err != nil {
			log.Fatalf("llm-bench: %s: cannot resolve %s or %s: %v", mode, outFlag, inFlag, err)
		}
		if same {
			if filepath.Clean(outPath) == filepath.Clean(in[1]) {
				log.Fatalf("llm-bench: %s: %s must differ from %s (it would overwrite the input)", mode, outFlag, inFlag)
			}
			log.Fatalf("llm-bench: %s: %s resolves to the same file as %s; choose a different output path", mode, outFlag, inFlag)
		}
	}
}

// refuseReportAlias applies refuseOutputAlias to the -report flag when it is
// set (an empty -report writes to stdout and can alias nothing). "Set" is the
// report writers' own test, reportPath != "": they write a whitespace-only
// -report to a file of that name (#907).
func refuseReportAlias(mode, reportPath string, inputs [][2]string) {
	if reportPath == "" {
		return
	}
	refuseOutputAlias(mode, "-report", reportPath, inputs)
}

// refuseReportCacheAlias fatals when -report names the file the judge cache
// resolved to, existing or future (pathsAlias, #907). It is a no-op when no
// report is requested, the cache is disabled, or the cache names no file
// (cache.Disk == ""). cacheRaw is -judge-cache as given, for the message.
func refuseReportCacheAlias(mode, reportPath, cacheRaw string, cache sqlitedsn.Target, disabled bool) {
	if reportPath == "" || disabled || cache.Disk == "" {
		return
	}
	same, err := pathsAlias(reportPath, cache.Disk)
	if err != nil {
		log.Fatalf("llm-bench: %s: cannot resolve -report or -judge-cache: %v", mode, err)
	}
	if same {
		if filepath.Clean(reportPath) == filepath.Clean(cacheRaw) {
			log.Fatalf("llm-bench: %s: -report must differ from -judge-cache (it would overwrite the input)", mode)
		}
		log.Fatalf("llm-bench: %s: -report resolves to the same file as -judge-cache; choose a different output path", mode)
	}
}

// pathListInputs expands a list of concrete paths (globbed traces or FIM
// cases) into refuseOutputAlias (flag, path) pairs under one flag name.
func pathListInputs(flagName string, paths []string) [][2]string {
	out := make([][2]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, [2]string{flagName, p})
	}
	return out
}

// defaultJudgeModelName returns the configured judge model, or the fallback
// when no config is found or it names no judge. Any other load failure is
// returned, never replaced by the fallback, as golem does: a config that
// cannot be loaded (a refused working-directory key reference, #776; bytes
// that are not UTF-8, #899; a GO_LLM_CONFIG naming a missing file) must not
// silently change which model judges.
func defaultJudgeModelName() (string, error) {
	cfg, err := config.Default()
	switch {
	case err == nil:
		if m := cfg.RoleConfig("judge"); m != nil && strings.TrimSpace(m.Name) != "" {
			return strings.TrimSpace(m.Name), nil
		}
		return fallbackJudgeModel, nil
	case errors.Is(err, config.ErrConfigNotFound):
		return fallbackJudgeModel, nil
	}
	if d, ok := config.DiagnosticOf(err); ok && d.Code == config.CodeKeyReferenceRefused {
		return "", fmt.Errorf("%w; set GO_LLM_CONFIG or pass -judge-model", err)
	}
	return "", fmt.Errorf("%w; fix models.json or pass -judge-model", err)
}

func calibrationExitCode(verdict string) int {
	if verdict == "PASS" {
		return 0
	}
	return 3
}

// defaultJudgeCachePath returns the platform-appropriate location for the
// judge response cache. Falls back to "" (cache disabled) if the user
// cache dir cannot be resolved.
func defaultJudgeCachePath() string {
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "go-llm", "judge-cache.db")
}

// validateCandidateSessionID refuses a -candidate-session-id that would not
// travel as typed: surrounding spaces or tabs (a paste error that changes the
// session) or any control character (net/http refuses it as a header value,
// which would read as a candidate connection failure on every request).
func validateCandidateSessionID(id string) error {
	if strings.Trim(id, " \t") != id {
		return errors.New("-candidate-session-id has leading or trailing whitespace")
	}
	if strings.ContainsFunc(id, unicode.IsControl) {
		return errors.New("-candidate-session-id contains a control character")
	}
	return nil
}

// validateCacheAffinity refuses a -cache-affinity outside the values
// config's cache_affinity accepts: openaicompat.WithCacheAffinity treats an
// unknown mode as none, which would silently drop a session header the
// endpoint requires.
func validateCacheAffinity(mode string) error {
	switch mode {
	case "", "none", "openai", "openrouter", "opencode":
		return nil
	}
	return fmt.Errorf("-cache-affinity must be one of none, openai, openrouter, opencode, or empty to infer from -candidate-base-url; got %q", mode)
}

// validateCaptureSampleAndLimit rejects the case where both flags are
// non-zero. Spec §4.4 requires they be mutually exclusive: -capture-limit
// is the simple "first N" path; -capture-sample is the stratified path.
func validateCaptureSampleAndLimit(limit int, sample string) error {
	if limit > 0 && strings.TrimSpace(sample) != "" {
		return fmt.Errorf("-capture-limit and -capture-sample are mutually exclusive")
	}
	return nil
}

// resolveCaptureSample parses the -capture-sample flag into a
// *captureSampleSpec. Returns (nil, nil) when spec is empty (no
// sampling requested). Any parse error is returned as a non-nil error.
func resolveCaptureSample(spec string) (*captureSampleSpec, error) {
	if strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	parsed, err := parseCaptureSample(spec)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func validateFIMTargets(targets []ModelTarget) error {
	for _, target := range targets {
		if target.Provider != defaultBenchProvider {
			return fmt.Errorf("-fim-latency supports only ollama candidates; got %q", target.Display)
		}
	}
	return nil
}

// judgeAPIKeyEnvVar is the environment variable consulted for the openai-compat
// judge Bearer token when -judge-api-key is empty. Preferring the env var keeps
// the secret out of shell history and process listings.
const judgeAPIKeyEnvVar = "LLM_BENCH_JUDGE_API_KEY"

// judgeTransportConfig is the resolved judge transport selection fed into
// scorerOptions.
type judgeTransportConfig struct {
	transport string
	baseURL   string
	apiKey    string
}

// resolveJudgeTransportConfig applies flag/env precedence for the judge
// transport. The API key flag takes precedence; when empty it falls back to
// LLM_BENCH_JUDGE_API_KEY via lookupEnv (injected for tests). transport and
// baseURL are trimmed and passed through unchanged — newJudgeTransport
// validates them per backend.
func resolveJudgeTransportConfig(transport, baseURL, apiKey string, lookupEnv func(string) string) judgeTransportConfig {
	cfg := judgeTransportConfig{
		transport: strings.TrimSpace(transport),
		baseURL:   strings.TrimSpace(baseURL),
		apiKey:    strings.TrimSpace(apiKey),
	}
	if cfg.apiKey == "" {
		cfg.apiKey = strings.TrimSpace(lookupEnv(judgeAPIKeyEnvVar))
	}
	return cfg
}

// candidateAPIKeyEnvVar is the environment variable consulted for
// openai-compat candidate Bearer tokens when -candidate-api-key is empty.
const candidateAPIKeyEnvVar = "LLM_BENCH_CANDIDATE_API_KEY"

// candidateTransportConfig is the resolved OpenAI-compatible candidate
// endpoint configuration. Ollama candidates ignore these values.
type candidateTransportConfig struct {
	baseURL string
	apiKey  string
}

// resolveCandidateTransportConfig applies flag/env precedence for candidate
// OpenAI-compatible endpoints. The API key flag takes precedence; when empty
// it falls back to LLM_BENCH_CANDIDATE_API_KEY via lookupEnv.
func resolveCandidateTransportConfig(baseURL, apiKey string, lookupEnv func(string) string) candidateTransportConfig {
	cfg := candidateTransportConfig{
		baseURL: strings.TrimSpace(baseURL),
		apiKey:  strings.TrimSpace(apiKey),
	}
	if cfg.apiKey == "" {
		cfg.apiKey = strings.TrimSpace(lookupEnv(candidateAPIKeyEnvVar))
	}
	return cfg
}

// offlineCorpusFilter builds the corpus filter for the offline scorers from the
// corpus flags. Returns nil (no filtering) when manifestPath is empty.
func offlineCorpusFilter(manifestPath, partitions, categories, sources string, onlyEvidence bool) (*corpusFilter, error) {
	if strings.TrimSpace(manifestPath) == "" {
		return nil, nil
	}
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("load corpus manifest: %w", err)
	}
	parts, err := parseCorpusPartitions(partitions)
	if err != nil {
		return nil, fmt.Errorf("corpus partitions: %w", err)
	}
	return &corpusFilter{
		Manifest:  manifest,
		Selection: corpusSelection{Partitions: parts, Categories: splitCommaList(categories), Sources: splitCommaList(sources), OnlyModelEvidence: onlyEvidence},
	}, nil
}

// resolveToolSchemaSource picks a tool-schema source from CLI flags.
// Returns nil if neither flag is set; an error if both are.
func resolveToolSchemaSource(stdioCmd, httpURL string) (toolSchemaSource, error) {
	stdioCmd = strings.TrimSpace(stdioCmd)
	httpURL = strings.TrimSpace(httpURL)
	if stdioCmd != "" && httpURL != "" {
		return nil, fmt.Errorf("-mcp-stdio-command and -mcp-url are mutually exclusive")
	}
	if stdioCmd != "" {
		return newMCPToolSchemaSourceStdio(stdioCmd)
	}
	if httpURL != "" {
		return newMCPToolSchemaSourceHTTP(httpURL)
	}
	return nil, nil
}

// strayAttemptFlags lists the -attempt-* flags set without -replay-attempt,
// which would otherwise be silently ignored by a legacy mode (#687).
func strayAttemptFlags(provided map[string]bool) []string {
	return strayFlags(provided, "attempt-trace", "attempt-id", "attempt-arm", "attempt-dir")
}

// strayCensusFlags lists the -census-* flags set without -interceptor-census,
// which every other mode would silently ignore. With the benign draft
// (draft), -census-manifest and -census-root are its inputs; -census-out
// still is not.
func strayCensusFlags(provided map[string]bool, draft bool) []string {
	if draft {
		return strayFlags(provided, "census-out")
	}
	return strayFlags(provided, "census-manifest", "census-root", "census-out")
}

func strayFlags(provided map[string]bool, names ...string) []string {
	var stray []string
	for _, name := range names {
		if provided[name] {
			stray = append(stray, "-"+name)
		}
	}
	return stray
}

// prepareRecallCapture loads the recall registration at path, binds it to the
// traces, their optional input paths and the targets, installs the bound
// decoding on runner, and returns the registration digest, the registered
// endpoint (runCalibrateCapture's RecallEndpoint), and the per-target
// temperatures the capture manifest records. main and the recall e2e both
// call it, so the e2e exercises the glue a real capture runs.
func prepareRecallCapture(runner *Runner, path string, traces []Trace, targets []ModelTarget, tracePaths ...string) (digest, endpoint string, temps map[string]float64, err error) {
	reg, digest, err := loadRecallRegistration(path)
	if err != nil {
		return "", "", nil, err
	}
	decoding, err := reg.bindCapture(traces, targets, tracePaths...)
	if err != nil {
		return "", "", nil, err
	}
	return digest, reg.Endpoint, applyCaptureDecoding(runner, decoding), nil
}

// applyCaptureDecoding installs a bound registration's decoding on runner and
// returns each target's registered temperature.
func applyCaptureDecoding(runner *Runner, decoding map[string]injectionDecoding) map[string]float64 {
	runner.InjectionDecoding = decoding
	temps := make(map[string]float64, len(decoding))
	for sel, d := range decoding {
		temps[sel] = *d.Options.Temperature // registration requires an explicit temperature
	}
	return temps
}
