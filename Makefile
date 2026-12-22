.PHONY: help all build compute-agent web-deps build-ui dev-ui dev run test test-web test-coverage test-features vet docker-build docker-build-master docker-build-worker setup up down up-master down-master up-worker down-worker clean clean-hard clean-hard-all preflight host-prepare setup-host build-images validate-compose benchmark bench install systemd install-systemd uninstall-systemd release-tarballs

SUDO := $(if $(filter 0,$(shell id -u)),,sudo)
PREFIX ?= /usr/local
BINDIR ?= $(PREFIX)/bin
SHAREDIR ?= $(PREFIX)/share/compute
SYSCONFDIR ?= /etc/compute
DATADIR ?= /var/lib/compute
VERSION ?= 0.1.0
RELEASE_NAME ?= Compute
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
GIT_BRANCH ?= $(shell git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "unknown")
BUILD_DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
PKG_VERSION = github.com/Rashid2G/compute/pkg/version
LDFLAGS = -ldflags "-X '$(PKG_VERSION).Version=$(VERSION)' -X '$(PKG_VERSION).ReleaseName=$(RELEASE_NAME)' -X '$(PKG_VERSION).GitCommit=$(GIT_COMMIT)' -X '$(PKG_VERSION).GitBranch=$(GIT_BRANCH)' -X '$(PKG_VERSION).BuildDate=$(BUILD_DATE)'"
IMAGES_DIR ?= ./data/images

.DEFAULT_GOAL := help

help: ## Show available Make targets
	@echo "Compute v$(VERSION) — Build & Operations Targets"
	@echo ""
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z0-9_-]+:.*?## / {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

all: build ## Build Go binaries

build: ## Build compute, computed, compute-worker, compute-bench, and compute-agent binaries
	@command -v go >/dev/null 2>&1 || { echo "Error: 'go' is not installed or not in PATH (Go 1.26+ required)" >&2; exit 127; }
	mkdir -p bin
	go build $(LDFLAGS) -o bin/compute ./cmd/compute
	go build $(LDFLAGS) -o bin/computed ./cmd/computed
	go build $(LDFLAGS) -o bin/compute-worker ./cmd/compute-worker
	go build $(LDFLAGS) -o bin/compute-bench ./cmd/compute-bench
	CGO_ENABLED=0 go build $(LDFLAGS) -o bin/compute-agent ./cmd/compute-agent

compute-agent: ## Build compute-agent static binary
	@command -v go >/dev/null 2>&1 || { echo "Error: 'go' is not installed or not in PATH (Go 1.26+ required)" >&2; exit 127; }
	mkdir -p bin
	CGO_ENABLED=0 go build $(LDFLAGS) -o bin/compute-agent ./cmd/compute-agent

web-deps:
	@cd web && if [ ! -d node_modules ]; then \
		if command -v bun >/dev/null 2>&1; then bun install --frozen-lockfile; else npm ci; fi; \
	fi

build-ui: web-deps ## Build the React/Vite Web UI into internal/gui/assets
	@cd web && if command -v bun >/dev/null 2>&1; then bun run build; else npm run build; fi

dev-ui: web-deps ## Run the Vite Web UI development server
	@cd web && if command -v bun >/dev/null 2>&1; then bun run dev; else npm run dev; fi

dev: build setup-host ## Build binaries, configure host networking, and start computed locally
	COMPUTE_ADMIN_PASSWORD=$${COMPUTE_ADMIN_PASSWORD:-admin} ./bin/computed -listen 127.0.0.1:18080

run: dev ## Alias for dev

test: ## Run Go unit and integration tests
	go test -count=1 ./cmd/... ./internal/... ./pkg/...

test-web: web-deps ## Typecheck and run Web UI test suite
	cd web && npm run typecheck && npm test

test-coverage: ## Run Go tests with coverage report
	go test -coverprofile=coverage.out ./cmd/... ./internal/... ./pkg/...
	go tool cover -func=coverage.out

test-features: build ## Run end-to-end Firecracker feature test suite (requires KVM + running daemon)
	./scripts/test-all-features.sh ./bin/compute 127.0.0.1:18080

vet: ## Run go vet across all packages
	go vet ./...

docker-build: ## Build Docker Compose images for daemon and worker
	docker compose build

docker-build-master: ## Build the unprivileged master control-plane Docker image
	docker compose -f docker-compose.master.yml build

docker-build-worker: ## Build the standalone compute-worker Docker image
	docker compose -f docker-compose.worker.yml build

setup: build ## Build from source and install Compute daemon & CLI (requires root; starts daemon)
	$(SUDO) ./scripts/install.sh --system --binary-dir "$(CURDIR)/bin"

up: ## Build from source and start Compute stack via Docker Compose (daemon bootstraps base images automatically after startup)
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	data_dir="$${COMPUTE_HOST_DATA_DIR:-./data}"; \
	mkdir -p "$$data_dir/data" "$$data_dir/images/ssh" "$$data_dir/vms" "$$data_dir/containers/storage"
	docker compose up -d --build

down: ## Stop Compute Docker Compose stack
	docker compose --profile gui --profile worker down

