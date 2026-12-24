### Changed — compact `<=3`-line interactive TTY startup header and `-v` / `/status` diagnostics (#946)

- Default interactive TTY `golem` startup (without `-v`) now prints a compact header of at most 3 lines on stderr cleanly sized for 80 columns:
  - Line 1: `golem · model profile: <id> · <model> on <provider> (<locality>)` (omitting `model profile:` when no Model Profile is active).
  - Line 2: `<workspace> (<state>) · runtime: <profile> · mode: <mode> · <checkpoints>` (using the read-only checkpoint snapshot peek without acquiring an eager `.lock`).
  - Line 3: mandatory `commands` disclosure driven by `Runtime.EffectivePermissions()` (preserving the unsandboxed host files+network warning or active Seatbelt/Bubblewrap policy even under `-mode plan`; omitted in `Inspect` for a 2-line header). It is never shortened; a policy wider than the terminal wraps at a word.
- Moved the 6-line ASCII banner, routine already-covered destination manifest table, standalone `/status` hint, and full multi-row `golem` startup block behind `-v`, while keeping full multi-row diagnostics in both `-v` and REPL `/status`.
- Preserved all critical disclosures without `-v`: full remote destination disclosure before any interactive consent prompt (`[y/a/N]` / `[y/N]`), interrupted-undo (D5) recovery warning, unapproved project-context review (`AGENTS.md` / `/trust`), and `needs attention` blocks beneath the compact header, as well as existing non-TTY, piped REPL, headless `-p`, and AgentFlow startup contracts.
