### Fixed — Single-resolution SQLite hardening and checkpoint lease canonicalization (#931)

- Resolve the checkpoint database `sqlitedsn.Target` once upfront in `cmd/golem/checkpoint_store.go` before workspace-boundary validation, directory creation/chmod, exclusive `.lock` acquisition, and SQLite open, so symlinked parent/dotfile spellings of one checkpoint database share a single lease and re-secure `target.Disk` directly via `memory.SecureResolvedDBFiles`.
- Retain the configured-path checkpoint lease alongside the canonical lease when they identify different lock files, preserving exclusive ownership while an older Golem session remains running. Release both leases on close or a failed open.
- Preserve existing shared directory permissions when checkpoint files or the checkpoint directory are symlinked, while keeping dedicated checkpoint directories private and database files at `0600`.
- Switch `golem/session.go`, `fingerprint/shared.go`, and `cmd/golem/index.go` (plus `cmd/golem/index_generation.go`) from re-resolving `memory.SecureDBFiles(path)` to securing the opened database file directly via `memory.OpenHardenedDBDisk` / `sqlitedsn.MainFile` and `memory.SecureResolvedDBFiles`.
- Extend `internal/sqlitedsn` opener guards and add symlinked-alias checkpoint lease canonicalization and `SecureResolvedDBFiles` hygiene tests.