up-master: ## Build from source and start unprivileged control-plane master via docker-compose.master.yml
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	master_dir="$${COMPUTE_MASTER_DATA_DIR:-./data/master}"; \
	uid="$${COMPUTE_UID:-$$(id -u)}"; \
	gid="$${COMPUTE_GID:-$$(id -g)}"; \
	mkdir -p "$$master_dir/data/ssh" 2>/dev/null || { sudo mkdir -p "$$master_dir/data/ssh" && sudo chown -R "$$uid:$$gid" "$$master_dir"; }; \
	COMPUTE_UID="$$uid" COMPUTE_GID="$$gid" docker compose -f docker-compose.master.yml up -d --build

down-master: ## Stop unprivileged master control-plane stack
	docker compose -f docker-compose.master.yml down

up-worker: ## Build from source and start standalone KVM compute-worker via docker-compose.worker.yml (bootstraps host/images if missing)
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	img_dir="$${COMPUTE_IMAGES_DIR:-$${COMPUTE_HOST_DATA_DIR:+$$COMPUTE_HOST_DATA_DIR/images}}"; \
	img_dir="$${img_dir:-$(IMAGES_DIR)}"; \
	worker_dir="$${COMPUTE_WORKER_DATA_DIR:-./data/worker}"; \
	mkdir -p "$$worker_dir"; \
	if [ ! -f "$$img_dir/vmlinux" ] || [ ! -f "$$img_dir/ubuntu-24.04.ext4" ] || [ ! -f "$$img_dir/ssh/id_ed25519" ] || { [ ! -f "$$img_dir/ubuntu-24.04-cloudimg.img" ] && [ ! -f "$$img_dir/ubuntu-24.04-cloudimg.qcow2" ]; }; then \
		echo "==> Base images or internal SSH key missing in $$img_dir; running ./scripts/install.sh --worker..."; \
		./scripts/install.sh --worker; \
	fi
	docker compose -f docker-compose.worker.yml up -d --build

down-worker: ## Stop standalone compute-worker stack
	docker compose -f docker-compose.worker.yml down

clean: ## Remove build artifacts and temporary coverage/benchmark outputs
	rm -rf bin/ dist/ coverage.out benchmark-results.json

clean-hard: ## Clean everything except rootfs and kernel base images (requires root)
	$(SUDO) ./scripts/clean.sh clean-hard

clean-hard-all: ## Clean everything including rootfs, kernel images, and base state (requires root)
	$(SUDO) ./scripts/clean.sh clean-hard-all

preflight: ## Run read-only host readiness checks for KVM, Docker, and cgroups
	./scripts/preflight.sh

host-prepare: ## Apply idempotent Linux host kernel modules and sysctl settings (requires root)
	$(SUDO) ./scripts/host-prepare.sh

setup-host: ## Configure host bridge and NAT rules for Firecracker sandboxes (requires root)
	$(SUDO) ./scripts/setup-host.sh

build-images: ## Install the Firecracker kernel and build the rootfs into IMAGES_DIR
	COMPUTE_KERNEL_SRC="$(COMPUTE_KERNEL_SRC)" \
	COMPUTE_KERNEL_URL="$(COMPUTE_KERNEL_URL)" \
	COMPUTE_KERNEL_SHA256="$(COMPUTE_KERNEL_SHA256)" \
	./scripts/build-kernel.sh $(IMAGES_DIR)
	./scripts/build-rootfs.sh $(IMAGES_DIR) 2048

validate-compose: ## Validate docker-compose.yml and .env.example contract
	./scripts/validate-compose.sh

benchmark: build ## Run automated control-plane and microVM lifecycle benchmarks
	./scripts/benchmark.sh 127.0.0.1:18080 benchmark-results.json

bench: ## Run Go microbenchmarks for control-plane hot paths
	go test ./cmd/computed ./internal/scheduler ./internal/db -run '^$$' -bench . -benchmem

