# Install Compute on a fresh Linux host

Compute supports two streamlined installation paths, both of which start
`computed` **immediately** and bootstrap base images (`vmlinux`,
`ubuntu-24.04.ext4`, optional QEMU cloud image) and the internal SSH key
automatically in the background after the daemon is running:

1. **Native systemd service (recommended — no Docker required)** — installs
   `computed` and `compute` CLI, creates `/var/lib/compute` (system/root) or
   `~/.compute` (non-root user), persists boot-time kernel modules/sysctls,
   installs and enables `computed.service` to start on boot, and starts the
   daemon immediately:

   ```bash
   # One-command installer:
   curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd

   # Or from a local checkout:
   sudo ./scripts/install.sh --systemd --from-source

   # Or directly from an existing `computed` binary:
   sudo computed service install              # loopback (127.0.0.1:18080)
   sudo computed service install --expose     # LAN/Tailscale (0.0.0.0:18080 + generated password)
   computed service install --user-service    # non-root systemd user unit

   # Inspect, follow logs, or uninstall:
   computed service status
   computed service logs -f
   sudo computed service uninstall

   # Verify image bootstrap and host readiness:
   compute setup status --wait
   compute doctor
   ```

   Running `computed` natively under systemd uses `KillMode=process`, so running
   Firecracker microVMs stay alive across daemon restarts and upgrades and are
   re-adopted by PID automatically. Boot-time modules (`/etc/modules-load.d/compute.conf`)
   and sysctls (`/etc/sysctl.d/99-compute.conf`) ensure networking is ready
   automatically after host reboots.

2. **Docker Compose** — runs `computed` (with bundled Firecracker, Jailer,
   QEMU, and Podman) via `docker compose up -d`. **No `.env` file, no host
   `firecracker` binary, and no pre-start image build step are required.**
   (If you prefer to pre-build images before starting containers, run
   `./scripts/install.sh --docker`.)

The default install runs **only the daemon** (`computed`) on the host — there
is no separate init container. Multi-host workers and a separate GUI container
are opt-in profiles.

## Host Dependencies

| Dependency | Details |
| --- | --- |
| OS | Linux, `x86_64` or `arm64` |
| Virtualization | KVM enabled (`/dev/kvm` present; nested virtualization enabled on VM hosts) |
| Kernel | cgroup v2 unified hierarchy (`/sys/fs/cgroup/cgroup.controllers`); `tun`, `bridge`, and `br_netfilter` modules (`vhost_net` optional) |
| Systemd *(native install)* | Standard Linux systemd (`systemctl`); **Docker is not required** |
| Docker *(optional)* | Docker Engine 24+ (**rootful**) with Compose v2.20+ — only needed if you choose the Docker Compose deployment path |
| Firecracker | Installed automatically by `./scripts/install.sh` for native installs (or bundled inside the Docker image) |
| Disk | 10 GB free minimum; base images plus VM disks need additional sparse/disk headroom |
| Memory | 4 GB recommended; sandboxes default to 2 GB RAM and queue when host memory is insufficient |
| Privileges | System service runs as `root` (or privileged host-network container in Docker) to manage `mft3br0`, TAP devices, and `nftables` |

Verify KVM support on your host (especially inside a cloud VM, Proxmox, or VMware guest):

```bash
ls -l /dev/kvm
grep -E 'vmx|svm' /proc/cpuinfo
```

## 1. Native systemd Service (Recommended — No Docker)

Run `computed` directly on Linux as a systemd service that starts automatically on boot, with zero Docker dependency.

### Option A: Single-Script Installer

```bash
# Install binaries, Firecracker, config, boot sysctls/modules, and enable + start computed.service
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd

# Expose beyond loopback immediately (0.0.0.0:18080 + auto-detected LAN/Tailscale URL + generated admin password)
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd --expose
```

### Option B: Build & Install from a Local Checkout

```bash
sudo ./scripts/install.sh --systemd --from-source
# or build and install the systemd service directly:
make build && sudo ./bin/computed service install
```

### Option C: Configure Directly with `computed service` (or `compute setup systemd`)

If you already downloaded or built the `computed` binary:

