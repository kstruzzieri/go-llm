### Security — The secret scanner no longer steps over a credential that begins inside an earlier candidate (#934)

go-llm's secret scanner finds credentials in text so that Golem, the agent interceptors, the RAG indexer and the MCP tools can redact or block them. Three of its searches moved their position to the end of the text they had just measured, so a second credential whose start lay inside that text was never examined, and it was neither reported nor redacted:

- **Bearer tokens.** In `Bearer Bearer <token>`, and in `Bearer x.Bearer <token>` with `.`, `/`, `~` or `+` before the second label, the token went unreported. In `Bearer <token>/Bearer <token>` the first token was redacted and the second was left in place.
- **GitHub and npm tokens.** `ghp_ghp_<token>` and `npm_npm_<token>` went unreported.
- **Private keys.** A second PEM block of the same key type whose `BEGIN` line shared one or more dashes with the first block's `END` line went unreported, so its key body stayed in the text.

A credential that begins inside an earlier candidate is now found. An ordinary `Authorization: Bearer <token>` header, a single provider token and PEM blocks on their own lines were always found, and still are.

#### What changes for callers

- Text holding one of the shapes above is now reported: an agent run with the `Secrets` interceptor enabled blocks it where it used to pass, the RAG indexer skips or redacts the file according to its policy, and redacted output no longer shows the second credential.
- A newly found span can overlap a finding that was already reported. The two merge as overlapping findings always have, and the merged finding takes the higher-priority kind. For example, in `ghp_ghp_<card number>`, or in `Bearer Bearer <letters>.<card number>`, the card number used to be reported as a payment card and is now part of a GitHub-token or Bearer-token finding, replaced by `[REDACTED_SECRET]` instead of `[REDACTED_PAYMENT_CARD]`. A card number on its own after `Bearer Bearer ` is still a payment card.
- Because the kind can change, so can the policy that applies. The `Secrets` interceptor still blocks such text but names the new kind in its rule. A RAG indexer set to redact only payment cards now skips a file like the examples above, since it holds a token kind left at Skip; one set to redact only that token kind now redacts and indexes it.
- These searches still take time in proportion to the length of the text, including on text built to repeat the shapes above.
