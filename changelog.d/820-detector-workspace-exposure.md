### Security — Suspend reusable approvals on strong workspace detector hits (#820)

With both `-strict-approval` and `-interceptors`, Golem now asks for fresh
approval after a workspace result contains a recognized instruction phrase,
including scrambled, base64 or hex forms. Headless runs deny subsequent
actions that need approval. The first exposure cause names the detector and
file or tool in `/grants` and survives resume. Weak phrases and zero-width
characters stay advisory. Both flags remain off by default.