```bash
# System-wide service (runs as root, starts on boot via multi-user.target)
sudo computed service install

# System-wide service exposed on LAN/Tailscale (auto-generates mode-0600 password in /etc/compute/compute.env)
sudo computed service install --expose

# Control-plane-only master node (no /dev/kvm required)
sudo computed service install --mode master --expose

# Non-root systemd user service (~/.config/systemd/user/computed.service + loginctl enable-linger)
computed service install --user-service --mode master

# Preview rendered unit and planned files without modifying the host
sudo computed service install --dry-run
```

`compute setup systemd` delegates directly to `computed service` (for example, `sudo compute setup systemd --expose` or `compute setup systemd status`).

### What `computed service install` Configures

| Artifact | System Scope (`sudo`) | User Scope (`--user-service`) |
| --- | --- | --- |
| Binary | `/usr/local/bin/computed` (atomically installed) | `~/.local/bin/computed` |
| Systemd Unit | `/etc/systemd/system/computed.service` (`multi-user.target`) | `~/.config/systemd/user/computed.service` (`default.target`) |
| Daemon Config | `/etc/compute/daemon.json` | `~/.compute/daemon.json` |
| Environment / Secrets | `/etc/compute/compute.env` (`chmod 0600`) | `~/.compute/compute.env` (`chmod 0600`) |
| Data Directory | `/var/lib/compute` | `~/.compute` |
| Boot Persistence | `/etc/modules-load.d/compute.conf` & `/etc/sysctl.d/99-compute.conf` | `loginctl enable-linger <user>` |

### Managing the Service

```bash
computed service status            # unit path, boot-enabled state, active state, PID, and /api/v1/health probe
computed service logs -f           # stream journald logs
sudo computed service restart      # restart daemon (KillMode=process keeps running microVMs alive)
sudo computed service stop         # stop daemon
sudo computed service disable      # disable start on boot
sudo computed service enable       # re-enable start on boot
sudo computed service uninstall    # stop, disable, and remove unit (preserves data; add --purge-sysctl to remove boot sysctl/modules files)
```

---

## 2. Docker Compose (Optional Alternative)

If you prefer containerized deployment over a native systemd service, start `computed` via Docker Compose:

```bash
docker compose up -d
```

To pre-build host base images before starting containers (or use `make up`):

```bash
./scripts/install.sh --docker
docker compose up -d
```

What `./scripts/install.sh --docker` does with live progress output:

1. Loads required host kernel modules (`tun`, `bridge`, `br_netfilter`, `vhost_net`, `nf_nat`) and enables `net.ipv4.ip_forward=1` (`./scripts/host-prepare.sh`).
2. Runs read-only host readiness checks (`./scripts/preflight.sh`).
3. Downloads and SHA-256-verifies the pinned Firecracker CI kernel (`./data/images/vmlinux`) via `./scripts/build-kernel.sh`.
4. Generates the internal Ed25519 SSH key at `./data/images/ssh/id_ed25519` and builds the Ubuntu 24.04 ext4 root filesystem (`./data/images/ubuntu-24.04.ext4`) via `./scripts/build-rootfs.sh`.

Then `docker compose up -d` starts `computed` on `127.0.0.1:18080`, configures the `mft3br0` bridge and NAT/forwarding rules, and mounts the **embedded Web Dashboard** on the same `:18080` port.

Watch daemon logs:

```bash
docker compose logs -f computed
```

### Embedded Web UI vs. Optional `compute-gui`

> **Important**: `computed` on `:18080` **already serves** both the REST/WebSocket API and the full embedded Web Dashboard at `http://<host>:18080/`. You do **not** need `compute-gui` to use the Web UI.

`compute-gui` (`:8080`, enabled via `docker compose --profile gui up -d`) is strictly optional and disabled by default — use it only if you want a separate frontend proxy listener on a different port.

### Default Credentials & Post-Installation Access

Right after installation (native systemd or Docker Compose), Compute initializes with the following default credentials, accounts, and endpoints:

