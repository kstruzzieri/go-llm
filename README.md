<p align="center">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/brand/golem-lockup-on-dark.svg">
  <img alt="Golem agent logo" src="assets/brand/golem-lockup-on-light.svg" width="260">
</picture>
</p>

# go-llm

**Golem** is a standalone coding agent harness. Install it from [prebuilt binaries](#installation) and choose hosted OpenAI-compatible APIs (bring your own key), local **[llama.cpp](https://github.com/ggml-org/llama.cpp)** or [Ollama](https://ollama.com) servers, or a mix of both.

Golem requires consent before contacting remote model providers. External MCP servers, shell commands, and `/consult` have [separate controls](docs/least-privilege.md). Interactive sessions ask before writes and commands by default. Golem also supports OS credential storage and opt-in macOS Seatbelt or Linux Bubblewrap sandboxing ([Golem guide](docs/golem.md)).

To customize or embed Golem, use the [pure-Go packages](docs/library.md#packages) for the agent runtime, model routing, retrieval, and other core capabilities. They require no CGo. You can also run a standalone [MCP server](#mcp-server).

**v0.11.0 release notes** — [changelog](CHANGELOG.md#0110---2026-12-30) · [consumer upgrade notes](docs/releases/v0.11.0.md). Available versions and binaries are listed on the [releases page](https://github.com/kstruzzieri/go-llm/releases); a changelog stamp alone does not publish a version.

## Contents

- [What's included](#whats-included)
- [Requirements](#requirements) · [Installation](#installation)
- [Terminal Quick Start](#terminal-quick-start) — full guide in [docs/golem.md](docs/golem.md)
- [Use as a Go library](#use-as-a-go-library) — full reference in [docs/library.md](docs/library.md)
- [Local model backends](#local-model-backends) · [Use a hosted API](#use-a-hosted-api-bring-your-own-key) — full detail in [docs/backends.md](docs/backends.md)
- [MCP Server](#mcp-server)
- [Roadmap](#roadmap)
- [Dependencies](#dependencies) · [Testing](#testing) · [License](#license)

### What's included

- **Golem coding agent harness** — approval-gated writes and commands on an interactive terminal (`/mode plan|ask|edit|auto`) and a read-only Inspect profile for piped and `-p` runs, with saved Model Profiles (`golem use`, `/use`), single-turn `/escalate`, isolated read-only `/review` (with optional consultant cross-review) and in-process Go import-edge `/structure` deltas, persistent per-workspace sessions, `/undo` and `/rewind` checkpoints, inline `@file`/`@diff`/`@staged`/`@pr` context mentions, read-only Git tools, project-context trust and workspace Agent Skills (`.agents/skills/`), `/consult` to an external subscription CLI, destination admission with interactive TOFU trust (`/destinations`), and `golem workbench` (read-only loopback console for Ops, Runs, and Profiles & Recipes); the Trusted profile (the terminal default, `-runtime-profile trusted`, or any opt-in flag) adds automatic workspace RAG retrieval, session grants (including bounded `go test` prefix grants), background jobs, and signed mutation receipts with write-approval provenance (`/changes`); an opt-in signed decision ledger (`-decision-ledger`, `/decisions`) works in either profile
- **Model backends** — `openai-compat` provider (hosted OpenAI-compatible APIs and local llama.cpp / vLLM / LM Studio servers) and a native Ollama REST client: chat, completions, embeddings, model management, tool calling, streaming
- **Execution sandboxing** — deny-default sandbox backends for the exec tools in `agent/`: macOS Seatbelt (`sandbox-exec` per-invocation profiles scoping writes to the workspace plus a private temp directory and reads to reviewed system roots, any host-declared read-only toolchain roots, the workspace and that temp) and Linux Bubblewrap (fresh user/mount/pid namespaces per invocation, network unshared unless allowed). Selecting a runtime the host cannot enforce fails closed. Golem runs Trusted commands on the host by default; `-sandbox seatbelt` or `-sandbox bwrap` runs them, scratch execution and post-write verification under these backends ([details](docs/golem.md#native-command-sandbox--sandbox))
- **Zero-trust agent runtime** — tool-observation fencing, always-on argument guards and egress labels in Golem (opt-in for library callers), OS credential storage (`golem credentials set`), opt-in injection and secret detectors (`-interceptors`, [why opt-in](docs/security/interceptor-defaults-decision.md)), opt-in strict approval (`-strict-approval`, [why opt-in](docs/security/strict-mode-decision.md)), signed agent-memory provenance, and an offline audit verifier
- **RAG pipeline** — code-aware chunking, SQLite vector store with hybrid search, concurrent `.gitignore`-aware indexing, context-building retrieval
- **FIM completion** — Fill-in-the-Middle for IDE inline suggestions with context window management
- **Model config and routing** — `models.json` roles and fallback chains, saved Model Profiles, OS credential store resolution, passive and active capability evidence, and use-case-aware `provider.Router` with circuit breakers and slot-aware admission
- **MCP** — standalone server (stdio, HTTP/2) and a client that mounts external MCP servers' tools into the agent
- **Also** — Parquet export, analysis helpers (structured and text code review, ML metrics, trading), reusable recipe bundles (formats v1 and v2; v2 adds acceptance criteria)

Package-by-package map: [docs/library.md#packages](docs/library.md#packages).

## Requirements

- **A model backend** (use one or mix both):
  - **Hosted OpenAI-compatible API** — bring your own key ([setup](#use-a-hosted-api-bring-your-own-key))
  - **Local server** — **[llama.cpp](https://github.com/ggml-org/llama.cpp)** (`llama-server`, recommended for local performance) or [Ollama](https://ollama.com) (default: `http://localhost:11434`)
- **Go 1.27.0+** only if building from source or embedding `go-llm` as a Go library (use Go 1.27.5 to match CI and release builds; prebuilt binaries require no Go toolchain).

## Installation

**Prebuilt binaries (no Go toolchain required):** download `golem` and `go-llm-mcp` for macOS, Linux, or Windows from the [releases page](https://github.com/kstruzzieri/go-llm/releases).

Or install with `go install`:

```bash
go install github.com/kstruzzieri/go-llm/cmd/golem@latest
go install github.com/kstruzzieri/go-llm/cmd/go-llm-mcp@latest
```

Or build from a local checkout:

```bash
go build -o bin/golem ./cmd/golem
go build -o bin/go-llm-mcp ./cmd/go-llm-mcp
```

To customize or embed `go-llm` as a Go library:

```bash
go get github.com/kstruzzieri/go-llm
```

## Terminal Quick Start

Start a [local model server](#local-model-backends) or [configure a hosted API](#use-a-hosted-api-bring-your-own-key) with `golem credentials set` or a `${ENV_VAR}` reference. Use `golem use <id>` to save a default Model Profile for interactive sessions.

Run Golem against your workspace. If it finds no configuration or selected profile, it uses Ollama at `http://localhost:11434`.

```bash
golem -root /path/to/project
```

Prebuilt archives omit the repository's `models.json`. For the [llama.cpp setup with llama-swap](docs/backends.md#llamacpp-via-llama-swap-recommended) at `http://127.0.0.1:8080`, select the built-in `curated/local` profile for this run.

```bash
golem -use curated/local -root /path/to/project
```

On an interactive terminal Golem starts in the Trusted profile with mode `ask`: it can search the workspace, index it for retrieval when an embedding model is configured, and propose writes and commands that wait for your approval unless covered by a matching session grant ([runtime profiles](docs/golem.md#runtime-profiles)). Piped and `-p` runs start in the read-only Inspect profile. `/help` lists every command. Choose a narrower or wider start:

```bash
golem -root /path/to/project -runtime-profile inspect  # four read-only tools, no retrieval
golem -root /path/to/project -mode plan                # read-only turns; /mode ask to allow changes
golem -root /path/to/project -mode edit                # apply workspace edits without asking
golem -root /path/to/project -p "Summarize this repo"  # one-shot, no REPL; final answer on stdout
```

The full guide is **[docs/golem.md](docs/golem.md)**: [Model Profiles and `/escalate`](docs/golem.md#model-profiles-golem-use--use-use-and-golem-defaults), [inline context mentions](docs/golem.md#inline-context-mentions), [workspace RAG index](docs/golem.md#workspace-rag-index), [REPL commands](docs/golem.md#repl-commands), [mutation receipts and offline audit](docs/golem.md#mutation-receipts-and-offline-audit), [`/think`](docs/golem.md#thinking-mode-think) and [`/model`](docs/golem.md#switching-models-model), [Git context](docs/golem.md#git-context), [strict approval](docs/golem.md#strict-approval--strict-approval), [interceptors and secret detection](docs/golem.md#interceptors-and-secret-detection), [project-context trust](docs/golem.md#project-context-trust), [Golem Workbench](docs/golem.md#golem-workbench), [scripting / one-shot mode](docs/golem.md#scripting--one-shot-mode), and [external MCP catalog trust](docs/golem.md#external-mcp-catalog-trust). `/consult` is documented in [docs/consult.md](docs/consult.md), recipes in [docs/recipes.md](docs/recipes.md), agent memory in [docs/memory.md](docs/memory.md).

## Use as a Go library

The Go packages support chat, streaming, tool calling,
embeddings, RAG indexing and retrieval, FIM completion, model configuration,
Parquet export, and the analysis helpers. The full API walkthrough with
runnable examples lives in **[docs/library.md](docs/library.md)**. The
30-second version:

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
        Model:    "gemma4:31b",
        Messages: []ollama.ChatMessage{{Role: "user", Content: "hello"}},
    })
    if err != nil {
        panic(err)
    }
    fmt.Println(resp.Message.Content)
}
```

## Local model backends

go-llm selects a backend per provider in `models.json` via the `api_format` field, and routes between providers with `provider.Router`:

| `api_format` | Speaks to | Notes |
|---|---|---|
| `openai-compat` | llama.cpp `llama-server`, [llama-swap](https://github.com/mostlygeek/llama-swap), vLLM, LM Studio, or any [hosted OpenAI `/v1` API](#use-a-hosted-api-bring-your-own-key) | **Recommended** for best local performance and hosted BYOK. `base_url` is the server root — go-llm appends `/v1`. The repository's `models.json` targets llama-swap on `127.0.0.1:8080`. |
| `ollama` (default when omitted) | Ollama's native REST API, `http://localhost:11434` | Fully supported alternative; pre-existing configs load unchanged. |

Setup for each — llama-swap, pinned `llama-server` processes, Ollama, and the `slot_discovery` opt-in — is in **[docs/backends.md](docs/backends.md#local-model-backends)**. For a first-run walkthrough, see [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md).

## Use a hosted API (bring your own key)

Use an `openai-compat` provider on its own or alongside local models. Keep your key out of `models.json` with one of these options.

- Set `"api_key": "${OPENAI_API_KEY}"`. Golem expands the reference when loading the configuration and stops if the variable is unset or empty.
- Omit `api_key` and use [`golem credentials set`](docs/backends.md#store-a-provider-key-with-golem) to store the key in macOS Keychain, Windows Credential Manager, or Linux Secret Service. Golem looks up the Firn v1 credential for the provider and endpoint after applying URL overrides.

When Golem discovers `./models.json` in the working directory, it rejects `${NAME}` key references and skips the OS credential store. This prevents a cloned repository from choosing where to send your keys. For a file you trust, pass `-config ./models.json` or set `GO_LLM_CONFIG` for that run.

Golem allows loopback model servers automatically. In an interactive terminal, Golem shows remote model destinations that still need your approval and asks before contacting them.

- With `-config` or `GO_LLM_CONFIG`, the prompt is `[y/N]`. Approval lasts for this session only.
- With a Model Profile or a verified user configuration, eligible destinations prompt `[y/a/N]`. Choose `y` for this session or `a` to remember the destination across interactive sessions. [Manage saved destinations](docs/golem.md#repl-commands) with `/destinations` or `golem destinations`.
- For scripts, pre-approve each exact destination with `-allow-destination "provider/https://host"`.

See the [hosted API guide](docs/backends.md#use-a-hosted-api-bring-your-own-key) for compatibility, provider combinations, and fallback chains.

## MCP Server

Expose go-llm over the [Model Context Protocol](https://modelcontextprotocol.io/) to Claude Desktop, IDE extensions, or any MCP client.

```bash
go build -o go-llm-mcp ./cmd/go-llm-mcp/
./go-llm-mcp --transport stdio                       # Claude Desktop, IDE integration
./go-llm-mcp --transport http --addr 127.0.0.1:8080  # HTTP/2, local development
```

Tools cover chat, generation, code completion, embeddings, RAG, model management, and analysis, routed through `provider.Router`; opt-in agent-memory tools register with `--agent-memory-db`. Remote destinations are denied unless pre-admitted with `-allow-destination` — the standalone server never prompts. The HTTP transport is unauthenticated unless you enable optional bearer authentication via `GO_LLM_MCP_TOKEN`. Claude Desktop configuration, TLS, authentication, embedding the server in your own binary, and the routing and admission details: [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md#mcp-server).

## Roadmap

| Release | Scope | Tracking |
|---|---|---|
| **v0.10.0** | Interactive TTY `Trusted` + `ask` default, unified `/mode` permissions, lazy/eager checkpoint leases, surfaced `/undo` and `/rewind`, read-only Git tools, and session-only command-prefix approvals (#944, ADRs 0003–0004). Saved Model Profiles (`golem use`, `-use`, `/use`, advisory `"golem"` defaults), persistent interactive TOFU destination trust (`/destinations`), and single-turn `/escalate` (#943). Recipe hints and inline `@file`/`@diff`/`@staged`/`@pr` mentions with `OriginForeign` screening and concrete `LiveRetrieve` (#945, #972). Compact `<=3`-line TTY startup header, lazy preflight, turn-aware `turnGate` indexing, usage footer, soft guardrails (#946), and step-cap soft landing (#947). Firn v1 OS credential store (#690) and plain-text `api_key` warnings (#816), passive real-run capability evidence (#741) and startup/`-probe-all` fixes (#828, #829), strict-approval exposure follow-ups (#819, #820), secret-scanner CLI flag detection (#990), `finish_reason` truncation stops (#793), bounded `openaicompat` streams with scalar parity (#809, #810), `provider_auth` 401/403 (#709), exported `agent.UseCaseRequirements` (#738), scoped pending tool plans (#822), and honest missing `context_window` reporting (#890) | [CHANGELOG](CHANGELOG.md#0100---2026-12-25) · [upgrade notes](https://github.com/kstruzzieri/go-llm/blob/v0.10.0/docs/releases/v0.10.0.md) |
| **v0.11.0** | Structured `analysis` review findings with host-witnessed evidence clamping and Go-derived verdicts (#846), canonical model identity and authoring-model self-review visibility and zero-traffic refusal on `code-review` (#847), isolated read-only `/review` with host-side diff screening and deterministic consultant location comparison (#848), recipe format v2 acceptance criteria with `/review` evaluation (#853), and in-process Go import-edge `/structure` deltas (#855). Workspace Agent Skills (`.agents/skills/*/SKILL.md`) as `/trust`-gated slash commands across REPL, `-p`, and `-goal` with `.agents/` harness write protection (#840). Adjacent Ed25519-signed write-approval provenance and `/changes` short list (#850, ADR 0005), opt-in signed decision ledger (`-decision-ledger`, `/decisions`, `golem audit -scope decisions`) with independent rollback checkpoints (#849, #1022), and the `llm-bench` voluntary agent-memory recall metric, 24-trace seeded corpus, and baseline (#469). Linux Bubblewrap existing Git-dir and sequencer mounts (#869), read-only parent inherited-FD audits (#711), single-resolution SQLite hardening and symlinked checkpoint lease canonicalization (#931), shutdown git-check notice delivery and multi-line `/jobs` notes (#871), per-grant `/grants` strict-approval state (#412), approval typo re-prompting (#893), reasoning-model answer-recovery pinning (#832), typed `openaicompat`/`ollama` protocol sentinels (#925), and `#917` failure-line/exit-code follow-ups (#934) | [CHANGELOG](CHANGELOG.md#0110---2026-12-30) · [upgrade notes](docs/releases/v0.11.0.md) · [milestone](https://github.com/kstruzzieri/go-llm/milestone/8) |
| **v0.12.0** | Early backlog (unfrozen) — Zero-Trust Boundaries: native sandbox confinement for local stdio MCP servers (#580), workspace-change detection and narrower reusable grants (#420), quarantined ingestion for foreign content (#434), injection-aware retrieval screening (#435), and proxy-only host-allowlist egress mode for native sandboxes (#724) | [milestone](https://github.com/kstruzzieri/go-llm/milestone/9) |
| Later | Hosted-native transports (Anthropic Messages, Gemini, OpenAI Responses), scoped retrieval for dispatch children (#554), Golem Workbench PR 3 (evals and benchmarks), complete Golem usage accounting (#770, #771), a routing cost evaluation (#772), agentic RAG orchestration, in-band routing transparency in MCP responses, evidence-governed feedback, vision inputs, ANN search | [open issues](https://github.com/kstruzzieri/go-llm/issues) |

Security work is coordinated under epic [#429](https://github.com/kstruzzieri/go-llm/issues/429). The [least-privilege roadmap](docs/least-privilege.md) records current boundaries, planned operational controls, and provenance-aware approval work. Roadmap dependencies do not assign work to a release; milestone placement requires a separate scope decision. The [release runbook](docs/releases/README.md) covers the release gate, the stamp, tagging and the merge-back.

## Dependencies

Minimal by design:

- `modernc.org/sqlite` — pure Go SQLite driver (no CGo)
- `golang.org/x/sync` — concurrency primitives (bounded worker pools for indexing)
- `golang.org/x/net` — h2c HTTP/2 cleartext transport (only imported by `mcp/`)
- `golang.org/x/term` — VT100 line editor for the Golem REPL prompt (only imported by `cmd/golem/`)
- `golang.org/x/sys` — build-tagged platform helpers (Linux PTY test support in `cmd/golem/`, Windows directory fsync in `profiles/`)
- `golang.org/x/text` — Unicode normalization for harness-file path matching (only imported by `agent/interceptor/`)
- `github.com/modelcontextprotocol/go-sdk` — official MCP Go SDK (imported by `mcp/`, `mcpclient/`, and `cmd/llm-bench/`)
- `github.com/parquet-go/parquet-go` — Parquet file writer (only imported by `rag/parquet/`)
- `github.com/santhosh-tekuri/jsonschema/v6` — JSON Schema validator (only imported by `cmd/llm-bench/`)
- `github.com/zalando/go-keyring` — pure Go OS credential store bindings (macOS Keychain, Windows Credential Manager, Linux Secret Service; imported by `config/` behind `darwin || linux || windows` build tags)

## Testing

```bash
go test ./...
```

The Docker-backed local CI — `--mode full` (lint, hardening contracts, `go test -race`, compile smoke) or `--mode docs` for verified fast-forward docs-only updates — runs as a pre-push hook once enabled with `scripts/setup-local-ci`; see [docs/local-ci.md](docs/local-ci.md).

## License

Licensed under the [Apache License, Version 2.0](LICENSE). See [`NOTICE`](NOTICE)
for attribution.
