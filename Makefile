.PHONY: help \
	build build-ui build-all dev dev-ui fmt typegen web-deps \
	check vet test test-race test-web test-features validate-compose bench smoke preflight \
	install uninstall install-systemd uninstall-systemd admin-password host-prepare host-unprepare build-images clean-images \
	up down up-master down-master up-worker down-worker \
	clean clean-vms clean-all purge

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

help: ## Show available Make targets grouped by category
	@echo "Compute v$(VERSION) — Development, System Install & Cleanup Targets"
	@awk 'BEGIN {FS = ":.*?## "} \
		/^##@ / {printf "\n\033[1m%s\033[0m\n", substr($$0, 5)} \
		/^[a-zA-Z0-9_-]+:.*?## / {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo ""

##@ Development & Build

build: ## Build Go binaries (compute, computed, compute-worker, compute-bench, compute-agent)
	@command -v go >/dev/null 2>&1 || { echo "Error: 'go' is not installed or not in PATH (Go 1.26+ required)" >&2; exit 127; }
	mkdir -p bin
	go build $(LDFLAGS) -o bin/compute ./cmd/compute
	go build $(LDFLAGS) -o bin/computed ./cmd/computed
	go build $(LDFLAGS) -o bin/compute-worker ./cmd/compute-worker
	go build $(LDFLAGS) -o bin/compute-bench ./cmd/compute-bench
	CGO_ENABLED=0 go build $(LDFLAGS) -o bin/compute-agent ./cmd/compute-agent

web-deps:
	@cd web && if [ ! -d node_modules ]; then \
		if command -v bun >/dev/null 2>&1; then bun install --frozen-lockfile; else npm ci; fi; \
	fi

build-ui: web-deps ## Build React/Vite Web UI into internal/gui/assets
	@cd web && if command -v bun >/dev/null 2>&1; then bun run build; else npm run build; fi

build-all: build-ui build ## Build Web UI assets and all Go binaries

dev: build ## Build and run computed locally on 127.0.0.1:8080 (no host mutation)
	@set -e; \
	if [ -f .env ]; then \
		echo "Loading environment from $(CURDIR)/.env"; \
		set -a; . ./.env; set +a; \
	else \
		echo "No env file found at $(CURDIR)/.env; using environment / default admin password"; \
	fi; \
	COMPUTE_ADMIN_PASSWORD="$${COMPUTE_ADMIN_PASSWORD:-admin}" exec ./bin/computed -listen 127.0.0.1:8080

dev-ui: web-deps ## Run Vite Web UI development server
	@cd web && if command -v bun >/dev/null 2>&1; then bun run dev; else npm run dev; fi

fmt: ## Format Go source files with gofmt
	gofmt -w ./cmd ./internal ./pkg

typegen: ## Regenerate web/src/lib/types.generated.ts from pkg/model and pkg/api
	go run ./cmd/compute-typegen -in pkg/model,pkg/api -out web/src/lib/types.generated.ts

##@ Testing & Verification

