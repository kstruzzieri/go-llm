### Changed — SQLite stores work out which file to open the same way, and keep using the path they worked out (#891)

go-llm's stores, Golem, the MCP server and llm-bench now decide which database file a name means in one shared place, once per open. Three readers that take a literal file path keep their own handling for now: Golem's `audit`, llm-bench's `-capture-db` and `feedback.NewSQLiteWeightReader`. Agent memory still works out its default signing-key folder in a separate step. A store checks, prepares and opens the same resolved path, and its later connections reuse that path, so changing folder after the open no longer moves the store. A relative `file:` name, and a relative path given to the read-only index opener (Golem's `-rag-db`) or to llm-bench's `-judge-cache`, is read from the folder the operating system says the program is in, as SQLite itself reads it. Other stores still read a relative path from the folder the shell reports (`$PWD`) when it names that same folder cleanly. From an ordinary folder every database opens where it did before. One uncommon Linux setup can find a different database after upgrading; Upgrading below says who and what to do.

#### Upgrading

Affected: on Linux, a program whose working folder was entered by one path (`/a/work`) while `$PWD` names a bind-mount alias of it (`/b/work`) that sees different mounts. Two examples: the alias's parent differs and the name climbs above the working folder (`file:../x.db`); or `/b/work` is a non-recursive bind of `/a/work`, so a mount on `/a/work/sub` is not visible under `/b/work/sub`, and `file:sub/x.db` names different files with no `..` at all. A program that entered through the alias has the alias as its working folder too, and nothing moves.

What moves:

