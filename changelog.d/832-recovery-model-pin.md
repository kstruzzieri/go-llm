### Fixed — Pin final-answer recovery to the reasoning model (#832)

- `agent.Orchestrator` now stamps `provider.ChatRequest.Provider` and `provider.ChatRequest.Model` on the `#767` thinking-only answer-recovery step from the reasoning step's `RouteOutcome.ActualModel`, keeping tools disabled on the recovery request.
- `agent.NewRouterModelCallerWithChain` and Golem's configured chain caller validate pinned requests against the admitted preferred chain before routing and execute them with a single-entry `StrictChain`, preventing tool-free recovery calls from drifting to another model in the chain.
- When the pinned reasoning model cannot be routed or reached on the recovery step, the run finishes cleanly via the reasoning step's empty-answer path instead of falling back to a model that never produced the reasoning, while still propagating caller cancellation and observer errors.
