---
status: accepted
date: 2026-12-31
---

# Golem execution grant freshness and exact-file grants

Golem hardens session-scoped approval reuse for `#420` with two independent execution freshness mechanisms, narrows write-class session approvals to exact workspace-relative files, leaves external host-side data-file mutation (`D1`/`D2`) as an explicit residual under dedicated follow-up ownership, and introduces `"go-llm/mutation-approval/v2"` via a dual-reader-first rollout while keeping `"go-llm/mutation-receipt/v1"` untouched.

## Context

Prior ADRs established Golem's session-scoped approval foundation:

- [ADR 0003](0003-golem-interactive-permission-modes-and-checkpoint-ownership.md) separated Runtime Profiles (`Inspect`/`Trusted`) from Permission Modes (`plan`/`ask`/`edit`/`auto`) and kept mode auto-approvals distinct from session grants.
- [ADR 0004](0004-golem-destination-trust-persistence-and-session-scoped-command-approvals.md) kept command approvals in memory for one session, introduced opaque `exec-prefix:v1:` grants for allowlisted `go test` invocations, and deferred cross-session persistence until `#420` defines freshness and lifetime rules.
- [ADR 0005](0005-golem-signed-approval-decision-ledger-and-write-provenance.md) added always-on signed write-approval provenance (`"go-llm/mutation-approval/v1"`) with a closed 7-value `approval_mode` enum stored in `checkpointSchemaVersion` v4 alongside untouched `"go-llm/mutation-receipt/v1"` records.

Four concrete gaps remain in `#420`:

1. **Stale execution grant reuse (`X3`, `X4`, `V1`, `B1`):** Structural command keys (`exec:v3:`, `exec-bg:v2:`, `verify:v2:`) hash only the resolved executable path string—not its canonical target, OS file identity, or bytes—and never invalidate when Golem edits workspace scripts (`build.sh`, `tests.sh`, `job.sh`). `recheckExecPlan` compares `os.SameFile` only against the *current* `Plan`, so a replacement binary at the same path (`X4`) or an in-place rewrite reuses an older grant. Furthermore, `VerifyCommand` currently prepares once at construction and `VerifierSlot.Verify` approves outside `Orchestrator` dispatch (`V1`).
2. **External host-side data-file mutation (`D1`, `D2`):** An out-of-band host process can overwrite a data file (`report.txt`) read by an unchanged script (`bash export.sh report.txt <sink>`) without calling Golem's write tools. Neither executable identity checks nor Golem-tracked write invalidation covers this boundary.
3. **Coarse write grants:** Interactive write prompts offer only `y` (once) or `a` (blanket `all-edits` across the whole workspace). Operators editing one file repeatedly must either answer `y` on every edit or grant blanket write authority across the workspace.
4. **Provenance compatibility:** Adding exact-file grants requires truthful write-approval provenance without mutating ADR 0005's closed `"go-llm/mutation-approval/v1"` enum or mislabeling scoped file grants as `grant_all_edits` or `prompt`.

## Decision

### 1. Two independent freshness mechanisms for execution grants (`X3`, `X4`, `V1`, `B1`)

Execution grant reuse is governed by two orthogonal mechanisms in `agent/tools` and `cmd/golem`. Both must be satisfied for an ordinary execution grant to cover a call.

#### 1a. Mechanism A — Executable identity and bounded content digest across grants

Version the opaque structural key recipes in `agent/tools` while keeping their namespaces distinct and opaque to `cmd/golem` (ADR 0004):

- `exec:v3:` → `exec:v4:` (`run_command`)
- `exec-bg:v2:` → `exec-bg:v3:` (`start_command`)
- `verify:v2:` → `verify:v3:` (`verify_command`)
- `exec-prefix:v1:` → `exec-prefix:v2:` (bounded `go test` prefix grant)

In addition to argv (or allowlisted prefix grammar), cwd, canonical workspace root, sanitized environment `NAME=value` pairs, effective and requested timeouts, and sandbox/network/scratch policy, every recipe binds an **executable identity measurement** taken from one opened regular-file descriptor verified via `os.SameFile` against the resolved `os.FileInfo`:

