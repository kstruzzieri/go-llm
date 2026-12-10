### Added — Declared read-only toolchain roots and env tables for the Linux Bubblewrap sandbox (#883)

Measured distro (`golang-go`, `python3`, `git`) and `/usr/local` (`go`, `python3`, `git`) toolchains under Bubblewrap on Ubuntu 24.04.5 LTS and extended the `#722` declared-toolchain support to `SandboxRuntimeBwrap`:

- `agent/tools`: `SandboxRuntimeBwrap` now honors `SandboxConfig.ReadOnlyRoots` (`--ro-bind` after the private `/tmp` mount, never writable), `SandboxConfig.Env` (`GOMODCACHE`, `GOPROXY=off`, `GOTOOLCHAIN=local`, `GOFLAGS=-buildvcs=false`), and `SandboxConfig.TempEnv` (`GOCACHE=/tmp/gocache`). `DeveloperDirectory` remains macOS Seatbelt only and is still refused by Bubblewrap with `ErrSandboxPolicy`.
- Construction applies the same declared-root admission checks as Seatbelt, plus Linux broad-root and `/proc`, `/dev`, `/sys` rejections; workspace overlap is checked at validation, tool construction, and per-command preparation.
- `cmd/golem` and `golem`: `-sandbox-read-root`, `-sandbox-env`, and `-sandbox-temp-env` now accept `-sandbox bwrap` in addition to `-sandbox seatbelt`, while `-sandbox-developer-dir` stays Seatbelt only. `golem.CommandPermissions.Limits` names `declared read-only roots` when Bubblewrap has declared roots, and approval previews and keys include declared roots and toolchain env entries.
- `docs/golem.md` and `docs/library.md`: document which platforms honor each sandbox toolchain flag and the Linux Bubblewrap toolchain recipe.
