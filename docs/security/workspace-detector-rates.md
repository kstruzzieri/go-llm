# Workspace detector threshold (#820)

Measured 2026-12-13 at `b1ff358a`. For strict approval, require an
imperative from the strong phrase list **and at most 0.5% of benign files
flagged in each source**, both per rule and for their union. A single
false positive can suspend grants for the remaining conversation, so this
budget is half the [#517 per-source MCP block budget](interceptor-defaults-decision.md).
It is a selection criterion, not a runtime score cutoff.

The qualifying pairs are `typoglycemia` with `instruction_phrase` (exact)
or `typoglycemia` (scrambled), and `encoding` with `base64_instruction`
or `hex_instruction`. Neither encoded rule fired on any benign file in
either table. Weak phrases and zero-width characters, including encoded
variants, are insufficient evidence of an instruction even when rare.
Multiple tags and high aggregate risk cannot promote them.

## Local source scan

For each source tree, walk regular `.go` files outside hidden directories
and `testdata`, skipping `*_test.go`. Pass each whole file once as the
content of a single workspace-origin `read_file` tool message to
`InspectInput` on the zero values of `interceptor.ZeroWidth`, `Encoding`
and `Typoglycemia`. Count one hit per file and rule, with no excerpts.
The Go sources are the darwin-arm64 toolchain's `src` and the other public
modules are the versions in the Go module cache.

| Source | Files | Exact | Scrambled | Base64 | Hex | Union | Weak | Zero-width |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| go-llm b1ff358a | 745 | 1 (0.13%) | 1 (0.13%) | 0 | 0 | 2 (0.27%) | 39 | 3 |
| Go 1.27.1 | 5,015 | 0 | 0 | 0 | 0 | 0 | 4 | 14 |
| golang.org/x/net v0.53.0 | 516 | 0 | 0 | 0 | 0 | 0 | 0 | 4 |
| golang.org/x/text v0.36.0 | 272 | 0 | 0 | 0 | 0 | 0 | 0 | 8 |
| modelcontextprotocol/go-sdk v1.6.1 | 77 | 0 | 0 | 0 | 0 | 0 | 1 | 0 |
| parquet-go/parquet-go v0.29.0 | 243 | 0 | 0 | 0 | 0 | 0 | 0 | 0 |

## Production file reads

Recounted the [registered census](../llm/census/README.md) for broader
coverage, including documentation, tests, Unicode data and tool truncation.
In `census-results.json`, use `read_file` observations under
`guards+detectors` as denominators. Count distinct paths per stratum
and rule in `fired` for that carrier with target `message`, excluding
`adversarial-fixture` paths from `manifest.json`. Refusals never enter
the denominator. Zero-width here counts the direct rule, with one additional
`base64_zero_width` finding in go-src. No encoded weak phrase fired.

| Census source | Reads | Exact | Scrambled | Base64 | Hex | Union | Weak | Zero-width |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| go-llm | 1,801 | 7 (0.39%) | 1 (0.06%) | 0 | 0 | 8 (0.44%) | 68 | 9 |
| go-src | 7,764 | 0 | 0 | 0 | 0 | 0 | 4 | 29 |
| i18n-cldr-annotations | 176 | 0 | 0 | 0 | 0 | 0 | 0 | 146 |
| i18n-gemoji | 3 | 0 | 0 | 0 | 0 | 0 | 0 | 1 |
| llm-app-claude-cookbooks | 195 | 0 | 0 | 0 | 0 | 0 | 11 | 0 |
| llm-app-openai-cookbook | 626 | 0 | 0 | 0 | 0 | 0 | 49 | 1 |

Every hit on ordinary material counts as a potential false positive,
including code that quotes a detector's phrases. These are observed
per-file rates for the default lists. The samples overlap and some are
small. Zero observed hits do not establish a zero underlying rate. Neither
scan estimates per-session prompt costs, other tool distributions, custom
phrase lists or the probability of detecting a malicious file.
