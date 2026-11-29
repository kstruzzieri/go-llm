### Added — Set a role's description, fallbacks and sampling options when creating, retargeting or forking it (#739)

A host that forks a shared role onto a different model no longer has to keep the old model's note, sampling options and fallback chain. `config.SetRoleModelOpts` gains three optional fields, `Description *string`, `Fallbacks *[]string` and `Options *SamplingOptions`, which `AddRoleModel`, `SetRoleModel` and `ForkRoleModel` (through `ForkRoleModelOpts`) apply.

- `nil` keeps today's behavior: zero on create, kept on retarget, copied from the source on fork. A fork with all three `nil` saves the same bytes as before.
- A non-nil value replaces the role's value and is deep-copied. An empty value (`""`, an empty list, `SamplingOptions{}`) clears it, so the saved entry has no `description`, `fallbacks` or `options` key. An options value with any field set, including an explicit `temperature: 0`, is kept.
- Fallbacks are validated as in `models.json` (known role, no self-reference, no cycle, compatible kind) and options likewise (finite `temperature` of at least 0, `0 < top_p <= 1`, `top_k` of at least 0). A description, fallback name or `think_tags` delimiter that is not valid UTF-8 is refused too. Each of these refusals is `model_invalid` and leaves the document unchanged; a NaN or infinite value is refused, not a panic. A bad option, description or fallback name names the role being written; a fallback cycle names the first role, in sorted order, whose fallback chain reaches the cycle, which need not be the role being written.
- The three setters now refuse a target role name, provider, model or parameters string that is not valid UTF-8 as `invalid_argument`. Before, a provider or existing-role name like that was refused as not found; other malformed strings that reached the saved file were written with U+FFFD in place of the bad bytes, and a new role name could merge into an existing role named with U+FFFD.
- Roles sharing one provider/model share its sampling defaults, so giving one of them options that differ from another's non-nil options is `selector_conflict`. A role with no options does not conflict, and clearing one role's options can leave a sibling's options in effect for that provider/model.
- Replacing `options` keeps members of the saved `options` object that this version does not know (written by a newer go-llm) and drops known ones the new value does not set. Clearing `options` and saving removes the object.

#### Upgrading

- A positional (unkeyed) `SetRoleModelOpts{...}` literal no longer compiles; use field names.
