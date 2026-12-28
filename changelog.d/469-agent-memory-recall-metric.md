### Added — Agent-memory voluntary recall benchmark metric and seeded corpus (#469)

Extended `cmd/llm-bench` paired evaluation (`paired.go`, `report.go`) with a
voluntary agent-memory recall metric family and a committed 24-trace seeded
golden corpus (`docs/llm/memory-recall-corpus/`), kept cleanly distinct from
`#864`'s pre-recalled `files=differ` label evaluation (`cmd/llm-bench/recall.go`).

- **Seeded golden corpus (`docs/llm/memory-recall-corpus/`)**: 24 deterministic
  traces built from `cases.json` (`-build-memory-recall-corpus`) covering all
  three base strata (`relevant_present`=16, `none_present`=4,
  `other_workspace`=4) and the 2026-10-29 triage addendum dimensions: retrieval
  within the default search limit of `8` and byte budget, separate evidence-use
  grading (LongMemEval split), stale-fact abstention, repeated failed
  approaches, query form (`exact` vs `paraphrased`), and session lifecycle
  (`active_session`, `post_compaction`, `post_restart`) using Golem's shipped
  session-backed agent-memory prompt and real `memory.MemoryRecordStore`
  replays.
- **Paired bootstrap-CI reporting & zero-leak gate**: extended
  `computePairedAnalysis` and `formatPairedReport` (reusing `bootstrapDeltaCI`,
  `seed=1`, `n=10000`, and allowing label-free `-paired-report -labels ""`) to
  report recall firing rate, false-recall rate, evidence retrieval rate,
  evidence-use rate, use-given-retrieval, stale-fact action error rate,
  repeated-failed-approach rate, added context bytes, per-stratum counts,
  paired model-vs-baseline deltas with 95% CIs, and a zero cross-workspace leak
  check.
- **Falsifiability, prerequisites check & live baseline**: added committed
  falsifiability tests proving removing `agent_memory_search` from the corpus
  toolset drives recall rate to `0`, added `-check-memory-recall-prereqs` to
  validate corpus invariants and local model availability, and published the
  shipped-configuration baseline in
  `docs/llm/benchmarks/2026-12-26-agent-memory-recall-baseline.md` (0
  cross-workspace leaks).
