# Testing

Go 1.25 or newer is required by `go.mod`.

## Automated tests

```sh
make test
go test -race ./...
```

These are equivalent: `make test` runs the race-enabled Go suite. Tests include rule and validation cases, money arithmetic, writer and SQLite storage tests, and integration tests for duplicates, late events, voids, replay and restart. Integration tests use isolated file-backed SQLite databases; most use an in-process HTTP server, while restart tests start a separate server process. The suite does not require the historical PostgreSQL test container. Race-detector support depends on the platform and Go toolchain.

## Seeded scenario verification

With Docker Compose available, on a **fresh** SQLite volume and before starting the app:

```sh
make seed
make verify
```

`make seed` builds the image, refuses to proceed if the app is running, runs the generator, starts the app and prints recovery metrics. The generator refuses to replace an existing database or manifest; preserve existing data rather than deleting it to make seeding succeed. Defaults are 1,000,000 players, 10,000,000 events, 90 days and seed 42; Compose exposes `PLAYERS`, `EVENTS`, `DAYS` and `SEED` overrides. Full-scale SQLite seed and container workflows have not been verified here.

`make verify` starts the app with `TEST_MODE=true`, runs the verifier against the generated manifest, then attempts to restart the app with `TEST_MODE=false`, including after a verifier failure. The verifier sends a pinned test time so short-window planted cases can be checked later. It exits nonzero on mismatches. Verification changes the app's test-mode configuration and restarts it; do not run it against an environment where that is unsafe.

For workload testing and historical results, see [BENCHMARK.md](BENCHMARK.md).
