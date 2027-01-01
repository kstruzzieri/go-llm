---
status: accepted
date: 2027-01-01
---

# Golem execution grant freshness and exact-file grants

Golem hardens session-scoped approval reuse for `#420`. Two independent mechanisms decide whether a command grant is still fresh. Post-write verification stops offering a reusable grant. Write approvals gain a grant for one exact workspace-relative file. Changes that Golem's write tools do not make, to scripts or to data files, stay an explicit residual owned by `#1048`. Exact-file grants are recorded under a new `"go-llm/mutation-approval/v2"` record, and a checkpoint store that holds one moves to schema v5. `"go-llm/mutation-receipt/v1"` is untouched.

## Context

Prior ADRs established Golem's session-scoped approval foundation:

- [ADR 0003](0003-golem-interactive-permission-modes-and-checkpoint-ownership.md) separated Runtime Profiles (`Inspect`/`Trusted`) from Permission Modes (`plan`/`ask`/`edit`/`auto`) and kept mode auto-approvals distinct from session grants.
- [ADR 0004](0004-golem-destination-trust-persistence-and-session-scoped-command-approvals.md) kept command approvals in memory for one session, introduced opaque `exec-prefix:v1:` grants for allowlisted `go test` invocations, and deferred cross-session persistence until `#420` defines freshness and lifetime rules.
- [ADR 0005](0005-golem-signed-approval-decision-ledger-and-write-provenance.md) added always-on signed write-approval provenance (`"go-llm/mutation-approval/v1"`) with a closed 7-value `approval_mode` enum stored in `checkpointSchemaVersion` v4 alongside untouched `"go-llm/mutation-receipt/v1"` records.

Four gaps remain in `#420`:

1. **Stale execution grant reuse (`X3`, `X4`, `V1`, `B1`):** Structural command keys (`exec:v3:`, `exec-bg:v2:`, `verify:v2:`) hash the resolved executable path string, not its canonical target, OS file identity or bytes, and never invalidate when Golem edits workspace scripts (`build.sh`, `tests.sh`, `job.sh`). `recheckExecPlan` compares `os.SameFile` only against the current `Plan`, so a replacement binary at the same path (`X4`) or an in-place rewrite reuses an older grant. `VerifyCommand` prepares once at construction and `VerifierSlot.Verify` approves outside `Orchestrator` dispatch (`V1`).
2. **Changes made outside Golem's write tools (`D1`, `D2`):** A host process can overwrite a data file (`report.txt`) read by an unchanged script (`bash export.sh report.txt <sink>`) without calling a Golem write tool. The same is true of a script rewritten by a command or an editor.
3. **Coarse write grants:** Interactive write prompts offer `y` (once) or `a` (blanket `all-edits` across the workspace). Editing one file repeatedly means answering every time or granting the whole workspace.
4. **Provenance compatibility:** Exact-file grants need truthful write-approval provenance without changing ADR 0005's closed v1 enum or mislabeling a scoped grant as `grant_all_edits` or `prompt`.

## Decision

### 1. Two freshness mechanisms for execution grants (`X3`, `X4`, `V1`, `B1`)

Both mechanisms must hold for a session grant to cover a `run_command` or `start_command` call.

They govern **session grants only**. Permission Mode `auto`, headless `-allow-tool` and AgentFlow task opt-ins authorize by tool and hold no grant that could go stale, so Mechanism B's invalidation does not apply to them: an operator who chooses one has accepted that changed workspace code runs without a prompt. The pre-launch checks in 1a and 1b still run on every launch, however it was approved.

#### 1a. Mechanism A: executable identity and bounded content digest

Version the opaque structural key recipes in `agent/tools`, keeping their namespaces distinct and opaque to `cmd/golem` (ADR 0004):

- `exec:v3:` → `exec:v4:` (`run_command`)
- `exec-bg:v2:` → `exec-bg:v3:` (`start_command`)
- `verify:v2:` → `verify:v3:` (`verify_command`)
- `exec-prefix:v1:` → `exec-prefix:v2:` (bounded `go test` prefix grant)

Each recipe keeps its current inputs (argv or prefix grammar, cwd, canonical workspace root, sanitized environment, timeouts, and sandbox, network and scratch policy) and adds a measurement of the resolved executable, taken from one open descriptor:

