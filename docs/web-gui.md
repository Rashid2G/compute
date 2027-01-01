# Web Dashboard (Embedded GUI)

Compute is **CLI-first** and includes a modern, embedded React Web Dashboard served automatically by `computed` at `http://<control-plane>:8080/` — zero separate frontend process or Node.js runtime required.

The SPA assets are embedded directly inside the `computed` binary (`internal/gui/assets/`). Any request that does not begin with `/api/` and is not `/metrics` falls back to the embedded GUI handler.

---

## Authentication & Live Sync

- **Sign In (`AuthPage`)**: Authenticate with your Compute username/password (`POST /api/v1/auth/login`). The returned JWT token is stored locally under `compute_token` and sent on all `/api/v1/*` requests.
- **Session Handling**: On startup, the UI validates the stored token via `GET /api/v1/auth/me`. Unauthorized responses (`401`) automatically clear auth state and redirect to `#/login`.
- **Live `/api/v1/watch` Sync**: The `useCluster` hook maintains a real-time WebSocket connection to `GET /api/v1/watch` so resource tables, node capacity bars, and sandbox conditions stay synchronized without manual refreshes.
- **Theme**: Supports dark and light modes (persisted in `localStorage` under `compute-theme`), with a responsive collapsible sidebar and mobile drawer.

---

## Pages Overview

| Page | Hash Route | What You Can Do |
| --- | --- | --- |
| **Sandboxes** | `#/sandboxes` | View runtime cards & status badges, create single or bulk sandboxes, run bulk actions (start/stop/pause/resume/hibernate/delete), open the detail drawer with **Conditions timeline**, **Quick Exec** runner, and interactive **PTY Console** dialog (with WebSocket terminal resize frames) |
| **Nodes** | `#/nodes` | Monitor connected control-plane and `compute-worker` nodes, inspect **Allocatable / Allocated** CPU, memory, and disk capacity bars, cordon/uncordon nodes, view/delete join tokens, and open the **Join Token dialog** with ready-to-copy `compute cluster join` / `compute-worker` commands |
| **Networks** | `#/networks` | Create and delete `Isolated`, `Shared`, and `Overlay` networks, inspect CIDRs, VNIs, egress policies, and per-network endpoints |
| **Volumes** | `#/volumes` | Create, resize (`PATCH`), attach/detach, snapshot, and delete persistent `local-ext4` volumes |
| **Jobs** | `#/jobs` | Submit and monitor distributed ephemeral jobs scheduled across cluster sandboxes |
| **Artifacts** | `#/artifacts` | Browse and manage content-addressed SHA-256 kernels, ext4 rootfs, QCOW2, OCI tar, and snapshot artifacts |
| **Ingress** | `#/ingress` | Manage declarative L7 `IngressRoute` HTTP/WebSocket routes and L4 `PortForward` DNAT rules |
| **Access** | `#/access` | Manage users, tenants, API keys, and audit events |

---

## Quick Verification

```bash
# Confirm the dashboard is served by computed
curl -fsSI http://127.0.0.1:8080/
```

For API endpoints powering the dashboard, see [api-reference.md](api-reference.md). For CORS (`allowed_origin`), TLS, and token TTL settings, see [configuration.md](configuration.md).
