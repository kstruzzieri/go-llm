# go-llm

Shared Go library and CLI runtime for local and hosted LLM integration, agent orchestration, operational observation, and evaluation.

## Language

### Surfaces & Hosts

**Golem Workbench**:
The standalone, interactive local browser application for operational observation, profile and recipe management, and benchmark/eval analysis (not a chat or code editor).
_Avoid_: Golem UI, Golem Console, Ops Server, Studio

**UI Host**:
A frontend environment—such as Golem Workbench or Firn IDE—that renders views over `go-llm`'s shared projection and configuration core.
_Avoid_: Frontend client, dashboard app

### Evidence & Evaluation

**Operational Observation**:
Point-in-time evidence reported by a local inference backend about reachability, model residency, and recent retained request statistics.
_Avoid_: Backend telemetry, live metrics, status dump

**Model Benchmark**:
A Level 1 evaluation measuring a model or profile's quality, tool use, restraint, safety, or latency against fixed traces or probes.
_Avoid_: Eval, workflow test, smoke run

**Workflow Eval**:
A Level 2 end-to-end comparison of harness, workflow, and model pairings across isolated tasks graded by holdout tests and scope checks.
_Avoid_: Model benchmark, trace replay, unit test

**Artifact Root** *(planned)*:
An explicitly registered local directory from which evaluation or benchmark records are read without coupling to a specific repository layout.
_Avoid_: Eval folder, repo path

### Runtime & Audit Records

**Run Telemetry**:
Content-light operational metadata recorded for completed Golem steps and runs (durations, token counts, statuses, and estimated cost where priced), excluding prompts and tool outputs.
_Avoid_: Run trace, session log, backend metrics

**Run Trace**:
A content-full record of a Golem run containing prompts, message history, and tool results, treated as sensitive user data.
_Avoid_: Telemetry, audit log

**Mutation Receipt**:
A signed record attesting to one phase (`intent` or `applied`) of a workspace file mutation, independently verifiable for signature integrity; proving a completed mutation requires matching verified intent and applied receipts.
_Avoid_: Audit log, checkpoint diff, proof pack

### Runtime Authority & Permissions

**Runtime Profile**:
The immutable authority ceiling (`Inspect` or `Trusted`) chosen when starting a runtime, fixing which tool classes may ever be mounted. A third name, `Preview`, is reserved: selecting it is refused.
_Avoid_: Permission profile, mode, security mode

**Permission Mode**:
The session-level operational posture (`plan`, `ask`, `edit`, or `auto`) governing which admitted capabilities are active and which actions auto-approve within the active Runtime Profile.
_Avoid_: Runtime profile, trust level, approval profile

**Workspace Mutation Generation** *(planned, ADR 0006)*:
The session-owned monotonic counter advanced before every journaled Golem write (`write_file`, `edit_file`, `promote_artifact`, `/undo`, `/rewind`) to invalidate exact command grants. Commands, MCP servers and processes outside Golem do not advance it.
_Avoid_: Commit counter, journal sequence, workspace version

**Exact-File Grant** *(planned, ADR 0006)*:
A session-scoped approval grant authorizing `write_file` and `edit_file` on one verified canonical workspace-relative path, distinct from blanket `all-edits` and recorded under `go-llm/mutation-approval/v2` as `grant_file`. Its first recorded use moves the workspace's checkpoint store to schema v5.
_Avoid_: Path wildcard grant, directory grant, persistent file grant

### Configuration & Profiles

**Model Profile**:
A named provider, model, and routing configuration stored in the profile store and selectable for a run.
_Avoid_: Config preset, provider profile, bare "profile" when ambiguous with Runtime Profile

**Curated Profile**:
A vetted, credential-free Model Profile bundled with `go-llm` and immutable at runtime.
_Avoid_: Built-in preset, default config

**User Profile**:
A user-authored Model Profile stored privately on disk and freely editable.
_Avoid_: Custom preset, local profile

**Managed Profile** *(planned)*:
A user-installed Model Profile or recipe carrying external-generator provenance, treated by UI hosts as read-only and copy-on-edit to prevent drift.
_Avoid_: Synced profile, generated template


