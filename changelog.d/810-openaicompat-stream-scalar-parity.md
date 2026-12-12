### Fixed — Streamed tool-call arguments match non-streaming scalar normalization (#810)

`provider/openaicompat`'s streaming tool-call accumulator now re-applies the JSON-string envelope before calling `normalizeToolCallArguments` in `Snapshot` when fragments arrived inside OpenAI's string envelope (`fragModeEncoded`).

- Streamed and non-streaming `Chat` now return identical `ToolCall.Function.Arguments` for every enveloped value: objects and arrays unwrap as before, while scalar literals (`"42"`, `"true"`, `"null"`), whitespace strings, and JSON-encoded strings containing objects stay wrapped as JSON strings instead of narrowing to bare scalars, collapsing `"null"` to `nil`, or double-unwrapping.
- Empty string envelopes (`""`), JSON `null`, and raw-mode fragments are unchanged.
