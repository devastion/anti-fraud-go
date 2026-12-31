# Benchmarks and load tests

Historical measurements are reports, not fresh measurements of the current SQLite implementation. Full-scale SQLite seed, load and container workflows remain unverified; PostgreSQL results do not establish SQLite performance.

## Publish the documentation and viewer on GitHub Pages

In the GitHub repository, select **Settings → Pages → Build and deployment → Source → GitHub Actions**. Then run **Deploy docs and benchmarks to GitHub Pages** from the **Actions** tab on `main`, or push a change to the guides, `docs/`, or `benchmarks/` on `main`. The workflow builds the Rspress site in `docs/`, with the documentation at the site root and the viewer at `benchmarks/` relative to that root. The default URLs are `https://devastion.github.io/anti-fraud-go/` and `https://devastion.github.io/anti-fraud-go/benchmarks/`.

The workflow tests the viewer, stages the repository guides and viewer assets into `docs/content/`, and builds the static site. Pull requests run the same build without deploying. To preview the site locally, install Node.js 22.12 or newer and pnpm, then run `make docs`; restart it after editing a root guide. `make docs-build` creates the production build in `docs/doc_build/`. The workflow does not run benchmarks, deploy the API, or publish files you import through the viewer. The published `benchmarks/runs/index.js` embeds full Markdown reports, including raw output and machine metadata. Review it before publishing. To publish new runs, commit the reports and updated index to `main`. For manual archive changes, regenerate the index as described below.

## Local results viewer

Open `benchmarks/index.html` directly in a browser. It automatically displays the indexed microbenchmark runs from `benchmarks/runs/`. Select additional Markdown histories and/or saved load-test `results.txt` files to import them; a new selection replaces previous imports but not the archive. Files are read locally; no server or network connection is needed. The viewer shows parsed metrics and raw output, marking incomplete runs where possible. Microbenchmark and load-test measurements describe different workloads and are not directly comparable.

`make load` writes its result to `load/results/results.txt`; later runs overwrite it. A run that fails before writing results may leave an older file in place, so check the run ID before saving a copy. Save copies under distinct names before another run to browse multiple load-test results together. The viewer does not read `summary.json` or create a load-test archive.

Run the viewer's dependency-free tests with `node --test benchmarks/viewer.test.js`.

For an offline browser smoke check, first pull the pinned image while online with `docker compose --profile browser pull offline-browser`. Then run:

```sh
docker compose --profile browser run --rm offline-browser
```

The non-root Firefox container has no network and mounts only the viewer files and a test fixture read-only. It checks the archive and a real fixture import, not visual layout or every browser. Firefox may report that its user-namespace sandbox is unavailable under the Docker host's default seccomp profile; the check does not change the sandbox or container security settings. Firefox's noisy startup diagnostics are hidden on success and printed on failure (up to the last 64 KiB); a `PASS` line means the check succeeded. It has been run on ARM64, not verified on x86_64. The browser binary path is tied to the pinned image version. To verify the failure path, run `docker compose --profile browser run --rm -e OFFLINE_BROWSER_EXECUTABLE=/missing/firefox offline-browser`; it must report `ENOENT` and exit nonzero.

Compose orphan warnings refer to older one-off containers, not the current check. Inspect them with `docker compose --profile browser ps -a` before removing any; `--rm` removes only the container created by that invocation. Do not use `--remove-orphans` indiscriminately: this project may have other one-off services in use.

## Go microbenchmarks

```sh
make bench
go test -run '^$' -bench . -benchmem -count=10 ./internal/... | tee new.txt
benchstat old.txt new.txt
```

`make bench` runs the `internal/` benchmarks in one Compose container with a 2-CPU quota and `GOMAXPROCS=2`. The quota is a cap, not a reservation: sibling workloads and concurrent benchmarks can affect timings.

Each saved run includes a `Machine-v1` snapshot collected by the benchmark runner before `go test`. Runtime observations are the runner's Go version, OS, architecture, logical CPU count and, when available, CPU model from `/proc/cpuinfo`. The cgroup v2 `cpu.max` and `memory.max` values are observations of the runner's cgroup, not verified effective caps: ancestors can impose tighter limits. Missing or invalid observations appear as unknown. Inherited `GOMAXPROCS`, `GOMEMLIMIT` and `GOGC` are recorded environment values, not independently measured effective settings; Compose sets `GOMAXPROCS=2` and defaults the other two to `1100MiB` and `200`.

Optionally provide host information as environment variables to Compose or a direct `go run ./cmd/bench` invocation. For example, using nonsecret illustrative values:

```sh
BENCH_HOST_CPU_MODEL='Example CPU' BENCH_HOST_LOGICAL_CPUS=8 BENCH_HOST_RAM_MIB=16384 BENCH_HOST_OS='Example OS' BENCH_HOST_ARCH=arm64 make bench
```

These five `BENCH_HOST_*` fields are operator-reported, not detected or verified; omit any that are unknown. Empty, invalid or out-of-range values are unknown. Use positive decimal integers for logical CPUs and RAM in MiB. On a direct runner the runtime describes that execution environment; in Docker it describes the container, and with a remote daemon or VM it need not describe the operator's physical host. Report the intended host explicitly and compare environments carefully. Direct `go test` does not use this metadata collector.

Reports and the generated index contain supplied host values, so use no secrets or identifying information you do not intend to share. The metadata collector does not collect a hostname. The viewer separates runtime, operator-reported, inherited-setting and cgroup information; older archives and paired reports remain supported, with unknown fields or Go transcript information where available.

Use a user-owned, writable checkout for capture and archive files. Docker's container-to-host UID mapping can differ by daemon configuration, including rootless or user-namespace setups, so matching numeric IDs alone may not grant write access. If needed, supply mapped IDs with `make bench BENCH_UID=<uid> BENCH_GID=<gid>`. Resolve access within the checkout and Docker environment; this workflow does not require changing system configuration.

The archive contains one dated Markdown result per run under `benchmarks/runs/` and a generated `benchmarks/runs/index.js` for the offline viewer. Filenames use `YYYY-MM-DDTHHMMSSZ-NNN.md`; the suffix distinguishes publications in the same second. Share a report with the regenerated index. Existing paired reports remain historical records, and the viewer also supports manual Markdown and load-result imports. Direct `go test` commands run on the host without the container limits and do not record runs; neither does `make load`. Container and historical host results are not directly comparable.

For a before/after comparison, collect 10 runs from each revision on the same machine and compare the raw output files with `benchstat`, which must be available separately. The Markdown history is not raw `benchstat` input. A single run varies; the comparison commands and tool availability have not been tested here.

A failed run or a capture, display or archive error needs inspection; an interrupted run is not guaranteed to publish a report or leave no container behind. Inspect Docker and any retained files as appropriate. Recover retained transcripts manually; an unsaved raw transcript does not contain the in-memory metadata snapshot, and `--reindex` does not publish it. Old `.benchmark-session-*` directories are left untouched and are not directly publishable via the new CLI; preserve or inspect their contents manually.

When a report was saved but the index update failed, repair the saved archive index from the project root with `go run ./cmd/bench --reindex` rather than rerunning the benchmark. Run the same command after manually editing, adding, removing or merging archive files; share the resulting index with the Markdown files. Only eligible saved archive records are indexed. The index may be stale after an interrupted write. Archive writes use `benchmarks/.runs.lock/`; if a lock is left behind, first confirm that no archive writer or reindex process is running before removing it. File publication does not promise power-loss durability.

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
