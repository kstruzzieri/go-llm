### Security — Require Go 1.27.5 and update vulnerable dependencies (#1030)

**Go 1.27.5 is now the minimum, up from 1.27.0.** This applies to modules that import go-llm, to `go install` and to source builds. `go get` raises the consuming module's `go` directive to at least 1.27.5, so update its CI and build images at the same time. With `GOTOOLCHAIN=local`, an older Go stops with an error. Prebuilt binaries need no change on your side.

`govulncheck ./...` reported eight known vulnerabilities as reachable in v0.10.0 and v0.11.0. Built with Go 1.27.5, it now reports none.

- **MCP server crash (GO-2026-6617):** a client without the token could crash `go-llm-mcp -transport http`, even with `GO_LLM_MCP_TOKEN` set, because HTTP/2 connection setup runs before the token check. The cleartext listener was affected in every build, but accepts loopback connections only. The TLS listener was affected in binaries built with Go 1.27.0 or 1.27.1 and in release binaries up to v0.9.0, where any client that could reach it could crash it. Stdio servers were not affected.
- **The fix needs both changes.** `golang.org/x/net` moves from v0.53.0 to v0.64.0, and on Go 1.27 that version runs the standard library's HTTP/2 server, which has its own copy of the bug before Go 1.27.2. Together they also fix GO-2026-6603, GO-2026-6611, GO-2026-6612 and GO-2026-7052.
- `golang.org/x/text` moves from v0.36.0 to v0.44.0 (GO-2026-5970), `github.com/andybalholm/brotli` from v1.1.1 to v1.2.7 (GO-2026-6888) and `github.com/klauspost/compress` from v1.17.9 to v1.20.2 (GO-2026-6865). No go-llm code path was found that triggers these three.
- `interceptor.HarnessKey` no longer gives some unrelated characters above U+FFFF the same key as an accented letter. This comes from a normalization fix in the new `golang.org/x/text`.
- The new `golang.org/x/net` and `golang.org/x/text` also require `golang.org/x/sync` v0.25.0, `golang.org/x/sys` v0.50.0 and `golang.org/x/term` v0.48.0. No dependency is added.
