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

### Configuration & Profiles

**Curated Profile**:
A vetted, credential-free model configuration bundled with `go-llm` and immutable at runtime.
_Avoid_: Built-in preset, default config

**Managed Profile** *(planned)*:
A user-installed profile or recipe carrying external-generator provenance, treated by UI hosts as read-only and copy-on-edit to prevent drift.
_Avoid_: Synced profile, generated template


