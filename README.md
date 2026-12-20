# Compute v0.1.0 — Self-Hosted Firecracker MicroVM Platform

Compute is an open-source, self-hosted platform for running hardware-isolated **Firecracker microVM sandboxes** and **distributed compute jobs** on Linux hosts with `/dev/kvm`.

- **Sub-Second MicroVMs**: Boot, clone, pause/resume live memory (`save-state`), snapshot templates, stream terminals/exec, run build commands, and serve guest HTTP ports at their own origin (subdomain or dedicated port) so redirects, cookies and SPAs just work.
- **Multi-Node Workers & Load Balancing**: Enroll remote `compute-worker` nodes over outbound WebSocket RPC/TCP tunnels (zero inbound worker ports) with configurable placement (`least_loaded`, `round_robin`, `bin_pack`, `spread`).
- **Live Migration & Bulk Operations**: Migrate sandboxes and entire pools across workers (`POST /api/v1/vms/:id/migrate`, `POST /api/v1/pools/:id/migrate`) and run single-request bulk actions/deletes.
- **Resource Management**: Hard disk ceilings, soft + hard CPU overcommit weights, RAM hard guarantees with idle SSD auto-hibernation (`auto_hibernated`), and HTTP 429 `ResourceLimitError` admission responses.
- **Unified Control Plane & Persistent WS UI**: Single `computed` binary embeds the Web Dashboard on `:18080` synced in real time over `/api/v1/ws`, alongside the `compute` CLI, REST API, and TypeScript/Python SDKs.

---

## Quickstart

### Single-Script Native Install (Recommended — No Docker Required)

Requires Linux (`x86_64` or `arm64`) with `/dev/kvm` (or Podman for container sandboxes).

One command installs `computed` (daemon), `compute` (CLI), and Firecracker, applies and persists kernel modules/sysctls across reboots, enables and starts `computed.service` on boot, and prints the Web Dashboard URL and credentials (data lands in `/var/lib/compute` for system installs or `~/.compute` for non-root user installs, and base images bootstrap automatically in the background):

```bash
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
```

Or from a local git checkout (build from source, install, enable on boot, and start):

```bash
sudo ./scripts/install.sh --systemd --from-source
# or:
make build && sudo ./bin/computed service install
```

Already have `computed` installed? Manage the systemd service directly without Docker:

```bash
sudo computed service install              # install, enable on boot, and start computed.service
sudo computed service install --expose     # bind 0.0.0.0:18080 with generated admin password
computed service install --user-service    # non-root systemd user service (e.g. master mode)
computed service status                    # check boot startup, active state, and /api/v1/health
computed service logs -f                   # tail journald logs
sudo computed service uninstall            # stop, disable, and remove the unit (keeps data)
```

Watch background base-image installation and verify readiness:

```bash
compute setup status --wait
compute doctor
```

### Docker Compose (Optional Alternative)

Requires a local git checkout on Linux (`x86_64` or `arm64`) with `/dev/kvm`, cgroup v2, and rootful Docker Engine 24+ / Compose v2.20+. Firecracker and Jailer are bundled inside the daemon container.

1. **Build and start the daemon locally** (GHCR container images are optional and not auto-published yet; `computed` bootstraps `vmlinux`, `ubuntu-24.04.ext4`, and the internal SSH key automatically in the background after startup):

   ```bash
   docker compose up -d --build
   ```

   *(To pre-build base images before starting containers, run `./scripts/install.sh --docker`.)*

2. **Watch setup & verify readiness**:

   ```bash
   curl -fsS http://127.0.0.1:18080/api/v1/health
   curl -fsS http://127.0.0.1:18080/api/v1/setup/status
   curl -fsS http://127.0.0.1:18080/api/v1/ready
   ```

   Port `:18080` serves **both** the REST/WebSocket API and the embedded Web Dashboard (`http://127.0.0.1:18080/`, default loopback login `admin` / `admin`). The standalone `compute-gui` service (`:8080`) is strictly optional and disabled by default.

3. **Configure `.env` before exposing beyond loopback**:

   ```bash
   cp .env.example .env && chmod 600 .env
   ```

   > **Important**: Setting `COMPUTE_BIND_ADDRESS=0.0.0.0` (or any non-loopback IP) without changing `COMPUTE_ADMIN_PASSWORD` from `admin` (or clearing `COMPUTE_ADMIN_PASSWORD=` and setting `COMPUTE_ADMIN_SECRET`) causes `computed` to refuse startup. See [docs/install.md](docs/install.md).

### Default Credentials & Quickstart Settings

After quick installation, the following defaults are active immediately on loopback:

