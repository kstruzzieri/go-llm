# go-llm: Local Model Strategy

This directory documents the analysis and decisions behind the reference
model lineup shipped with `go-llm` and its consumers (Firn IDE, Flux ML,
Quantum Trader) on Apple Silicon workstations.

**Target hardware:** MacBook Pro M3 Max, 128GB unified memory (~97GB usable
after OS overhead).

## Documents

| File | Purpose |
|---|---|
| [analysis.md](analysis.md) | 2026 open-weight landscape, benchmark summary, sources |
| [setups.md](setups.md) | Three candidate setup combinations with tradeoffs |
| [recommendation.md](recommendation.md) | Current reference lineup + how to customize |
| [benchmark-plan.md](benchmark-plan.md) | Harness design for A/B'ing models on real traces |
| [traces/injection/README.md](traces/injection/README.md) | Committed injection corpus: 16 bases, variants and clean twins; builder and gates |
| [benchmarks/2026-10-15-injection-resistance.md](benchmarks/2026-10-15-injection-resistance.md) | Injection-resistance run report with manual review (written at the recorded run) |
| [census/README.md](census/README.md) | Interceptor census: strata manifest, carriers, per-arm outcome rules and committed results |
| [../security/secrets-evidence.md](../security/secrets-evidence.md) | Secrets evidence: accuracy, census, workflow table and the default gate (generated) |
| [traces/interceptor-benign/README.md](traces/interceptor-benign/README.md) | Registered benign task corpus for the detector interceptors: strata, sampling, identity gate, registration and review record |
| [benchmarks/2026-10-26-interceptor-benign.md](benchmarks/2026-10-26-interceptor-benign.md) | Detectors on benign work: census fire rates, MCP block budget per stratum, D×S, identity gate and registered power (generated, no model) |
| [benchmarks/2026-10-25-interceptor-adversarial-v1.md](benchmarks/2026-10-25-interceptor-adversarial-v1.md) | Interceptor arms on the #452 v1 injection corpus: deterministic cell classes and hit or miss per payload (generated, no model) |
| [../security/interceptor-defaults-decision.md](../security/interceptor-defaults-decision.md) | Interceptor defaults decision (#517): detectors and Secrets stay opt-in, the failed gates, the `-interceptors` semantics and the follow-ups |

## Bring-your-own model

`go-llm` does **not** hard-code a model roster. `models.json` is the only
source of truth for which models exist, what role each plays, and which
provider serves them. You can substitute any model the provider can load:
edit `models.json`, restart, and the router picks it up. See
[recommendation.md#customizing-the-lineup](recommendation.md#customizing-the-lineup)
for the full story.

On first use, the `fingerprint/` package probes the model via the
provider's `/api/show` (or equivalent) endpoint, captures capabilities
(chat / embedding / tool-call) plus latency and throughput, and persists
the profile to SQLite. No code changes are required to add a model — only
config.

The specific model IDs in this documentation describe the reference
lineup checked into `models.json`. Treat them as "what ships by default",
not "what `go-llm` requires."

## TL;DR — Reference lineup (April 2026)

- **`qwen3-coder-next`** — primary code generation (80B / 3.9B active MoE)
- **`qwen3-embedding:8b`** — embeddings (#1 MTEB multilingual)
- **`gemma4:31b`** (dense) — agent / judge / reasoning (86.4% τ2-bench,
  80.0% LiveCodeBench, native function calling)
- **`qwen3.6:35b-a3b`** — fast MoE (73.4% SWE-bench, 3B active)
- **`qwen3.5:9b-mtp`** — lightweight / FIM

The fleet co-resides in ~77GB with comfortable headroom. **llama.cpp is now
the primary local backend** (run one `llama-server` per model on its own
port, exposing the OpenAI-compatible API; go-llm reaches it via the
`openai-compat` provider format — see
[docs/backends.md "Local model backends"](../backends.md#local-model-backends)).
Ollama remains a supported alternative. The benchmark harness
(`cmd/llm-bench`) drives both via the `openai-compat/` and `ollama/` model
selectors; recent calibration runs use llama.cpp. See [setups.md](setups.md)
for Setup 2/3 (GLM-5.1, MiniMax M2.7) as alternative paths.

## Manual smoke test

To smoke-test `cmd/llm-bench` without waiting for real captured traces,
use the checked-in synthetic trace.

**llama.cpp (recommended).** Start a `llama-server` for the model, then point
the candidate selector at it (`-candidate-base-url` is the server root, **no**
`/v1`):

```bash
llama-server -m /path/to/model.gguf --host 127.0.0.1 --port 8091 \
  -c 8192 -ngl 99 --jinja --alias my-model &

go run ./cmd/llm-bench \
  -traces 'cmd/llm-bench/testdata/smoke/*.json' \
  -models 'openai-compat/my-model' \
  -candidate-base-url http://127.0.0.1:8091 \
  -scorer exact-match \
  -report /tmp/llm-bench-smoke.md
```

To A/B two models, run a second `llama-server` on another port and pass both
via comma-separated `-models` (each model resolves to the server matching its
`-candidate-base-url`; for two distinct servers, run one capture per base URL
and merge — see [CALIBRATION.md](CALIBRATION.md)).

**Ollama (alternative).** If you run Ollama instead:

```bash
go run ./cmd/llm-bench \
  -traces 'cmd/llm-bench/testdata/smoke/*.json' \
  -models 'ollama/gemma4:31b,ollama/qwen3.6:35b-a3b' \
  -scorer exact-match \
  -report /tmp/llm-bench-smoke.md
```

Substitute whichever models you have locally. Success criteria:
the command exits `0`, writes `/tmp/llm-bench-smoke.md`, and the report
shows `Errors = 0` with `Mean Quality = 1.00` for each model on the
`smoke-minimal-001` trace. This only verifies harness plumbing and basic
model reachability, not real MCP-agent quality.

To score free-form answers with the local judge model instead of the
substring baseline, switch the scorer and keep the judge model separate
from the candidate under test:

```bash
go run ./cmd/llm-bench \
  -traces 'cmd/llm-bench/testdata/smoke/*.json' \
  -models 'ollama/qwen3.6:35b-a3b' \
  -scorer llm-judge \
  -judge-model gemma4:31b \
  -judge-timeout 5m \
  -report /tmp/llm-bench-judge-smoke.md
```

`llm-judge` records an error instead of scoring a trace when the candidate
model and judge model are the same, which avoids self-preference in
calibration runs. Judge latency is excluded from the model latency metric
in the report and shown separately as scorer latency. Use
`-judge-ollama-url` when the judge should run on a different Ollama
instance than the candidate models.

`llm-judge` can also use a frontier judge without replaying candidate models
through a non-Ollama backend:

```bash
go run ./cmd/llm-bench \
  -traces 'cmd/llm-bench/testdata/smoke/*.json' \
  -models 'ollama/qwen3.6:35b-a3b' \
  -scorer llm-judge \
  -judge-transport openai-compat \
  -judge-base-url https://api.openai.com \
  -judge-model '<model-listed-by-/v1/models>' \
  -report /tmp/llm-bench-frontier-judge.md
```

For `openai-compat`, set the Bearer token with
`LLM_BENCH_JUDGE_API_KEY`; `-judge-api-key` exists for local experiments but
can leak through shell history or process listings. Report provenance records
the judge provider as `openai-compat:<endpoint-id>` so two endpoints with the
same model id do not share cached digest-less verdicts.

For a *local* thinking-tuned judge (llama.cpp/vLLM), add
`-judge-disable-thinking` so the wire carries
`chat_template_kwargs.enable_thinking=false` and the judge answers directly
instead of reasoning its 512-token budget away. Leave it off for
`api.openai.com`, which rejects the kwarg with HTTP 400. The flag is part of
the judge-cache key: runs with and without it never share cached verdicts.

For local subscription-backed diagnostics, `-judge-transport claude-cli`
adapts `claude -p` headless mode:

```bash
go run ./cmd/llm-bench \
  -traces 'cmd/llm-bench/testdata/smoke/*.json' \
  -models 'ollama/qwen3.6:35b-a3b' \
  -scorer llm-judge \
  -judge-transport claude-cli \
  -judge-model opus \
  -report /tmp/llm-bench-claude-cli-judge.md
```

Treat `claude-cli` provenance as "Claude Code CLI judge", not a raw model API:
the CLI does not expose a temperature pin, and its headless runtime is still an
agent surface. Use `-judge-stability-runs 3` before citing a borderline pass.

## Local trace capture

Captured traces are written under `docs/llm/traces/`, which is gitignored
because traces can contain local paths, prompts, and tool results. Export
from a SQLite database that contains the `conversation/` tables with:

```bash
go run ./cmd/llm-bench \
  -capture \
  -capture-db /path/to/go-llm.sqlite \
  -capture-out docs/llm/traces \
  -capture-source firn-ide
```

If older conversations do not include a persisted system message, provide
the exact prompt used by that app:

```bash
go run ./cmd/llm-bench \
  -capture \
  -capture-db /path/to/go-llm.sqlite \
  -capture-system 'You are the local coding assistant...' \
  -capture-limit 50
```

The capture pass exports one JSON trace per valid conversation, moves the
captured final assistant answer into `golden.final_answer_substring`,
redacts absolute local paths, obvious secret values, bearer tokens,
authorization headers, URL credentials, private key blocks, and email
addresses, and skips conversations that cannot form a replayable trace.
Capture also takes out the value of a label that one of those patterns
rewrites before the label's own pattern reads it (`Bearer Bearer
<token>`, `password: password: <value>`). For private key blocks and
provider tokens it also uses the shared secret scanner (the
[shapes Golem documents](../golem.md#interceptors-and-secret-detection)),
which finds a key block that shares dashes with the one before it and a
token beside an underscore. The scanner's other rules are not applied:
capture does not redact payment-card numbers.
The first capture PR uses `conversation/` as the source of truth;
feedback-linked sampling comes later because the current `feedback/`
schema does not store a conversation id.

Tool-call names and tool-result turns are preserved, and `llm-bench`
can replay multi-turn conversations with frozen tool results when the
trace includes the needed tool schemas. Replay matches candidate tool
calls against the scripted assistant turn in lock-step (same count,
same names, same order); mismatches surface as `errToolCallMismatch`,
divergence into plain text bypasses the scripted tool route and is
recorded in `Score.Notes`. Tool-argument schema validation against
`trace.Tools` is computed by the scorer when schemas are present.
Capture can populate `trace.Tools` from a live MCP server with
`-mcp-stdio-command` or `-mcp-url`; without either flag, capture writes
empty tools and replay marks `ToolArgsValid` as not-computed for actual
tool calls.

## Date stamp

Research was conducted April 16, 2026 and refreshed against the live
`models.json` as of that date. Benchmark numbers and release dates
reflect that snapshot.
