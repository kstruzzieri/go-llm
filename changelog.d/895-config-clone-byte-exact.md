### Fixed — Configuration copies keep API keys and names byte for byte (#895)

`config.Document.Config()` and every document edit copied the configuration through JSON, which replaces bytes that are not valid UTF-8 with U+FFFD. An `api_key` expanded from an environment variable holding such bytes was altered before `golem models -json`, `golem ops` and the MCP server sent it, and `SecretMatcher` lost both the real key and the values its `${NAME}` references resolved to. The copy is now field by field and keeps every byte.
