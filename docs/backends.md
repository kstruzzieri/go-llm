# Model backends

Full reference for configuring where go-llm sends requests: local llama.cpp
(via llama-swap or pinned `llama-server` processes), Ollama, and hosted
OpenAI-compatible APIs with your own key. The [README](../README.md#local-model-backends)
carries the summary; [Getting Started](GETTING_STARTED.md) is the first-run walkthrough.

## Local model backends

go-llm selects a backend per provider in `models.json` via the `api_format` field: `openai-compat` (llama.cpp, vLLM, LM Studio, any OpenAI `/v1` server) or `ollama` (native Ollama REST, the default when omitted). **llama.cpp is the recommended primary backend** for best local performance. The shipped `models.json` points the reference lineup at a single `openai-compat` provider; an `ollama` provider is kept as the supported alternative.

### llama.cpp via llama-swap (recommended)

A single `llama-server` process pins one model in memory, so running the whole lineup that way means one process (and one slice of VRAM) per model. [llama-swap](https://github.com/mostlygeek/llama-swap) is a tiny OpenAI-compatible proxy that fronts all of them on **one** port and starts/stops the right `llama-server` on demand from the requested model name — the same load-on-demand ergonomics as Ollama, with llama.cpp's performance and per-model flag control.

`llama-swap` config (`llama-swap.yaml`) — one entry per model:

```yaml
models:
  "gemma4:31b":
    cmd: llama-server -m /models/gemma4-31b.gguf --port ${PORT} -c 8192 -ngl 99 --jinja
  "qwen3.6:35b-a3b":
    cmd: llama-server -m /models/qwen3.6-35b-a3b.gguf --port ${PORT} -c 8192 -ngl 99 --jinja
  "qwen3-coder-next:latest":
    cmd: llama-server -m /models/qwen3-coder-next.gguf --port ${PORT} -c 8192 -ngl 99 --jinja
  "qwen3.5:9b-mtp":
    cmd: llama-server -m /models/qwen3.5-9b-mtp.gguf --port ${PORT} -c 8192 -ngl 99 --jinja
  "qwen3-embedding:8b":
    cmd: llama-server -m /models/qwen3-embedding-8b.gguf --port ${PORT} -c 8192 -ngl 99 --embeddings
```

Run `llama-swap --config llama-swap.yaml --listen 127.0.0.1:8080`, then point a single `openai-compat` provider at it (`base_url` is the server root — **no** `/v1` suffix; go-llm appends it). This is the shipped `models.json` shape:

```json
{
  "providers": {
    "llamacpp": { "base_url": "http://127.0.0.1:8080", "timeout": "5m", "api_format": "openai-compat", "slot_discovery": true },
    "ollama":   { "base_url": "http://localhost:11434", "timeout": "5m" }
  },
  "models": {
    "general":   { "name": "gemma4:31b", "provider": "llamacpp", "type": "dense" },
    "embedding": { "name": "qwen3-embedding:8b", "provider": "llamacpp", "type": "embedding" }
  }
}
```

The model `name` must match the `llama-swap` model key. Set the provider's `api_key` field only if the proxy requires a Bearer token. Models on a backend that lacks `/v1/completions` can carve their capability set down (e.g. `"capabilities": ["chat", "stream"]`).

`"slot_discovery": true` makes go-llm read the server's `/props` `total_slots` so future slot-aware admission can size concurrency to the backend. It is a per-provider opt-in (the library default is off) and belongs only on `openai-compat` providers backed by llama.cpp's `llama-server` or llama-swap — the shipped `models.json` enables it on the `llamacpp` provider because that config targets llama-swap. Leave it off for backends without `/props` (vLLM, LM Studio): an enabled backend that cannot answer `/props` is treated as having a single slot.

**Runtime observation.** `golem ops` shows what these backends report about each configured model, on loopback providers whose `base_url` has no path only. It identifies an `openai-compat` provider with `GET /api/version`; for llama-swap v235 it then reads `/api/version`, `/running`, `/api/metrics` and `/v1/models` on every poll, and for an Ollama provider `/api/ps`, plus `/api/version` after a `/api/ps` timeout to tell a stalled `/api/ps` from a stopped server. It never calls a route that loads or unloads a model. Other llama-swap versions, `llama-server` without llama-swap, vLLM and LM Studio read unsupported or unrecognized for now. See [golem ops](golem.md#golem-ops).

### llama.cpp without a proxy (pinned servers)

You can skip the proxy and run `llama-server` per model on its own port — useful when you want specific models hot at all times or per-model flags a proxy would complicate:

```bash
llama-server -m /path/to/model.gguf --host 127.0.0.1 --port 8091 \
  -c 8192 -ngl 99 --jinja --alias my-model
```

Then declare one `openai-compat` provider per port and point each model at its provider. The Router's circuit breakers and fallback chains route around any server that isn't running.

### Ollama (supported alternative)

```json
{ "providers": { "ollama": { "base_url": "http://localhost:11434", "timeout": "5m" } } }
```

`api_format` defaults to `ollama` when omitted, so pre-existing configs load unchanged. The low-level `ollama.NewClient()` API (used in the README's [library quick start](../README.md#use-as-a-go-library)) talks to Ollama directly; to target a llama.cpp backend, configure an `openai-compat` provider as above and route through `provider.Router`.

## Use a hosted API (bring your own key)

No local GPU? Point go-llm at any hosted **OpenAI-compatible** endpoint with the
`openai-compat` provider and your own API key. `base_url` is the server **root** —
do **not** include `/v1`; go-llm appends it.

Keep the secret out of the file: set `api_key` to a `${ENV_VAR}` reference and
export the variable, or leave `api_key` empty/omitted and store the key in your
OS credential store (macOS Keychain, Windows Credential Manager, or Linux Secret
Service). go-llm expands `${ENV_VAR}` references when the config loads and fails
fast if a referenced variable is unset or empty. For empty/absent `api_key`,
Golem and `go-llm-mcp` look up the Firn v1 endpoint-bound item after URL
overrides:

- **Service:** `io.github.kstruzzieri.go-llm.provider-api-key.v1`
- **Account:** `<slug>-<digest>`, where `digest` is the lowercase hex SHA-256 of
  `<providerName>\x00<canonicalEndpoint>` (`provider.NewDestination(name, baseURL).BaseURL()`),
  and `slug` is the lowercase ASCII label derived from the provider name (capped
  at 24 bytes, defaulting to `provider`). Because the canonical endpoint is
  included in the digest and lookup runs **after** URL overrides (`-base-url`,
  `-ollama-url`), a key stored for one endpoint is never sent to another, and
  keys stored by Firn IDE work in Golem with zero migration.
- **Precedence:** an authored non-empty `api_key` (literal or `${ENV_VAR}`,
  checked verbatim without trimming) always wins and never consults the store.
- **Empty or missing items:** an absent or empty stored secret leaves the
  provider keyless. Unavailable or locked stores are non-fatal and never leak
  secret bytes in diagnostics.
- **What the store protects:** the key stays out of `models.json`, your shell
  profile and anything that copies those files. It is not a boundary between
  programs running as you. On macOS the item is written and read through
  `/usr/bin/security`, so while your login keychain is unlocked any program you
  run can read it without a prompt, including a command Golem runs on the host.

### Store a provider key with Golem

For a provider named `hosted`, check its configured `base_url` and leave
`api_key` empty or omitted. Use a trusted file path.

```sh
golem credentials account -config /path/to/models.json hosted
golem credentials set -config /path/to/models.json hosted
```

`account` prints just the Firn account name without reading the store.
`set` creates or replaces the key for the configured endpoint. It reads
one key from standard input, hiding terminal input. A password manager can
pipe a single line directly to the command. Keep keys out of command arguments.
Neither command contacts the provider, applies runtime URL overrides, changes
the file or accepts a config auto-discovered in the working directory.
`set` refuses to shadow a configured literal or environment reference.

On Linux, automatic reads never request a Secret Service unlock. Unlock
the keyring yourself before starting the command if you want it to use a
stored key. An explicit write can prompt. On a headless machine without
a store, set `GO_LLM_NO_CREDENTIAL_STORE=1` for Golem or `go-llm-mcp` to
skip lookups and their warnings. This also disables `credentials set`.
Library callers choose their store independently.

Literal keys and environment references still work. Golem warns on stderr
when a provider's `api_key` contains plain text. It names the provider and
leaves out the value.

**Working-directory configs cannot use `${ENV_VAR}` keys or the OS credential store.** A `models.json`
found only because it sits in the current directory is refused with error code
`key_reference_refused` as soon as any `api_key` holds a `${...}` reference,
before any environment variable is read, and never consults the OS credential
store even when a provider's `api_key` is empty (preventing a cloned repository
from pointing at a real hosted endpoint and spending paid quota). Name the file
yourself to use its references or stored credentials: `golem -config ./models.json`
(or `go-llm-mcp -config ./models.json`),
or set `GO_LLM_CONFIG` for one run: `GO_LLM_CONFIG=./models.json golem ...`.
Do not export a relative `GO_LLM_CONFIG`: it would trust the `models.json` in
every directory you run from. Saving the config to another
path or as a profile also lifts the refusal; saving it back to its own path
keeps it. Literal keys, the user config (including when you run from inside
its directory), `GO_LLM_CONFIG` and explicit paths are unchanged.

Key expansion checks every declared provider, including providers the current
run will not use. An unset or empty reference fails the **entire config load**
for any consumer loading that file. To keep local use independent of hosted
credentials, keep separate local and hosted config files and select one with
`-config /path/to/models.json` or `GO_LLM_CONFIG`. A shared config requires all
referenced variables in each consumer's environment.

```bash
export OPENAI_API_KEY=sk-...
golem -config models.json
```

**Destination admission:** before the first outbound byte, Golem resolves the
config's full network plan and shows a "model servers" section — where this
session's model requests can go — and asks for consent. An interactive session
started without `-v` shows the section only when a remote still needs your OK;
`-v` and `/status` always show it. Servers are grouped
under "On this machine (allowed automatically)" (literal loopback endpoints:
llama.cpp, Ollama on `127.0.0.1`/`localhost`) and "Remote". Each shows its
name and URL (non-ASCII characters in the URL shown escaped), a
`used for` row in plain words (chat, summaries, code
delegation, embeddings; `(fallback)` marks a use reached only through fallback
entries), and a `checks` row for metadata requests (model list, capabilities,
slot status). A name that is not only letters, digits, `.`, `_` and `-` is
quoted, with spaces shown as `\x20`. Under each server whose provider sends a
key, the section adds `sends api_key from $NAME` (several: `$A, $B`),
`sends api_key from OS credential store`, or
`sends a literal api_key`, so
you see which secret goes where; this extends the #477 consent field set. Each
remote carries its own state: `needs your OK`, `allowed by -allow-destination`,
`allowed (remembered)`, `allowed earlier this session`,
`not allowed (needs -allow-destination)` where Golem cannot ask, or
`not allowed (cleared)`, which `/grants` shows after `/grants clear` or a
`/destinations` command withdrew access. The question names exactly the remotes
a yes admits:

```text
── model servers ── where this session's model requests can go ─────────────────
On this machine (allowed automatically)
  llamacpp  http://localhost:8090
            used for  chat
            checks    capabilities, model list, slot status
Remote
  opencode  https://opencode.ai/zen/go  needs your OK
            used for  chat (fallback), summaries
            checks    capabilities, model list
            sends api_key from $OC_GO_API_KEY

Send data to opencode (remote) during this session? [y/N]
```

A remote not covered by `-allow-destination` waits for a yes. That example loads
an explicit `-config`, so a yes lasts for the session. In an interactive session
that uses a Model Profile or your own user `models.json`, the question ends in
`[y/a/N] (y=session, a=remember)` instead, and `a` saves the answer for later
interactive sessions; see
[REPL commands](golem.md#repl-commands) for what a saved answer covers and
`/destinations` to list or revoke it. Color follows
`NO_COLOR`, `TERM=dumb` and whether the output is a terminal; only
`golem index` and the top-level flags also take `-no-color`.
For scripts and one-shot runs, pre-admit exact destinations with the
repeatable flag:

```bash
golem -p "..." -allow-destination "openai/https://api.openai.com"
```

The standalone MCP server is gated too but never prompts, and it admits per
provider rather than per route — pre-admit each remote provider with the same
`-allow-destination "provider/URL"` form (repeatable); see
[MCP Server](GETTING_STARTED.md#mcp-server).

```json
{
  "providers": {
    "openai": {
      "base_url": "https://api.openai.com",
      "api_format": "openai-compat",
      "api_key": "${OPENAI_API_KEY}"
    }
  },
  "models": {
    "agent":     { "name": "gpt-4o",                 "provider": "openai", "type": "dense", "capabilities": ["chat", "stream", "tool_call"] },
    "embedding": { "name": "text-embedding-3-small", "provider": "openai", "type": "embedding" }
  },
  "defaults": { "chat": "agent", "agent": "agent", "embedding": "embedding" }
}
```

Golem's agent loop routes the **`agent`** role, so set `defaults.agent` to a
chat/stream/**tool-call**-capable model. `golem index` and RAG need an
**embedding**-capable model — set `defaults.embedding` to one (hosted providers
without embeddings can omit it and skip indexing).

### More compatibility examples

Only `base_url` and the model `name` change; go-llm appends `/v1` to each.

| Provider | `base_url` | Notes |
|----------|-----------|-------|
| OpenAI | `https://api.openai.com` | |
| OpenRouter | `https://openrouter.ai/api` | One key → many models (incl. Claude, Llama). The OpenAI SDK base is `…/api/v1`; go-llm adds the `/v1`. |
| Anthropic (OpenAI-compat layer) | `https://api.anthropic.com` | Anthropic's **OpenAI SDK compatibility** endpoint (`…/v1/`), handy for testing/comparison — **not** native Claude support. The native `/v1/messages` API is not supported. |

### Mixing providers and fallbacks

Providers and keys coexist — declare several and let a model fall back across them:

```json
{
  "providers": {
    "openai":     { "base_url": "https://api.openai.com",    "api_format": "openai-compat", "api_key": "${OPENAI_API_KEY}" },
    "openrouter": { "base_url": "https://openrouter.ai/api", "api_format": "openai-compat", "api_key": "${OPENROUTER_API_KEY}" }
  },
  "models": {
    "agent":        { "name": "gpt-4o",                       "provider": "openai",     "type": "dense", "capabilities": ["chat", "stream", "tool_call"], "fallbacks": ["agent-backup"] },
    "agent-backup": { "name": "anthropic/claude-3.5-sonnet",  "provider": "openrouter", "type": "dense", "capabilities": ["chat", "stream", "tool_call"] }
  },
  "defaults": { "agent": "agent" }
}
```

If a hosted backend lacks an endpoint (`/v1/completions`, embeddings, FIM, or
tool calls), set that model's `capabilities` to the endpoints that actually work
so the Router won't send unsupported requests.

For the Golem-specific walkthrough (flags, capability probing costs, verification
runbook), see [Running Golem against a hosted API](GETTING_STARTED.md#running-golem-against-a-hosted-api).

### Cache affinity

A hosted provider reuses a cached prompt prefix more reliably when each request
says which conversation it belongs to. go-llm sends each `openai-compat`
provider the session key that provider documents, and nothing to a host that
documents none. By default the mode comes from the `base_url` host (the host
itself or any subdomain of it, ignoring one trailing dot), and only for an
`https` URL: an `http` URL to any of these hosts infers `none`, so the raw
OpenCode session id never goes out in cleartext unless you ask for it.

| Host | Mode | What a request with a session id sends |
|------|------|-----------------------------------------|
| `api.openai.com` | `openai` | body `prompt_cache_key` = the affinity key |
| `openrouter.ai` | `openrouter` | header `x-session-id` = the affinity key |
| `opencode.ai` | `opencode` | header `x-opencode-session` = the raw session id |
| any other host | `none` | nothing |

`x-opencode-session` now goes only to OpenCode; earlier versions sent it to
every `openai-compat` host. The affinity key is an HMAC-SHA256 of the session
id under a random secret minted per process (each client mints its own when it
is built), truncated to 32 hex characters: it is stable for one conversation,
changes on restart, and is not the thread id, nor can it be recomputed from it.
A request without a session id sends nothing in any mode.

Set `cache_affinity` on a provider to override the host: `"none"` sends
nothing, and `"openai"`, `"openrouter"` or `"opencode"` use that mode on any
host and scheme, for a gateway that documents one of those keys. Any other
value, or any value on a provider whose `api_format` is not `openai-compat`,
fails the config load.

```json
"gateway": { "base_url": "https://llm-gateway.example.com", "api_format": "openai-compat", "api_key": "${GATEWAY_API_KEY}", "cache_affinity": "openai" }
```

Abacus (`routellm.abacus.ai`) defaults to `none` for now. It caches a repeated
prefix on its own. On chat completions, 16 interleaved runs on `gpt-5-mini`
cached 84.8% of input with `prompt_cache_key` and 80.3% without it, a gap too
small for that sample to tell from chance
([measurement](llm/benchmarks/2026-11-01-abacus-cache-affinity.md)): no
significant benefit was detected, and none was ruled out.
`"cache_affinity": "openai"` is accepted there.

Abacus also reports usage in its own shape. go-llm reads a non-streaming
response exactly: input is `raw_input_tokens` plus `cache_read_input_tokens`
plus `cache_creation_input_tokens`, the last also reported as the cache-write
count, and Abacus's billing-weighted `input_tokens` is not used. A streamed
response sends no exact input count, only a `prompt_tokens` of uncached
tokens plus `floor(cached * w)`, where `w` is the served model's
cached-to-input rate ratio. Models that bill cache writes also add the tokens
they write at 1.25, without reporting how many; on Abacus that includes every
Claude model probed, `gpt-6-luna`, `gpt-6-astra` and `gpt-5.6-luna`
([measurement](llm/benchmarks/2026-11-03-abacus-stream-weight.md)). For the
four models measured not to write, whose `w` was measured (`gpt-5-mini`,
`gemini-3.5-flash`, `grok-4.3` and `deepseek-ai/DeepSeek-V4-Flash-0731`),
go-llm inverts that count and reports the exact input and total. For any
other served model, even on a cold request, or a count the inversion cannot
explain, it reports input and total as 0 (unknown) and keeps the cached and
output counts; Golem flags such a request as unreliable usage and leaves it
out of the dollar total (see
[What the figures leave out](golem.md#what-the-figures-leave-out)). A `route-llm`
request is looked up by the model that served it.

When nothing is cached, Abacus leaves the cache counter out: a non-streaming
response has no `cache_read_input_tokens`, and a streamed one has no
`prompt_tokens_details`. On an Abacus base URL go-llm reads either as 0 cached
tokens, reported, so Golem shows 0% cached instead of `cached n/a`. Elsewhere
an absent counter still means the server did not report one.

Local llama.cpp gets no key; go-llm does not pin `id_slot`, and `llama-server`
already routes requests by prompt similarity. To keep a conversation's prefix
cached, run a single slot (`--parallel 1`), or keep several slots and set
`--slot-prompt-similarity` with `--cache-reuse`, so a request lands on the slot
that holds its prefix and reuses that slot's cache.
