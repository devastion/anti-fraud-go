# Benchmarks and load tests

Historical measurements are reports, not fresh measurements of the current SQLite implementation. Full-scale SQLite seed, load and container workflows remain unverified; PostgreSQL results do not establish SQLite performance.

## Go microbenchmarks

```sh
make bench
go test -run '^$' -bench . -benchmem -count=10 ./internal/... | tee new.txt
benchstat old.txt new.txt
```

`make bench` runs one pass over benchmarks under `internal/` and appends the combined output, command, UTC timestamp and exit status to `BENCHMARK_RUNS.md`. Output remains visible on the terminal. Commit the history to share it and preserve it across checkouts. Direct `go test` commands and `make load` do not append to this history.

For a before/after comparison, collect 10 runs from each revision on the same machine and compare the raw output files with `benchstat`, which must be available separately. The Markdown history is not raw `benchstat` input. A single run varies; the comparison commands and tool availability have not been tested here.

History writes use `BENCHMARK_RUNS.md.lock/` and wait up to five seconds for another writer. Concurrent benchmark runs can still skew timings. If a recording fails, the command reports the retained `.benchmark-transcript-*` file for recovery. An interrupted append can leave a partial entry and a stale lock: first confirm that no benchmark process is appending, then remove the lock directory and inspect the history and any retained transcript before running again.

- `BenchmarkDecision` (`internal/rules/bench_test.go`) measures `rules.Evaluate` for a busy player and shared device, cycling through deposit attempt, withdrawal and bonus claim. This is not HTTP latency.
- `BenchmarkApply` (`internal/state/bench_test.go`) measures `State.Apply` on a 2,000-event flush, using a load-like mix over 1 million players after a simulated 10-minute warm-up. It reports `ns/event`; it does not measure database writes. Its 16 batches repeat, including event IDs.

### Historical microbenchmark history

Reported machine: Apple M5, 10 CPUs, 32 GiB, macOS, host Go without container limits. The second row is the reported median ± variation from 10 runs; the first is a single run.

| Date | Commit | Go | Change | Decision ns/op | Decision allocs/op | Apply µs/flush | Apply ns/event | Apply B/op | Apply allocs/flush |
|---|---|---|---|---:|---:|---:|---:|---:|---:|
| Phase 4, date not recorded | n/a | n/a | Baseline | 35 | 0 | 452 | 226 | n/a | 18 |
| 28.11.2026 | `aa6f92a` + uncommitted | 1.27.3 | After architecture refactor | 23.3 ± 2% | 0 | 343 ± 6% | 171.5 ± 6% | 129.9 KiB | 18 |

The baseline's 452 µs/flush is calculated from 226 ns/event × 2,000. The original notes say the baseline was a different single run on the same kind of machine; the change must not be attributed to the refactor without a same-machine, multi-run comparison. The implementation log separately reports 23 ns/op and 161 ns/event after the change without sufficient run details to reconcile the latter with the 10-run table; preserve it as a separate, unverified observation, not a replacement for the median.

## Load test

With a seeded, running app (see [TESTING.md](TESTING.md)):

```sh
make load
```

The command defaults to 10 minutes; `DURATION`, `PLAYERS`, `RUN_ID` and `K6_CPUS` can be set in the environment. Use a fresh, unique `RUN_ID` containing only letters, digits, underscores or hyphens; the command otherwise defaults to the current Unix time. Match `PLAYERS` to the seeded dataset. Shorter durations are useful for iteration, not evidence of sustained 10-minute performance.

Four concurrent k6 scenarios offer 1,500 single-event requests/s, 30 batches of 50/s, 500 decisions/s and 2 visibility iterations/s. Thresholds require decision p95 < 30 ms and p99 < 80 ms, request failure rate < 0.001, visibility success rate 1 and p99 < 1,000 ms, and zero dropped iterations. The command compares accepted events to the SQLite log for the run, checks app restart/OOM status, samples RSS and queue depth, and writes results under `load/results/`. A k6 failure, missing or failed lost-event check, or failed lifecycle check makes the command fail. Sampling every five seconds can miss peaks; flush counts and mean are cumulative server metrics, not necessarily run-only values.

To repeat the lost-event check for the run recorded in `load/results/run.env`, run `go run ./cmd/load --check-lost` from the project root. If `RUN_ID` is set, it must match the recorded run.

## Historical end-to-end measurements: PostgreSQL

These are two distinct historical 10-minute runs, not SQLite results. Both used 1 million players and 10 million preloaded events on an Apple M5, 10 cores, 32 GB RAM, macOS 27.2, OrbStack with Docker 29.8.2 (VM 10 CPUs, 16 GB); app and PostgreSQL were each limited to 2 CPUs and 2 GB, k6 to 4 CPUs. The first is the previously published run `1793859146`; the second is the phase 5 implementation-log run, with test mode off and profiling on. Missing values are marked —.

| Metric | Run 1793859146 | Phase 5 run |
|---|---:|---:|
| Unique events accepted / rate | 1,792,487 / 2,987/s | 1,792,320 / 2,987/s |
| Resends / duplicates reported | 13,570 / 13,570 | 13,698 / 13,698 |
| Decisions / rate | 300,001 / 500/s | 300,000 / 500/s |
| Requests / error rate | 1,220,406 / 0.0000% | 1,220,369 / 0.0000% |
| Decision latency p50 / p95 / p99 / max | 0.24 / 0.97 / 1.83 / 53.19 ms | 0.24 / 1.02 / 2.00 / 82.4 ms |
| All requests p50 / p95 / p99 | 7.95 / 14.75 / 17.61 ms | 7.9 / 14.5 / 17.5 ms |
| Visibility success / p50 / p99 / max | 100% / 11 / 19 / 36 ms | 100% / 11 / 19 / 32 ms |
| Lost events | 0 | 0 |
| Dropped iterations | 0 | 34 |
| App RSS end / peak | 1,011 / 1,037 MiB | 1,013 / 1,032 MiB |
| Queue peak | 70 | 72 |
| Flushes / mean latency | 69,219 / 2.89 ms | 75,284 / 2.80 ms |
| Snapshots / writer pause | 2 / 111 ms | 2 / 104 ms and 109 ms |
| Late events | — | 6 |
| App or db restarted / OOM-killed | none reported | — |

The phase 5 run's 34 dropped iterations would fail the **current** zero-dropped-iterations threshold; its historical report predates that interpretation. These reports have not been independently reproduced.

### Historical phase 4 recovery and seed measurements

On the same reported machine and PostgreSQL limits, with 1 million players, 10 million events, 90 days and seed 42: generation plus COPY took 40.5 s, VACUUM 6.5 s, and seed plus full replay 48 s + 8 s. Full replay took 7.1 s; snapshot size was 95 MB, writer pause 89 ms and total snapshot time 115 ms; snapshot recovery with no tail took 0.36 s. RSS after full replay was reported as 1,334 MB before and 663 MB after trim and memory release; snapshot recovery RSS was 557 MB. A historical server-clock verification reported 28/28 cases passing after full replay and snapshot recovery. These measurements do not verify the current SQLite workflow.
