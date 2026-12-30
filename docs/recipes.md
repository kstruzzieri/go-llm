# Reusable recipes

The `recipe` package validates and expands versioned JSON prompt bundles.
Golem loads these bundles as user-defined slash commands in its interactive
REPL. Recipe text becomes an ordinary user goal under the existing trust,
ingress inspection, approval, persistence, and cancellation rules.

Files conventionally use the name `<name>.recipe.json`. `Load` accepts any
explicit path; it does not enforce the extension or require the filename to
match the recipe name.

```go
r, err := recipe.Load("review-change.recipe.json")
if err != nil {
	return err
}
fmt.Println(r.Name)
```

Recipes can also be compiled into a consumer and passed directly to `Parse`:

```go
import (
	_ "embed"

	"github.com/kstruzzieri/go-llm/recipe"
)

//go:embed recipes/review-change.recipe.json
var reviewChange []byte

func loadReviewChange() (recipe.Recipe, error) {
	return recipe.Parse(reviewChange)
}
```

## Version 1 and version 2 formats

A complete version 1 document looks like this:

```json
{
  "version": 1,
  "name": "review-change",
  "description": "Review a change for actionable defects.",
  "goal": "Review {{inputs.target}}. Focus on {{inputs.focus}}.",
  "context": "Report defects with file references and explain their impact.",
  "inputs": [
    {"name": "target", "description": "Change or path to review"},
    {"name": "focus", "description": "Review emphasis", "default": "correctness"}
  ],
  "model_hint": {"use_case": "code-review"}
}
```

