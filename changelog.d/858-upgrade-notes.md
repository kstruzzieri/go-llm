### Changed — v0.9.0 consumer upgrade notes (#858)

Read this before upgrading from v0.8.0. Consumers on older pins must also apply
the earlier upgrade notes. The
[v0.9.0 upgrade guide](docs/releases/v0.9.0.md) has the full details, known
issues and API compatibility summary.

- `apidiff -m` reports one incompatible exported change since v0.8.0:
  `memory.RecordStoreConfig` is no longer comparable after gaining
  `OnKeyCreated` (#902). All other exported additions are compatible.
- Declared read-only toolchain roots are opt-in on both macOS Seatbelt (#722)
  and Linux Bubblewrap (#883); `-sandbox-developer-dir` stays Seatbelt only and
  the host runtime refuses all four flags. `agent/tools`' sandboxed exec and
  background constructors now wrap `ErrSandboxPolicy` on backend build or
  workspace-overlap failures.
- Golem's own git calls refuse a planted bare repository (#803): parallel task
  mode requires git 2.38+, workspace `git` binaries are refused, local config
  includes disable the git context block, `PATH` is filtered, and
  `core.fsmonitor` is disabled in parallel task mode. Set
  `safe.bareRepository=explicit` for your own git, editor and scripts.
- Post-run git metadata checks are on by default on both Linux Bubblewrap
  (#802) and macOS Seatbelt (#885), renaming new git machinery in place with
  recovery notes or a WARNING. Under Seatbelt, foreground, scratch and verifier
  commands now terminate their process group on exit (#908), and approved
  programs automatically load their linked Mach-O libraries (#923).
- `config` loaders and `Document` setters now refuse invalid UTF-8 (#894, #899)
  instead of rewriting to `U+FFFD`; `llm-bench` without `-judge-model` stops on
  a `models.json` load error. `Document` saves (and direct `json.Marshal`) no
  longer emit `"timeout": "0s"` for zero timeouts or empty `models`/`defaults`
  sections (#912).
- Every SQLite store, Golem, `go-llm-mcp`, and `llm-bench` now shares one path
  and URI resolver (#680, #886, #891), pinning resolved paths across later
  connections and refusing `#fragment`, `vfs`, malformed queries, and ambiguous
  `mode`/`busy_timeout` options. `feedback.NewSQLiteWeightReader` sets
  `PRAGMA query_only=1` (needs `GODEBUG=urlmaxqueryparams` >= 4 if set).
- Added the read-only `golem workbench` loopback console (Ops, Runs, and
  Profiles & Recipes — #654, #937), separated Golem startup output (#857), and
  safe-cause failure lines (#917).