- a relative `file:` URI given to agent memory, transcripts, Golem sessions and `-feedback-db`, MCP retrieval feedback, or the llm-bench judge cache (they followed `$PWD` since #648);
- a relative plain path given to `rag.OpenSQLiteStoreReadOnly` (Golem's `-rag-db`) or to `-judge-cache`;
- what Golem's `-rag-db` checks and names for a relative URI. The file it opens does not move, but the check now agrees with it, so `file:../x.db` with only the file under `/a` present now opens instead of reporting a missing file.

`rag.NewSQLiteStore` and `provider.OpenSQLiteFeedbackStore` do not move: they already handed a relative URI to SQLite, which reads it from the operating system's folder.

What you see after upgrading:

- databases at both `/a/x.db` and `/b/x.db`: the store silently opens the other existing database, `/a/x.db`;
- only the old `/b/x.db`: a new, empty database at `/a/x.db` (agent memory also makes a new signing key), and the read-only opener reports the file missing;
- `mode=rw` or `mode=ro` with only the old file: refused, as the file is missing.

A relative plain path given while `$PWD` is absolute but not clean (it has `.` or `..` parts, or a trailing slash), and names the working folder through an alias whose parent differs, now resolves from the operating system's folder too. Shells never set such a `$PWD`.

**Remedy:** give the old database's absolute path, as a plain path or as an absolute `file:` URI.

`memory.PrepareDBFile` and `memory.SecureDBFiles` use the same path-resolution rules as the openers. Each checks its own final query against Go's parameter limit. With `GODEBUG=urlmaxqueryparams=1`, a limit no database open can pass, they now refuse every input instead of preparing or securing the file. A caller that already holds the resolved file uses `memory.PrepareResolvedDBFile` and `memory.SecureResolvedDBFiles`.

#### Other changes

- Every file-backed open except those three literal-path readers names the resolved path, and later connections reuse it: a working-folder change no longer moves a store opened with a relative URI, and on macOS and Linux a symlink retargeted after the open is no longer followed. The path is pinned, not the file: replacing the file, or a folder in its path, at that path still changes what a later connection opens. Windows paths stay as written, links and junctions included, so retargeting one still changes the file.
- Private in-memory RAG databases use one connection so concurrent queries see the initialized schema. Named in-memory databases with an explicit shared cache still support pooled reads.
- `rag.NewSQLiteStore`: a caller's `busy_timeout` setter now replaces go-llm's default instead of sitting beside it, and query fields go-llm does not change keep their exact bytes.
- `rag.NewSQLiteStore`, `rag.OpenSQLiteStoreReadOnly` and `provider.OpenSQLiteFeedbackStore` refuse the open when the first connection reports a file other than the one resolved, as the other stores already did.
- Newly refused by `rag.NewSQLiteStore` and `provider.OpenSQLiteFeedbackStore`, as the other stores and MCP's RAG folder already refused them: `vfs`, a repeated `mode`, a NUL, a user or a host other than `localhost`, and on macOS and Linux a filename that does not decode, such as `file:x%zz.db`, which SQLite used to open.
- Newly refused by `rag.OpenSQLiteStoreReadOnly`: `vfs` (it used to forward `vfs=unix`), a repeated or unknown `mode` (it used to replace `mode`, `immutable` and `cache`), a URI naming no file, and on macOS and Linux a filename that does not decode.
- Newly refused everywhere: an unknown `mode` value; a `busy_timeout` spelling outside the accepted forms, or one modernc would run before go-llm's; two `busy_timeout` setters; a raw `;` in a field go-llm used to drop; a `file://` authority with no path (SQLite failed those once options were added, or read the bare form as a temporary database).
- Newly refused on Windows: a filename or full path that is not valid UTF-8, and a file whose full path ends in a separator or whose rendered name does not lead back to it. `file:/C:/data/x.db/` no longer opens `x.db` in the stores #648 changed, which cleaned it, nor does the plain `x.db /` anywhere; the plain `x.db/` still opens `x.db`.
- With `GODEBUG=urlmaxqueryparams=1`, `""` and `":memory:"` are refused before the open (modernc refused them at the open).
- Newly accepted: a URI whose final query fits Go's parameter limit though an intermediate step did not; on Windows, an in-memory URI (`file:n?mode=memory`) from a working folder on a network share.
- `rag.OpenSQLiteStoreReadOnly` and `-judge-cache`: a missing file is reported with new wording. An ordinary missing judge-cache file is still created.
- Golem feedback, the default database and `-feedback-db`: the workspace guard and the writer check and open the same resolved path.
- Golem `-rag-db`: the path Golem checks and names is the one it opens. It now refuses a repeated `mode` (`mode=memory&mode=rwc`). A value refused before the open (a caller `_pragma`, `vfs`, a repeated or unknown `mode`, a URI naming no file) gets a problem that names no file; its detail can still show a path from a failed walk, never the URI's user or query. Missing files and folders still name the file. A Windows drive root (`C:\`) is refused before the check.
- #886's limit is fixed on macOS and Linux: the MCP RAG folder and the open come from one resolution, and a relative `file:` URI is read from the operating system's folder for both, so a bind mount that `$PWD` names can no longer put the folder where SQLite does not open, and a `mode=rw` URI whose file exists opens. On Windows, an embedder that sets SQLite's `data_store_directory` is still not followed.
- The MCP server's log line for a retrieval-feedback database that does not open, and `go-llm-mcp`'s fatal message for a `-rag-db`, `-conversation-db` or `-agent-memory-db` that does not open, now name the store and a fixed reason (or an OS error on the resolved file) instead of printing the value, whose URI query can carry credentials.
- Error wording changes in places.

#### llm-bench

- With `-report` set, a `-judge-cache` that cannot be resolved stops the run before any request (the guard cannot tell which file it would open). The message gives the fixed reason, never the value, whose URI can carry credentials, and names `-judge-cache ''` as the way to run without a cache. This includes a `mode=ro` or `mode=rw` cache file that does not exist yet, which used to let the run go on without a cache. A missing cache file without `mode=ro` or `mode=rw` is still created.
- Without `-report` the run never stops for the cache, but the newly refused values above now turn off a cache that used to open, for example one whose URI has two `busy_timeout` setters.
- The `-report` guard and the cache open use one resolution, so on macOS and Linux a symlink retargeted between them cannot move the cache onto the report. The resolution pins a path, not a file: replacing the file at that path, or retargeting a Windows junction or link in it, between the guard and the open can still change the file opened.

#### Library

New, additive; no existing signature changes:

- `rag.NewSQLiteStoreCreatingDir`: `rag.NewSQLiteStore` that first creates the folder of the file it resolved (MCP's RAG store uses it).
- `rag.OpenSQLiteStoreReadOnlyChecked`: `rag.OpenSQLiteStoreReadOnly` that calls a caller's check with the path it is about to open, then opens that same path.
- `memory.PrepareResolvedDBFile` and `memory.SecureResolvedDBFiles`: `PrepareDBFile` and `SecureDBFiles` for a path that is already resolved, prepared or secured as given, never resolved again.
- `mcp.StoreOpenError`: `mcp.NewServer`'s error when the RAG, transcript or agent-memory database does not open. It names the store and wraps the opener's error, whose text can quote the database value; the error's text is unchanged.
