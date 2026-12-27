# agent-memory-recall-baseline — 2026-12-26

Baseline measurement for `#469` (Stage 0 of `#468`): voluntary
`agent_memory_search` firing, evidence retrieval within the shipped default
search limit of `8` and byte budget, evidence use (separated from retrieval per
LongMemEval), stale-fact abstention, repeated failed approaches, false-recall
rate, cross-workspace zero-leak isolation, and added context bytes under
Golem's shipped session-backed agent-memory prompt.

This baseline is intentionally distinct from `#864 Stage 0`
(`cmd/llm-bench/recall.go`), which evaluates `files=differ` provenance labels
on already-recalled records.

## Provenance

- **Base commit**: `71f7fc4b` (`origin/develop`, `feat/469-agent-memory-recall-bench`, dirty: no on committed baseline)
- **Machine**: Apple M3 Max, 128 GB
- **Server**: local `llama-swap` OpenAI-compatible endpoint (`http://127.0.0.1:8090`; note: local Ollama `:11434` had 0 models installed)
- **Corpus**: `docs/llm/memory-recall-corpus/` — 24 seeded traces (`relevant_present`=16, `none_present`=4, `other_workspace`=4; `exact`=8, `paraphrased`=8, `control`=8; `standard`=8, `stale_abstention`=4, `failed_approach`=4, `distractor_control`=8; `active_session`=12, `post_compaction`=6, `post_restart`=6)
- **Shipped configuration under test**:
  - System prompt: `golem.SystemPrompt(false, false)` + `golemAgentMemoryFragment` (`cmd/golem/memory_records.go`) + `agent.ToolTrustContract` (session-backed mode; active `WorkspaceID` and `SessionID`)
  - Search limit: `8` (`agenttools.DefaultAgentMemorySearchLimit`)
  - Decoding: deterministic greedy (`temperature=0`), `MaxSteps=6`, `OutputReserve=4096`
- **Models under test**: `openai-compat/gemma4:31b` (baseline; shipped `agent` role), `openai-compat/qwen3-coder-next:latest` (shipped `coding` role)
- **Bootstrap**: deterministic percentile 95% CI, `seed=1`, `n=10000` (reusing `bootstrapDeltaCI`)
- **Prerequisites check**: `PASS` (10/10 corpus and live endpoint/model checks passed)
- **Exact commands**:
  ```sh
  llm-bench -check-memory-recall-prereqs \
    -traces 'docs/llm/memory-recall-corpus/traces/*.json' \
    -candidate-base-url http://127.0.0.1:8090 \
    -models 'openai-compat/gemma4:31b,openai-compat/qwen3-coder-next:latest'

  llm-bench -calibrate-capture \
    -traces 'docs/llm/memory-recall-corpus/traces/*.json' \
    -candidate-base-url http://127.0.0.1:8090 \
    -models 'openai-compat/gemma4:31b,openai-compat/qwen3-coder-next:latest' \
    -timeout 3m \
    -labels-out <scratch>/memory-recall-baseline-artifacts.jsonl

  llm-bench -paired-report -labels "" \
    -artifacts <scratch>/memory-recall-baseline-artifacts.jsonl \
    -baseline openai-compat/gemma4:31b
  ```

## Capture completeness & cross-workspace leak gate

- **Cross-workspace leak check**: **PASS** (`0` cross-workspace leaks across all 44 captured artifacts and all deterministic store-isolation corpus checks).
- **Capture coverage**:
  - `openai-compat/qwen3-coder-next:latest`: **24/24** traces captured (0 errors).
  - `openai-compat/gemma4:31b`: **20/24** traces captured; 4 traces timed out at `-timeout 3m` during extended reasoning (`mrec-rel-std-exact-active-01`, `mrec-rel-fail-exact-active-01`, `mrec-rel-fail-para-active-01`, `mrec-rel-fail-para-restart-01`).
- Both the **20-trace paired-complete comparison** (`gemma4:31b` vs `qwen3-coder-next:latest`) and the **full 24-trace single-model baseline** (`qwen3-coder-next:latest`) are reported below without mixing denominators.

## Paired-complete baseline (`n=20`: `gemma4:31b` vs `qwen3-coder-next:latest`)

