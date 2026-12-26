# REST & WebSocket API Reference

All routes are served by `internal/apiserver/server.go` on `listen_addr` (default `127.0.0.1:8080`).

Protected endpoints require authentication (JWT Bearer token from `POST /api/v1/auth/login` or API key) and are governed by per-tenant APF rate limiting (`COMPUTE_RATE_LIMIT_RPS` / `COMPUTE_RATE_LIMIT_BURST`). Responses include correlation/trace headers.

---

## Public System, Auth & Node Bootstrap Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/health` | Liveness probe |
| `GET` | `/api/v1/ready` | Readiness probe |
| `GET` | `/api/v1/version` | Control-plane version and git commit |
| `GET` | `/metrics` | Prometheus metrics scrape endpoint |
| `POST` | `/api/v1/auth/login` | Authenticate with username/password; returns JWT token |
| `GET` | `/api/v1/join/install.sh` | Public worker installer shell script (never embeds secrets/tokens) |
| `GET` | `/api/v1/downloads/{filename}` | Read-only binary mirror for `compute`, `compute-worker`, and `compute-agent` (`linux-amd64` / `linux-arm64`, plus `.sha256` checksums). Rejects path traversal (`..`, `%2e`). |

---

## Authenticated System Endpoints

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/capabilities` | Report control-plane and cluster capabilities |
| `GET` | `/api/v1/overview` | Aggregated cluster summary for CLI and Web Dashboard |

---

## Auth, Users, API Keys, Tenants & Audit

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/auth/me` | Return current authenticated user |
| `GET` | `/api/v1/users` | List users |
| `POST` | `/api/v1/users` | Create a user |
| `GET` | `/api/v1/users/{id}` | Get user by ID |
| `DELETE` | `/api/v1/users/{id}` | Delete user by ID |
| `GET` | `/api/v1/api-keys` | List API keys |
| `POST` | `/api/v1/api-keys` | Create an API key |
| `DELETE` | `/api/v1/api-keys/{id}` | Revoke/delete an API key |
| `GET` | `/api/v1/tenants` | List tenants |
| `POST` | `/api/v1/tenants` | Create a tenant |
| `GET` | `/api/v1/tenants/{id}` | Get tenant by ID |
| `PATCH` | `/api/v1/tenants/{id}` | Update tenant quotas/metadata |
| `DELETE` | `/api/v1/tenants/{id}` | Delete tenant by ID |
| `GET` | `/api/v1/audit` | List audit events |

---

## Nodes & Node Enrollment Tokens

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/nodes` | List registered nodes with capacity and conditions |
| `GET` | `/api/v1/nodes/{id}` | Get node by ID |
| `PATCH` | `/api/v1/nodes/{id}` | Update node pool, labels, taints, or `unschedulable` (cordon/uncordon) |
| `DELETE` | `/api/v1/nodes/{id}` | Delete node record |
| `POST` | `/api/v1/node-tokens` | Create a node enrollment token |
| `GET` | `/api/v1/node-tokens` | List active enrollment tokens |
| `DELETE` | `/api/v1/node-tokens/{id}` | Revoke/delete an enrollment token |

---

## Sandboxes

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/sandboxes` | List sandboxes |
| `POST` | `/api/v1/sandboxes` | Create a sandbox (subject to tenant quota admission) |
| `POST` | `/api/v1/sandboxes/bulk` | Bulk-create multiple sandboxes |
| `POST` | `/api/v1/sandboxes/bulk-action` | Execute bulk lifecycle actions across multiple sandboxes |
| `GET` | `/api/v1/sandboxes/{id}` | Get sandbox spec, binding, status, and conditions |
| `PATCH` | `/api/v1/sandboxes/{id}` | Update sandbox spec (e.g. labels, resources, desired state) |
| `DELETE` | `/api/v1/sandboxes/{id}` | Delete sandbox (triggers finalizer teardown) |
| `POST` | `/api/v1/sandboxes/{id}/start` | Transition sandbox to `Running` |
| `POST` | `/api/v1/sandboxes/{id}/stop` | Transition sandbox to `Stopped` |
| `POST` | `/api/v1/sandboxes/{id}/pause` | Pause sandbox (RAM-resident) |
| `POST` | `/api/v1/sandboxes/{id}/resume` | Resume paused/hibernated sandbox |
| `POST` | `/api/v1/sandboxes/{id}/hibernate` | Hibernate sandbox (disk+memory snapshot) |
| `POST` | `/api/v1/sandboxes/{id}/exec` | Execute command inside sandbox via `compute-agent` |
| `GET` | `/api/v1/sandboxes/{id}/console` | WebSocket interactive PTY console stream (supports resize frames) |