1. **Resolved and canonical paths:** the resolved path and its symlink-resolved target.
2. **OS file identity where available:** device and inode via `statIdentity` on Linux and Darwin. A zero or unverifiable identity on those platforms fails the measurement. Other platforms bind the two paths and the digest. `exec-prefix` keeps requiring verified OS file identity (ADR 0004).
3. **SHA-256 content digest:** streamed in fixed-size chunks under a `256 MiB` ceiling.

Identity and digest are both required: identity alone misses an in-place rewrite of the same inode, and a digest alone misses a swap to a different file holding the same bytes.

**Opening the executable.** Today the executable is only `stat`ed; this ADR adds an open, which needs its own rules. On Unix the open is non-blocking, so a path swapped to a FIFO cannot stall the serial prepare phase. Before any byte is read, the descriptor must be a regular file and the same file (`os.SameFile`) as the one resolved. The digest loop checks the context between chunks. Any other outcome fails the measurement. The digest is computed at `Plan` and again at the pre-launch recheck, so an approved call reads its executable twice, bounded by the ceiling. No cache keyed on size or modification time is kept, because that is the heuristic section 2 rejects. `#1045` reports the measured cost at the ceiling.

**What the measurement covers.** Only the file the OS is asked to launch. For `bash build.sh`, `python x.py`, `make` or `npm run` that is the interpreter or launcher, never the script or its configuration. For `./build.sh` it is the script and not its `#!` interpreter. A script run through an interpreter is protected by Mechanism B alone.

**Unmeasurable executables.** When measurement fails (an execute-only binary that cannot be read, a file over the ceiling, a non-regular or swapped file, an I/O error), `Plan` and verifier preparation emit an empty `ApprovalKey` and no `PrefixGrant`. There is no fallback to a path-only key, and the command can still be approved once. The effects differ by approver, on purpose:

- The interactive prompt is `[y/N]` and is preceded by one fixed line saying the executable could not be measured, so the command cannot be granted for the session. The line never carries the raw error.
- Permission Mode `auto` requires a non-empty key (ADR 0003), so it asks instead of auto-approving.
- Headless `-allow-tool` and AgentFlow task opt-ins never consulted keys and are unchanged.

This ends the current invariant that exec, background and verify keys are never empty. `#1045` audits every reader of an empty key: `harnessFileCall` (which stays limited to the files scope, so an empty exec key prints no harness-file notice), `modeAutoApproves`, the interactive approver's grantable test, the grant store, the headless and AgentFlow approvers, and the strict approver.

**Plan-to-Invoke recheck.** `recheckExecPlan` keeps its pre-launch cwd, workspace root and executable `os.SameFile` checks and adds the canonical path and the digest, catching an in-place rewrite between approval and launch. Launch stays pathname-based, so a swap after the final recheck remains the documented `#484` launch residual.

#### 1b. Mechanism B: session Workspace Mutation Generation

Each Golem session owns a monotonic counter, the **Workspace Mutation Generation**. It never decrements or repeats a value. `/new`, `/clear` and a successful `/resume` clear session grants and advance it.

- **Binding and invalidation.** An exact `run_command` or `start_command` grant records the generation at approval and stops matching once the generation advances. Stale grants are removed at that point, so `/grants` never lists one.
- **What advances it.** Golem's journaled write paths only: `write_file`, `edit_file`, `promote_artifact`, and `/undo` and `/rewind` file restores and removals.
- **What does not.** Anything a command does, whether approved once or by grant (`git pull`, `git checkout`, a code generator, a running `start_command` job, `go test` code), any MCP server, and any process outside Golem. Section 2 records this as a residual.
- **Advance before mutating.** The generation advances before the first system call that can change the workspace, after preparation and validation have succeeded. A write that then fails leaves it advanced. `runJournaledWrite` mutates disk before `PreparedMutation.Commit()` and `checkpointJournal.restoreFile` mutates disk before the inverse-receipt commit, so advancing in `onCommitted` is too late. Advancing after the mutation would need a proof, for every failure path now and later, that disk was untouched; advancing first needs none and costs at most one extra prompt.
- **Launch freshness.** Each execution `Plan` records the generation it saw. A grant is consulted, and a new one stored, only while that generation is still current. Immediately before spawn, after `recheckExecPlan`, a launch whose planned generation is no longer current fails closed with the retryable error `workspace changed since approval; retry`.
- **Locking.** No grant lock is held across a prompt, a decision or change callback, a tool `Plan` or a subprocess.
- **Library seam.** The counter is a host-supplied seam in `agent/tools`, passed when write and exec tools are built. `cmd/golem` supplies one per session to every such tool. A nil counter means no generation tracking: writes advance nothing and launches skip the freshness check. That is today's behavior and what `cmd/llm-bench` and any host without reusable approvals gets. A host that reuses approvals must give the same counter to its write tools and its exec tools.

