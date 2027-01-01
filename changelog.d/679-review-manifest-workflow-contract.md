### Fixed — Preserve AgentFlow workflow contract on `-review-manifest` rounds (#679)

A same-plan `golem -plan <plan> -review-manifest <manifest>` round over retained AgentFlow execution history no longer re-materializes `.agent/workflow.contract.json` unconditionally:

- **Pre-mutation verification:** Before `init`, evidence recording, `lock-plan`, or any other AgentFlow mutation, Golem obtains the candidate route through the read-only `recommend-workflow` path and verifies the complete existing `.agent/workflow.contract.json` via `WorkflowRecommendation.VerifyMaterializedWorkflowContract` (checking profile, proof policy, review depth, required capabilities, validation policy, and selection provenance).
- **Fail-closed refusal:** Missing, unreadable, non-regular, malformed, or mismatched workflow contracts are refused before any AgentFlow mutation, leaving `.agent/` unchanged with actionable guidance to repeat the original `-task-brief`, `-workflow-profile` / `-workflow-reason`, or `-workflow-handoff` flags.
- **No redundant materialization:** When verification passes, Golem skips `workflow-contract` rematerialization and proceeds with review ingestion and proof verification; the `-workflow-handoff` path and its stronger canonical plan/brief bindings remain unchanged.