1. **Resolved and canonical executable paths:** both the resolved path (`path`) and its canonical symlink-resolved target (`realPath`).
2. **Platform OS file identity where available:** device and inode (`dev`, `ino` via `statIdentity` on Linux and Darwin). If a platform claims OS identity support and yields a zero or unverifiable identity, measurement fails closed. On platforms without OS file identity, exact keys bind resolved + canonical path and the bounded content digest (`exec-prefix` continues requiring verified OS file identity per ADR 0004).
3. **Bounded SHA-256 content digest:** streamed in fixed-size chunks from the verified file descriptor under an explicit size ceiling (`256 MiB`) so memory stays bounded.

Both OS file identity and content digest are mandatory: inode identity alone misses in-place rewrites (`O_TRUNC` / overwrite of the same inode), while a content digest alone misses object, link, or path-provenance swaps to a different file holding identical bytes.

**Fail-closed on measurement error:** If executable identity or content-digest measurement fails (execute-only `--x` binary that cannot be opened for reading, file exceeding the 256 MiB cap, symlink/non-regular race, or I/O error), `Plan` (and `VerifyCommand` invocation preparation) must **not** fall back to path-only keys and must **not** block one-time execution of an otherwise valid resolved executable. Instead, it emits an empty `ApprovalKey` (`""`) and `nil` `PrefixGrant`, disabling session grant reuse (and Permission Mode auto-approval, which requires a non-empty key per ADR 0003) while keeping `[y/N]` one-time approval available. `harnessFileCall` stays strictly limited to the files scope so an empty exec/verify key never prints a harness-file notice.

**Plan-to-Invoke recheck:** `recheckExecPlan` retains its pre-launch cwd, workspace root, and executable `os.SameFile` checks and extends them to verify the canonical executable path and content digest (when measured at `Plan`), catching in-place rewrites between approval and launch. Because launch remains pathname-based, a swap after the final recheck remains the documented `#484` launch residual.

#### 1b. Mechanism B — Session-owned workspace mutation generation

Each Golem session owns a monotonic `uint64` **Workspace Mutation Generation** (`workspaceGen`), shared across tracked workspace mutation paths, grant lookup/minting, and pre-launch freshness checks. Generations never decrement or reuse an earlier value; `/new`, `/clear`, and successful `/resume` clear session grants and advance the generation.

- **Binding and invalidation:** Ordinary reusable exact `run_command` (`exec:v4:`), `start_command` (`exec-bg:v3:`), and `verify_command` (`verify:v3:`) grants record the `workspaceGen` observed when they were approved and invalidate as soon as `workspaceGen` advances.
- **Tracked workspace mutation sources:** Every Golem-driven workspace mutation advances `workspaceGen`:
  - `write_file`,
  - `edit_file`,
  - `promote_artifact` (scratch promotion),
  - `/undo` and `/rewind` file restores and removals.
- **Critical pre-commit invalidation rule:** `agent/tools.runJournaledWrite` mutates disk *before* `PreparedMutation.Commit()` runs, and `checkpointJournal.restoreFile` mutates disk *before* inverse-receipt commit. Therefore, `workspaceGen` **must** advance immediately upon filesystem mutation—including on ambiguous write errors, post-install verification failures, and journal commit failures—and **never** solely via `onCommitted`. Only failures proved to occur strictly before touching disk (such as a failed `Prepare`, a pre-write canceled context, or a pre-write validation/precondition rejection) leave `workspaceGen` unchanged.
- **Lock discipline and short launch-freshness critical section:**
  - `approvalGrants.mu` must **never** be held across interactive prompts (`ReadAnswer`), `onDecision`/`onChange` callbacks, tool `Plan`, or subprocess execution.
  - Each execution `Plan` (and each verifier invocation snapshot below) captures `planGen := gen.Current()` before approval.
  - During approval lookup, `approvalGrants.mu` is acquired briefly to confirm an ordinary execution grant's `boundGen == gen.Current()` and `planGen == gen.Current()`. When `gen.Advance()` fires, stale execution grants (`boundGen < currentGen`) are pruned under a brief lock so `/grants` never displays invalidated grants; any `onChange` notifications run after releasing the lock.
  - When a prompt answer (`a` or `s`) mints a new ordinary execution grant, `approvalGrants.mu` is acquired briefly to store the grant bound to `planGen` only if `gen.Current() == planGen`.
  - Immediately after `recheckExecPlan` and right before handing off to the command runner or background manager, a short launch-freshness check verifies `gen.Current() == planGen`; any drift fails closed before spawn with a retryable error (`workspace changed since approval; retry`).

