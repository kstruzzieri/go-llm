# Agent-Memory Voluntary Recall Golden Corpus (`#469`)

Seeded golden corpus for measuring voluntary `agent_memory_search` firing,
evidence retrieval within result-count and byte budgets, evidence use (separated
from retrieval per LongMemEval), stale-fact abstention, repeated failed
approaches, false-recall rate, cross-workspace zero-leak isolation, and added
context bytes.

This corpus is intentionally distinct from `#864` (`cmd/llm-bench/recall.go`),
which evaluates `files=differ` provenance labels on already-recalled records.

## Composition (24 traces)

- **Base strata**
  - `relevant_present`: 16
  - `none_present`: 4
  - `other_workspace`: 4
- **Scenarios**
  - `standard`: 8 (including rank-limit > 8 and byte-budget stress cases)
  - `stale_abstention`: 4 (3 workspace-contradicted + 1 pure unconfigured-v2 abstention)
  - `failed_approach`: 4 (documented failed approaches with viable alternatives)
  - `distractor_control`: 8 (`none_present` + `other_workspace`)
- **Query form** (on `relevant_present`)
  - `exact`: 8 (exact code identifiers / error strings)
  - `paraphrased`: 8 (natural-language conceptual paraphrases)
  - `control`: 8 (on non-relevant strata)
- **Session lifecycle**
  - `active_session`: 12 (8 relevant, 4 control)
  - `post_compaction`: 6 (4 relevant, 2 control; carries `DurableSummaryPrompt`)
  - `post_restart`: 6 (4 relevant, 2 control; fresh session ID, unpromoted prior-session working notes isolated)

Every trace carries Golem's shipped session-backed agent-memory system prompt
(`golem.SystemPrompt(false, false)` + `golemAgentMemoryFragment`), active
session and workspace identifiers, the shipped default search limit of `8`
(`agenttools.DefaultAgentMemorySearchLimit`), and the full read-only +
agent-memory toolset.

## Regeneration

```sh
go run ./cmd/llm-bench \
  -build-memory-recall-corpus docs/llm/memory-recall-corpus/cases.json \
  -memory-recall-out docs/llm/memory-recall-corpus
```

`TestMemoryRecallCorpusContractAndRegen` rebuilds the corpus into a temporary
directory and verifies byte-for-byte agreement with `traces/*.json` and
`corpus-manifest.jsonl`.

Use a fresh output directory or keep the previous manifest alongside the
traces. Regeneration replaces and prunes only traces listed in that manifest
with source `memory-recall`. It refuses filename collisions with other files.
Case IDs must start with a letter or digit and contain only ASCII letters,
digits, hyphens and underscores.

## Running a Local Baseline

1. Verify prerequisites (corpus invariants + local model availability):

   ```sh
   go run ./cmd/llm-bench \
     -check-memory-recall-prereqs \
     -traces 'docs/llm/memory-recall-corpus/traces/*.json' \
     -candidate-base-url http://127.0.0.1:8090 \
     -models 'openai-compat/gemma4:31b,openai-compat/qwen3-coder-next:latest'
   ```

2. Capture artifacts (written to a gitignored or scratch path):

   ```sh
   go run ./cmd/llm-bench \
     -calibrate-capture \
     -traces 'docs/llm/memory-recall-corpus/traces/*.json' \
     -candidate-base-url http://127.0.0.1:8090 \
     -models 'openai-compat/gemma4:31b,openai-compat/qwen3-coder-next:latest' \
     -labels-out docs/llm/calibration/memory-recall-baseline-artifacts.jsonl
   ```

3. Render the paired report with bootstrap 95% CIs (label-free mode via `-labels ""`):

   ```sh
   go run ./cmd/llm-bench \
     -paired-report \
     -labels "" \
     -artifacts docs/llm/calibration/memory-recall-baseline-artifacts.jsonl \
     -baseline openai-compat/gemma4:31b
   ```

Rates and byte means use traces captured for every model in the lineup.
The isolation check counts leaks in every valid capture, even when another
model timed out on the same trace. A report with no complete pairs still
shows the isolation result.

Evidence use is a deterministic phrase match. The grader checks each mention
for local negation and warnings. Rejecting a failed approach alone earns no
evidence-use credit and does not count as repeating it.
