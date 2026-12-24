---
status: accepted
date: 2026-12-19
---

# Golem interactive permission modes and checkpoint ownership

An interactive terminal session starts in the `Trusted` Runtime Profile with the `ask` Permission Mode: writes and commands are available, and each one asks first. Anything without a person at the terminal (the Go library's zero value, piped sessions and `-p`) stays in the read-only `Inspect` profile unless it opts in.

The two controls are separate on purpose. A Runtime Profile is a ceiling fixed at startup. A Permission Mode (`plan`, `ask`, `edit` or `auto`) is a posture under that ceiling, and the user can change it at any time with `/mode`. So `-mode plan` is a read-only stance the user can leave, while `-runtime-profile inspect` holds until Golem restarts.

A mode may answer a prompt for the user. It never adds authority:

- `edit` approves file writes and edits only. The post-write verifier still asks, because the repository decides what it runs.
- `auto` also approves commands and the verifier. On a host without a sandbox, it needs one explicit confirmation first.
- No mode approves a hard denial, a call in an exposed strict-approval conversation, a change to an agent-instruction or harness file, stopping a background command, promoting a scratch artifact, or an MCP tool.
- A mode approval is recorded as one and creates no session grant. `edit` and `auto` fall back to `ask` when the conversation changes.

One process at a time may write a workspace's checkpoints, and it keeps that lease until it exits. A session in `ask` or `plan` takes the lease at its first approved change, `/undo` or `/rewind`. A session that states its intent to write up front (`-allow-write`, `edit`, `auto` or a headless write tool) takes it at once, and fails if another process holds it.

## Considered Options

- **Keep interactive sessions in `Inspect` by default:** Rejected because the profile is fixed at startup, so making any edit would mean restarting.
- **Take the checkpoint lease at startup in every mode:** Rejected because a second terminal could not open the same repository, even to read it.
- **Release the lease after each turn:** Rejected because two sessions could interleave checkpoints, and `/undo` depends on their order.
- **Delay the lease even when write access was requested up front:** Rejected because those flags already promise to fail at startup, and this would move the failure into the middle of a task.
- **Let `edit` approve the verifier:** Rejected because the verifier runs whatever command the repository declares.
- **Record a mode approval as a session grant:** Rejected because a grant means the user approved this action earlier, and the record would no longer say so truthfully.

## Consequences

- Several terminals can share a repository until a second one tries to change something. That attempt is refused before it touches a file.
- The startup header may say `checkpoints unavailable`. It does not guess a count while another process holds the lease or recovery is pending.
- An interrupted undo blocks turns that could change files, but not `plan` turns.
- No mode approves a new tool until the tool is added to that mode's list.

[Runtime profiles](../golem.md#runtime-profiles) and [least privilege](../least-privilege.md) describe the current behavior in detail.
