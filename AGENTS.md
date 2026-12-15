# go-llm and Golem

AGENTS.md is the source of truth for AI contributors. See the [glossary](CONTEXT.md).

- **[Golem](docs/golem.md)** is a terminal coding agent. `cmd/golem` owns the REPL, one-shot runs, trust prompts, indexing, offline audit and ops. The embeddable `golem` runtime manages sessions, permissions and events. `agent.Orchestrator` drives model calls, tool approvals and dispatch. [AgentFlow](docs/llm/agentflow-task-mode.md) owns locked plans and execution proofs. [Recipes](docs/recipes.md) expand into ordinary user goals.
- The **[Go library](docs/library.md#packages)** (`github.com/kstruzzieri/go-llm`) serves Firn IDE, Flux ML and Quantum Trader. It supports streaming chat, generation, embeddings, FIM completion and SQLite-backed hybrid retrieval. `rag/ast` extracts Go symbols.
- The **[MCP server](docs/GETTING_STARTED.md#mcp-server)** (`cmd/go-llm-mcp`, `mcp`) exposes tools, prompts and resources over stdio or HTTP/2. `mcpclient` mounts external tools in Golem over stdio or streamable HTTP.

## Architecture

Golem and MCP share `internal/providerbootstrap`. `provider.Router` handles capability checks, slot admission, scoring and fallback. `agent.UseCaseRequirements` declares Golem's capability requirements. Other hosts can differ.

Choose a [backend](docs/backends.md) per provider in `models.json`. Use `api_format: openai-compat` for llama.cpp (primary, often via llama-swap), vLLM, LM Studio or compatible hosted APIs. Set `base_url` to the server root. `provider/openaicompat` adds `/v1`. Omitting `api_format` selects native `ollama`. `compat` serves an OpenAI-compatible API.

Use `config.Document` for atomic saves that check revisions and preserve secrets. Keep built-in `profiles` credential-free, the user profile directory private (0700) and `configview` free of I/O. `configio` handles inventory refresh (publication requires `WithPublish`) and consent-gated probes.

Reuse `fingerprint.OpenSharedStore`, `provider.CanonicalEndpoint` and `provider.ExplainEvidence` for capability storage, identity and precedence. Never export account HMACs.

Use `internal/sqlitedsn` for SQLite paths and URIs. Keep session history (`conversation`), [signed agent memory](docs/memory.md), retrieval indexes (`rag`) and MCP captures (`transcript`) distinct.

**[Golem Workbench](docs/golem.md#golem-workbench)** serves read-only views on loopback for Ops, Runs and Profiles & Recipes. [ADR 1](docs/adr/0001-golem-workbench-host-and-build-architecture.md) keeps display logic in Go with embedded ES modules in `internal/workbenchhttp` and no Node build. Follow [ADR 2](docs/adr/0002-workbench-trust-and-provenance-boundaries.md) on session and origin checks. Keep literal credentials, raw traces, edits and execution out of the browser API.

## Data Sensitivity

The repository contains no production, personal or client data. No organization AI policy applies. Runtime data can contain private source, prompts and tool output.

- Protect `$XDG_DATA_HOME/golem/` (fallback `~/.local/share/golem/`), including sessions, memories, goal history, checkpoints, indexes, traces, telemetry, capability evidence and signing keys. Protect `~/.local/share/go-llm/` (MCP RAG), `<os.UserConfigDir>/go-llm/`, `~/.config/go-llm/` and `$XDG_CONFIG_HOME/golem/` (fallback `~/.config/golem/`).
- Never read, print or transmit those directories, a user's `models.json` or real credentials unless the user asks in this session. This includes `api_key`, signing keys, Claude/Codex logins and workspace or environment secrets. Never commit them or paste them into issues or PRs. Keep all secret fixtures synthetic. Use mock servers.
- Never commit or use `git add -f` on `docs/superpowers/` or `.superpowers/`. Both are private and CI rejects them.

## Trust boundaries

- Check `base_url` for locality. `api_format` selects the protocol. Remote providers, [/consult](docs/consult.md), `-mcp-http` servers and stdio servers given `-mcp-env` can receive prompts, arguments or secrets. Enforce provider destination admission before contact. Consultants, external MCP and shell traffic need separate controls.
- Preserve [least privilege](docs/least-privilege.md). Inspect is the default with four read-only tools. Trusted writes and commands require opt-in and approval. Commands default to the host with network access. Fail closed if a requested Seatbelt or Bubblewrap sandbox is unavailable.
- Require approval of the exact [project context](docs/golem.md#project-context-trust) snapshot and preserve MCP catalog pins. Treat tool output as untrusted. Fences and signatures grant no authority. Preserve Golem CLI argument guards and egress labels. [Detectors](docs/security/interceptor-defaults-decision.md) and [strict approval](docs/security/strict-mode-decision.md) are opt-in.
- Review all code outside `docs/` and test data as security-relevant. Prioritize Golem trust and approvals, `agent/tools`, `agent/interceptor`, `internal/secretscan`, `projectcontext`, `mcpclient`, `config`, `signing`, `consult` and `provider`.

## Development

- Build with `go build ./...`. [go.mod](go.mod) defines the Go toolchain and allowed direct dependencies. Prefer the standard library. Keep `CGO_ENABLED=0` release builds working.
- Use `modernc.org/sqlite` for storage, `x/sync` for concurrency and `x/sys` for platform code. Keep `x/net` in `mcp`, `x/term` in `cmd/golem`, `x/text` in harness path normalization, Parquet in `rag/parquet` and JSON Schema in `cmd/llm-bench`. Limit MCP SDK use to `mcp`, `mcpclient`, `cmd/llm-bench` and MCP tests.
- Document exported types and functions. Validate inputs, avoid global state and preserve interfaces like `rag.VectorStore`. Accept and honor `context.Context` in cancellable public APIs. Keep synchronous APIs like `config.Document` context-free. Preserve chat and completion streaming callbacks and propagate their errors.
- Wrap errors with package and operation (`%w`), retaining Ollama HTTP status. Use bounded codes at UI boundaries. Never fabricate missing data or expose raw provider errors there.

## Testing

- Run `go test ./...` without live models. If ignored Go files interfere, test a clean export of the proposed tree.
- Use table-driven tests. When joining packages, add an untagged test wiring real packages together. Mock only the external server. Vary inputs on one instance and round-trip every persisted public field. Fix the faulty assumption behind a review finding everywhere it occurs.
- `go test -tags integration ./...` covers Ollama and OpenAI-compatible servers. `llmbench_integration` and `agentflow_integration` are separate tags. Verify prerequisites and report skips.
- In `cmd/`, `llm-bench` evaluates both backends, `fim-smoke` checks completion and `rag-eval` measures retrieval. Tests consume `docs/llm/` fixtures.
- [Local CI](docs/local-ci.md) requires Python 3. `scripts/ci-local --mode security` runs hardening contracts and [containment](docs/security/containment.md). `--mode pre-push` adds [golangci-lint v2](.golangci.yml) formatting, lint and `go test -race -timeout 30m ./...`. The optional Docker hook runs `--mode full` on each pushed tree, adding cross-platform vet and build checks.
- Keep this file at 6–8 KB. Run `go test -count=1 -run '^TestRepoAGENTSFitsWorstCaseBudget$' ./cmd/golem`. Trim to fit the existing limits.

## Pull requests

Branch from and target `develop` for features. Use the [PR template](.github/pull_request_template.md) for all PRs and edits, including CLI/API. Keep four headings in order, no emoji. Report checks under Verification. Only reviewers check How to test boxes. Preserve evidence and progress. For VoiceOver, include the macOS accessibility log or explain any recording block.

Follow the [fragment rules](changelog.d/README.md). Put full `### <Category> — <title> (#<issue>)` sections in `changelog.d/<issue>-<slug>.md`. Edit `CHANGELOG.md` only in the [release stamp PR](docs/releases/README.md) or for pre-tag fixes to the newest version's body.
