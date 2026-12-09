### Fixed — Golem's startup, MCP and last error lines show only golem's words and a safe cause (#917)

Golem's last error line, its startup failures and its MCP refusal lines used to print the text of whatever error they were handed, which could carry a password from a `base_url`, command output from `xcode-select`, a tool name or other text a repository, a server or a model chose. They now print only golem's own sentence, the facts golem matched (the input that failed, the file or flag, an operating-system reason in plain words) and, at most, a safe cause. Flag and validation refusals keep their words.

#### Golem

- Startup failures name their input: the `models.json` path, `-root`, the `-sandbox` flags, the signing key, the checkpoint store and the scratch directory, with errno words such as `no such file or directory`. A `base_url` password in `models.json` is no longer printed: the line names the provider and says its `base_url` must not carry a user name or password, then `fix its base_url in models.json`. `xcode-select` output is no longer printed.
- MCP refusal lines render from approved fields: the `-p` warning, the fatal startup refusal and `golem mcp inspect` and `golem mcp approve`. A changed catalog is reported as counts, with no tool names, and each refusal ends with golem's repair. `golem mcp inspect` and `approve` name their own operation (`MCP server fs could not be inspected: ...`, `inspection of MCP server fs was canceled`), not startup's.
- `-goal`: Ctrl-C after the plan was locked now says the plan was locked, and Ctrl-C while AgentFlow was locking it says golem cannot tell whether it was locked; both point to `golem -agentflow-status` from the workspace or with the same `-root`. Both used to say "before a plan was locked", which the error's text still says. An `agentflow init` failure after approval names its exit: `agentflow init exited 2 after approval; no plan was locked`. A refused parallel promotion names its reason and says the worker worktrees were preserved. `consultants.json` failures read `consultants.json entry N: <rule>` followed by `fix consultants.json, or remove it to turn /consult off`; a file named by `-consultants-config` is quoted after the name, and its repair is to fix it or pass a valid version-1 file with an empty consultants list.
- A failure golem cannot name reads `golem: golem stopped`. Where the underlying error is kept depends on the mode and the failure: a one-shot run's `-output-format json` record (`golem.result.v1`) carries it when the run writes one, and `-trace` when it records the run. A protected one-shot run's `-output-format json` record holds a safe message instead of the underlying error. Before the run starts, only `destination_denied`, `provider_unavailable`, `project_context_untrusted` and `mcp_untrusted` write a record; other early failures write none (docs/golem.md, Machine-readable output).

#### Library

- `mcpclient`: new `ApprovalInputError` and `(*AdmissionError).ConfigRule()`. `consult`: new `ConfigError`. `Error()` text is unchanged for all three.

#### Compatibility

- Exit codes, `-json`, `golem.result.v1`, stream-json and model-facing text are unchanged. Only human lines on stderr and stdout change words: the which-input startup rows, the MCP refusal lines, the `-goal` terminal lines and the `models.json` password, as above.
