### Fixed — Shutdown post-run git-check notices and multi-line `/jobs` notes (#871)

- `/jobs` and `/jobs stop` now split multi-line backend notes (such as post-run git-check notes joined with `\n`) and render every non-empty line with its own `  note: ` prefix through `sandboxNoticeLine`, preserving control-character escaping, credential screening, and Seatbelt blocked-load guidance on lines 2+.
- `BackgroundManager.Shutdown()` now waits for buffered post-run sandbox notice callbacks to finish delivering before returning, while keeping normal job completion (`job.done`) unblocked by slow terminals.
- Exiting the REPL (via `/exit`, `Ctrl-D`, double `Ctrl-C`, or read error) now leaves idle-prompt mode before unbinding the line source and tearing down background managers, so shutdown post-run git-check notices print cleanly without being dropped or followed by a spurious `golem> ` prompt.
