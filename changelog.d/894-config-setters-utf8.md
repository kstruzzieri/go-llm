### Fixed — Configuration edits refuse text that is not valid UTF-8 (#894)

`config.Document`'s `AddProvider` (name, base_url), `UpdateProvider` (base_url), `SetProviderAPIKey` (value) and `BindUseCase` (use case), and `config.NewDocument` (every string in the spec), now refuse a string that is not valid UTF-8: `provider_name_invalid` for a provider name, `invalid_argument` otherwise. The error does not echo the value, and the document is left unchanged.

Before, such a value was accepted, and saving wrote U+FFFD in place of the bad bytes, so the saved key, URL or name differed from the one passed. Adding a provider whose name differed from an existing one only in those bytes erased the existing provider's `api_key` and `cache_affinity` on save, and binding such a use case rerouted an existing one.

- An `api_key` given as `${NAME}` keeps the environment value's exact bytes; the check applies to the value as passed, so `${NAME}` followed by a stray byte is refused before the environment is read.
- As a backstop, saving refuses to write a configuration that still holds invalid UTF-8 (`render_error`) and leaves the file unchanged.
- Invalid bytes inside a `models.json` file are tracked in #899.
