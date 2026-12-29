# Compute repository guide for coding agents

## Mission and product shape

Compute (`on-demand-vms`) is a Go-based platform for managing isolated microVM and container sandboxes (Firecracker, QEMU, and Podman runtimes) and distributed jobs. The repository contains the `computed` control-plane daemon, `compute` CLI (including the embedded GUI command), `compute-worker`, `compute-agent`, `compute-bench`, `compute-typegen`, a React/Vite web UI, SDKs, host networking/runtime code, and deployment tooling. Treat existing APIs and persisted state as compatibility surfaces.

## Read before changing code

1. Read this file and the relevant package documentation/tests.
2. Check `git status --short` and preserve unrelated user changes.
3. Trace a feature across its layers: CLI/client, API types and handlers, persistence/migrations, runtime/worker, and UI/SDK as applicable.
4. For deployment or host changes, inspect the relevant scripts and config before acting. Never print secrets, private keys, enrollment tokens, or environment values into logs.

## Architecture map

- `cmd/computed`: control-plane daemon startup, HTTP/WebSocket APIs, DNS/ingress, and embedded GUI serving.
- `cmd/compute`: user CLI (sandboxes, runtimes, `compute run`/`env`, jobs, nodes/workers, networks, and GUI entry point).
- `cmd/compute-worker`, `cmd/compute-agent`: worker node daemon and in-guest vsock agent.
- `cmd/compute-bench`, `cmd/compute-typegen`: lifecycle benchmark tool and Go-to-TypeScript API type generator.
- `pkg/model`, `pkg/api`, `pkg/client`, `pkg/version`: declarative first-class resource models, `/api/v1/` REST/WebSocket wire contracts, typed Go client, and build version metadata.
- `internal/store`: unified SQLite resource store with optimistic concurrency (`resource_version`), watch broker, workqueue, and embedded Goose SQL migrations under `internal/store/migrations/`.
- `internal/apiserver`: control-plane HTTP/WebSocket API server, auth/JWT/RBAC middleware, APF tenant rate limiting, quotas, and domain handlers under `internal/apiserver/handlers/`.
- `internal/scheduler`, `internal/controller`: placement scheduler with atomic capacity ledger and reconciliation controllers (`artifact`, `ingress`, `job`, `migration`, `network`, `node`, `reconcile`, `volume`).
- `internal/nodelink`, `internal/nodeagent`: control-plane-to-worker multiplexed transport hub and worker node reconciliation agent.
- `internal/cri`, `internal/cni`, `internal/csi`: pluggable runtime drivers (`firecracker`, `qemu`, `podman`, `isolation`), networking (bridge/TAP, atomic `nftables`, WireGuard, DNS), and storage drivers (local ext4, COW/reflink, artifact cache).
- `internal/artifact`, `internal/ingress`, `internal/janitor`: content-addressed artifact store/service, HTTP/HTTPS ingress & port forwarding, and host resource cleanup/GC.
- `internal/telemetry`, `internal/doctor`, `internal/bootstrap`, `internal/config`, `internal/typegen`: Prometheus metrics/telemetry, host readiness checks, image/cluster bootstrap, configuration/env loading, and API schema codegen.
- `internal/agent`, `internal/firecracker`: guest agent protocol and Firecracker runtime helpers.
- `internal/gui`: embedded GUI assets/server (`internal/gui/assets` is built from `web/`); `web`: React/Vite source (`web/src/lib/types.generated.ts` is generated from `pkg/api`).
- `sdk/`: language SDKs (`sdk/python`, `sdk/typescript`); `config/`, `scripts/`, Dockerfiles and `Makefile`: operations and packaging.

## Engineering rules

- Follow established Go formatting, error handling, context cancellation, and package boundaries. Run `gofmt` on changed Go files.
- Keep API request/response changes consistent across server, `pkg/api`, CLI/client, web UI, and SDKs. When changing exported types in `pkg/api`, regenerate `web/src/lib/types.generated.ts` (`go run ./cmd/compute-typegen -in pkg/api -out web/src/lib/types.generated.ts`). Handle malformed input and authorization at the boundary.
- For database changes, add a new numbered Goose SQL migration under `internal/store/migrations/`; do not rewrite migrations that may have shipped.
- VM, filesystem, network, and process operations need explicit cleanup on errors and safe retry/reconciliation behavior. Avoid shell interpolation of user-controlled values.
- **Upgrade & cutover safety**: When replacing or modifying host-state subsystems (firewall/networking, storage, runtimes, DB schema, auth, config), inventory every artifact the previous implementation could have left on an already-running host (e.g., per-VM/per-bridge `iptables` rules, old chains, stale bridges, pre-migration DB rows). Add a dirty-state upgrade test that seeds realistic legacy state and asserts clean cutover without touching unrelated host rules (such as Docker or Tailscale), and surface conflicting legacy state in `internal/doctor` when automatic cleanup cannot cover every case.
- UI changes should preserve the existing design system, keyboard operation, accessible labels/focus behavior, and loading/empty/error states. When editing `web/`, regenerate and commit `internal/gui/assets/` (`cd web && npm run build`).
- Add or update focused tests for behavior changes. Do not claim a feature works from compilation alone.
- Do not add unrelated dependencies or change generated/build artifacts unless the task requires it. Do not commit secrets, local state, VM disks, screenshots, or binaries unintentionally.

