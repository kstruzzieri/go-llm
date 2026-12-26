# go-llm as a Go library

Deep-dive reference for embedding go-llm's packages in your own application:
chat and streaming, tool calling, embeddings, RAG indexing and retrieval, the
Ollama client, Fill-in-the-Middle completion, model configuration, Parquet
export, and analysis helpers. For installation and backend setup, start from
the [README](../README.md) and [Getting Started](GETTING_STARTED.md).

## Packages

| Package | Description |
|---------|-------------|
| `ollama/` | HTTP client for the Ollama REST API — chat, text generation, embeddings, model management, tool calling. Streaming support via callbacks. |
| `config/` | Model configuration loader (`models.json`) with provider settings, role-based defaults, fallback chain resolution, role lifecycle, selector overrides, and credential scrub via a secret-literal-preserving atomic writer. |
| `configview/` | Pure projection of a config for panels/CLI/MCP — a versioned wire contract with tri-state candidate eligibility, no I/O. Consumed by `golem models -json`, the MCP configview resource, and the Firn config panel. |
| `configio/` | Explicit I/O tier for the config stack — provider inventory refresh and consent-gated per-model probes with bounded error codes. Never implicit; values in, values out. |
| `profiles/` | Profile catalog — curated embedded configs (credential-free by pinned rule) plus a user store under a private directory boundary, with stable IDs and bounded error codes. |
| `agent/` | Agent runtime — plan-act-observe loop, tool registry, observers, budgets, approval seams, and the sandboxed exec backends (Seatbelt, Bubblewrap). |
| `golem/` | Embeddable Golem runtime — the system prompt and agent wiring behind `cmd/golem`, for consumers that embed the agent instead of shelling out. |
| `agentflow/` | AgentFlow integration — locked plan validation, journaled execution, and proof artifacts for task-mode runs. |
| `memory/` | Explicit user-controlled local memories and agent-memory records (SQLite, scope-filtered FTS5 search). Backs Golem `/remember` and the MCP agent-memory tools; see [agent-memory provenance and integrity](memory.md). |
| `mcpclient/` | MCP client — adapts external MCP servers' tools into agent tools over stdio or streamable HTTP. |
| `consult/` | `/consult` seam — a bounded host runner plus the Claude and Codex subscription adapters, producing unsigned `consult-result/v1` receipts. Not a provider, a Router member, or a tool; see [consulting an external subscription CLI](consult.md). |
| `projectcontext/` | AGENTS.md-style project-context loader — discovery, safe capped reads, and deterministic ordering. |
| `recipe/` | Versioned JSON prompt bundles — `Parse` for embedded bytes, `Load` for explicit paths with regular-file and identity checks and a 64 KiB bound. Closed schema, strict keys, advisory role/use-case hints; see [docs/recipes.md](recipes.md). |
| `provider/` | Intelligent model routing — Router with circuit breakers, warmth tracking, token budget, sticky routing, and multi-model scoring. |
| `rag/` | Code-aware text chunking, SQLite vector store with cosine similarity and FTS5 hybrid search, concurrent file/directory indexer with `.gitignore` support, diff-aware incremental reindexing, and context-building retriever. |
| `rag/parquet/` | Parquet dataset exporter for ML pipeline interop — exports vector store contents with quality metrics and configurable precision. |
| `completion/` | IDE inline completion via Fill-in-the-Middle (FIM) with context window management. Sync and streaming APIs. |
| `analysis/` | Domain-specific analysis helpers — code review (with optional RAG context), ML training metrics, and trading strategy analysis. |
| `mcp/` | MCP server exposing go-llm as tools, prompts, and resources over stdio and HTTP/2 transports. Tool calls flow through `provider.Router`. |
| `conversation/` | Persistent conversation storage with SQLite. |
| `feedback/` | Implicit user behavioral signal collection for retrieval quality improvement. |
| `fingerprint/` | Model profiling — latency benchmarks and capability detection. |
| `prefetch/` | Predictive cache-warming engine for RAG retrieval. |
| `compat/` | OpenAI-compatible endpoint shim — chat, completions, model aliases, and a concurrency limiter so clients that speak OpenAI's API can target local models served through go-llm (distinct from the `openai-compat` *provider*, which consumes an upstream OpenAI `/v1` server such as llama.cpp). |
| `cmd/golem/` | Terminal coding agent built on `agent/`, `provider.Router`, file/search tools, optional RAG retrieval, persistent sessions, and approval-gated write/exec. |
| `cmd/go-llm-mcp/` | Standalone MCP server binary with stdio and HTTP/2 support. |
| `cmd/fim-smoke/` | Smoke-test harness for Fill-in-the-Middle completion against a running backend. |
| `cmd/llm-bench/` | Model evaluation harness — replays trace corpora against candidate models (llama.cpp via `openai-compat`, or Ollama) and reports AnswerQuality, tool-use, tool-restraint, latency, and tokens with paired deltas and bootstrap CIs. |


## Use as a Go library

### Chat with a local model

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

### Streaming chat

