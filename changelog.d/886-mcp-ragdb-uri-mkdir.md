### Fixed — A `file:` URI for the MCP server's RAG database no longer makes a stray folder in the working directory (#886)

`go-llm-mcp -rag-db` and `mcp.WithRAGPath` accept a SQLite `file:` URI, but startup created the database's folder from the URI text itself. On macOS and Linux, for `file:/data/rag/rag.db` that is a folder tree named `file:/data/rag` under the working directory. When the real folder already existed the store opened there and the stray tree was left behind; when it did not, startup failed with `unable to open database file`, because the real folder was never created.

Startup now finds the file SQLite opens with the same resolver the conversation, retrieval-feedback and agent-memory stores use (#648), creates that file's folder, and opens the store from the same resolution:

- A relative file-backed `file:` URI is made absolute at startup, so connections opened later reach the same database even if the embedding program changes its working directory. A named in-memory URI keeps its name.
- For a plain path the folder created is the one SQLite opens in. `..` is removed as written; then, on macOS and Linux, symlinks are followed, so a symlinked last component, or a symlinked folder whose target is missing, gets its target's folder. Windows uses the lexical full path. A trailing separator is dropped, as the store's own open already did.
- `:memory:` creates nothing.
- A URI the resolver refuses stops startup with the reason before anything is created. Forms that could open before and are now refused include a URI that selects a VFS (even `vfs=unix`), repeats `mode`, has a malformed query such as `x=%zz` or one using `;`, or has a NUL in its decoded filename. A URI the resolver accepts but SQLite rejects, such as `mode=bogus`, still fails only at the open, after its folder is created.

#### Library

- `rag.NewSQLiteStore`, `rag.OpenSQLiteStoreReadOnly` and `provider.OpenSQLiteFeedbackStore` refuse a `file:` URI whose query Go cannot parse: a malformed escape, a `;` separator, or more pairs than Go's query-parameter limit (10000 by default, set by `GODEBUG=urlmaxqueryparams`). They used to drop the unreadable pairs, and past the limit every pair, so `mode=memory` or `mode=ro` could be lost and the file opened read-write; in the read-only opener, a caller `_pragma` spelled that way passed its refusal unseen.
- `rag.NewSQLiteStore` keeps a `busy_timeout` the URI already sets instead of adding its 5-second one beside it, where modernc would pick either.
