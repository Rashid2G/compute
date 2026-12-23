# Multi-Node Setup: Exposing Compute & Inviting Worker Nodes

You can invite remote worker nodes to **either** an all-in-one instance on your own machine **or** a dedicated unprivileged control plane (`compute-master`).

Workers connect **outbound** to the control plane over WebSocket (`ws://` or `wss://`), so worker hosts need **zero open inbound firewall ports**.

---

## Quickest Path: Expose a Local Instance & Invite Nodes

By default, a fresh Compute install binds to `127.0.0.1:18080` (loopback-only) with the default `admin / admin` login so nothing is exposed accidentally. To invite remote nodes on your LAN or Tailscale network:

1. **Install already exposed as a systemd service** (fresh machine — no Docker required):

   ```bash
   curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd --expose
   ```

   Or **configure/expose an existing local install** in one command:

   ```bash
   sudo computed service install --expose   # installs/enables systemd service + exposes on 0.0.0.0:18080
   # or if computed.service is already installed:
   sudo computed expose --restart
   ```

   Both commands bind to `0.0.0.0:18080`, auto-detect your Tailscale or LAN IP for `public_url`, and generate a strong random `COMPUTE_ADMIN_PASSWORD` in `/etc/compute/compute.env` (`chmod 600`) if you are still on the default `admin` password.

2. **Create a one-line node invite** (CLI or **Add Worker** in the Web Dashboard):

   ```bash
   compute node invite --wait
   # Or auto-enable private Tailscale Serve for the control plane:
   compute node invite --tailscale --wait
   ```

   The generated command embeds your reachable control-plane URL (or pass `--control-plane http://<ip>:18080` to override). On the target Linux machine (zero git checkout needed), paste the printed `curl ... /join/install.sh | sudo sh` one-liner.

---

## Decoupled Master & KVM Workers (Native systemd or Docker Compose)

Run a control-plane-only master (`--mode master`, no `/dev/kvm` required) natively via systemd **or** via `docker-compose.master.yml`, and expand compute capacity horizontally across any number of Linux `/dev/kvm` worker machines.

### Native systemd Master (No Docker)

```bash
# Single-script install in master mode:
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd --mode master --expose

# Or directly from an existing computed binary (system-wide or rootless user service):
sudo computed service install --mode master --expose
computed service install --user-service --mode master --expose
```

### Docker Compose Master (Optional)

Requires a local git checkout (`docker-compose.master.yml`) — see **Step 1** below.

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

## Step 2: Invite a Worker Node (Recommended)

Use the zero-checkout invite flow from the CLI or **Add Worker** in the Web Dashboard:

```bash
compute auth login --url https://compute.example.com --username admin
compute node invite --wait
# Optional: auto-enable private Tailscale Serve on the control plane:
compute node invite --tailscale --wait
```

Paste the printed `curl -fsSL <control-plane>/join/install.sh | sudo COMPUTE_JOIN_TOKEN=<token> sh -s -- --control-plane <control-plane>` one-liner on each target Linux machine.

Once the worker is connected, provision host runtimes and base images directly from the control plane:

```bash
compute node setup <node> --runtimes firecracker,qemu,podman --base-images --wait
```

> **Legacy / Deprecated**: `compute worker token create --name worker-01 --pool default` is kept only for backward compatibility with older scripts and prints manual Docker Compose / `compute-worker run` commands.

---

## Step 3: Optional Docker Compose Worker (Requires Git Checkout)

If you prefer running `compute-worker` in Docker instead of the zero-checkout `/join/install.sh` flow, clone the repository on each KVM host (`x86_64` or `arm64`):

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
