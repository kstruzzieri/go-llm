---
status: accepted
---

# Golem Workbench host and build architecture

`go-llm` will ship **Golem Workbench** (`golem workbench`) as a standalone, pure-Go local browser tool built from `//go:embed` static ES modules and inline SVG over versioned `/api/v1/*` JSON endpoints, superseding the unshipped `golem ops serve` `html/template` fragment renderer from `#654`. `go-llm` and desktop IDE UI Hosts (such as Firn IDE) share the Go projection, display-formatting, and configuration core (`config`, `configview`, `profiles`, and pure projections), while each UI Host maintains its own native frontend rather than sharing a JavaScript bundle. Go composes display view-models alongside raw v1 projections so client ES modules remain thin DOM renderers and all honesty and formatting rules stay unit- and mutation-tested in `go test ./...` without Node.js in CI. New Workbench projections (`internal/opsview`, `internal/runview`, `internal/evalview`) remain `internal/` until a second Go consumer schedules adoption, avoiding premature `apidiff` stability lock-in while keeping every projection HTTP-free. Promoting a projection for external Go adoption (for example, `opsview`, whose `Input` currently embeds `internal/opsbackend.Observations`) requires defining an explicit public input or snapshot-only contract rather than exporting internal collectors.

## Considered Options

- **Shared React/TypeScript frontend embedded in both `go-llm` and desktop IDE hosts:** Rejected because it pulls Node/Vite into `go-llm`'s `CGO_ENABLED=0` GoReleaser and CI toolchain, breaks plain `go install` unless built bundles are committed, and couples independent host release schedules and credential-handling models to `go-llm`.
- **Keep `#654` PR B as `html/template` fragments:** Rejected because server-rendered HTML fragments become brittle for interactive Pareto plots, baseline run comparators, diff filters, and Stage 2 config forms; pivoting to versioned JSON endpoints (carrying Go-composed display view-models alongside raw snapshots) lets `#654` PR B ship directly as the reusable Workbench shell and Tab 1 without sacrificing Go test coverage of display rules.
- **Separate repository/binary (e.g., standalone desktop app) for the Workbench:** Rejected to avoid maintaining an extra repository and separate release pipeline alongside `go-llm` and its IDE consumers.

## Consequences

- `go-llm` stays 100% pure Go with zero Node.js dependencies in CI, Docker, or GoReleaser.
- `golem workbench` is scoped strictly to operational observation, profile/recipe management, and benchmark/eval analysis; chat and code editing remain in IDE hosts and Golem CLI.
- `golem ops` (table, `-json`, `-watch`) remains unchanged for terminal checks, while the unshipped `golem ops serve` name is retired in favor of `golem workbench`.
- Honesty and formatting rules stay in Go (`internal/opsview` and future projections) rather than being duplicated in untested client JavaScript.
