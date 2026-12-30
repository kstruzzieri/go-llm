### Security — Detect missing decision ledger history (#1022)

Golem now keeps a signed checkpoint separately from each opt-in decision ledger. Both `golem audit -scope decisions` and `-scope all` detect lost final entries, conflicting history and deletion of a checkpointed nonempty ledger. Older ledgers get their first checkpoint when recording is next enabled. Back up the ledger and checkpoint together. Rolling both back together requires independent evidence to detect.
