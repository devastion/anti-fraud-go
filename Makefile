SHELL := /bin/bash
COMPOSE := docker compose
BENCH_UID ?= $(shell id -u)
BENCH_GID ?= $(shell id -g)

# testcontainers needs DOCKER_HOST when the socket is not at /var/run/docker.sock
# (OrbStack, Colima, Docker Desktop on some setups).
DOCKER_HOST ?= $(shell docker context inspect -f '{{.Endpoints.docker.Host}}' 2>/dev/null)
export DOCKER_HOST

.DEFAULT_GOAL := help
.PHONY: help up down build seed recovery verify test bench manifest load docs docs-build

help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

build: ## Build the app image
	$(COMPOSE) build app

up: build ## Build and start the app
	$(COMPOSE) up -d --wait app

down: ## Stop services without deleting volumes
	$(COMPOSE) down

# Seed only a fresh SQLite volume: the generator refuses an existing database.
# Run before make up; never remove existing data to make this succeed.
seed: build ## Seed a fresh SQLite volume and start the app
	@test -z "$$($(COMPOSE) ps -q --status running app)" || { echo "Stop the app before seeding a fresh SQLite volume" >&2; exit 1; }
	time $(COMPOSE) --profile generate run --rm generate
	time $(COMPOSE) up -d --wait app
	@$(MAKE) --no-print-directory recovery

# Print how the app recovered (from /metrics).
recovery: ## Show recovery and memory metrics
	@curl -fsS http://localhost:8080/metrics | grep -E '^(startup_|process_resident|go_memstats_heap)'

# Restarts the app with TEST_MODE=true so verify can pin the clock to the
# seed time (X-Test-Now): the planted R1/R3 cases then pass at any time.
# The app is restarted with TEST_MODE=false afterwards, even on failure.
verify: ## Verify the seeded scenarios
	TEST_MODE=true $(COMPOSE) up -d --wait app
	$(COMPOSE) --profile generate run --rm verify; status=$$?; \
		TEST_MODE=false $(COMPOSE) up -d --wait app && exit $$status

# Copy the manifest out of its volume, e.g. for running verify on the host.
manifest: ## Copy the generated manifest to the project root
	docker run --rm -v anti-fraud-go_sqlite_manifest:/m -v $(CURDIR):/host busybox cp /m/manifest.json /host/manifest.json

docs: ## Serve the documentation site locally
	cd docs && pnpm install --frozen-lockfile
	cd docs && pnpm dev

docs-build: ## Build the documentation site into docs/doc_build
	cd docs && pnpm install --frozen-lockfile
	cd docs && pnpm build

test: ## Run Go tests with the race detector
	go test -race ./...

bench: ## Run 2-CPU Go microbenchmarks in Docker
	BENCH_UID=$(BENCH_UID) BENCH_GID=$(BENCH_GID) $(COMPOSE) --profile bench run --rm -T bench

# k6 load test (DURATION=10m by default), lost-event check, results table.
load: ## Run the load test and lost-event check
	go run ./cmd/load