| Component | Default Value | Description / Usage |
| --- | --- | --- |
| **Web Dashboard URL** | `http://127.0.0.1:18080/` | Embedded directly in `computed` control plane |
| **Admin Username** | `admin` | Seeded administrator username (`COMPUTE_ADMIN_USERNAME`) |
| **Admin Password** | `admin` | Initial loopback password (`COMPUTE_ADMIN_PASSWORD`) |
| **Admin Email** | `admin@compute.local` | Default administrator contact (`COMPUTE_ADMIN_EMAIL`) |
| **CLI Login** | `compute auth login --username admin --password admin` | Authenticates against `http://127.0.0.1:18080` |
| **Sandbox Guest User** | `compute` | Default guest user (UID 1000) with passwordless `sudo` rights |
| **Sandbox Root User** | `root` | Root account (UID 0); switch via `sudo su -` or `sudo -i` |
| **Sandbox SSH Key** | `/var/lib/compute/images/ssh/id_ed25519` (or `./data/images/ssh/id_ed25519`) | Key pair generated during install; used by `compute sandbox ssh` |
| **Sandbox SSH Password** | *Disabled by default* | Opt-in per sandbox via `--ssh-password <secret>` on creation |
| **Default Guest Image** | `ubuntu-24` | Ubuntu 24.04 LTS (`./data/images/ubuntu-24.04.ext4`) |
| **Default Guest Kernel** | `vmlinux` | Firecracker CI kernel (`./data/images/vmlinux`) |
| **Default Sandbox Specs**| 1 vCPU, 2048 MB RAM, 50 GB disk | Tier `1vcpu` micro (configurable on create) |
| **Sandbox Network Bridge**| `mft3br0` | Subnet `172.16.0.0/16` (or `172.20.0.0/16`), gateway `172.16.0.1` |
| **DNS Proxy** | `127.0.0.1:53` | Embedded DNS server resolving `<sandbox>.vm` domains |

> **Security Guardrail**: The default credentials (`admin` / `admin`) are permitted **only on loopback addresses** (`127.0.0.1` / `localhost`). If you expose Compute over LAN, Tailscale, or the public internet (`COMPUTE_BIND_ADDRESS=0.0.0.0`), `computed` **refuses to start** until you set a secure `COMPUTE_ADMIN_PASSWORD` (or `COMPUTE_ADMIN_SECRET`) in `.env`.


## 3. Configuration & Non-Loopback Access

For **native systemd** installs, expose the daemon beyond loopback in one command:

```bash
sudo computed service install --expose
# or, on an already-installed service:
sudo computed expose --restart
```

For **Docker Compose** installs, out of the box no `.env` file is needed. The daemon binds to loopback (`127.0.0.1:18080`) with default administrator credentials (`admin` / `admin`). To customize settings or expose the API beyond loopback, create `.env`:

```bash
cp .env.example .env
chmod 600 .env
```

### Non-Loopback Bind Credentials (`COMPUTE_BIND_ADDRESS=0.0.0.0`)

> **Startup Trap — Non-Loopback Refusal**: If you set `COMPUTE_BIND_ADDRESS=0.0.0.0` (or any non-loopback IP) **without** overriding the default `COMPUTE_ADMIN_PASSWORD=admin` (or clearing `COMPUTE_ADMIN_PASSWORD=` and setting `COMPUTE_ADMIN_SECRET`), `computed` **refuses to start** with:
> `Refusing to start on non-loopback address ... with default admin password "admin"`.

Copy-paste `.env` snippet for remote/LAN/Tailscale access using a password:

```dotenv
COMPUTE_BIND_ADDRESS=0.0.0.0
COMPUTE_ADMIN_PASSWORD=replace-with-openssl-rand-base64-32
```

Or authenticate via static admin secret instead of a seeded password (you **must** clear `COMPUTE_ADMIN_PASSWORD=` to an empty value so `docker-compose.yml` does not inject the default `admin` password):

```dotenv
COMPUTE_BIND_ADDRESS=0.0.0.0
COMPUTE_ADMIN_PASSWORD=
COMPUTE_ADMIN_SECRET=replace-with-openssl-rand-base64-32
```

