### Changed — Migrate MCP cleartext HTTP/2 to stdlib `http.Protocols`, fix graceful shutdown drain, and add HTTP timeouts (#1038)

`mcp.Server.ListenHTTP` now configures cleartext HTTP/2 using Go's standard-library `net/http.Protocols` (`HTTP1` + `UnencryptedHTTP2`) instead of the deprecated `golang.org/x/net/http2/h2c` wrapper, removing the `golang.org/x/net` module dependency from `go-llm`.

#### Wire behavior change (`Upgrade: h2c`)

- Following RFC 9113 (which removed RFC 7540 HTTP/1.1 `Upgrade: h2c`) and Go's `http.Protocols` behavior, an HTTP/1.1 request carrying `Upgrade: h2c` is now answered over HTTP/1.1 rather than upgraded with `101 Switching Protocols`.
- Prior-knowledge cleartext HTTP/2, HTTP/1.1, and TLS HTTP/2 continue to be served with the same loopback guard, body limits, cross-origin protection, and `GO_LLM_MCP_TOKEN` / `WithHTTPBearerToken` enforcement (including `OPTIONS *`).

#### Graceful shutdown drain

- Cleartext HTTP/2 connections are no longer hijacked by `h2c.NewHandler`, restoring native HTTP/2 `GOAWAY` and connection draining during shutdown.
- `mcp.Server.ListenHTTP` and `cmd/go-llm-mcp` now coordinate shutdown completion across both `ctx` cancellation, external `mcp.Server.Shutdown` calls, and `SIGINT`/`SIGTERM`, waiting for in-flight HTTP/1.1 and HTTP/2 requests to finish draining (up to the 30s shutdown deadline) before returning or exiting.
- Shutdown ends clients' idle listen streams (the standalone SSE `GET`) as it starts, so an attached client does not hold the drain. Only requests in flight are waited for.
- `ListenHTTP` used to return `nil` whenever `ctx` was canceled. It now returns an error wrapping `context.DeadlineExceeded` if requests are still running at the shutdown deadline, after closing their connections, and `go-llm-mcp` then exits with status 1. It also refuses a closed server and a second concurrent listener, and reports a bind failure as `mcp: listen ...`.
- `go-llm-mcp -transport stdio` now exits with status 0 on `SIGINT` or `SIGTERM`. It used to log `stdio server error: context canceled` and exit with status 1.

#### Default HTTP header and idle timeouts

- `mcp`'s HTTP server now defaults to `ReadHeaderTimeout: 10s` and `IdleTimeout: 90s` while keeping `ReadTimeout: 0` and `WriteTimeout: 0` so long-lived MCP Streamable HTTP SSE streams and slow local model generations are not truncated mid-flight.
- Added `mcp.WithHTTPTimeouts(readHeader, idle time.Duration)` (with `mcp.ErrInvalidHTTPTimeout` for negative durations) for callers that need custom header or idle timeout values.
