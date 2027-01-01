# Getting Started with go-llm

A guide to setting up and using go-llm with local or hosted models. **llama.cpp is
the recommended primary backend** (best local performance, via its
OpenAI-compatible server); Ollama is fully supported as an alternative. See
[Local model backends](backends.md#local-model-backends) for the full backend
reference.

## Prerequisites

1. **Go 1.27.5 or later** installed. CI and releases use Go 1.27.5.
2. A model backend — one of:
   - **llama.cpp** (recommended) — `llama-server` per model, exposing the OpenAI-compatible API
   - **Ollama** (alternative) — running locally ([install](https://ollama.com/download))
   - **A hosted OpenAI-compatible API** — no local model needed; see
     [Running Golem against a hosted API](#running-golem-against-a-hosted-api)
3. Models available to your backend (see [Model Configuration](#model-configuration))

The `go` directive in [go.mod](../go.mod) sets the minimum for this checkout,
for `go install` and for modules that import go-llm. Earlier Go 1.27 releases
have security bugs that go-llm can reach. Run `go version` in the checkout to
check which compiler Go selected.

## Install

```bash
go get github.com/kstruzzieri/go-llm
```

## Serve the models

These models match the current reference lineup checked into `models.json`.

**llama.cpp via llama-swap (recommended).** A `llama-server` process pins one
model in memory, so [llama-swap](https://github.com/mostlygeek/llama-swap) — a
tiny OpenAI-compatible proxy — fronts the whole lineup on one port and starts
the right `llama-server` on demand from the requested model name (load-on-demand,
like Ollama, with llama.cpp performance). Write one entry per model in
`llama-swap.yaml`:

```yaml
models:
  "gemma4:31b":              { cmd: llama-server -m /models/gemma4-31b.gguf --port ${PORT} -c 8192 -ngl 99 --jinja }
  "qwen3.6:35b-a3b":         { cmd: llama-server -m /models/qwen3.6-35b-a3b.gguf --port ${PORT} -c 8192 -ngl 99 --jinja }
  "qwen3-coder-next:latest": { cmd: llama-server -m /models/qwen3-coder-next.gguf --port ${PORT} -c 8192 -ngl 99 --jinja }
  "qwen3.5:9b-mtp":          { cmd: llama-server -m /models/qwen3.5-9b-mtp.gguf --port ${PORT} -c 8192 -ngl 99 --jinja }
  "qwen3-embedding:8b":      { cmd: llama-server -m /models/qwen3-embedding-8b.gguf --port ${PORT} -c 8192 -ngl 99 --embeddings }
```

Run it: `llama-swap --config llama-swap.yaml --listen 127.0.0.1:8080`. The
shipped `models.json` already points a single `llamacpp` `openai-compat` provider
at `http://127.0.0.1:8080`, with every model `name` matching a `llama-swap` key.
See [Model Configuration](#model-configuration).

**llama.cpp without a proxy (pinned servers).** Skip llama-swap and run one
`llama-server` per model on its own port when you want specific models hot at all
times; then declare one `openai-compat` provider per port. The Router's circuit
breakers and fallback chains route around any server that isn't up, so you need
not run the whole fleet at once (and on a 128GB box you can't co-resident it).

**Ollama (alternative).** If you run Ollama instead, pull the lineup:

```bash
ollama pull gemma4:31b            # general / agent / judge / analysis
ollama pull qwen3.6:35b-a3b       # fast fallback / lower-latency chat
ollama pull qwen3-coder-next:latest  # coding / review / FIM
ollama pull qwen3:8b              # lightweight fallback for Ollama-only installs
ollama pull qwen3-embedding:8b    # embeddings (RAG)
```

If you customize `models.json`, serve the models you configured instead.
See [llm/recommendation.md](llm/recommendation.md) for the current
reference lineup and BYO-model guidance.

## Model Configuration

The `models.json` file at the project root configures which models are used for each task. Load it with the `config` package:

```go
import "github.com/kstruzzieri/go-llm/config"

cfg := config.MustLoad("models.json")

// Resolve model names by use-case
chatModel := cfg.MustModelFor("chat")            // "gemma4:31b"
codeModel := cfg.MustModelFor("completion")      // "qwen3-coder-next:latest"
embedModel := cfg.MustModelFor("embedding")      // "qwen3-embedding:8b"

// Get provider connection info
providerCfg := cfg.Provider("ollama")
client := ollama.NewClient(ollama.WithBaseURL(providerCfg.BaseURL))
```

To target a **llama.cpp** backend, declare it as an `openai-compat` provider and
route through `provider.Router` (which dispatches to the right backend client per
the model's `provider`), rather than constructing `ollama.NewClient` directly:

```json
{
  "providers": {
    "llamacpp": { "base_url": "http://127.0.0.1:8080", "timeout": "5m", "api_format": "openai-compat" },
    "ollama":   { "base_url": "http://localhost:11434", "timeout": "5m" }
  },
  "models": {
    "general": { "name": "gemma4:31b", "provider": "llamacpp", "type": "dense" }
  }
}
```

The `provider` key on each model selects its backend (here the `llamacpp`
provider points at the llama-swap proxy on `:8080`); `api_format` defaults to
`ollama` when omitted. See [Local model backends](backends.md#local-model-backends).

Each model can also declare static sampling defaults:

```json
"general": {
  "name": "gemma4:31b",
  "provider": "llamacpp",
  "type": "dense",
  "options": { "temperature": 0, "top_p": 0.9, "top_k": 40 }
}
```

`temperature` must be non-negative, `top_p` must be greater than 0 and at most
1, and `top_k` must be non-negative. Request values fill first, so an explicit
request value—including zero—overrides the configured default. Defaults are
per provider/model, not per role: roles sharing one provider/model key must use
identical options. For workload-specific defaults, use request overrides or
distinct provider keys. `top_k` is supported by llama.cpp and Ollama but is not
part of the strict OpenAI request schema; omit it for hosted endpoints that
reject unknown fields.

Models are organized by **role** (general, coding, embedding, etc.) with a **defaults** map linking use-cases to roles. Each model can specify **fallbacks** — if the preferred model isn't available in Ollama, the config resolver will try alternatives automatically:

```go
// Check availability and fall back if needed
resolved, err := cfg.Resolve(ctx, client, "chat")
if resolved.IsFallback {
    log.Printf("using fallback model %s instead of primary", resolved.Name)
}
```

Consumer applications (Firn IDE, Flux ML) can also use `config.Default()` to discover `models.json` automatically. The
search order is `$GO_LLM_CONFIG` (absolute or relative path), then `./models.json`,
then the user config directory. A config found at `./models.json` cannot use
`${NAME}` `api_key` references (error code `key_reference_refused`); load it with
`config.Load` or name it in `GO_LLM_CONFIG` for one run
(`GO_LLM_CONFIG=./models.json your-app`) to use them. Do not export a relative
`GO_LLM_CONFIG`: it would trust the `models.json` in every directory you run
from. Code that mirrors the
closed error-code list must add `key_reference_refused`.

### Choosing a Model

| Role | Model | When to Use |
|------|-------|-------------|
| `general` | `gemma4:31b` (~20GB) | Complex reasoning, multimodal chat, long conversations |
| `agent` | `gemma4:31b` (~20GB) | Tool use, agent loops, function calling |
| `judge` | `gemma4:31b` (~20GB) | Local LLM-as-judge scoring for captured trace replays |
| `fast` | `qwen3.6:35b-a3b` (~28GB) | Lower-latency chat and strong fallback path |
| `coding` | `qwen3-coder-next:latest` (~46GB) | Code generation, review, FIM completions |
| `lightweight` | `qwen3.5:9b-mtp` (~6GB) | Quick answers, classification, low-stakes tasks |
| `embedding` | `qwen3-embedding:8b` (~5GB) | Vector embeddings for RAG search |

The `analysis` use-case currently maps to the `general` role, so it also
resolves to `gemma4:31b` unless you customize the defaults. The `judge`
role is present for `cmd/llm-bench -scorer llm-judge`, but it is not in
`defaults` because consumer apps should not expose it as a normal runtime
use-case.

### Swapping Models

To use different models, edit `models.json`:

```json
"general": {
  "name": "llama3.3:70b",
  "type": "dense",
  ...
}
```

Pull the new model (`ollama pull llama3.3:70b`) and restart your application.

### Trained context vs. served window

Some models are served with a longer window than they were trained on. The
Qwen2.5-7B-Instruct and larger instruct checkpoints, for example, ship a
config set for 32,768 tokens and reach 131,072 only with YaRN. When a
trained-context ceiling is known for a model, the quality-sensitive use cases
(`chat`, `reasoning`, `code-review`, `planning`, `analysis`) budget against it;
`agent`, `fim`, `embedding`, and side tasks always get the full window. The
MCP `generate` tool routes as `chat`, so it is quality-sensitive too.

A ceiling cuts the budget only when it is below the served `context_window`,
or when the window is unknown, in which case the ceiling is the budget for the
quality-sensitive use cases. A ceiling at or above a known window changes
nothing, and a model with no ceiling gets the full window everywhere.

go-llm ships curated ceilings of 262,144 tokens for names that parse to the
Qwen3.5 and Qwen3.6 families (for example `qwen3.5:27b` or
`qwen3.6:35b-a3b`). Catalog defaults match by parsed family name, so Hugging
Face repository names and GGUF file identifiers may not match. Qwen2.5 and
Qwen3 are deliberately not seeded: the `qwen2.5` name also matches the
Qwen2.5-1M models (trained to 256K), and `qwen3` also matches Qwen3-Coder and
the 2507 refresh (262,144 native). For those, and for any other model, set
`quality_ctx_ceiling` on its entry, for example 32768 for an ordinary Qwen2.5
or original-release Qwen3 checkpoint served with a YaRN window:

```json
"models": {
  "chat": {
    "name": "qwen3:32b",
    "provider": "local",
    "type": "dense",
    "context_window": 131072,
    "quality_ctx_ceiling": 32768
  }
}
```

`0` or omitted means unset and preserves any catalog ceiling; zero does not
disable it. A positive value overrides the catalog; negative values are
rejected. Two roles on one provider/model with different nonzero values
conflict at load. To opt a seeded family out, set
`quality_ctx_ceiling` equal to its `context_window`.

A smaller budget also lowers the router's headroom score, which can change
model selection, sticky routing, and fallback order before admission fails.
Golem's per-turn input ceiling follows the active route's use case: in
`-goal` mode that is `planning`, so Golem compacts against the reduced
budget; the ordinary agent loop is unaffected.

## Running Golem against a hosted API

Golem does not require a local LLM. Any hosted OpenAI-compatible endpoint works:
declare a provider with `api_format: "openai-compat"` and an `api_key`, point the
`agent` role at it, and run `golem` as usual. For the general (non-Golem)
hosted-provider reference — compatibility table, mixing providers, fallbacks —
see [Use a hosted API](backends.md#use-a-hosted-api-bring-your-own-key) in the
backend reference; this section is the Golem-specific path.

A minimal hosted `models.json` (this exact config is load-verified against
`config.Load`):

```json
{
  "providers": {
    "hosted": {
      "base_url": "https://api.openai.com",
      "api_format": "openai-compat",
      "api_key": "${HOSTED_API_KEY}"
    }
  },
  "models": {
    "agent": {
      "name": "gpt-4o",
      "provider": "hosted",
      "type": "dense",
      "context_window": 128000,
      "capabilities": ["chat", "stream", "tool_call"]
    }
  },
  "defaults": {
    "agent": "agent"
  }
}
```

Three things in this config are easy to get wrong:

- `base_url` is the server **root** — do not include `/v1`; the client appends
  the `/v1/...` endpoint paths itself.
- `api_format` must be set explicitly. When omitted it defaults to `ollama`,
  and a hosted endpoint will not speak that protocol.
- `capabilities` must declare `tool_call` explicitly, alongside `chat` and
  `stream`. `tool_call` is never derived from the model `type`; without it the
  agent loop rejects the model.

### Secrets

Set `api_key` to a `${ENV_VAR}` reference and export the variable before
running golem:

```bash
export HOSTED_API_KEY=sk-...
golem -config models.json
```

Expansion happens when the config file loads and fails fast if the variable is
unset or empty — it never falls back to the literal `${...}` string, and the
error names the provider and variable, never the secret value. Never commit a
literal key to a config file. Plain-text literal keys still load so existing
configs keep working, but Golem prints a startup warning on stderr naming each
provider with a plain-text `api_key` and pointing to `${NAME}`. Expansion
applies only to file-loaded configs; a `config.Config` built programmatically
keeps `api_key` as written.

A `models.json` that Golem finds only because it is in the working directory
cannot use `${ENV_VAR}` keys: loading it fails with `key_reference_refused`
before any variable is read, and Golem prints `pass -config ./models.json to
use this file's key references, or set GO_LLM_CONFIG`. Do one of those, or save
the config elsewhere. Literal keys and the user config are unchanged.

### Remote-relevant flags

- `-allow-destination "hosted/https://api.openai.com"` — pre-admits the
  example's remote provider. Repeat for each reachable remote destination.
  Subcommands such as `golem models` and one-shot runs never prompt, so they
  require these grants. See [destination admission](backends.md#use-a-hosted-api-bring-your-own-key).
- `-no-probe` — skips the openai-compat port discovery scan. The scan is
  loopback-only (localhost ports 8080-8090); a remote `base_url` is never
  scanned regardless, so this flag just silences local discovery when you are
  not running a local backend. A provider with an `api_key` is never scanned
  either, so its key cannot reach another local port: only its configured URL
  is probed, and if that does not serve the model, `-v` shows
  `openai-compat discovery: port scan skipped for <key> (it has an api_key)`
  among the startup details, and `golem models` prints the same line. Pass
  `-base-url` to use another port. Keyless providers still find a moved local
  backend.
- `-no-cap-probe` — turns off automatic tool-capability checks. For a model
  with no declared or catalog-known `tool_call` capability and no stored
  answer, golem sends the streamed `chat-stream-tools` check: up to two real
  chat-completion requests to the endpoint, each requesting up to 2,048 output
  tokens — against a hosted API those are billable calls. All automatic checks
  in one golem run, startup included, share those two requests. Answers are
  kept in the evidence log in `fingerprints.db` under the golem data
  directory, so a model with a current answer is not checked again, and a
  matching inconclusive attempt suppresses automatic checks for 24 hours (5
  minutes for the `check_failed` attempt a check leaves when it sent a request
  and then failed with a server error, its own timeout, or a broken or
  oversized reply). A sent automatic check that gets HTTP 401, 403, 404
  or 429 starts a separate five-minute cooldown for that credential,
  endpoint and model. The next run can check a fallback. Changing credentials
  or running `golem models -probe-all` or `-reprobe` bypasses that cooldown.
  Answers in the old `capability_probes` table no longer count.
  The startup view, `-v` and `/status` name the reason
  an inconclusive attempt recorded and when its cooldown ends (see
  [Capability checks](golem.md#capability-checks)). With `-no-cap-probe`, routing
  also ignores stored answers; what your real model turns prove is still
  recorded there, with no extra request (see
  [What Golem calls](golem.md#what-golem-calls)). Declaring `capabilities` explicitly (as in the
  example above) makes the check unnecessary: an explicit declaration is
  authoritative and no check is sent.
- `-base-url` — overrides the primary openai-compat agent provider's base URL.
  Server root, without `/v1`, used exactly as given; also disables discovery.
- `golem models -probe-all` / `golem models -reprobe` — subcommand flags for
  explicit capability checks: `-probe-all` checks every agent-chain entry
  without a fresh yes or no answer, so an inconclusive one is checked again;
  `-reprobe` checks them again even when fresh. Both
  print the plan before sending and each result after, on stderr, and delete
  nothing. Use these when checking provenance with `golem models`; they are not
  top-level `golem` flags.
  They run as a separate process, so pass the same `-config`, server override
  flags (`-base-url` or `$GO_LLM_BASE_URL`, `-ollama-url`), `-no-probe` if you
  used it (without it, discovery can reach a different server) and
  `-allow-destination` as the run you are checking; a remote approved at the
  REPL prompt must be passed with `-allow-destination`, because this command
  never prompts. Models with an
  explicit `capabilities` list are skipped; a role's list replaces the mask, so
  it must name `chat`, `stream` and `tool_call`. See
  [Capability checks](golem.md#capability-checks).

### Capabilities the agent loop needs

Golem's agent loop requires `chat`, `stream`, and `tool_call` on the agent
model (and on any fallback it may route to). Explicit `capabilities` REPLACE
the type-derived defaults, which also makes them the carve-down mechanism: the
example's `["chat", "stream", "tool_call"]` omits `generate`, so a hosted
server without `/v1/completions` is fine — the Router never sends it
unsupported requests.

RAG is optional. To index and use `retrieve`, add a hosted embedding model
(`"type": "embedding"`) and set `defaults.embedding` to it, and start golem
on an interactive terminal. Piped input and `-p` start in the Inspect profile,
which mounts no `retrieve` tool, so there add `-runtime-profile trusted` or a
retrieval opt-in (`-progressive`, `-grounding` or `-rag-db`). Without
an embedding model, golem runs with file tools only.

### Verify the setup

```bash
# Confirm resolution and tool_call provenance.
golem models -config models.json -allow-destination "hosted/https://api.openai.com"
# One-shot smoke against the hosted endpoint.
golem -config models.json -allow-destination "hosted/https://api.openai.com" -p "say hi"
```

`golem models` shows which model each role resolves to and where its
`tool_call` verdict came from (`explicit`, `catalog`, `runtime`, or `probe`).
If it looks right, the one-shot run is the end-to-end proof.

Provider `timeout` defaults to `5m` when omitted. Set `"timeout"` on the
provider entry if a hosted model needs longer.

## Quick Start

### Chat

```go
package main

import (
    "context"
    "fmt"
    "github.com/kstruzzieri/go-llm/ollama"
)

func main() {
    client := ollama.NewClient()

    resp, err := client.Chat(context.Background(), ollama.ChatRequest{
        Model: "gemma4:31b",
        Messages: []ollama.ChatMessage{
            {Role: "user", Content: "Explain walk-forward validation for trading strategies"},
        },
    })
    if err != nil {
        panic(err)
    }
    fmt.Println(resp.Message.Content)
}
```

### Streaming Chat

```go
err := client.ChatStream(ctx, ollama.ChatRequest{
    Model:    "qwen3.6:35b-a3b",  // fast model for interactive use
    Messages: []ollama.ChatMessage{{Role: "user", Content: "Hello"}},
}, func(resp ollama.ChatResponse) error {
    fmt.Print(resp.Message.Content)
    return nil
})
```

### Code Generation

```go
resp, err := client.Generate(ctx, ollama.GenerateRequest{
    Model:  "qwen3-coder-next:latest",
    Prompt: "Write a Go function that implements binary search on a sorted slice",
    Options: &ollama.ModelOptions{
        Temperature: 0.2,  // low temp for precise code
        NumPredict:  2048,
    },
})
```

### Embeddings

```go
embedding, err := client.Embed(ctx, "qwen3-embedding:8b", "search query text")
// Returns []float64 vector for similarity search
```

### RAG — Index and Search a Codebase

```go
import (
    "github.com/kstruzzieri/go-llm/ollama"
    "github.com/kstruzzieri/go-llm/rag"
)

client := ollama.NewClient()

// Create vector store
store, _ := rag.NewSQLiteStore("./vectors.db")
defer store.Close()

// Index a project directory
indexer := rag.NewIndexer(client, store,
    rag.WithEmbeddingModel("qwen3-embedding:8b"),
)
indexer.IndexDirectory(ctx, "./my-project")

// Search for relevant code
retriever := rag.NewRetriever(client, store,
    rag.WithRetrieverModel("qwen3-embedding:8b"),
)
results, _ := retriever.Retrieve(ctx, "how does authentication work", 5)

// Build context for LLM
context := retriever.BuildContext(results, 4096)

// Ask the LLM with retrieved context
resp, _ := client.Chat(ctx, ollama.ChatRequest{
    Model: "gemma4:31b",
    Messages: []ollama.ChatMessage{
        {Role: "system", Content: "Answer using the provided code context.\n\n" + context},
        {Role: "user", Content: "How does authentication work in this project?"},
    },
})
```

### MCP Server

The MCP server exposes all go-llm capabilities over the [Model Context Protocol](https://modelcontextprotocol.io/) for use with Claude Desktop, IDE extensions, or any MCP client.

#### Standalone Binary

```bash
# Build
go build -o go-llm-mcp ./cmd/go-llm-mcp/

# Stdio transport (for Claude Desktop / IDE integration)
./go-llm-mcp --transport stdio

# HTTP/2 transport (local development)
./go-llm-mcp --transport http --addr 127.0.0.1:8080

# With custom Ollama URL and config
./go-llm-mcp --ollama-url http://gpu-server:11434 --config /path/to/models.json

# Disable RAG tools
./go-llm-mcp --no-rag

# HTTP/2 with TLS and bearer authentication (remote deployment)
(umask 077 && openssl rand -hex 32 > mcp-token)
GO_LLM_MCP_TOKEN="$(cat mcp-token)" ./go-llm-mcp --transport http --addr 0.0.0.0:443 --tls-cert cert.pem --tls-key key.pem

# Opt-in agent-memory tools (agent_memory_search/create/promote)
./go-llm-mcp --agent-memory-db ~/.local/share/go-llm/memories.db
```

Without `GO_LLM_MCP_TOKEN` the HTTP transport is unauthenticated, TLS included. See [HTTP authentication and trusted networks](#http-authentication-and-trusted-networks).

The HTTP transport serves HTTP/1.1 and HTTP/2. A connection has 10 seconds to send its HTTP/1.1 request headers and is closed after 90 seconds with no request in progress. Request bodies and responses have no time limit, so SSE streams and slow generations are not cut off. On `SIGINT` or `SIGTERM` the server stops accepting connections, ends clients' idle listen streams (the standalone SSE `GET`) and waits up to 30 seconds for requests in flight. If some are still running after that, it closes their connections and exits with status 1.

#### Claude Desktop Configuration

Add to `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "go-llm": {
      "command": "/path/to/go-llm-mcp",
      "args": [
        "--transport", "stdio",
        "--config", "/absolute/path/to/models.json",
        "--rag-db", "/absolute/path/to/project-rag.db"
      ]
    }
  }
}
```

Use a distinct `--rag-db` per project and index that project's files before
relying on retrieval. Set the intended config explicitly, as above, or supply
`GO_LLM_CONFIG` through the host's server environment settings. The server
inherits its parent process's environment; it does not source your interactive
shell profile itself. Ensure any API-key variables referenced by the config
are available to that process. For remote providers, also add the destination
grants described below to `args`.

#### Tools, routing, and remote admission

The server exposes tools for chat, generation, code completion, embeddings, RAG, model management, and analysis, plus opt-in agent-memory tools (`agent_memory_search`, `agent_memory_create`, `agent_memory_promote`) registered only when `--agent-memory-db <path>` is set; their signing, key lifecycle, and fenced-result contract are documented in [Agent-memory provenance and integrity](memory.md). The server also exposes prompt templates and routing/config resources. Remote model destinations are denied unless pre-admitted: the standalone server never prompts, so pass `-allow-destination "provider/https://host/base"` (repeatable) for each remote endpoint — the same canonical form Golem takes. Its admission scope is broader than Golem's route-derived manifest — any configured provider may be reached for any served purpose, plus health, model-listing, and warmth checks — so admit every remote provider the config declares, not just the destinations Golem's manifest showed. Chat, generate, completion, embedding, and analysis tools accept an optional `model` parameter; when omitted, the request is routed by `provider.Router` using a use-case-appropriate weight profile (chat / fim / embedding / reasoning / analysis / code-review / agent), with circuit-breaker-aware fallback. Routing state for diagnostics is exposed via the `route://breakers`, `route://warmth`, and `route://sticky` resources. (The actual model that served a given call is computed internally as `RouteOutcome.ActualModel` but is not currently included in tool responses; see the [README roadmap](../README.md#roadmap).)

`rag_search` and chat requests with `use_rag=true` also accept optional `current_file`, `workspace_root`, and `open_files` fields for contextual ranking; chat rejects non-empty context fields when `use_rag=false`. Omitted or empty fields preserve the current hybrid-by-default retrieval path, response shape, and compact chat prompt. `rag_search` can additionally set `explain_scores=true` to return the existing scored-result JSON, including fused `RankScore` and available per-signal `Signals`; without that flag, contextual results are flattened back to the ordinary semantic-similarity `SearchResult` shape.

`rag_search` supplies retrieved context for the host's model to use. By contrast,
`rag_answer`, `verify_support`, and `code_review` invoke the server's configured
generation routes, which may be local or hosted.

A host's project instructions can encourage `rag_search` for conceptual or
cross-file questions and text search for known identifiers. Retrieval reflects
the indexed content, so re-read files edited since indexing and refresh the
index as the project changes.

#### HTTP authentication and trusted networks

Set `GO_LLM_MCP_TOKEN` to require one shared bearer token on the HTTP transport. The binary reads it once at startup and only with `--transport http`; stdio ignores it. If it is unset, behavior is unchanged and the transport is unauthenticated. If it is set but empty, startup fails with `GO_LLM_MCP_TOKEN is set but empty; unset it to disable HTTP authentication`, so an empty value cannot silently disable authentication.

The token must be 1-4096 bytes of RFC 6750 token characters: letters, digits, `-`, `.`, `_`, `~`, `+`, `/`, then optional trailing `=`. Nothing is trimmed or normalized, so a value with a trailing newline or space fails startup. Errors name `GO_LLM_MCP_TOKEN` and never echo its value. Use at least 32 random bytes, as in the `openssl rand -hex 32` example above (64 hex characters); the syntax check is not an entropy check. Prefer `-hex` to `-base64`, which wraps its output at 64 characters once the size reaches 49 bytes, and the embedded newline fails startup. Because the token is read once, rotating it means restarting the server and updating every client.

Keep the value in a file only you can read and set it on the server process alone, as in the example above, rather than `export`ing it into a shell where every later command inherits it. Give clients the same value from that file. Under systemd, use `EnvironmentFile=` pointing at a 0600 file that holds `GO_LLM_MCP_TOKEN=<value>`, not `Environment=`, whose value `systemctl show` displays.

Clients must send a preconfigured `Authorization: Bearer <token>` header; this is not an OAuth implementation. Golem's MCP client cannot add that header, so a token-protected `go-llm-mcp` answers Golem with 401; use stdio for Golem or leave the token unset on loopback. The request must carry exactly one `Authorization` header: the scheme is matched case-insensitively, one or more spaces follow, and the token is matched case-sensitively. Query parameters, cookies, request bodies and session IDs never substitute for the header. Any other request gets HTTP 401 with the body `unauthorized` and `WWW-Authenticate: Bearer realm="go-llm-mcp"`, the same response for every credential failure. That covers every request that reaches the MCP handler: initialize, discovery, tool calls, GET/SSE, DELETE, and requests that carry an existing session ID. A request the body limit rejects first keeps the limit's status. With a token set, the server also stops answering `OPTIONS *` itself, so that request gets the 401 too. The cleartext listener does not upgrade connections: an HTTP/1.1 request carrying `Upgrade: h2c` is answered over HTTP/1.1 and needs the token like any other request. A cleartext HTTP/2 client must start with prior knowledge, and each of its streams is checked.

| Configuration | Behavior |
|---|---|
| No token, loopback h2c | Unchanged: unauthenticated, including `localhost` and IPv4 and IPv6 loopback. |
| Token, loopback h2c | Bearer required on every request. The transport stays cleartext and local-only. |
| Non-loopback bind without TLS, token or not | Refuses to listen, as before. |
| TLS, no token | Unchanged: unauthenticated on any permitted bind. |
| TLS and token | Bearer required on every request that reaches the MCP handler, `OPTIONS *` included. |
| Stdio | Unchanged: trusted local single client. `GO_LLM_MCP_TOKEN` is ignored. |

The token proves possession of one server credential and nothing more. The gate removes `Authorization` before the MCP SDK and tools see the request, and no `TokenInfo`, `UserID` or principal is derived from the token. Host-supplied `TokenInfo.UserID` and `WithRetrievalPrincipalResolver` keep their retrieval-policy meaning and cannot bypass the bearer check. A custom resolver cannot read `Authorization`, because the gate strips it; it must use separate trusted context. Every token holder can invoke the registered tools with the server's own authority, and the token gives no isolation between holders.

TLS encrypts traffic. The loopback-only rule for h2c and the cross-origin check limit exposure. None of them authenticates the caller, so an unauthenticated HTTP server trusts every caller that can reach it, other local processes included. On loopback a token stops other users' processes and browser-originated requests, not processes running as the same OS user, which can read the server's environment (`/proc/<pid>/environ` on Linux, `ps -E` on macOS). TLS without a token remains for compatibility; it is not a recommended remote deployment. Keep any reverse proxy on a trusted boundary and keep `Authorization` out of its access logs.

Once the server is running at its deployed address, confirm that a request without the bearer is refused before clients use it:

```bash
curl -sSi https://mcp.example.com/ | head -n 1
# the status line reports 401 (HTTP/1.1 or HTTP/2)
```

Do not run an authenticated server with `GODEBUG=http2debug=2`: the HTTP/2 implementation then logs decoded request headers, `Authorization` included, before any handler runs.

An embedded server takes the token through `mcp.WithHTTPBearerToken(token)`; the library never reads the environment. An empty or malformed token makes `mcp.NewServer` return an error wrapping `mcp.ErrInvalidHTTPBearerToken` before it loads configuration or opens any database. Omitting the option leaves HTTP unauthenticated.

#### Embedded in a Go Application

```go
import "github.com/kstruzzieri/go-llm/mcp"

srv, err := mcp.NewServer(ctx,
    mcp.WithOllamaURL("http://localhost:11434"),
    mcp.WithConfig("models.json"),
    mcp.WithRAGPath("./vectors.db"),
)
if err != nil {
    log.Fatal(err)
}
defer srv.Shutdown(ctx)

// Stdio (connects to parent process)
srv.ListenStdio(ctx)

// Or HTTP/2 (network)
srv.ListenHTTP(ctx, "127.0.0.1:8080")
```

`mcp.WithHTTPTimeouts(readHeader, idle)` changes the header and idle timeouts. Zero keeps a default, and a negative value makes `mcp.NewServer` return an error wrapping `mcp.ErrInvalidHTTPTimeout`. After `ctx` is canceled, `ListenHTTP` returns `nil` once requests in flight have finished, or an error wrapping `context.DeadlineExceeded` if some are still running 30 seconds later.

The server provides 19 tools (chat, generate, code completion, embeddings, RAG, model management, analysis), 4 prompt templates, and 5 resources. Chat, generate, completion, embedding, and analysis tools accept an optional `model` parameter; when omitted, the configured default for that use-case is used.

## Architecture

```
go-llm/
├── ollama/          # Ollama REST API client (chat, generate, embeddings, models)
├── config/          # Model configuration loader (models.json, resolve, fallback)
├── provider/        # Intelligent model routing (Router, circuit breakers, warmth, scoring)
├── rag/             # RAG: chunking, SQLite vector store, indexing, retrieval
├── completion/      # IDE inline completion (Fill-in-the-Middle)
├── analysis/        # Domain-specific analysis (code review, ML metrics, trading)
├── mcp/             # MCP server: tools, prompts, resources over stdio/HTTP/2
├── conversation/    # Persistent conversation storage with SQLite
├── feedback/        # Implicit user behavioral signal collection
├── fingerprint/     # Model profiling (latency benchmarks, capability detection)
├── prefetch/        # Predictive cache-warming engine for RAG retrieval
├── cmd/go-llm-mcp/  # Standalone MCP server binary
├── models.json      # Model configuration (loaded by config package)
└── testdata/        # Test fixtures
```

## Hardware Requirements

| Setup | RAM | Recommended Models |
|-------|-----|-------------------|
| Minimal (8GB) | 8GB | `qwen3.5:9b-mtp` only |
| Standard (16-32GB) | 16-32GB | `qwen3.5:9b-mtp` + `qwen3-embedding:8b` |
| Large (32-64GB) | 32-64GB | One primary model at a time (`gemma4:31b` or `qwen3.6:35b-a3b`), adding smaller models only if memory allows |
| Power (128GB+) | 128GB+ | Full reference lineup from `models.json` |

## Consumers

- **Firn IDE** — custom Wails IDE with code completion and chat
- **Flux ML** — Wails ML development environment
- **Quantum Trader** — Go+Python trading platform with ML analysis