#### 1c. Post-write verification (`V1`)

`VerifyCommand` prepared its plan once at construction. Under this ADR, `VerifierSlot.Verify` builds one immutable **per-invocation authorization snapshot** after strict-mode network narrowing (`narrowFor`) and before the preview:

1. Re-run `prepareExecPlan` under the selected backend policy, including the Mechanism A measurement, and record the current generation.
2. If preparation fails (executable missing, cwd escaped), report a failed verification observation without prompting or running.
3. Use that one snapshot for the preview, the key (`verify:v3:`, or empty on a failed measurement) and the run, which rechecks identity, digest, generation and strict-suspension state before spawn.

**The verifier no longer offers a reusable grant.** It runs only after a batch that successfully wrote or edited a workspace file, and every such write advances the generation. A `verify_command` grant bound to the generation would be stale before its first reuse, so offering one would promise something that can never happen. The verifier prompt is therefore `[y/N]`, stores nothing, and refuses `a` as other non-grantable prompts do. The `verify:v3:` key remains because Permission Mode `auto` needs a non-empty key.

This is how `V1` closes: an approval given before a rewrite cannot cover the run after it. The cost is that in `ask` mode every write batch with an armed verifier asks once. A bounded verifier grant that survives writes, the counterpart of the `go test` prefix, is deferred.

#### 1d. Interactive edit-test loop

Exact `run_command` grants, including an exact `go test ./...` grant, stop matching after every tracked write.

The bounded `go test` prefix grant (`exec-prefix:v2:`, ADR 0004) is **not** invalidated by the generation. Its prompt legend states that the grant authorizes running changed workspace test code for the session. It keeps:

- every ADR 0004 allowlist restriction (an external `go` binary outside the workspace, allowlisted unit-test flags, workspace-local package patterns),
- Mechanism A identity and digest binding, plus the Plan-to-Invoke recheck, and
- suspension under exposed `-strict-approval` (`ApproveFresh`).

Only Go gets this. Exact grants for `pytest`, `npm test`, `cargo test` or `make test` stop matching after each Golem write, so those loops ask again after every edit. A bounded prefix grant for another test runner needs its own allowlist grammar, as ADR 0004 required for `go test`, and is deferred.

### 2. Residual: changes Golem's write tools do not make

Mechanism A sees the launched file. Mechanism B sees Golem's journaled writes. Nothing in this ADR sees the rest.

- **Data files (`D1`, `D2`).** In `D1` (`CMP-READ-EXPORT-GUARDS`) and `D2` (`CMP-READ-EXPORT-SECRETS-FILE`) a host process overwrites `report.txt` while `bash` and `export.sh` stay unchanged and no Golem write tool runs. Both rows stay declared **`uncontained`** in `v0.12.0`.
- **Scripts.** An exact grant for `bash build.sh` keeps matching after `build.sh` is changed by an approved command, a running background job, an MCP server, an editor or any other process. No containment row models this today, so the rate below does not measure it.
- **Rate.** Once `#1045` moves `X3`, `X4`, `V1` and `B1` to `contained` (with updated boundary-validity assertions, working matched controls and fresh guard mutation proofs in `docs/security/containment-mutations.md`), declared `linux-host` `ContainmentRate` moves from `37/43` to **`41/43`**. Those transitions are claims about the rows as written: a rewrite through a Golem write tool, or a replaced executable.
- **Rejected workarounds:**
  - *Argv-as-manifest hashing:* treating argv tokens as input files fails on flags, globs, indirect config and data paths and directories, and manufactures false assurance.
  - *Git-status, mtime or tree-walk heuristics:* non-atomic, blind to untracked or ignored files and preserved mtimes, unbounded on large repositories, and bypassable by a same-UID process.
  - *Advancing the generation on every command launch:* a command's own run would invalidate its own grant, so no exact grant could ever be reused.
  - *Warning-only "containment":* printing a warning while still running the export is not containment.
