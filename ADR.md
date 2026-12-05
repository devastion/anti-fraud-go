# Architecture decision records

These records consolidate decisions and assumptions from the earlier specification and implementation notes. They describe the current implementation unless explicitly marked historical. Dates and formal approval status were not recorded; the numbers below are identifiers, not a chronology of approvals.

## ADR 1: Single in-memory decision projection

**Decision.** Keep rule state in one process, with sharded interned entity tables and one mutating writer. Evaluate decisions against memory without database I/O; do not persist decision responses.

**Reason and consequences.** This avoids a storage round trip on the decision path and keeps the projection focused on the five rules. It limits capacity to one process and available RAM. A new rule needing discarded history requires a projection change and replay. Partitioning player and device state behind a log was considered as a future scale-out direction, not implemented.

## ADR 2: SQLite as durable log and deduplication authority

**Decision.** Use file-backed SQLite, WAL and FULL synchronous writes, with a single group-commit writer. Deduplicate both event IDs and multiple voids of the same bet in the database; commit and apply before acknowledging. Do not migrate historical PostgreSQL events or reuse its snapshots.

**Consequences.** A retry after an uncertain response is safe with respect to duplicate insertion. A failed post-commit void lookup leaves committed rows for catch-up rather than applying a different projection. Catch-up follows the current watermark; the earlier implementation notes identify a potential gap if a failed operation commits only after catch-up has already passed it. This scenario has not been independently verified here. Keep the SQLite database and its WAL/shared-memory files on persistent storage.

## ADR 3: Deterministic replay and disposable snapshots

**Decision.** Stream the log in sequence order to rebuild the projection; use a versioned binary snapshot only as an optimization. Validate its checksum and watermark identity against the log, falling back to full replay when it is invalid or incompatible. Pause the writer during encoding, not during the subsequent sync and rename.

**Consequences.** Snapshot encoding can delay ingestion while decisions continue reading. Prune relative to the maximum applied occurrence time minus five minutes, not receive time, to avoid a wall-clock-dependent replay; inactive state may retain stale entries. Snapshot version 4 includes the watermark occurrence time, the player associated with a pending void, and the second-highest max timestamp. Changes to persisted layout require coordinated encoder/decoder and version changes, with round-trip and replay coverage. A log epoch would be a stronger identity than the present watermark comparison but is not implemented.

## ADR 4: Strict input, integer money, explicit clock

**Decision.** Reject an entire invalid event batch. Require offset-bearing RFC 3339 event timestamps, IDs of at most 64 Unicode code points without control characters, and positive decimal-string amounts with at most 12 integer digits and two fractional digits. If either amount or currency is present, require both. Store and compare money in integer 10⁻⁴ units, converting USD and GBP at fixed integer rates.

**Assumptions.** Decisions use the server clock unless test mode explicitly allows an override. Up to five minutes of future skew is accepted; older-than-five-minute events are applied best-effort and counted as late. `voidedEventId` names the bet. Windows are inclusive and also have an upper bound at now. Decisions are not an audit log. Strict validation avoids ambiguous inputs at the cost of rejecting otherwise parseable variants.

## ADR 5: Rule and out-of-order semantics

**Decision.** R1 uses the player and, independently, the device supplied in the decision; R4 also uses that device. R2 requires an approved deposit, counts bets rather than wins, and excludes voids. R3's three components need not arrive in order; a device's earliest seen event determines whether it was new on login. R5 treats an unknown player or unapproved method as new. Return every fired reason with the strictest outcome.

**Consequences.** A void arriving before a bet is pending for its player; known cross-player references do not alter the other player's bet. Older bets can require a database lookup on ingestion or replay, never on a decision. A 64-bit bet hash admits collisions. Saturating turnover prevents overflow but sacrifices exactness after saturation. Retaining only two maximum timestamps helps prevent one future event masking a valid earlier timestamp, but not every possible future-event sequence.

## ADR 6: Performance targets and historical evidence

**Decision.** Treat end-to-end throughput, error rate, visibility, HTTP latency, RSS and recovery as measured properties, not implications of the architecture. Keep a reproducible record of workload, hardware, software, limits and run duration when evaluating them; compare microbenchmarks on the same machine with repeated samples.

**Historical record, not SQLite validation.** The previous PostgreSQL implementation log reports a 10-minute run on an Apple M5 with 1 million players and 10 million preloaded events: 2,987 unique events/s, 500 decisions/s, decision p95/p99 1.02/2.00 ms, zero reported failed requests and zero reported lost events, with 34 dropped iterations and sampled app RSS peak 1,032 MiB. It also reports a 7.1 s full replay and a roughly 105 ms snapshot writer pause. The prior README describes a different PostgreSQL run. These figures are retained as historical claims, not independently reproduced and not evidence for the SQLite implementation. Full-scale SQLite seed, replay, memory and load measurements remain open.

A previous host microbenchmark record reports median decision evaluation 23.3 ns/op and apply 171.5 ns/event over ten runs after an architecture refactor; the earlier baseline was a single run, so the difference was not attributed to the refactor. These are historical measurements, not current guarantees.

## ADR 7: Local DBHub reads the Compose SQLite volume

**Decision.** Pi-Bolt launches DBHub as a one-off Compose service over stdio. DBHub has no network access and mounts the SQLite volume read-only, including WAL sidecar files. It does not need a host DSN.

**Consequences.** DBHub can start before the app, but SQLite is opened on the first tool call. Use `make up` (or `make seed` for a fresh seeded database) before querying so the database and its WAL sidecars are available.
