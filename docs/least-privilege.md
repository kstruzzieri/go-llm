# Least privilege roadmap

This roadmap extends the [zero-trust umbrella, #429](https://github.com/kstruzzieri/go-llm/issues/429), with operational controls and provenance-aware approval continuity. It separates the implementation baseline assessed on 2026-09-20 from planned work. Issue acceptance criteria own implementation details; this document records scope and dependencies.

The [Mnemoverse article on least privilege for AI agents](https://mnemoverse.com/docs/library/least-privilege-ai-agents) motivates the action boundary: restrict tools, resources, destinations and authority outside the model. An authorized read followed by an authorized send can still disclose data. The provenance work below adds approval evidence; it does not claim to infer intent or provide source-to-destination information-flow enforcement.

## Current boundaries

| Area | Shipped behavior | Limit |
|---|---|---|
| Tool execution | `golem.Options{}`, piped non-TTY REPL sessions, and headless `-p` remain fail-closed at the read-only **Inspect** Runtime Profile (#387): only the four workspace reads are mounted unless Trusted is selected. Bare interactive TTY `golem` defaults to **Runtime Profile `Trusted`** with **Permission Mode `ask`** (#944, [ADR 0003](adr/0003-golem-interactive-permission-modes-and-checkpoint-ownership.md)) so operators get approval-gated writes and commands out of the box with a lazy checkpoint lease and can switch `/mode plan\|ask\|edit\|auto` mid-session; `-runtime-profile inspect` (soft-deprecated alias `-profile inspect`) freezes the irreversible 4-read ceiling. Shared preparation, validation and approval run before invocation. See [Runtime profiles](#runtime-profiles-387). | Opting into exec or interactive Trusted permits host execution unless a native `-sandbox` (or `golem.Options.Sandbox`) confines it. Sanitized command environments do not restrict filesystem or network access. The executable, cwd and root are identity-checked before launch (#553), but launch is by pathname, not a pinned descriptor. |
| Agentflow subprocesses | Agentflow, its gates and its `git` calls receive a documented baseline plus operator-approved names (`-agentflow-env`); provider keys and other parent variables are dropped unless explicitly approved. | Environment narrowing only: gates keep host-user filesystem and network authority, and an approved value reaches every gate. |
| Golem's own `git` calls | Parallel-mode worktree operations and the git context snapshot receive a fixed baseline plus Golem's settings; provider keys and other parent variables never reach `git` or the hooks, filters and helpers it runs. | Environment narrowing only: repository hooks, filters and `core.fsmonitor` helpers still run as you with the baseline, `HOME` and your trusted global and system git config. |
| Native sandboxes | Seatbelt and Bubblewrap backends fail closed when explicitly selected but unavailable, with no host fallback. Trusted Golem sessions select one with `-sandbox seatbelt\|bwrap` and `-sandbox-network denied\|allowed` ([#576](https://github.com/kstruzzieri/go-llm/issues/576), [#580](https://github.com/kstruzzieri/go-llm/issues/580)) for foreground and background commands, scratch execution, post-write verification, and read-only-workspace `-mcp-stdio` subprocesses; library hosts use `golem.Options.Sandbox`. Sandbox policy participates in exec (`exec:v4:`, `exec-bg:v3:`, `exec-prefix:v2:`), `verify:v3:`, and v3 MCP stdio connection-pin identity. See [native command sandbox](golem.md#native-command-sandbox--sandbox). | Trusted stays host execution by default. Seatbelt has no memory/CPU quota, allows `hw.` `sysctl-read` only, and may deny loader, SDK, package or cache access outside its reviewed and explicitly declared `-sandbox-read-root` roots; Bubblewrap's `ip-denied` leaves pathname Unix sockets in the shared workspace or declared read-only roots reachable; `allowed` network is permission, not a connectivity guarantee; sandboxed `-mcp-stdio` servers get read-only workspace access only and stay running autonomously across turns for the session lifetime. `-sandbox` does not confine `/consult`, git-context helpers, `-mcp-http` servers (rejected under native sandboxes) or the external editor. |
| Interceptors | Always-on argument invariants, exec-class egress labels and native scoped-child refusal reporting in the Golem CLI (#575); optional deterministic injection/secret detectors, exact blocking of configured credentials in tool calls and in request bodies sent to non-loopback OpenAI-compatible providers (#424) and canary (`-interceptors`). In every configuration, `search` skips the read rule's credential files and scoped `dispatch` refuses protected directories (#627). Observation fencing is independent. | Content detectors and Secrets are off by default. Invariants are lexical checks on named tool arguments, not confinement. Labels and risk scores do not constrain network access or suspend grants. Library consumers opt in to interceptor installation, on the orchestrator and on `NewDispatch`. |
| Provider destinations | Model-provider requests made by config-driven Golem and the go-llm MCP server require admission for remote destinations; guarded transports check capabilities, origins and base paths and refuse redirects. Grants are revocable. | This provider boundary does not govern Golem's connections to external MCP tool servers, shell traffic, or consultant-process traffic. |
| MCP client | Workspace/alias catalog pins detect definition drift and bind keyed fingerprints of the stdio launch (resolved program path, symlink target, argv, working directory, environment policy, and under native sandboxes the v3 normalized sandbox policy) or the exact HTTP endpoint, checked before launch or contact (#578, #580); tools require approval, have bounded execution/output, and produce foreign observations. Stdio servers run in the workspace root with a documented baseline environment plus operator-named variables (`-mcp-env`), unconfined on `-sandbox host` or confined with read-only workspace access and private temp under `-sandbox seatbelt\|bwrap` (`golem mcp inspect` and `approve` accept the matching `-sandbox*` flags, and `permissions:`/`/status` disclose connected MCP posture including zero-tool servers); HTTP servers are pinned to one exact endpoint and every redirect is refused. | Same-path program updates, changed packages behind an unchanged launcher, and file or symlink swaps between check and launch are not detected. Relative and empty `PATH` entries are dropped from the server's `PATH` (a `PATH` with no absolute entry is omitted, leaving programs their own default search path), and on Windows the server always gets `NoDefaultCurrentDirectoryInExePath=1`, so bare names are not looked up in the workspace root first; but `PATH` values are not identity: a wrapper (`env`, `npx`, `uvx`, `sh -c`) or a script's `#!` interpreter binds only the launcher, and what it finds through the absolute `PATH` entries can change undetected. All admitted catalog tools are mounted unless the host selects exact tools per alias (`-mcp-tools`, #579); selection narrows exposure, not catalog verification. On `-sandbox host` local stdio servers keep host-user filesystem and network authority; under `-sandbox seatbelt\|bwrap` stdio servers are read-only on the workspace (`workspace=ro`), stay alive across turns where they can act autonomously within their sandbox between calls, inherit platform limits (Bubblewrap `ip-denied` pathname Unix sockets in the workspace or `-sandbox-read-root`; Seatbelt `hw.`-only `sysctl-read`, no memory/CPU quota, and explicit `-sandbox-read-root` required for external runtime packages/data), and are refused under `-strict-approval` with `-sandbox-network allowed` or alongside a `ScopeGuard`. A named `-mcp-env` variable's value still reaches that server, and `-mcp-http` remains rejected under native sandboxes and outside provider destination admission. |
| Grants | Exact `exec:v4:` / `exec-bg:v3:` grants and interactive TTY `exec-prefix:v2:` (`go test` allowlist) grants bind workspace root, cwd, resolved and canonical executable paths, verified OS file identity (Linux/Darwin), bounded SHA-256 executable content digest (256 MiB ceiling), environment, timeouts, and sandbox/network/scratch policy ([#1045](https://github.com/kstruzzieri/go-llm/issues/1045), [ADR 0006](adr/0006-golem-execution-grant-freshness-and-exact-file-grants.md)). Interactive TTY `write_file`/`edit_file` prompts also offer exact workspace-relative single-file session grants (`f`, opaque `file:v1:` key bound to canonical workspace root and verified canonical relative path, stripped by `golem`'s approval floor from all non-`WriteFile`/`EditFile` tools and suppressed whenever `ApprovalKey` is empty; [#1047](https://github.com/kstruzzieri/go-llm/issues/1047)), evaluated narrowest-first (`grant_file` -> `grant_all_edits` -> `mode_edit`/`mode_auto` -> prompt) and recorded under `"go-llm/mutation-approval/v2"` with a lazy transactional checkpoint schema v4->v5 bump on first `grant_file` write. A session Workspace Mutation Generation advances before every journaled Golem write (`write_file`, `edit_file`, `promote_artifact`, `/undo`, `/rewind`) and session reset (`/new`, `/clear`, successful `/resume`), invalidating exact command grants and failing stale launches closed (`workspace changed since approval; retry`); bounded `go test` prefix grants and exact-file grants survive tracked writes (while writes under an exact-file grant still advance the generation and recheck canonical target identity before `Invoke`). Post-write verification builds a per-invocation authorization snapshot (`verify:v3:`) and no longer offers a reusable verifier grant. Unmeasurable executables emit an empty key and prompt `[y/N]` with a fixed reason line (never auto-approved in `/mode auto`). `/auto-edits off` revokes only the blanket `all-edits` grant and reports remaining exact-file grants; `/grants` lists active session grants with stable IDs and scopes (`exact`, `exec-prefix`, `file`, `all-edits`), `/grants revoke <id>` revokes one grant, and `/grants clear` clears all session grants (and suppresses remembered TOFU destinations for the process). Session grants are strictly in-memory for the active session (cross-session persistence is deferred by [ADR 0006](adr/0006-golem-execution-grant-freshness-and-exact-file-grants.md) and tracked in [#1049](https://github.com/kstruzzieri/go-llm/issues/1049)). | Script and data-file changes made outside Golem's write tools (by an approved command, background job, MCP server, editor, or other host process), including `D1`/`D2`, remain an explicit residual owned by [#1048](https://github.com/kstruzzieri/go-llm/issues/1048). Globs, directory/subtree grants, TTLs, and use-count caps remain deferred. Under opt-in `-strict-approval`, once a conversation is exposed (outside content including network-allowed native command output under #819, unknown provenance, or a strong workspace detector hit with `-interceptors` under #820), reusable grants (`exact`, `exec-prefix`, `file`, and `all-edits`) are suspended and each write, edit, command, background start, verifier run and agent-memory write asks every time (or is denied headlessly); `delegate_code` and `dispatch` stay unprompted; without strict approval, reuse is unchanged. |
| Provenance and audit | Observation fences, project-context trust, signed mutation receipts, signed memory records and offline integrity checks. | Observation fences are model-facing wire conventions, not deterministic enforcement barriers. A signature is not authorization. Exposure continuity across save, summary and resume shipped with opt-in strict approval (#582, #583); complete policy-decision telemetry remains planned. |

Provider clients currently use fixed inference, embedding and model-listing paths. The article's Files API example is not a demonstrated Golem execution path. The destination guard itself does not restrict service operations within an admitted base path.

The per-user signing key identifies the author of receipts, not a separate upstream service principal. Provider API keys are configuration credentials; no task-scoped credential broker is present. `/consult` rebuilds its child environment and explicitly trusts vendor-process egress. Golem does not independently confine the consultant process; Codex's requested read-only sandbox is a vendor-runtime control, not whole-process isolation supplied by Golem. See [grant security](golem.md#grant-security-and-observation-fencing), [MCP trust](golem.md#external-mcp-catalog-trust), and [consult boundaries](consult.md).

## Runtime profiles (#387)

A runtime profile fixes what authority a `golem.Runtime` grants its model. It is chosen at construction, frozen, and cannot be widened by `Replace`, `ReplaceConfiguration` or a CLI command. The Go zero value is Inspect, so `golem.Options{}` is the narrowest profile.

| Capability | Inspect | Preview in this release | Trusted (host) |
|---|---|---|---|
| Owned `list`, `glob`, `search`, `read_file` | Yes, within the existing workspace read boundary | Construction rejected | Yes |
| Caller tools in `Options.Tools`, even those declaring only `Read` | Rejected | Rejected | Allowed within the frozen ceiling, each under the approval floor below |
| `write_file`, `edit_file` | Rejected | Rejected | Explicit mount (the CLI does it for interactive terminals) and existing approval |
| Foreground and background execution, process control | Rejected | Rejected | Explicit mount (the CLI does it for interactive terminals) and existing approvals; host runtime |
| Read-only Git tools (`git_status`, `git_diff`, `git_log`, `git_show`) | Rejected | Rejected | Host only, without approval; rejected with a native `Options.Sandbox` or a `ScopeGuard` |
| Scratch capture and promotion, post-write verification | Rejected | Rejected | Existing contracts; verification needs the REPL write opt-in |
| Retrieval, memory tools, MCP, delegate, dispatch | Rejected | Rejected | Existing explicit or automatic Trusted behavior and existing guards |

Preview is reserved for the staged-workspace runtime ([#388](https://github.com/kstruzzieri/go-llm/issues/388), [#389](https://github.com/kstruzzieri/go-llm/issues/389)). It has no factory, and selecting it fails with `ErrProfileUnavailable` (CLI: `Preview unavailable: staged-workspace runtime requires #388/#389`). An unknown profile value is an error, never an alias for Trusted. Trusted commands run on the host with the user's filesystem and network authority unless a native sandbox is selected (below), and a Trusted extension is trusted host code, not workspace-confined.

**Native Trusted ([#576](https://github.com/kstruzzieri/go-llm/issues/576), [#580](https://github.com/kstruzzieri/go-llm/issues/580)).** `Options.Sandbox` selects where a Trusted session's commands and sandboxed stdio MCP servers run. The zero value is the host and admits tools exactly as described below. A native runtime (`seatbelt` or `bwrap`) requires `ProfileTrusted`, else `ErrProfileIncompatible`, freezes `StrictApproval` before initial tool admission, and validates and freezes the sandbox policy at `New` before the workspace, any tool or the model is touched; a policy this host cannot honor fails `New` with an error wrapping `agenttools.ErrSandboxPolicy` and never falls back to host. A native session composes `mcpclient.IsSandboxedTool` (admitting concrete unexported `mcpclient` read-only-workspace stdio MCP adapters bound to the exact canonical session root and normalized `SandboxConfig`) with a single `agenttools.CheckSandboxBindings` check over all remaining extras (admitting only library-built workspace, command and scratch tools bound to the same root and policy), at `New`, `Replace` and `ReplaceConfiguration` alike, decided by concrete type and private provenance rather than name or declared effect. Sandboxed MCP tools retain `ApprovalAlways`, `OriginForeign` exposure provenance, and `Turn.ReadOnly` (`ReadOnlyTurnTools`) exclusion, and are rejected when `ScopeGuard` is installed or when `StrictApproval && Sandbox.AllowNetwork` (because a live MCP subprocess cannot narrow its network policy mid-session). Host stdio MCP, HTTP MCP, mismatched-policy MCP, opaque wrappers, retrieval, memory tools, delegate, dispatch and every other host extension remain rejected. The scratch identity is frozen at `New`. The orchestrator's verifier must be nil or an `agenttools.VerifierSlot` bound to the same root and policy, checked at `New`, at `ReplaceConfiguration` and at every turn start, where a mismatch fails the turn before any model call. The turn retains that validated verifier identity (including nil) across every callback and write batch; replacing the installed hook affects subsequent turns. A `ScopeGuard` binds only the runtime-owned read tools, never a subprocess: what a sandboxed command reads or writes is bounded by the backend alone. The CLI's `-sandbox` flags, backend limits and Seatbelt recovery are described in [native command sandbox](golem.md#native-command-sandbox--sandbox).

Post-write verification keys are `verify:v3:` for every runtime, host included, bound to the full normalized sandbox policy and the per-invocation prepared command (including descriptor-based executable identity and bounded SHA-256 digest; [#1045](https://github.com/kstruzzieri/go-llm/issues/1045), [ADR 0006](adr/0006-golem-execution-grant-freshness-and-exact-file-grants.md)). Post-write verification no longer offers a reusable session grant: every write batch with an armed verifier prompts `[y/N]` in `ask` mode, closing containment row V1 in the [containment registry](security/containment.md) (`verify:v3:` remains for Permission Mode `auto` on measurable verifiers).

**Admission.** `New`, `Replace` and `ReplaceConfiguration` validate the profile, the tools and the allowlist before any tool's `Effect`, `Plan` or `Invoke` runs and before model bootstrap; only `Spec` is read first, to check names and duplicates. A rejected request has no side effect. `Options.ToolAllowlist` is an exact, frozen, defensively copied ceiling: nil means the profile's whole universe, non-nil empty means no model tools, and a later replacement can never mount a tool outside it. It may name tools that are not mounted yet. It only removes tools: it constructs none and does not authenticate a tool that merely shares a name. A `dispatch` tool is rejected when a `ScopeGuard` is set, and is admitted under an allowlist only if the allowlist names all four reads and every other child tool the dispatch carries (an optional `retrieve`, reported by `Dispatch.ChildToolNames`), because its children are built outside the runtime and cannot be narrowed.

**Approval floor.** Trusted raises a floor under every extra tool: any tool, or tool plan, whose effect is not a plain `Read` and would otherwise run without approval is forced to `ApprovalAlways`, including one that asks for `ApprovalNever`. A stronger existing approval is kept. This covers library-built tools too, which leaves them unchanged because they already gate. Four library types, identified by concrete type and never by name or declared effect, keep `ApprovalNever`:

- `agent_memory_create` and `agent_memory_promote`, over the real memory store, write only the agent-memory database under `-agent-memory`'s own guards and their own provenance rules (the #387 decision: the floor does not add a prompt to them). [Strict approval](golem.md#strict-approval--strict-approval) does ask before them while a conversation is exposed.
- `delegate_code` and `dispatch` have a `Network` effect that is model-provider traffic under the existing destination admission, which is a host operation.

The floor exempts these library types; it does not constrain what the host injects into them. A host-supplied store or `AfterWrite` hook on the memory tools, or the model caller behind `delegate_code` and `dispatch`, is host code that runs without a prompt. The floor is a guardrail against a tool that declares `ApprovalNever` for itself, not a boundary against host code.

MCP tools are already `ApprovalAlways`. A nil approver denies approval-required calls, and a session grant stays an approval decision, never a profile bypass.

**Effective permissions.** `Runtime.EffectivePermissions()` returns a copied snapshot derived from admitted state, with no probe or provider I/O, and it works after `Close`. It reports the normalized `Profile`, the canonical `Root`, the sorted `Ceiling` (nil without an allowlist; a listed name may not be mounted), the mounted `Tools` in the order the model sees them, `Command` (`Runtime` is `n/a`, `host`, `seatbelt` or `bwrap`; `Network` is `n/a`, `unrestricted`, `denied`, `ip-denied` or `allowed`; the host `Warning`; and a native backend's `Limits`), `Scratch` (true when at least one library `run_command` or `start_command` is mounted and every one runs in a scratch snapshot) and `Verification` (`State` is `none`, `absent`, `disabled`, `armed` or `host-verifier`, with the canonical `Target` a verifier slot checks). Each tool carries its static effect class, the approval policy after the floor, and a `Provenance` of `runtime` (the four reads), `library` (built by `agent/tools`) or `host-extension` (any other caller tool, including verified `mcpclient` sandboxed stdio MCP adapters in native sessions). `Replace` and `ReplaceConfiguration` publish the tools and this snapshot together. The CLI renders it as the `permissions:` line on stderr under `-v` (outside AgentFlow `-plan` and `-goal` runs, adding `mcp=` posture entries for every connected MCP server even when zero tools are selected) and after a successful late mount, and `/status` shows it again from the current snapshot. Without `-v`, an interactive TTY REPL carries the part that matters most on Line 3 of its compact startup header in `Trusted` sessions (even in `-mode plan`, omitted in `Inspect` for a two-line header), and piped REPLs, `-v`, and `/status` show it in the golem section's `commands` row: it says where commands run (including `not sandboxed: commands run with your files and network` on the host). A `-p` run prints the same text as a `commands:` line on stderr whenever commands or a post-write verifier can run. AgentFlow `-plan` and `-goal` runs print neither the `commands:` line nor `permissions:`.

**Approval previews.** The text an approver sees is untrusted model output. `agent.SanitizePreview` runs at the shared approval boundary and for post-write verification previews: it renders terminal controls and format characters as visible escapes and keeps newlines, and diff headers quote paths that contain whitespace or control characters. The raw preview remains available to observers through `ToolCallEvent.Preview`. Containment row PV1 in the [containment registry](security/containment.md) executes this against the real `write_file` and `edit_file` producers and is declared contained.

**Interactive Permission Modes and Checkpoint Lease Ownership (#944, [ADR 0003](adr/0003-golem-interactive-permission-modes-and-checkpoint-ownership.md)).** The Go library (`golem.Options{}`), piped non-TTY REPL sessions, and headless `-p` invocations stay fail-closed at **Runtime Profile `Inspect`** (`mode: plan`), and mutating `-mode edit|auto` flags are rejected in `-p` and under `-runtime-profile inspect` (soft-deprecated alias `-profile inspect`). Bare interactive TTY `golem` defaults to **Runtime Profile `Trusted`** with **Permission Mode `ask`**, mounting workspace writes and commands behind per-action approval without acquiring the workspace checkpoint lease at startup. `-mode plan` on a TTY runs inside `Trusted` as a reversible read-only posture (`Turn.ReadOnly = true`, retaining workspace reads and Trusted-host read-only tools like `git_*` and `dispatch` while withholding writes, commands, `delegate_code`, and MCP), distinct from the irreversible `-runtime-profile inspect` ceiling.

Permission Mode is stored on the REPL session independently of `approvalGrants` and snapshotted per turn: `edit` auto-approves keyed workspace `write_file`/`edit_file` (leaving `verify_command`, `run_command`, and `start_command` prompted), `auto` adds keyed `run_command`/`start_command`/`verify_command` (requiring one explicit `[y/N]` confirmation whenever entering or starting `auto` on an unsandboxed host), and hard denials, exposed `-strict-approval` (`ApproveFresh`), `harnessFileCall` (empty approval key), `stop_command`, `promote_artifact`, and `mcp__*` are never bypassed. Mode-driven approvals render sanitized previews (`agent.SanitizePreview`), never mint grants, keep `ViaGrant = false` with dedicated mode-approval provenance (`ApprovalDecision.ViaMode` / `ApprovalMode` on tool records, events, traces, and telemetry), and reset `edit`/`auto` back to `ask` on `/new`, `/clear`, and successful `/resume`.

Checkpoint-store ownership separates write-tool mounting from exclusive flock acquisition while preserving one exclusive writer per workspace held until process exit: bare TTY `golem`, `-mode ask`, and `-mode plan` peek counts read-only (`sqlitedsn.Snapshot`) at startup and acquire the exclusive lease lazily post-approval / pre-mutation inside `checkpointJournal.Prepare` (or on `/undo` or `/rewind` confirmation), remaining retryable on contention; explicit `-allow-write`, `-mode edit|auto`, headless write `-allow-tool`, and live transitions into `/mode edit|auto` or `/allow-write` acquire eagerly and fail closed on contention. Under the D5 interrupted-undo gate, explicit `Turn.ReadOnly` (`plan`) turns remain allowed while mutating turns stay blocked until `/undo` resolves the interrupted rollback.

**Session-Only Bounded Command-Prefix Approvals (#944, #1045, ADR 0004, ADR 0006).** `agent.ToolPlan` carries an optional opaque `PrefixGrant *agent.ApprovalCandidate` (`exec-prefix:v2:`) emitted only by foreground `RunCommand.Plan` after executable resolution, descriptor-based executable measurement, strict-mode network narrowing, and scratch selection (`golem` strips `PrefixGrant` from any non-`*agenttools.RunCommand` tool at the approval floor, and `start_command`, `stop_command`, `verify_command`, `promote_artifact`, and `mcp__*` never emit or accept prefix grants). Eligibility uses a strict allowlisted grammar starting with workspace-local unit-test `go test` invocations against a measurable external `go` toolchain executable on platforms with verified OS file identity (refusing workspace-local binaries/symlinks, non-`go` targets, out-of-workspace patterns, `-tags`/`-mod`/`-bench*`, and escape flags such as `-exec`, `-toolexec`, `-o`, `-c`, `-overlay`, `-modfile`, `-work`, and `-C`) and binds canonical workspace root, cwd, resolved and canonical executable paths, verified OS file identity, bounded SHA-256 executable content digest, sanitized environment values, timeouts, and sandbox/network/scratch policy into the opaque key. Interactive TTY prompts offer `[y/s/p/N]` (with the legend stating that `p` runs changed workspace test code for the session, surviving Workspace Mutation Generation advances that invalidate exact `s`/`a` command grants) while keeping `a`/`always` as an exact-session compatibility alias; non-TTY sessions fail closed on `p`; exposed `-strict-approval` suspends prefix grants via `ApproveFresh` with `ViaGrant = false`; `/grants` lists active session grants with stable IDs, `exact`/`exec-prefix`/`file`/`all-edits` scope, and control-sanitized labels that show an exact grant's full command or canonical relative path with recognized secrets redacted, with targeted `/grants revoke <id>` (without triggering `/grants clear`'s process-local TOFU suppression); and `/new`, `/clear`, successful `/resume`, `/grants clear`, and exit discard all session grants. Cross-session persistence for command approvals remains deferred by [ADR 0006](adr/0006-golem-execution-grant-freshness-and-exact-file-grants.md) and tracked in [#1049](https://github.com/kstruzzieri/go-llm/issues/1049).

**Exact Workspace-Relative Single-File Session Grants (#1047, ADR 0006).** `agent.ToolPlan` carries an optional opaque `FileGrant *agent.ApprovalCandidate` (`file:v1:`) emitted only by library `*agenttools.WriteFile` and `*agenttools.EditFile` (stripped by `golem`'s approval floor from all other concrete types, including `promote_artifact` and caller tools, and suppressed at dispatch whenever `ApprovalKey` is empty). `FileGrant.Key` hashes NUL-separated labeled fields binding the versioned domain, the `write-edit` tool family, the canonical workspace root, and the verified canonical slash-normalized relative path from `resolvedWriteRel`; `Workspace.harnessKeyLost` re-verifies both grantability and the exact canonical file-grant key before `Invoke`, failing closed on symlink, directory, or case-spelling swaps. Interactive TTY prompts offer `[y/f/a/N]` (`y` once, `f` this exact file this session, `a` blanket `all-edits`), non-TTY/headless runs fail closed on `f`, and precedence runs narrowest-first (`grant_file` -> `grant_all_edits` -> `mode_edit`/`mode_auto` -> prompt). Initial `f` writes record v1 `"prompt"`, later grant-covered writes record v2 `"grant_file"` (`"go-llm/mutation-approval/v2"`) and lazily bump the workspace checkpoint store from schema v4 to v5 in the same transaction (one-way; stores that never use an exact-file grant stay v4), `/auto-edits off` preserves exact-file grants and reports the remaining count, `/changes` groups `grant_file` separately and reports unverified file-grant-approved changes separately from unverified blanket-approved changes, and exposed `-strict-approval` suspends exact-file grants via `ApproveFresh` (`ViaGrant = false`).

**Migration.** These behavior changes are deliberate and delete or rewrite no stored data:

- piped input and `-p` no longer mount retrieval, the embedding route or model memory tools (`/remember` is unchanged). An interactive terminal session is Trusted by default since #944, so it mounts all three, as well as approval-gated writes and commands; `-runtime-profile inspect` restores the four-read ceiling;
- `/allow-write` and `/allow-exec` are refused outside Trusted, so an Inspect session restarts with `-runtime-profile trusted` (or soft-deprecated alias `-profile trusted`) and the flag;
- `golem.Options.Tools` requires `Profile: golem.ProfileTrusted`, while `golem.Options{}` is Inspect (hosts such as Firn that pass no tools select `golem.ProfileInspect` explicitly when they update);
- non-library Trusted tools that mutate or use the network always prompt;
- preview headers quote paths with whitespace or controls.

Existing low-level `agent/tools` constructors stay source-compatible and make no claim about Golem profile safety.

## Workspace mutation boundary (#552)

On Linux and Darwin, Workspace writes, deletes and temporary cleanup act relative
to one validated parent directory descriptor. Root replacement and observed
component identity changes fail closed. `write_file`, `edit_file`, RAM undo and
checkpoint undo verify the expected content hash (and recorded mode when tracked)
through that same parent. A separate directory substituted at the old pathname
cannot inherit the earlier check. Conditional operations require content-read
permission; unconditional replacement/deletion does not.

The admitted directory remains authoritative for that operation even if another
process moves it outside the root or under a denied spelling. This is directory
capability confinement, not continuous pathname confinement or process isolation.
Overwrite/delete are not atomic compare-and-swap of the checked leaf or bytes:
a last-instant replacement entry may be replaced/unlinked, but the namespace
operation never follows its final symlink or removes a directory. Temporary
identity checks also have this final-check race. Foreign temp entries observed
before installation/cleanup are left alone; externally moved temps are not
searched for, and cleanup failures are returned with the original error.

Targets admitted absent use atomic no-replace installation, including legacy
unconditional `WriteFileAtomic` calls. Concurrent creation is refused; unsupported
no-replace operations fail closed without a plain-rename fallback. Existing
targets retain permission bits; new files use 0600. There is no stronger crash
durability promise or automatic stale-temp sweeping.

Existing names are checked against canonical on-disk spelling. On APFS the
spelling of a directory or single-link file is the stored name the filesystem
reports for the object the lookup reached, bound to that object's identity in
the same call; elsewhere, and for mount points, multiply-linked files and other
entry types, the parent directory is listed. Mount status comes from that same
reply, since APFS volume-group members can share a logical device ID. With a
ScopeGuard, unverifiable names under an unenumerable directory fail closed. Without a guard,
search-only parents remain usable. A missing name has no canonical spelling:
hosts reserving names must cover the filesystem's case/normalization-equivalent
spellings or conservatively restrict accepted names. Workspace imposes no global
normalization. Journals retain logical paths and do not follow directory renames;
checkpoint after-state failures retain pending intent and refuse success. Other
platforms keep the checked-path backend without these concurrent mutation
guarantees.

## Workspace read boundary (#613)

On Linux and Darwin, `read_file`, `search`, `glob`, `list`, scoped dispatch
construction and readers, the reads behind `write_file`/`edit_file` previews
and pre-apply re-reads, and the exported `ReadFileForUndo`,
`ReadFileWithModeForUndo` and `HashFileWithMode` bind the guard's decision to
what they return. After the guard allows a path and the file is opened or the
directory enumerated, the path is resolved again from the top-level workspace
root by name, never following a symlink in any component, and must reach the
object being read. The canonical workspace root is itself reached from `/`
without following symlinks, including in ancestors above the workspace.
Otherwise the read fails closed. The four read tools report
"path changed during access"; `write_file`, `edit_file` and the exported
helpers return the existing "file identity changed between stat and open".
When the workspace root is renamed away, replaced or turned into a symlink, or
a scoped child's path no longer reaches its pinned scope directory, a read in
progress reports `ErrRootReplaced` to Go callers, whose text adds the prefix
"workspace root replaced: ". Later calls on a top-level Workspace report
`ErrRootReplaced` only when another directory is at the root path; otherwise
they report the failed root lookup. When the root or scope path cannot be
looked up for another reason, such as lost search permission, the read fails
with that cause ("path is not accessible" from the read tools). A directory
that fails this check after enumeration aborts the walk or listing. `search`
skips a file that fails its own check, as it skips unreadable files, but aborts
when the root or scope path fails, even if the current file cannot be opened.
Scoped children verify from the top-level root, so a scope directory moved
after construction stops serving reads, even
when a symlink now leads to it. `list` rechecks its directory after the entry
guards, truncated listings included; `glob` rechecks the parent of each name it
returns after that name's guard.

These checks bind the directory being enumerated. Entry names and metadata
remain an enumeration snapshot: `list` can still show a directory renamed during
its own entry guard under its old name, though nothing is read through it.
`glob` binds each name to its parent at that name's check, not the result set
as a whole. This reverses #448's rule that a pinned directory or root keeps
serving reads after it moves; replacement content at the old name is still
never returned.

This is decision integrity, not adversary resistance. A process that can rename
can place content at an allowed name permanently, with no race needed, and hard
links already make a name unreliable provenance. The re-resolution is a
sequence of lookups, not an atomic snapshot: coordinated renames
interleaved with it can pass. Bytes are read after it, so an object may move
while being read. Case-only and normalization-only renames on case-insensitive
filesystems are not detected. Writes and deletes keep the mutation boundary
above. Other platforms open by checked path after the guard decides, add no
post-enumeration check, and keep their existing limits.

## Exec launch boundary (#553)

Exec approval covers argv, the resolved executable spelling, working directory,
canonical workspace root, sanitized environment values, timeout and the selected
sandbox/scratch policy. Each plan records filesystem identities for its
executable, cwd and workspace root and rechecks them before invocation. On Linux
and Darwin, scratch setup checks its source snapshot manifest against those
objects (the executable only when it is inside the workspace) before running in
the clone, and native sandbox preparation checks that the executable target it
resolves is the approved object.

These checks do not bind file bytes: an in-place rewrite keeps the identity.
They do not bind a script's interpreter, loader inputs or dependencies, or the
kernel's pathname resolution at launch; commands are started by pathname, so a
change after the final check can still alter what runs or where. Seatbelt
launches the approved spelling, which keeps invocation-name (`argv[0]`)
behavior, and that spelling is resolved again at launch; the result still runs
inside the profile. Session grants identify the command recipe, not file
identity, so a fresh plan may reuse a grant after a same-path update.

Concurrent same-UID host mutation remains an accepted residual. That covers
in-place rewrites, changes after validation, and changes to the scratch
reference or execution trees. Snapshot drift detection is not a point-in-time
coherence proof. Protection against these races requires a coordinated launch
redesign with [#484](https://github.com/kstruzzieri/go-llm/issues/484).

## Child capability and budget boundary (#449)

Dispatch selects only `read_file`, `search`, `glob`, `list` and optional
`retrieve`. Other parent tools, including write, exec, network, planning,
nested dispatch and MCP tools, are omitted. A selected canonical entry must
declare exactly Read, ApprovalNever and no PlanningTool interface; unsafe
selected entries fail construction. A child requesting an omitted tool receives
the ordinary unknown-tool denial. Installed implementations are trusted host
code: their Effect metadata must remain constant and truthful. This is not
process isolation, and the child's model transport and configured retrieval
backend can still use the network.

Scoped tasks retain #448's single pinned descendant directory, re-verified at
its path on every read (#613). Native readers must share one Workspace, and
every read must satisfy both the caller's guard and the selected subtree. Typed,
sanitized denials disclose neither denied contents nor private guard
diagnostics. Legacy string tasks remain unscoped. Separate tasks may select
different subtrees; a single child spanning disjoint roots is not implemented.
Scoped retrieval remains excluded and belongs to
[#554](https://github.com/kstruzzieri/go-llm/issues/554). #552's filesystem
boundaries remain unchanged.

With the parent reporter enabled (always in Golem since #575), actual scoped native-reader refusals contribute
to its run-level risk report as described in
[interceptors and secret detection](golem.md#interceptors-and-secret-detection).
A refusal is counted when the reader returns it, even if the child observation
is later rejected, canceled or discarded. Reporting requires the dispatch
envelope to reach parent inspection under the existing runtime lifecycle.
Hard-aborted dispatches publish no evidence; a dispatch deadline may return a
partial envelope. Parent results rejected or discarded before inspection
contribute none. Once inspection runs, later interceptor, observer or governor
rejection does not remove its findings. Cancellation during result draining
follows the existing behavior and can still allow later inspection. This is not
a complete access audit: no envelope means no parent evidence. Native metadata
is excluded from JSON and conversation history; output truncation does not erase
it. Filesystem enforcement is unchanged.

Every nested `Orchestrator.Run` using its caller's context inherits that run's
effective input ceiling, fixed generation cap and configured step cap. Smaller
child settings remain smaller; child steps do not decrement the parent's loop
steps. An unset input ceiling resolves to 8,192, so even an explicit larger child
route is attenuated to an unset parent's 8,192 ceiling. A terse parent output cap
can shorten child summaries. If intersection leaves a child's output reserve at
or above its inherited input ceiling, the child fails with ErrContextExhausted
before any model call rather than silently shrinking its generation cap.

When configuring a research child behind a terse parent, size the parent's input
and generation caps for the child's work too. For example, a parent
OutputReserve of 64 also limits a child's 1,024-token summary to 64, even with a
separate dispatch route. Use prompting for shorter parent answers when children
need more output capacity. In Golem, review `-input-ceiling` and
`-output-reserve` alongside `-dispatch-role`: a larger child route cannot raise
inherited capacities, and the parent limits must still fit its own model.

Generation uses positive OutputReserve, otherwise positive Options.NumPredict,
otherwise the fixed chat default (2,048) when any finite total allowance applies,
then intersects with the parent's cap. Dispatch keeps its 1,024 generation
default, six-step cap and 32,768-token local allowance. The generation cap never
shrinks to fit remaining credits. The fallback sets NumPredict without creating
an extra OutputReserve subtraction; normal assembly and pressure reporting use
static capacity.

A positive TotalTokens applies to the run's own inference and all descendants.
After normal context assembly and pre-inference callbacks, the runtime atomically
reserves the checked prompt estimate plus fixed generation allowance against
every finite ancestor. Concurrent siblings and repeated dispatch calls cannot
reserve the same credits. A request that does not fit stops with BudgetReached
before Chat, without extra compaction or a shorter output cap.

Settlement happens immediately after Chat, including errors and cancellation.
Consistent decomposed usage on a successful single-attempt call may refund
unused generation, but its prompt charge is at least the assembled estimate.
Total-only, missing, invalid, failed or known multi-attempt reports retain at
least the full reservation and larger safely known usage. Routing error
sentinels alone do not prove non-execution. Reported usage above the
reservation is fully charged. A prompt count above the estimate is expected
estimator error and does not stop the run by itself. Output beyond the fixed
generation cap, or excess that cannot be attributed to the prompt, is an overrun:
it stops the current run before its returned tool calls execute; accepted answer
text survives unless a safety check or actual error takes precedence.
Tool invocation rechecks the allowance after callbacks and before queued work
starts. If a nested run exhausts it, later tools cannot execute; already admitted
invocations may finish. Returned transcripts omit unexecuted tool calls. A
restraint-governor stop recorded in the same batch keeps its stop reason, and a
cancellation keeps precedence over the budget stop.

`Result.Usage` remains the raw usage of that run's recorded steps.
`Result.DescendantUsage` separately snapshots valid reported descendant usage,
including known failed-call usage, once per model call. Neither field fabricates
reported tokens from admission estimates. Golem's footer and machine output keep
their existing meaning. A run seals its scope and cancels its context on return:
late nested admission fails even through context.WithoutCancel. Admitted calls
still settle, but returned Results do not change; hosts must join nested work
for complete telemetry.

TotalTokens zero adds no local allowance. **Golem currently supplies no finite
parent TotalTokens; #449 introduces no new aggregate Golem spend pool.** Its
configured product remains four dispatch invocations × four children × 32,768 =
524,288 admission credits, with per-child admission replacing the older
post-call-only checks. Standalone Dispatch.Invoke has independent child limits,
without an inferred parent or cross-invocation pool.

These are logical admission credits, not exact billing tokens. The default
prompt estimate is approximate, providers must honor generation caps and report
usage truthfully, and internal router retries/fallbacks do not expose complete
per-attempt usage. Direct Chat calls outside Orchestrator—such as delegate_code,
custom compactor inference or retrieval-internal inference—are not metered here.
All nested Runs in tools, observers and interceptors inherit the supplied
context; trusted host code can deliberately start an independent context.

## ZT-700: operational least privilege and observability

This workstream belongs to [#429](https://github.com/kstruzzieri/go-llm/issues/429). It connects existing controls and makes effective authority and decisions inspectable.

| Work | Priority | Provisional points | Scope and acceptance boundary |
|---|---|---|---|
| [#575](https://github.com/kstruzzieri/go-llm/issues/575) — default deterministic tool guards | P1 | 2–3 | Install argument invariants and egress labels by default. Specify compatibility for `-interceptors`, startup reporting and machine output; preserve the existing canary behavior. Invariants enforce argument denials; egress labels inform previews/telemetry and neither authorize calls nor prove they are offline. |
| [#576](https://github.com/kstruzzieri/go-llm/issues/576) — native sandbox selection | P1 | 5–8 | Shipped: `-sandbox seatbelt\|bwrap` and `-sandbox-network denied\|allowed` (and `golem.Options.Sandbox`) run a Trusted session's foreground and background commands, scratch execution and post-write verification under one frozen native policy. An unavailable backend fails closed at startup with no host fallback. Verification keys are `verify:v3:` (updated from `verify:v2` in [#1045](https://github.com/kstruzzieri/go-llm/issues/1045)), bound to the full sandbox policy and the per-invocation prepared command without offering a reusable verifier grant. Golem's own startup and late-mount paths are tested under real Seatbelt and Bubblewrap by non-race CI steps only; no race job runs them. |
| [#577](https://github.com/kstruzzieri/go-llm/issues/577) — Agentflow environment allowlist | P1 | 2–3 | Shipped: Agentflow children get a documented baseline plus `-agentflow-env` names; sentinel secrets are proven absent from Agentflow and executed gates, in installed and source modes, by a pinned real-Agentflow CI job. |
| [#578](https://github.com/kstruzzieri/go-llm/issues/578) — MCP connection and environment boundaries | P1 | 5 | Shipped: stdio servers get a documented baseline plus `-mcp-env` names and run in the workspace root; HTTP endpoints are bound exactly, with every redirect refused, for handshake, discovery, calls and cleanup. Environment allowlists limit inherited-secret exposure, not filesystem or network authority; local MCP retains host-user authority without an explicitly selected sandbox from [#580](https://github.com/kstruzzieri/go-llm/issues/580). Pin identity is amended: each workspace/alias pin now also binds keyed fingerprints of the connection (launch or endpoint), checked before launch, and pins from earlier versions need one re-approval. |
| [#579](https://github.com/kstruzzieri/go-llm/issues/579) — per-server MCP tool selection | P1 | 3 | Exact tool allowlists affect advertisement and invocation. Preserve full-catalog drift checks and existing mandatory MCP approval. |
| [#580](https://github.com/kstruzzieri/go-llm/issues/580) — local MCP subprocess confinement | P2 | 8, provisional | Shipped: `agent/tools.StdioProcessLauncher`, `mcpclient.Server.WithSandbox` + v3 connection pins + `mcpclient.IsSandboxedTool`, `golem` native runtime admission (`IsSandboxedTool` composed with single-call `CheckSandboxBindings`, rejecting `ScopeGuard` and `StrictApproval && Sandbox.AllowNetwork`), and `cmd/golem` `-mcp-stdio` admission under `-sandbox seatbelt\|bwrap` with matching `golem mcp inspect`/`approve` sandbox flags and `permissions:`/`/status` disclosure (including zero-tool connected servers and `unconfined` host labeling). Enforced end-to-end without skips by non-race and `-race` macOS Seatbelt and Linux Bubblewrap CI gates. |

[#576](https://github.com/kstruzzieri/go-llm/issues/576) requires a documented contract amendment coordinated with [runtime profiles, #387](https://github.com/kstruzzieri/go-llm/issues/387): **Trusted remains host execution by default**, with an explicit optional native sandbox and honest effective-permissions reporting. It adds no fourth profile and does not redefine Preview's Docker isolation. Runtime selection must apply equally to verification; wiring exec tools alone is insufficient. Trusted names the operator's trust in host authority, not isolation; the effective-runtime display must say when execution is on the unsandboxed host. Changing that default requires native-toolchain compatibility evidence and a separate runtime-contract decision.

Existing work is reused, not refiled:

- [#420](https://github.com/kstruzzieri/go-llm/issues/420) ([ADR 0006](adr/0006-golem-execution-grant-freshness-and-exact-file-grants.md)) locks execution grant freshness (executable identity + bounded digest across grants, session-owned workspace mutation generation, and per-invocation verifier snapshots with no reusable verifier grant), exact workspace-relative file grants, and `"go-llm/mutation-approval/v2"` (`grant_file`) with a checkpoint schema v5 bump on first use. Script and data-file changes made outside Golem's write tools, `D1`/`D2` included, are an explicit residual handed to [#1048](https://github.com/kstruzzieri/go-llm/issues/1048). Globs, directory grants, TTLs, use-count caps, and cross-session grant persistence remain deferred.
- [#406](https://github.com/kstruzzieri/go-llm/issues/406) owns MCP child lifecycle cleanup; coordinate it with [#578](https://github.com/kstruzzieri/go-llm/issues/578) and [#580](https://github.com/kstruzzieri/go-llm/issues/580). Environment filtering alone is not confinement.
- [#428](https://github.com/kstruzzieri/go-llm/issues/428) owns inbound MCP HTTP authentication, distinct from the outbound MCP-client boundary. Shipped as optional: one shared bearer token (`mcp.WithHTTPBearerToken`; `GO_LLM_MCP_TOKEN` in `go-llm-mcp`) gates every HTTP request that reaches the MCP handler. It carries no per-user identity and grants no new tool permissions, and TLS without a token stays unauthenticated.
- [#449](https://github.com/kstruzzieri/go-llm/issues/449), [#552](https://github.com/kstruzzieri/go-llm/issues/552), and [#433](https://github.com/kstruzzieri/go-llm/issues/433) retain child capability attenuation, write/delete pathname hardening, and streamed ANSI sanitization respectively.
- [#517](https://github.com/kstruzzieri/go-llm/issues/517) retains the default-on decision for model-visible detectors and secret screening, with quality/false-positive evidence. [#575](https://github.com/kstruzzieri/go-llm/issues/575) is a separately scoped change; it does not silently change all interceptor defaults.
- [#424](https://github.com/kstruzzieri/go-llm/issues/424) delivers exact blocking of configured credentials in two changes, both done. Tool arguments: with `-interceptors`, Golem's `configured_secrets` guard blocks a tool call whose arguments or metadata carry a resolved `api_key` value of at least eight bytes, before the response is published, planned, approved or run, for the agent and dispatch children. Outbound request content: with the same flag and the same set, Golem refuses, before anything is sent, a chat, completion or embedding request body bound for a non-loopback OpenAI-compatible provider that carries one, with no fallback to another provider. Loopback providers are exempt, and the provider's own `Authorization` header is never inspected. Only Golem's opted-in clients participate: the MCP server, the `golem` library's automatic provider bootstrap, `golem index` and `golem source`, `llm-bench`, native Ollama clients (including an Ollama provider at a remote address) and independently built providers are not covered; library hosts install the client guard themselves. Pattern detection and canaries do not cover a credential of arbitrary shape.

Backlog consolidation closes [#425](https://github.com/kstruzzieri/go-llm/issues/425) in favor of shipped [#448](https://github.com/kstruzzieri/go-llm/issues/448) plus remaining caller-policy/ceiling decisions in [#449](https://github.com/kstruzzieri/go-llm/issues/449) and scoped retrieval in [#554](https://github.com/kstruzzieri/go-llm/issues/554). [#426](https://github.com/kstruzzieri/go-llm/issues/426) and [#427](https://github.com/kstruzzieri/go-llm/issues/427) transfer their complete remaining acceptance to [#452](https://github.com/kstruzzieri/go-llm/issues/452), reusing [#451](https://github.com/kstruzzieri/go-llm/issues/451). These closures transfer ownership; they do not claim all original work has shipped.

The observability cluster remains six individually scoped issues: [#519](https://github.com/kstruzzieri/go-llm/issues/519) interceptor findings in telemetry, [#518](https://github.com/kstruzzieri/go-llm/issues/518) headless risk/blocked outcomes, [#506](https://github.com/kstruzzieri/go-llm/issues/506) rejected-tool events, [#393](https://github.com/kstruzzieri/go-llm/issues/393) tool arguments in events, [#521](https://github.com/kstruzzieri/go-llm/issues/521) active interceptor-chain visibility, and [#412](https://github.com/kstruzzieri/go-llm/issues/412) grant labels. Each needs explicit field, sanitization and compatibility decisions. This is not a blanket promise that arbitrary content can be logged safely; size each issue after confirming its scope.

## ZT-800: provenance and approval continuity

[#581](https://github.com/kstruzzieri/go-llm/issues/581) tracks continuity of exposure information and the authority it affects. It does not label generated text as confidential or claim data-loss prevention. Its three child items shipped as pull requests, and the acceptance decision is recorded in [strict-mode-decision.md](security/strict-mode-decision.md): strict approval stays opt-in.

Opt-in `-strict-approval` suspends reusable approvals once a conversation is exposed to foreign content, its origin is unknown, or—with `-interceptors` also enabled—an admitted workspace observation carries a strong detector hit (#820). Golem records outside content and unknown origins for every conversation whether or not `-strict-approval` is set (strong workspace hits are recorded only when both flags are on), and the record survives saves, summaries and resume; history with no valid record is unknown. Exposure only grows: compaction, quarantine summaries, one-time approvals and `/grants clear` do not clear it, and only a successful `/new` or `/clear`, or `-fresh`, starts a fresh conversation (see [What starts fresh](golem.md#strict-approval--strict-approval); `/resume <id>` takes that conversation's own record). Strict approval stays opt-in and there is no declassification mechanism. On a native sandbox with `-sandbox-network allowed`, an exposed conversation's commands also run with network denied.

What exposes a conversation, and where that can happen today, are the reach tables in [docs/golem.md](golem.md#what-exposes-a-conversation). The limits:

- Workspace files, host command output (including a page a command such as `curl` fetches), network-denied command output and verifier output expose a conversation only when both `-strict-approval` and `-interceptors` are enabled and an admitted observation carries a qualifying strong detector tag (#820). Weak phrases, zero-width characters, argument-only findings and blocked results do not expose it, and earlier turns are not retroactively scanned. A command result always exposes the conversation as foreign when Seatbelt or bwrap allowed network at launch (#819).
- A live host MCP session runs unsandboxed and is never network-narrowed, while a native sandbox refuses `-mcp-http` and refuses `-mcp-stdio` whenever `-strict-approval` is combined with `-sandbox-network allowed` (admitting native `-mcp-stdio` under `-strict-approval` only when `-sandbox-network` is `denied` from startup). In the CLI, native command network narrowing follows exposure from a network-allowed command result (#819), a network-denied native MCP result (#580), a strong workspace hit with both flags (#820), accepted `/consult` advice or a resumed exposed or legacy conversation.
- A background job that is already running keeps its network, and a command approved while the conversation was clean runs as approved.
- On bwrap, pathname Unix sockets inside the workspace stay reachable from a narrowed command.
- Recalled memory records and files an exposed conversation wrote do not inherit that exposure record; later clean conversations read them as workspace content under the same workspace detector rule.
- Strict approval governs actions, not what reaches the model: once a conversation is exposed, its content still goes to the configured model provider, hosted or local, on every later turn.

The workflow evaluation is recorded in [strict-mode-evaluation.md](security/strict-mode-evaluation.md), generated from scripted runs, and [strict-mode-decision.md](security/strict-mode-decision.md), which holds the native-sandbox leg, the local-model pass, the limits and the acceptance decision.

| Work | Status | Scope |
|---|---|---|
| [#582](https://github.com/kstruzzieri/go-llm/issues/582) — runtime exposure state | Shipped, PR #780 | Host-assigned exposure state across ingress and child results; model or tool text cannot promote itself to trusted; unknown and mixed inputs are defined. |
| [#583](https://github.com/kstruzzieri/go-llm/issues/583) — persistence and summary continuity | Shipped, PR #804 | Exposure preserved through saved and resumed sessions, compaction and summaries; legacy records are unknown, not trusted. |
| [#584](https://github.com/kstruzzieri/go-llm/issues/584) — suspend reusable grants after exposure | Shipped, PRs #806, #811 and #815; accepted as opt-in (see the decision record) | Strict mode requires fresh approval for exec, verifier and write actions after foreign or unknown exposure, covering automatic edit grants and reusable exec and verifier grants. Exec egress labels are not an enforcement classifier. MCP already required approval. |
| [#585](https://github.com/kstruzzieri/go-llm/issues/585) — source-to-destination policy discovery | P3, deferred | Start discovery when a concrete confidentiality requirement or demonstrated residual gap justifies it. Split any proposed implementation before sizing; no export-control feature is committed here. |

Strict mode stays opt-in; there is no scheduled automatic default flip, and a default change needs its own regression and workflow evidence. Reuse [#434](https://github.com/kstruzzieri/go-llm/issues/434) quarantined ingestion, [#435](https://github.com/kstruzzieri/go-llm/issues/435) retrieval screening, [#471](https://github.com/kstruzzieri/go-llm/issues/471) memory-promotion approval, and [#452](https://github.com/kstruzzieri/go-llm/issues/452) adversarial regression cases for future work.

## Dependency order and release scope

1. Start the bounded operational work: [#575](https://github.com/kstruzzieri/go-llm/issues/575), [#577](https://github.com/kstruzzieri/go-llm/issues/577), [#578](https://github.com/kstruzzieri/go-llm/issues/578), and [#579](https://github.com/kstruzzieri/go-llm/issues/579). Coordinate [#576](https://github.com/kstruzzieri/go-llm/issues/576) with [#387](https://github.com/kstruzzieri/go-llm/issues/387)'s contract/reporting and verification approval identity; preserve existing [#449](https://github.com/kstruzzieri/go-llm/issues/449)/[#552](https://github.com/kstruzzieri/go-llm/issues/552)/[#433](https://github.com/kstruzzieri/go-llm/issues/433) hardening scope.
2. Narrow grants with [#420](https://github.com/kstruzzieri/go-llm/issues/420) and complete the individually sized observability issues. Develop [#580](https://github.com/kstruzzieri/go-llm/issues/580) against its own stdio launch seam, coordinated with [#578](https://github.com/kstruzzieri/go-llm/issues/578) and [#406](https://github.com/kstruzzieri/go-llm/issues/406).
3. [#582](https://github.com/kstruzzieri/go-llm/issues/582), [#583](https://github.com/kstruzzieri/go-llm/issues/583) and [#584](https://github.com/kstruzzieri/go-llm/issues/584) shipped as opt-in strict approval, with both continuity layers and regression evidence; the acceptance decision is recorded in [strict-mode-decision.md](security/strict-mode-decision.md). Feed remaining demonstrated gaps into deferred [#585](https://github.com/kstruzzieri/go-llm/issues/585) discovery.

Points are provisional relative complexity, not engineer-day conversions. There is no inferred velocity, delivery date or fixed aggregate commitment. The v0.8.0 milestone's date is a release target, not an estimate derived from these points. The [release roadmap](../README.md#roadmap) records milestone scope; new work here has no release commitment until explicitly assigned. Priority is not a release assignment; placement is a separate capacity decision. The 2026-09-30 re-plan assigned the step 1 work ([#575](https://github.com/kstruzzieri/go-llm/issues/575), [#577](https://github.com/kstruzzieri/go-llm/issues/577), [#578](https://github.com/kstruzzieri/go-llm/issues/578), [#579](https://github.com/kstruzzieri/go-llm/issues/579), with [#576](https://github.com/kstruzzieri/go-llm/issues/576) as a stretch item) to v0.5.0 and [#582](https://github.com/kstruzzieri/go-llm/issues/582)–[#584](https://github.com/kstruzzieri/go-llm/issues/584) to the v0.6.0 outline. At the v0.5.0 stamp, [#576](https://github.com/kstruzzieri/go-llm/issues/576) moved to v0.6.0 with the other v0.5.0 stretch items. The 2026-10-27 v0.6.0 freeze ships [#576](https://github.com/kstruzzieri/go-llm/issues/576), [#387](https://github.com/kstruzzieri/go-llm/issues/387), [#424](https://github.com/kstruzzieri/go-llm/issues/424) (both its tool-argument and outbound-content slices) and [#428](https://github.com/kstruzzieri/go-llm/issues/428), and [#582](https://github.com/kstruzzieri/go-llm/issues/582)–[#584](https://github.com/kstruzzieri/go-llm/issues/584) moved to the v0.7.0 outline under coordinating epic [#581](https://github.com/kstruzzieri/go-llm/issues/581). The 2026-11-04 v0.7.0 freeze ships the prompt-caching, Abacus usage and AgentFlow work already landed, and [#582](https://github.com/kstruzzieri/go-llm/issues/582)–[#584](https://github.com/kstruzzieri/go-llm/issues/584) moved to the v0.8.0 outline. The 2026-11-06 v0.8.0 freeze makes [#582](https://github.com/kstruzzieri/go-llm/issues/582)–[#584](https://github.com/kstruzzieri/go-llm/issues/584) required for that release and returns [#434](https://github.com/kstruzzieri/go-llm/issues/434) and [#435](https://github.com/kstruzzieri/go-llm/issues/435) to unassigned. [#584](https://github.com/kstruzzieri/go-llm/issues/584) may be developed against the [#582](https://github.com/kstruzzieri/go-llm/issues/582) runtime contract but ships only with both continuity layers. On 2026-11-07 the cutoff was removed: v0.8.0 tags once every required item lands, and the security fixes come first ([#776](https://github.com/kstruzzieri/go-llm/issues/776), [#712](https://github.com/kstruzzieri/go-llm/issues/712), [#725](https://github.com/kstruzzieri/go-llm/issues/725), [#721](https://github.com/kstruzzieri/go-llm/issues/721), [#777](https://github.com/kstruzzieri/go-llm/issues/777)). [#777](https://github.com/kstruzzieri/go-llm/issues/777) takes the exec-output credential-path section out of [#420](https://github.com/kstruzzieri/go-llm/issues/420); the rest of [#420](https://github.com/kstruzzieri/go-llm/issues/420) and the observability issues stay unassigned.

A policy service, JIT credential broker or sender-constrained OAuth is deferred until a concrete consumer/integration needs it and supports the corresponding upstream scopes and token lifecycle. Reuse the current deterministic enforcement seams first. Local wrappers cannot manufacture upstream authorization restrictions.