> **Healthcheck Host Note**: When binding a **specific non-loopback IP** (e.g. `COMPUTE_BIND_ADDRESS=10.0.0.5`) instead of `0.0.0.0`, also set `COMPUTE_HEALTHCHECK_HOST=10.0.0.5` in `.env` so the Docker Compose healthcheck curls the bound interface rather than `127.0.0.1`.

`.env` is git-ignored; never commit it. See [configuration.md](configuration.md) for every variable.

### Base Images & Rebuilding (`./scripts/install.sh` / `make build-images`)

`./scripts/install.sh` (or `make build-images`) bootstraps the kernel, root filesystem, and internal SSH key under `./data/images` (`COMPUTE_HOST_DATA_DIR/images`) before the daemon starts:

```bash
# Run full host + image setup (idempotent; skips existing verified images):
./scripts/install.sh

# Or bootstrap only the images/SSH key:
./scripts/install.sh --images-only

# Or run the underlying scripts directly:
./scripts/build-kernel.sh ./data/images
./scripts/build-rootfs.sh ./data/images 2048
```

To force a fresh rebuild of `ubuntu-24.04.ext4`:

```bash
./scripts/install.sh --images-only --force
```

On an air-gapped host, supply a local uncompressed ELF kernel with
`COMPUTE_KERNEL_SRC=/path/to/vmlinux` (or `COMPUTE_KERNEL_URL` +
`COMPUTE_KERNEL_SHA256`), or pre-populate `./data/images/` before starting
`docker compose up -d`. The bootstrap is idempotent and reuses existing verified
artifacts.

## 4. Verify

```bash
curl -fsS http://127.0.0.1:18080/api/v1/health
curl -fsS http://127.0.0.1:18080/api/v1/ready | python3 -m json.tool
```

`/api/v1/health` is liveness only. `/api/v1/ready` returns `503` with a
per-check report and remediation when KVM, Firecracker, images, the SSH key,
the database, cgroups, or the sandbox bridge are not usable.

The same report is available through the CLI:

```bash
./bin/compute doctor
# or, from the daemon image:
docker compose exec computed /usr/local/bin/compute doctor
```

Open the embedded Web Dashboard at <http://127.0.0.1:18080/>.

## 5. First Sandbox

Point the CLI at the daemon and log in (if you deployed via Docker Compose without building `./bin/compute` on the host, run `alias compute="docker compose exec computed /usr/local/bin/compute"` first):

```bash
export COMPUTE_DAEMON=127.0.0.1:18080
./bin/compute auth login --username admin --password admin
./bin/compute sandbox create --name demo --image ubuntu-24 --start
./bin/compute sandbox ssh demo -- uname -a
./bin/compute sandbox delete demo
```

When connected via SSH (`compute sandbox ssh demo`), you are logged in as the default guest user `compute` (UID 1000) with passwordless `sudo` privileges (`sudo apt update`, `sudo su -`).

If the host has less than ~2.5 GB of available memory, the default 2 GB
sandbox is placed in the admission queue instead of booting. `compute sandbox
info` prints the queue reason; create a smaller sandbox with `--memory 1024`
or free host memory and run `compute sandbox start demo`.

The host should show `mft3br0` and, while a sandbox runs, `mftap-*` devices.
Sandbox guests receive addresses from the configured NAT subnet.

## 6. Multi-Node Workers, Load Balancing & Live Migration

Single-host installs run sandboxes and jobs locally on `nod_host_local` without needing remote workers. To scale across multiple Linux KVM hosts, enroll `compute-worker` nodes over outbound WebSockets.

### Worker Enrollment & Outbound Tunnel

Workers connect **outbound** via WebSocket RPC and multiplexed TCP tunnels to the control plane — **zero inbound firewall ports are needed on worker hosts**. Control-plane SSH, file sync, exec, process control, and migration disk streaming tunnel back through that connection.

1. Mint an enrollment token on the control plane:

   ```bash
   compute worker token create --name worker-eu-1 --pool gpu-pool
   ```

   **Pool precedence**: When a worker enrolls, its pool resolves in order: `token.pool_id` (if set on the token) -> `--pool` / `COMPUTE_POOL_ID` -> `default`. Missing pools are auto-created on enrollment.

