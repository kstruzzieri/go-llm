### Fixed — A `file:` URI for the MCP server's RAG database no longer makes a folder named after the URI in the working directory (#886)

`go-llm-mcp -rag-db` and `mcp.WithRAGPath` accept a SQLite `file:` URI, but startup created the database's folder from the URI text itself. On macOS and Linux, for `file:/data/rag/rag.db` that is a folder tree named `file:/data/rag` under the working directory. When the real folder already existed the store opened there and the stray tree was left behind; when it did not, startup failed with `unable to open database file`, because the real folder was never created.

Startup now creates the folder of the file the resolver says SQLite will open, the resolver the conversation, retrieval-feedback and agent-memory stores already use (#648), instead of a folder named after the URI text. The store then opens as it did before:

- For a plain path the folder is the one SQLite opens in. `..` is removed as written; then, on macOS and Linux, symlinks are followed, so a symlinked last component, or a symlinked folder whose target is missing, gets its target's folder. Windows uses the lexical full path.
- `:memory:` and named in-memory URIs (`mode=memory`) create no folder.
- A URI the resolver refuses stops startup with the reason before any folder is created. Forms that could open before and are now refused include a URI that selects a VFS (even `vfs=unix`), repeats `mode`, has a malformed query such as `x=%zz` or one using `;`, or has a NUL in its decoded filename. A URI the resolver accepts but SQLite rejects, such as `mode=bogus`, still fails only at the open, after a file-backed target's folder is created.

#### Limits

- The resolver anchors a relative `file:` URI at the working directory as Go reports it, which follows `$PWD` when that names the same directory, as it does for the other stores; the store's open passes the URI to SQLite still relative. When the two differ (a Linux bind mount that `$PWD` names, or a Windows program that sets SQLite's `data_store_directory`), the folder created can be one SQLite does not open in, and a `mode=rw` URI can be refused although its file exists.

#### Library

- `rag.NewSQLiteStore`, `rag.OpenSQLiteStoreReadOnly` and `provider.OpenSQLiteFeedbackStore` refuse a `file:` URI whose query Go cannot parse: a malformed escape, a `;` separator, or more `&`-separated fields than Go accepts (10000 by default; with `GODEBUG=urlmaxqueryparams=N`, fewer than `N`, and `0` for no limit). `rag.NewSQLiteStore` and the feedback store could drop the unreadable pairs, and past the limit every pair, so `mode=memory` or `mode=ro` could be lost and the file opened read-write. `rag.OpenSQLiteStoreReadOnly` always forced read-only access, but dropped such a pair before its `_pragma` refusal saw it. Every other URI gets the same DSN as before.