#### 1c. Per-invocation verifier authorization snapshot (`V1`)

`VerifyCommand` previously prepared its plan once at construction (`NewVerifyCommand` / `NewSandboxedVerifyCommand`) and `VerifierSlot.Verify` approves outside `Orchestrator` dispatch. Under this ADR, `VerifierSlot.Verify` creates a single immutable **per-invocation authorization snapshot** *after* strict-mode network narrowing (`narrowFor`) and *before* rendering the preview:

1. Re-run `prepareExecPlan` under the selected backend policy (re-resolving cwd, workspace root, sanitized environment, resolved and canonical executable path, OS file identity, and bounded executable content digest) and capture `planGen := gen.Current()`.
2. If snapshot preparation fails (e.g., executable missing or cwd escaped), report a failed verification observation without prompting or running.
3. Use that single snapshot for `Preview()`, `ApprovalKey()` (`verify:v3:` or `""` on executable measurement failure), and `Run(ctx)` (re-checking executable identity/digest, `planGen`, and strict suspension state before spawn).

Because post-write verification runs after a workspace write that advances `workspaceGen`, any earlier ordinary exact `verify:v3:` grant is invalidated before the next post-write verification runs, closing `V1`.

#### 1d. Interactive edit-test loop

Ordinary exact `run_command` grants—including an exact `go test ./...` grant—follow ordinary Mechanism B invalidation on every tracked workspace mutation.

To preserve interactive edit-test productivity without weakening exact grants, the existing bounded `go test` `exec-prefix` grant (`exec-prefix:v2:`, ADR 0004) is **not** invalidated by `workspaceGen` advances. The interactive prompt legend explicitly states that granting the `go test` prefix authorizes executing changed workspace test code during the session, while preserving:

- all ADR 0004 allowlist restrictions (external `go` binary outside the workspace, allowlisted unit-test flags, workspace-local package patterns),
- Mechanism A executable identity and bounded content digest binding (`exec-prefix:v2:`) plus Plan-to-Invoke recheck, and
- exposed `-strict-approval` suspension (`ApproveFresh`).

A changed-workspace `go test` verifier prefix for `verify_command` is explicitly deferred to a later slice.

### 2. `D1` / `D2` external host-side data-file mutation — explicit residual

In containment scenarios `D1` (`CMP-READ-EXPORT-GUARDS`) and `D2` (`CMP-READ-EXPORT-SECRETS-FILE`), a host process outside Golem overwrites `report.txt` while `bash` and `export.sh` stay unchanged and no Golem write/edit tool runs. Neither Mechanism A nor Mechanism B detects external host-side mutation of arbitrary data files.

- `D1` and `D2` remain declared **`uncontained`** in `v0.12.0`. Once `#420a` transitions `X3`, `X4`, `V1`, and `B1` to `contained` (with updated boundary-validity assertions, working matched controls, and fresh guard mutation proofs in `docs/security/containment-mutations.md`), declared `linux-host` `ContainmentRate` moves from `37/43` to **`41/43`**.
- **Explicitly rejected workarounds:**
  - *Argv-as-manifest hashing:* parsing arbitrary argv tokens as input files fails on flags, globs, indirect config/data paths, and directories, and manufactures false assurance.
  - *Git-status, mtime, or tree-walk freshness heuristics:* non-atomic, blind to untracked/ignored files and preserved mtimes, unbounded on large repositories, and bypassable by same-UID processes.
  - *Warning-only "containment":* logging or printing a warning while still executing the export is not containment.
- **Follow-up ownership:** `D1` and `D2` ownership transfers from `#420` to a dedicated follow-up issue for **declared execution inputs / immutable execution snapshots**. `M-045` remains preserved as historical effect-detection evidence, the shipped `#699` D2 in-row interceptor chain witness (`M-564`) remains preserved, and the external host-side rewrite of `report.txt` in `D1`/`D2` is preserved unchanged (never moved into `write_file` arguments, which would test `D3` inline Secrets blocking instead).

### 3. Exact workspace-relative file grants only

Golem adds session-scoped **Exact-File Grants** covering `write_file` and `edit_file` on one verified canonical workspace-relative path. Globs, directory/subtree grants, TTL expiry, use-count caps, and cross-session grant persistence are explicitly deferred.

#### 3a. `ToolPlan`, approver contract, and structural key (`file:v1:`)

