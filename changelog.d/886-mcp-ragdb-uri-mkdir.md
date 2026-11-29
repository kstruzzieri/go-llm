### Fixed — A `file:` URI for the MCP server's RAG database no longer makes a stray folder in the working directory (#886)

`go-llm-mcp -rag-db` and `mcp.WithRAGPath` accept a SQLite `file:` URI, but startup created the database's folder from the URI text itself: for `file:/data/rag/rag.db` that is a folder tree named `file:/data/rag` under the working directory. When the real folder already existed the store opened there and the stray tree was left behind; when it did not, startup failed with `unable to open database file`, because the real folder was never created.

Startup now creates the folder of the file SQLite opens, as the conversation, retrieval-feedback and agent-memory stores already do (#648). A plain path and `:memory:` behave as before. A URI whose file cannot be predicted, such as one that selects a VFS, now stops startup with that reason before anything is created, matching those stores.
