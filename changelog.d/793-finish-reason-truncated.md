### Added — Propagate `finish_reason` across Ollama and Generate responses and stop the agent on truncated replies (#793)

- Added `DoneReason` (`json:"done_reason,omitempty"`) to `ollama.ChatResponse` and `ollama.GenerateResponse`, and `FinishReason` (`json:"finish_reason,omitempty"`) to `provider.GenerateResponse`.
- Both adapters populate `FinishReason` on chat and generation replies, including final stream chunks. The string stays empty when omitted or on a cancelled partial. The new `Finish()` method returns a normalized reason and a `Reported` flag. An unfamiliar reason maps to `unknown` with `Reported` true.
- `compat` `/v1/completions` (streaming and non-streaming) now forwards a reported upstream `GenerateResponse.FinishReason` before falling back to its token-count heuristic.
- A final reply cut off at the token limit now returns `agent.Truncated`, including when a thinking-only retry cannot fit. Complete tool calls still run in order. Unfinished calls remain in the step record only. The Ollama adapter now delivers streamed tool calls once on the final chunk to prevent duplicate execution.
- Golem reports `truncated` in its footer, `run.finished`, and machine result. Full traces record `result.StopReason` as `5` and the step's `finish_reason` as `length`. Golem identifies incomplete source summary JSON as truncated when the provider reports the limit.