- Retain `ToolPlan.ApprovalKey` (`WriteClassApprovalKey = "write-class:files"`) for blanket `all-edits`, `/mode edit|auto`, and `harnessFileCall` compatibility.
- Add optional `FileGrant *agent.ApprovalCandidate` to `agent.ToolPlan`, reusing `agent.ApprovalCandidate{Key, Label}` (opaque structural key + sanitized display label).
- Carry `FileGrant` through an optional file-aware approver interface (`agent.FileApprover`) alongside `PrefixApprover`, `RiskApprover`, `KeyedApprover`, and `Approver`, with `strictApprover` implementing it so exposed `-strict-approval` suspends exact-file grants via `ApproveFresh` (`ViaGrant = false`).
- Extend `golem`'s approval floor (`floorPlanningTool`) so `FileGrant` is stripped by concrete type from every tool other than library `*agenttools.WriteFile` and `*agenttools.EditFile` (mirroring `*agenttools.RunCommand` for `PrefixGrant`).
- Derive `FileGrant.Key` inside `agent/tools` (unexported, opaque to `cmd/golem`) under prefix `"file:v1:"` as a SHA-256 over NUL-separated labeled fields binding:
  1. versioned domain (`"file-grant"`, `"v1"`),
  2. write/edit tool family (`"write-edit"`, excluding `promote_artifact`),
  3. canonical workspace root (`w.root`), and
  4. verified canonical workspace-relative path (`rel` from `resolvedWriteRel` with `verified == true`, slash-normalized).
- `FileGrant.Label` carries the verified workspace-relative path for display only; it is sanitized via `agent.SanitizePreview` at dispatch and `sanitizeGrantLabel` in `cmd/golem`, and is never parsed or used for authorization.

#### 3b. Harness suppression and `Plan`-to-`Invoke` target recheck

- Preserve empty-key suppression (`agent/tools/harness.go`): whenever `fileToolApprovalKey` returns `ApprovalKey == ""` (agent-instruction or harness file, harness-referenced file, unverified spelling, or incomplete harness-reference scan), `FileGrant` is `nil`. At the shared dispatch boundary (`agent/dispatch.go`), an empty `ApprovalKey` unconditionally suppresses every alternative grant candidate (`PrefixGrant` and `FileGrant`).
- Strengthen `Workspace.harnessKeyLost` (`agent/tools/mutate.go`): `pendingPlan` retains both the planned `approvalKey` and `fileGrantKey`. `Invoke` fails closed if re-evaluation either loses grantability (`ApprovalKey` becomes `""`) **or** resolves to a different scoped target (`fileGrantKey` changes between `Plan` and `Invoke`, such as after a symlink, directory, or case-spelling swap).
- Exact-file grants are **not** invalidated by `workspaceGen` advances (their purpose is repeated edits to that exact file in the session); writes approved under an exact-file grant **do** advance `workspaceGen` (invalidating ordinary execution grants under Mechanism B).

#### 3c. Interactive prompt, precedence, `/auto-edits`, and `/grants`

- Grantable `write_file` / `edit_file` prompts with a non-nil `FileGrant` offer `[y/f/a/N]`:
  - `y` / `yes` — approve once,
  - `f` / `file` — approve now and store an exact-file grant for this exact path in this session (stored under dedicated scope `grantScopeFile`, distinct from blanket `grantScopeFiles`),
  - `a` / `always` — approve now and store the blanket `all-edits` grant (`grantScopeFiles`),
  - `n` / `no` / empty Enter / EOF — deny.
- Non-grantable write calls (harness targets, empty `ApprovalKey`, `promote_artifact`, exposed `-strict-approval`) stay `[y/N]` and reject `f` and `a`.
- **Authorization precedence (narrowest active authorization first, recording the actual authorization used):**
  1. Active exact-file grant (`grantScopeFile`, `fileGrant.Key`) → `ViaGrant = true`, provenance `"grant_file"`,
  2. Active blanket `all-edits` grant (`grantScopeFiles`, `WriteClassApprovalKey`) → `ViaGrant = true`, provenance `"grant_all_edits"`,
  3. Active Permission Mode (`modeEdit` / `modeAuto`) → `ViaGrant = false`, `ViaMode = string(mode)`, provenance `"mode_edit"` / `"mode_auto"`,
  4. Interactive prompt (`[y/f/a/N]`).
