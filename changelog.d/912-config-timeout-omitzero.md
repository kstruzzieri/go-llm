### Fixed — Document saves no longer add `"timeout": "0s"` or empty `models`/`defaults` sections the file did not have (#912)

`ProviderConfig.Timeout` now carries the `omitzero` JSON struct tag, so saving a `config.Document` (`SaveReplace`, `SaveNew`, and their `As` variants) leaves untouched providers that omit `timeout` without a `"timeout"` key instead of materializing `"timeout": "0s"`. `Config.Models` and `Config.Defaults` now carry `omitempty`, so a file without a `models` or `defaults` section no longer gains `"models": {}` or `"defaults": {}` on save.

- Providers with an explicit non-zero `timeout` are unchanged across save and reload.
- A file that previously contained an explicit `"timeout": "0s"` drops the key on the next save; its effective timeout remains the 5-minute provider default.
- A provider authored with a zero timeout (`NewDocument`, `AddProvider`, or `UpdateProvider` clearing a set value) saves without a `timeout` key instead of `"timeout": "0s"`; same 5-minute default.
- A file with an explicit empty `"models": {}` or `"defaults": {}` drops that section on the next save; an absent section loads as empty, as before.
- Library callers: `json.Marshal` of a `config.ProviderConfig` with a zero `Timeout` no longer emits a `timeout` member, and of a `config.Config` with an empty `Models` or `Defaults` no longer emits `models` or `defaults` (previously `null` when nil).
