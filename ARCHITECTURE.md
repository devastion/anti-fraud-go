# Architecture

## Scope and constraints

This service answers payment-risk decisions from player activity. One stateful Go process owns an in-memory projection of a file-backed SQLite event log. SQLite is the durability and deduplication authority; decisions read memory and are not persisted. This is a scale-up design: memory and a single writer limit the instance. A possible scale-out design would partition player and device state behind a log, at the cost of cross-partition reads; it is not implemented.

The original performance targets were 3,000 events/s and 500 decisions/s concurrently, decision p95 ≤ 30 ms and p99 ≤ 80 ms, fewer than 0.1% errors, and visibility within one second, with 1 million players and 10 million preloaded events. These are targets, not verified SQLite results. Previous PostgreSQL measurements do not establish SQLite performance; see [ADR.md](ADR.md).

## Data flow

Event ingestion:

```mermaid
flowchart TD
    request[POST /events] --> valid{Every event valid?}
    valid -->|No| rejected[400: reject the whole request]
    valid -->|Yes| room{Room in the queue?}
    room -->|No| overload[503: overloaded]
    room -->|Yes| writer[Single writer collects a flush]
    writer --> commit[(SQLite: insert and commit, skip duplicates)]
    commit --> apply[Apply inserted rows in memory]
    apply --> acknowledge[Acknowledge the request]
```

1. `POST /events` accepts one object or an array of 1–500 events. The entire request is validated before enqueueing; one invalid event rejects it. Bodies are limited to 1 MiB. Required fields depend on event type. Timestamps require an RFC 3339 offset or `Z`, and no more than five minutes of future skew is accepted.
2. A bounded queue admits up to 50,000 unacknowledged events. One writer collects whole requests until 2,000 events or 5 ms after the first request; a flush can exceed 2,000 because requests are not split. Overload returns 503.
3. The writer inserts in input order in a SQLite transaction. Unique event IDs and a partial unique index on the referenced bet for voids make conflicts duplicates. The first stored event ID wins even if a later payload differs. Only inserted rows are applied, in sequence order, after commit; the request is acknowledged after application. Client cancellation does not cancel already queued work.
4. `POST /decisions` validates its request, acquires player and optional device views under read locks, and evaluates rules using the request clock. It does not query SQLite. The HTTP decoding and response path can allocate; the pure rule evaluator is separate.

An insert failure triggers catch-up before a subsequent flush or snapshot. If resolving a void fails after commit, the writer retries lookup, fails the request if necessary, and catches up before applying newer work. A lost response does not imply the event was not committed; retries are deduplicated.

Decision evaluation:

```mermaid
flowchart TD
    request[POST /decisions] --> valid{Valid request?}
    valid -->|No| rejected[400]
    valid -->|Yes| views[Read player and optional device state from memory]
    views --> rules[Evaluate the rules for this action]
    rules --> hold{Any HOLD rule fired?}
    hold -->|Yes| holdResult[HOLD]
    hold -->|No| review{Any REVIEW rule fired?}
    review -->|Yes| reviewResult[REVIEW]
    review -->|No| allowResult[ALLOW]
```

## Rule projection

IDs are interned separately for players, devices and payment methods into sharded tables. Player and device state is protected by 256 shard read-write locks; the single writer mutates it. Only methods from approved or declined deposits are interned. State retains the fields needed by the rules, including recent bets and declines, device associations, approved payment methods and timestamps. Money is parsed as integer 10⁻⁴ currency units and converted to EUR using integer rates USD × 92/100 and GBP × 117/100.

Windows include both endpoints and exclude future events until their time arrives. Events over five minutes late are accepted and applied best-effort. Pruning uses the maximum applied event time minus five minutes rather than wall time, so replay uses the same pruning clock; idle entities can retain stale entries. Max-of timestamps retain the two highest distinct values, which can still hide an earlier in-window value after two later future-dated values.

| Rule | Action and result | Condition |
|---|---|---|
| R1_CARD_TESTING | Deposit attempt: REVIEW | At least five declines with three distinct methods in 10 minutes, independently for the player or the request's device. |
| R2_CASHOUT_WITHOUT_PLAY | Withdrawal: HOLD | A deposit was approved and non-voided bet turnover since the latest approved deposit is less than that deposit. Wins do not count. |
| R3_ACCOUNT_TAKEOVER | Withdrawal: HOLD | Password reset, payout method addition and a device first seen on a login all occur within 60 minutes, in any order. |
| R4_LINKED_ACCOUNTS | Withdrawal or bonus claim: REVIEW | The request's device has been seen on events for at least three distinct players in 30 days. |
| R5_NEW_PAYOUT_METHOD | Withdrawal: REVIEW | The method was never used in an approved deposit by the player, including an unknown player. |

All fired rules are returned in rule order; HOLD outranks REVIEW, which outranks ALLOW. R1 emits one reason even when both paths fire. Missing device IDs skip device-dependent checks. A device is seen on any event carrying its ID; the requesting player counts for R4 only if an event associated them with that device.

Voids refer to `voidedEventId`. The projection resolves bets from the current batch, memory or the log; a void preceding its bet is pending for the voiding player. A void of another player's known bet does not change that player's state. Recent bet IDs are represented by 64-bit hashes, so collisions are an accepted risk; turnover addition saturates at the integer maximum and is no longer exact after saturation.

## Recovery and operations

Startup recovery:

```mermaid
flowchart TD
    start[Open the SQLite log] --> snapshot{Snapshot valid and matches the log?}
    snapshot -->|Yes| tail[Load it and replay events after its watermark]
    snapshot -->|No| full[Replay the full log]
    tail --> success{Recovery succeeded?}
    full --> success
    success -->|Yes| ready[Ready: APIs accept requests]
    success -->|No| failed[Exit with an error]
```

At startup the server opens the SQLite log in WAL mode with FULL synchronous writes and a bounded busy timeout. It attempts to load a versioned, checksummed binary snapshot and verifies its watermark against the log's sequence, event ID and occurrence time. Invalid, stale or incompatible snapshots are ignored; replay streams the log after the watermark in sequence order. Recovery failure prevents readiness. Liveness remains available during recovery; readiness and the event and decision APIs return 503 until recovery completes.

Snapshots default to every five minutes and at graceful shutdown. Encoding pauses the writer between flushes for a consistent cut, so ingest acknowledgements wait; shard read locks allow decision readers to continue. The temporary file is synced and renamed. SQLite remains the source of truth. Persist the database, WAL and shared-memory files together, as well as the snapshot if faster recovery is desired.

The server requires `SQLITE_PATH`; `ADDR` defaults to `:8080`. `SNAPSHOT_PATH` defaults to `/data/sqlite-snapshot.bin` and an explicitly empty value disables snapshots; `SNAPSHOT_INTERVAL` defaults to `5m`. `TEST_MODE=true` permits `X-Test-Now` to override the clock for events and decisions; otherwise it is ignored. `PPROF=1` enables profiling endpoints. Health endpoints and Prometheus text metrics are exposed alongside the API. Compose sets a 2 CPU / 2 GiB app limit, `GOMEMLIMIT=1100MiB` and `GOGC=200` by default.

`cmd/generate` creates a fresh log and manifest without replacing existing outputs; `cmd/verify` checks manifest decisions. The generator and load tools support validation of the targets, but a full-scale SQLite seed, load and container workflow has not been verified here.
