### Added — Record content-light interception telemetry spans (#519)

Golem's content-light telemetry (`-telemetry`, `telemetry.jsonl`) now records per-hook interceptor findings without leaking inspected content or finding detail text:

- **Observer fan-out:** `multiObserver` in `cmd/golem` and `eventObserver` in `golem` implement `agent.InterceptionObserver`, forwarding `OnInterception` in order only to opted-in children and propagating the first error.
- **Content-light `interception` spans:** `agenttrace.TelemetrySink` implements `agent.InterceptionObserver` and emits one additive SchemaVersion 2 `interception` span per hook invocation with findings (`step`, `started_at`, `hook`, `verdict`, `risk_contribution`, optional `tool_call_id`, and bounded per-finding `interceptor`, `rule`, `verdict`, `risk`, `target`, and optional `tool_call_id`). `Finding.Detail`, prompts, assistant text, tool arguments, and tool outputs are never serialized; `configured_secrets` blocks omit tool-call IDs wholesale and any secret-shaped identifier or tool-call ID is scrubbed or omitted.
- **Zero-finding byte compatibility:** Runs without interceptor findings emit no `interception` spans and keep existing telemetry output byte-identical.