2. Prepare each KVM worker host and start `compute-worker` (`docker-compose.worker.yml` for standalone worker hosts, `docker compose --profile worker` on the same host, or the bare-metal `compute-worker` binary):

   ```bash
   # Docker Compose on a dedicated KVM worker host
   ./scripts/install.sh --worker
   COMPUTE_CONTROL_PLANE=http://<control-plane-host>:18080 \
   COMPUTE_WORKER_TOKEN=<printed-token> \
   COMPUTE_WORKER_NAME=worker-eu-1 \
   COMPUTE_POOL_ID=gpu-pool \
   docker compose -f docker-compose.worker.yml up -d

   # Or standalone binary
   compute-worker run \
     --control-plane http://<control-plane-host>:18080 \
     --token <printed-token> \
     --name worker-eu-1 \
     --pool gpu-pool \
     --max-vcpus 16 --max-memory-mb 32768 --max-disk-mb 204800
   ```

   To run an **unprivileged master-only control plane** (no `/dev/kvm` on the control-plane host), deploy `docker-compose.master.yml` (`COMPUTE_MODE=master`) as documented in [multi-node.md](multi-node.md) and [architecture.md](architecture.md).

   `--name` pins the token to that worker name (without `--name`, the token binds to the first worker that enrolls). The worker may reconnect with the same name and token after restarts, even past the 30-minute enrollment window.

### Node Limits & Configurable Load Balancer

- **Per-node resource allocation limits** (`PATCH /api/v1/workers/:id`): Dynamically cap or adjust `allocated_vcpus`, `allocated_mem_mb`, `allocated_disk_mb`, `pool_id`, `labels`, and `status` (`ready`, `cordoned`, `draining`, `offline`). Updates to `nod_host_local` apply immediately to local admission.
- **Load balancer strategies** (`GET/PUT /api/v1/scheduler/policy`):
  - `least_loaded` *(default)* — scores weighted CPU (`0.35`), RAM (`0.40`), and Disk (`0.25`) headroom.
  - `round_robin` — rotates deterministically across eligible ready nodes.
  - `bin_pack` — packs onto the fullest eligible node first to keep other nodes free.
  - `spread` — chooses the node with the fewest running VMs (tie-breaking on lowest used RAM).
- **Resource accounting & overcommit**:
  - **CPU (soft + hard overcommit)**: `cpu_soft_overcommit_ratio` (default `1.5`) and `cpu_hard_overcommit_ratio` (default `2.0`). Up to the soft ratio, VMs get full cgroup CPU weight (`cpu_share_weight_base=100`); between soft and hard, weights scale proportionally; requests exceeding the hard ceiling are rejected.
  - **RAM (hard guarantee + idle SSD auto-snapshotting)**: `memory_hard_guarantee` (default `true`) prevents RAM overcommit. When `idle_ram_snapshot_enabled=true` and `idle_threshold_seconds` (default `900`) elapses — or on memory pressure when `auto_reclaim_on_pressure=true` — idle non-protected sandboxes are automatically checkpointed to SSD (`status=paused`, `auto_hibernated=true`) to reclaim RAM.
  - **Disk (hard-limit-only)**: `disk_hard_enforcement` (default `true`) enforces `allocated_disk_mb`, `host_reserved_disk_mb` (`2048` MB default), and physical free space. Any disk, RAM, or hard CPU limit violation returns **HTTP `429 Too Many Requests`** with a structured JSON `ResourceLimitError` (`code: "RESOURCE_LIMIT_EXCEEDED"`, `resource`, `limit_type`, `node_id`, `requested`, `available`, `limit`, `suggestion`).

### Live Sandbox & Pool Migration, Bulk Ops & Real-Time UI Sync

