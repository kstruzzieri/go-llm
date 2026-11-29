### Fixed — A `file:` URI for the MCP server's RAG database no longer makes a stray folder in the working directory (#886)

`go-llm-mcp -rag-db` and `mcp.WithRAGPath` accept a SQLite `file:` URI, but startup created the database's folder from the URI text itself. On macOS and Linux, for `file:/data/rag/rag.db` that is a folder tree named `file:/data/rag` under the working directory. When the real folder already existed the store opened there and the stray tree was left behind; when it did not, startup failed with `unable to open database file`, because the real folder was never created.

Startup now resolves the input once, as the conversation, retrieval-feedback and agent-memory stores already do (#648), creates the folder of the file SQLite opens, and opens the store from that resolution:

- A relative file-backed `file:` URI is made absolute at startup, so connections opened later reach the same database even if the embedding program changes its working directory. A named in-memory URI keeps its name.
- For a plain path the folder created is the one SQLite opens in. On macOS and Linux that follows symlinks, so a symlinked last component, or a symlinked folder whose target is missing, gets its target's folder; Windows uses the lexical full path. A trailing separator is dropped, as the store's own open already did.
- `:memory:` creates nothing.
- A URI those stores refuse stops startup with the reason before anything is created. Examples that opened before and are now refused: a URI that selects a VFS (even `vfs=unix`), repeats `mode`, carries a `#fragment`, has a malformed query such as `x=%zz` or one using `;`, or has a NUL in its decoded filename.

#### Library

- `rag.NewSQLiteStore` refuses a `file:` URI whose query Go cannot parse, such as one past Go's limit of 10000 query parameters, a malformed escape, or a `;` separator. It used to drop the unreadable pairs, and past the limit every pair, so `mode=memory` or `mode=ro` could be lost and the file opened read-write.
