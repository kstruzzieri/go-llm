### Added — Per-grant strict-approval state and suspension reason in `/grants` (#412)

- Under `-strict-approval`, `/grants` now displays each listed session grant's authoritative state (`active` vs `suspended (<reason>)`) derived from its grant scope and the conversation's exposure record.
- Reusable tool and verifier grants (`all-edits`, `exact` command/verifier grants, and `exec-prefix` grants) report `suspended (<reason>)` with the bounded, control-sanitized, secret-redacted exposure cause (foreign source, workspace detector hit, unknown history, or unreadable record) once the conversation is exposed, while `project context` snapshot trust stays `active` because strict approval suspends only tool and verifier grants.
- Non-strict `/grants` listings are unchanged.