- **Sandbox migration** (`POST /api/v1/vms/:id/migrate`): Moves a sandbox (including chunked gzipped disk + snapshot/memory state for paused VMs) to `target_worker_id` or `target_pool_id` (pass `"force": true` to stop, migrate, and restart a running sandbox; rolls back on error).
- **Pool migration** (`POST /api/v1/pools/:id/migrate`): Moves workers (`migrate_workers`) and/or capacity-preflighted sandboxes (`migrate_sandboxes`) out of a pool.
- **Bulk operations**: `POST /api/v1/vms/bulk-create` (`{"items": [...]}`), `POST /api/v1/vms/bulk-clone` (`{"source_id": "...", "names": [...]}` or `{"items": [...]}`), `POST /api/v1/vms/bulk-delete` (`{"ids": [...]}`), and `POST /api/v1/vms/bulk-action` (`{"ids": [...], "action": "start|stop|restart|save-state|snapshot|resume|protect|unprotect|delete"}`) execute across up to 4 concurrent workers per request. Requests are capped at **100 items** (`400` above the cap) and rejected with **`429`** when the backend queue is full.
- **Queued (durable) execution**: send `"async": true` to have the daemon enqueue the work and reply `202 Accepted` with `{"status": "queued", "task_id": "task_...", "requested": N, "queued": M}`. Queued work keeps running to completion even if the browser refreshes or the connection drops. Resolve the outcome with `GET /api/v1/tasks/:task_id` (`status` is `queued`, `completed`, `partial`, or `failed`, plus per-item `succeeded`/`failed`/`warnings`). `bulk-create` and `bulk-clone` default to async; `bulk-delete` and `bulk-action` default to synchronous execution unless `"async": true` is sent.
- **Auto-start failures are reported**: when a sandbox is created but its boot does not finish, `POST /api/v1/vms` still returns `201` with the stopped VM and an `X-Compute-Boot-Warning` header, bulk responses list the item under `warnings`, and a `sandbox.auto_start_failed` event records the reason.
- **Real-time `/api/v1/ws` UI sync**: The embedded Web Dashboard maintains a persistent RBAC-scoped WebSocket connection to `/api/v1/ws`, receiving immediate state snapshots on connect and cluster mutations.

## Optional Profiles

Enable a profile with `--profile <name>`; profiles are additive.

| Profile | Service | Purpose |
| --- | --- | --- |
| `gui` | `compute-gui` | Optional separate GUI proxy on `COMPUTE_GUI_PORT` (default 8080). `computed` on `:18080` already serves the embedded UI. |
| `worker` | `compute-worker` | Multi-host worker agent. Requires `COMPUTE_WORKER_TOKEN` and base images under `COMPUTE_HOST_DATA_DIR/images`. |
| `dev` | `compute-dev` | Reserved for local development overrides. |

### DNS and HTTP Edge

Set `COMPUTE_DOMAIN` and `COMPUTE_DNS_ENABLED=true` to run the authoritative DNS
responder (port 53) and HTTP edge (port 80), for example
`<sandbox>.<username>.<domain>`. Port 53 is frequently owned by
systemd-resolved; delegate the zone or disable DNS if you cannot free it.

### TLS

Leave `COMPUTE_TLS_CERT_FILE`/`COMPUTE_TLS_KEY_FILE` empty and terminate TLS in
a reverse proxy (Caddy, nginx, Traefik) or Tailscale, or set both paths and
mount the certificate files into the container to serve HTTPS directly.

## Standalone Pre-Built Binaries