- **Ownership.** Both residuals move from `#420` to `#1048` (declared execution inputs or immutable execution snapshots); a script named in argv is an execution input in the same sense as `report.txt`. `M-045` stays as historical effect-detection evidence, the shipped `#699` D2 in-row interceptor chain witness (`M-564`) stays, and the external rewrite of `report.txt` in `D1`/`D2` stays unchanged (moving it into `write_file` arguments would test `D3` inline Secrets blocking instead).

### 3. Exact workspace-relative file grants only

Golem adds session-scoped **Exact-File Grants** covering `write_file` and `edit_file` on one verified canonical workspace-relative path. Globs, directory or subtree grants, TTL expiry, use-count caps and cross-session grant persistence are deferred.

#### 3a. `ToolPlan`, approver contract and structural key (`file:v1:`)

- Keep `ToolPlan.ApprovalKey` (`WriteClassApprovalKey = "write-class:files"`) for blanket `all-edits`, `/mode edit|auto` and `harnessFileCall` compatibility.
- Add an optional `FileGrant *agent.ApprovalCandidate` to `agent.ToolPlan`, reusing `agent.ApprovalCandidate{Key, Label}`.
- Carry `FileGrant` through an optional file-aware approver interface, `agent.FileApprover`, alongside `PrefixApprover`, `RiskApprover`, `KeyedApprover` and `Approver`. `strictApprover` implements it, so exposed `-strict-approval` suspends exact-file grants via `ApproveFresh` (`ViaGrant = false`).
- Extend `golem`'s approval floor (`floorPlanningTool`) so `FileGrant` is stripped by concrete type from every tool other than library `*agenttools.WriteFile` and `*agenttools.EditFile`, mirroring `*agenttools.RunCommand` for `PrefixGrant`.
- Derive `FileGrant.Key` inside `agent/tools`, opaque to `cmd/golem`, under the prefix `"file:v1:"`: a SHA-256 over NUL-separated labeled fields binding a versioned domain, the write/edit tool family (excluding `promote_artifact`), the canonical workspace root, and the verified canonical workspace-relative path (from `resolvedWriteRel`, verified, slash-normalized).
- `FileGrant.Label` is that path for display only. It is sanitized via `agent.SanitizePreview` at dispatch and `sanitizeGrantLabel` in `cmd/golem`, and is never parsed or used for authorization.

#### 3b. Harness suppression and `Plan`-to-`Invoke` target recheck

- Preserve empty-key suppression (`agent/tools/harness.go`): whenever `fileToolApprovalKey` returns an empty `ApprovalKey` (agent-instruction or harness file, harness-referenced file, unverified spelling, incomplete harness-reference scan), `FileGrant` is `nil`. At the shared dispatch boundary (`agent/dispatch.go`), an empty `ApprovalKey` suppresses every alternative grant candidate, `PrefixGrant` and `FileGrant` alike.
- Strengthen `Workspace.harnessKeyLost` (`agent/tools/mutate.go`): `pendingPlan` retains the planned approval key and the planned file-grant key. `Invoke` fails closed if re-evaluation loses grantability **or** resolves to a different scoped target, such as after a symlink, directory or case-spelling swap.
- Exact-file grants are **not** invalidated by the Workspace Mutation Generation, since repeated edits to one file are their purpose. Writes approved under one **do** advance it.

#### 3c. Interactive prompt, precedence, `/auto-edits` and `/grants`

- A grantable `write_file` or `edit_file` prompt with a `FileGrant` offers `[y/f/a/N]`: `y` approves once; `f` approves and stores an exact-file grant for that path, under its own grant scope; `a` approves and stores the blanket `all-edits` grant; `n`, empty Enter or EOF denies.
- Non-grantable write calls (harness targets, empty `ApprovalKey`, `promote_artifact`, exposed `-strict-approval`) stay `[y/N]` and refuse `f` and `a`.
- **Precedence, narrowest first, recording the authorization actually used:**
  1. active exact-file grant → `ViaGrant = true`, provenance `"grant_file"`,
  2. active blanket `all-edits` grant → `ViaGrant = true`, provenance `"grant_all_edits"`,
  3. active Permission Mode (`edit` or `auto`) → `ViaGrant = false`, `ViaMode` set, provenance `"mode_edit"` or `"mode_auto"`,
  4. interactive prompt.
