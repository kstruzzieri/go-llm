### Changed — Golem's startup output separates what needs your action from information (#857)

Golem's startup now tells you first what it is working with and then what needs you, instead of a flat list of lines where a problem looked like any other fact.

- **A `golem` section** opens the REPL's startup view: `workspace` (new session, resumed session or persistence off), `primary` (the head of the active route and whether it is local or remote), `commands` (where commands run; a host runtime says `not sandboxed: commands run with your files and network` in every mode), `profile` and a `note` row for each pending state with nothing to fix.
- **Numbered problems.** Anything that makes Golem work worse than configured is listed under `needs attention`, numbered, with whether Golem still works and a `Fix:` line naming the repair and where to make it. A run that fails during setup prints the problems found so far once, before the fatal line.
- **`-v` prints the details.** The session, memory, guards, MCP, delegate, dispatch, scratch and consultant lines, git and project context, the full `permissions:` line and the model chain (headed `tool-capability check at startup`) moved behind the new `-v` flag; with `-v` a model-chain problem whose check failed on a request also gets a `Detail:` line naming the request and how it failed, never the server's text.
- **`/status`** redraws the startup view from the session's current state: the golem section, the details, the model servers and needs attention. It makes no network request, opens no database and asks no question. The REPL ends its startup view with a one-line hint to it.
- **Receipts print when they happen**, not in a batch: a new signing identity and its backup instruction, a new agent-memory identity, each recovered checkpoint group and a late `/allow-write` or `/allow-exec`, so a later setup failure cannot drop them.
- **Headless runs** (`-p`, `-plan`, `-goal`) print no golem section and no hint. Their stderr gets receipts, a `commands:` line when commands or a verifier can run, `note:` lines worded for a run with no REPL, then `golem: N need attention` with the numbered entries.

#### Compatibility

Machine output is unchanged: error text, JSON and stream events, result records, exit codes and headless stdout are byte-identical, and tests pin them. Only human-readable stderr changed. A script that matched the old startup lines on stderr (for example `permissions:`, which now needs `-v`) should read the result records or pass `-v`. `status` is now a reserved recipe name.
