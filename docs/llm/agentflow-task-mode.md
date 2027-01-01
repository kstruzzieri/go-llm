# AgentFlow planning and task modes

Golem planning mode (`-goal`) authors a traceable AgentFlow plan, previews it,
and locks it only after explicit human approval, then stops.
Task mode (`-plan`) separately runs that locked plan step-by-step in a
proof-carrying loop. It is serial by default, with an optional isolated initial
cohort before dependent work continues serially. AgentFlow owns durable proof
state on disk; Golem owns the model loop and the in-process guards that keep the
model inside what the plan allows. The two are separate, cooperating processes:
AgentFlow never runs a model, and Golem never writes proof state directly.

## Ownership

| AgentFlow owns | Golem owns |
|---|---|
| Plan lock and validation (`lock-plan`) | Reading the plan document |
| Workflow recommendation and contract policy (`recommend-workflow`, `workflow-contract`) | Projecting explicit task facts and showing the selected route |
| Per-step claim and attempt tracking (`claim-step`) | Driving the state machine (the `driver`) |
| File-change receipts (`record-file-change`) | Running the model per step |
| Review evidence and finding-linked amendments (`record-review`, `amend-step`) | Selecting AgentFlow's amendment-ready projection and driving each attempt |
| Command-gate execution and receipts (`run`) | The pre-write scope guard mirroring the step's effective scope |
| Drift detection (`finish-run` audit) | The fatal-on-unreceipted-edit journal |
| The proof pack — durable, model-opaque `.agent/` state | Recovery reporting |

## Planning mode

Run `golem -goal "<text>" -root <workspace>` to have the local model inspect the
workspace with read-only file tools and submit one typed aggregate containing
the task type, objective, non-goals, invariants, requirements, acceptance
criteria, steps, and criterion mappings. The required `task_type` is one of
`docs`, `bugfix`, `feature`, or `refactor`. The planner may also provide
`security_sensitive`, `blast_radius`, and `declared_size`, but is told to omit
them when repository evidence or the user's request does not make them explicit.
An omitted signal stays unknown; Golem never converts absence into a safe value.
Golem compiles the aggregate directly into AgentFlow's
optional `requirements[].acceptance_criteria`, `steps[].criterion_ids`, and
`gates[].criterion_ids` fields; there is no second spec file or proof ledger.

Before any AgentFlow state is initialized or locked, Golem rejects duplicate or
malformed stable IDs, dangling mappings, criteria without an implementing step,
proving gates mapped outside their parent step, criteria without a proving gate
or review floor, and the existing dependency, path, scope, and argv errors.
Criterion IDs share one plan-wide namespace: reusing an id across requirements
is a duplicate.

For a locally valid submission, Golem sends AgentFlow task-brief schema `0.1.0`
to the read-only `recommend-workflow --stdin --json` command. Existing plan facts
are reused exactly: `risk_level` becomes `declared_risk`, the first-seen union of
step file scopes becomes `candidate_files`, and structured validation labels
become `validation_needs`. Golem does not scan the repository, keyword-match
prose, infer task type, or implement a second risk classifier. It fails before
model work when the installed AgentFlow lacks the stable recommendation or
contract commands and flags.

Golem then renders a deterministic, control-safe preview with
scope, risk, file boundaries, rollback, the compiled schema version and drift
budget, the requirement-to-step-to-gate mapping, exact validation argv, and the
AgentFlow recommendation. The route section shows recommended and selected
pack/profile, signals and rationale, alternatives, selection/override reason,
review depth, whether a review run is required, required capabilities, required
gates, and hunk-attribution policy. Golem asks `Lock this plan? [y/N]` only after
that route is visible. When a rejected lock leads to a repaired
resubmission, the second preview appends a line-level delta against the previous
one. A denial, EOF, or interruption before any approved submission leaves
AgentFlow proof state unchanged; a denial also saves the compiled plan to a temp
file named in the error so the authoring work can be inspected or adapted (a
path too long to print whole is named by its pattern,
`golem-denied-plan-*.json` in the temporary directory).
Approval initializes AgentFlow, locks `.agent/plan.lock.json`, and asks
AgentFlow to materialize the exact validated candidate through
`workflow-contract --from-json`. Golem never writes
`.agent/workflow.contract.json` itself. It also saves the approved task brief in
a mode-0600 `.agent/golem-task-brief-*.json` file. A second mode-0600
`.agent/golem-workflow-handoff-*.json` file contains the validated
recommendation plus SHA-256 digests of the canonical approved plan and task
brief. The separate `-plan` command includes both paths. At task startup, Golem
revalidates the handoff, matches both digests, and verifies its candidate against
AgentFlow's already-materialized contract. The task driver then reuses that
approved route without recommending or materializing it a second time. This
prevents a stale or edited plan/brief, or a changed AgentFlow version, from
silently replacing or inheriting the human-approved route. For scripted or CI
use,
`-approve-plan-lock` prints the same preview and approves the lock without
prompting. `-goal` never executes the plan or edits source files, and it refuses
to replace a locked plan, a non-empty draft, or an unrecognized plan file, and
to plan over a workspace that holds AgentFlow execution history (see
"Re-running a plan").

