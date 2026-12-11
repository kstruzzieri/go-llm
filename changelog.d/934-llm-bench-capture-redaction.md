### Security — llm-bench capture no longer leaves a credential behind a label an earlier pattern rewrote (#934)

`llm-bench` capture exports conversations as trace files and redacts them first. Its redaction applied a list of patterns in turn. Each pattern replaced what it matched, so a label lying in that text was gone before its own pattern ran, and the value behind it stayed in the exported file:

- **A label twice.** `Bearer Bearer <token>`, `password: password: <value>` and `Authorization: Authorization: Basic <credentials>` kept the last word, whatever its length.
- **A label inside another label's value.** `Bearer x.Bearer <token>`, `Authorization: x password: <value>`, `Bearer password: <value>` and `token="password: <value>"` kept the value.
- **A label that ends a path.** `/home/me/token: <value>` kept the value, because the path match dropped the colon.

Two more shapes were missed for a related reason, a match that took part of the next credential or could not start beside an underscore:

- **Private keys.** A second PEM block whose `BEGIN` line shared dashes with the first block's `END` line kept its key body.
- **Provider tokens.** `npm_npm_<token>` and a token between underscores, such as `x_npm_<token>_y`, were not redacted.

Capture still applies the same patterns in the same order. It now also finds these on the text as it was given, before any pattern rewrites it, and takes them out of the result: the value of every label that lies in another label's value or ends a path, and the key blocks that go-llm's shared secret scanner reports. Last, it replaces the provider tokens the scanner reports in the redacted text. Traces captured earlier are not rewritten; capture them again to apply this.

#### What changes in captured traces

- Everything the patterns replaced before is replaced exactly as before. The new steps only take more out, so nothing that was redacted becomes visible.
- The value after a label that lies in another label's value is replaced even when it is an ordinary word: `token: password: is required` is now `token: [REDACTED_SECRET] [REDACTED_SECRET] required`.
- Where the scanner reports a provider token inside a quoted value that it also reports as a secret, the whole value is replaced.
- The scanner's other rules are not applied, so capture still does not redact payment-card numbers.
