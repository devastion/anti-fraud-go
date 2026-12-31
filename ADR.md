# Architecture decision records

These records consolidate decisions and assumptions from the earlier specification and implementation notes. They describe the current implementation unless explicitly marked historical. Dates and formal approval status were not recorded; the numbers below are identifiers, not a chronology of approvals.

## ADR 1: Single in-memory decision projection

**Decision.** Keep rule state in one process, with sharded interned entity tables and one mutating writer. Evaluate decisions against memory without database I/O; do not persist decision responses.

**Reason and consequences.** This avoids a storage round trip on the decision path and keeps the projection focused on the five rules. It limits capacity to one process and available RAM. A new rule needing discarded history requires a projection change and replay. Partitioning player and device state behind a log was considered as a future scale-out direction, not implemented.

## ADR 2: SQLite as durable log and deduplication authority

**Decision.** Use file-backed SQLite, WAL and FULL synchronous writes, with a single group-commit writer. Deduplicate event IDs and multiple voids of the same bet by the same player in the database; commit and apply before acknowledging. Do not migrate historical PostgreSQL events or reuse its snapshots.

**Consequences.** A retry after an uncertain response is safe with respect to duplicate insertion. A failed post-commit void lookup leaves committed rows for catch-up rather than applying a different projection. Catch-up follows the current watermark; the earlier implementation notes identify a potential gap if a failed operation commits only after catch-up has already passed it. This scenario has not been independently verified here. Keep the SQLite database and its WAL/shared-memory files on persistent storage.

## ADR 3: Deterministic replay and disposable snapshots

**Decision.** Stream the log in sequence order to rebuild the projection; use a versioned binary snapshot only as an optimization. Validate its checksum and watermark identity against the log, falling back to full replay when it is invalid or incompatible. Pause the writer during encoding, not during the subsequent sync and rename.

**Consequences.** Snapshot encoding can delay ingestion while decisions continue reading. Prune relative to the maximum applied occurrence time minus five minutes, not receive time, to avoid a wall-clock-dependent replay; inactive state may retain stale entries. Snapshot version 6 includes the watermark occurrence time, pending void candidates by player, the second-highest max timestamp, and approval times by payment method. Changes to persisted layout require coordinated encoder/decoder and version changes, with round-trip and replay coverage. A log epoch would be a stronger identity than the present watermark comparison but is not implemented.

## ADR 4: Strict input, integer money, explicit clock

**Decision.** Reject an entire invalid event batch. Require offset-bearing RFC 3339 event timestamps, IDs of at most 64 Unicode code points without control characters, and positive decimal-string amounts with at most 12 integer digits and two fractional digits. If either amount or currency is present, require both. Store and compare money in integer 10⁻⁴ units, converting USD and GBP at fixed integer rates.

**Assumptions.** Decisions use the server clock unless test mode explicitly allows an override. Up to five minutes of future skew is accepted; older-than-five-minute events are applied best-effort and counted as late. `voidedEventId` names the bet. Windows are inclusive and also have an upper bound at now. Decisions are not an audit log. Strict validation avoids ambiguous inputs at the cost of rejecting otherwise parseable variants.

## ADR 5: Rule and out-of-order semantics

**Decision.** R1 uses the player and, independently, the device supplied in the decision; R4 also uses that device. R2 requires an approved deposit, counts bets rather than wins, and excludes voids. R3's three components need not arrive in order; a device's earliest seen event determines whether it was new on login. R5 treats an unknown player or unapproved method as new. Return every fired reason with the strictest outcome.

**Consequences.** A void arriving before a bet is resolved for its player, including through the log after pending state expires; cross-player references do not alter the other player's bet. Older bets and backdated deposits can require database lookups during ingestion or replay, never on a decision. R2 retains exact wide turnover internally. Retaining only two maximum timestamps helps prevent one future event masking a valid earlier timestamp for other rules, but not every possible future-event sequence.

## ADR 6: Performance targets and historical evidence

**Decision.** Treat end-to-end throughput, error rate, visibility, HTTP latency, RSS and recovery as measured properties, not implications of the architecture. Keep a reproducible record of workload, hardware, software, limits and run duration when evaluating them; compare microbenchmarks on the same machine with repeated samples.

**Historical record, not SQLite validation.** The previous PostgreSQL implementation log reports a 10-minute run on an Apple M5 with 1 million players and 10 million preloaded events: 2,987 unique events/s, 500 decisions/s, decision p95/p99 1.02/2.00 ms, zero reported failed requests and zero reported lost events, with 34 dropped iterations and sampled app RSS peak 1,032 MiB. It also reports a 7.1 s full replay and a roughly 105 ms snapshot writer pause. The prior README describes a different PostgreSQL run. These figures are retained as historical claims, not independently reproduced and not evidence for the SQLite implementation. Full-scale SQLite seed, replay, memory and load measurements remain open.

A previous host microbenchmark record reports median decision evaluation 23.3 ns/op and apply 171.5 ns/event over ten runs after an architecture refactor; the earlier baseline was a single run, so the difference was not attributed to the refactor. These are historical measurements, not current guarantees.

## ADR 7: Local DBHub reads the Compose SQLite volume

**Decision.** Pi-Bolt launches DBHub as a one-off Compose service over stdio. DBHub has no network access and mounts the SQLite volume read-only, including WAL sidecar files. It does not need a host DSN.