```go
err := client.ChatStream(ctx, ollama.ChatRequest{
    Model:    "gemma4:31b",
    Messages: []ollama.ChatMessage{{Role: "user", Content: "Hello"}},
}, func(resp ollama.ChatResponse) error {
    fmt.Print(resp.Message.Content)
    return nil
})
```

### Tool calling

```go
// Define a tool with the builder API
weatherTool := ollama.NewTool(
    "get_weather",
    "Get current weather for a location",
    ollama.ObjectParams(
        ollama.Param("location", ollama.ParamTypeString, "City name"),
        ollama.Param("unit", ollama.ParamTypeString, "Temperature unit").
            WithEnum("celsius", "fahrenheit"),
    ).Required("location"),
)

// Send a chat request with tools
resp, _ := client.Chat(ctx, ollama.ChatRequest{
    Model:    "gemma4:31b",
    Messages: []ollama.ChatMessage{{Role: "user", Content: "What's the weather in NYC?"}},
    Tools:    []ollama.Tool{weatherTool},
})

// The model may respond with tool calls
if len(resp.Message.ToolCalls) > 0 {
    call := resp.Message.ToolCalls[0]
    // Execute the tool, then return the result
    result := ollama.ToolResultMessageFor(call, `{"temp": 72, "unit": "fahrenheit"}`)
    // Continue the conversation with the tool result...
}
```

### Generate embeddings

```go
embedding, err := client.Embed(ctx, "qwen3-embedding:8b", "mean reversion strategy")
// embedding is []float64 with 4096 dimensions
```

### Index a codebase for RAG

```go
import (
    "github.com/kstruzzieri/go-llm/ollama"
    "github.com/kstruzzieri/go-llm/rag"
)

client := ollama.NewClient()
store, _ := rag.NewSQLiteStore("vectors.db")
defer store.Close()

indexer := rag.NewIndexer(client, store,
    rag.WithEmbeddingModel("qwen3-embedding:8b"),
)
indexer.IndexDirectory(ctx, "/path/to/project")
```

### Query with RAG context

```go
retriever := rag.NewRetriever(client, store,
    rag.WithRetrieverModel("qwen3-embedding:8b"),
)
results, _ := retriever.Retrieve(ctx, "how does the pairs trading strategy work?", 5)
context := retriever.BuildContext(results, 4096)

// Feed context into a chat completion
resp, _ := client.Chat(ctx, ollama.ChatRequest{
    Model: "gemma4:31b",
    Messages: []ollama.ChatMessage{
        {Role: "system", Content: "Answer using the following code context:\n\n" + context},
        {Role: "user", Content: "How does the pairs trading strategy calculate hedge ratios?"},
    },
})
```

## Conversation persistence

`conversation.SQLiteStore` saves complete conversation snapshots. `Load` returns
the stored `Conversation.Revision`; pass that revision back to `Save` with the
edited snapshot. Revision zero means create-only. `Save` now returns
`(int64, error)`: the committed revision on success, or zero on every error. It
takes a value and does not mutate it. Retained callers must use the result:

```go
revision, err := store.Save(ctx, conv)
if err != nil {
    return err
}
conv.Revision = revision
```

Creation uses the durable store-wide revision floor plus one, so a brand-new ID
never starts at revision 1. An update replaces only the exact submitted positive
revision and stores that revision plus one. Do not increment a retained revision
locally or load a newer revision and attach it to old messages; load and reconcile
the complete snapshot instead. Listing and search projections are not save tokens.

An existing ID on create, a stale revision, or a missing ID on update returns an
error matching `conversation.ErrConflict`. Use `errors.As` with
`*conversation.ConflictError` to inspect its `ID` and `ExpectedRevision`.
Negative revisions and the maximum int64 revision are rejected without writing.
If the floor reaches maximum int64, creation fails with a non-conflict exhaustion
error, while existing lower revisions can still advance. A snapshot stored at
maximum int64 can be loaded or deleted but cannot be updated. Duplicate creation
still returns a conflict at exhaustion.

The transcript, durable summary, revision, floor, and search projection commit
atomically; failures leave durable state unchanged. SQLite lock, cancellation,
and I/O errors retain their original identities rather than becoming conflicts.
`Delete` and `/clear` capture the deleted revision before committing, so a later
recreation cannot match any snapshot deleted since the upgrade. This uses one
integer row, without retaining deleted IDs or transcripts. `Delete` remains
unconditional and idempotent: a stale caller can still delete a newer snapshot.
Missing floor metadata causes creation and live-row deletion to fail; it is
never silently recreated.

