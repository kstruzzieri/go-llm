# Current Lineup + Customization

> **Update (2026-06): llama.cpp is now the primary local backend.** The
> "all-Ollama, second-backend-deferred" stance below was the April 2026
> decision and is kept as a historical record. The current direction runs the
> lineup through `llama-server` (OpenAI-compatible API) via the `openai-compat`
> provider format, with Ollama as a supported alternative. The reference
> *models* are unchanged; only the serving backend changed. See
> [Local model backends](../backends.md#local-model-backends) for how to
> configure providers.

## Reference lineup (shipped in `models.json`)

Quality-ranked on chat/code Q&A by the accepted **plain-chat/manual
baseline** [2026-06-07](benchmarks/2026-06-07-balanced-lineup-manual-baseline.md)
(see [harness-results.md](harness-results.md) for the accepted-run index).
That run validates the *lineup ranking on plain chat/code Q&A* only —
**tool-use and agent roles are not yet harness-validated**, and it does
not by itself justify a role change. Originally adopted from the (now
historical) [April 2026 analysis](analysis.md). This is **Setup 1 —
Balanced Daily Driver** from [setups.md](setups.md): drop-in upgrades,
all-Ollama, full co-residency, zero architectural change to `go-llm`.

| Role | Model | Source |
|---|---|---|
| `coding` | `qwen3-coder-next:latest` | Ollama |
| `agent` | `gemma4:31b` | Ollama |
| `general` | `gemma4:31b` | Ollama |
| `analysis` | `gemma4:31b` | Ollama |
| `fast` | `qwen3.6:35b-a3b` | Ollama |
| `lightweight` | `qwen3:8b` | Ollama |
| `embedding` | `qwen3-embedding:8b` | Ollama |

These specific IDs are **the reference lineup**, not a contract. `go-llm`
has no hard-coded model list: the router, registry, and every consumer
read from `models.json`.

The latest frontier probe,
[2026-06-10 Round-2 frontier challenge](benchmarks/2026-06-10-round-2-frontier-challenge.md),
was **inconclusive**: GLM-5.1 saturated the challenge partition at 1.00, so the
corpus failed the de-saturation validity gate and did not justify a
second-backend investment. The current lineup remains unchanged pending a
harder Round-3 corpus.

### How to verify

To rerun the accepted workflow against the same local evidence, use the
exact `llm-bench` commands in the artifact linked from
[harness-results.md](harness-results.md) (manual-label quality + paired
statistics + a separate latency replay over the listed retained trace
IDs). The accepted traces, labels, and artifacts are gitignored local
files; for a new run, capture your own corpus via
`llm-bench -capture -mcp-stdio-command "..."`, then label and run the
manual-report path. The accepted run is a plain-chat baseline — a
tool-use or agent ranking requires a tool-bearing corpus. The Round-2
frontier challenge was useful as a diagnostic but was not accepted because
its challenge partition was too easy for the frontier candidate.

## Customizing the lineup

### The short story

Edit `models.json`. Restart. Done.

`go-llm` loads models at boot from a single config file and profiles each
one on first use. There is no roster file to edit in Go, no build-time
list to regenerate, and no capability list to keep in sync by hand —
capabilities are discovered at runtime via the provider's model-info
endpoint and cached in the fingerprint store (SQLite).

### What a model entry looks like

```json
{
  "models": {
    "coding": {
      "name": "llama-4-scout:q5_k_m",
      "provider": "ollama",
      "type": "dense",
      "context_window": 131072,
      "fallbacks": ["fast", "lightweight"]
    }
  }
}
```

| Field | Required | Notes |
|---|---|---|
| `name` | yes | Whatever the provider uses to load the model |
| `provider` | no | Defaults to `"ollama"`; any key from the `providers` map |
| `type` | yes | `"dense"`, `"moe"`, or `"embedding"` (validates fallback compatibility) |
| `context_window` | no | Observed/overridden at runtime by fingerprint if wrong |
| `quality_ctx_ceiling` | no | Trained-context ceiling for quality-sensitive use cases (`chat`, `reasoning`, `code-review`, `planning`, `analysis`); cuts the budget only when below the served `context_window` (or when the window is unknown). `0` or omitted means unset; a positive value overrides the catalog; negative values are rejected. Two roles on one provider/model with different nonzero values conflict. Set equal to `context_window` to opt out |
| `dimensions` | no | For embedding models |
| `capabilities` | no | Explicit capability list; **replaces** the type-derived default. See below. |
| `fallbacks` | no | Role names to degrade to when the primary is unavailable |
| `description`, `parameters` | no | Human-readable only |

### The `capabilities` field

`capabilities` is an optional explicit override of the capabilities `go-llm`
derives from `type`. Its semantics are deliberately strict:

- **Explicit list REPLACES, in both directions.** When you set `capabilities`,
  the listed tokens become the model's capabilities outright — the derived set
  is discarded, not merged. This cuts both ways: omitting a token *denies* that
  capability. A model declared `["chat", "stream"]` is treated as **not**
  tool-capable even if the model can call tools, because the explicit list left
  `tool_call` out. Use this to carve a model down for a backend that lacks an
  endpoint (e.g. an OpenAI-compat server with no `/v1/completions`), and to
  pin tool support on (or off) without waiting for a probe.
- **Only canonical single-bit names.** The accepted vocabulary is the canonical
  set (`chat`, `generate`, `stream`, `embed`, `tool_call`, `thinking`,
  `insert`). Catalog
  aliases that expand to several bits (`completion`, `tools`) are rejected here,
  so an explicit list never surprises you with hidden expansion.
- **Derived caps are a floor, not an override.** When you *omit* `capabilities`
  on an undeclared OpenAI-compat model, the type-derived set is applied as a
  **floor** (OR-merged at lowest precedence). A floor can only add routability;
  it never erases catalog, fingerprint, or runtime capabilities. So a catalog
  entry that adds `tool_call` survives — the floor won't strip it. (This is the
  fix for the issue where a derived REPLACE override silently erased catalog
  tools.)