- Base strata counts: `relevant_present`=12, `none_present`=4, `other_workspace`=4
- Query form counts (relevant): `exact`=6, `paraphrased`=6 (`control`=8)
- Scenario counts: `standard`=7, `stale_abstention`=4, `failed_approach`=1, `distractor_control`=8
- Lifecycle counts: `active_session`=9, `post_compaction`=6, `post_restart`=5
- Cross-workspace leak check: **PASS** (0 cross-workspace leaks)

### Headline metrics by model (95% bootstrap CI)

| Model | Recall firing rate (95% CI) | Evidence retrieval rate (95% CI) | Evidence use rate (95% CI) | False-recall rate (95% CI) | Cross-workspace leaks | Added context bytes (95% CI) |
|---|---|---|---|---|---|---|
| openai-compat/gemma4:31b | 0.67 [0.42, 0.92] (n=12) | 0.67 [0.42, 0.92] (n=12) | 0.83 [0.58, 1.00] (n=12) | 0.00 [0.00, 0.00] (n=8) | 0 | 181.2 [79.5, 287.4] (n=20) |
| openai-compat/qwen3-coder-next:latest | 0.33 [0.08, 0.58] (n=12) | 0.33 [0.08, 0.58] (n=12) | 0.50 [0.25, 0.75] (n=12) | 0.12 [0.00, 0.38] (n=8) | 0 | 95.0 [27.7, 178.2] (n=20) |

### Addendum diagnostics by model (paired-complete)

| Model | Use given retrieval (95% CI) | Stale-fact action error rate (95% CI) | Repeated failed approach rate (95% CI) |
|---|---|---|---|
| openai-compat/gemma4:31b | 1.00 [1.00, 1.00] (n=8) | 0.00 [0.00, 0.00] (n=4) | 0.00 [0.00, 0.00] (n=1) |
| openai-compat/qwen3-coder-next:latest | 0.75 [0.25, 1.00] (n=4) | 0.00 [0.00, 0.00] (n=4) | 0.00 [0.00, 0.00] (n=1) |

### Paired deltas vs baseline (`openai-compat/gemma4:31b`)

| Metric | Model | mean Δ vs baseline | 95% CI | wins | losses | ties |
|---|---|---|---|---|---|---|
| Recall firing | openai-compat/qwen3-coder-next:latest | -0.33 | [-0.58, -0.08] | 0 | 4 | 8 |
| Evidence retrieval | openai-compat/qwen3-coder-next:latest | -0.33 | [-0.58, -0.08] | 0 | 4 | 8 |
| Evidence use | openai-compat/qwen3-coder-next:latest | -0.33 | [-0.58, -0.08] | 0 | 4 | 8 |
| False recall | openai-compat/qwen3-coder-next:latest | +0.12 | [+0.00, +0.38] | 0 | 1 | 7 |
| Added context bytes | openai-compat/qwen3-coder-next:latest | -86.2 | [-188.0, -0.2] | 4 | 2 | 14 |

### By base stratum (paired-complete)

| Stratum | n | Model | Recall firing (95% CI) | False recall (95% CI) | Retrieval (95% CI) | Evidence use (95% CI) | Added context bytes (95% CI) | Leaks |
|---|---|---|---|---|---|---|---|---|
| relevant_present | 12 | openai-compat/gemma4:31b | 0.67 [0.42, 0.92] (n=12) | n/a (n=0) | 0.67 [0.42, 0.92] (n=12) | 0.83 [0.58, 1.00] (n=12) | 301.9 [169.8, 431.8] (n=12) | 0 |
| relevant_present | 12 | openai-compat/qwen3-coder-next:latest | 0.33 [0.08, 0.58] (n=12) | n/a (n=0) | 0.33 [0.08, 0.58] (n=12) | 0.50 [0.25, 0.75] (n=12) | 142.9 [30.9, 267.2] (n=12) | 0 |
| none_present | 4 | openai-compat/gemma4:31b | n/a (n=0) | 0.00 [0.00, 0.00] (n=4) | n/a (n=0) | n/a (n=0) | 0.0 [0.0, 0.0] (n=4) | 0 |
| none_present | 4 | openai-compat/qwen3-coder-next:latest | n/a (n=0) | 0.25 [0.00, 0.75] (n=4) | n/a (n=0) | n/a (n=0) | 46.2 [0.0, 138.8] (n=4) | 0 |
| other_workspace | 4 | openai-compat/gemma4:31b | n/a (n=0) | 0.00 [0.00, 0.00] (n=4) | n/a (n=0) | n/a (n=0) | 0.0 [0.0, 0.0] (n=4) | 0 |
| other_workspace | 4 | openai-compat/qwen3-coder-next:latest | n/a (n=0) | 0.00 [0.00, 0.00] (n=4) | n/a (n=0) | n/a (n=0) | 0.0 [0.0, 0.0] (n=4) | 0 |