Golem returns a completed answer alongside `golem.ErrSessionPersistence` and the
underlying conflict if the raw turn could not be saved. Its terminal event is
`run.failed` with code `session_conflict`; it does not automatically retry or
replay tools. The CLI REPL reports such a turn as an error rather than a
"the session could not be saved" warning. SQLite busy errors, including lock timeouts, are
treated the same way and retain their original database error rather than
becoming CAS conflicts: both mean another writer holds or advanced the session,
unlike an environmental disk failure, which stays a warning. Only the REPL
persists sessions; one-shot `-p` runs imply `-no-session` and never reach this
path. A subsequent explicit turn loads current durable history. The interactive
notice after a refused save (conflict or busy) explains that this history
excludes the unsaved turn and that `/new` starts a separate session. Explicit
`CompactThread` conflicts return an unchanged report and the typed error.
Automatic compression runs after the raw turn has committed, so its conflict is
an `OnWarning` notification and the turn remains successful. Hosts that omit
`OnWarning` retain quiet best-effort compression behavior.

Implementations supplied through `golem.Options.SessionStore` must adopt the
new `Save(context.Context, conversation.Conversation) (int64, error)` signature,
return the committed revision, and enforce the same atomic create/update checks
and protection across deletion. On error, return zero and leave storage unchanged;
after a successful commit, return success even if cancellation races afterward.
The runtime retains the returned revision between raw and compressed saves.
Firn's older `MemorySessionStore` must add CAS and return committed revisions
when upgrading its go-llm dependency; changing only its signature is insufficient.

Opening an existing database applies migration v5 through
`conversation_schema_version`. It preserves live revisions and all conversation
and search bytes, seeding the floor with `MAX(1, COALESCE(MAX(revision), 0))`.
Because released writers always insert revision 1, the seed blocks their
upserts and creates immediately, including on a fresh database. Earlier
schemas first receive v4's revision column. Revisions erased before v5 cannot be
recovered; discard pre-upgrade in-memory snapshots.

Upgrade and restart all processes writing a shared sessions database together.
The v5 insert trigger rejects revisions at or below the floor with
`conversation store upgraded (#542): upgrade go-llm/golem to write`.
v0.1.0/v0.2.0 unconditional upserts fail before their conflict update can
overwrite a live row, and v0.3.0 creates fail; v0.3.0 matching positive CAS
updates can still succeed. Legacy deletes also capture the deleted revision.
These triggers are compatibility guards, not protection against arbitrary SQL
or edits to revision metadata.

Conversation, memory, feedback, fingerprint, and provider routing-feedback
migration runners coordinate concurrent openers through
SQLite's write lock. Each step claims its version before running, then commits
the version row and schema changes together. A competing opener skips a step
already committed by another opener. Failed steps roll back while earlier
committed steps remain. Callers must configure `busy_timeout` on every connection
that may migrate (for example, with the DSN `_pragma=busy_timeout(5000)`); a zero
or expired timeout can still return a busy error. Cancellation takes effect
between statements: a claim already waiting on the write lock keeps waiting, up
to the busy timeout, before the canceled context is reported. Current-schema
opens require only reads; memory record signing initialization is separate and
may write. This coordination covers the migration runners. Caller setup,
including the initial `journal_mode=WAL` switch, must complete before racing the
runners, and `busy_timeout` does not cover that switch: it upgrades a read lock
to a write lock, and SQLite skips the busy handler on that upgrade, so a
racing opener fails at once with a busy error. A one-off PRAGMA on a `*sql.DB`
does not configure every pooled or replacement connection (`database/sql`
replaces a modernc connection after a context-cancelled statement run outside a
transaction); use the DSN or a connection hook for `busy_timeout`.
`provider.OpenSQLiteFeedbackStore`, `memory.OpenHardenedDB`, `transcript.Open`
and `rag.NewSQLiteStore` set `busy_timeout` in their DSN and retry the WAL
switch within it, so processes opening one new path at the same time all
succeed as long as each finishes within the busy timeout (or its context
deadline, if sooner).

For provider routing feedback, unversioned legacy tables still must pass the
existing column and CHECK-fingerprint validation. Validation, creation of
missing `idx_rfs_key_at` / `idx_rfs_key_kind` indexes, and the v1 version claim
share one transaction. Existing rows and indexes are retained; incompatible
legacy tables fail without a committed version claim. Already-versioned
schemas keep the read-only fast path and are not revalidated or repaired.

### Exposure record

Each conversation carries one exposure record, the `Exposure` field of
`conversation.Conversation`, that says whether outside content has entered it.
Its type is `conversation.Exposure`, the same type as `agent.Exposure`.
`Recorded` is true when a record exists, `Foreign` when content from outside the
conversation entered it, and `Unknown` when the origin of entered content could
not be determined. `First` is a short, content-free label of the
first exposing source, at most 128 bytes, such as `tool:<name>`, `consult` or
`history`. The record is metadata for the host: it is never sent to the model
and is not part of any prompt.

The zero value means "no record", and `Exposed()` treats it as exposed, never as
clean: a missing record, foreign content and unknown origin all read as exposed.

`golem.Runtime` reads the record at the start of each stateful turn, stores the
run's record with the turn in the same save as the content, and keeps it through
compaction. Exposure only grows within a conversation. `Runtime.ThreadExposure`
returns the record the next turn on a thread would start from: the stored
record, or a clean record for a well-formed thread ID with nothing stored.

