### Added — config: role chains with the roles that named each entry (#857)

`config.ChainEntry` is one selector of a role chain plus the roles that named it, first the role that reached it and then any later role that reached the same selector. `(*Config).RoleChainEntries(role)` returns a role's chain as entries and `(*Config).RoleFallbackChainEntries(useCase)` does the same for a use case's chain; `RoleChain` and `RoleFallbackChain` return the same selectors, in the same order, as before. Golem uses the roles to name the setting to change when a chain entry fails its capability check.
