# Multi-Node Setup: Decoupled Master & KVM Workers

Run an unprivileged control plane (`compute-master`) with `docker-compose.master.yml` and expand compute capacity horizontally across any number of Linux `/dev/kvm` worker machines with `docker-compose.worker.yml`.

Workers connect **outbound** to the master over WebSocket (`ws://` or `wss://`), so worker hosts need **zero open inbound firewall ports**.

---

## Topology Summary

| Host | Compose File | Requirements | Role |
| --- | --- | --- | --- |
| Control-plane host | `docker-compose.master.yml` | Docker Engine 24+ (no `/dev/kvm`, unprivileged) | API, Web Dashboard, Auth, Scheduler, SQLite state |
| Worker host(s) (1..N) | `docker-compose.worker.yml` | Linux `x86_64`/`arm64`, `/dev/kvm`, cgroup v2, rootful Docker | Firecracker + Jailer microVMs, bridge NAT/firewall, `/healthz` + `/readyz` probes |

---

## Step 1: Start the Unprivileged Control Plane (`master`)

On your control-plane server (or VM/VPS without KVM):

```bash
git clone https://github.com/Rashid2G/compute.git && cd compute
cp .env.example .env && chmod 600 .env
```

> **Security Requirement**: `docker-compose.master.yml` listens on `0.0.0.0:18080` inside the container bridge namespace, so `computed` **refuses to start** if `COMPUTE_ADMIN_PASSWORD` is left at the default `admin`. Generate a strong password (or clear `COMPUTE_ADMIN_PASSWORD=` and set `COMPUTE_ADMIN_SECRET`):

```bash
# Example strong credentials in .env:
# COMPUTE_ADMIN_PASSWORD=<output of `openssl rand -base64 24`>
# COMPUTE_PUBLIC_URL=https://compute.example.com
mkdir -p ./data/master/data/ssh
docker compose -f docker-compose.master.yml up -d
# Or via Makefile:
make up-master
```

Verify control-plane readiness:

```bash
curl -fsS http://127.0.0.1:18080/api/v1/health
curl -fsS http://127.0.0.1:18080/api/v1/ready
```

Look for `"mode": "master"` on `/api/v1/health` and `/api/v1/version`. Until the first worker connects, `/api/v1/ready` returns HTTP `200` with a warning-severity `"workers"` check (`no ready worker nodes connected`).

---

## Step 2: Generate a Worker Enrollment Token

Using the `compute` CLI (or the **Workers -> Enroll Worker** button in the Web Dashboard):

```bash
compute auth login --url https://compute.example.com --username admin
compute worker token create --name worker-01 --pool default
```

The command prints both a ready-to-run **Docker Compose** one-liner (`docker-compose.worker.yml`) and a bare-metal **`compute-worker run`** command.

---

## Step 3: Prepare & Start Each KVM Worker Node

On every KVM host (`x86_64` or `arm64`):

1. **Prepare kernel modules, sysctls, and base images** (`vmlinux`, `ubuntu-24.04.ext4`, SSH key):

   ```bash
   ./scripts/install.sh --worker
   ```

   *(Optionally set `COMPUTE_WORKER_AUTO_INIT_IMAGES=true` if you prefer `compute-worker` to download/build images inside the container at startup.)*

2. **Configure worker environment** (via `.env` or inline env vars):

   ```bash
   export COMPUTE_CONTROL_PLANE=https://compute.example.com
   export COMPUTE_WORKER_TOKEN=<paste-token>
   export COMPUTE_WORKER_NAME=worker-01
   export COMPUTE_POOL_ID=default
   # Optional isolation hardening:
   export COMPUTE_JAILER_ENABLED=true
   ```

3. **Start the worker container**:

   ```bash
   docker compose -f docker-compose.worker.yml up -d
   # Or:
   make up-worker
   ```

4. **Verify worker health and cluster registration**:

   ```bash
   # On the worker host:
   curl -fsS http://127.0.0.1:18081/healthz
   curl -fsS http://127.0.0.1:18081/readyz

   # Pre-flight diagnostics inside worker binary or container:
   docker compose -f docker-compose.worker.yml exec compute-worker compute-worker check

   # From anywhere via CLI:
   compute worker list
   compute doctor
   ```

Once registered, `worker-01` transitions to `ready`, `/readyz` returns HTTP `200`, and sandboxes/jobs schedule onto it transparently.

---

## Step 4: Operations Runbook (Drain, Cordon, Reconcile, Migrate)

- **Cordon a node** (prevent new placements while keeping existing sandboxes running):

  ```bash
  compute worker cordon <worker-id>
  ```

- **Uncordon a node** (restore to `ready` once maintenance completes):

  ```bash
  compute worker uncordon <worker-id>
  ```

- **Drain a node** (pushes `worker.drain` over WebSocket so the worker stops accepting new job assignments and updates `/readyz` to `503 draining`):

  ```bash
  compute worker drain <worker-id>
  ```

- **Migrate sandboxes / workers / pools** (transfers VM disks cleanly via base-image COW seeding and sparse SHA-256 delta sync; running sandboxes pre-copy online, stop briefly for final sync, and restart on the target):

  ```bash
  compute sandbox migrate <name|id> [--worker <id|name>] [--pool <id|name>] [--start=true|false]
  compute worker migrate <worker-id> [--target-worker <id|name>] [--target-pool <id|name>]
  compute pool migrate <pool-id> [--target-pool <id|name>] [--move-workers]
  ```

- **Reconcile worker state** (queries live hypervisor state via `vm.list` to heal drift after network partitions or restarts):

  ```bash
  curl -fsS -X POST -H "Authorization: Bearer <token>" \
    http://127.0.0.1:18080/api/v1/workers/<worker-id>/reconcile
  ```

- **Inspect worker capabilities & resource limits**:

  ```bash
  compute worker info <worker-id>
  ```

- **TLS & Reverse Proxy Notes**:
  - Put Caddy, nginx, or Tailscale Serve in front of `compute-master` (`:18080`) with WebSocket upgrade support enabled for `/api/v1/worker/connect` and `/api/v1/ws`.
  - Set `COMPUTE_TRUSTED_PROXIES` (for accurate client IP rate limiting) and `COMPUTE_PUBLIC_URL=https://...` so worker enrollment hints and `compute sandbox expose` URLs use the public HTTPS origin.