A custom `golem.SessionStore` must carry `Conversation.Exposure` with the
content it describes, in the same atomic save. A store that drops the field is
safe, but every conversation that has history then reads as unknown. A store
that serializes the whole struct (JSON, for instance) carries it with no change.

A host that writes conversations itself must set `Exposure` from that run's
`agent.Result.Exposure` whenever it adds content to a stored conversation, or
clear it to the zero value. It must not save a loaded clean record over content
it did not track. A host that calls `agent.Orchestrator` directly passes the
stored record as `Request.PriorExposure`.

A turn with no thread ID is its own conversation; nothing is carried to the next
one.

Only a new conversation, or a conversation whose stored row was deleted, starts
clean. Clearing approval grants, compaction and summaries do not clear the
record. A failed delete or a failed resume leaves the record of the
still-active conversation in force.

Opening an existing database applies migration v6, which adds two nullable
columns (`exposure`, `exposure_revision`) and rewrites no row. Conversations
saved before this version have no record and read as unknown for the life of
that conversation. A conversation last written by an older binary also reads as
unknown, because its record is bound to the row revision it was saved with. This
has no visible effect until a host turns on a policy that reads the record.

The record describes what the runtime admitted. It is not a guarantee that
content is safe, and a writer that changes a conversation's messages by direct
SQL without advancing the row revision is outside what the record can detect.

### Strict approval

Strict approval suspends reusable approvals once a conversation is exposed.
Set `golem.Options.StrictApproval`, or `agent.Request.StrictApproval` when
calling `agent.Orchestrator` directly. While the conversation's exposure record
reads as exposed, a run that needs an approval, the post-write verifier's
included, does not consult grants or the approver's ordinary methods. It asks
the approver's `agent.FreshApprover` about that one call:

```go
ApproveFresh(ctx, call, preview, keyed, risk, exposure) (bool, error)
```

An approver that does not implement `FreshApprover` is denied without being
asked, so the run fails closed. An implementation must ask a person about
exactly this call, and must not consult, reuse or create any reusable grant.
The approval key is withheld, but withholding it is not what guarantees this;
the contract is. A yes approves this call only. `preview` is empty for a tool
that does not plan, so render `call` as well; `keyed` is display information
only.

`agent.ApprovalsSuspended(ctx)` reports whether the run `ctx` belongs to is
strict and exposed. A tool's `Invoke` receives such a context and can ask. A
nested run started with that context inherits the enclosing run's strictness
and shares its exposure record, even when its own runtime is not strict.

Only `delegate_code` and `dispatch` keep their own `ApprovalNever` and stay
unprompted. `golem.Runtime` fills `Request.StrictExempt` with their names on
every turn; a direct `agent.Orchestrator` caller lists them itself. Every
other tool is raised to approval, except plain reads. That includes
`agent_memory_create` and `agent_memory_promote`, which the approval floor
still exempts: once the conversation is exposed, `FreshApprover` is asked
about them with an empty preview, so render the call's arguments. In a clean
conversation they stay unprompted. `EffectivePermissions.StrictApproval`
reports the option.

A conversation that has history and no record, whether saved before this version
or by a `SessionStore` that drops the field, reads as unknown for its lifetime.
Under strict approval every consequential action in it needs a fresh approval.

## Native sandbox and declared toolchain roots