## Build and verification

- Go formatting check: `gofmt -l ./cmd ./internal ./pkg` (must produce no output)
- Go vet: `make vet` (CI runs `go vet ./...`)
- Go build: `make build` (requires the Go toolchain version in `go.mod`)
- Go tests: `make test` (or focused `go test ./path/...` while iterating); CI also runs `go test -race -timeout 15m -count=1 ./cmd/computed ./internal/... ./pkg/...`
- Web typecheck/build: `cd web && ( [ -d node_modules ] || npm ci ) && npm run typecheck && npm run build` (or `make build-ui`, which prefers Bun and falls back to npm)
- Web tests: `make test-web`
- Compose & script validation: `make validate-compose` (CI also runs `shellcheck -S error scripts/*.sh`)
- Full integration suite: `make test-features` (requires running daemon + Linux `/dev/kvm` host).
- Post-deploy live smoke check: `./scripts/smoke-deploy.sh` (verifies `/api/v1/health`, `/api/v1/ready`, sandbox boot, exec, DNS + internet egress, metadata isolation, and file round-trip on a live KVM host; run after deploying major changes or host-state migrations).
- Distinguish checks actually run from checks not run (including when `/dev/kvm` or a running daemon is unavailable).

## Standard development workflow

**Delivery modes**:
- **PR delivery flow (default)** — Use for all standard implementation, bugfix, and config tasks. Follow all 5 steps below.
- **Local-only edits** — Only when the user explicitly asks for local-only changes (or explicitly says not to commit/open a PR): still inspect `git status --short`, verify tests locally, and stop without committing, pushing, or opening a PR.

**5-step PR delivery flow**:

1. **Plan**: Inspect relevant packages, tests, config, and `git status --short`; formulate a minimal plan before editing.
2. **Implement in a `dev` worktree**:
   - `dev` is the sole integration branch. Never checkout, push, merge into, or open a PR targeting `main` (promoting `dev` -> `main` is maintainer-only with explicit user approval). Never force-push or rewrite history on `dev` or `main`.
   - Create one worktree per task branched from `origin/dev`:
     ```bash
     git fetch origin && git worktree add ../on-demand-vms-<topic> -b <type>/<topic> origin/dev
     ```
     Use prefixes `feat/`, `fix/`, `chore/`, `docs/`, `refactor/` (include the issue number when applicable, e.g. `fix/42-queue-starvation`).
   - Use scoped commits (`feat: ...`, `fix: ...`, `docs: ...`); do not amend or force-push without explicit direction. Clean up the worktree (`git worktree remove`) after merge.
3. **Test & verify**: Add/update focused tests and run the checks matching what you changed and CI (`.github/workflows/ci.yml`): `gofmt -l ./cmd ./internal ./pkg`, `make vet`, `make test` (and `-race` for Go changes when practical), `make test-web`, `cd web && npm run typecheck && npm run build` (installing `node_modules` via `npm ci` in a fresh worktree if absent, and staging rebuilt `internal/gui/assets/`), `make validate-compose` / `shellcheck -S error scripts/*.sh` for compose or script changes, and `git diff --check`.
4. **Capture evidence**: Record verified command output or UI screenshots (keep screenshots out of commits unless requested).
5. **Open PR targeting `dev`**: Commit your verified changes, push (`git push -u origin <branch>`), and open the PR (`gh pr create --base dev`). Fill out the PR template (`.github/pull_request_template.md`), including **Upgrade & Host-State Impact** whenever changing networking, storage, runtimes, migrations, or host scripts.
   - **Issue linking**: Use `Closes #<n>` when the PR fully satisfies the issue's acceptance criteria; otherwise use `Refs #<n>` and post a progress comment on the issue (`gh issue comment <n> ...`) keeping it open. Never close an issue without a linked commit/PR or written reason.
   - Persist any out-of-scope bug or follow-up as a GitHub issue (see the `github-issues` skill).

## Local deployment & verification