- **Cross-role consistency.** The same provider/model can back more than one
  role. If two roles declare an *explicit* `capabilities` list for the same
  provider/model key, the lists must agree; a conflict is a hard load error —
  startup error for programmatic configs —
  (`conflicting capability overrides for <provider>/<model>`). Floors (omitted
  lists) never conflict — they union.

### Adding a new provider

`providers` is config-driven. `api_format` selects the backend client and
accepts exactly two values: `openai-compat` (llama.cpp / vLLM / LM Studio /
any OpenAI `/v1` server) and `ollama` (the default when omitted). `base_url`
is the **server root — without `/v1`** for `openai-compat`; go-llm appends the
per-endpoint paths internally.

```json
{
  "providers": {
    "llamacpp":  { "base_url": "http://127.0.0.1:8090", "timeout": "5m", "api_format": "openai-compat" },
    "lm-studio": { "base_url": "http://localhost:1234",  "timeout": "5m", "api_format": "openai-compat" },
    "ollama":    { "base_url": "http://localhost:11434", "timeout": "5m" }
  }
}
```

Then any model's `provider` field references the key. The `openai-compat`
client (`provider/openaicompat`) is implemented and is how llama.cpp and the
Setup 2 / Setup 3 paths from [setups.md](setups.md) run today; set the
provider's `api_key` field only if the server requires a Bearer token.

### Capability detection

The first time a model is used, `fingerprint/` queries the provider for
model metadata and records:

- **Kind** — completion, embedding, tool-call, thinking-mode support
- **Latency** — first-token and inter-token latency
- **Throughput** — tokens per second under load
- **Resources** — peak memory, cold-start time

The catalog (`provider/catalog.json`) matches model **families** (e.g.
`qwen3`, `gemma4`, `codellama`, `deepseek`) by name prefix and supplies
FIM-policy, thinking-mode, and capability defaults. If a model's family isn't
in the catalog, the system falls back to runtime-detected capabilities and a
neutral default policy — it still works; it just won't get family-specific
tuning until you add a catalog entry.

#### Tool-capable bundled families

The catalog records which families support tool / function calling. This is the
static ground truth the router trusts before any probe runs:

| Family | Tool calls | Notes |
|---|---|---|
| `qwen2.5`, `qwen3`, `qwen3.5`, `qwen3.6`, `qwen3-coder-next` | yes | Native function calling |
| `llama3`, `llama3.1`, `llama3.2`, `llama3.3` | yes | Native function calling |
| `gemma3`, `gemma4` | yes | Function calling (Gemma 3+) |
| `phi3`, `phi4` | yes | |
| `mistral`, `mixtral` | yes | |
| `deepseek-coder-v2` | yes | |
| `deepseek-r1` | no | Reasoning model; no function-calling surface |
| `gemma2` | no | No native tool support |
| `codellama` | no | Base code-completion model |
| `starcoder`, `starcoder2` | no | Code-completion, no tool interface |
| `nomic-embed-text`, `mxbai-embed-large` | no | Embedding only |

