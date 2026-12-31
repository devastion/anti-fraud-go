# AGENTS.md

Read `ARCHITECTURE.md` and `ADR.md` for the system design and recorded assumptions. Record new architectural decisions and assumptions in `ADR.md`.

## Commands

- Build and run: `make build`, `make up`, `make down`. Never run `docker compose down -v`; it deletes persistent volumes.
- Tests: `make test` and `go vet ./...`. See `TESTING.md`.
- Documentation site: `make docs`, `make docs-build`. Edit the root guides, not their generated copies in `docs/content/`.
- Format: `gofmt -w cmd internal`. Do not run it on `.agents/`.
- Benchmarks and load tests: see `BENCHMARK.md`.
- When changing snapshot state, update the version and encoder/decoder together and test snapshot round trips and replay.
