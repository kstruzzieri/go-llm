### Added — Classify provider HTTP 401/403 as `provider_auth` naming the configured provider (#709)

- Golem reports `provider_auth` on `run.failed` when the final model provider rejects credentials with HTTP 401 or 403. The event includes the configured provider name, capped at 8 KiB for display.
- Router callers and `FailureMessage` presenters can match `provider.ErrCredentialsRejected` with `errors.Is` or use `errors.As` to read the full name and numeric status from `*provider.CredentialsRejectedError`. The underlying HTTP error remains available through `Unwrap` and is excluded from JSON.
- The final `golem.result.v1` record retains the `internal` code for these failures. Its message now omits server-supplied text and matches the sanitized event message.
