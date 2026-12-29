---
status: accepted
date: 2026-12-29
---

# Golem signed approval decision ledger and write-approval provenance

Golem separates **write-approval provenance** (`#850`) from the **opt-in signed decision ledger** (`#849`) into two distinct, domain-separated Ed25519-signed records using the existing per-user signing key (`agent-ed25519.pem`), while keeping `MutationReceiptBody` (`"go-llm/mutation-receipt/v1"`) completely untouched.

## Context

`agent/tools.MutationReceiptBody` defines a closed 10-field schema under domain `"go-llm/mutation-receipt/v1"`, enforced strictly by `DecodeMutationReceipt` and offline verification in `golem audit -scope workspace`. Adding fields to `MutationReceiptBody` would break existing signatures and existing verifiers.

At the same time, two distinct operator needs sit at the approval boundary:

1. **Write-approval provenance (`#850`):** Every workspace write must always record *how* it was authorized (interactive prompt, blanket session/mode grant, headless `-allow-tool`, scratch promotion, or undo/rewind) and whether post-write verification passed afterward, so operators can spot blanket-approved changes with no passing verification.
2. **Signed decision ledger (`#849`):** Operators who opt in via `-decision-ledger` (or the REPL toggle) need a tamper-evident, hash-chained record of host-side approval-boundary decisions (goals submitted, denials with optional secret-screened operator reasons, session grant changes, strict fresh approvals, staged advisories, and applied undos) for PR summaries and offline audit — while operators who leave it off must observe **zero** changes to prompts or stored bytes.

## Decision

### 1. Keep `MutationReceiptBody` v1 untouched

`"go-llm/mutation-receipt/v1"` retains its exact 10-field closed schema. Existing v1 receipts verify unchanged under `golem audit -scope workspace`.

### 2. Always-on write-approval provenance (`"go-llm/mutation-approval/v1"`)

Every write committed through Golem's checkpoint journal signs an adjacent `MutationApproval` record under domain `"go-llm/mutation-approval/v1"` using the existing per-user Ed25519 signing key. The signed body binds:

- `mutation_id` (matching the paired `MutationReceiptBody.MutationID`),
- `workspace_hash`, `path`, `after_hash`, `timestamp` (UTC RFC3339Nano), `agent_id` (key ID), and
- `approval_mode` from a closed enum:
  - `prompt` — interactive per-call approval (rendered to operators as `"approved at a prompt"`, never `"read"` or `"reviewed"`),
  - `grant_all_edits` — blanket write-class session grant (`/auto-edits` or `"a"` on an earlier edit prompt),
  - `mode_edit` — `/mode edit` blanket auto-approval,
  - `mode_auto` — `/mode auto` blanket auto-approval,
  - `headless_allow_tool` — headless `-allow-tool` approval,
  - `promote_artifact` — per-file interactive scratch promotion via `promote_artifact`,
  - `undo` — inverse mutation applied by `/undo` or `/rewind`.

Records are stored in an additive `mutation_approvals` table (`checkpointSchemaVersion` v4) alongside `mutation_receipts` in the workspace checkpoint database. Pre-existing v3 databases and migrated v1 receipts without a `mutation_approvals` row verify unchanged in `golem audit -scope workspace` and display approval mode `unknown`. Tampered, unbound, or orphaned `mutation_approvals` rows fail `golem audit -scope workspace` with `violation`.

Golem tracks post-write `verify_command` outcomes (`passed`, `failed`, `not_run`) for session mutations and surfaces `/changes`: changed files grouped by approval mode plus a short list of blanket-approved changes (`grant_all_edits`, `mode_edit`, `mode_auto`, `headless_allow_tool`) that have no subsequent passing verification (explicitly noting when none exist and never claiming a change was read or reviewed).

### 3. Strictly opt-in signed decision ledger (`"go-llm/decision-ledger/v1"`)

The decision ledger is strictly opt-in (`-decision-ledger` flag and REPL toggle). When off, no ledger database is opened or created, no denial-reason prompt is shown, and every prompt and stored byte is identical to prior behavior.

