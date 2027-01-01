# Compute — Self-Hosted MicroVM & Container Sandbox Platform

Compute is a clean-slate, Kubernetes-inspired sandbox platform built for **owned infrastructure**. It runs effortlessly on a personal laptop, desktop, or homelab server and scales seamlessly to remote servers or spare machines over LAN, NAT, or Tailscale — with zero external database dependencies (static Go binaries + embedded SQLite WAL).

- **CLI-First, Web GUI Included**: The `compute` CLI is the primary interface for managing every resource. The embedded React Web Dashboard served by `computed` on `:8080` is a zero-config bonus on top.
- **Servers AND Personal Devices**: Starts locally in `--mode all-in-one` (default) with an embedded node engine. Add spare laptops, mini-PCs, or cloud VMs by enrolling `compute-worker` with a single join token over an outbound `yamux`-over-WebSocket tunnel (zero inbound worker ports).
- **Three Unified Runtimes**: Run hardware-isolated **Firecracker** microVMs, full **QEMU/KVM** virtual machines, and rootful **Podman** containers through one declarative `Sandbox` API and `cri.Runtime` interface.
- **Zero-Config Networking & Storage**: Pure `netlink` + atomic `nftables` firewalling, WireGuard mesh overlays with endpoint roaming, scoped per-bridge DNS, content-addressed SHA-256 artifacts, and persistent `local-ext4` volumes.

---

## Executables & System Map

| Executable | Role | Description |
| --- | --- | --- |
| **`compute`** | Primary CLI | Works on Linux, macOS, and Windows. Manages clusters, sandboxes, nodes, networks, volumes, jobs, artifacts, migrations, ingress routes, port-forwards, auth, and host diagnostics. |
| **`computed`** | Control Plane + Web GUI | Control-plane daemon serving REST/WS APIs, the embedded Web Dashboard on `:8080`, Prometheus `/metrics`, `/api/v1/nodelink`, `/api/v1/join/install.sh`, and `/api/v1/downloads/*`. Runs in `--mode all-in-one` (default; embeds `nodeagent` via in-process pipe) or `--mode control-plane` (zero KVM/host privileges). |
| **`compute-worker`** | Worker Node Daemon | Standalone node daemon running `nodeagent` + CRI (`firecracker`, `qemu`, `podman`) + CNI (`netlink`/`nftables`/WireGuard/bridge DNS) + CSI (`ArtifactCache` + `local-ext4`) + `HostJanitor`. Connects outbound to `computed` via `yamux`-over-WebSocket using a join token. |
| **`compute-agent`** | In-Guest Agent | Static Linux binary running inside Firecracker and QEMU VMs over `virtio-vsock` port `1024` (with optional TCP fallback). Powers `exec`, binary streaming, PTY `console` + resize, user credential drop, PID 1 zombie reaping, and graceful shutdown. |
| **`compute-bench`** | Benchmark Tool | Concurrent sandbox lifecycle benchmark suite. |
| **`compute-typegen`** | Codegen Tool | Build-time generator syncing `pkg/model` and `pkg/api` Go types to `web/src/lib/types.generated.ts`. |

---

## Quickstart

### 1. Install on Your Machine (All-in-One)

Supports **Ubuntu (22.04/24.04+)**, **Debian (12/13)**, **Fedora (41–45)**, **Arch Linux**, and **Rocky Linux 9 / AlmaLinux 9 / RHEL 9** on `x86_64` and `arm64`:

```bash
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
```

Or from a local git checkout:

```bash
sudo ./scripts/install.sh --from-source --systemd
```

The installer sets up `computed`, `compute`, `compute-worker`, `compute-agent`, runtimes (Firecracker `v1.17.0`, QEMU, Podman), kernel modules/sysctls, VM base images (`vmlinux`, `rootfs.ext4`, `qemu.qcow2`), and `computed.service` on `:8080`.

### 2. Verify Health & Run a Sandbox

```bash
compute cluster doctor
compute status

# Create and run a Firecracker microVM (default runtime)
compute sandbox create --name dev --runtime firecracker --milli-vcpu 1000 --memory-mb 512
compute sandbox list
compute sandbox exec <sandbox-id> -- uname -a
compute sandbox console <sandbox-id>

# Or run a QEMU VM or Podman container using the exact same API
compute sandbox create --name vm-box --runtime qemu
compute sandbox create --name ctr-box --runtime podman --image docker.io/library/alpine:3.20
```

Open **`http://127.0.0.1:8080/`** in your browser for the embedded Web Dashboard (configured with the admin credentials written to `/etc/compute/compute.env`).

### 3. Add a Remote Worker (Laptop, Homelab, or Cloud Server)

Generate a join token on the control plane:

```bash
compute cluster token create --name laptop-worker --pool default
```

On the remote Linux machine (no inbound firewall ports required):

```bash
# Fresh host (installs worker dependencies + compute-worker.service and joins):
curl -fsSL http://<control-plane>:8080/api/v1/join/install.sh | sudo COMPUTE_NODE_TOKEN="<token>" bash -s -- --role worker --server http://<control-plane>:8080

# Or if Compute is already installed on the host:
sudo compute cluster join http://<control-plane>:8080 --token "<token>"
```

See [docs/install.md](docs/install.md) for all roles (`all-in-one`, `control-plane`, `worker`, `cli`), flags, and manual per-distro instructions.

---

## Documentation Handbook

Start at the **[Documentation Index](docs/README.md)** or jump straight to a guide:

- **[Installation Guide](docs/install.md)** — Automated `scripts/install.sh` + manual instructions for Ubuntu, Debian, Fedora, Arch, and Rocky/Alma/RHEL 9.
- **[Architecture](docs/architecture.md)** — Executables, declarative resource model, subsystem boundaries, and data flow.
- **[CLI Reference](docs/cli-reference.md)** — Complete reference for every `compute` command, alias, flag, and environment variable.
- **[Runtimes](docs/runtimes.md)** — Firecracker, QEMU, and Podman capabilities, default images, cgroup v2 isolation, and `compute-agent`.
- **[Multi-Node Clusters](docs/multi-node.md)** — Joining workers, node pools, leases, WireGuard roaming, and migrations.
- **[Networking & Ingress](docs/networking-and-ingress.md)** — Subnets, `nftables` egress policy, scoped bridge DNS, ingress routes, and port-forwards.
- **[Storage & Artifacts](docs/storage-and-artifacts.md)** — Content-addressed artifacts, `ArtifactCache`, and `local-ext4` volumes/snapshots.
- **[Configuration](docs/configuration.md)** — Daemon, worker, and CLI configuration files and environment variables.
- **[Web GUI](docs/web-gui.md)** — Using the embedded dashboard on `:8080`.
- **[API Reference](docs/api-reference.md)** — REST/WebSocket endpoints, watch streams, and `/metrics`.
- **[Security & Troubleshooting](docs/security-and-troubleshooting.md)** — Hardening, SELinux, firewalling, `compute cluster doctor`, and recovery.

---

## Development

```bash
make build          # Build compute, computed, compute-worker, compute-bench, compute-agent
make build-ui       # Build React/Vite dashboard into internal/gui/assets/
make test           # Run Go unit and integration tests
make test-race      # Run Go tests with -race (matching CI)
make test-web       # Typecheck and test the Web UI
make typegen        # Regenerate web/src/lib/types.generated.ts
```

For repository conventions and contribution workflow, see [AGENTS.md](AGENTS.md).
