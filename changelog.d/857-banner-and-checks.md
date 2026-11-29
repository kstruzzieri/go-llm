### Changed — Golem prints a banner, spaces its startup blocks, and says what to do when a model fails its tool check (#857)

An interactive terminal session now opens with a banner on stderr: the "golem" wordmark, the tagline `coding agent · v<version>` and, on a wide enough terminal, the Golem head. In macOS Terminal.app, which would draw the pixel art with seams between rows, it is one text line instead. It shows only when both stdin and stderr are terminals in the REPL; piped input, one-shot runs and AgentFlow modes print none. Color follows `NO_COLOR`, `TERM=dumb` and `-no-color`. One blank line now separates the startup blocks.

`/model` prints `role: <name>` when the session runs a configured role and `model: <name>` when it runs a model id.

When a model fails its tool-capability check, the human-facing text now says what happened and one repair, and, when the repair is to declare the capabilities or have golem test the model, points to docs/golem.md, "Capability checks". This covers the refusal printed by `/model set`, the warnings printed for a recipe's model hint, the notes printed for a successful switch, and the fatal error at startup; the recipe-hint refusal and the successful-switch entries use the same wording. Entries name their place in the chain (`primary`, `fallback N`), say `was not checked` when the run's automatic checks are used up, and print no raw server text. The progress line printed when the automatic checks are used up is shorter.

Machine output is unchanged: `golem.result.v1` records, `golem models -json`, `-agentflow-status -json`, exit codes and headless stdout keep their bytes. The rejected `-base-url` messages no longer echo a query, a fragment or a malformed value.
