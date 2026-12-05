# WrongEndpoint developer tasks. Run `make help`.
SHELL := /bin/bash
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/apet97/wrongendpoint/internal/config.Version=$(VERSION)

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: setup
setup: ## Install JavaScript dependencies and the Playwright browser
	pnpm install --frozen-lockfile
	pnpm --filter @wrongendpoint/e2e exec playwright install chromium

.PHONY: db
db: ## Start the development PostgreSQL (127.0.0.1:55440)
	docker compose -f deploy/compose.dev.yml up -d
	@until docker exec wrongendpoint-dev-pg pg_isready -U wrongendpoint >/dev/null 2>&1; do sleep 0.5; done

.PHONY: web
web: ## Build the web application into internal/web/dist
	pnpm --filter @wrongendpoint/web build

.PHONY: build
build: web ## Build both binaries (with the embedded web application) into bin/
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/wrongendpoint-server ./cmd/wrongendpoint-server
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/wrongendpoint ./cmd/wrongendpoint

.PHONY: dev
dev: db build ## Run the server from source with the development configuration (http://localhost:8480)
	set -a; . ./.env.dev; set +a; ./bin/wrongendpoint-server serve

.PHONY: dev-web
dev-web: ## Run the Vite dev server with hot reload (proxies the API to :8480)
	pnpm --filter @wrongendpoint/web dev

.PHONY: openapi
openapi: ## Regenerate api/openapi.yaml and the SDK types from the server code
	go run ./cmd/wrongendpoint-server openapi > api/openapi.yaml
	go run ./cmd/wrongendpoint-server openapi -llms > api/llms.txt
	pnpm --filter @wrongendpoint/sdk generate

.PHONY: notices check-notices
notices: ## Generate third-party licenses and notices for the distributed programs
	python3 scripts/third-party-notices.py

check-notices: ## Check that the distributed notices match the dependencies
	python3 scripts/third-party-notices.py --check

.PHONY: lint
lint: ## Static checks: gofmt, go vet, TypeScript
	@test -z "$$(gofmt -l cmd internal pkg bench)" || (echo "gofmt needed:"; gofmt -l cmd internal pkg bench; exit 1)
	go vet ./...
	pnpm -r typecheck

.PHONY: test
test: ## Unit and integration tests (needs the development PostgreSQL)
	go test ./... -count=1

.PHONY: test-race
test-race: ## Go tests with the race detector
	go test ./... -count=1 -race

.PHONY: test-short
test-short: ## Go tests without the tests that build binaries or run the SDK suite
	go test ./... -count=1 -short

.PHONY: test-js
test-js: ## SDK unit tests and web unit tests
	pnpm --filter @wrongendpoint/sdk test
	pnpm --filter @wrongendpoint/web test

.PHONY: e2e
e2e: build ## Playwright end-to-end and accessibility tests against a fresh server
	pnpm --filter @wrongendpoint/e2e test

.PHONY: e2e-all
e2e-all: build ## The end-to-end tests in Chromium, Firefox and WebKit (needs `playwright install firefox webkit`)
	WE_BROWSER=chromium pnpm --filter @wrongendpoint/e2e test
	WE_BROWSER=firefox pnpm --filter @wrongendpoint/e2e test
	WE_BROWSER=webkit pnpm --filter @wrongendpoint/e2e test

.PHONY: fuzz
fuzz: ## Run each fuzz target for 20 seconds
	go test ./internal/signature/ -run '^$$' -fuzz FuzzVerifyNeverPanics -fuzztime 20s
	go test ./internal/rules/ -run '^$$' -fuzz FuzzParsePath -fuzztime 20s
	go test ./internal/redact/ -run '^$$' -fuzz FuzzBody -fuzztime 20s

.PHONY: bench
bench: build ## Run the load and resource benchmark (see bench/README.md)
	go run ./bench/cmd/loadtest -out bench/results $(BENCH_ARGS)

.PHONY: chaos
chaos: build ## Failure test: kill and freeze processes and PostgreSQL under load, then check invariants
	go run ./bench/cmd/chaos -out bench/results
	python3 bench/check-chaos-coverage.py bench/results/chaos-latest.json
	python3 bench/claim-work.py

.PHONY: tla
tla: ## Model-check the delivery state machine with TLC (needs Java; downloads tla2tools.jar)
	./spec/tla/check.sh

.PHONY: docker
docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) -t wrongendpoint:$(VERSION) -t wrongendpoint:local .

.PHONY: verify
verify: lint test-race test-js e2e ## Everything CI runs

.PHONY: release
release: ## Cross-compile release archives into dist/
	./scripts/release.sh $(VERSION)
