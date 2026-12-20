.PHONY: help build build-ui dev dev-ui vet test test-web up down clean

VERSION ?= 0.1.0
RELEASE_NAME ?= Compute
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
BUILD_DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
PKG_VERSION = github.com/Rashid2G/compute/pkg/version
LDFLAGS = -ldflags "-X '$(PKG_VERSION).Version=$(VERSION)' -X '$(PKG_VERSION).ReleaseName=$(RELEASE_NAME)' -X '$(PKG_VERSION).GitCommit=$(GIT_COMMIT)' -X '$(PKG_VERSION).BuildDate=$(BUILD_DATE)'"

.DEFAULT_GOAL := help

help: ## Show available Make targets
	@echo "Compute v$(VERSION) — Build & Operations Targets"
	@echo ""
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z0-9_-]+:.*?## / {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build Go binaries into bin/
	@command -v go >/dev/null 2>&1 || { echo "Error: 'go' is not installed or not in PATH (Go 1.26+ required)" >&2; exit 127; }
	mkdir -p bin
	go build $(LDFLAGS) -o bin/compute ./cmd/compute
	go build $(LDFLAGS) -o bin/computed ./cmd/computed
	go build $(LDFLAGS) -o bin/compute-worker ./cmd/compute-worker
	go build $(LDFLAGS) -o bin/compute-bench ./cmd/compute-bench
	CGO_ENABLED=0 go build $(LDFLAGS) -o bin/compute-agent ./cmd/compute-agent

build-ui: ## Build the React/Vite Web UI into internal/gui/assets
	cd web && (bun run build || npm run build)

dev: build ## Build binaries, configure host networking, and start computed locally
	./scripts/setup-host.sh
	COMPUTE_ADMIN_PASSWORD=$${COMPUTE_ADMIN_PASSWORD:-admin} ./bin/computed -listen 127.0.0.1:18080

dev-ui: ## Run the Vite Web UI development server
	cd web && (bun run dev || npm run dev)

vet: ## Run go vet across all packages
	go vet ./cmd/... ./internal/... ./pkg/...

test: ## Run Go unit and integration tests
	go test -count=1 ./cmd/... ./internal/... ./pkg/...

test-web: ## Typecheck and run Web UI test suite
	cd web && npm run typecheck && npm test

up: ## Start Compute stack via Docker Compose
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	data_dir="$${COMPUTE_HOST_DATA_DIR:-./data}"; \
	mkdir -p "$$data_dir/data" "$$data_dir/images/ssh" "$$data_dir/vms" "$$data_dir/containers/storage"
	docker compose up -d

down: ## Stop Compute Docker Compose stack
	docker compose --profile gui --profile worker down

clean: ## Remove build artifacts and temporary outputs
	rm -rf bin/ dist/ coverage.out benchmark-results.json