When enabled, Golem captures events exclusively at **host approval boundaries** (never from model output and never by relying on `tool.finished`, which `golem/runtime.go` emits only when `event.Invoked == true`). Entries are stored in a dedicated per-workspace SQLite database outside the repository (`<dataDirBase>/golem/decisions/<workspace-key>.db`), sequence-numbered and SHA-256 hash-chained (`prev_digest`) over canonical signed envelopes under domain `"go-llm/decision-ledger/v1"`:

- `goal_submitted` — SHA-256 digest of the submitted goal (no prompt text),
- `approval_denied` — tool name, target path or digest, and optional one-line `operator`-authored reason prompted only when the ledger is enabled and screened through `internal/secretscan` plus control-character sanitization before signing and storage,
- `grant_changed` — created, revoked, or cleared opaque grant ID and scope (never raw secret-bearing argv),
- `strict_fresh_approval` — fresh `[y/N]` approval granted under `-strict-approval`,
- `advisory_staged` — consultant or review source plus 64-hex SHA-256 digest,
- `undo_applied` — checkpoint ID, affected paths, and inverse receipt IDs.

Any signing or storage failure surfaces visibly to the operator and never silently drops an entry. Operators inspect and export PR-ready Markdown via `/decisions` and `/decisions export`, and verify signatures and hash-chain continuity offline via `golem audit -scope decisions` (also included in `-scope all` when a decision ledger database is present).

### Independent decision checkpoints (#1022)

A second signed record under `go-llm/decision-checkpoint/v1` binds the workspace
hash, signer ID, sequence and digest of the latest signed entry. Sequence zero
uses the genesis digest. The host keeps this record in a private sibling
directory outside the decision database directory. Entry bytes remain unchanged.
On an opt-in open, version 1 can establish a baseline after verifying its
retained history. Version 2 requires the checkpoint. Offline audit is read-only.

Writers hold a per-workspace file lease across tip verification, SQLite commit
and durable checkpoint replacement. A crash between commit and replacement
can leave a verified prefix. Audit returns `incomplete` for that case and
`violation` for a conflicting prefix or missing checkpointed entries. Golem
refuses to advance inconsistent evidence. This favors preserving evidence over
automatic recovery. A trusted external copy is needed to detect simultaneous
rollback of both local stores.

## Considered Options

- **Add `approval_mode` directly to `MutationReceiptBody` v1:** Rejected because `DecodeMutationReceipt` enforces a closed 10-field schema; mutating it would invalidate existing signatures and break backward compatibility with v3 stores.
- **Combine write-approval provenance and decision ledger into one signed record or table:** Rejected because write-approval provenance is always active on every write path while the decision ledger is strictly opt-in with a zero-byte-change guarantee when off.
- **Derive decision ledger entries from runtime `tool.finished` events:** Rejected because `golem/runtime.go` emits `tool.finished` only when `event.Invoked == true`, which would silently omit denied calls.
- **Label interactive prompt approvals as "reviewed" or "read":** Rejected because clicking `y` on a diff preview proves only that the change was approved at a prompt, not that the operator read or reviewed every line.

## Consequences

- Existing v3 checkpoint stores upgrade additively to v4 without rewriting historical receipts; offline `golem audit -scope workspace` accepts both v3 and v4 stores and reports `unknown` mode for pre-provenance v1 receipts.
- All six write paths (interactive prompt, blanket session/mode grants, headless `-allow-tool`, late `/allow-write`, `promote_artifact`, and `/undo`/`/rewind`) share the same host-side provenance contract and cannot be forged by tool output.
- Turning off `-decision-ledger` leaves prompts, checkpoint bytes, and filesystem layout untouched.
- `golem audit -scope decisions` detects modified entries, reordering and gaps in retained history. The signed checkpoint also detects missing final entries through the latest successful publication.

The [Golem guide](../golem.md) and [least privilege](../least-privilege.md) describe the CLI flags, REPL commands, and audit scopes in detail.
