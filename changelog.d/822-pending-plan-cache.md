### Fixed — Scope pending tool plans per call so concurrent runs do not evict each other (#822)

- Added `agent.ToolCallScope(ctx)` backed by a fresh per-dispatch random scope token attached across each tool call's `Plan` and `Invoke` in `agent/dispatch.go` and `agent/dispatch_parallel.go`.
- Replaced the one-slot pending plan caches in `agent/tools` (`execPlanCache` for `run_command`/`start_command`, `mutatingBase` for `write_file`/`edit_file`, and `PromoteArtifact`) with a shared bounded, TTL-expiring `pendingPlanCache` keyed by `(ToolCallScope(ctx), argsHash)`.
- Concurrent runs sharing a tool instance can now plan and execute different arguments without evicting each other's plans, while cross-run consumption, mismatched arguments, expired plans, and `#584` approval-state flips continue to fail closed.
