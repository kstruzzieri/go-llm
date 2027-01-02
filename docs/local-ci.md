# Local CI

This repository uses a Docker-backed local CI runner so hardening contracts, tests, and (outside eligible fast-forward docs-only updates) lint, race tests, compile-smoke, and bounded fuzz checks run before pushes without relying on GitHub Actions minutes.

## Quickstart

Enable the pre-push hook once per clone:

```bash
scripts/setup-local-ci
```

Run the full Docker suite manually. `--build` builds the image from this checkout
before the gate, reusing cached layers when the Dockerfile has not changed:

```bash
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode full
```

Run the faster pre-push or docs subsets manually when you do not need the full pass:

```bash
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode pre-push
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode docs
```

The Docker runner builds from `Dockerfile.ci`, mounts the repository at `/workspace`, and keeps named cache volumes for Go modules, Go build output, and golangci-lint data. The compose file pins the project name to `go-llm`, so linked worktrees share the same image and cache volumes as the main checkout.
Compose sets `CI_LOCAL_DOCKER=1`. Inside the container, `ci-local` takes an
exclusive `flock` on the shared Go build cache directory before starting
checks. A second run waits for the first to finish, then checks its own tree.
The lock releases when the processes exit, including on container removal.
The runner reports queue time separately from each phase's elapsed seconds.

Rebuilding from another branch replaces that shared image. The hook builds the
image from the installed hook's trusted `Dockerfile.ci` before testing, but this does not
isolate concurrent builds:
coordinate builds across worktrees when their Dockerfiles differ. For a manual
run with a separate image and cache volumes, use an explicit project name:

```bash
docker compose -p go-llm-my-branch -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode full
```

That project starts with cold caches. Remove its image and volumes when done:

```bash
docker compose -p go-llm-my-branch -f docker-compose.ci.yml down --volumes --rmi local
```

On a Linux host the bind-mounted checkout must be readable by uid 1000; the gate never writes into it. The volumes carry a `-ci` suffix (`go-llm_go-build-cache-ci`, `go-llm_go-mod-cache-ci`, `go-llm_golangci-lint-cache-ci`) because the image runs unprivileged and the volumes must be created with that ownership; the root-owned volumes of the earlier image (`go-llm_go-build-cache`, `go-llm_go-mod-cache`, `go-llm_golangci-lint-cache`) are no longer used and can be removed with `docker volume rm`.

## Linked Worktrees

`scripts/ci-local` resolves the module root from its own location and validates that the root contains `go.mod` (declaring this module) and `docker-compose.ci.yml`, instead of asking Git. Linked worktrees store `.git` as a file pointing at host-only metadata that is not visible inside the container, so Git-based root discovery would fail there. The Docker gate and the pre-push hook therefore work from both normal checkouts and `git worktree add` checkouts. The pre-push hook mounts only an export of each pushed tree, which has no `.git`; its isolated `git archive` ignores local and committed attributes.

`scripts/test-ci-local` is a hermetic regression harness for the local gate. It
stubs the external commands, needs no Go toolchain or Docker (only git 2.32 or
newer, for the hook's fixture repository), and covers root
discovery, exact phase ordering, prerequisites, failure status propagation, the
pre-push hook's ref parsing, complete tree export and trusted Docker settings (against a fixture repository and
a linked worktree of it), the native Darwin selectors and requirement environment, the
cross-platform builds and vets, and the bounded fuzz gate shared by `--mode full` and the `CI` workflow. The
`CI` workflow runs it on every pull request.

## Typical Workflow

1. Make code changes normally.
2. Run `scripts/ci-local --mode pre-push` for a faster host-side check while iterating, or use the Docker command above when you want the pinned CI toolchain.
3. Push the branch. The `.githooks/pre-push` hook exports each pushed tree, builds the trusted CI image, runs Docker-backed `--mode full` (or `--mode docs` for verified fast-forward docs-only updates to existing non-protected feature branches), and blocks the push on failure.
4. GitHub runs the required `Lint & Test`, `Linux Sandbox (bwrap)`, and `macOS Compile Smoke` checks on PRs to satisfy branch protection. Ordinary push-triggered Actions remain disabled.

## Command Contract

Run the faster pre-push subset directly on the host:

```bash
scripts/ci-local --mode pre-push
```

Run the full suite directly on the host. This includes all `pre-push` checks, compile smoke — which runs `go vet ./...` with `GOOS=windows`, `GOOS=freebsd` and `GOOS=darwin` (amd64 and arm64) so code or tests that only type-check on one platform fail locally, and links `cmd/golem` and `cmd/go-llm-mcp` for every release target (Windows, darwin and Linux, each amd64/arm64) with `CGO_ENABLED=0`, as the release does (Linux/amd64 needs this explicit build too: the race-test lane uses cgo) — and the bounded fuzz gate.

```bash
scripts/ci-local --mode full
```

Run the security phase plus non-race repository-wide tests directly on the host (no `golangci-lint` required; still refuses to run as root and requires `python3`):

```bash
scripts/ci-local --mode docs
```

Run only the security phase (the hardening-contract aggregate plus the
containment inventory check; about 30 seconds warm on an M3 Max). The GitHub
`Lint & Checks` job, which the required `Lint & Test` check depends on, runs this
same mode, so the gate is enforced server-side even
when the local hook is bypassed:

```bash
scripts/ci-local --mode security
```

Run only the cross-platform compile-smoke matrix (the 7 `(GOOS, GOARCH, CGO_ENABLED=0)` lanes shared with the GitHub `Lint & Checks` job, without the host `go test -run '^$' ./...` prerequisite):

