### Fixed — Enforce bounded tool-call and event limits on OpenAI-compat streams (#809)

`provider/openaicompat` now enforces configurable per-stream safety bounds on `ChatStream` and `GenerateStream`, eliminating unbounded accumulation from runaway or hostile SSE servers.

- Added `StreamLimits`, `DefaultStreamLimits`, `WithStreamLimits`, `ErrStreamLimitExceeded`, and `*StreamLimitError` (with defaults: 1 MiB per tool call's arguments, 4 MiB total tool-call argument bytes per stream, 128 distinct tool calls, 100,000 SSE data events, plus a 4 KiB per-call metadata cap on `ID`/`Type`/`Function.Name` and a 10,000-line consecutive non-data SSE cap).
- Limits are checked before appending or allocating; hitting any bound stops reading immediately, emits no `Done` or `Done+Partial` chunk, and returns an error wrapping `ErrStreamLimitExceeded` (classified as non-infrastructure by `provider.IsInfrastructureError`) without echoing server payload text.
- Replaced `bufio.Scanner` in `provider/openaicompat`'s SSE reader with a bounded `bufio.Reader` loop to eliminate quadratic rescanning on trickle (1-byte-per-read) streams while preserving the 1 MiB line limit and CRLF/EOF semantics.
- Added byte bounds to `provider.Collect` (16 MiB default, configurable via `provider.CollectWithLimit`, returning `provider.ErrCollectLimitExceeded`) and `mcp`'s streaming FIM aggregator (4 MiB).