**Consequences.** DBHub can start before the app, but SQLite is opened on the first tool call. Use `make up` (or `make seed` for a fresh seeded database) before querying so the database and its WAL sidecars are available.

## ADR 8: Player-scoped voids and projection recovery

**Decision.** Deduplicate voids by player and referenced bet, rather than by bet alone, so another player's void cannot prevent the owner's void. Pending voids retain candidates for each player until the bet arrives or the existing retention limit expires. The SQLite index is replaced transactionally without rewriting event rows. Snapshot version 6 records pending candidates and the earliest approval time per payment method; older snapshots are discarded and the event log is replayed.

**Recovery.** Decisions wait for a normal commit and application to finish. If an insert has an uncertain outcome or post-commit application fails, readiness and the event and decision APIs fail closed while the writer retries catch-up independently of new traffic. Liveness remains available.

**Rollout and limitations.** Previously rejected voids are absent from the log and must be resubmitted. Once different players have stored voids for the same bet, the previous binary cannot recreate its global unique index; reverting the binary alone is not a supported rollback. Preserve the database and reconcile post-upgrade events before any separately approved restoration. R2 and R5 evaluate activity against decision time. R2 keeps a compacted turnover prefix and a timestamped tail; withdrawals before the inclusive projection frontier return 503 `AS_OF_UNAVAILABLE` instead of an inexact decision. A backdated deposit may require sequence-bounded reconstruction from SQLite, and repeated scans can delay decisions while the writer holds the projection gate. Full-scale replay, migration and workload performance remain unverified.

## ADR 9: Offline benchmark archive index and static hosting

**Decision.** Replace the paired benchmark workflow with one Compose container using a 2-CPU quota and `GOMAXPROCS=2`, archiving one dated Markdown result and generating a JavaScript index for the static viewer. The index embeds records for direct browser use without a server or directory access. Historical paired reports remain compatible; Markdown histories and load-test artifacts can still be imported manually.

**Consequences.** A quota is a cap, not a reservation; other workloads can affect timings. A disposable-copy smoke test verified the single-container workflow on Docker Desktop with two CPUs; interruption and rootless Docker remain unverified. Use a user-owned, writable checkout; Docker UID mapping, particularly with rootless or user-namespace configurations, can prevent container writes even when numeric IDs appear to match. No system configuration changes are required by this workflow.

**Machine metadata.** Each new saved run carries a `Machine-v1` snapshot taken before the benchmark: runner Go version, OS, architecture, logical CPUs and available `/proc/cpuinfo` CPU model; current cgroup v2 `cpu.max` and `memory.max`; and inherited `GOMAXPROCS`, `GOMEMLIMIT` and `GOGC` environment values. Cgroup observations are not verified effective caps because ancestors may impose tighter limits. Optional `BENCH_HOST_CPU_MODEL`, `BENCH_HOST_LOGICAL_CPUS`, `BENCH_HOST_RAM_MIB`, `BENCH_HOST_OS` and `BENCH_HOST_ARCH` are operator reports, not detected host facts; omitted or invalid values are unknown. A direct runner observes its own environment, while Docker, remote daemons and VMs can make that environment different from the physical host. Compose passes these host fields through and sets or defaults the Go settings. Existing archives and paired reports remain supported, including transcript-derived information when available.

The report and generated index include operator-supplied values; do not supply secrets or unwanted identifying information. The metadata collector does not collect a hostname. An unsaved raw transcript lacks the in-memory metadata snapshot, so manual recovery cannot recover that snapshot from the transcript.

A saved record and its index are separate writes, so interruption can leave the index stale. Rebuild the saved archive index with `go run ./cmd/bench --reindex` after an interrupted update or manual archive change; this does not recover an unsaved transcript. Recover retained transcripts manually. Old `.benchmark-session-*` directories remain untouched and cannot be directly published via the new CLI. Publication on signals and the absence of orphaned containers are not guaranteed; inspect Docker and retained files when needed. The index duplicates eligible archive records and grows with them; file publication does not promise power-loss durability.

**GitHub Pages.** Build `docs/` with Rspress in GitHub Actions. This adds a Node and pnpm toolchain to a Go repository; it is confined to `docs/`, and `go.mod` ignores `docs/node_modules`. In return the site gets search, navigation, dark mode, Mermaid diagrams and link checks that fail the build. Pull requests build the site without deploying it.

The root project guides remain the only source: `docs/scripts/stage.mjs` copies them, the static viewer assets and the committed archive index into gitignored paths under `docs/content/` before each build. Page URLs keep their `.html` suffix so existing links work. Rspress generates `sitemap.xml` and `llms.txt` itself; `rspress-plugin-mermaid` is the only plugin. The viewer stays a standalone page at `benchmarks/`, outside the Rspress router, so the site links to it by its full URL. Relative asset paths preserve the viewer's direct local use and work on a GitHub Pages project subpath. Deployment does not run benchmarks. Test tools, fixtures and standalone Markdown reports are not part of the site artifact. The index itself contains the full report text, so archived output must be suitable for the site's audience.

**Browser smoke-check diagnostics.** Firefox startup warnings do not indicate failure when the file-based smoke check passes. Keep the container's existing security and network settings; suppress Firefox stdout/stderr only on success and retain a bounded diagnostic tail for failures. Do not automatically delete orphaned one-off containers: other services may be running under the same Compose project.
