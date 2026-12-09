### Fixed — Golem's startup, MCP and last error lines show only golem's words and a safe cause (#917)

Golem's last error line, its startup failures and its MCP refusal lines used to print the text of whatever error they were handed, which could carry a password from a `base_url`, command output from `xcode-select`, a tool name or other text a repository, a server or a model chose. They now print only golem's own sentence, the facts golem matched (the input that failed, the file or flag, an operating-system reason in plain words) and, at most, a safe cause. Flag and validation refusals keep their words.

#### Golem

- Startup failures name their input: the `models.json` path, `-root`, the `-sandbox` flags, the signing key, the checkpoint store and the scratch directory, with errno words such as `no such file or directory`. A `base_url` password in `models.json` is no longer printed, and `xcode-select` output is no longer printed.
- MCP refusal lines render from approved fields: the `-p` warning, the fatal startup refusal and `golem mcp inspect` and `golem mcp approve`. A changed catalog is reported as counts, with no tool names, and each refusal ends with golem's repair.
- `-goal`: Ctrl-C after the plan was locked now says the plan was locked and points to `golem -agentflow-status`; it used to say "before a plan was locked". A refused parallel promotion names its reason and says the worker worktrees were preserved. `consultants.json` failures read `consultants.json entry N: <rule>` followed by `fix consultants.json, or remove it to turn /consult off`.
- A failure golem cannot name reads `golem: golem stopped`. Run with `-trace`, or read `-json`'s record, to see the underlying error.

#### Library

- `mcpclient`: new `ApprovalInputError` and `(*AdmissionError).ConfigRule()`. `consult`: new `ConfigError`. `Error()` text is unchanged for all three.

#### Compatibility

- Exit codes, `-json`, `golem.result.v1`, stream-json and model-facing text are unchanged. Only human lines on stderr and stdout change words: the which-input startup rows, the MCP refusal lines, the `-goal` terminal lines and the `models.json` password, as above.