```bash
scripts/ci-local --mode compile-smoke
```

Run only the bounded fuzz gate (the opt-in `fuzz_targets` list shared with the GitHub `Lint & Checks` job and `--mode full`):

```bash
scripts/ci-local --mode fuzz
```

Set `CI_LOCAL_SMOKE_JOBS` (positive decimal integer `1..64`, default `2`, clamped to the 7 lanes) to tune cross-platform lane concurrency. `docker-compose.ci.yml` forwards `CI_LOCAL_SMOKE_JOBS` into the container when set on the host.

Run the docs or pre-push subsets inside Docker:

```bash
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode docs
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode pre-push
```

Run the full suite inside Docker. The pre-push hook runs `--mode full` by default and routes eligible fast-forward docs-only updates to `--mode docs`:

```bash
docker compose -f docker-compose.ci.yml run --build --rm ci ./scripts/ci-local --mode full
```

## Check Sets

`docs` runs:

- compiled discovery of `TestHardeningContracts`, followed by a fresh,
  verbose, non-race run of that aggregate with its 500 ms budget enforced
- the containment inventory check, profile `darwin-host` on macOS and `linux-host` on Linux or in Docker (below)
- `go test -count=1 -timeout 30m ./...` (non-race; retains the non-root guard and `python3` requirement, and skips `golangci-lint`, `-race`, compile smoke, and bounded fuzz)

`pre-push` runs:

- compiled discovery of `TestHardeningContracts`, followed by a fresh,
  verbose, non-race run of that aggregate with its 500 ms budget enforced
- the containment inventory check, profile `darwin-host` on macOS and `linux-host` on Linux or in Docker (below)
- `golangci-lint fmt --diff` (all Go files, including inactive build tags)
- `golangci-lint run`
- `go test -race -timeout 30m ./...`

Local CI and all three Linux race shards use a 30-minute timeout per test binary.
`cmd/golem` can take about 14 minutes under the race detector on macOS, and
`cmd/llm-bench` can exceed ten minutes on GitHub's Linux runners.

`full` runs the pre-push suite plus:

