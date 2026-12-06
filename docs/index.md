---
title: Overview
---

# Anti-fraud API documentation

The service ingests player activity and evaluates payment-risk decisions. SQLite is the durable event log; the Go service checks rules against an in-memory projection. The docs and benchmark viewer are static: this site does not run the API or execute benchmarks.

## Start locally

With Docker Compose installed, run these commands from the repository root:

```sh
make up
curl --fail http://localhost:8080/health/ready
```

Once the API is ready, try the [event and decision examples](api.html). Run `make down` to stop the services while retaining their data. If you want a seeded dataset instead, follow the [seeded verification procedure](TESTING.html) before starting with an empty database.

## Explore the project

- [API reference](api.html) — request fields, responses, health checks and example calls.
- [Architecture and operations](ARCHITECTURE.html) — ingestion, rule evaluation, SQLite, configuration and recovery.
- [Architecture decisions](ADR.html) — design trade-offs, assumptions and known limitations.
- [Testing and verification](TESTING.html) — automated checks and seeded scenarios.
- [Benchmark and load-test guide](BENCHMARK.html) — reproducible commands, measurement limits and historical results.
- [Interactive benchmark results](benchmarks/) — browse the archived Go microbenchmarks or open your own saved results in the browser without uploading them.

The archived microbenchmarks measure in-process work, not end-to-end latency. The historical PostgreSQL load results do not establish SQLite performance.