A family absent from the catalog gets no tool claim until a probe (below) or an
explicit `capabilities` entry supplies one.

### Tool-capability probe

Catalog and explicit `capabilities` cover the bundled lineup. For a model the
router has **no** tool-call answer for (undeclared, unknown to the catalog,
and with nothing in the capability store), Golem checks tool support rather
than guessing.

- **When it runs.** At agent startup the router bounded-eagerly checks the
  models it is about to route (only until the first capable chain entry); at
  route time it checks a model it is about to use; and `/model set` checks the
  chosen model. Models with an explicit, catalog or stored answer are not
  checked.
- **What it sends (OpenAI-compat).** The streamed `chat-stream-tools` check: a
  minimal `get_time` tool in up to two streamed chat-completions requests, each
  requesting up to 2,048 output tokens. Attempt 1 sets
  `tool_choice: "required"`; only if the server rejects that (400/422) does
  attempt 2 retry without `tool_choice`. A reply that completes proves chat and
  stream, and a valid `get_time` call is a tool_call **yes**. A reply without a
  usable call, or two rejected requests, is an **inconclusive** attempt, never
  a no. HTTP 401, 403, 404 and 429 start a credential-specific cooldown
  (below). A server or transport failure after a request was sent saves a
  short `check_failed` attempt.
- **Ollama is passive.** An Ollama model is read from `/api/show` metadata: one
  request, no `get_time` request, and none of the allowance below. Its
  capabilities array answers yes or no; without one the result is
  inconclusive.
- **Allowance.** All automatic checks in one Golem invocation, startup
  included, share two requests the check sends, which buys one model's check.
  A model the allowance cannot fund stays unknown, never a no, and Golem says
  so on stderr; the next run has a fresh allowance. Each `chat-stream-tools`
  check prints its progress on stderr before its first request and when it
  ends.