- `go test -run '^$' ./...` (host prerequisite that must pass before any cross-platform lane starts)
- the 7 cross-platform `(GOOS, GOARCH, CGO_ENABLED=0)` lanes (`windows/amd64`, `darwin/amd64`, and `darwin/arm64` running `go build` strictly before `go vet`, plus `freebsd/amd64` `go vet` and `windows/arm64`, `linux/amd64`, and `linux/arm64` `go build`) scheduled heaviest-first under `CI_LOCAL_SMOKE_JOBS` bounded workers (default `2`). When running more than one lane at once and `GOMAXPROCS` is unset, each worker budgets `GOMAXPROCS` to `floor(effective_cpus / workers)` (respecting Linux cgroup v2 CPU quotas) so concurrent Go builds do not oversubscribe small runners. `--mode compile-smoke` runs only these 7 cross-platform lanes. Lane output is replayed in lane order after earlier lanes finish, so each lane also prints one `ci-local: compile smoke lane <os>/<arch>: ok in <n>s` (or `failed (exit <code>) in <n>s`) line to stderr as soon as it ends.
- the bounded fuzz gate (`--mode fuzz`, #512): iterates over the `fuzz_targets` list in `scripts/ci-local` (`<package>:<FuzzTarget>:<fuzztime>`, currently `./signing:FuzzCanonicalize:5s`). For each entry it verifies discovery with `go test -list '^<target>$' <pkg>`, then runs `go test -timeout 120s -v -run '^$' -fuzz '^<target>$' -fuzztime=<fuzztime> -fuzzminimizetime=10s <pkg>` and requires both `--- PASS: <target>` and a positive generated `execs:` count so a renamed, skipped, or unexecuted target cannot pass hollow. Saved crashers under `testdata/fuzz/<target>` and newly discovered crashers fail the gate; passing runs store generated interesting inputs only under `$GOCACHE/fuzz`, leaving the working tree clean. Future fuzz targets opt in by adding one `<package>:<FuzzTarget>:<fuzztime>` line to `fuzz_targets` in `scripts/ci-local`.

In Docker `full` mode with at least four effective CPUs and no explicit
`GOMAXPROCS`, the race suite and host test compilation start together after
lint. Compilation gets one quarter of the CPUs rounded down, with each
cross-platform worker using one CPU and `CI_LOCAL_SMOKE_JOBS` capped at that
budget. The race suite gets the remaining CPUs. Both must succeed. If both
fail the runner returns the race exit code. Once both succeed, the bounded fuzz
phase runs with full CPUs. Phase durations overlap for the race and compile
phases, so adding them overstates wall time. Smaller containers and host runs
keep the sequential phase order.

The repository-wide test pass (`go test -race ./...` in `pre-push`/`full`, or
`go test -count=1 ./...` in `docs`) owns discovery of platform-eligible unit
tests. The additional security-contract phase discovers and runs only
`TestHardeningContracts`; it does not replace or duplicate that broad pass.
Host and Docker test modes (`security`, `docs`, `pre-push`, `full`) require
`python3` so the existing audit regression cannot silently skip for a missing
interpreter.

The gate clears inherited `GOROOT` for both Go and lint and overrides `GOFLAGS`,
including values saved with `go env -w`, so local defaults cannot silently filter
out tests. It requires both the exact top-level aggregate and its `Active` group
to report `PASS`: every real contract lives under `Active`, so a zero-test
success, a top-level `SKIP`, or a skipped `Active` group fails before formatting.
Only the two declared boundary groups (`ZT-605` and `ZT-606`) may skip; any
other `SKIP` line inside the aggregate fails, including the retired `ZT-602`
slot (#431 project-trust coverage lives in `cmd/golem`, in
`TestProjectTrustLiveConsentAndFreshness`, and in the `projectcontext` tests).
Removing a contract call outright emits no skip, so that remains a review
responsibility; the gate proves the named groups executed, not that their
contents are complete.

The aggregate phase uses these exact commands (with `GOROOT` unset and
`GOFLAGS=' '` exported for the rest of the script):

```bash
go test -list '^TestHardeningContracts$' ./agent
go test -count=1 -timeout 60s -v -exec "env GOTMPDIR=$ram_tmp" -run '^TestHardeningContracts$' ./agent -args -hardening-budget
```

`$ram_tmp` is `/dev/shm` where that directory exists and is writable (Linux,
including the Docker gate) and empty elsewhere (macOS), which selects the
default temp directory. The run prints which one it used.

The 60-second timeout bounds a hung contract well under Go's ten-minute
default. `-hardening-budget` makes the aggregate assert its 500 ms wall-clock
budget, cleanup included. Only this isolated run passes it; the
repository-wide race pass runs the same contracts without it, because there the
aggregate competes with every other package's tests for disk and CPU.

Isolation alone did not remove that contention. Between October and December
2026 the isolated run went over budget in 3 of 694 timed CI job attempts, each
time in one contract, ZT-603 (MCP catalog trust). It is the only contract that
calls `fsync`: 18 times, for durable pin and key writes. An `fsync` can wait for
unrelated data the kernel is already flushing, such as a Go cache unpacked
seconds earlier. A container experiment reproduced that stall; the CI runs did
not time `fsync`, so there it is the likely cause, not a proven one. On Linux
the budgeted run therefore keeps its temp files in RAM, where `fsync` does not
wait for a disk. Sleeps, retries and timeouts still count against the budget;
added disk syncs no longer do. The race and docs-tier test runs still exercise
the contracts on the normal temp directory, without the budget.

When a budget failure's `-v` output shows ZT-603 dominating, check the printed
temp directory first. If it is `/dev/shm`, suspect a regression. If it is
`default`, suspect machine load, especially disk (measurements in PR #604).

The script also requires the run to log `budget enforced: true`. Renaming the
flag in the test fails this run on an undefined flag; dropping it from the
script fails `scripts/test-ci-local`, which pins the exact command, and fails
the log check; deleting the budget block fails the log check. Deleting or
inverting only the assertion remains a review responsibility.

### Containment inventory check (#452)

After the aggregate passes, every mode other than `compile-smoke` and `fuzz`
(`security`, `docs`, `pre-push`, and `full`) runs the execution checker for
`docs/security/containment-inventory.json`.
`ci-local` selects `darwin-host` on macOS; Linux and Docker retain
`linux-host`, whose no-skip rule is unchanged:

```bash
go run ./internal/containmentinv/check -inventory docs/security/containment-inventory.json -profile "$containment_profile" -evidence-out "$evidence_out"
```

`$evidence_out` is a fresh `mktemp` file under `$TMPDIR`, or the path
`--evidence-out` names (the CI job passes `$RUNNER_TEMP/containment-linux-host.json`);
`ci-local` prints it as `containment evidence: <path>` after the check passes.
`-jobs` sets how many package runs execute at once (`0`, the default, runs 2
packages at once for `linux-host` and `darwin-host` and 1 for every other
profile; negative values fail before any package starts). `-jobs` does not
enter the evidence `flags`, and results are still reported in plan order.

The inventory lint checks non-scenario refs for a structural path from the named top-level test
to the marked function, including helper calls, registered function values,
and imports of the package's test bridge. Unrelated tests cannot stand in for
the marked assertion. This is static reference validation, not a proof of
control flow inside each test; scenario refs retain their registry binding.

The checker is the single runner of `TestContainment` in this phase, and of
every other test leaf a row of the inventory makes mandatory on the profile. It
groups those refs by package and runs each package once with
`go test -count=1 -json -timeout <profile timeout> [-race] [-tags ...] -run <pattern>`,
where the pattern has one `|` alternative per cited leaf, each
`/`-separated component anchored and quoted, so it selects exactly the cited
leaves and every subtest of a cited parent. It decides from the complete event stream: every cited leaf needs a
`run` and a terminal `pass` event, the package needs its own `pass`, and
`go test` must exit 0. A missing leaf, a skip of a cited leaf or of any
subtest under it, a truncated stream, a line that is not a JSON event, an
event with an action `go test -json` does not emit, a `build-fail` event, a
nonzero `go test` exit or a timeout fails the profile. Unknown fields are
ignored, and `build-output` events (a linker warning, say) never fail a run by
themselves; on a failed run their text is printed with the failed tests'
output. `go test`
reports a parent whose subtest skipped as passing, so the checker counts a
skip or failure anywhere under a cited leaf as that leaf's own. `linux-host`
allows no skip; other profiles allow only their enumerated
`<leaf>=capability:<cap>` entries, matched against the reason the test logs
when it skips. The inventory lint enforces both: an allowed skip on
`linux-host`, or a reason of any other form, fails `TestCommittedInventory`.
For a `TestContainment/<X>` leaf the capability must be the first of
scenario X's caps that the profile's `caps` lack, the only reason X can log
there. A row whose every ref is an allowed skip on a profile is skip-allowed
there, not mandatory, and may not list that profile; the checker still runs
the profile's skip-allowed leaves, so each must pass or skip with its allowed
reason. An allowed descendant skip also excludes its cited parent from the
successful `executed` evidence. A failure prints either the captured stream,
when it does not decode,
or the failed tests' output, and
`containment inventory check failed (profile <selected profile>)`, and ends `ci-local`
before formatting. The checker's own tests (`internal/containmentinv`) feed it
recorded event streams; no ordinary package test launches `go test`.

Each profile's `-timeout` lives in the inventory: 120 s for every profile. It
is a hang bound, not a performance budget. The slowest package measured
locally (`./agent/tools`) takes about 30 s wall on an M3 Max, and GitHub
runners and Docker on macOS can be several times slower; tighten the bound
from wall time rather than the `Elapsed` of a test with parallel subtests,
which leaves out the time spent waiting for them.

Each run writes evidence JSON, on failure too (with `failures`). It is CI
output, never committed. Evidence is identity-stamped and, in a git checkout,
measured for cleanliness; it is not cross-verified across profiles, and no
step compares one profile's evidence with another's. The checker's success
line, `containment check: <profile> <n> leaves passed (tree
<tree> commit <commit> source_digest <digest>)`, repeats its identity fields
(`none` when empty), so a run whose evidence file is discarded still shows
what it bound:

| Field | Meaning |
| --- | --- |
| `source_digest` | SHA-256 over the sorted `path\|sha256(content)` lines of every tracked file, hidden directories such as `.github` included: `git ls-files` in a checkout, every file but `.git` in the hook's export, so both digest the same tree alike. A symlink digests its target. A manual run whose digest fails records `unknown` (below); with a forwarded identity the failure fails the run. |
| `tree`, `commit` | `GO_LLM_CI_TREE` and `GO_LLM_CI_COMMIT`, set by the pre-push hook and the CI checker steps: stamped as forwarded |
| `measured_tree` | in a git checkout, `git rev-parse HEAD^{tree}`; absent in the hook's `.git`-free export, which is clean by construction (`git archive` of the forwarded tree) |
| `pr_head` | `GO_LLM_CI_PR_HEAD`, the pull request's head commit, which the CI checker steps set; absent when empty (the hook, a manual run, `workflow_dispatch`) |
| `dirty` | `true` when either identity variable is absent (`commit` is then `unknown`), when the running GOOS differs from the profile's, such as `linux-host` on a darwin host, or, in a checkout, unless `measured_tree` equals `tree` and `git status --porcelain --untracked-files=no` is empty. With a forwarded identity, a tracked file missing from the checkout, a failing `git` or a dirty measurement fails the run: the checker exits non-zero instead of publishing evidence stamped as that commit's |
| `goos`, `goarch`, `go_version` | the platform and Go toolchain that ran the checker (`runtime.GOOS`, `runtime.GOARCH`, `runtime.Version()`) |
| `inventory_digest` | SHA-256 of the inventory file |
| `profile`, `flags` | the profile and the `go test` flags every package run shared |
| `executed` | `<package> <leaf>` for every leaf that passed, sorted; an allowed skip is not listed |
| `failures` | on a failed run, each package run's errors and the final error; absent on success |

A manual run (`scripts/ci-local` on a working tree, or Docker without the
hook) has no forwarded identity, so it records `"commit": "unknown"` and
`"dirty": true` and is never treated as CI evidence; a run that forwards an
identity but measures dirty fails instead. When its digest cannot be
computed, as when the Docker gate runs from a linked worktree whose `.git`
pointer names host-only metadata, or git refuses a checkout another uid owns,
it records `"source_digest": "unknown"` and the check still runs.

The local Docker service runs as an unprivileged user (uid 1000), so the
permission-denial tests that skip under root execute in the gate exactly as they
do on the GitHub runner. Native CI workflows still separately enforce real Linux
bwrap confinement and real Darwin Seatbelt confinement; the local image provides
neither. Bounded generated fuzzing runs in `--mode full` and `--mode fuzz` (#512).

The compose service sets `init: true`, so tini runs as PID 1 and reaps the
orphans a killed process group leaves behind. The process-reaping tests also
treat a zombie as gone, because an invocation without an init (`sh -c '...; go
test ...'` execs its final command, leaving `go` as PID 1) never reaps them and
`kill(pid, 0)` alone would then report every dead orphan as alive.

## Git Hook

The pre-push hook lives at `.githooks/pre-push`. Git passes it one
`<local ref> <local oid> <remote ref> <remote oid>` line per updated ref. The
hook peels each updated id to its tree and exports each distinct tree under a
fresh `mktemp -d` directory. It uses isolated Git metadata with export exclusions
and checkout conversions disabled: local, global and committed attributes cannot exclude tracked files,
transform their bytes or run host-side smudge filters. Executable bits and
symlinks are preserved. The source objects must be available locally; a partial
clone with missing objects fails the gate until those objects are fetched.

The hook snapshots `docker-compose.ci.yml` and `Dockerfile.ci` from its own
installation's repository into a separate, minimal build directory, and
snapshots the installation's `scripts/ci-scope` and `scripts/ci-local` outside
that build context. From the minimal build directory it runs the equivalent of:

```bash
GO_LLM_CI_SOURCE=/path/to/export GO_LLM_CI_TREE=<tree> GO_LLM_CI_COMMIT=<commit> docker compose --env-file /dev/null -f docker-compose.ci.yml run --build --rm -T ci ./scripts/ci-local --mode <docs|full>
```

#### Fail-closed incremental tier routing

Before deduplicating trees, the hook classifies every non-delete ref update and
aggregates the maximum gate mode per tree (`full` wins over `docs` regardless
of stdin order; a feature branch and a tag naming one tree always run `--mode
full`). It prints one `pre-push: ref <remote_ref>: tier=<tier> mode=<docs|full>
(<reason>)` line per ref and one `pre-push: gating tree <tree> (mode <mode>) in
<dir>` line per gated tree.

Only an incremental fast-forward update to an existing ordinary destination
branch can route to Docker `--mode docs`:

- **Destination ref:** must start with the exact `refs/heads/` namespace and
  its branch name must not be `main` or `develop` (case-insensitively).
  Protected branches, mixed-case namespace spellings, `refs/tags/*`, and other
  ref namespaces always run `--mode full`.
- **Existing baseline only:** brand-new refs (all-zero `remote_oid` on first
  push) always run `--mode full`; local `refs/remotes/*/develop` caches are
  never trusted as a baseline.
- **Local-only graph verification:** object peeling and archive export run
  through an isolated, non-promisor object view with `GIT_NO_LAZY_FETCH=1`
  exported up front; shallow repositories, partial clones
  (`extensions.partialclone`, any `remote.*.promisor=true`, or any
  `remote.*.partialclonefilter`), bare trees without a commit, missing local
  `remote_oid` objects, non-fast-forward updates, and ancestry errors all fall
  back to `--mode full` without lazy fetches. Missing pushed tree objects still
  abort the push.
- **Reviewed installation compatibility:** the pushed commit's
  `scripts/ci-local` must be a regular executable blob (`100755`) matching the
  hook installation's `scripts/ci-local` byte-for-byte, so older branches
  lacking `--mode docs` and modified foreign runners fall back to `--mode
  full`.
- **Protected control files & trusted classifier:** any diff touching
  `scripts/ci-scope`, `scripts/ci-local`, `.githooks/`, `.github/`, any
  `.gitattributes`, `Dockerfile.ci`, or `docker-compose.ci.yml`
  (case-insensitively), or any missing, failing, or malformed output from the
  installation's snapshotted `scripts/ci-scope --range <remote_oid> <commit>`
  falls back to `--mode full`. The classifier always comes from the reviewed
  hook installation (worktree-relative by default under `core.hooksPath=.githooks`,
  or a pinned checkout via an absolute `core.hooksPath`), never from the pushed
  Git object tree.
- **Tier mapping:** `docs` and `skip` route to Docker `--mode docs`; `portable`
  and `full` route to Docker `--mode full`. A failed `--mode docs` gate blocks
  the push immediately with its exit status and is never retried.

This is an **incremental** local optimization over Git's advertised
`remote_oid..commit` update only: it makes no claim about whether `remote_oid`
previously passed a local gate, does not establish that the whole feature
branch contains only documents, and does not determine the eventual GitHub PR
tier (GitHub always classifies the PR's full `HEAD^1..HEAD` merge diff and
retains the `skip`-tier CI/changelog guards). Git's hook protocol supplies
destination refs and OIDs rather than push flags (`--all`, `--mirror`,
`--tags`, `--force-with-lease`): a `--force-with-lease` push that is actually a
fast-forward follows the same fast-forward rules, and a same-tree commit with
an empty diff runs `--mode full`.

`-T` disables pseudo-terminal allocation because Git supplies ref updates on
standard input even when the hook writes its output to a terminal.

`GO_LLM_CI_TREE` and `GO_LLM_CI_COMMIT` name the gated tree and the pushed
commit; the Compose service passes both through, and the containment evidence
records them. The evidence file is written inside the container and discarded
with it, so the hook's output carries the identity instead: the checker's
success line names the tree, commit and source digest it bound. An annotated
tag forwards the commit it peels to, and when several refs name one tree the
first listed supplies the commit. A tag of a bare tree has no commit, so its
evidence records `commit: unknown`.

The container therefore sees exactly the pushed source tree: gitignored files (such as
the Go snapshots under `docs/superpowers/` in a main checkout), untracked files
and uncommitted source edits cannot change its input. `scripts/ci-local` and the
tests come from the pushed tree, but host-side Docker settings come only from
the trusted hook installation. Pushed Compose, Dockerfile, `.env` and
`.dockerignore` files are never loaded as host configuration. This matters when
forwarding another person's fetched branch: its Compose file must not be able
to grant itself host mounts or privileged execution. Review CI tooling changes
in the hook installation's checkout before using them; an absolute
`core.hooksPath` can point there from other worktrees. The minimal build directory
contains only the trusted Compose and Dockerfile, so changes that add Dockerfile
`COPY` inputs must update the hook as well. Manual Docker commands still use the
current checkout's configuration and source. A tree without the local-CI script
and module markers, such as an old tag, cannot pass the hook. Only ref tips are gated,
not the commits between them; a branch and its tag at one commit are gated
once; several trees are gated in the order git lists them, and the first
failure blocks the push. A push that only deletes remote refs, or updates
nothing, runs no gate. A line that is not git's four-field shape (two 40- or
64-hex ids, a `refs/` remote ref, a non-empty source) fails the push; a source
expression containing a newline cannot be parsed, so push such a source by its
id. Local `git replace` mappings are ignored: the gate checks the objects git
sends.

An interrupted push (Ctrl-C, or a closed terminal) removes the gate's container, named
`go-llm-prepush-<pid>`, and the export; without that, compose would exit and
leave the container running. If the removal fails (the Docker daemon is
unreachable, say), the hook prints the `docker rm -f` command to run.

The export lives under `$TMPDIR`, which the Docker host must be able to
bind-mount. Docker Desktop shares it by default; on another runtime, point
`TMPDIR` at a shared directory for the push.

The manual commands above gate the working tree, uncommitted edits included.
To simulate a new-branch push (`--mode full`) on a clean export of `HEAD`:

```bash
printf 'manual %s refs/heads/manual 0000000000000000000000000000000000000000\n' "$(git rev-parse HEAD)" | .githooks/pre-push
```

To simulate an incremental fast-forward push against a known prior commit (for
example `HEAD~1`, routing to `--mode docs` when only eligible documents changed):

```bash
printf 'manual %s refs/heads/manual %s\n' "$(git rev-parse HEAD)" "$(git rev-parse HEAD~1)" | .githooks/pre-push
```

Pushes fail locally if the image build or the selected Docker gate (`--mode
full`, or `--mode docs` for verified fast-forward docs-only updates) fails for
a pushed tree.

The setup script only updates this clone's local Git config:

```bash
git config core.hooksPath .githooks
```

## GitHub Actions

The `CI` workflow runs on `pull_request` so protected branches receive the required `Lint & Test` status. It does not run on ordinary pushes. Its `Security contracts` step runs `scripts/ci-local --mode security`, the same discovery, exact-`PASS`, and skip-allowlist gate the pre-push hook runs, so a renamed, skipped, or hollowed-out aggregate cannot pass the required check by bypassing the local hook. That includes the containment inventory check for `linux-host`. Its `Cross-platform compile smoke` step likewise delegates to `scripts/ci-local --mode compile-smoke` so CI and local `--mode full` share one matrix and bounded worker runner, and its `Bounded fuzz gate` step delegates to `scripts/ci-local --mode fuzz` so both share one opt-in target list, bound, and pass check (#512).

CI and release builds use the toolchain declared in `go.mod`. On a non-draft
[`portable` or `full` run](#changed-path-tiers), `CI` fans out `preflight`
(`Lint & Checks`) alongside three parallel race-test shards (`race-golem` for
`./cmd/golem`, `race-bench` for `./cmd/llm-bench`, and `race-other` for every
remaining package from `go list ./...`), each logging `go version` and running
`go test -race -timeout 30m`. The `ci` (`Lint & Test`) gate job runs with
`if: always()` and fails unless `preflight` and all three race shards succeed,
preserving the required branch-protection status check name.

Both `CI` and `macOS Compile Smoke` subscribe to `pull_request` activity types
`[opened, synchronize, reopened, ready_for_review]`. While a pull request
targeting `develop` is marked **Draft** (`draft=true`), `Classify changed
paths` lets fast checks (`preflight` lint, format, security contracts,
cross-platform compile smoke, bounded fuzz gate, GoReleaser validation) run while skipping the
three `-race` shards and the `macOS Compile Smoke` Go/test steps. Marking the
PR ready for review triggers `ready_for_review` and runs the full applicable
suite. Pull requests targeting `main` and `workflow_dispatch` runs always set
`draft=false`.

A draft run reports its two reduced checks as `Lint & Test (draft, race tests
skipped)` and `macOS Compile Smoke (draft, skipped)`, so the required
`Lint & Test` and `macOS Compile Smoke` checks stay unreported until a full run
posts them. Marking a pull request ready adds no commit, and GitHub creates the
gate job's check only once its upstream jobs finish, so a draft's green
`Lint & Test` could otherwise satisfy branch protection while the race shards
were still running.

| Check | Toolchain | Checks |
| --- | --- | --- |
| `Lint & Test` | `go-version-file: go.mod` (the `toolchain` directive, or `go` without one) | CI/changelog self-tests and guards, lint, formatting, security contracts, non-race benchmark report and capture tests, race tests, cross-platform compile smoke (`cmd/golem` and `cmd/go-llm-mcp` builds for every release target, plus `go vet ./...` for Windows, FreeBSD and darwin amd64/arm64, all cgo-off), bounded fuzz gate (`./scripts/ci-local --mode fuzz`), and GoReleaser config validation |
| `Windows SQLite URIs` | `go-version-file: go.mod` on `windows-latest` | With `CGO_ENABLED=0`: `go test -count=1 -p 1 -v` (one package at a time, so the lock-budget timing tests are not starved) on `./internal/sqlitedsn ./internal/sqlitetest ./transcript ./memory ./provider ./rag`, covering native Windows path resolution, SQLite URI parsing, the Windows VFS and each store opener's own tests (concurrent first opens, fail-closed WAL, sidecars), which the Linux compile smoke cannot exercise; then the workspace identity and undo tests in `./agent/tools` and `./cmd/golem` (#658). `-v` keeps the lock-holder tests' logged timings visible |

The macOS compile-smoke workflow also runs on pull requests to `develop` and `main`, providing the required native-Darwin status and real Seatbelt confinement coverage. It remains available as a manual fallback through `workflow_dispatch`. Local Docker CI is the blocking path before pushes during normal development.

The Darwin background-exec selector also runs the #481 exit-observer
regressions (`TestProcessExitObserverAlreadyExitedChildRecovers` and
`TestProcessExitObserverRegistrationFailsClosed`); `scripts/test-ci-local` pins
that selector alongside the Seatbelt ones.

To verify real macOS Keychain round-trips (`Set` -> `Get` -> `Delete` with a
unique synthetic item cleaned up on exit) on a local macOS workstation, run the
opt-in `keyring_integration` test:

```bash
go test -tags keyring_integration -count=1 -v -run '^TestOSCredentialStoreMacOSKeychainRoundTrip$' ./config
```

On Linux, the following test creates a disposable home and private D-Bus
session. It round-trips a synthetic key, locks the temporary login collection
and checks that an implicit lookup never calls `Unlock`. It skips if
`dbus-run-session`, `dbus-monitor`, `gnome-keyring-daemon` or `gdbus` is absent.

```sh
go test -tags keyring_integration -count=1 -v -run '^TestLinuxSecretServiceRead$' ./config
```

### Vulnerability scan

The `govulncheck` workflow runs `govulncheck ./...` for Linux, macOS and
Windows and fails when go-llm can reach a known vulnerability in a dependency
or the standard library, or when a scan cannot finish. The advisory database
changes while the code stays the same, so it runs:

- every Monday at 07:17 UTC on `develop`, and on demand through
  `workflow_dispatch`;
- on pull requests that change `go.mod` or `go.sum`;
- on every pull request into `main`, through `govulncheck-release.yml`.

Other pull requests are not scanned, because a new advisory would block work
that has nothing to do with it. `scripts/ci-local` and the pre-push hook do not
scan either, since they should not need the network. Branch protection on
`main` requires the release scan (`Release scan / Reachable vulnerabilities`);
`develop` leaves it non-required.

A failed run is the alert; nothing opens an issue. GitHub emails a failed
scheduled run to whoever last changed the workflow's `cron` line, if they have
Actions notifications on. It also disables schedules in a public repository
after 60 days without activity; re-enable the workflow in the Actions tab.

To run the same scan locally, install the version pinned in
`.github/workflows/govulncheck.yml`:

```bash
go install golang.org/x/vuln/cmd/govulncheck@v1.11.0
```

```bash
PATH="$(go env GOROOT)/bin:$PATH" GOOS=linux govulncheck ./...
```

The `PATH` prefix matters when your installed Go is older than the one `go.mod`
selects. govulncheck v1.10.0 and later otherwise take the older version for the
standard library and stop with `requires go1.27 or later`. Repeat with
`GOOS=darwin` and `GOOS=windows`, whose dependencies differ.

To update the tool, change the version in the workflow and here. That alone does
not start a scan, so run the workflow on the branch:
`gh workflow run govulncheck.yml --ref <branch>`.

### Changed-path tiers

A pull request that changes only documents does not need every check a code
change does. Each job's first step after checkout, `Classify changed paths`,
runs `scripts/ci-scope` on what GitHub's test merge commit adds over its base
(`git diff HEAD^1 HEAD`) and publishes one tier; the job's later steps are
gated on it. Every required check still runs and, outside a draft run, reports.

| Tier | Paths (every changed path must qualify) | What runs |
| --- | --- | --- |
| `skip` | `docs/releases/*.md`, `changelog.d/*.md` except `changelog.d/README.md` | the CI and changelog self-tests and guards; every other step is skipped |
| `docs` | other `docs/` `.md` and `.json` files (not `docs/llm/` or `docs/security/containment-inventory.json`), top-level `*.md`, `assets/` `.svg` and `.png` | `Lint & Checks`: the guards, security contracts and `go test -count=1 ./...` without `-race`; `macOS Compile Smoke` skips Go setup and tests; the other native jobs run as usual |
| `portable` | listed portable packages, benchmark/eval fixtures (`docs/llm/`), and non-Darwin tooling/scripts outside the macOS Seatbelt/APFS/PTY/containment surface | full `Lint & Test` (including all three `-race` shards on non-draft PRs), `Linux Sandbox (bwrap)`, `Agentflow compatibility`, `Windows SQLite URIs`, and `macOS Compile Smoke`'s `Compile smoke` (`go test -run '^$' ./...`) without the 18 native Darwin/Seatbelt/APFS steps |
| `full` | anything else (including `agent/`, `golem/`, `cmd/golem/`, `mcp/`, `mcpclient/`, `fingerprint/`, `internal/containmentinv/`, `internal/pathguard/`, `internal/secretscan/`, `docs/security/containment-inventory.json`, `go.mod`, `go.sum`, `scripts/ci-local`, `scripts/ci-scope`, `.github/`, and any unlisted path) | everything |

A path is `full` whatever its folder when the classifier cannot judge it
safely: a mode other than a regular file (or an executable bit in `skip`/`docs`),
a byte outside `[A-Za-z0-9._/-]`, a `.`, `..`, trailing-dot, over-255-byte or
Windows-reserved component, or (for `skip`/`docs`) a `.go` file in any folder
above it (a Go package can embed files below it). Every path is `full` while
the tree has names that collide under case folding, any entry with a byte
outside that set, or any symlink other than the known external
`DEVELOPMENT_PRINCIPLES.md` link. The classify step runs the base commit's
`scripts/ci-scope`, never the checkout's copy, and a pull request that changes
`scripts/ci-scope`, any `.gitattributes` or `.github/` (in any letter case)
runs `full` without asking it, as does a pull request into `main` or a manual
run. A classifier error, or output other than exactly one tier, fails the job;
it never skips work.

Anything that reads or cites a `skip`-tier path (a test, a script, a workflow
step, or a data file such as the containment inventory) must move that path
out of the tier in `scripts/ci-scope`; anything that reads a `docs`-tier path
in a lane the docs tier skips (including `macOS Compile Smoke`) must move that
path out of `docs`; and any path that gains Darwin-specific, Seatbelt, APFS,
PTY, or containment behavior must move from `portable` to `full`. Only
a `_darwin` file name (`x_darwin.go`, `x_darwin_arm64.go`, `x_darwin_test.go`) is
`full` on its own, in every folder; a build tag or a runtime check inside a file
is not read.
`scripts/test-ci-scope` pins the classifier and the shipped classify step;
`scripts/test-ci-local` pins each job's gates.

Retargeting an open pull request to another base starts no workflow, so the
checks from the old base stand. After retargeting, push or close and reopen
the pull request so CI reruns.

### Containment inventory profiles (#452)

Each inventory profile runs the containment checker in the job that has its
platform and capabilities:

| Profile | Runs in | Notes |
| --- | --- | --- |
| `linux-host` | `Lint & Checks`, `Security contracts` step (through `ci-local`); the Docker pre-push hook; manual `ci-local` on Linux | no skips |
| `bwrap` | `Linux Sandbox (bwrap)`, `Containment inventory (bwrap)` | `GO_LLM_REQUIRE_BWRAP=1` |
| `agentflow-integration` | `Agentflow compatibility`, inside both the installed and source steps | `-tags agentflow_integration`; a separate step would lack the venv or `AGENTFLOW_SRC`, and its required tests would skip |
| `windows` | `Windows SQLite URIs`, `Containment inventory (windows)` | `GITMETA-BUILDERS` and `GITMETA-PREVIEW` make 13 `./agent/tools` leaves mandatory (`windows 13 leaves passed`); the exec and unix scenarios are skip-allowed for `capability:exec` or `capability:unix` (`caps: bash`, Git Bash on the runner's PATH) |
| `darwin-host` | `macOS Compile Smoke`, `Containment inventory (darwin-host)`; manual `ci-local` on macOS | only the pinned `TestHarnessPlanUnverifiedSpelling=capability:linux` skip |
| `seatbelt` | `macOS Compile Smoke`, `Containment inventory (seatbelt)` | `GO_LLM_REQUIRE_SEATBELT=1`, no race |

Rows expected to pass on Windows but not yet observed green there, and so
not mandatory on `windows`: `GRANT-MCP` (`TestContainment/M1`) and
`GRANT-SUBMITPLAN` (`TestContainment/P1`), which need no capability, and
`PATH-ABS` and `PATH-DOTDOT` (`W1`, `W2`, gated on `capability:unix` until
then). List each on `windows` after a Windows CI run shows it green.

Every checker step sets `GO_LLM_CI_COMMIT` to `github.sha`,
`GO_LLM_CI_PR_HEAD` to `github.event.pull_request.head.sha`, and resolves
`GO_LLM_CI_TREE` in the step with `git rev-parse "${GITHUB_SHA}^{tree}"`, as
its own statement so a failed resolution fails the step under `bash -e`. It
writes `$RUNNER_TEMP/containment-<profile>.json` (the agentflow steps add
`-installed` or `-source`), and each job uploads its files as a
`containment-*` artifact under `if: always()`, so a failed run's evidence is
published too. On the `skip` tier the checker steps do not run and no
evidence is uploaded. `scripts/test-ci-local` pins every checker step and
upload, so removing one fails the self-test.

The Windows checkout converts line endings (the runner's git sets
`core.autocrlf`; the root `.gitattributes` pins only `scripts/ci-scope` to LF,
and `agent/testdata/hardening/.gitattributes` keeps `*.input` and `*.want`
byte-exact), so the windows profile's `source_digest` differs from the other
profiles' for the same commit. Evidence from different profiles names one source through `tree`
and `commit`; `source_digest` compares runs within a platform. Nothing checks
the profiles against each other.

### Linux sandbox confinement (#441)

The `Linux Sandbox (bwrap)` job in the `CI` workflow runs the bwrap
behavioral suite on a pinned `ubuntu-24.04` VM with
`GO_LLM_REQUIRE_BWRAP=1`, which turns a capability skip into a hard
failure. This job is the required behavioral gate for the bwrap backend:
the Docker-backed local CI container runs the cross-platform policy and unit
tests, but its image does not provide bwrap or promise user-namespace capability.
Do not add a privileged or security-opt-weakened compose service to emulate that
runner; the VM job is the gate.

When Ubuntu's unprivileged-userns AppArmor restriction is active, the job
loads the distro's narrow `bwrap-userns-restrict` profile for
`/usr/bin/bwrap` instead of disabling the global sysctl.

Because the Docker service runs unprivileged, tests that skip under root
execute in the gate (`TestWriteFilePreparingJournalAbortsOnWriteFailure`, for
example), and `scripts/ci-local` refuses to run the suite as root so a stale
root image cannot report a hollow green. Tests that skip on a case-sensitive
filesystem still skip in the container; the native Darwin job covers those.

## Updating Go and golangci-lint

The Docker runner uses `golang:1.27.5-alpine` and golangci-lint `v2.16.0`.
CI and release workflows read the `toolchain` directive in `go.mod`, or the
`go` directive when there is no `toolchain` line. Go rejects a `toolchain` line
equal to the `go` line, so add one only to build with a newer Go than library
consumers need. Raise `go` when they must upgrade too, as they did for the
standard-library security fixes in Go 1.27.5 (#1030).
A floating image tag once picked up a Go patch whose export data the pinned
linter could not read (#669).

1. Update the Go version in `go.mod` and the exact Alpine tag in `Dockerfile.ci`
   together. Run `docker buildx imagetools inspect golang:<version>-alpine`
   and copy the top-level `Digest:` for the multi-platform index. Individual
   platform manifests have different digests.
2. Pin the same stable linter in `GOLANGCI_LINT_VERSION` and the `Lint` step
   in `.github/workflows/ci.yml`. Run `./scripts/test-ci-local` to check the
   pins offline. It checks digest format only.
3. Rebuild and check the installed versions with
   `docker compose -f docker-compose.ci.yml run --build --rm ci sh -c 'go version && golangci-lint version'`.
   Run the full gate and confirm the GitHub lint job can load the packages too.

Keep the digest pin and omit the `# syntax=` line so BuildKit can reuse a
cached build without a registry lookup for the base tag or frontend image.
The runner installs `build-base` and sets `CGO_ENABLED=1` for the race detector.
