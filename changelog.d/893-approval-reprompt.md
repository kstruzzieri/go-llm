### Fixed — Re-prompt on unrecognized approval responses (#893)

- Interactive approval prompts in Golem now keep the pending tool call active and re-prompt with only the valid choices for that prompt (`y`/`n`, `y`/`a`/`n`, or `y`/`s`/`p`/`n`) when given unrecognized non-empty input (such as a typo like `ky`) or an unavailable grant shortcut (`p` when prefix grants are unavailable, or `a`/`s`/`p` on `[y/N]`-only prompts).
- Empty Enter, `n`/`no`, EOF, read/display errors, Ctrl-C cancellation, and exceeding the bounded retry cap (3 consecutive unrecognized responses after the initial prompt) still deny or cancel fail-closed, and unrecognized input never creates a session grant.