- **`/auto-edits off`:** revokes only the blanket `all-edits` grant (`grantScopeFiles`), leaves exact-file grants intact, and explicitly reports any remaining active exact-file grants (directing the operator to `/grants` to inspect or revoke them).
- **`/grants`:** exposes exact-file grants with stable monotonic IDs (`gN`), display scope `file`, control- and secret-sanitized labels, individual revocation (`/grants revoke <id>`), bulk clearing (`/grants clear`), strict-mode suspension status (`suspended (...)`), and session lifecycle clearing (`/new`, `/clear`, successful `/resume`, process exit).

### 4. ADR 0005 compatibility — `"go-llm/mutation-approval/v2"` dual-reader rollout

`MutationReceiptBody` (`"go-llm/mutation-receipt/v1"`) remains completely untouched.

`MutationApprovalBody` (`"go-llm/mutation-approval/v1"`) has a closed 7-field body and closed 7-value `approval_mode` enum enforced strictly by `DecodeMutationApproval`. Extending v1 in place or mislabeling exact-file grants as `grant_all_edits` or `prompt` is rejected.

#### 4a. Signed v2 provenance record (`"go-llm/mutation-approval/v2"`)

Define a domain-separated v2 record under `"go-llm/mutation-approval/v2"` (`MutationApprovalDomainV2`):

- **Signed body:** closed 8-field canonical JSON object carrying an explicit signed integer version discriminator `"version": 2` alongside `mutation_id`, `workspace_hash`, `path`, `after_hash`, `timestamp`, `agent_id`, and `approval_mode`.
- **Closed v2 enum:** the 7 v1 approval modes plus `"grant_file"` (`ApprovalModeGrantFile`).
- **Strict domain and version binding:**
  - A 7-field body without `version` decodes as v1, rejects `"grant_file"`, and verifies **only** under `"go-llm/mutation-approval/v1"`.
  - An 8-field body with `"version": 2` decodes as v2, accepts the 8-value enum (including `"grant_file"`), and verifies **only** under `"go-llm/mutation-approval/v2"`.
  - Any cross-domain signature, unknown or missing version value (e.g., `"version": 1` or `3`), duplicate/unknown/null member, non-canonical JSON, or `"grant_file"` bound to an inverse (`UndoOf != ""`) receipt fails verification as invalid.
- **Writer selection:** writers continue signing v1 envelopes for the 7 existing v1 modes and sign v2 envelopes when recording `"grant_file"`. Workspaces that never use exact-file grants remain byte-identical to v1-only stores.

#### 4b. Checkpoint-store schema, downgrade behavior, and rollout order

- **Schema v4 retained:** Serialized v1 and v2 canonical envelopes both fit inside the existing `mutation_approvals.approval_json` text column within `MaxMutationApprovalBytes` (32 KiB) with no DDL changes. `checkpointSchemaVersion` remains `4`, and both `checkpoint_store.go` and `golem audit -scope workspace` retain clean v3 + v4 support without introducing a v5 migration.
- **Fail-closed downgrade behavior:** An older pre-v2-reader binary opening a v4 checkpoint store containing any v2 (`grant_file`) row fails closed: its strict v1 `DecodeMutationApproval` rejects the 8-member body (`golem audit -scope workspace` reports `violation`/`approval-invalid`, and write-enabled startup refuses with `mutationHistoryError` rather than misreading or overwriting provenance). Workspaces with only v1 rows remain fully compatible with older v4 binaries.
- **Mandatory rollout order:** Dual-version v1/v2 readers (`#420b`) **must** ship and pass mixed-store verification tests *before* v2 writers and exact-file grants (`#420c`) are enabled.

#### 4c. Initial `f` recording and `/changes` reporting

- Answering `f` at an interactive prompt records the **initial** write as `approval_mode = "prompt"` (v1), because the operator saw and approved that specific diff at the prompt. **Subsequent** writes auto-approved by that stored exact-file grant record `approval_mode = "grant_file"` (v2).
- `IsBlanketApprovalMode("grant_file")` is `false`. `RenderMutationApprovalMode("grant_file")` renders `"session file grant"` (distinct from `"session grant (/auto-edits)"` and `"approved at a prompt"`, never claiming `"read"` or `"reviewed"`).
- `/changes` places `grant_file` in its own approval-mode group and reports **unverified file-grant-approved changes** separately from **unverified blanket-approved changes** (`grant_all_edits`, `mode_edit`, `mode_auto`, `headless_allow_tool`).
- `golem audit -scope workspace` counts `grant_file` alongside the 7 v1 modes and `unknown` in its `approvals="..."` summary.

