# Anti Fraud API

A Go service that ingests player events and evaluates payment-risk decisions. SQLite stores the durable event log; decisions read an in-memory projection.

## Quickstart

With Docker Compose available, start the app with an empty database:

```sh
make up
curl http://localhost:8080/health/ready
```

The API listens on `http://localhost:8080`. To seed a fresh SQLite volume with the default dataset instead, run `make seed` **before** `make up`. The generator refuses to replace an existing database or manifest. Do not delete existing data to force a seed.

Stop the Compose services with `make down`. Do not use `docker compose down -v`: it removes persistent volumes.

## API

- `POST /events` accepts a single event or a batch of up to 500 events.
- `POST /decisions` returns `ALLOW`, `REVIEW` or `HOLD` with rule reasons.
- `GET /health/live` and `GET /health/ready` expose health checks.
- `GET /metrics` exposes runtime and service metrics.

## Documentation

The [GitHub Pages site](https://devastion.github.io/anti-fraud-go/) includes the API reference, project guides, and [interactive benchmark results](https://devastion.github.io/anti-fraud-go/benchmarks/) once Pages is enabled. See the [publishing instructions](BENCHMARK.md#publish-the-documentation-and-viewer-on-github-pages).

- [Architecture](ARCHITECTURE.md): data flow, rules and recovery.
- [Architecture decisions](ADR.md): assumptions and trade-offs.
- [Testing](TESTING.md): automated tests and seeded verification.
- [Benchmarks](BENCHMARK.md): measurement instructions and historical results.

Run `make help` for available targets. Full-scale SQLite performance has not been verified; historical PostgreSQL results are not SQLite results.
