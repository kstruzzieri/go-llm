### Added — Propagate `finish_reason` across Ollama and Generate responses and stop the agent on truncated replies (#793)

- Added `DoneReason` (`json:"done_reason,omitempty"`) to `ollama.ChatResponse` and `ollama.GenerateResponse`, and `FinishReason` (`json:"finish_reason,omitempty"`) to `provider.GenerateResponse`.
- `provider.OllamaProvider` (`Chat`, `ChatStream`, `Generate`, `GenerateStream`) and `provider/openaicompat` (`Generate`, `GenerateStream`, alongside existing `Chat`/`ChatStream`) now populate `FinishReason` from the server's reported reason and leave it empty when unreported or on a cancelled partial.
- `compat` `/v1/completions` (streaming and non-streaming) now forwards a reported upstream `GenerateResponse.FinishReason` before falling back to its token-count heuristic.
- Added `agent.Truncated` (`"truncated"`) to `agent.StopReason`: a final agent reply (including a `#767` recovery reply) whose `FinishReason == "length"` without tool calls now returns `StopReason = agent.Truncated` instead of `agent.Completed`, surfacing `stopped: truncated` in Golem's footer, `run.finished`, and traces.
