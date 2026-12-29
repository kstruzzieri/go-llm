### Fixed — Safe causes for provider protocol errors and screened auto-index rebuild paths (#925)

`provider/openaicompat` and `ollama` now export protocol and response-decode sentinels that callers can match with `errors.Is`. OpenAI-compatible clients expose `ErrNoChoices`, `ErrStreamMissingUsage`, `ErrStreamIncomplete`, `ErrInvalidEmbedResponse`, and `ErrDecodeResponse`. Ollama clients expose `ErrDecodeResponse`, `ErrStreamChunkDecode`, and `ErrNoEmbeddings`. Existing `Error()` strings stay byte-identical, and `errors.Unwrap` reaches the original decoder errors at the same depth.

Golem maps those sentinels to fixed human-facing failure causes without exposing raw server payloads or changing machine output (`golem.result.v1`, `-json`, exit codes, or headless stdout), and screens data-directory paths in the automatic index rebuild notice.