| Component | Default Value | Notes |
| --- | --- | --- |
| **Web Dashboard** | `http://127.0.0.1:18080/` | Embedded directly in `computed` (no extra container) |
| **Admin Username** | `admin` | Default administrator account (`COMPUTE_ADMIN_USERNAME`) |
| **Admin Password** | `admin` | Initial loopback password (`COMPUTE_ADMIN_PASSWORD`) |
| **Admin Email** | `admin@compute.local` | Default administrator email (`COMPUTE_ADMIN_EMAIL`) |
| **CLI Login** | `compute auth login --username admin --password admin` | Authenticates against `http://127.0.0.1:18080` |
| **Sandbox Guest User** | `compute` | Non-root guest user (UID 1000) with passwordless `sudo` |
| **Sandbox Root User** | `root` | Root account (UID 0); switch via `sudo su -` |
| **Sandbox SSH Key** | `/var/lib/compute/images/ssh/id_ed25519` (systemd) · `./data/images/ssh/id_ed25519` (Docker) | Key pair generated during install; used by `compute sandbox ssh` |
| **Sandbox SSH Password** | *Disabled by default* | Opt-in per sandbox via `--ssh-password <secret>` on creation |
| **Default Image / Kernel** | `ubuntu-24` / `vmlinux` | Ubuntu 24.04 LTS (`ubuntu-24.04.ext4` under the data dir `images/`) |
| **Default VM Resources** | 1 vCPU, 2048 MB RAM, 50 GB disk | Tier `1vcpu` micro (customizable via CLI or Web UI) |

---

## CLI Install & Building from Source

**Pre-built `compute` CLI or full suite** (Linux `amd64` / `arm64`, see [GitHub Releases](https://github.com/Rashid2G/compute/releases)):

```bash
# CLI only:
curl -fsSL https://github.com/Rashid2G/compute/releases/download/v0.1.0/compute_0.1.0_linux_amd64.tar.gz | sudo tar -xz -C /usr/local/bin
compute --version

# Full Linux suite (compute, computed, compute-worker, compute-agent, compute-bench):
curl -fsSL https://github.com/Rashid2G/compute/releases/download/v0.1.0/compute-suite_0.1.0_linux_amd64.tar.gz | sudo tar -xz -C /usr/local/bin
```

**Build from source** (requires Go 1.26+ and Node.js 20+):

```bash
cd web && npm ci && cd ..
make build-ui && make build
```

Run `make vet`, `make test`, and `make test-web` to verify local builds (see `make help` for image and systemd targets).

---

## Multi-Node Workers (Zero Inbound Ports)

Add remote Linux KVM worker nodes with **zero git checkout on the worker** using the one-line invite flow (workers connect outbound over WebSocket RPC/TCP tunnels — zero inbound worker ports required):

```bash
# 1. On control plane (CLI or GUI "Add Worker"):
compute node invite --wait
# Optional: auto-enable private Tailscale Serve for the control plane:
compute node invite --tailscale --wait

# 2. On each target Linux KVM machine, paste the printed one-liner:
curl -fsSL "https://<control-plane>/join/install.sh?token=..." | sudo sh
```

Prefer Docker Compose on worker hosts? See the optional `docker-compose.worker.yml` workflow (requires a git checkout) in [docs/multi-node.md](docs/multi-node.md). The older `compute worker token create` command is kept for backward compatibility (legacy/deprecated).

See [docs/multi-node.md](docs/multi-node.md) and [docs/architecture.md](docs/architecture.md).

---

## Security Architecture & Hardening

Compute is engineered with multi-tenant defense-in-depth from the hypervisor to the control plane:

- **KVM Virtualization & Firecracker Jailer**: Dedicated kernel and unprivileged `chroot`/namespace isolation with deterministic per-VM UID/GIDs and detached process lifecycles.
- **Isolated Image Builds**: Custom image builds run exclusively within ephemeral microVM sandboxes (host chroot and Docker daemon builds removed).
- **Default Egress Firewall**: Outbound guest traffic filtering blocks Cloud IMDS (`169.254.0.0/16`), RFC1918 subnets, CGNAT, loopback, and daemon ports, alongside per-VM `no-internet` isolation.
- **Encryption at Rest**: AES-256-GCM envelope encryption protects stored secrets (`master.key`) alongside SHA-256 hashed API/worker tokens.
- **Hardened HTTP API & WebSockets**: Server header/idle timeouts, `0660` Unix control sockets, 4 MiB / 512 MiB request body limits (HTTP 413), session-bound CSRF validation (`X-CSRF-Token`), strict cross-origin WebSocket protection, trusted-proxy-aware per-IP rate limiting (HTTP 429), and dial-time webhook SSRF prevention.

For comprehensive details and production checklists, see [SECURITY.md](SECURITY.md).

---

## Documentation

- **Live Operator Manual & API Site**: [https://rashid2g.github.io/compute/](https://rashid2g.github.io/compute/)
- **Architecture & Engineering Decisions**: [docs/architecture.md](docs/architecture.md)
- **Multi-Node Master + Worker Guide**: [docs/multi-node.md](docs/multi-node.md)
- **Host Installation & Upgrade Guide**: [docs/install.md](docs/install.md)
- **Configuration Reference**: [docs/configuration.md](docs/configuration.md)
- **DNS & SSH Routing**: [docs/dns-ssh.md](docs/dns-ssh.md) · [docs/domain-options.md](docs/domain-options.md)
- **Security & Contributing**: [SECURITY.md](SECURITY.md) · [CONTRIBUTING.md](CONTRIBUTING.md)

---

## License

Compute is open-source software licensed under the [MIT License](LICENSE).