Golem planning mode compiles plan schema `1.0.0`, and task mode requires a plan
whose `schema_version` major is 1. A plan written for AgentFlow 0.x (`0.3.0` or
`0.4.0`) is refused before any AgentFlow call; see
[Upgrading from AgentFlow 0.x](#upgrading-from-agentflow-0x). Externally
supplied plans may use AgentFlow's optional `design_decisions` and per-step
`design_decision_ids` fields. Plans that omit
`requirements` remain valid for existing `-plan` users and do not gain
criterion coverage. A review-backed criterion may declare `spec_quality` or
`deep`; Golem authors that floor into the lock, while AgentFlow remains
responsible for later review evidence and proof projection.

The #277 local-model spike locked 48/48 toy plans against AgentFlow 0.3.0 on the
first try with both a 9B dense model and a 35B-A3B MoE model. The load-bearing
request settings were thinking disabled and at least about 3,500 output tokens;
a worked example was not needed. Planning mode applies those settings only to
its model request, preserves a larger caller-provided output budget (including
a `-output-reserve` above the floor; a smaller nonzero reserve is raised to
it), and keeps one bounded repair submission after a rejected first plan.
Re-run the spike if the AgentFlow validator contract tightens.

## Enabling task mode

`-goal`, `-plan`, `-agentflow-status` and `-agentflow-resume` require AgentFlow
1.x: `agentflow --version` must report a 1.x version. An older or newer
AgentFlow is refused before any mutation, and a failed run does not ask it for
recovery advice.

- `-plan <plan.json>` — required; the path to the plan document to lock and
  execute. Passing it turns on task mode.
- `-plan-workers N` — optional, task-mode-only worker bound. The default is `1`
  (serial), and `N` must be positive. Values above `1` attempt the bounded
  initial cohort described below and fall back to the unchanged serial loop
  when fewer than two safe steps qualify.
- `-approve-plan-edits` and `-approve-plan-gates` — both required in headless
  task mode. Task mode has no TTY approver, so the run refuses to start
  unless both approval classes are opted in up front: one for step-scoped
  write/edit tool calls, one for running the plan's declared validation
  gates.
- `-agentflow-src <checkout>` — run `python3 -P -m agentflow` from a source
  checkout (`PYTHONPATH=<checkout>/src`) instead of the installed `agentflow`
  binary. A relative path resolves against `-root`, symlinks are then
  resolved, and the result must contain `src/agentflow/__init__.py`; paths
  containing the platform's path-list separator are rejected. Requires Python
  3.11+; the workspace is excluded from implicit module search. Use this when
  the CLI isn't installed on PATH.
- `-agentflow-env <NAME>` — repeatable. Forwards one named parent environment
  variable to AgentFlow and every gate it runs. Names only: the value is read
  at each launch, and an unset name fails the launch. Everything not approved,
  apart from a small baseline, is dropped; see
  [AgentFlow subprocess environment](../golem.md#agentflow-subprocess-environment)
  for the full policy.
- `-evidence <sidecar.json>` — optional. Records evidence with AgentFlow
  before the plan is locked. Accepts one JSON object or an array of objects;
  each entry needs `id`, `claim`, and `source`.
- `-review-manifest <review-manifest.json>` — optional and valid only with
  `-plan`. Records the manifest through AgentFlow, then opens explicit
  finding-linked amendment attempts for amendment-ready active findings. The
  path is resolved against the caller's cwd (like `-plan`, not `-root`) and is
  preflighted, so a missing manifest fails before any step runs.
- `-task-brief <brief.json>` — optional and valid only with `-plan`. Supplies a
  closed AgentFlow task-brief `0.1.0` document for an externally supplied plan.
  The path is resolved against the caller's cwd. Its `declared_risk` must equal
  the plan's `risk_level`. Golem always unions the plan's exact step files and
  gate labels into `candidate_files` and `validation_needs`, respectively.
  Explicit values may add context but cannot remove exact plan facts, including
  by supplying an empty array.
- `-workflow-handoff <recommendation.json>` — optional, task-mode-only input
  emitted by planning mode. It binds task execution to the recommendation that
  was visible at approval. Golem verifies its canonical plan/brief digests and
  compares its candidate with `.agent/workflow.contract.json` before
  constructing the AgentFlow client. It fails closed on a missing, changed, or
  mismatched file. Do not combine it with
  `-workflow-profile` / `-workflow-reason`.
- `-workflow-profile <profile> -workflow-reason <reason>` — optional, paired
  flags for either `-goal` or `-plan`. Both are required together and the reason
  must be non-empty. Golem forwards them to AgentFlow and previews the returned
  override; it never changes a recommendation silently or accepts a changed
  selection whose AgentFlow response lacks override provenance.

`-plan` is mutually exclusive with `-p` (one-shot mode), `-allow-write` /
`-allow-exec`, `-rag-db`, `-delegate`, `-dispatch`, and `-mcp-stdio` /
`-mcp-http` / `-mcp-tools` / `-mcp-env`. Task
mode builds its toolset from the locked plan alone, so it refuses to start
if any of those are also passed — it is a constrained proof surface, not a
general-purpose agent session with a plan bolted on.

## Inspecting and resuming an existing run

Inspect a workspace without changing AgentFlow state:

```text
golem -root <workspace> -agentflow-status
golem -root <workspace> -agentflow-status -json
```

If planning used `-agentflow-src` or `-agentflow-env`, pass those options again so status uses the same AgentFlow runner.

For a state Golem can resume or report (exit `0` or `2`), human status shows
the authoritative `next-action` state and reason, current step/gate, attempt
owner and lease, typed gate statuses, diagnostics, and the serial resume
disposition. Any suggested command is labeled display-only and is never
executed. Human status also lists each current recorded blocker, a
`blocked` or `failed` attempt close that no later attempt of the same step has
superseded, as `recorded blocker: <step>/<attempt> <event> at <time> (owner
<owner>): <reason>`. These lines are escaped like every other status line, the
reason is cut at 200 characters, and they are display-only: they never change
the exit code or the resume disposition. JSON mode relays AgentFlow's exact
`next-action --json` bytes, which carry every recorded blocker, superseded ones
included. Both forms use actor `golem`. Status first runs `agentflow --version` and
refuses an AgentFlow outside 1.x; it then reads `next-action` and, before
offering recovery, independently checks any existing proof with the read-only
`verify-proof` command.
Before returning exit `0` or `2`, status validates the typed projection's
contract fields, actor, attempt owner, lease, and recovery permissions. A
foreign, expired, malformed, or otherwise unsafe projection is displayed as
blocked and exits `3`; JSON mode still relays AgentFlow's exact bytes.
Before exit `2`, status also applies the same P0 and traceability preflight to
the locked plan that resume applies to the supplied matching plan.
When the state is `complete`, human status reads the proof pack only after
`next-action` has verified it, then shows the absolute artifact path and counts
for `passed`, `warning`, `failed`, `not_run`, `skipped`, and `not_applicable`
checks. A missing or malformed summary is an unsafe exit `3`. A merely present
proof file is never reported as verified. JSON output remains byte-exact but
uses the same proof-consistency exit decision. If `--version` or `next-action`
cannot be read, human mode prints `agentflow status unavailable:` and the
problem in Golem's words, such as `agentflow reported a version golem cannot
read` or `agentflow --version exited 1`, never AgentFlow's own output; JSON
mode emits no bytes, and status exits `3`. In JSON mode a rejected version,
like an unset `-agentflow-env` name, is also printed as one `golem:` line on
stderr; any other launch failure stays silent.

A state that fails closed (exit `3`) prints only what Golem itself can vouch
for, since AgentFlow's text in such a state is not trusted:

```text
state: state_invalid
blocking: true
projection: steps=1 attempts=1 gates=1 diagnostics=3 recorded_blockers=1 (see golem -agentflow-status -json)
resume: blocked by invalid Agentflow state
```

The state is AgentFlow's name for it when Golem knows the state, otherwise
`an unrecognized state`. The `resume:` line is Golem's sentence for the state,
or `resume: blocked:` and Golem's words for the check that refused (above).
For `file_receipts_missing` it is followed by the number of unrecorded files
and both ways past (see [Failed step runs](#failed-step-runs)). AgentFlow's
reason, step, gate, attempt, lease, diagnostics, recorded blockers and
suggested command are in `-json`.

Status exit codes are stable for scripts:

| Exit | Meaning |
|---:|---|
| `0` | Run is complete and proof is verified. |
| `2` | A safe serial resume disposition exists. |
| `3` | Setup is required, or recovery is blocked, invalid, or unsafe. |

Resume an existing run with the original plan and the ordinary headless task
approvals:

```text
golem -root <workspace> -agentflow-resume -plan <plan.json> \
  -plan-workers=1 -approve-plan-edits -approve-plan-gates
```

Resume is serial-only. It rejects evidence ingestion, review manifests,
workflow overrides, planning, one-shot, RAG, delegation, MCP, general
write/exec, and every worker count other than one. `-task-brief` and
`-workflow-handoff` remain optional: self-materialized task runs are resumable
without a handoff, while a supplied planning handoff adds its existing exact
plan/brief digest and workflow-candidate binding.

Before the first mutation, Golem requires the projection to have no diagnostics
and checks all of these bindings:

- the locked plan digest equals the canonical supplied-plan digest after
  excluding only `locked` and `locked_at`, using AgentFlow's Python JSON
  escaping and number encoding exactly;
- the execution-contract digest equals SHA-256 of the exact materialized file
  bytes;
- the existing workflow contract passes the closed-schema validator, plus the
  handoff candidate check when a handoff is supplied;
- an open attempt has a non-empty id, is owned exactly by `golem`, has a live
  or no-deadline lease, and exposes one allowed automatic non-break-glass
  `continue` action. For `attempt_timed_out` the action is `block`, the
  attempt may also be `verified`, and an advisory lease may also be expired,
  as AgentFlow allows. The independent owner check also applies under
  advisory lease policy. An open attempt on a step AgentFlow already counts
  completed (an amendment) is refused unless it timed out, or an operator
  opened it and recorded an edit in it (see
  [An edit a stopped amendment left](#an-edit-a-stopped-amendment-left));
- `step_amendment_needed` projects a completed step and one allowed automatic
  non-break-glass `amend` action. An `amend` AgentFlow allows but marks
  `automatic: false` is left to an operator;
- for `attempt_timed_out` and `step_amendment_needed`, the step has no review
  amendment that never completed. Resume replaces an attempt with the step's
  own goal, which would drop the review findings, so it refuses
  (`the step (resumability.step.id in golem -agentflow-status -json) has an
  unfinished review amendment; ...`);
- the root retains no timed-out command receipt that no later attempt can
  supersede (see [Timed-out gates](#timed-out-gates)).

Before offering or starting recovery, status and resume also independently
run `verify-proof` on any existing `.agent/proof-pack.json`. An invalid,
malformed, or unverifiable proof blocks recovery even when `next-action`
hides it behind step work or `run_unverified`: status exits `3`, and resume
exits `1` before any recovery mutation. No proof is required when the file is
absent. Resume snapshots the proof's existence and digest and checks that it
stayed unchanged during verification.

The plan digest now uses AgentFlow's exact Python JSON encoding. Workflow
handoffs saved by earlier Golem versions recorded a Go-canonicalized digest, so
a pre-existing handoff for a plan containing `<`, `>`, `&`, non-ASCII text, or
float literals fails the handoff digest check after upgrading even though the
plan is unchanged; re-run planning to refresh the handoff.

For `validation_missing`, projected command gates are paired by their filtered
plan order, not by the human validation label. Each projected label must equal
the joined plan argv. Golem knows AgentFlow's gate statuses `missing`,
`satisfied` and `failed`; it runs only `missing` gates with plan-owned argv and
never repeats a `satisfied` or `failed` receipt. Known inspection/legacy
projections do not participate in command pairing, and unknown kinds or
statuses fail closed. A step whose plan declares two command gates with
identical argv also fails closed during recovery, because positional pairing
could not be proven unambiguous under reordering.
The `enforce` lease policy fails closed for `step_unclaimed` even before any
lease exists, because claiming would enter a new finite enforced lease
mid-recovery; enforce-policy runs are therefore only ever settled up to their
interrupted attempt, never advanced to new steps. A live finite enforced lease
also fails closed for `validation_missing`, `step_unverified`, and
`step_uncompleted`, regardless of the displayed remaining time. AgentFlow's gate adapter may append `lease_renewed`, `finish-step` records
verification before its final expiry check, and `complete-step` checks expiry
before taking its separate close lock. A time estimate therefore cannot prove
no-renew, duplicate-free recovery. An operator must resolve that lease
explicitly outside Golem. Under any `enforce` policy, a `validation_missing`
attempt with a failed command gate also fails closed: blocking it would leave
`step_unclaimed`. For the same reason `attempt_timed_out` and
`step_amendment_needed` fail closed under any `enforce` policy: blocking leaves
a step to claim or amend, and AgentFlow gives an enforced claim, amendment or
reclaim a finite lease. Golem therefore never reclaims. Advisory and
no-deadline attempts retain the normal serial recovery path, except an
`enforce` attempt whose command gate failed or timed out (above).
After any attempt settlement, Golem performs one read-only progress check and
refuses to repeat a mutation when the state did not change. No-settle states go
directly into the existing serial step/tail driver. Before that tail calls
`finish-run`, resume asks `next-action` once more, as a fresh run does (step 5
of the task driver order in
[Workflow routing in task mode](#workflow-routing-in-task-mode)). If AgentFlow
still reports step or attempt work at that check, resume exits 1 without
running `finish-run` or building a proof, names the state (not the step, whose
id is AgentFlow's text), and sends you to `-agentflow-status`, which reports whether `-agentflow-resume` can
recover. With Golem as the only writer this cannot happen; it catches an
attempt another writer opened while resume ran. A failed check call also stops
resume with exit 1 before `finish-run`.

The check lets every run-phase state except `proof_failing` through. An older
proof that passed resume's initial verification may become `proof_stale`
after settlement or serial step work changes the `.agent` ledgers; the tail
can replace it after drift and run verification pass. After the final
`next-action` check and before `finish-run`, resume compares the proof's
existence and digest with its initial snapshot. A new, replaced, or removed
proof stops resume before `finish-run`.

These checks are not atomic with other writers: the snapshot does not detect
concurrent changes to other proof inputs, and a writer can still change state
between the final check and `finish-run` (kstruzzieri/agentflow#58). For
example, an attempt opened in that window can reach `finish-run`, then fail
resume's final state check.

If a proof blocks recovery, inspect it and move `.agent/proof-pack.json` out
of the workspace before running `-agentflow-status` and `-agentflow-resume`
again. The remaining state determines whether recovery must settle an
attempt, run a model in a new attempt, or only build a proof. A fresh `-plan`
run uses the `next-action` check without resume's proof preflight; it can
therefore rebuild a proof hidden by `run_unverified`.
Drift exposed by a settlement is also refused; after the serial loop,
`finish-run`'s drift audit stops before building a proof. The table describes
the state resume finds on entry.

The complete disposition table is:

| AgentFlow state | Status exit | Resume behavior |
|---|---:|---|
| `uninitialized` | 3 | Setup required; never call `init`. |
| `plan_unlocked` | 3 | Setup required; never relock. |
| `execution_uninitialized` | 3 | Setup required; never call `init-execution`. |
| `state_invalid` | 3 | Fail closed with diagnostics. |
| `step_unclaimed` | 2 | Enter the existing serial step loop; claim only immediately before model work. |
| `file_receipts_missing` | 3 | Fail closed; edits cannot be reconstructed safely. |
| `validation_missing` (no failed command gate) | 2 | Run only typed missing command gates, then finish the owned attempt; a gate error blocks it instead. |
| `validation_missing` with a `failed` command gate | 2 | Block the owned attempt with `golem: resume found failed command gate`, run none of its gates, then claim a new attempt and run the model. |
| `attempt_timed_out` | 2 | Block the owned attempt with `golem: resume found timed-out gate`, then continue from the state AgentFlow reports next: a new claim, or an amendment of a completed step. |
| `step_amendment_needed` | 2 | Open a replacement attempt with `amend-step` (reason `golem: resume replaces the step's attempt`) and run the model on the step's own goal, then its gates and `finish-step`; then continue serially. One step per resume: when another step also needs a replacement, resume stops at the step-work check before `finish-run` without building a proof, and the next `-agentflow-resume` amends it. |
| `step_amendment_needed` with `amend` marked `automatic: false` | 3 | Fail closed: an operator decides. See [An edit a stopped amendment left](#an-edit-a-stopped-amendment-left). |
| `step_unverified` | 2 | Call the fixed `FinishStep` adapter for the owned attempt. |
| `step_uncompleted` | 2 | Call the fixed `CompleteStep` adapter without re-verifying. |
| `drift_failing` | 3 | Fail closed for operator inspection. |
| `run_unverified` | 2 | Enter the serial tail; after the step-work check, call `FinishRun` once. |
| `proof_missing` | 2 | After the step-work check, call `FinishRun` once to generate and verify a proof. |
| `proof_stale` | 3 | Fail closed on entry. An initially verified proof may be replaced after settlement or serial step work, subject to the snapshot check. |
| `proof_failing` | 3 | Fail closed; preserve the failing proof. Inspect it and move it aside before retrying recovery. |
| `complete` | 0 | Report verified proof and perform no mutation. |

Status shows the failed-gate row as
`resume: block the attempt whose gate failed, then re-run the step serially`.
Exit `2` there offers an eligible retry, not a guaranteed proof. AgentFlow
credits an attempt's first matching gate receipt, so the failed receipt stays
with the blocked attempt and the new attempt gets its own gate runs. A gate
that the `risk_policy: block` setting refuses is refused again on the new
attempt until the policy changes (see [Failed step runs](#failed-step-runs)).
A timed-out gate never reaches that row: AgentFlow 1.1 reports an open
attempt holding a timed-out receipt as `attempt_timed_out` (see
[Timed-out gates](#timed-out-gates)). After the block, plan order and
`depends_on` choose which eligible step the serial loop claims first, which
need not be the step just blocked.

The lease-safety rule above overrides this table: `step_unclaimed`,
`step_amendment_needed` and `attempt_timed_out` under an `enforce` lease
policy, `validation_missing` with a failed command gate under any `enforce`
policy, and `validation_missing`/`step_unverified`/`step_uncompleted` under a
live finite enforced lease, exit `3` instead of `2`. (A live finite enforced
lease keeps its own message for the failed-gate case.) So does any state that
would exit `2` while the root retains a timed-out command receipt no later
attempt can supersede, and resume refuses it before any change (see
[Timed-out gates](#timed-out-gates)).
An existing proof that fails independent verification also overrides any
exit-`2` row, including `run_unverified`: status exits `3` and resume refuses
before any recovery mutation.

A failed run or gate blocks its attempt when it can (see
[Failed step runs](#failed-step-runs)), so `validation_missing` and
`step_unverified` now come mostly from a block that itself failed, a process
that died mid-attempt, a `FinishStep` failure, or a tree written by an older
Golem.

Unknown future states fail closed. Resume never initializes, locks, records
evidence or reviews, renews/reclaims leases, re-runs a model for an open
attempt (an open attempt whose gate failed or timed out is blocked first; the
model then runs in a new attempt), executes advisory command strings, replaces
a proof that fails initial verification, or starts parallel recovery. Normal
interactive startup only detects a case-insensitive `.agent` directory and
prints the status/resume commands; it does not inspect or mutate the ledgers.

### Failed step runs

A step's attempt fails when its agent run returns an error, when the run stops
before it finishes, or when AgentFlow's `run` returns an error for one of its
validation gates, including a gate that simply fails. A run stops without an
error when it used up `-max-steps`, hit three consecutive tool errors (default
guard denials count), repeated the same tool call with the same result three
times, or exhausted a run token budget. In every case Golem runs no further
gate and no `finish-step`, attempts to record the attempt as `blocked` in
AgentFlow's ledger with a fixed reason, and exits 1:

| Cause | Ledger reason |
|---|---|
| The journal aborted the run over an edit AgentFlow did not receipt | `golem: unreceipted edit aborted the run` |
| The run stopped at a loop cap | `golem: agent run stopped: <reason>` |
| The run was cancelled (Ctrl-C, a failed parallel sibling) | `golem: agent run cancelled` |
| The run exhausted its context | `golem: agent run exhausted its context` |
| Any other run error, such as a provider or observer error | `golem: agent run failed` |
| A gate's `run` call returned an error | `golem: gate execution failed` |

The run causes are checked top to bottom, so a run the journal cancelled is
reported as the unreceipted edit, not as a cancellation. The reasons are fixed
strings. The detail (the provider error, the gate label, its exit status) is
not in the ledger: a gate label can be a full argv, and a nonzero exit from the
`run` CLI does not prove the gate ran. The printed line names the cause in
Golem's words, then whether the attempt was recorded as blocked. It names
neither the step nor the attempt; `golem -agentflow-status -json` shows them:

```text
agentflow task failed: the agent run stopped: tool_error_cap_reached; the attempt was recorded as blocked
agentflow task failed: agentflow run exited 1; the attempt was recorded as blocked
```

`<reason>` is `step_cap_reached`, `tool_error_cap_reached`,
`repeat_limit_reached`, `budget_reached`, or `truncated`, the same tokens as the
REPL footer and the `-p` result's `stopReason`. A `truncated` reply reached the
model's output token limit and blocks the attempt even if it includes a
partial answer. On `-agentflow-resume` the same words
follow `agentflow resume failed:`. A parallel worker's failure prints the same
line, without the worker's id.

Until a new attempt of that step opens, human `-agentflow-status` shows the
block as a recorded blocker carrying the fixed reason, for example
`recorded blocker: P1/A1 blocked at 2026-10-31T15:30:06+00:00 (owner golem):
golem: gate execution failed`.

Ctrl-C during the model run cancels it, and Golem then attempts to close the
attempt with the reason `golem: agent run cancelled`. Ctrl-C during one of the
step's gates ends that `run` call, and Golem attempts to close the attempt with
`golem: gate execution failed`. The `block-step` call runs on its own
30-second deadline, independent of that cancellation (and of a failed parallel
sibling or the journal's cancel), and the runner gives the AgentFlow
subprocess up to 5 more seconds to exit after it. On Unix a second Ctrl-C does
not reach that call, because AgentFlow runs in its own process group. On
Windows the console also delivers Ctrl-C to AgentFlow, which can interrupt the
block. This bounds the block call only: it does not guarantee the block is
written, and it does not bound the recovery report that follows or the total
time before Golem exits.

When the attempt is already closed, for example because an operator ran
`agentflow fail-step` while Golem was running, AgentFlow 1.1 refuses the block
(exit 2) and appends nothing, so the ledger stays readable
(kstruzzieri/agentflow#61). The line then ends
`...; golem could not confirm the attempt was recorded as blocked; agentflow block-step exited 2`.

A high-risk gate command under `risk_policy: block` (`command_policy.risk_policy`
in `.agent/execution.contract.json`) is refused the same way on every attempt,
so resuming runs the model again and fails again. Golem passes
`--confirm-risk`, so the default `require-confirmation` policy runs such a
command. Change the policy before resuming. A plan change needs a new run:
archive `.agent/` first, because a fresh `-plan` refuses the history and resume
requires the locked plan.

A blocked attempt is closed, so, unless it was a review amendment (see below),
`-agentflow-status` reports `step_unclaimed` (exit `2`, unless the root
retains a timed-out receipt no attempt can supersede or the lease policy is
`enforce`; see below), and
`-agentflow-resume` claims a new attempt and runs the model again. Resume does
not settle a blocked attempt on its gates. When a gate errors while resume
settles a `validation_missing` attempt, resume blocks that attempt the same
way.

Edits the failed run made stay in the workspace, including an edit AgentFlow
never receipted. To retry from a clean tree, restore the modified tracked files
(for example `git restore`) and delete files the failed run created *before*
you resume. Otherwise the new attempt must record its own receipts for every
in-scope file that is still changed. After resume claims that attempt, it reads
`next-action` again and adds a `Retry context` section to the model's
instructions. The section lists the unrecorded files, quoted, and says to fix a
file that is wrong and to confirm one that is already right with an `edit_file`
whose `old_string` and `new_string` are the same unique text. That edit keeps
the bytes and records the receipt. An empty file has nothing to match, so the
model writes it again as empty. If that read fails, the model does not run and
resume blocks the attempt as it blocks a failed run.

A model can still leave a file untouched. Resume then fails before any gate
(exit `1`), leaves the new attempt open, and says how many files are
unrecorded and both ways out. The step, the attempt and the files are in
`golem -agentflow-status -json`, which reports `file_receipts_missing`
(exit `3`).

To keep the files as they are, run the `record-file-change` that
`golem -agentflow-status -json` advises for each one, then resume. Run your
AgentFlow executable once with the entries in its `args` field, from this
workspace; its `command` field shows the same invocation rendered as an
`agentflow ...` line, so do not add `args` to it. Golem's line names only the
fields AgentFlow set. Resume runs the attempt's gates and finishes it without
running the model.

To discard them, do not just restore the files. A resume would then settle the
open attempt on its gates without running the model. Block the open attempt
first, then restore, then resume:

```text
agentflow block-step <step> --root <workspace> --attempt <open attempt> --reason "<text>" --agent golem
```

The step and the open attempt are `resumability.step.id` and
`resumability.attempt.id` in `golem -agentflow-status -json`.

An attempt can still stay open: when recording the block itself fails, when
the process dies mid-attempt,
when resume's safety check before the gates refuses (as it does for inherited
edits without new receipts), or when `FinishStep` fails. A failed block
reads `...; golem could not confirm the attempt was recorded as blocked`, since
AgentFlow may still have recorded it. `-agentflow-status` reports
AgentFlow's authoritative state, and resume may settle an eligible open attempt
on its gates without running the model again, unless one of its command gates
already failed: resume then blocks it with
`golem: resume found failed command gate` and re-runs the step in a new
attempt. An open review-amendment attempt is refused, as before: its step
already counts as completed. Settling on gates does not make every open
attempt's partial work safe to settle. Check `-agentflow-status` first, and to
abandon an owned partial attempt, block it with the command above before
restoring files.

Under the `enforce` lease policy, `-agentflow-status` reports `step_unclaimed`
with exit `3` (see above), so recovery is the operator's. A failed review
amendment is blocked too, but its step stays completed. Resume does not retry
the amendment, and its findings stay unresolved: strict verification reports
the step as not completed, and non-strict verification shows them as warnings.
Addressing them needs a successful amendment from a new review-backed task.
When AgentFlow reports such a step as `step_amendment_needed` (the
amendment's gate timed out, the operator failed it, or strict verification
needs it), or an open review amendment as `attempt_timed_out`, status exits
`3` and resume refuses before any change: a replacement would run the step's
own goal without the findings. Block the attempt if it is still open, then
address the findings in a new `-review-manifest` round over the same plan. A
failed parallel worker blocks only its own
worktree's ledger: the cohort fails, the worktree is preserved and its path
printed, and the canonical ledger is untouched.

Planning mode names a stop reason too:
`golem: the planner did not submit a plan; the agent run stopped: step_cap_reached`.

#### Timed-out gates

A gate times out after its command timeout: the gate's `timeout_seconds` in
the plan, else the execution contract's
`command_policy.command_timeout_seconds` (600 by default). AgentFlow's `run`
then exits 124 and keeps the command receipt with `decision: "timeout"` (or
`timed_out: true`). Golem blocks the attempt as for any gate error. AgentFlow
1.1 refuses to complete an attempt that holds a timed-out receipt, reports
one left open as `attempt_timed_out`, and accepts the receipt in run
verification once a later attempt of the same step completes
(kstruzzieri/agentflow#60, #70; `verify-run` shows it as a `superseded_timeout`
warning). So `-agentflow-status` offers a blocked timed-out attempt for resume
(exit `2`), and `-agentflow-resume` blocks an open one, then runs the step's
model in a new attempt, or in an amendment when the step had already completed
(unless that step has an unfinished review amendment; see
[Failed step runs](#failed-step-runs)). The retry gets a fresh gate run with
the same timeout: fix the gate or its timeout first.

A timed-out receipt whose attempt completed can never be superseded. AgentFlow
1.1 cannot record that completion, but a root an AgentFlow 1.0 run left behind
can hold one, and so can a receipt whose attempt the step-run ledger does not
record under the receipt's step, or records inconsistently (under two steps,
or closed twice, which ledgers written before kstruzzieri/agentflow#61 can
hold). That root's ledger can no longer reach a
verified proof. Golem reports the first such receipt by its line in
`.agent/command-receipts.jsonl`; the receipt's id and the workspace's path are
not printed:

```text
the retained timeout receipt at .agent/command-receipts.jsonl line <n> in this workspace cannot be superseded by a later attempt, so this workspace's ledger cannot pass AgentFlow run verification; preserve the complete .agent/ directory by archiving it outside the working tree, then initialize and validate a new run; do not delete individual receipts
```

- `-agentflow-status` turns any state it would otherwise offer for resume
  (exit `2`) into exit `3`, shown as `resume: blocked: <report>`. JSON mode
  still prints AgentFlow's projection unchanged and exits `3`, with no stderr
  line. Refusals that status checks first (an unsafe or malformed projection,
  a foreign owner, a lease) keep their own reasons.
- `-agentflow-resume` refuses with the report before any change and exits `1`
  (`agentflow resume failed: <report>`). It reports the timeout only after its
  own earlier refusals (a fail-closed state, the plan and contract bindings,
  the owner and lease checks), which keep their messages.
- A same-plan `-review-manifest` round, which skips the history check in
  [Re-running a plan](#re-running-a-plan), prints
  `golem: <report>; the -review-manifest round was refused` and exits `1`
  before any AgentFlow call.

If the command-receipt ledger, or (when a receipt timed out) the step-run
ledger, cannot be read, each of these reports the read error instead: status
as `resume: blocked: <error>`, resume and the review round in their refusal.
An event in the step-run ledger that this Golem does not know (a newer
AgentFlow 1.x may add one) fails closed the same way.

The remedy is a new run. Archive the complete `.agent/` directory outside the
working tree, then start a fresh run (`golem -plan ...`, which initializes
it). Do not delete individual receipts, and do not use
`agentflow init-execution --force`: it overwrites the execution contract and
ledgers. Golem never deletes receipts and never suggests that command. As
with any move of `.agent/`, the source changes the earlier run made stay in the
workspace: restore or commit them before the new run, because run verification
needs a receipt in the new ledger for every file `git status` shows changed.
If the run came from a planning handoff, re-plan with `-goal`, or run `-plan`
without `-workflow-handoff`: the handoff check reads
`.agent/workflow.contract.json`, which went with the archive.

#### An edit a stopped amendment left

When an amendment records an edit and then stops, no attempt has verified that
edit. AgentFlow fails `verify-run` and `finish-run` on it and reports
`step_amendment_needed` with an `amend` action marked `automatic: false`,
because someone must decide whether to keep the edit. AgentFlow marks an edit
in a completed step's scope that no receipt covers the same way. Status exits
`3` and resume refuses before any change:

```text
resume: blocked: an operator must decide whether to amend the step (resumability.step.id in golem -agentflow-status -json): AgentFlow does not allow it unattended; to replace the attempt, run the amend-step AgentFlow advises with your AgentFlow executable from this workspace (fields command and args in golem -agentflow-status -json), record the edit in the new attempt, then resume
```

Golem points to these fields only when `args` holds an `amend-step`, and
names only the fields AgentFlow set: `field args` when `command` is empty.
Otherwise the line says to run `agentflow amend-step` on the step from this
workspace. Likewise, the missing-receipts advice names
`resumability.step.id` and `resumability.attempt.id` only when the state holds
them.

To keep the edit, run the `amend-step` that `golem -agentflow-status -json`
advises, then the `record-file-change` it advises next, each as above: your
AgentFlow executable once with the entries in `args`. `amend-step` names
`--agent golem`, which resume needs as the attempt's owner. `-agentflow-resume` then runs
the attempt's missing gates and finishes it without running the model. To drop
the edit, restore the file first, then do the same: AgentFlow's latest receipt
still holds the dropped content, so it counts the restored file as an edit too.

Resume settles an open amendment only when an operator opened it and recorded
an edit in it. It still refuses an amendment with no recorded edit, one Golem
opened itself (its reason starts with `golem:`), one linked to a review, and one
with a failed command gate.

## Upgrading from AgentFlow 0.x

Golem drives AgentFlow 1.x only, from 1.3: earlier 1.x releases are refused
by version. Golem relies on 1.1's timeout and amendment recovery
(kstruzzieri/agentflow#60, #70), and on 1.2's `next-action`, which answers only
from the ledger rows it validated and reports `state_invalid` when they change
during the call. 1.3 is the release CI verifies it against: `verify-run` and
`finish-run` fail on an edit a stopped attempt left unverified
(kstruzzieri/agentflow#103). On 1.2, such a run could reach `complete`
with the edit unverified. AgentFlow 1.0
moved its plan, execution contract, ledgers, drift report and proof pack to
schema `1.0.0` and gives 0.x working state no upgrade path, so Golem does not
migrate it either:

1. Finish the run with AgentFlow 0.x, or run `agentflow build-proof` with it
   and keep the proof bundle.
2. Move the workspace's `.agent/` directory aside. Re-initializing only the
   execution contract is not enough: AgentFlow keeps the old ledger rows and
   rejects them when it reads them.
3. Install AgentFlow 1.3 or a later 1.x, then re-plan with `-goal`, or
   migrate an external plan to `schema_version` `1.0.0` and review it again
   before `-plan`.

What Golem does with 0.x state:

- `-plan`, `-agentflow-resume` and `-goal` refuse a workspace when
  `.agent/plan.lock.json`, `.agent/execution.contract.json`, or any row of the
  four execution ledgers has a schema major other than 1. The refusal names the
  file (and line) and makes no AgentFlow call. For `-goal` this check runs
  before the locked-plan and non-empty-draft refusal, which still applies to a
  1.x plan.
- A plan file whose `schema_version` major is not 1 is refused before any
  AgentFlow call.
- `-agentflow-status` stays read-only and exits 3. AgentFlow 1.x reports a
  workspace whose plan lock is 0.x as `state_invalid`, and its `next-action`
  diagnostic, which `-agentflow-status -json` shows, names the incompatible
  version (for example `plan-lock schema_version 0.3.0 is incompatible with
  supported 1.0.0`). When the
  execution contract is 0.x, `agentflow doctor` adds AgentFlow's own upgrade
  remedy: run `build-proof` with the older AgentFlow and keep the bundle. Follow
  the steps above; they move `.agent/` aside, which AgentFlow's remedy to
  re-initialise execution state does not do. A partial tree can show a setup
  state instead, such as `execution_uninitialized` when the execution contract
  is missing.

## Workflow routing in task mode

An external plan without `-task-brief` remains backward-compatible through a
conservative exact-fact projection: `task_type` is fixed to `feature`,
`declared_risk` comes from the plan, and candidate files and validation needs
come from its steps and gates. Security sensitivity, blast radius, and size stay
absent. This deliberately floors an underspecified low-risk legacy plan at
AgentFlow's medium-feature route; missing signals cannot select docs-only or
small-bugfix. Use an explicit brief when a lighter or stricter task type is
known. Exact plan files and gate labels remain authoritative and are unioned
into that brief, so a claimed small scope cannot hide a larger locked-plan
scope. Golem still does no local classification.

For an external plan, the task driver order is:

1. Probe the base and workflow-routing CLI surfaces.
2. Ask AgentFlow for the route and print it at task startup, before `init` or any
   other `.agent` mutation.
3. When a review manifest is present, probe review ingestion; then initialize,
   record evidence, lock the plan, and materialize that exact
   recommendation once through AgentFlow. A same-plan `-review-manifest`
   round over retained execution history differs: in step 2 it checks the
   route against the existing `.agent/workflow.contract.json` before printing
   it, and it does not materialize the route again (see
   [Re-running a plan](#re-running-a-plan)).
4. Initialize execution, run plan steps and declared gates, and print the same
   route again immediately before review-manifest ingestion.
5. Golem picks each step with `next-step --explain`. When AgentFlow reports
   `open_attempts` or `dependencies_unmet` (step work remains, but no step is
   eligible), the run stops before any review manifest is recorded and before
   `finish-run`. The line names the reason in Golem's words and counts
   AgentFlow's diagnostics, for example `agentflow reports open attempts and no
   eligible step; agentflow diagnostics: 1`, and sends you to
   `-agentflow-status`. A same-plan `-review-manifest` round
   over a run that died with an attempt open stops here. A reason code this
   Golem does not know (from a newer AgentFlow) or an invalid AgentFlow state
   also stops the run. After `steps_complete` and any review amendments, ask
   `next-action` whether step work remains, and continue only from a run-phase
   state (`run_unverified`, `drift_failing`, `proof_missing`, `proof_stale`,
   `complete`). `proof_failing` exits 1 and points at `.agent/proof-pack.json`,
   preserving that proof. `steps_complete` does not decide whether a completed
   step needs `amend-step`, and another writer can open an attempt after the
   loop, so any other state or a failed `next-action` call also stops before
   `finish-run`. A remaining-work
   error names the state and sends you to `-agentflow-status` for
   recovery checks, including independent verification of an existing proof.
   Status does not check resume's supplied-plan and handoff bindings, which
   require those inputs.
   An attempt left open after its gate failed (the block itself failed, the
   step-run ledger could not be read, the process died, or an older Golem
   wrote it) is blocked by `-agentflow-resume`, which then re-runs the step in a
   new attempt (see the failed-gate row in
   [Inspecting and resuming an existing run](#inspecting-and-resuming-an-existing-run));
   Golem otherwise blocks such an attempt itself (see
   [Failed step runs](#failed-step-runs)).
6. Let `finish-run` build and verify proof under the materialized policy.

For a planning-mode handoff, Golem first validates the saved recommendation,
matches the loaded plan and task brief to their approved digests, and compares
the candidate with AgentFlow's existing workflow contract before any AgentFlow
call. The driver then probes the CLI, prints the saved route, and follows the
same execution sequence while skipping both `recommend-workflow` and
`workflow-contract`; the approved candidate is not materialized twice.

### Re-running a plan

A fresh `-plan` or `-goal` needs a workspace with no AgentFlow execution
history. Before any AgentFlow call, Golem refuses one whose `.agent/` still
holds AgentFlow's canonical execution state: `execution.contract.json`, or rows
in `step-runs.jsonl`, `command-receipts.jsonl`, `file-receipts.jsonl` or
`verification-runs.jsonl`. AgentFlow's `lock-plan` would otherwise overwrite the
locked plan under the ledgers recorded against it. The refusal names the first
artifact found and exits 1:

```text
golem: refusing a fresh -plan run: .agent/ holds AgentFlow execution history (.agent/step-runs.jsonl has 3 entries); run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over
```

This includes repeating the same plan after it finished. The one exception is
review ingestion: `-plan <plan> -review-manifest <manifest>` still runs over a
workspace with history when `<plan>` is the same plan as the locked
`.agent/plan.lock.json`, compared without its lock fields, because
`-agentflow-resume` does not take review manifests and relocking an identical
plan keeps the ledgers and the execution contract consistent. That round still
refuses a root that retains a timed-out command receipt no later attempt can
supersede (see [Timed-out gates](#timed-out-gates)). The condition is
"same plan plus a manifest", not "the run finished": over an unfinished run the
same command first runs the remaining steps, as `-review-manifest` documents.
Repeat the original `-task-brief`, `-workflow-profile` and `-workflow-reason`,
or `-workflow-handoff`, on that run: over retained execution history Golem
verifies that the candidate route matches the existing
`.agent/workflow.contract.json` in full before any AgentFlow mutation and skips
re-materializing it, failing closed if the existing contract is missing,
malformed, or does not match. The relock restamps `locked_at`, so a verified
proof becomes `proof_stale` until the round's `finish-run` rebuilds it; if the
round stops before that, run it again. A review manifest with a different plan
is refused, with a note that the plan must match. A locked plan with no execution contract, which is
the state a `-goal` handoff leaves, still runs, and so do a missing `.agent/`
and AgentFlow's pristine `init` scaffold.
`-agentflow-resume` is not affected. Moving `.agent/` aside keeps the earlier
run's history, but does not undo the source changes that run made. The check
reads only those five files, so a partial manual cleanup that keeps attempt
pointers or receipts elsewhere under `.agent/` is not detected. It is a
single-operator preflight, not a lock against a concurrent writer.

The workflow contract may require gates or capabilities beyond what the loaded
plan/run supplies. Golem does not invent a security scanner, review agent,
capability receipt, waiver, manifest, or plan gate, and it does not claim that
direct contract materialization hydrates those declarations into the plan.
AgentFlow remains responsible for interpreting the contract under its own
validation and proof semantics. In particular, `spec_quality` and `deep`
policies can require a recorded review run at adequate depth; without one,
Golem fails closed and surfaces AgentFlow's failed
`required_review_satisfied` proof check as the actionable error.

## Locked step instructions

For a plan with `requirements` or design-decision fields, each model run is
instructed from a deterministic projection of the locked plan: the objective,
invariants, non-goals, current step preconditions/action/files/expected diff,
validation labels and structured command argv, plus only the traceability rows
selected by that step. Requirement text appears once even when several selected
criteria share it. Design decisions are selected only from the current step's
`design_decision_ids`, then emitted in plan declaration order; each selected
decision's optional references retain their declaration order. Unselected
decisions are excluded. A traced step with no selection still receives the
enriched plan/step header and an explicit empty section for the family the plan
uses.

Legacy plans with neither traceability family retain the previous minimal
instruction bytes exactly. Requirement-only plans with no design fields also
retain their existing expanded instruction bytes exactly. Before AgentFlow is
probed or initialized, evidence is recorded, or a step is claimed, task mode
rejects malformed, schema-incompatible, duplicate, blank, or dangling design
traceability alongside the existing requirement checks. The
proving-gate/review-floor requirement remains an intentional Golem strictness:
AgentFlow currently locks a criterion that is step-mapped but has neither
verification mapping.

AgentFlow owns design-decision proof coverage and independent verification.
Golem consumes the locked fields for step instructions and never creates or
patches a sidecar, coverage row, check, or other proof metadata.

## Review amendments

With `-review-manifest`, task mode completes any ordinary eligible steps, prints
the selected workflow route again, and then calls `record-review --json`.
AgentFlow validates and records the review
evidence before Golem opens an amendment. Golem then validates the returned
projection against the loaded plan and fails before model edits when it is
malformed. The `review_run_id` must match `RR-<UTC timestamp>-<8 hex>`, every
finding needs a non-empty `finding_id`, and (under `amendment_ready: true`)
finding ids must be unique. A finding Golem is about to turn into work is
validated further: its `severity` must be a known value and, if present, its
`location` well-formed; it must carry `owning_step`, `claim`, and
`suggested_fix`; and its `owning_step` must name a locked step.

Only `amendment_ready: true` findings with status `open` or `accepted` become
work. Golem groups them by locked plan order, preserves manifest order within
each step, and opens one `amend-step` with every canonical
`RR-...#finding-id` reference in that group. The model receives the locked step
slice plus only those references, claims, optional locations, and suggested
fixes. The amendment uses the same scope guard, mutation journal, file
receipts, structured gates, and `finish-step` path as an ordinary attempt.

Legacy runs with `amendment_ready: false` and inactive `fixed`, `rejected`, or
`superseded` findings are printed with their reference and status but never
open attempts. Because such findings are display-only, an unrecognized
`severity` or `status`, or a location Golem never consumes, degrades them to
display-only rather than aborting a completed run — only findings queued for
amendment are strictly validated. Golem does not infer ownership, mark findings
fixed, or rewrite review state. After an amendment, the recorded review may still block
`finish-run`; that failure and AgentFlow's recovery state are reported until a
new authoritative review manifest records the updated finding status.

## Proof-mode guards

- **`.agent/` is opaque to the model.** Every path under `.agent/` is denied
  for both read and write, matched case-insensitively on the path's first
  segment, so the model can neither read nor forge AgentFlow's proof state.
- **Edits are confined to the step's effective scope.** For the step
  currently claimed, the allowed set is `step.files` intersected with the
  plan's `allowed_files`, minus `blocked_files`. This mirrors AgentFlow's own
  `record-file-change` scope check exactly, so Golem's pre-write guard and
  AgentFlow's receipt-time check cannot drift apart.
- **No free-form command execution.** Proof mode does not attach the
  `run_command` tool. The only commands that run are the plan's structured
  command gates, dispatched through AgentFlow's `run` subcommand as an argv
  slice — never built or interpreted as a shell string.
- **Every applied edit is receipted.** Each write goes through a journal that
  calls AgentFlow's `record-file-change` for that step and attempt. If a
  receipt call fails, that failure is fatal to the run: the run context is
  cancelled and the model cannot continue past an edit AgentFlow doesn't know
  about.

## Authoring the plan

AgentFlow's `finish-run` drift audit compares the workspace against its git
baseline and flags any changed file not covered by the plan's `allowed_files`
as out-of-scope drift. AgentFlow writes its own proof state under `.agent/`
during the run, so that path must not read as drift: either add `.agent/` to
the workspace's `.gitignore`, or include `.agent/` in the plan's
`allowed_files` (as the fixture at `testdata/agentflow/plan.json` does).
AgentFlow does not manage `.gitignore` itself, so one of the two is required
for `finish-run` to pass. This is independent of Golem's model-facing guard,
which denies the model any access under `.agent/` unconditionally, whatever
`allowed_files` says.

For traced plans, every acceptance criterion must appear in at least one
step's `criterion_ids`. Each command gate that proves a criterion repeats that
ID in its own `criterion_ids`, which must be a subset of the parent step's
mapping. Criteria intended for semantic review instead declare a
`review.minimum_depth`; Golem does not synthesize or cache review results.

## Scope and deferrals (P0)

With `-plan-workers` above `1`, task mode may run one initial cohort only from a
fresh, clean Git root and only when the plan has a dependency edge. Qualifying
steps have no dependencies, and their exact literal files must equal effective
scope, exclude `.agent`, `.git`, and blocked paths, and be pairwise disjoint
under case-insensitive equality and ancestor checks. Existing paths must be
tracked regular files at the recorded base; new paths must be unignored with
safe parents. Symlinks, directories, or ambiguous ownership fall back to
serial. Tracked candidates marked `assume-unchanged` or `skip-worktree` are not
eligible; either flag anywhere in the tracked canonical tree disables the
optional cohort so gates cannot verify different bytes in a fresh worktree.
Sparse checkouts carry those flags pervasively, so parallel mode always runs
serially there. A dirty or non-toplevel canonical root is not a fallback case:
task mode refuses to start, because promotion must never race uncommitted
work. It prints `agentflow task failed: the task did not finish` without the
offending path, a name the repository chose; `git status` shows it.
Each worker runs fresh in its own detached worktree after an opaque
copy of canonical `.agent/` state. Golem validates worker diffs, promotes only
those source bytes, and lets AgentFlow perform dry-run then real ledger
aggregation; AgentFlow does not merge source files. Dependent work then
continues serially in the canonical root, which calls `finish-run` exactly
once.

A worker change that is, or is referenced by, an agent instruction or
harness file (see [Harness files always prompt](../golem.md#harness-files-always-prompt)) refuses the
whole promotion before any byte is applied: `agentflow task failed: golem
refused to promote the parallel workers' changes: a changed file is, or is
referenced by, an agent instruction or harness file, or could not be verified;
the worker worktrees were preserved`. It names no path, since the covered
file and its reference are names the repository chose.

Deterministic promotion, dry-run, or collision failures roll back canonical
promotion. A collision the real aggregation finds prints `agentflow task
failed: the worker ledgers collided`; one the dry run finds prints `agentflow
task failed: the dry run of ledger aggregation failed`, as does any other
dry-run failure. Neither shows AgentFlow's collision kinds. During
integration Golem holds an exclusive OS-level file lock under the Git dir —
the kernel releases it if the process dies, so a crash cannot leave the
workspace permanently locked, and the lock file itself persists between runs
by design. Golem anchors
file operations to the opened canonical root, and compares path bytes, mode,
and identity before both promotion and rollback. Canonical drift is therefore
reported instead of overwritten. An ambiguous real aggregation failure
preserves promoted bytes; later serial or proof failures retain aggregated
canonical state. Every failure keeps the worker roots. After successful proof
Golem attempts cleanup; cleanup failures warn without invalidating that proof.

Still deferred:

- Semantic verification — P0 gates are mechanical, command-based checks only
  (`kind: command`); there is no model-judged review of a step's output.
- Parallel resume, dynamic waves, retries or reclaim, shared-tree/process/host writers,
  glob/directory ownership, and merge or conflict automation. This is not a
  scheduler or general parallel execution mode.

Golem reads `next-action`'s state to choose a resume disposition and, before
`finish-run`, to confirm no step work remains. Its suggested command is
advisory only: on a failed run Golem prints the state, says that a suggested
command is in `golem -agentflow-status -json`, names the fields that hold it
(`command`, `args` or both, whichever AgentFlow set), counts AgentFlow's diagnostics, and never executes the command. Proof state stays entirely
adapter-driven, through the same typed calls the driver made on the way in.
