### Added — Recipe execution hints and inline REPL context mentions (#945)

- **Optional recipe execution hints (`recipe`, `golem`, `cmd/golem`, `internal/configproj`)**:
  - Added optional `read_only` (`bool`) and `max_steps` (`int`, `0..200`) fields to version 1 `.recipe.json` documents while preserving closed-schema validation (`DisallowUnknownFields()`, duplicate/case-variant/scalar-container checks) and full backward compatibility with existing v1 recipes.
  - Added per-turn `ReadOnly`, `MaxSteps`, and `ForeignExposure` controls to `golem.Turn` so `read_only: true` recipes narrow the turn's toolset to read-only inspection tools even inside write-enabled or native scratch REPL sessions without mutating session mode, and `max_steps` applies a turn-level step ceiling (bounded by an explicit CLI `-max-steps` cap when set).
  - Projected `read_only` and `max_steps` into Golem Workbench's metadata-only `configproj.RecipeView` without exposing recipe templates or input defaults.
- **Inline REPL context mentions (`cmd/golem`)**:
  - Added pre-turn expansion of `@file:<path>`, `@diff`, `@staged`, and `@pr:<num>` in interactive REPL prompts (leaving `-p` one-shot prompts literal).
  - Enforced workspace root confinement via `agent/tools.Workspace` (refusing escapes, symlinks, binary files, and credential paths), hardened host-git diff capture (`--no-ext-diff --no-textconv -- .` with credential-path hunk stripping), bounded argv-first `gh` PR fetching with foreign exposure tracking (`mention:pr`) under `-strict-approval`, configured-secret refusal, `secretscan` redaction, and fresh `promptfence` framing.