- **Native systemd (recommended, no Docker)**: `sudo ./scripts/install.sh --systemd` or `sudo computed service install` (and `computed service install --user-service` for rootless user units) installs `computed`, enables automatic startup on boot, persists `/etc/modules-load.d/compute.conf` and `/etc/sysctl.d/99-compute.conf`, starts `computed.service`, and probes `/api/v1/health`. Manage with `computed service status|logs|restart|uninstall` or `compute setup systemd`.
- **Docker Compose (optional)**: `make up` (`docker compose up -d`) starts `computed`, which bootstraps base images (`vmlinux`, `ubuntu-24.04.ext4`, and internal SSH key) in the background (or pre-build with `./scripts/install.sh --docker`); optionally copy `.env.example` to `.env` to customize settings and run `./scripts/preflight.sh`. Verify `GET /api/v1/health` and `GET /api/v1/ready`.
- **DNS/edge (optional)**: authoritative DNS responder on port 53 (UDP+TCP) and HTTP edge listener on port 80 when `COMPUTE_DNS_ENABLED=true` and `COMPUTE_DNS_BASE_DOMAIN` is set (`docker-compose.yml` also falls back to `COMPUTE_DOMAIN` from `.env`). Sandbox hostnames are `<sandbox>.<username>.<domain>`; `api`/`gui`/`www` and the zone apex route to the daemon (see `docs/dns-ssh.md`).

## Agent orchestration & verification policy

All code changes follow a **Master-Orchestrator + Verification Gate** workflow scaled by risk to guarantee 100% completion with minimal token usage (see `.agents/skills/pr-verification-workflow/SKILL.md` for full checklists and templates):

- **Risk tiers**:
  - **Tier 0 (Trivial)**: Docs, typos, or single-file mechanical edits (< ~30 LOC, no UI/API/runtime behavior change). Handle directly, then run the relevant check and No-Leftovers Audit.
  - **Tier 1 (Standard — default for features, bugfixes, UI, CLI/API)**: **Master + Worker Subagent(s)**. The Master plans, defines acceptance criteria, and dispatches Worker(s) to implement; the Worker returns a compact (`< 200` tokens) handoff and **never** self-certifies or opens the PR. The **Master independently runs the Verification Gate** (diff review, CI checks, UI screenshot capture + visual inspection, No-Leftovers Audit) and opens the PR.
  - **Tier 2 (High-Risk)**: Networking, DB migrations, auth/RBAC, runtime/host cutover, or multi-subsystem refactors. Tier 1 + one fresh zero-context Reviewer on the final diff (and dirty-state upgrade tests where applicable). Reserve `leader-evaluator-refinement` only when explicitly requested.
- **Think-first & capability-matched model routing**:
  - **Front-load hard thinking in the Master**: The Master (using a strong reasoning model) owns root-cause diagnosis, architecture, invariants, and final verification before dispatching edits.
  - **Match subagent model to cognitive load, not line count**: Inspect the models available in your current harness/environment and choose dynamically — never hard-code model names:
    - *Mechanical lookup / codebase search* → lightest/fastest model available.
    - *Well-specified implementation* (Master already mapped files, interfaces, and edge cases) → balanced, cost-efficient coding model.
    - *Hard-problem implementation* (concurrency/races, networking/nftables, VM/runtime internals, subtle state bugs) → strongest available reasoning model (under-powering hard tasks causes retry loops that waste more tokens).
- **Token hygiene**: Keep worker handoffs `< 200` tokens (no raw log dumps). Cap Worker fix loops at 2; Master fixes small (`< 15` LOC) findings directly. Delta re-verify failed checks first, then run one final clean pass.
- **Zero-leftovers gate**: Never declare done from compilation or a worker's self-report. Before hand-off, Master must verify: clean `git status`/`git diff --check`, synced generated artifacts (`types.generated.ts`, `internal/gui/assets/`), all applicable CI checks green, visual screenshot inspection for `web/` changes (screenshots kept out of git), stopped test servers/processes, and a concise **Merge-Ready Report** distinguishing checks run from checks not run.
- When delegating, pass this file plus a bounded task, relevant paths, acceptance criteria, and shared-worktree coordination instructions. Do not claim a separate issue/thread was created unless the tool confirms it.

## Skills and operational context

- **Precedence**: Explicit user instructions > `AGENTS.md` > `.agents/skills/<name>/SKILL.md`. If a skill conflicts with `AGENTS.md`, follow `AGENTS.md`.
- **Available skills** (load only when the task needs their deeper procedures, CLI references, or templates):
  - `pr-verification-workflow` — Default Tier 1/2 Master-verifies-Worker playbook: model routing, compact worker briefs/handoffs, CI/visual screenshot verification gate, No-Leftovers Audit, and Merge-Ready Report.
  - `github-issues` — Issue templates, triage labels, resuming work, and PR/issue linking details.
  - `compute` — Operating the `compute` CLI & REST API for Firecracker sandboxes, distributed jobs, ingress routing, and dogfooding (do not load for routine codebase edits just because files mention `compute` or `sandbox`).
  - `leader-evaluator-refinement` — Opt-in heavy multi-agent Leader + dual zero-context adversarial Evaluator orchestration (use only when explicitly requested for high-stakes reviews).
- **Keeping context current**: When factual operational details change (e.g., host IPs, ports, paths, build flags), update both the relevant skill(s) and any matching facts in `AGENTS.md` in-place (facts only; no session logs or narrative). Never alter workflows, branching rules, verification gates, or security policies without explicit user approval.
