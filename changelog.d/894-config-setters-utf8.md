### Fixed — Configuration edits refuse text that is not valid UTF-8 (#894)

`config.Document`'s `AddProvider` (name, base_url), `UpdateProvider` (base_url), `SetProviderAPIKey` (value) and `BindUseCase` (use case), and `config.NewDocument` (every string in the spec), now refuse a string that is not valid UTF-8: `provider_name_invalid` for a provider name, `invalid_argument` otherwise. The error does not echo the value, and the document is left unchanged.

Before, a free-form value (a name, URL, key, use case, description, parameters or think tags) was accepted, and saving wrote U+FFFD in place of the bad bytes, so the saved value differed from the one passed. A provider name that differed from an existing one only in those bytes could replace that provider on save, erasing its `api_key` and `cache_affinity`, and such a use case could reroute an existing one. `NewDocument` already refused a bad byte in `api_format`, `type`, `think_mode` or `capabilities`, but with that field's code (`provider_format_invalid`, `model_invalid`, `think_invalid`) and an error quoting the value with U+FFFD in place of the bad bytes; it now gives `invalid_argument` without the value.

- An `api_key` given as `${NAME}` keeps the environment value's exact bytes; the check applies to the value as passed, so `${NAME}` followed by a stray byte is refused before the environment is read.
- As a backstop, saving refuses to write a configuration that still holds invalid UTF-8 (`render_error`) and leaves the file unchanged.
- Invalid bytes inside a `models.json` file are tracked in #899.
