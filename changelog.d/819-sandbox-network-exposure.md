### Security — Strict approval after network-allowed sandbox commands (#819)

Golem now records `run_command` output (including scratch runs) and
`command_status` or `command_tail` reads as foreign when Seatbelt or
Bubblewrap allowed network access at launch. The policy counts even when
the command made no connection. With `-strict-approval`, subsequent actions
that need approval ask again and newly approved commands run with network
denied. In one-shot mode those actions are denied even with `-allow-tool`.
Host and network-denied output keep their previous behavior.