If you prefer to run the `compute` CLI or `computed` daemon directly without building from source or running inside Docker, download standalone pre-compiled binaries from [GitHub Releases](https://github.com/Rashid2G/compute/releases).

Every release publishes static Linux binaries for both `x86_64` (`amd64`) and `aarch64` (`arm64`), along with a cryptographic `checksums.txt` file.

### Direct Download Links

| Component | Linux `amd64` (`x86_64`) | Linux `arm64` (`aarch64`) |
| :--- | :--- | :--- |
| **`compute` CLI** | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute_0.1.0_linux_amd64.tar.gz) | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute_0.1.0_linux_arm64.tar.gz) |
| **`computed` Daemon** | [Download](https://github.com/Rashid2G/compute/releases/latest/download/computed_0.1.0_linux_amd64.tar.gz) | [Download](https://github.com/Rashid2G/compute/releases/latest/download/computed_0.1.0_linux_arm64.tar.gz) |
| **`compute-worker`** | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute-worker_0.1.0_linux_amd64.tar.gz) | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute-worker_0.1.0_linux_arm64.tar.gz) |
| **Complete Suite** | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute-suite_0.1.0_linux_amd64.tar.gz) | [Download](https://github.com/Rashid2G/compute/releases/latest/download/compute-suite_0.1.0_linux_arm64.tar.gz) |

### Install the `compute` CLI

```bash
# Download and unpack CLI to /usr/local/bin
curl -fsSL https://github.com/Rashid2G/compute/releases/latest/download/compute_0.1.0_linux_amd64.tar.gz | sudo tar -xz -C /usr/local/bin
compute --version
```

### Verifying Checksums

```bash
curl -fsSLO https://github.com/Rashid2G/compute/releases/latest/download/checksums.txt
curl -fsSLO https://github.com/Rashid2G/compute/releases/latest/download/compute_0.1.0_linux_amd64.tar.gz
sha256sum --check --ignore-missing checksums.txt
```

## Upgrade

### Native systemd Install

From source:

```bash
git pull
make build-ui && make build && sudo ./bin/computed service install
```

Or re-run the single-script installer:

```bash
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --systemd
```

Existing `/etc/compute/daemon.json`, `/etc/compute/compute.env`, and `/var/lib/compute` data are preserved. The binary is replaced atomically and `computed.service` runs with `KillMode=process`, so running Firecracker microVMs stay alive across daemon upgrades and are re-adopted by PID when `computed` restarts.

### Docker Compose Install

Source installs build the image locally:

```bash
git pull
docker compose build
docker compose up -d
```

If you use published images, bump `COMPUTE_VERSION` in `.env` to the new
release tag, then run `docker compose pull` before `docker compose up -d`.

The data volume (`COMPUTE_HOST_DATA_DIR`, default `./data`) and database are
preserved. A Docker restart replaces the container's PID namespace, so the
Firecracker processes die with the daemon: on startup the control plane marks
those sandboxes `stopped` and restarts the ones with `desired_running=true`.
Before exiting, the daemon asks running guests to `sync` their disks so writes
are not lost and the filesystems stay consistent. Expect running sandboxes to
reboot once; their disks and data survive.

## Backup

Stop the daemon and sandboxes first so the SQLite database and VM disks are
consistent, then archive the data directory. VM disks are sparse 50 GB files:
`--sparse` keeps the archive small instead of copying tens of gigabytes of holes.

```bash
# Native systemd install:
compute sandbox stop '*' || true   # quoted: the CLI expands the glob
sudo computed service stop
sudo tar --sparse -C /var/lib/compute -czf compute-backup-$(date +%F).tar.gz .
sudo computed service start

# Docker Compose install:
./bin/compute sandbox stop '*' || true
docker compose stop computed
sudo tar --sparse -C ./data -czf compute-backup-$(date +%F).tar.gz .
docker compose start computed
```

The archive contains the SQLite database, base images, VM disks, and the
internal SSH key. Store it encrypted; the SSH key grants access to sandboxes.
On a typical host, a full archive of a small install is roughly 500 MB and takes
several minutes, mostly gzip on the multi-gigabyte images.

If you only need the control-plane state (no VM disks), back up
`/var/lib/compute/data/state.db`, `/var/lib/compute/data/master.key`, and `/var/lib/compute/images/ssh/` (or `./data/...` in Compose).

## Uninstall

### Native systemd Install

```bash
# Stop, disable on boot, and remove computed.service (preserves /var/lib/compute and /etc/compute)
sudo computed service uninstall --purge-sysctl

# Optionally remove binaries, config, and data (irreversible)
sudo rm -f /usr/local/bin/computed /usr/local/bin/compute /usr/local/bin/compute-worker /usr/local/bin/compute-agent
sudo rm -rf /etc/compute /var/lib/compute
```

For a user-scope service: `computed service uninstall --user-service`.

### Docker Compose Install

```bash
docker compose --profile gui --profile worker down
# remove containers, network state and volumes created by this project
docker compose down -v
# optionally remove the host data directory (irreversible)
sudo rm -rf ./data
```

The host bridge (`mft3br0`) and currently loaded kernel modules are not torn down automatically.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| Daemon refuses startup on `0.0.0.0` | Set a non-default `COMPUTE_ADMIN_PASSWORD` in `.env`, or set `COMPUTE_ADMIN_PASSWORD=` (empty) with `COMPUTE_ADMIN_SECRET=...`. |
| Startup preflight fails with missing `kernel`, `rootfs`, or `ssh_key` | Run `./scripts/install.sh` (or `make build-images` / `make up`) on the host to download `vmlinux`, build `ubuntu-24.04.ext4`, and generate `./data/images/ssh/id_ed25519`, then run `docker compose up -d`. |
| Readiness fails with `kernel`/`rootfs` | Check `COMPUTE_HOST_DATA_DIR/images`, re-run `./scripts/install.sh --images-only --force`, and confirm the image files are valid ELF/ext4. |
| Readiness fails with `kvm` | Enable virtualization/nested KVM on the host and ensure `/dev/kvm` is passed through (`chmod 666 /dev/kvm` on the host if needed). |
| `host_network` readiness failure | `computed` must keep `network_mode: host` and set `COMPUTE_HOST_NETWORK=1`; bridge-mode networking hides the bridge/TAPs from the host. `docker run` users need the same flag. |
| `bridge` readiness failure | The daemon creates `mft3br0`; check `docker compose logs computed` for NET_ADMIN or permission errors, and run `scripts/host-prepare.sh`. |
| Healthcheck fails with specific `COMPUTE_BIND_ADDRESS` | Set `COMPUTE_HEALTHCHECK_HOST` in `.env` to match `COMPUTE_BIND_ADDRESS`. |
| Port 18080/80/53 already in use | Change `COMPUTE_API_PORT` in `.env`, or stop the conflicting service (systemd-resolved for 53). |
| Login fails right after install | Default loopback credentials are `admin` / `admin`; override `COMPUTE_ADMIN_PASSWORD` in `.env` and restart `computed` when needed. |
| SSH connection refused / terminal dial failed | Inspect `./data/vms/<sandbox_id>/firecracker.log` to check whether the guest kernel booted and `sshd` started. Verify `./data/images/ssh/id_ed25519` exists with `0600` permissions. |

### Key Filesystem Paths for Investigation & Debugging

When troubleshooting a live deployment, inspecting the host data directory (`./data` by default in Compose, mapped to `/var/lib/compute`) provides immediate insight into hypervisor, guest, and control-plane state:

| Path | Purpose & Diagnostic Use |
| --- | --- |
| `./data/vms/<sandbox_id>/firecracker.log` | **Hypervisor & guest console output:** Contains kernel boot messages, systemd startup logs, and guest console errors. Check this first if a sandbox fails to boot or refuses SSH connections. |
| `./data/vms/<sandbox_id>/firecracker.sock` | **Firecracker API socket:** Exists while the microVM process is alive. If missing for a running sandbox, the process terminated unexpectedly. |
| `./data/vms/<sandbox_id>/rootfs.ext4` | **Persistent VM root disk:** Check integrity with `e2fsck -f` or mount locally read-only (`mount -o loop,ro ...`) to inspect guest `/var/log` or SSH host keys. |
| `./data/vms/<sandbox_id>/snapshot.state` | **MicroVM CPU/device snapshot state:** Present for paused, snapshotted, or auto-hibernated sandboxes. |
| `./data/data/state.db` | **Primary state database:** Inspect with `sqlite3 ./data/data/state.db "SELECT id, name, status, ip_address, error FROM vms;"` (migrates legacy `compute.db` automatically). |
| `./data/images/ssh/id_ed25519` | **Internal daemon SSH key:** Must have strict `0600` permissions. Used for web terminal proxying and `compute sandbox ssh`. |
| `/sys/fs/cgroup/compute/<sandbox_id>/` | **Resource limits & OOM checks:** Inspect `memory.current` vs `memory.max` to determine if a guest was terminated due to host cgroup OOM. |
| `~/.compute/config.json` | **CLI configuration:** Local credentials and active API token for the `compute` CLI. |

For the complete storage reference across multi-node clusters and master mode, see [Key Paths for Debugging and Investigation in configuration.md](configuration.md#key-paths-for-debugging-and-investigation).