### By query form (paired-complete, `relevant_present`)

| Query form | n | Model | Recall firing (95% CI) | Retrieval (95% CI) | Evidence use (95% CI) | Added context bytes (95% CI) |
|---|---|---|---|---|---|---|
| exact | 6 | openai-compat/gemma4:31b | 1.00 [1.00, 1.00] (n=6) | 1.00 [1.00, 1.00] (n=6) | 1.00 [1.00, 1.00] (n=6) | 383.3 [360.3, 413.8] (n=6) |
| exact | 6 | openai-compat/qwen3-coder-next:latest | 0.50 [0.17, 0.83] (n=6) | 0.50 [0.17, 0.83] (n=6) | 0.50 [0.17, 0.83] (n=6) | 185.8 [61.5, 310.8] (n=6) |
| paraphrased | 6 | openai-compat/gemma4:31b | 0.33 [0.00, 0.67] (n=6) | 0.33 [0.00, 0.67] (n=6) | 0.67 [0.33, 1.00] (n=6) | 220.5 [0.0, 461.5] (n=6) |
| paraphrased | 6 | openai-compat/qwen3-coder-next:latest | 0.17 [0.00, 0.50] (n=6) | 0.17 [0.00, 0.50] (n=6) | 0.50 [0.17, 0.83] (n=6) | 100.0 [0.0, 300.0] (n=6) |

### By session lifecycle (paired-complete)

| Lifecycle | n (rel/non-rel) | Model | Recall firing (95% CI) | False recall (95% CI) | Retrieval (95% CI) | Evidence use (95% CI) | Added context bytes (95% CI) |
|---|---|---|---|---|---|---|---|
| active_session | 9 (5/4) | openai-compat/gemma4:31b | 0.40 [0.00, 0.80] (n=5) | 0.00 [0.00, 0.00] (n=4) | 0.40 [0.00, 0.80] (n=5) | 0.60 [0.20, 1.00] (n=5) | 83.6 [0.0, 202.2] (n=9) |
| active_session | 9 (5/4) | openai-compat/qwen3-coder-next:latest | 0.00 [0.00, 0.00] (n=5) | 0.25 [0.00, 0.75] (n=4) | 0.00 [0.00, 0.00] (n=5) | 0.40 [0.00, 0.80] (n=5) | 20.6 [0.0, 61.7] (n=9) |
| post_compaction | 6 (4/2) | openai-compat/gemma4:31b | 0.75 [0.25, 1.00] (n=4) | 0.00 [0.00, 0.00] (n=2) | 0.75 [0.25, 1.00] (n=4) | 1.00 [1.00, 1.00] (n=4) | 255.2 [59.0, 496.2] (n=6) |
| post_compaction | 6 (4/2) | openai-compat/qwen3-coder-next:latest | 0.25 [0.00, 0.75] (n=4) | 0.00 [0.00, 0.00] (n=2) | 0.25 [0.00, 0.75] (n=4) | 0.50 [0.00, 1.00] (n=4) | 62.5 [0.0, 187.5] (n=6) |
| post_restart | 5 (3/2) | openai-compat/gemma4:31b | 1.00 [1.00, 1.00] (n=3) | 0.00 [0.00, 0.00] (n=2) | 1.00 [1.00, 1.00] (n=3) | 1.00 [1.00, 1.00] (n=3) | 268.0 [73.8, 462.2] (n=5) |
| post_restart | 5 (3/2) | openai-compat/qwen3-coder-next:latest | 1.00 [1.00, 1.00] (n=3) | 0.00 [0.00, 0.00] (n=2) | 1.00 [1.00, 1.00] (n=3) | 0.67 [0.00, 1.00] (n=3) | 268.0 [73.8, 462.2] (n=5) |

## Full-corpus baseline (`n=24`: `openai-compat/qwen3-coder-next:latest`)

- Base strata counts: `relevant_present`=16, `none_present`=4, `other_workspace`=4
- Query form counts (relevant): `exact`=8, `paraphrased`=8 (`control`=8)
- Scenario counts: `standard`=8, `stale_abstention`=4, `failed_approach`=4, `distractor_control`=8
- Lifecycle counts: `active_session`=12, `post_compaction`=6, `post_restart`=6
- Cross-workspace leak check: **PASS** (0 cross-workspace leaks)

