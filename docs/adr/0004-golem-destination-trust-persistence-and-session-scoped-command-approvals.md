---
status: accepted
date: 2026-12-19
---

# Golem destination trust persistence and session-scoped command approvals

Golem may remember across restarts where data can be sent. It never remembers which commands may run.

**Destination trust can persist.** In an interactive terminal session, the user can choose to remember a remote model server. Remembering is a separate answer from allowing the server for this session. The record is bound to the provider, its address and API format, how its credential is referenced, the profile or user configuration that named it, and what kinds of data it receives. If one of these changes, or the server gains a new purpose, Golem asks again. A server cannot be remembered if its API key is written out in the configuration, or if it comes from the working directory's `models.json` or a configuration chosen for that run. Headless and piped runs neither use nor save remembered trust.

**Command approvals last for the session.** An approval covers one exact command or a bounded command prefix, stays in memory, and ends with the conversation or the process. A prefix must match a strict, versioned grammar of allowed commands, which starts with `go test` on packages in the workspace. It is bound to the workspace, directory, resolved executable, environment, timeout and sandbox policy. An exposed strict-approval conversation suspends both kinds.

## Considered Options

- **Save command approvals for each workspace:** Rejected because a branch switch, a pull or an edited script changes what the same command runs, and a saved approval cannot tell. Reconsider once [#420](https://github.com/kstruzzieri/go-llm/issues/420) defines how to detect workspace changes and how long a grant may live.
- **Remember a destination on a plain yes, or use remembered trust in headless runs:** Rejected because `y` has always meant this session only, and a script would inherit remote access that nobody granted it.
- **Match any command by its first words and block dangerous flags:** Rejected because no list of dangerous flags is complete across shells, interpreters and build tools, so a missed one would be allowed.
- **Work out the prefix in the CLI from the preview or arguments:** Rejected because only the tool knows the executable and policy it resolved. Approval keys stay opaque to everything else.
- **Manage remembered destinations with `/trust`:** Rejected because `/trust` already covers project context. `/destinations` keeps the two apart.

## Consequences

- `/grants clear` must also ignore remembered destinations for the rest of the process, or the next turn would let them back in. Only `/destinations` and `golem destinations` delete the saved records.
- No command approval survives a restart.
- Supporting another test runner takes its own reviewed grammar, not a looser match.

[Least privilege](../least-privilege.md) and the [Golem guide](../golem.md) describe the current behavior in detail.
