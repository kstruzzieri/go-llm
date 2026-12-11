### Fixed — Configuration loaders refuse invalid UTF-8 in `models.json` (#899)

`config.Load`, `config.MustLoad`, `config.Default`, `config.DefaultWithOrigin`, `config.LoadDocument`, `config.DefaultDocument`, `config.ParseDocument`, and `config.NewDocumentFromBytes` (and callers through them, including `profiles.Store.Load`) now refuse a `models.json` whose bytes are not valid UTF-8 (RFC 8259 §8.1), before JSON decoding. The error is `parse_error`; its cause, a new `*config.InvalidUTF8Error` (match it with `errors.As`), holds the byte offset of the first invalid byte, and the error never names the bytes or the values around them.

Before, `encoding/json` silently replaced invalid UTF-8 bytes inside JSON strings with `U+FFFD` on load, so callers received altered values (`api_key`, `base_url`, provider or role names, descriptions), and saving a `config.Document` wrote the `U+FFFD`-rewritten values over known fields on disk while copying the invalid bytes verbatim in unknown fields.

- A file that loaded before can now fail to load, for example one with a Latin-1 character in a description. Save it as UTF-8 to fix it. Some JSON tools, `jq` among them, accept such a file, so a clean `jq` run does not rule this out.
- Golem names the offset and the repair: `golem: models.json "<path>": parse_error; not valid UTF-8 at byte offset <n>; fix that byte or save the file as UTF-8`. Other `parse_error` lines are unchanged.
- `llm-bench` without `-judge-model` now stops with the load error, as Golem does, when `models.json` cannot be loaded for this or any other reason, including a `GO_LLM_CONFIG` that names a missing file or is set but empty. Before, it silently judged with the built-in default model instead of the configured judge. It still uses the default when no `models.json` is found or the file names no judge.
- Genuine `U+FFFD` characters (literal `\xef\xbf\xbd` or `\ufffd` escapes) remain valid UTF-8 and continue to load and save unchanged.
- `${NAME}` `api_key` templates whose environment value is not valid UTF-8 continue to work: the file holds only the UTF-8 template, and expansion keeps the environment value's exact bytes.
- As a backstop, saving refuses to write a configuration whose retained file bytes are not valid UTF-8 (`render_error`) and leaves the file unchanged.