- **Where answers live.** Answers are appended to the evidence log in
  `$XDG_DATA_HOME/golem/fingerprints.db` (else
  `~/.local/share/golem/fingerprints.db`), keyed by endpoint and model (and an
  Ollama model's content digest), so a model with a current answer is not
  checked again. A matching inconclusive attempt suppresses automatic checks
  of that model for 24 hours. An automatic check that sent a request and then
  failed with a server error (5xx), its own timeout, or a broken or oversized
  reply records a `check_failed` attempt that suppresses automatic checks of
  that model for 5 minutes, so the next start moves on to the next chain
  entry; a model with no later chain entry stays inconclusive until the 5
  minutes pass, and `golem models -probe-all` checks it now. Answers in the
  old `capability_probes` table no longer count.
- **Credential-specific retries.** If a sent automatic check returns HTTP
  401, 403, 404 or 429, Golem stores a five-minute retry marker separately
  from capability answers and access records. It skips automatic checks for
  that credential, endpoint and model during the cooldown, leaving the
  allowance available for a fallback on the next start. Other credentials
  and explicit checks (`-probe-all` and `-reprobe`) are unaffected.
  Cancelled and unsent checks leave no marker.
- **Disabling.** Pass `-no-cap-probe` to Golem to turn automatic checks off;
  routing then also ignores stored answers, while catalog and explicit
  `capabilities` still apply.

Inspect and refresh answers with the `golem models` subcommand:

```bash
golem models              # list models, capabilities, and tool-call provenance
golem models -probe-all   # check every agent-chain entry without a fresh yes or no answer
golem models -reprobe     # check them again, fresh answers included; deletes nothing
```

`-probe-all` and `-reprobe` print their plan on stderr (each model, its method,
its usual and maximum requests, the output tokens each requests, its timeout and
response limit), then check exactly that, print each result on stderr, and
delete nothing. They spend none of the automatic allowance.

Provenance in the listing tells you *why* a model has (or lacks) tool support:
`explicit` (config), `catalog`, `probe` (with a tested-at timestamp),
`runtime`, or `unknown`.

An entry its provider does not list is marked `not listed by <provider>`,
with the roles that name it. An entry whose lookup failed shows
`lookup failed:` and the request, the endpoint and the failure (or a fixed
sentence when the failure cannot be classified), never the server's text:

```text
"llamacpp/gemma4:31b"	caps=chat|generate|stream|tool_call	tool_call=yes (explicit) (declared by model entry "agent")
"llamacpp/qwen3-coder"	not listed by llamacpp (role "coder")
"spare/qwen3.6:35b"	lookup failed: model list (GET /v1/models) at http://127.0.0.1:8082: HTTP 500 Internal Server Error
```

### Router weight profiles

`provider/router_score.go` ships default profiles for `fim`, `chat`,
`embedding`, `reasoning`, `code-review`, `agent`, and `tool-use`
(`agent` and `tool-use` are aliased to the same values). The profiles
weigh generic traits — speed, quality, feedback — not specific models,
so they apply unchanged to any lineup. If your own models have unusual
speed/quality tradeoffs (e.g., a reasoner that's slow but very high
quality), retune by constructing the router with
`provider.WithWeightOverrides(map[string]*WeightProfile{...})`.

### OpenAI-compat aliases

If you expose the optional `compat/` package's OpenAI-compatible HTTP
façade, `compat.RecommendedAliases()` provides a conservative preset for
tools that hardcode OpenAI model names (`gpt-4`, `gpt-4o`,
`text-embedding-3-large`, etc.). The server default is an empty alias
map; install aliases explicitly with `compat.WithAliases()`.

For a custom lineup, start from the recommended preset and override the
entries that should point somewhere else:

```go
aliases := compat.RecommendedAliases()
aliases["gpt-4"] = "ollama/llama-4-scout:q5_k_m"
aliases["text-embedding-3-large"] = "ollama/nomic-embed-code"

srv := compat.New(router, registry, providers,
    compat.WithAliases(aliases),
)
```

**These aliases reference specific go-llm model IDs and will move as the
reference lineup evolves.** Treat the alias map as a view over
`models.json`, not as a second source of truth.

## Unvalidated claims to verify on deploy

The `context_window` values in `models.json` (256000 for `gemma4:31b` /
`qwen3.6:35b-a3b`, 262144 for `qwen3-coder-next:latest`) are the
published model maxima and have **not** been validated at build time —
the library does not boot Ollama in unit tests. First use on a given
machine, the `fingerprint/` package will observe the real context
window the provider reports and cache it. If a published figure is wrong,
prompt-overflow bugs will surface at runtime, not at install.

Mitigation: after pulling, run `ollama show <model>` (or the equivalent
for your provider) once and compare the `num_ctx` figure with
`models.json`. If they disagree, update `models.json` rather than
trusting the source.

The catalog keeps both `qwen3-coder-next:latest` and `qwen3-coder-next:80b`
variants with identical specs. `latest` tracks Ollama's floating tag and
is what `models.json` references; `80b` is retained so a consumer that
pins explicitly still gets curated scoring data. `TestQwen3CoderNextVariantsInSync`
enforces they stay identical.

## Alternate paths — GLM-5.1 and MiniMax experiments

Setup 2 (GLM-5.1 in LM Studio) and Setup 3 (MiniMax M2.7) from
[setups.md](setups.md) remain candidate upgrades. They're deferred,
not rejected. The Round-2 GLM-5.1 probe was inconclusive because the
challenge corpus saturated at the top model; the next GLM/MiniMax attempt
needs a harder corpus before latency or provider-integration work can change
the decision. The benchmark harness
([benchmark-plan.md](benchmark-plan.md)) is the decision gate: if a
frontier non-Ollama model demonstrates, on an accepted harness run
(acceptance criteria in
[harness-results.md](harness-results.md#acceptance-gate)), a median
`AnswerQuality` improvement of **≥0.05** with no latency regression beyond
**1.5× p90**, that's the evidence to invest in the second-backend
abstraction. Until that evidence exists, Setup 1 wins on integration cost.

## Files consulted when changing the lineup

- `models.json` — role assignments (the only required edit for most
  changes)
- `provider/catalog.json` — family metadata (add a family entry if your
  model belongs to a new family not already listed)
- `docs/GETTING_STARTED.md` — "Pull Required Models" section, if you
  ship a consumer-facing install guide
- `docs/llm/` — this directory, if the change is significant enough to
  warrant narrative updates

No code changes are required in `config/`, `provider/`, `ollama/`,
`rag/`, `completion/`, `analysis/`, `mcp/`, `conversation/`,
`feedback/`, `fingerprint/`, `prefetch/`, or `compat/` to add or swap
models. The `provider.Router` signature is stable; new models get picked
up automatically via `config.Load` and the catalog.
