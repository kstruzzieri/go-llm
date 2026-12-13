### Fixed — Golem startup capability checks (#828)

Golem now checks chat, streaming and tool calling together before starting.
Interrupting a startup check prints one cancellation line and stops further
checks. A failed capability-store read reuses provider metadata for up to
five seconds while retrying the store.

After an automatic tools check gets HTTP 401, 403, 404 or 429, the next
startup can check a fallback. The five-minute cooldown applies only to that
credential, endpoint and model. Explicit checks remain available. A short
server-error cooldown can no longer shorten a longer inconclusive result.
