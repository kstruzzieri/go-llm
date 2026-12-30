### Security — Update dependencies with known vulnerabilities (#1030)

`govulncheck ./...` reported eight known vulnerabilities as reachable, in both v0.10.0 and v0.11.0. It now reports none.

- **MCP server crash (GO-2026-6617):** any local process that could connect to `go-llm-mcp -transport http` on its cleartext loopback listener could crash the server, even with `GO_LLM_MCP_TOKEN` set, because HTTP/2 connection setup runs before the token check. `golang.org/x/net` moves from v0.53.0 to v0.64.0, which also fixes GO-2026-6603, GO-2026-6611, GO-2026-6612 and GO-2026-7052. Stdio servers do not use this code.
- **Library consumers must also build with Go 1.27.5 or later.** On Go 1.27, `golang.org/x/net/http2` now runs the standard library's HTTP/2 server, so the crash remains in binaries built with Go 1.27.0 or 1.27.1, and GO-2026-7052 is fixed only from Go 1.27.5. The `toolchain` line in this module's `go.mod` does not apply to modules that import it.
- `golang.org/x/text` moves from v0.36.0 to v0.44.0 (GO-2026-5970), `github.com/andybalholm/brotli` from v1.1.1 to v1.2.7 (GO-2026-6888) and `github.com/klauspost/compress` from v1.17.9 to v1.20.2 (GO-2026-6865). No go-llm code path was found that triggers these three.
- `golang.org/x/net` v0.64.0 requires newer `golang.org/x/sync` (v0.25.0), `golang.org/x/sys` (v0.50.0) and `golang.org/x/term` (v0.48.0). The minimum Go version stays 1.27.0 and no dependency is added.