check: vet test test-web validate-compose ## Run local CI checks (gofmt, vet, typegen drift, Go/Web tests, compose, shellcheck)
	@unformatted="$$(gofmt -l ./cmd ./internal ./pkg)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files (run 'make fmt'):" >&2; \
		echo "$$unformatted" >&2; \
		exit 1; \
	fi
	@go run ./cmd/compute-typegen -in pkg/model,pkg/api -out web/src/lib/types.generated.ts
	@git diff --exit-code web/src/lib/types.generated.ts || { echo "TypeScript API types drifted (run 'make typegen' and commit)" >&2; exit 1; }
	@if command -v shellcheck >/dev/null 2>&1; then \
		shellcheck -S error scripts/*.sh; \
	else \
		echo "Skipping shellcheck (not installed)"; \
	fi

vet: ## Run go vet across all packages
	go vet ./...

test: ## Run Go unit and integration tests
	go test -count=1 ./cmd/... ./internal/... ./pkg/...

test-race: ## Run Go tests with -race detector (matching CI)
	go test -race -timeout 15m -count=1 ./cmd/computed ./internal/... ./pkg/...

test-web: web-deps ## Typecheck and run Web UI test suite
	cd web && npm run typecheck && npm test

test-features: build ## Run E2E Firecracker feature suite (requires KVM + running daemon)
	./scripts/test-all-features.sh ./bin/compute 127.0.0.1:18080

validate-compose: ## Validate docker-compose.yml and .env.example contract
	./scripts/validate-compose.sh

bench: ## Run Go microbenchmarks for control-plane hot paths
	go test ./internal/store ./internal/scheduler -run '^$$' -bench . -benchmem

smoke: ## Run live post-deploy smoke test against running daemon
	./scripts/smoke-deploy.sh

preflight: ## Run read-only host readiness checks for KVM, Docker, and cgroups
	./scripts/preflight.sh

##@ System Install & Revert (Paired)

install: build ## Build and install binaries, downloads mirror, helper script, and default config to PREFIX (requires root)
	$(SUDO) install -d "$(BINDIR)" "$(SHAREDIR)" "$(SYSCONFDIR)" "$(DATADIR)/downloads"
	$(SUDO) install -m 755 bin/compute "$(BINDIR)/compute"
	$(SUDO) install -m 755 bin/computed "$(BINDIR)/computed"
	@if [ -f bin/compute-worker ]; then $(SUDO) install -m 755 bin/compute-worker "$(BINDIR)/compute-worker"; fi
	@if [ -f bin/compute-agent ]; then $(SUDO) install -m 755 bin/compute-agent "$(BINDIR)/compute-agent"; fi
	@if [ -f bin/compute-bench ]; then $(SUDO) install -m 755 bin/compute-bench "$(BINDIR)/compute-bench"; fi
	@arch="$$(uname -m)"; \
	case "$$arch" in x86_64|amd64) arch="amd64" ;; aarch64|arm64) arch="arm64" ;; *) arch="" ;; esac; \
	if [ -n "$$arch" ]; then \
		for b in compute compute-worker compute-agent; do \
			if [ -f "bin/$$b" ]; then \
				dl_name="$${b}-linux-$${arch}"; \
				$(SUDO) install -m 755 "bin/$$b" "$(DATADIR)/downloads/$$dl_name"; \
				sha="$$(sha256sum "bin/$$b" 2>/dev/null | awk '{print $$1}' || shasum -a 256 "bin/$$b" 2>/dev/null | awk '{print $$1}' || true)"; \
				if [ -n "$$sha" ]; then \
					printf '%s  %s\n' "$$sha" "$$dl_name" | $(SUDO) tee "$(DATADIR)/downloads/$$dl_name.sha256" >/dev/null; \
				fi; \
			fi; \
		done; \
	fi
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

uninstall: ## Revert install: remove binaries, helper script, worker downloads, and config (requires root)
	@for b in compute computed compute-worker compute-agent compute-bench; do \
		if [ -e "$(BINDIR)/$$b" ] || [ -L "$(BINDIR)/$$b" ]; then \
			$(SUDO) rm -f "$(BINDIR)/$$b"; \
			echo "Removed $(BINDIR)/$$b"; \
		fi; \
	done
	@if [ -e "$(SHAREDIR)/build-rootfs-chroot.sh" ]; then \
		$(SUDO) rm -f "$(SHAREDIR)/build-rootfs-chroot.sh"; \
		echo "Removed $(SHAREDIR)/build-rootfs-chroot.sh"; \
	fi
	@$(SUDO) rmdir "$(SHAREDIR)" 2>/dev/null || true
	@for dl_dir in "$(DATADIR)/data/downloads" "$(DATADIR)/downloads"; do \
		if [ -d "$$dl_dir" ]; then \
			$(SUDO) rm -f "$$dl_dir"/compute-linux-* "$$dl_dir"/compute-worker-linux-* "$$dl_dir"/compute-agent-linux-*; \
		fi; \
	done
	@if [ -e "$(SYSCONFDIR)/daemon.json" ]; then \
		$(SUDO) rm -f "$(SYSCONFDIR)/daemon.json"; \
		echo "Removed $(SYSCONFDIR)/daemon.json"; \
	fi
	@$(SUDO) rmdir "$(SYSCONFDIR)" 2>/dev/null || true

install-systemd: install ## Build from source, install binaries, configure host, enable and start computed.service (requires root)
	$(SUDO) ./scripts/install.sh --from-source --systemd

uninstall-systemd: ## Revert install-systemd: stop/remove systemd services, sysctls, config, and all binaries (requires root)
	@if command -v systemctl >/dev/null 2>&1; then \
		$(SUDO) systemctl stop computed.service compute-worker.service 2>/dev/null || true; \
		$(SUDO) systemctl disable computed.service compute-worker.service 2>/dev/null || true; \
	fi
	@$(SUDO) rm -f /etc/systemd/system/computed.service /etc/systemd/system/compute-worker.service
	@$(SUDO) rm -f /etc/modules-load.d/compute.conf /etc/sysctl.d/99-compute.conf
	@if command -v systemctl >/dev/null 2>&1; then \
		$(SUDO) systemctl daemon-reload 2>/dev/null || true; \
		$(SUDO) systemctl reset-failed computed.service compute-worker.service 2>/dev/null || true; \
	fi
	@for envf in "$(SYSCONFDIR)/compute.env" "$(SYSCONFDIR)/worker.env"; do \
		if [ -e "$$envf" ]; then \
			$(SUDO) rm -f "$$envf"; \
			echo "Removed $$envf"; \
		fi; \
	done
	@$(MAKE) uninstall

admin-password: ## Prompt for a new admin password, write it to the daemon env file, and (after confirmation) restart computed
	./scripts/set-admin-password.sh

host-prepare: ## Load kernel modules and persist Compute sysctls for boot (requires root)
	$(SUDO) ./scripts/host-prepare.sh

host-unprepare: ## Revert host-prepare: remove persisted modules/sysctls and Compute bridge (requires root)
	$(SUDO) ./scripts/host-prepare.sh --revert

build-images: ## Download Firecracker kernel and build Ubuntu rootfs into IMAGES_DIR
	COMPUTE_KERNEL_SRC="$(COMPUTE_KERNEL_SRC)" \
	COMPUTE_KERNEL_URL="$(COMPUTE_KERNEL_URL)" \
	COMPUTE_KERNEL_SHA256="$(COMPUTE_KERNEL_SHA256)" \
	./scripts/build-kernel.sh $(IMAGES_DIR)
	./scripts/build-rootfs.sh $(IMAGES_DIR) 2048

CLEAN_EXTRA_ARGS := $(if $(filter command line environment,$(origin IMAGES_DIR)),--images-dir "$(IMAGES_DIR)") $(if $(filter command line environment,$(origin DATADIR)),--native-dir "$(DATADIR)")

clean-images: ## Revert build-images: remove base kernel, rootfs images, and SSH keys (requires root)
	$(SUDO) ./scripts/clean.sh clean-images --native $(CLEAN_EXTRA_ARGS)

##@ Docker Compose (Paired)

up: ## Build and start Compute stack via Docker Compose
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	data_dir="$${COMPUTE_HOST_DATA_DIR:-./data}"; \
	mkdir -p "$$data_dir/data" "$$data_dir/images/ssh" "$$data_dir/vms" "$$data_dir/containers/storage"
	docker compose up -d --build

down: ## Stop and remove Compute Docker Compose stack
	docker compose --profile gui --profile worker down --remove-orphans

up-master: ## Build and start unprivileged control-plane master via docker-compose.master.yml
	@set -e; \
	if [ -f .env ]; then set -a; . ./.env; set +a; fi; \
	master_dir="$${COMPUTE_MASTER_DATA_DIR:-./data/master}"; \
	uid="$${COMPUTE_UID:-$$(id -u)}"; \
	gid="$${COMPUTE_GID:-$$(id -g)}"; \
	mkdir -p "$$master_dir/data/ssh" 2>/dev/null || { sudo mkdir -p "$$master_dir/data/ssh" && sudo chown -R "$$uid:$$gid" "$$master_dir"; }; \
	COMPUTE_UID="$$uid" COMPUTE_GID="$$gid" docker compose -f docker-compose.master.yml up -d --build

down-master: ## Stop and remove unprivileged master control-plane stack
	docker compose -f docker-compose.master.yml down --remove-orphans

up-worker: ## Build and start standalone KVM worker via docker-compose.worker.yml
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

down-worker: ## Stop and remove standalone KVM worker stack
	docker compose -f docker-compose.worker.yml down --remove-orphans

##@ Cleanup & System Reset

clean: ## Remove workspace build artifacts (bin/, dist/, coverage, bench outputs)
	rm -rf bin/ dist/ coverage.out benchmark-results.json

clean-vms: ## Stop VMs/processes, clean network/bridge, delete VMs/disks/volumes/DBs/logs (keeps base images; requires root)
	$(SUDO) ./scripts/clean.sh clean-vms --native $(CLEAN_EXTRA_ARGS)

clean-all: ## Delete everything in clean-vms plus base images, ./data, /var/lib/compute, and ~/.compute (requires root)
	$(SUDO) ./scripts/clean.sh clean-all --native $(CLEAN_EXTRA_ARGS)

purge: ## Full system reset: uninstall systemd & binaries, revert host prep, stop Docker, and wipe all VMs/disks/images (requires root)
	@$(MAKE) uninstall-systemd
	@$(MAKE) host-unprepare
	@if command -v docker >/dev/null 2>&1; then \
		$(MAKE) down 2>/dev/null || true; \
		$(MAKE) down-master 2>/dev/null || true; \
		$(MAKE) down-worker 2>/dev/null || true; \
	fi
	@$(MAKE) clean-all
