### Fixed — `golem -p` reaches OpenCode Go (#911)

A one-shot run (`golem -p`), and any turn run with `-no-session`, sent no
provider session id, so OpenCode Go refused every request with HTTP 400
(`Request is missing x-opencode-session and cannot be routed efficiently.`).
Each such turn now sends a random id minted for that turn as its session id.
It keys provider cache affinity only: nothing is stored, and one-shot mode
still loads and saves no session. Hosts that take a hashed key (OpenAI,
OpenRouter) now receive one for these turns too.

For embedders, `golem.Turn` has a new `SessionID` field: the provider session
id for a turn without a `ThreadID`. Setting both is `ErrInvalidRequest`.
