### Fixed — Configuration loaders refuse invalid UTF-8 in `models.json` (#899)

`config.Load`, `config.Default`, `config.DefaultWithOrigin`, `config.LoadDocument`, `config.DefaultDocument`, `config.ParseDocument`, and `config.NewDocumentFromBytes` (and callers through them, including `profiles.Store.Load`) now validate raw input bytes as UTF-8 (RFC 8259 §8.1) before JSON decoding. Invalid bytes are refused with `parse_error` naming only the first invalid byte offset, never echoing the bad bytes or surrounding values.

Before, `encoding/json` silently replaced invalid UTF-8 bytes inside JSON strings with `U+FFFD` on load, so callers received altered values (`api_key`, `base_url`, provider or role names, descriptions) and saving a `config.Document` overwrote known fields on disk with the `U+FFFD`-rewritten values while copying invalid bytes verbatim in unknown fields.

- Genuine `U+FFFD` characters (literal `\xef\xbf\xbd` or `\ufffd` escapes) remain valid UTF-8 and continue to load and save unchanged.
- `${NAME}` `api_key` templates whose environment value is not valid UTF-8 continue to work: the file holds only the UTF-8 template, and expansion keeps the environment value's exact bytes.
- As a backstop, `renderCanonical` also fails closed with `render_error` if raw configuration bytes are not valid UTF-8.