---

## Jobs

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/jobs` | List distributed jobs |
| `POST` | `/api/v1/jobs` | Create a distributed job (scheduled via ephemeral sandbox) |
| `GET` | `/api/v1/jobs/{id}` | Get job status, attempts, and exit code |
| `DELETE` | `/api/v1/jobs/{id}` | Delete job |

---

## Networks

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/networks` | List networks |
| `POST` | `/api/v1/networks` | Create a network (`Isolated`, `Shared`, or `Overlay`; quota-checked) |
| `GET` | `/api/v1/networks/{id}` | Get network by ID |
| `DELETE` | `/api/v1/networks/{id}` | Delete network |
| `GET` | `/api/v1/networks/{id}/endpoints` | List allocated `NetworkEndpoint` IP/MAC assignments |

---

## Volumes

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/volumes` | List volumes |
| `POST` | `/api/v1/volumes` | Create a volume (quota-checked) |
| `GET` | `/api/v1/volumes/{id}` | Get volume by ID |
| `PATCH` | `/api/v1/volumes/{id}/resize` | Resize volume capacity |
| `DELETE` | `/api/v1/volumes/{id}` | Delete volume (guarded by `volume-in-use` & `storage-cleanup` finalizers) |
| `POST` | `/api/v1/volumes/{id}/snapshots` | Create a volume snapshot |
| `GET` | `/api/v1/volumes/{id}/snapshots` | List snapshots for a volume |
| `POST` | `/api/v1/volumes/{id}/attach` | Attach volume to a sandbox |
| `POST` | `/api/v1/volumes/{id}/detach` | Detach volume from a sandbox |

---

## Artifacts & Blobs

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/artifacts` | List content-addressed artifacts |
| `POST` | `/api/v1/artifacts` | Register artifact metadata |
| `GET` | `/api/v1/artifacts/{id}` | Get artifact metadata |
| `DELETE` | `/api/v1/artifacts/{id}` | Delete artifact record |
| `*` | `/api/v1/artifacts/blobs/` | Content-addressed chunk/blob server (mounted from `internal/artifact`) |

---

## Migrations

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/migrations` | List cross-node migrations |
| `POST` | `/api/v1/migrations` | Create a migration (`sandbox_id`, `target_node_id`, strategy) |
| `GET` | `/api/v1/migrations/{id}` | Get migration status and bytes transferred |
| `DELETE` | `/api/v1/migrations/{id}` | Delete/cancel migration record |

---

## Ingress & Port Forwards

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/ingress` | List L7 `IngressRoute` rules |
| `POST` | `/api/v1/ingress` | Create an L7 `IngressRoute` |
| `DELETE` | `/api/v1/ingress/{id}` | Delete an L7 `IngressRoute` |
| `GET` | `/api/v1/port-forwards` | List L4 `PortForward` DNAT rules |
| `POST` | `/api/v1/port-forwards` | Create an L4 `PortForward` |
| `DELETE` | `/api/v1/port-forwards/{id}` | Delete an L4 `PortForward` |

---

## Real-Time Watch & NodeLink Transports

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/api/v1/watch` | Authenticated WebSocket event stream for live CLI/UI state sync (`WatchBroker`) |
| `GET` | `/api/v1/nodelink` | Binary-multiplexed `yamux`-over-WebSocket transport hub for remote `compute-worker` nodes |
| `GET` | `/api/v1/nodelink/` | NodeLink hub sub-routes |

---

## Embedded GUI Fallback

Any non-`/api/` and non-`/metrics` path serves the embedded Web Dashboard SPA when `GUIHandler` is configured. See [web-gui.md](web-gui.md).
