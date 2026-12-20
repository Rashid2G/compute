# Contributing to Compute

Thank you for your interest in contributing to Compute! This guide covers repository layout, development prerequisites, local build and test workflows, and pull request standards.

## Prerequisites

- **Go**: matches `go.mod` (currently 1.26 or newer)
- **Node.js**: 22 recommended (20 or newer supported, with `npm` or `bun`) for the Web Dashboard
- **Linux with `/dev/kvm`** (optional for unit tests, required for booting live Firecracker/QEMU microVMs and running `./scripts/test-all-features.sh`)
- **Docker Engine 24+ & Compose v2.20+** (optional, for validating and running the containerized stack)
- **ShellCheck** (optional, run by CI on `scripts/*.sh`)

## Repository Structure

| Path | Purpose |
| --- | --- |
| `cmd/computed` | Control-plane daemon, REST/WebSocket APIs, DNS responder, HTTP edge/preview proxy |
| `cmd/compute` | `compute` CLI and standalone GUI server command |
| `cmd/compute-worker` | Outbound-connecting worker node daemon for distributed sandboxes and jobs |
| `cmd/compute-agent` | In-guest virtio-vsock agent binary |
| `cmd/compute-bench` | Automated performance and microVM lifecycle benchmark tool |
| `cmd/compute-typegen` | Code generator producing `web/src/lib/types.generated.ts` from `pkg/api` |
| `internal/runtime`, `internal/vm`, `internal/firecracker`, `internal/sandbox` | Pluggable sandbox runtimes (Firecracker, QEMU, Podman), VM lifecycle, snapshots, and sandbox service layer |
| `internal/master` | Control-plane auth, audit, IPAM, PKI, and WebSocket relay |
| `internal/node`, `internal/worker`, `internal/agent` | Worker runtime, guest/OCI/storage helpers, worker supervisor/RPC, and guest agent protocol |
| `internal/store`, `internal/db` | Unified SQLite persistence and embedded Goose SQL migrations (`internal/store/migrations/`) |
| `internal/network`, `internal/dns` | Bridge/TAP, atomic `nftables`, WireGuard/DHCP/IPAM, DNS responder, and ingress proxy |
| `internal/storage`, `internal/image`, `internal/scheduler`, `internal/jobs`, `internal/project` | Volumes/COW storage, image builder, placement scheduler, distributed job runner, and `compute.json` project environments |
| `internal/config`, `internal/doctor`, `internal/typegen` | Configuration/env loading, host readiness checks, and API schema codegen |
| `internal/gui` | Embedded static Web UI server and compiled assets (`internal/gui/assets/`) |
| `web/` | React + TypeScript + Vite Web Dashboard source and browser tests |
| `pkg/api`, `pkg/client`, `pkg/version` | Public API contract types, unified Go client SDK, and build version metadata |
| `sdk/python`, `sdk/typescript` | Python (`compute-sdk`) and TypeScript (`@compute/sdk`) client libraries |
| `scripts/`, `config/` | Host preflight/setup, image builders, systemd templates, Compose validation |
| `docs/` | Static GitHub Pages documentation site and operational guides |

## Building from Source

1. Build the Web Dashboard assets (embeds into `internal/gui/assets/`):

   ```bash
   cd web && npm ci && cd ..
   make build-ui
   ```

2. Build all Go binaries into `bin/`:

   ```bash
   make build
   ```

## Running Tests & Checks

Before opening a pull request, run the full verification suite:

```bash
# Go formatting (must produce no output)
gofmt -l ./cmd ./internal ./pkg

# Static analysis
make vet

# Go unit & API integration tests
make test

# Race detector (run by CI)
go test -race -timeout 15m -count=1 ./cmd/computed ./internal/... ./pkg/...

# Web Dashboard TypeScript checks & tests
make test-web

# Docker Compose & shell script checks
./scripts/validate-compose.sh
shellcheck -S error scripts/*.sh

# Trailing whitespace / patch hygiene
git diff --check
```

If you are on a Linux host with `/dev/kvm` and a running `computed` daemon, you can also run the live microVM integration suite:

```bash
./scripts/test-all-features.sh ./bin/compute 127.0.0.1:18080
```

## Pull Request Standards

- **Target `dev`**: `dev` is the sole integration branch. Open pull requests against `dev`, not `main` (promoting `dev` → `main` is maintainer-only).
- **Keep changes focused**: scope each PR to a single feature, bugfix, or documentation improvement.
- **Regenerate shared API types**: if you change exported types in `pkg/api`, run `go run ./cmd/compute-typegen -in pkg/api -out web/src/lib/types.generated.ts` and include the updated file.
- **Rebuild embedded UI assets**: if you modify files under `web/`, run `make build-ui` (or `cd web && npm run build`) and include the updated `internal/gui/assets/` output.
- **Database migrations**: never modify previously shipped Goose migration files under `internal/store/migrations/`; add a new numbered migration instead.
- **Security & hygiene**: never commit `.env` files, private keys, tokens, screenshots, or host-specific IP addresses.
- **Tests**: include focused unit or UI tests covering new behavior or bugfixes.
