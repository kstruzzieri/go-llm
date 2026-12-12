### Added — Export Golem's per-use-case capability requirements (`agent.UseCaseRequirements`) (#738)

Exported `agent.UseCaseRequirements() map[string]provider.Capability` so hosts that embed Golem (such as Firn IDE) can pass the exact same `configview.BuildInput.Requirements` table as `golem models -json` without maintaining a duplicate copy.

- Declares Golem's consumer call shapes (`agent`, `planning`, `chat`, `analysis`, `embedding`, `completion`) and returns a fresh map on each call.
- `cmd/golem`'s `golemViewRequirements` now delegates directly to `agent.UseCaseRequirements()`; `golem models` output is unchanged.