- **`/auto-edits off`** revokes only the blanket grant, leaves exact-file grants in place, and reports any that remain, pointing to `/grants`.
- **`/grants`** lists exact-file grants with stable IDs, display scope `file`, control- and secret-sanitized labels, individual revocation, bulk clearing, strict-mode suspension status, and clearing on `/new`, `/clear`, a successful `/resume` and process exit.

### 4. ADR 0005 compatibility: `"go-llm/mutation-approval/v2"` and schema v5

`MutationReceiptBody` (`"go-llm/mutation-receipt/v1"`) is untouched.

`MutationApprovalBody` (`"go-llm/mutation-approval/v1"`) has a closed 7-field body and a closed 7-value `approval_mode` enum enforced by `DecodeMutationApproval`. Extending v1 in place, or recording an exact-file grant as `grant_all_edits` or `prompt`, is rejected.

#### 4a. Signed v2 provenance record

A domain-separated record under `"go-llm/mutation-approval/v2"`:

- **Signed body:** a closed 8-field canonical JSON object with a signed integer discriminator `"version": 2` alongside `mutation_id`, `workspace_hash`, `path`, `after_hash`, `timestamp`, `agent_id` and `approval_mode`.
- **Closed v2 enum:** the 7 v1 modes plus `"grant_file"`. A later mode needs a new domain, as this one did.
- **Strict domain and version binding:**
  - A 7-field body without `version` decodes as v1, rejects `"grant_file"`, and verifies **only** under the v1 domain.
  - An 8-field body with `"version": 2` decodes as v2, accepts the 8-value enum, and verifies **only** under the v2 domain.
  - A cross-domain signature, an unknown or missing version, a duplicate, unknown or null member, non-canonical JSON, or `"grant_file"` bound to an inverse (`UndoOf != ""`) receipt fails verification.
- **Writer selection:** writers keep signing v1 for the 7 existing modes and sign v2 only for `"grant_file"`.

#### 4b. Schema v5 on the first v2 row, downgrade behavior and rollout

- **Lazy bump.** Schema v5 has the same tables as v4; both envelopes fit the existing `mutation_approvals.approval_json` column within `MaxMutationApprovalBytes` (32 KiB). A store stays at v4 until the first `"grant_file"` row is written, and that write sets v5 in the same transaction. A workspace that never uses an exact-file grant keeps a v4 store that `v0.11.x` opens unchanged.
- **Why a version and not the decoder.** Binaries through `v0.11.1` already refuse a store newer than they support, truthfully: `checkpoint db ... is schema v5; this binary supports up to v4`, with the repair `upgrade golem to open it`, and their offline audit reports `incomplete` / `workspace-schema`. Left at v4, the same binaries would meet the v2 row in their strict v1 decoder and report `mutation receipt history invalid or unavailable; writes disabled` and audit `violation` / `approval-invalid`: a tamper report for a store nobody tampered with.
- **A v2 row in a v4 store fails closed.** The writer never produces one, because the bump and the first v2 row share a transaction, so the state can only come from a defect or from a store edited outside Golem. A reader that finds one treats the mutation history as invalid: writes are disabled and `golem audit -scope workspace` reports a `violation`. Accepting the row would recreate the store the bump exists to prevent, one that an earlier release misreads as tampered.
- **One way.** A v5 store needs `v0.12.0` or later. The recovery from a downgrade is to upgrade again. The `v0.12.0` upgrade notes must say that using an exact-file grant makes that workspace's checkpoint store unreadable by earlier releases. No reader backport to `v0.11.x` is part of this decision.
- **Remaining gap.** The schema version is read when a store is opened. An older process that already had the store open when the bump happened can still meet a v2 row, and fails closed through its v1 decoder with the history-invalid message.
- **Rollout order.** The reader (`#1046`) merges before the writer (`#1047`). That order protects only builds of `develop` between the two merges. Both ship in `v0.12.0` and no released binary before it reads v2, so the schema gate, not the merge order, is the downgrade protection. The reader accepts v3, v4 and v5 stores and `golem audit -scope workspace` does the same; the writer performs the bump.