Version 2 (`recipe.CurrentVersion == 2`) adds an optional top-level `"criteria"`
array of acceptance criteria evaluated during `/review` (matching
`agentflow.Criterion`'s `id`/`text` JSON shape):

```json
{
  "version": 2,
  "name": "implement-feature",
  "description": "Implement a scoped feature with acceptance checks.",
  "goal": "Implement {{inputs.target}}.",
  "inputs": [
    {"name": "target", "description": "Package or feature to implement"}
  ],
  "criteria": [
    {"id": "ac-1", "text": "Adds unit tests covering {{inputs.target}}."},
    {"id": "ac-2", "text": "Wraps returned errors with package and operation."}
  ]
}
```

| Field | Required | Meaning |
|---|---:|---|
| `version` | yes | Integer `1` or `2`. This versions the format; Git can version recipe content. |
| `name` | yes | Identity matching `[a-z][a-z0-9_-]*`, without a leading slash. |
| `description` | yes | Nonblank task description for consumers such as help listings. |
| `goal` | yes | Nonblank template-bearing text. Markdown and workflow instructions remain prose. |
| `context` | no | Supporting template-bearing text with the same trust level as `goal`. |
| `inputs` | no | Ordered input declarations. Omitted, `null`, and `[]` all mean no declarations. |
| `model_hint` | no | Advisory routing key. Omitted or `null` means no hint. |
| `read_only` | no | Boolean execution hint. When `true`, Golem narrows that turn to read-only inspection tools even in a write-enabled REPL session and leaves the session's previous mode intact afterward. Default `false`. |
| `max_steps` | no | Integer turn step ceiling (`0` to `200`). Omitted, `null`, or `0` inherits the session's step limit. Bounded by an explicit CLI `-max-steps` ceiling when set. |
| `criteria` | no (v2 only) | Ordered acceptance criteria (`[{"id": "...", "text": "..."}]`). Rejected unconditionally in version 1 (including `null` and `[]`). Omitted, `null`, and `[]` in version 2 all mean no criteria. |

Each input has a required `name` matching `[a-z][a-z0-9_]*`; names must be
unique. Its `description` is optional literal text. A missing or `null`
`default` means the caller must supply the input. Any string default makes the
input optional, including an explicitly empty `"default": ""`. Input order is
preserved, unused declarations are valid, and there is no `required` field.
Missing or `null` optional string fields decode to an empty string. Missing or
`null` required metadata fails validation, and a `null` input-array element
fails its indexed input-name validation.

In version 2, each entry in `criteria` must be a JSON object with exactly two
string keys, `id` and `text` (`id` and `text` are rejected outside
`criteria[*]`). Each `id` must be nonblank, unique after whitespace trimming,
and free of Unicode control (`Cc`) and format (`Cf`) characters, line separators
(U+2028) and paragraph separators (U+2029). This keeps IDs distinct when they
appear on one line in a review. Each `text` must be nonblank and is
template-bearing (`{{inputs.name}}`) under the same rules as `goal` and
`context`; authored prose such as newlines and tabs is preserved.

A present `model_hint` contains exactly one nonblank `role` or `use_case`.
Unicode control (`Cc`) and format (`Cf`) characters, including bidi overrides
and zero-width joiners, are rejected in hints. Other spelling, case, and
whitespace are preserved exactly, and the vocabulary is open. A caller may
ignore the hint. A role or use case names a configured key. Neither selects
a provider, endpoint, or model directly.

Both version 1 and version 2 have closed schemas. `$schema`, `provider`,
`model`, `endpoint`, `tools`, `permissions`, `system`, `commands`, `steps`,
`includes`, and other unknown fields are rejected. `$schema` is not accepted in
version 1 or version 2.

## Decoding rules

`Parse` accepts at most 65,536 raw bytes. The limit includes trailing
whitespace. It rejects invalid raw UTF-8, an empty or JSON-whitespace-only
document, a non-object root, malformed JSON, duplicate decoded object keys,
case variants of field names, unknown or misplaced fields, incompatible field
types, and any value after the root object. Duplicate checks apply separately
to every object and compare keys after JSON unescaping.

Here JSON whitespace means space, tab, carriage return, and line feed; other
Unicode whitespace is parsed as input rather than treated as an empty document.
JSON comments, byte-order marks, and trailing commas are not supported. The
standard library performs JSON string decoding, including replacing an escaped
unpaired surrogate with U+FFFD; accepted decoded strings are otherwise
preserved exactly. Trimming is used only to decide whether required text and
hints are blank. `Parse` and `Load` return a zero `Recipe` on every error. I/O and JSON
errors are wrapped, so callers can use `errors.Is` and `errors.As`; diagnostics
do not include goal, context, default, or criterion text values. Containers in
any scalar field are rejected before their contents are inspected. Only `inputs`
arrays and their object entries, `model_hint` objects, and (in version 2)
`criteria` arrays and their object entries are supported containers. Non-array
`criteria` values and non-object `criteria` elements fail cleanly before nested
contents reach diagnostics.

## Template expansion

Only `goal`, `context`, and version 2 `criteria[*].text` are template-bearing.
Descriptions, defaults, and criterion `id` values are literal data. `Parse` and
`Load` validate the format; `ValidateTemplates` checks active references across
`goal`, `context`, and all criteria without requiring input values. `ExpandAll`
validates metadata, supplied input names and UTF-8, required/default binding,
and all templates, returning `(Expanded{Goal, Context, Criteria}, error)` with
a zero `Expanded` on every error. Its positive `maxBytes` limit bounds the
combined expanded bytes across `goal`, `context`, and all `criteria[*].text`;
checked appends reject overflow before allocating an oversized expansion.
`Expand` preserves its `(goal, context, error)` signature and delegates to
`ExpandAll`.

A reference is exactly `{{inputs.name}}`, where `name` is a declared,
case-sensitive input name matching `[a-z][a-z0-9_]*`. It contains no whitespace.
Count consecutive backslashes immediately before `{{inputs.` in the
JSON-decoded text. Emit one literal backslash for every pair. An even number of
backslashes activates the reference; an odd remainder quotes the opening
marker. A quoted marker is ordinary text and needs neither a declared name nor
closing braces, and scanning resumes after that marker. Backslashes elsewhere
are unchanged. These counts apply after JSON decoding, so each backslash must
be doubled again in a JSON string literal.

With input `x` supplied as `VALUE`:

| Decoded template text | Rendered result |
|---|---|
| `{{inputs.x}}` | `VALUE` |
| `\{{inputs.x}}` | `{{inputs.x}}` |
| `\\{{inputs.x}}` | `\VALUE` |
| `\\\{{inputs.x}}` | `\{{inputs.x}}` |
| `{{ inputs.x }}` or `{{Inputs.x}}` | Unchanged literal text |

References are resolved once from left to right. Repeated references are valid.
Supplied values and defaults are inserted literally and are never rescanned.
An omitted input without a default, an unknown supplied input, a malformed
reserved `{{inputs.` construct, or an undeclared active reference is an
invocation-validation error. An explicitly supplied empty string counts as
supplied. Other brace text remains literal. The language has no expressions,
conditions, loops, filters, positional tokens, recursive substitution, or
environment and file access.

## Golem recipe commands

Place immediate `<name>.recipe.json` files in
`filepath.Join(os.UserConfigDir(), "go-llm", "commands")`. On macOS this is
`~/Library/Application Support/go-llm/commands/`; on Linux it follows the
standard XDG config directory. The directory is independent of the workspace
and `models.json` path. Golem does not create it automatically. There is no
workspace recipe search, recursive discovery, path override, or file watcher.
An absent or empty directory is silent and loads no commands. An unavailable
or unreadable directory, and each file that does not load, is a numbered
problem in the REPL's startup needs-attention list and in `/status`; built-ins
stay usable. Recipes are not discovered for `-p`, `-goal`, or machine output modes.
If a recipe shadows a [workspace skill](golem.md#project-context-trust), the REPL
runs the recipe. With `-p` or `-goal`, the same name selects the workspace skill
and requires explicit project-context approval.

The JSON `name` is the command identity and need not match the filename.
Only the exact `.recipe.json` suffix is selected. Directory symlinks are
accepted, including a `go-llm` or `commands` directory in user-managed dotfiles.
Individual candidate symlinks and nonregular files are rejected. All existing
built-ins and aliases, including `/recipes`, are reserved. All files claiming
a duplicate name are excluded, including a parsed claimant with an invalid
template. An exact loaded `/recipe` is allowed; otherwise `/recipe` suggests
`/recipes` without executing it.

At startup and explicit reload, Golem validates JSON, metadata, and active
references in all templates before publishing the catalog. At startup each
file that does not load is one entry naming the file and why, for example
`recipe bad.recipe.json was not loaded: it is not a valid recipe`, with
`/recipes reload` as the repair; reload diagnostics identify filenames,
fields, and keys. Neither prints template bodies, defaults, or supplied
arguments. Discovery performs no provider calls or capability probes,
so missing model-hint bindings and offline providers do not remove otherwise
valid commands from the catalog.

Bindings resolve at invocation. A `use_case` hint resolves the way the router
and `-goal` planning do: an explicit `defaults` entry wins, then the side-task
fallback table (for example `planning` degrades to `reasoning`, `analysis`,
then `agent`); only a use case that neither names is missing. A missing
binding falls back to the current model with a notice. Once a hint resolves,
consent, capability, or preflight failure refuses the invocation; a failure
during execution fails the turn.
These failures do not trigger a separate retry using the session's current
selection. Configured fallbacks within the selected hint's model chain still
apply. A command can therefore remain listed while its configured providers
are offline, yet refuse or fail when invoked if that chain cannot run.
A resolved hint applies for that
invocation only and does not change the permanent `/model set` selection or
grant new authority. Likewise, `read_only: true` narrows only that turn's
toolset to read-only inspection tools (preserving the session's write/exec mode
for subsequent turns), and a positive `max_steps` sets that turn's step ceiling
without requiring CLI `-max-steps` (capped by `-max-steps` when explicitly
supplied, and by `recipe.MaxStepsLimit` = 200). Golem Workbench projects `read_only` and `max_steps` alongside other safe recipe
metadata without exposing `goal`, `context`, input `default` values, or
version 2 criterion `text`.

When a version 2 recipe produces checkpointed file edits, Golem saves its
screened criteria for `/review` and `/review --with <consultant>`. Golem
redacts recognizable secrets in criterion text. An ID must retain its identity,
so a secret detected in an ID prevents review. A configured credential in
either field also prevents review. Golem checks the active profile again at
review time. The screened text must fit 4 KiB per criterion and 16 KiB total.
If the complete set cannot be included, review stops before contacting either
reviewer and preserves the previous advisory. A subsequent checkpointed edit
replaces this state. `/clear`, `/new` and a successful `/resume` discard it.

Each reviewer receives fenced criteria and must provide a status and written
evidence for every ID. Golem reports one line per criterion. A `not_met`
result blocks approval. A `cannot_tell` result requires human review unless
another result or finding already blocks approval.

Go callers can pass `analysis.WithReviewCriteria(criteria)` to
`ReviewStructured` or `BuildStructuredReviewPrompt`. When building the prompt
directly, pass the same criteria to `ParseReviewReportWithCriteria`.
`FormatReviewReport` records acceptance evidence under `## Context`. The
toolkit treats missing acceptance evidence as requiring human review at
minimum. Use `ReviewReport.Verdict` for the Go gate, which blocks on
`not_met` even without a High or Critical finding.

`/recipes` lists the directory and valid commands sorted by name, with positional
usage and descriptions. `/help` appends those same command entries. Unknown
commands list sorted prefix matches, or all available names and aliases if no
prefix matches. Suggestions never execute automatically.

```text
recipes: /tmp/example-config/go-llm/commands
  /review-change <target> [focus] - Review a change for actionable defects.
  /summary <path> - Summarize a markdown file.
```

`/recipes reload` synchronously replaces the catalog. Edits and additions become
available, deleted or newly invalid files disappear, and an absent directory
clears the catalog. Candidate diagnostics precede the success line, such as
`recipes: reloaded (1 command available)`. A directory-level failure retains
the previous catalog and prints `recipes: reload failed; previous commands
kept: <cause>`. Invocation uses this loaded snapshot without reopening files;
changes require reload or restart. Other forms print `usage: /recipes [reload]`.

### Positional arguments and quoting

Inputs bind in declaration order. Omitted suffix inputs use their exact
defaults. A nil/missing default requires a supplied value, even for an unused
input. Quoted empty strings count as supplied. An optional input before a
required input still occupies its slot; supply it to reach the later input.
Extra arguments and unterminated quotes fail with metadata-derived usage and
perform no model preparation, goal, or history write.

For a recipe named `commit` with one free-form `message` input, quote the entire
value: `/commit "fix: typo in readme"`. Unquoted words occupy separate input
slots. Version 1 has no rest-of-line or variadic input binding.

The argument grammar is Golem's existing MCP command parser:

- Unicode whitespace separates arguments. Single or double quotes group text,
  and adjacent quoted/unquoted pieces form one argument. `''` and `""` each
  supply an empty argument.
- Single quotes preserve all content literally. Outside quotes, backslash
  escapes whitespace or either quote. Within double quotes, it escapes only a
  double quote. All other backslashes remain literal, including a final one.
- The REPL and parser trim outer whitespace before parsing. Escaping a terminal
  unquoted space does not preserve it; quote a value to retain trailing spaces.
- `$HOME`, `$(...)`, backticks, `*`, `;`, and `@file` are literal text. Nothing
  runs a shell or reads an argument file. `name=value` is a positional value.
- Invalid UTF-8 is rejected before parsing or provider transport.

For the version 1 example above saved as `review-change.recipe.json`:

```text
/review-change "Project A"
```

The expanded user message is exactly:

```text
Review Project A. Focus on correctness.

Report defects with file references and explain their impact.
```

`/review-change '' security` supplies an empty target and `security` focus.
Bare `/review-change` prints:

```text
recipe: the recipe's inputs did not match; run /recipes to see them
usage: /review-change <target> [focus]
  target: Change or path to review (required)
  focus: Review emphasis (optional)
```

Golem joins a nonempty expanded context to the goal with exactly two newlines;
an empty expanded context adds no separator. Authored and substituted whitespace
is preserved. The complete message, including any separator, is limited to
1,048,576 bytes and must be valid UTF-8 and nonblank. A context template that
expands to empty does not consume separator bytes.

Expanded text beginning with `/allow-exec`, `/model`, `/quit`, or any other
slash command is model-goal text, bypassing slash dispatch exactly once.
Context is part of that user message and never a system instruction. Conversation
persistence and line-editor recall store the expanded message under ordinary
secret/canary rules. Raw invocation recall is deferred: unused arguments may
contain bytes absent from the inspected expansion, so recording them would
require separate inspection of those exact recall bytes.

## File and trust boundary

`Load` follows ordinary operating-system symlink behavior, including a symlink
in the final path component, and requires the resolved target to be a regular
file. It checks the target before opening, checks the opened handle again, and
uses `os.SameFile` to reject an identity change. It then reads at most 65,537
bytes and rejects an oversized document instead of parsing a truncated one.
Missing files and broken symlinks preserve `fs.ErrNotExist` through wrapping.

This explicit-path behavior does not confine a path to a workspace or allowed
root. Golem discovery trusts the designated user config tree, including its
directory-symlink targets; a future automatic workspace source requires the
workspace trust gate tracked in #431. The file
checks also do not make loading race-proof: a path can change before `Open`,
and in-place edits can retain identity. On Unix, a nonblocking open prevents a
path swapped to a FIFO from waiting for a writer; the opened-file check rejects
the FIFO. Other platforms use their ordinary file-open behavior.
`os.SameFile` establishes identity, not immutable content. The byte limit bounds
reads and retained data, not elapsed time or concurrent edits; slow filesystems
can still stall I/O.

Loading or parsing grants no consent, instruction authority, tools, or
permissions. Goal and context text can contain prompt injection; parsing does
not sanitize it or make it safe for system instructions. Consumers must apply
their current trust and model-admission rules. When consent is bound to exact
bytes, read the file once with a 65,537-byte bound, review or hash those bytes,
and pass those same bytes to `Parse`. Hashing a file and reopening it through
`Load` does not preserve same-byte consent.