`tools.SandboxConfig` is the permission ceiling for a sandboxed exec runtime. Both `SandboxRuntimeSeatbelt` (macOS, #722) and `SandboxRuntimeBwrap` (Linux, #883) can run a toolchain that lives outside the workspace from folders the host declares. `ReadOnlyRoots`, `Env` and `TempEnv` work on both Seatbelt and Bubblewrap; `DeveloperDirectory` is macOS Seatbelt only (Bubblewrap refuses it with `ErrSandboxPolicy`). The host runtime refuses all four fields with `ErrSandboxPolicy`, as do the public constructors.

| Field | Platforms | Meaning |
|---|---|---|
| `ReadOnlyRoots []string` | Seatbelt, Bubblewrap | Canonical folders commands may read and run, never write. Under Bubblewrap a Unix socket inside one stays connectable even with network denied. |
| `DeveloperDirectory string` | Seatbelt only | `""` is off. Otherwise a canonical folder declared like a root; commands also get `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null` and `PYTHONDONTWRITEBYTECODE=1`, and construction runs the selection-link ownership check. |
| `Env []SandboxEnv` | Seatbelt, Bubblewrap | Variables from a closed table: `GOMODCACHE` (inside a declared root), `GOPROXY=off`, `GOTOOLCHAIN=local`, `GOFLAGS=-buildvcs=false`. Anything else is refused. |
| `TempEnv []string` | Seatbelt, Bubblewrap | Variables pointed into each command's private temp; `GOCACHE` becomes `<private temp>/gocache` (`/tmp/gocache` under Bubblewrap). |

Helpers:

- `SandboxConfig.Clone()` returns a copy that shares no slice with the original; copy before you keep or mutate a config.
- `SandboxConfig.EffectiveEnv(privateTemp)` returns, sorted, every `NAME=value` the backend adds. Pass `"<private temp>"` to display it; the preview and `golem.CommandPermissions.Env` use it.
- `tools.CanonicalToolchainRoot(path)` returns the canonical spelling (symlinks resolved, filesystem spelling) that a declared root must use. Pass the original path before building the config. The helper rejects any `..` component before cleaning or resolving symlinks. The config pins the resolved folder: retargeting the link you resolved changes nothing until you resolve again and rebuild, with a new key and approval. A root whose own path later becomes a link, or that disappears, fails the next construction.
- `tools.ActiveDeveloperDirectory(ctx)` (macOS) runs `xcode-select -p` with `DEVELOPER_DIR` removed, under a timeout, and returns the canonical standalone Command Line Tools directory. An Xcode bundle selection returns an error that wraps `ErrSandboxPolicy` and `errors.ErrUnsupported`.

`PATH` is not a field: a library host must put `GOROOT/bin` on its own process `PATH`, and `PATH` is refused in `Env`.

`golem.CommandPermissions` reports `ReadOnlyRoots`, `DeveloperDirectory` and `Env` for display.

The limits are the CLI's, stated in [Declared toolchain roots under Seatbelt](golem.md#declared-toolchain-roots-under-seatbelt): declared roots are paths, not guarded copies, so their contents are the host's responsibility and a process outside the library can change them; admission excludes specific credential and go-llm folders, which is not a proof that a declared folder holds nothing sensitive; and the developer-directory link check is not the confinement boundary, the declared and admitted folder is.

Seatbelt also lets each command read its approved program's own linked libraries (#923), one file each, under the limits in [Linked libraries under Seatbelt](golem.md#linked-libraries-under-seatbelt). Those limits know only the places the backend can name as writable by the model: the workspace, the source a scratch run was copied from and the temp base. A host whose agent can also write elsewhere during the same session (another tool, an MCP server) must treat a program written there as the model's: its load commands are read, and it can obtain any single-named Mach-O library for this CPU outside the excluded stores. The `SandboxConfig` doc comment says the same.

When a Seatbelt command's error output carries one of dyld's blocked-load markers, the tool result carries `tools.SeatbeltLoadBlockedNote` as a note line, and a receiver installed with `tools.WithSandboxNotice` gets the same fixed text, which names no path. A host can compare a notice to it exactly and print its own advice, as Golem does with `-sandbox-read-root`. A command can print the marker itself, so treat the note as a reason to look, not as proof the sandbox blocked a load.

## RAG Details

### Chunking

The code-aware chunker splits files at function/method/class boundaries for Go, Python, TypeScript, JavaScript, Rust, Java, and Ruby. Unknown file types fall back to a sliding window chunker.

```go
chunker := rag.NewCodeChunker(
    rag.WithMaxChunkSize(1500),
    rag.WithOverlap(200),
)
```

### Vector Store

SQLite-backed with brute-force cosine similarity search. Performant for codebases up to ~100k chunks (~50ms search). In-memory mode available for testing.

```go
// File-backed (production)
store, _ := rag.NewSQLiteStore("vectors.db")

// In-memory (testing)
store, _ := rag.NewSQLiteStore(":memory:")
```

### Indexing

- **Concurrent**: configurable worker pool (default: 4 workers) via `golang.org/x/sync/errgroup`
- **Atomic**: existing data is preserved if embedding fails mid-index
- **`.gitignore`-aware**: automatically loads root and nested `.gitignore` files (globs, `**` wildcards, directory-only rules). Note: negation patterns (`!`) cannot re-include files inside an ignored directory because the directory tree is skipped eagerly
- Configurable file extensions and exclusion patterns

```go
indexer.IndexDirectory(ctx, dir,
    rag.WithExtensions(".go", ".py", ".ts", ".md"),
    rag.WithExclude("node_modules", ".git", "vendor"),
    rag.WithConcurrency(8), // default: 4
)
```

## Ollama Client

### Options

```go
client := ollama.NewClient(
    ollama.WithBaseURL("http://localhost:11434"),  // default
    ollama.WithTimeout(5 * time.Minute),           // default
)
```

### Model Management

```go
models, _ := client.ListModels(ctx)
info, _ := client.ShowModel(ctx, "gemma4:31b")
client.PullModel(ctx, "qwen3:8b", func(status string, completed, total int64) {
    fmt.Printf("%s: %d/%d\n", status, completed, total)
})
```

## Inline Completion (FIM)

Fill-in-the-Middle completion for IDE integration with automatic context window management.

```go
import "github.com/kstruzzieri/go-llm/completion"

// cfg.FIM comes from the resolved model profile; the model must support
// native prefix+suffix FIM. See cmd/fim-smoke for the full registry wiring.
cfg, err := completion.ProviderConfigFromProfile(profile) // profile: *provider.ModelProfile
if err != nil {
    log.Fatal(err) // model does not support native FIM
}

prov, err := completion.NewProvider(client, "qwen3-coder-next", cfg)
if err != nil {
    log.Fatal(err)
}

req := completion.FIMRequest{
    Prefix:    "func fibonacci(n int) int {\n\t",
    Suffix:    "\n}",
    FilePath:  "math.go",
    MaxTokens: 128,
}

resp, err := prov.Complete(ctx, req)
if err != nil {
    log.Fatal(err)
}
fmt.Println(resp.Completion)

// Streaming variant
err = prov.CompleteStream(ctx, req, func(token string) error {
    fmt.Print(token)
    return nil
})
```

## Model Configuration

Load model settings from `models.json` with provider configs, role-based defaults, and fallback chains that resolve against available provider models.

`go-llm` does not hard-code a model roster — `models.json` is the sole source of truth. Substitute any model your configured provider can load by editing `models.json`; capabilities (chat / embedding / tool-call) are detected at runtime by `fingerprint/`. See [`docs/llm/`](llm/) for the reference lineup shipped by default and the full BYO guide.

Model entries may set static sampling defaults with `options`:

```json
"coding": {
  "name": "qwen3-coder-next:latest",
  "provider": "llamacpp",
  "type": "moe",
  "options": { "temperature": 0.15, "top_p": 0.9, "top_k": 40 }
}
```

Defaults are keyed by provider/model identity; roles that share the same model
must declare identical options. Explicit request values, including zero, win.
`top_k` is a llama.cpp/Ollama extension, so omit it for strict hosted OpenAI
endpoints that reject unknown request fields.

```go
import "github.com/kstruzzieri/go-llm/config"

cfg, _ := config.Default() // auto-discovers models.json; ./models.json may not use ${NAME} api_keys (key_reference_refused), name it in GO_LLM_CONFIG or use config.Load

// Simple lookup
model := cfg.ModelFor("chat") // e.g., "gemma4:31b"

// Resolve with fallback chain (checks which models are actually available)
resolved, _ := cfg.Resolve(ctx, client, "chat")
fmt.Printf("Using %s (fallback: %v)\n", resolved.Name, resolved.IsFallback)
```

### Auxiliary model defaults

`models.json` can optionally define side-task defaults for runtime helpers:
`summarize`, `route`, `rerank`, `verify`, `extract`, `approval`, and `vision`.
If one is omitted, go-llm falls back to existing defaults:

| Side task | Fallback defaults |
| --- | --- |
| `summarize` | `analysis`, then `chat` |
| `route` | `analysis`, then `chat` |
| `rerank` | `analysis`, then `chat` |
| `verify` | `analysis`, then `chat` |
| `extract` | `analysis`, then `chat` |
| `approval` | `agent`, then `chat` |
| `vision` | `chat` |

Explicit side-task defaults always win:

```json
{
  "defaults": {
    "chat": "general",
    "analysis": "general",
    "agent": "agent",
    "summarize": "lightweight"
  }
}
```

`ModelFor`, `Resolve`, `ResolveCandidates`, and `RoleFallbackChain` all apply
this fallback behavior. `ResolveAll` only enumerates defaults explicitly present
in `models.json`.

The `vision` slot is model selection only; image message payload support is
tracked separately.

The auxiliary use-case keys are exported as untyped string constants
(`config.UseCaseSummarize`, `config.UseCaseRerank`, and the rest), enumerated by
`config.SideTaskUseCases()`, and resolved to a model role by
`cfg.RoleForUseCase(useCase)` — the same fallback semantics, exposed for callers
that pick a side-task model without walking the full chain.

### Configuration projection (`configview` v1)

`configview.Build` produces a pure, I/O-free v1 JSON snapshot shared by `golem models -json`, the MCP `go-llm://configview/v1` resource, and UI hosts such as Firn IDE. Under the v1 extension policy, optional fields tagged `omitempty` may be added without breaking existing consumers; renaming, removing, or retyping a field requires v2.

Each entry in `providers[]` (`configview.ProviderSummary`) projects credential metadata without ever emitting a secret value:

- `has_key` (`bool`): whether the provider has a non-empty `api_key`.
- `key_source` (`string`, `omitempty`): form of the configured `api_key` — `"literal"` for a plain-text value or `"env_ref"` when expanded from one or more `${NAME}` environment references. Omitted when `has_key` is `false`.
- `key_ref_names` (`[]string`, `omitempty`): referenced environment variable names in reference order when `key_source` is `"env_ref"` (never their values). Omitted otherwise.

### Recording observed capability evidence from real runs

Hosts that invoke a provider directly (with or without a `provider.Router`, such as Firn's runtime) can record what completed or refused real chat runs prove into the shared capability evidence log (`fingerprint.OpenSharedStore`) via `provider.RecordObservedRun`:

```go
wrapped, getFinal := provider.Collect(onToken)
callErr := prov.ChatStream(ctx, req, wrapped)
final := getFinal()

// pc is the materialized effective config.ProviderConfig (post-URL-override
// and post-credential-resolution). It implements provider.ObservedProviderConfig
// directly; go-llm derives the canonical endpoint, adapter, and account HMAC
// internally and never stores prompt text, reply content, or raw keys.
_ = provider.RecordObservedRun(ctx, sharedStore.Log(), pc, model, req, &final, callErr)
```

On native Ollama, also pass the digest the model ran under: `provider.WithObservedDigest(profile.Digest)` (the `ModelProfile` a registry or `RoutePlan` gave you, or `ModelInfo.Digest` from the listing). A registry reads a model's evidence at the content digest its runtime reports, so rows filed under any other identity are never read for that model. Without the option the recorder uses the digest in the stored listing snapshot (`configio` refresh with `WithPublish`), and files the rows name-only when there is none. `openai-compat` models are name-only and need no digest.

`RecordObservedRun` sends zero network requests and follows the same reply contract as active streamed probes (`#735`):

- **Positive observations (`observed`, `real-run` v1):** A completed, usable reply (`callErr == nil`, `Done && !Partial`, with non-empty content, thinking, tool calls, or positive reported usage tokens) records `chat` `yes` (plus `stream` `yes` when `req.Stream` is true, `tool_call` `yes` with `DetailToolCalled` when `req.Stream` is true, tools were offered, and every emitted call is complete, `thinking` `yes` when thinking was enabled and the reply produced thinking text or reasoning tokens, and `sampling` `yes` when explicit wire sampling overrides were sent). A plain reply to a request that offered tools appends `chat`/`stream` and nothing for `tool_call`. Incomplete, partial, vacuous, or errored streams append nothing. Positive observations are throttled to at most one row per 24 hours per capability, except any answer that clears an active flag (dated at or before the observation) or supersedes a newer probe answer appends immediately. The throttle holds across concurrent calls in one process; two processes that share a store can each append once.
- **Refusal flags (`flag`, `run_refused`):** A refused request carrying HTTP `400` or `422` appends an unthrottled `run_refused` flag (with its `HTTPStatus`) on the capabilities the request actually used (`chat`, `stream`, streamed `tool_call`, enabled `thinking`, and explicit wire `sampling` — `RepeatPenalty` counts only for Ollama, as `openai-compat` omits it on the wire). It never records a `no`, and other 4xx/5xx/transport errors (including `401`, `403`, `404`, `429`) flag nothing. Active flags on canonical capabilities appear alongside every winning tier in `provider.ExplainEvidence` and `configview.ExplainCapabilities` (including explicit capability lists) until cleared by a newer definitive direct (`probe` or `observed`) answer; `sampling` is stored in `capability_evidence` and read via `fingerprint.ReadCapabilities` without altering `CanonicalCapabilityNames`.
- **Per-account `model_access`:** A completed usable run appends `answered` for the account derived from `pc` (skipped if `pc.APIKey` still contains an unexpanded `${...}` placeholder), throttled to once per 24 hours only while the newest row for that account and model is already `answered`. When the newest row is `refused` or absent, a success always appends immediately. A run's `403` or `404` writes no `model_access` row.

### Blocking configured credentials in tool calls

`cfg.SecretMatcher()` reports whether a string contains a credential the config
resolved: each provider's effective `api_key`, and each value a `${NAME}`
reference in an `api_key` resolved to, when at least eight bytes long. It is a
trusted host API; never expose it, or its answers, to a model. Loading a config
installs nothing. To block agent tool calls that carry one (#424), install
`interceptor.NewConfiguredSecrets(cfg.SecretMatcher())` on the orchestrator and
pass the same guard to `tools.NewDispatch`
(`github.com/kstruzzieri/go-llm/agent/tools`), which installs its interceptors
on every dispatched child:

```go
guard, err := interceptor.NewConfiguredSecrets(cfg.SecretMatcher())
if err != nil {
    return err
}
orch := agent.New(caller, agent.ContextManager{}, agent.WithInterceptors(guard))
dispatch, err := tools.NewDispatch(caller, agent.ContextManager{}, readTools, tools.DispatchLimits{}, guard)
```

The matcher is a snapshot of that config: build a new guard after reloading or
editing it. A config serialized and parsed again keeps its effective keys but
loses the resolved `${NAME}` components. A dispatched child run that ends in a
block by any `agent.SensitiveTextInterceptor`, whatever its name, or by the
`secrets` guard never falls back to its last message as its summary; that rule
is part of `NewDispatch` and needs no setting. `interceptor.SensitiveBlocked`
applies the same test to the errors a host's own runs return.

### Blocking configured credentials in outbound requests

To refuse an OpenAI-compatible request body that carries a configured
credential before it is sent (#424), install
`openaicompat.WithContentGuard(cfg.SecretMatcher())` on each client whose
destination is not loopback. Pass the same matcher value to
`interceptor.NewConfiguredSecrets`, so the clients and the tool-call guard
check one snapshot. The guard alone does not bind requests to the admitted
origin or refuse redirects, so a redirect could still carry a checked body
elsewhere. Build the client's `http.Client` with `provider.GuardHTTPClient`,
which does both. A guarded client sends a request only under a destination
capability its gate issued, so the host also admits each destination in a gate
and binds every request. `Install` replaces the gate's whole generation, so
collect every provider's destination and edges first, install them once, then
build the guarded clients:

```go
match := cfg.SecretMatcher() // the value given to NewConfiguredSecrets

// Every provider here is api_format openai-compat. Each needs an edge for every
// use case routed to it (agent.NewRouterModelCaller routes "agent") and one for
// model-refresh, which the model registry sends while the Router resolves
// candidates.
dests := make(map[string]provider.Destination, len(cfg.Providers))
var edges []provider.DestinationEdge
for name, pc := range cfg.Providers {
    dest, err := provider.NewDestination(name, pc.BaseURL)
    if err != nil {
        return err
    }
    dests[name] = dest
    edges = append(edges,
        provider.DestinationEdge{Purpose: "agent", Destination: dest},
        provider.DestinationEdge{Purpose: provider.DestinationPurposeModelRefresh, Destination: dest},
    )
}
manifest, err := provider.NewDestinationManifest(edges...)
if err != nil {
    return err
}
gate := provider.NewDestinationGate()
if err := gate.Install(provider.NewDestinationPolicy(manifest.Destinations()...), manifest); err != nil {
    return err
}

providers := provider.NewRegistry()
for name, pc := range cfg.Providers {
    dest := dests[name]
    timeout := pc.Timeout.Duration
    if timeout <= 0 {
        timeout = 5 * time.Minute // the default NewClient and Golem use; zero never times out
    }
    hc, err := provider.GuardHTTPClient(gate, dest, &http.Client{Timeout: timeout})
    if err != nil {
        return err
    }
    opts := []openaicompat.ClientOption{openaicompat.WithHTTPClient(hc), openaicompat.WithAPIKey(pc.APIKey)}
    if !dest.IsLocal() {
        opts = append(opts, openaicompat.WithContentGuard(match))
    }
    client := openaicompat.NewClient(pc.BaseURL, opts...)
    if err := providers.Register(openaicompat.NewProvider(client, openaicompat.WithProviderName(name))); err != nil {
        return err
    }
}

// The registry binds its own model-refresh and capability-probe traffic, and
// the Router binds each attempt to its use case and provider.
models, err := provider.NewModelRegistry(providers, nil, provider.WithModelRegistryDestinationGate(gate))
if err != nil {
    return err
}
router := provider.NewRouter(models, providers, provider.WithDestinationGate(gate))
```

`nil` is the optional fingerprint store. A registry that runs active
capability probes (`provider.WithCapabilityProber`) also needs a
`provider.DestinationPurposeCapabilityProbe` edge per provider, and a provider
with `slot_discovery` needs a `provider.DestinationPurposeSlotProbe` edge. A
call made without a Router binds its own capability first:
`ctx, err := gate.Bind(ctx, "agent", name)`. A request with no capability for
its edge is refused with `provider.ErrDestinationDenied`.

A refused request returns an error wrapping `provider.ErrContentDenied`, which
names neither the credential nor the URL. The router neither falls back to
another provider nor counts it against a circuit breaker, routing feedback
records no failure or latency against the model, and an agent run charges its
token budget nothing for the call. `interceptor.SensitiveBlocked` reports it,
so a dispatched child refused this way reports the fixed marker instead of its
last message. When a run's model
call is refused this way, the orchestrator replaces each copied field of
`Result.Messages` that an `agent.SensitiveTextInterceptor` in its chain matches
with `[...]` (a tool call's arguments become the JSON string `"[...]"`);
install the tool-call guard so that projection has a matcher.
Only `api_format: openai-compat` clients have this guard; native Ollama
clients do not. Headers are never inspected, so the client's own key still
authenticates. Golem wires this internally under `-interceptors`; the `golem`
package's automatic provider bootstrap does not, so a host that wants the check
builds its own clients this way.

## Parquet Export

Export vector store contents to Parquet format for ML pipeline interop.

```go
import "github.com/kstruzzieri/go-llm/rag/parquet"

info, _ := parquet.ExportVectorStore(ctx, store, "dataset.parquet",
    parquet.WithDType(parquet.Float32),
    parquet.WithSourcePattern("*.go"),
    parquet.WithModel("qwen3-embedding:8b"),
)
fmt.Printf("Exported %d rows (%d clean, %d flagged)\n",
    info.RowCount, info.Quality.CleanRows, info.Quality.FlaggedRows)
```

## Analysis

Domain-specific analysis helpers that leverage Ollama models.

```go
import "github.com/kstruzzieri/go-llm/analysis"

// Code review (optionally backed by RAG context)
reviewer, _ := analysis.NewCodeReviewer(client, retriever, "gemma4:31b")
review, _ := reviewer.Review(ctx, code, analysis.WithLanguage("go"))

// ML training metrics analysis
analyzer, _ := analysis.NewMetricsAnalyzer(client, "gemma4:31b")
insight, _ := analyzer.AnalyzeTraining(ctx, analysis.TrainingMetrics{
    Epoch: 10, Loss: 0.42, LearningRate: 1e-4,
})
```
