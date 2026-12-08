### Changed — Literal-path readers and agent memory's signing keys use the one resolved database file (#891)

Golem's `audit`, llm-bench's `-capture-db` and `feedback.NewSQLiteWeightReader` now work out which database file a path means in the same shared place as the other stores. Each does it once, checks that file, and reads that same file. Agent memory puts its signing keys, by default, beside the file its open used (a library caller's `RecordStoreConfig.KeyDir` overrides that folder), and Golem `audit` verifies agent-memory records against that same default key folder. Each reader reuses that resolved path for its later connections, so on macOS and Linux a symlink retargeted after the open is no longer followed (on Windows a retargeted link still changes the file, as the entry on SQLite stores explains), and each reader refuses to go on when SQLite reports a different main file than the one it checked. On a filesystem that does not change while the program starts, no database and no key folder moves, except in the one case under Upgrading.

#### Upgrading

On macOS and Linux, `-capture-db` and `feedback.NewSQLiteWeightReader` now resolve relative paths from the operating system's working directory when `$PWD` is absolute but unclean (for example, it contains `.`, `..` or a trailing slash). This can select a different database if the old, lexically cleaned path names another file. On Linux, two aliases of the working directory can share a parent and still expose different files under a nested mount. To keep reading the same database, pass its absolute path.

`feedback.NewSQLiteWeightReader`, which Golem uses for behavioral feedback, now sets `PRAGMA query_only=1` on every connection. Its SQLite URI has three query parameters, up from two. With `GODEBUG=urlmaxqueryparams=3`, Go rejects the new URI and the reader cannot open the database. Use Go's default or set a positive limit of at least `4`.

#### Other changes

- llm-bench capture checks the file it reads. With `link -> /other/sub`, `-capture-db link/../chat.db` used to check `/other/chat.db` and read `./chat.db`; it now checks and reads `./chat.db`. A run that stopped because `/other/chat.db` was missing now reads `./chat.db`; a run that passed the check on `/other/chat.db` with no `./chat.db` now stops with a not-found error naming `./chat.db`.
- On macOS and Linux, `-capture-db x.db/` (a trailing slash) used to fail with a not-a-directory error; it now reads `x.db`, as `feedback.NewSQLiteWeightReader` already did.
- `-capture-db` and `feedback.NewSQLiteWeightReader` accept a path the operating system cannot follow but SQLite can: with `link -> missing/../x.db`, `missing` absent and `x.db` present, they now read `x.db`, as every other store already does.
- Golem `audit` also ends as "changed" when the file SQLite will read is not the file it observed, and when the store's folder is replaced during the check, even if the database file inside is the same file (a hard link). On Windows the before and after comparison now holds too, because file identities are taken when each observation is made.
- Newly refused on Windows by these three readers, as by every other store: a path that is not valid UTF-8, a full path ending in a separator, and a path whose rendered name leads to another file, such as `x.db /` (a space before the final separator). The bare `x.db ` (a trailing space, no slash) still opens `x.db`.
- Error wording changes in places; capture names the resolved file.

#### Library

New, additive; no existing signature changes:

- `memory.OpenHardenedDBDisk`: `memory.OpenHardenedDB` that also returns the file SQLite opened (empty for an in-memory input).
- `memory.RecordKeyDirFor`: `memory.DefaultRecordKeyDir` for a caller that already opened the database: it takes the path and the file `OpenHardenedDBDisk` returned, and does not resolve again.
