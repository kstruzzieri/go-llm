### Fixed — Golem reports missing `context_window` honestly at startup and in `/model` instead of promising a safe 8192-token fallback (#890)

Golem's input-ceiling status line (`/model`, `/model set`) and startup/`/status` needs-attention entry no longer label an 8192-token default ceiling as a `safe fallback` when models lack a known `context_window`.

- `inputCeilingResolution.line()` and `inputCeilingResolution.problem()` now report `default` with the exact cause (missing `context_window`, failed model lookup, recommendation without known windows, or output reserve consuming every known window) and state clearly that the router refuses models without a known `context_window`, distinguishing routes where another eligible candidate has a usable window from routes where every goal will be refused.
- Added regression tests in `provider` verifying that missing `context_window` and oversized-prompt rejections produce distinct per-model error messages on global, strict-chain, and non-strict-chain paths while preserving `errors.Is(err, provider.ErrBudgetExceeded)`.
