### Fixed — Document saves no longer write `"timeout": "0s"` onto providers without a timeout (#912)

`ProviderConfig.Timeout` now carries the `omitzero` JSON struct tag, so saving a `config.Document` (`SaveReplace`, `SaveNew`, and their `As` variants) leaves untouched providers that omit `timeout` without a `"timeout"` key instead of materializing `"timeout": "0s"`.

- Providers with an explicit non-zero `timeout` are unchanged across save and reload.
- A file that previously contained an explicit `"timeout": "0s"` drops the key on the next save; its effective timeout remains the 5-minute provider default.