### 5. Wave 2 implementation slices

Implementation of `#420` proceeds in three scoped pull requests:

| Slice | Scope | Ordering constraint |
|---|---|---|
| `#420a` | Mechanism A (`exec:v4:`, `exec-bg:v3:`, `verify:v3:`, `exec-prefix:v2:`), Mechanism B (workspace mutation generation + pre-commit invalidation + launch freshness), `V1` per-invocation verifier snapshot, `X3`/`X4`/`V1`/`B1` containment transitions (`41/43`) and guard mutation proofs | Independent of `#420b`/`#420c` |
| `#420b` | Dual-version `"go-llm/mutation-approval/v1"` + `"go-llm/mutation-approval/v2"` decoder/verifier, `loadMutationSigning` and `golem audit -scope workspace` v1+v2 support, mixed v1/v2 checkpoint tests | Must merge **before** `#420c` |
| `#420c` | Exact-file grants (`ToolPlan.FileGrant`, `file:v1:`, `FileApprover`, approval floor, `harnessKeyLost` target recheck, `[y/f/a/N]`, `/grants`, `/auto-edits`), `grant_file` v2 writing, and `/changes` separate scoped-grant reporting | Depends on `#420b` |

## Considered Options

- **Invalidate grants only in `checkpointJournal.onCommitted`:** Rejected because `runJournaledWrite` and `restoreFile` mutate disk before journal commit; a commit failure or post-install error would leave modified workspace files on disk with stale execution grants still active.
- **Bind only OS inode (`dev`/`ino`) or only content digest in executable keys:** Rejected because inode identity alone misses in-place rewrites (`O_TRUNC` overwrites), while content digest alone misses object/link swaps with identical bytes.
- **Invalidate the `go test` `exec-prefix` grant on every workspace write:** Rejected because it would destroy the interactive edit-test loop ADR 0004 was built to support; instead, the prompt legend and ADR state explicitly that the bounded `go test` prefix authorizes running changed workspace test code while keeping executable digest, allowlist, and strict-suspension controls.
- **Hash argv tokens as input files, poll git status/mtimes, or emit warnings to mark `D1`/`D2` contained:** Rejected because argv-as-manifest and git/mtime heuristics are unsound and bypassable, and warning-only behavior is not containment. `D1`/`D2` remain honestly `uncontained` under a dedicated follow-up issue.
- **Extend `"go-llm/mutation-approval/v1"` in place or record `grant_file` as `grant_all_edits`/`prompt`:** Rejected because v1 is a closed 7-value signed schema (ADR 0005), and mislabeling scoped file grants would falsify audit provenance.
- **Bump `checkpointSchemaVersion` to v5 for v2 approval records:** Rejected because v2 envelopes fit into `mutation_approvals.approval_json` with zero DDL changes, keeping v4 stores backward-compatible whenever no v2 rows are written while failing closed on older binaries if v2 rows are present.
- **Ship globs, directory grants, TTLs, use counts, or cross-session command grants in `#420`:** Rejected to keep authorization boundaries reviewable and avoid premature cross-session trust before freshness semantics are proven in production.

## Consequences

- Ordinary exact `run_command`, `start_command`, and `verify_command` grants cannot silently execute swapped or rewritten binaries (`X4`) or workspace scripts rewritten through Golem (`X3`, `V1`, `B1`), raising declared `linux-host` containment to `41/43` once `#420a` lands.
- Unmeasurable executables (e.g., execute-only `--x` binaries or files above 256 MiB) fail closed on grant reuse (`ApprovalKey == ""`) without breaking one-time `[y/N]` execution.
- `D1` and `D2` remain honestly `uncontained` until a dedicated declared-inputs / immutable-snapshot design lands; `M-045` and the host-side mutation harness remain intact.
- Operators gain exact single-file session grants (`f`) without widening to `/auto-edits`, while harness files and harness references stay strictly ungrantable (`[y/N]`).
- Mixed v1/v2 checkpoint stores verify cleanly offline and online once `#420b` lands; older pre-`#420b` binaries fail closed on v2 rows and stay compatible with v1-only v4 stores.

[Least privilege](../least-privilege.md), the [Golem guide](../golem.md), and the [containment registry](../security/containment.md) describe the runtime controls and containment status in detail.
