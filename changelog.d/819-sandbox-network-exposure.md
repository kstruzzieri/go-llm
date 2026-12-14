### Security — Strict approval after network-allowed sandbox commands (#819)

Golem now records a `run_command` result (including scratch runs) as foreign
when Seatbelt or Bubblewrap allowed network access at launch. The same holds
for `command_status`, `command_tail` and `stop_command` results for a job
launched that way. The policy counts even when the command made no
connection, timed out, was canceled or failed to run. With
`-strict-approval`, subsequent actions that need approval ask again and newly
approved commands run with network denied. In one-shot mode those actions are
denied even with `-allow-tool`. Host and network-denied results keep their
previous behavior.

With `-interceptors`, an injection detector hit in such a result now blocks
it before the model reads it. Before, the result was tagged and delivered.
This applies with or without `-strict-approval`.

Library hosts see the same change: `agent/tools` command results under a
native policy that allows network carry `agent.OriginForeign`, so they set
`agent.Result.Exposure` and take the foreign detector verdicts.
