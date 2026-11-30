### Fixed — Golem's last error line no longer starts with "golem: golem: " (#896)

When Golem exited on an error whose text already began with `golem: `, the line it printed to stderr repeated the prefix, for example `golem: golem: -base-url: URL <invalid base_url> must include scheme and host (server root, e.g. http://127.0.0.1:8081)` for `golem -base-url localhost:8081 -p hi`. The line now carries one `golem: `. Only that human text changes: the error text, the `message` in a `golem.result.v1` record, exit codes and headless stdout are unchanged.