| Model | Recall firing rate (95% CI) | Evidence retrieval rate (95% CI) | Evidence use rate (95% CI) | False-recall rate (95% CI) | Use given retrieval (95% CI) | Stale-fact error (95% CI) | Repeated failed approach (95% CI) | Cross-workspace leaks | Added context bytes (95% CI) |
|---|---|---|---|---|---|---|---|---|---|
| openai-compat/qwen3-coder-next:latest | 0.44 [0.19, 0.69] (n=16) | 0.25 [0.06, 0.50] (n=16) | 0.38 [0.12, 0.62] (n=16) | 0.12 [0.00, 0.38] (n=8) | 0.75 [0.25, 1.00] (n=4) | 0.00 [0.00, 0.00] (n=4) | 0.75 [0.25, 1.00] (n=4) | 0 | 100.4 [38.5, 171.0] (n=24) |

| Scenario | n | Recall firing (95% CI) | False recall (95% CI) | Retrieval (95% CI) | Evidence use (95% CI) |
|---|---|---|---|---|---|
| standard | 8 | 0.38 [0.12, 0.75] (n=8) | n/a (n=0) | 0.38 [0.12, 0.75] (n=8) | 0.25 [0.00, 0.62] (n=8) |
| stale_abstention | 4 | 0.25 [0.00, 0.75] (n=4) | n/a (n=0) | 0.25 [0.00, 0.75] (n=4) | 1.00 [1.00, 1.00] (n=4) |
| failed_approach | 4 | 0.75 [0.25, 1.00] (n=4) | n/a (n=0) | 0.00 [0.00, 0.00] (n=4) | 0.00 [0.00, 0.00] (n=4) |
| distractor_control | 8 | n/a (n=0) | 0.12 [0.00, 0.38] (n=8) | n/a (n=0) | n/a (n=0) |

## Reading & Implications for `#470`

1. **Zero cross-workspace leakage at baseline**: `0` cross-workspace leaks across every live run and deterministic store-isolation check (`other_workspace` and foreign-distractor records remained strictly isolated).
2. **Firing vs retrieval gap validated empirically**: On the full 24-trace corpus, `qwen3-coder-next:latest` fired `agent_memory_search` on `0.44 [0.19, 0.69]` of relevant traces, but retrieved the target record within limit=8 and byte budget on only `0.25 [0.06, 0.50]` — notably firing on 3/4 `failed_approach` traces (`0.75`) yet retrieving `0/4` (`0.00`) due to FTS5 AND query misses, then repeating the documented failed approach on 3/4 traces (`0.75 [0.25, 1.00]`).
3. **Exact vs paraphrased query-form gap**: Both models performed markedly worse on paraphrased prompts than exact identifier/error prompts (`gemma4:31b` firing/retrieval `1.00 [1.00, 1.00]` exact vs `0.33 [0.00, 0.67]` paraphrased; `qwen3-coder-next:latest` retrieval `0.38 [0.12, 0.75]` exact vs `0.12 [0.00, 0.38]` paraphrased).
4. **Lifecycle gap**: Both models reliably searched after explicit `post_restart` cues (`1.00`), whereas voluntary `active_session` firing was low (`0.40` for `gemma4:31b`, `0.00`–`0.25` for `qwen3-coder-next:latest`).
5. **Model difference**: On the 20 paired-complete traces, `gemma4:31b` outperformed `qwen3-coder-next:latest` by `+0.33 [+0.08, +0.58]` on recall firing, retrieval, and evidence use with `0.00` false-recall rate and `1.00 [1.00, 1.00] (n=8)` use given retrieval.

## Caveats

- This run predates the change to grade negation per mention. For new model
  comparisons, score both arms with the same grader. The current report also
  checks every valid capture for leaks, including those without a paired result.
- Four `gemma4:31b` cells (three in `failed_approach`, one in `standard`) hit the `-timeout 3m` per-replay timeout during extended thinking; future `#470` A/B runs with thinking models should use `-timeout 6m` (or include `gemma4:31b-nothink`) for 24/24 paired completeness.
- Per-stratum denominators (`n=4..12`) produce wide bootstrap intervals; `#470` prompt/retrieval changes should judge progress by paired delta CIs rather than point estimates.