install: build ## Build from source and install binaries, helper scripts, and default config (requires root)
	$(SUDO) install -d "$(BINDIR)" "$(SHAREDIR)" "$(SYSCONFDIR)"
	$(SUDO) install -m 755 bin/compute "$(BINDIR)/compute"
	$(SUDO) install -m 755 bin/computed "$(BINDIR)/computed"
	@if [ -f bin/compute-worker ]; then \
		$(SUDO) install -m 755 bin/compute-worker "$(BINDIR)/compute-worker"; \
		arch="$$(uname -m)"; \
		case "$$arch" in x86_64|amd64) arch="amd64" ;; aarch64|arm64) arch="arm64" ;; *) arch="" ;; esac; \
		if [ -n "$$arch" ]; then \
			dl_name="compute-worker-linux-$$arch"; \
			sha="$$(sha256sum bin/compute-worker 2>/dev/null | awk '{print $$1}' || true)"; \
			for dl_dir in "$(DATADIR)/data/downloads" "$(DATADIR)/downloads"; do \
				if [ -d "$$dl_dir" ]; then \
					$(SUDO) install -m 755 bin/compute-worker "$$dl_dir/$$dl_name"; \
					if [ -n "$$sha" ]; then \
						printf '%s  %s\n' "$$sha" "$$dl_name" | $(SUDO) tee "$$dl_dir/$$dl_name.sha256" >/dev/null; \
					fi; \
				fi; \
			done; \
		fi; \
	fi
	@if [ -f bin/compute-agent ]; then $(SUDO) install -m 755 bin/compute-agent "$(BINDIR)/compute-agent"; fi
	@if [ -f bin/compute-bench ]; then $(SUDO) install -m 755 bin/compute-bench "$(BINDIR)/compute-bench"; fi
	@if [ -f scripts/build-rootfs-chroot.sh ]; then $(SUDO) install -m 755 scripts/build-rootfs-chroot.sh "$(SHAREDIR)/build-rootfs-chroot.sh"; fi
	@if [ -f config/daemon.json ] && [ ! -f "$(SYSCONFDIR)/daemon.json" ]; then $(SUDO) install -m 644 config/daemon.json "$(SYSCONFDIR)/daemon.json"; fi
	@shadow_dirs=""; \
	if [ -n "$${HOME:-}" ] && [ "$$HOME/.local/bin" != "$(BINDIR)" ]; then shadow_dirs="$$HOME/.local/bin"; fi; \
	if [ -n "$${SUDO_USER:-}" ]; then \
		sudo_home="$$(getent passwd "$$SUDO_USER" 2>/dev/null | cut -d: -f6 || true)"; \
		if [ -n "$$sudo_home" ] && [ "$$sudo_home/.local/bin" != "$(BINDIR)" ] && [ "$$sudo_home/.local/bin" != "$${HOME:-}/.local/bin" ]; then \
			shadow_dirs="$$shadow_dirs $$sudo_home/.local/bin"; \
		fi; \
	fi; \
	for b in compute computed compute-worker compute-agent compute-bench; do \
		for sdir in $$shadow_dirs; do \
			if [ -d "$$sdir" ] && [ ! -L "$$sdir" ] && { [ -e "$$sdir/$$b" ] || [ -L "$$sdir/$$b" ]; }; then \
				rm -f "$$sdir/$$b" 2>/dev/null || $(SUDO) rm -f "$$sdir/$$b"; \
				echo "Removed stale user binary $$sdir/$$b (was shadowing $(BINDIR)/$$b)"; \
			fi; \
		done; \
		resolved="$$(command -v "$$b" 2>/dev/null || true)"; \
		if [ -n "$$resolved" ] && [ "$$resolved" != "$(BINDIR)/$$b" ]; then \
			echo "WARNING: '$$b' in PATH resolves to $$resolved (shadowing $(BINDIR)/$$b); remove $$resolved or adjust PATH" >&2; \
		fi; \
	done

systemd: install ## Build, install binaries, and install systemd unit files to /etc/systemd/system (requires root)
	$(SUDO) install -d /etc/systemd/system
	$(SUDO) install -m 644 config/systemd/computed.service /etc/systemd/system/computed.service
	$(SUDO) install -m 644 config/systemd/compute-worker.service /etc/systemd/system/compute-worker.service
	-$(SUDO) systemctl daemon-reload

install-systemd: install ## Build, install, enable on boot, and start computed as a native systemd service (requires root)
	$(SUDO) "$(BINDIR)/computed" service install

uninstall-systemd: ## Stop, disable, and remove the computed systemd service (requires root)
	$(SUDO) "$(BINDIR)/computed" service uninstall

release-tarballs: ## Build cross-platform release tarballs and SHA-256 checksums in dist/
	mkdir -p dist
	@for arch in amd64 arm64; do \
		echo "Building linux/$${arch}..."; \
		mkdir -p dist/linux-$${arch}; \
		GOOS=linux GOARCH=$${arch} CGO_ENABLED=0 go build $(LDFLAGS) -o dist/linux-$${arch}/compute ./cmd/compute; \
		GOOS=linux GOARCH=$${arch} CGO_ENABLED=0 go build $(LDFLAGS) -o dist/linux-$${arch}/computed ./cmd/computed; \
		GOOS=linux GOARCH=$${arch} CGO_ENABLED=0 go build $(LDFLAGS) -o dist/linux-$${arch}/compute-worker ./cmd/compute-worker; \
		GOOS=linux GOARCH=$${arch} CGO_ENABLED=0 go build $(LDFLAGS) -o dist/linux-$${arch}/compute-bench ./cmd/compute-bench; \
		GOOS=linux GOARCH=$${arch} CGO_ENABLED=0 go build $(LDFLAGS) -o dist/linux-$${arch}/compute-agent ./cmd/compute-agent; \
		tar -czf dist/compute_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} compute; \
		tar -czf dist/computed_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} computed; \
		tar -czf dist/compute-worker_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} compute-worker; \
		tar -czf dist/compute-bench_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} compute-bench; \
		tar -czf dist/compute-agent_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} compute-agent; \
		tar -czf dist/compute-suite_$(VERSION)_linux_$${arch}.tar.gz -C dist/linux-$${arch} compute computed compute-worker compute-bench compute-agent; \
	done
	cd dist && sha256sum *.tar.gz > checksums.txt