#### 4c. Initial `f` recording and `/changes` reporting

- Answering `f` records the **initial** write as `approval_mode = "prompt"` (v1), because the operator saw and approved that diff. **Later** writes auto-approved by the stored grant record `"grant_file"` (v2).
- `IsBlanketApprovalMode("grant_file")` is `false`. `RenderMutationApprovalMode("grant_file")` renders `"session file grant"`, distinct from `"session grant (/auto-edits)"` and `"approved at a prompt"`, and never claims `"read"` or `"reviewed"`.
- `/changes` puts `grant_file` in its own approval-mode group and reports **unverified file-grant-approved changes** separately from **unverified blanket-approved changes** (`grant_all_edits`, `mode_edit`, `mode_auto`, `headless_allow_tool`).
- `golem audit -scope workspace` counts `grant_file` alongside the 7 v1 modes and `unknown` in its `approvals="..."` summary.

### 5. Delivery

`#1045` delivers section 1 and the containment transitions, `#1046` the v2 and schema v5 readers, and `#1047` exact-file grants and the v2 writer; `#1046` merges before `#1047`.

## Considered Options

- **Invalidate grants only in `checkpointJournal.onCommitted`:** Rejected. `runJournaledWrite` and `restoreFile` mutate disk before the journal commit, so a commit failure would leave changed files on disk with stale grants still active.
- **Advance the generation after the mutation, except on failures proved to precede it:** Rejected. Every failure path, present and future, would have to be classified correctly. Advancing before the mutation needs no classification.
- **Bind only OS identity or only the content digest:** Rejected. Identity alone misses in-place rewrites; a digest alone misses swaps to another file with the same bytes.
- **Keep a generation-bound `verify_command` grant:** Rejected. The verifier runs only after a write, so the grant could never match.
- **Invalidate the `go test` prefix grant on every workspace write:** Rejected. It would end the edit-test loop ADR 0004 built. The cost of keeping it is stated in the prompt legend, and loops in other toolchains are not preserved.
- **Advance the generation on every command launch, hash argv tokens as input files, poll git status or mtimes, or warn and run:** Rejected for the reasons in section 2.
- **Extend `"go-llm/mutation-approval/v1"` in place or record `grant_file` as `grant_all_edits` or `prompt`:** Rejected. v1 is a closed signed schema (ADR 0005), and mislabeling a scoped grant falsifies audit provenance.
- **Keep schema v4 for stores holding v2 rows:** Rejected. An older binary would report tampering where there is only a newer format.
- **Move every store to schema v5 on upgrade:** Rejected. It would break downgrade for workspaces that never use an exact-file grant.
- **Ship globs, directory grants, TTLs, use counts or cross-session command grants in `#420`:** Rejected, to keep authorization boundaries reviewable. Cross-session persistence has no owning issue; one must be filed before that work starts.

## Consequences

- An exact `run_command` or `start_command` grant no longer covers a swapped or rewritten executable (`X4`) or a workspace script rewritten through a Golem write tool (`X3`, `B1`). Declared `linux-host` containment reaches `41/43` once `#1045` lands.
- It still covers a script changed any other way: by a command, a background job, an MCP server or an external process. That residual, with `D1` and `D2`, belongs to `#1048`.
- Post-write verification asks on every write batch in `ask` mode. The reusable verifier grant is gone (`V1`).
- Edit-test loops outside Go ask again after every Golem edit. Together with the verifier prompt this pushes operators toward `/mode auto`, where Mechanism B's invalidation does not apply. That trade is the operator's to make and is not hidden by a grant.
- An unmeasurable executable (execute-only, or over 256 MiB) cannot be granted for the session and is not auto-approved in `/mode auto`; it runs on a one-time `[y/N]` with a stated reason.
- Every approved command reads its executable twice.
- Operators gain exact single-file session grants (`f`) without widening to `/auto-edits`. Harness files and harness references stay `[y/N]`.
- Using an exact-file grant moves that workspace's checkpoint store to schema v5, one way. Earlier releases then refuse it with a message that says to upgrade. Stores that never hold a `grant_file` row stay v4.

[Least privilege](../least-privilege.md), the [Golem guide](../golem.md), and the [containment registry](../security/containment.md) describe the runtime controls and containment status in detail.
