### Fixed — Golem reports refused model checks and quotes selectors (#829)

`golem models -probe-all` and `-reprobe` leave a tools request that returns
HTTP 404 unsaved, even if another model answers. Some gateways return 404
when they cannot route a tools request. Golem no longer treats that response
as a seven-day denial of access to the model. Version 2 of `chat-stream-tools`
retires answers from the previous recipe. Plain chat and Ollama answers
remain valid.

Refusal messages suggest what to check next. If every provider refuses its
plan, the command still prints the listing and exits with status 1. The text
listing now quotes each selector and escapes embedded quotes and backslashes.
The JSON format is unchanged.
