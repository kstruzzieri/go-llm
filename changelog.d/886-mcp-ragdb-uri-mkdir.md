### Fixed — A `file:` URI for the MCP server's RAG database no longer makes a stray folder in the working directory (#886)

`go-llm-mcp -rag-db` and `mcp.WithRAGPath` accept a SQLite `file:` URI, but startup created the database's folder from the URI text itself. On macOS and Linux, for `file:/data/rag/rag.db` that is a folder tree named `file:/data/rag` under the working directory. When the real folder already existed the store opened there and the stray tree was left behind; when it did not, startup failed with `unable to open database file`, because the real folder was never created.

Startup now creates the folder of the file SQLite opens, and opens the store from the same resolution, as the conversation, retrieval-feedback and agent-memory stores already do (#648):

- A relative `file:` URI is made absolute once at startup, so connections opened later reach the same database even if the embedding program changes its working directory.
- For a plain path the folder is the same as before, except when the last component is a symlink: the folder of its target is created.
- `:memory:` creates nothing.
- A URI those stores refuse now stops startup with the reason before anything is created. Most of these failed to open before as well; newly refused are a URI that selects a VFS (even `vfs=unix`), repeats `mode`, or carries a `#fragment`.
