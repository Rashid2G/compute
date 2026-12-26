# Installation Guide

Compute supports **Ubuntu (22.04/24.04+)**, **Debian (12/13)**, **Fedora (41–45)**, **Arch Linux**, and **Rocky Linux 9 / AlmaLinux 9 / RHEL 9** on `x86_64` (`amd64`) and `aarch64` (`arm64`).

The `compute` CLI also runs on macOS and Windows to manage remote clusters.

---

## Option 1: Automated Single-Script Installer (`scripts/install.sh`)

`scripts/install.sh` detects your Linux distribution, installs OS dependencies, installs Firecracker `v1.17.0` (with SHA-256 verification), loads kernel modules & sysctls, builds or downloads Compute binaries, prepares VM base images (`vmlinux`, `rootfs.ext4`, `qemu.qcow2`), writes mode-`0600` environment files, and enables/starts systemd units.

### All-in-One (Default — Personal Machine / Single Server)

Installs `computed` (embedded `nodeagent` + Web GUI on `:8080`), `compute`, `compute-worker`, `compute-agent`, Firecracker, QEMU, Podman, kernel/sysctl prep, base images, and `computed.service`:

```bash
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
```

To bind `:8080` beyond loopback with a generated strong admin password:

```bash
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --expose
```

From a local git checkout:

```bash
sudo ./scripts/install.sh --from-source --systemd
```

### Control Plane Only (Zero KVM / Host Privileges)

Installs `computed --mode control-plane`, `compute`, and `computed.service` without KVM, QEMU, Firecracker, Podman, or VM images:

```bash
sudo ./scripts/install.sh --role control-plane --expose --from-source
```

### Standalone Worker Node

Installs `compute-worker`, `compute`, `compute-agent`, runtime dependencies, kernel/sysctl prep, base images, and `compute-worker.service` connected outbound to your control plane:

```bash
# Preferred: served directly by your running control plane
curl -fsSL http://<control-plane>:8080/api/v1/join/install.sh | \
  sudo COMPUTE_NODE_TOKEN="<token>" bash -s -- --role worker --server http://<control-plane>:8080

# Or using a local checkout:
sudo COMPUTE_NODE_TOKEN="<token>" ./scripts/install.sh \
  --role worker \
  --server http://<control-plane>:8080 \
  --from-source
```

### CLI Only (Rootless Supported)

Installs only the `compute` CLI binary:

```bash
# System-wide (/usr/local/bin)
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash -s -- --role cli

# Rootless user install (~/.local/bin, ~/.compute)
curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | bash -s -- --role cli --user
```

### Common Installer Flags

| Flag | Description |
| --- | --- |
| `--role <role>` | `all-in-one` (default), `control-plane`, `worker`, or `cli`. |
| `--system` / `--user` | System-wide (`/usr/local/bin`, `/var/lib/compute`, `/etc/compute`) or user install (`~/.local/bin`, `~/.compute`). |
| `--systemd` / `--no-systemd` | Enable/disable systemd unit setup (auto-detected by default). |
| `--server <url>` | Control-plane URL for `--role worker` (env: `COMPUTE_SERVER_URL`). |
| `--token <token>` | Node enrollment token for `--role worker` (env: `COMPUTE_NODE_TOKEN`). |
| `--node-name <name>` | Human-readable worker node name (env: `COMPUTE_NODE_NAME`). |
| `--pool <pool>` | Worker node pool ID (default: `default`; env: `COMPUTE_NODE_POOL`). |
| `--wireguard-endpoint <ep>` | Advertised WireGuard UDP endpoint `host:port` (env: `COMPUTE_WIREGUARD_ENDPOINT`). |
| `--labels <k=v,...>` | Comma-separated worker labels (env: `COMPUTE_NODE_LABELS`). |
| `--listen <addr>` | Control-plane listen address (default: `127.0.0.1:8080`, or `0.0.0.0:8080` with `--expose`). |
| `--expose` | Expose control-plane API & Web UI on `0.0.0.0:8080` with a strong admin password. |
| `--admin-password <pw>` | Initial admin password (saved to `0600` `/etc/compute/compute.env`). |
| `--binary-dir <dir>` | Install prebuilt binaries from a local directory. |
| `--from-source` | Build binaries from the current git checkout (`make build`). |
| `--no-deps` | Skip automatic OS package installation. |
| `--skip-firecracker` | Skip downloading Firecracker and Jailer binaries. |
| `--skip-qemu` | Skip QEMU OS packages and `qemu.qcow2` generation. |
| `--skip-podman` | Skip Podman OS packages and registry shortname configuration. |
| `--skip-images` | Skip VM base image preparation (`compute cluster images`). |
| `--skip-host-prepare` | Skip kernel module loading and sysctl persistence. |
| `--no-start` | Install and configure without starting services immediately. |

---

## Option 2: Manual Step-by-Step Installation (Per Distro)

Follow these steps if you prefer to inspect and run every host change manually.

### Step 1: Install OS Dependencies

#### Ubuntu (22.04 / 24.04+) & Debian (12 / 13)

```bash
sudo apt-get update
# x86_64:
sudo apt-get install -y \
  ca-certificates curl tar iproute2 nftables e2fsprogs openssh-client wireguard-tools \
  qemu-system-x86 qemu-utils \
  podman uidmap slirp4netns

# On aarch64, replace qemu-system-x86 with qemu-system-arm.
```

Configure Podman unqualified shortname resolution (so short image names resolve cleanly to `docker.io`):

```bash
sudo mkdir -p /etc/containers/registries.conf.d
sudo tee /etc/containers/registries.conf.d/99-compute-shortnames.conf >/dev/null <<'EOF'
unqualified-search-registries = ["docker.io"]
EOF
```

#### Fedora (41–45)

```bash
sudo dnf install -y \
  ca-certificates curl tar iproute nftables e2fsprogs openssh-clients wireguard-tools \
  podman

# x86_64:
sudo dnf install -y qemu-system-x86-core qemu-img
# aarch64:
sudo dnf install -y qemu-system-aarch64-core qemu-img
```

#### Rocky Linux 9 / AlmaLinux 9 / RHEL 9

```bash
sudo dnf install -y epel-release
sudo dnf install -y \
  ca-certificates curl tar iproute nftables e2fsprogs openssh-clients \
  qemu-kvm qemu-img \
  podman

# Optional CLI tool (kernel WireGuard netlink works even without wireguard-tools):
sudo dnf install -y wireguard-tools || true
```

**Important RHEL/Rocky/Alma notes:**
- **QEMU binary path**: These distros ship `/usr/libexec/qemu-kvm` instead of `qemu-system-x86_64`. Compute detects `/usr/libexec/qemu-kvm` automatically.
- **`sudo secure_path`**: Default `/etc/sudoers` omits `/usr/local/bin`. Add it so `sudo compute ...` works:
  ```bash
  echo 'Defaults secure_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"' \
    | sudo tee /etc/sudoers.d/compute >/dev/null
  sudo chmod 0440 /etc/sudoers.d/compute
  sudo visudo -cf /etc/sudoers.d/compute
  ```

#### Arch Linux

```bash
sudo pacman -Sy --noconfirm --needed \
  ca-certificates curl tar iproute2 nftables e2fsprogs openssh wireguard-tools \
  qemu-base \
  podman
```

Configure Podman shortname resolution as shown under Ubuntu/Debian (`/etc/containers/registries.conf.d/99-compute-shortnames.conf`).

---

### Step 2: Install Firecracker `v1.17.0` and Jailer

```bash
FC_VER="v1.17.0"
ARCH="$(uname -m)" # x86_64 or aarch64
curl -fsSLO "https://github.com/firecracker-microvm/firecracker/releases/download/${FC_VER}/firecracker-${FC_VER}-${ARCH}.tgz"

# Verify SHA-256 checksum:
#   x86_64:  06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558
#   aarch64: e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256
sha256sum "firecracker-${FC_VER}-${ARCH}.tgz"

tar -xzf "firecracker-${FC_VER}-${ARCH}.tgz"
sudo install -m 0755 "release-${FC_VER}-${ARCH}/firecracker-${FC_VER}-${ARCH}" /usr/local/bin/firecracker
sudo install -m 0755 "release-${FC_VER}-${ARCH}/jailer-${FC_VER}-${ARCH}" /usr/local/bin/jailer
rm -rf "release-${FC_VER}-${ARCH}" "firecracker-${FC_VER}-${ARCH}.tgz"
```

---

### Step 3: Build & Install Compute Binaries

From a local checkout (Go 1.26+ required):

```bash
make build
sudo make install
```

This installs `compute`, `computed`, `compute-worker`, `compute-agent`, and `compute-bench` into `/usr/local/bin`, mirrors Linux binaries into `/var/lib/compute/downloads/` for remote worker bootstrapping, and creates `/etc/compute/daemon.json`.

---

### Step 4: Kernel Modules & Sysctl

Load required modules and persist them across reboots:

```bash
sudo tee /etc/modules-load.d/compute.conf >/dev/null <<'EOF'
kvm
vhost_vsock
wireguard
tun
nf_tables
EOF

for mod in kvm vhost_vsock wireguard tun nf_tables; do
  sudo modprobe "$mod" || true
done

sudo tee /etc/sysctl.d/99-compute.conf >/dev/null <<'EOF'
net.ipv4.ip_forward=1
EOF
sudo sysctl --system
```

*(Alternatively, run `sudo make host-prepare`.)*

---

### Step 5: SELinux & `firewalld` Notes

- **SELinux (Fedora / Rocky / Alma / RHEL)**: Relabel installed binaries if SELinux is enforcing:
  ```bash
  sudo restorecon -RF /usr/local/bin/compute /usr/local/bin/computed /usr/local/bin/compute-worker /usr/local/bin/compute-agent
  ```
  When SELinux is enforcing, the Podman runtime driver automatically adds `,relabel=shared` to volume bind mounts.
- **`firewalld`**: Compute manages sandbox isolation and NAT atomically via `nftables`. For remote access to the control plane (`:8080`), open the port if `firewalld` is active:
  ```bash
  sudo firewall-cmd --permanent --add-port=8080/tcp
  sudo firewall-cmd --reload
  ```
  Workers require **zero inbound ports** because they connect outbound to `computed` over WebSocket.

---

### Step 6: Prepare VM Base Images

Download the uncompressed kernel (`vmlinux`) and generate the Alpine-based `rootfs.ext4` (with `compute-agent` embedded) and `qemu.qcow2`:

```bash
sudo compute cluster images --images-dir /var/lib/compute/images
# Pass --skip-qemu if you only need Firecracker and Podman.
```

---

### Step 7: Configure systemd Units & Mode-`0600` Secret Files

#### Control Plane / All-in-One (`computed.service`)

```bash
sudo mkdir -p /etc/compute /var/lib/compute
sudo tee /etc/compute/compute.env >/dev/null <<'EOF'
COMPUTE_ADMIN_PASSWORD=change-me-to-a-strong-password
COMPUTE_JWT_SECRET=change-me-to-a-long-random-secret
EOF
sudo chmod 0600 /etc/compute/compute.env

sudo install -m 0644 config/systemd/computed.service /etc/systemd/system/computed.service
sudo systemctl daemon-reload
sudo systemctl enable --now computed.service
```

#### Standalone Worker (`compute-worker.service`)

```bash
sudo mkdir -p /etc/compute /var/lib/compute-worker
sudo tee /etc/compute/worker.env >/dev/null <<'EOF'
COMPUTE_SERVER_URL=ws://<control-plane>:8080/api/v1/nodelink
COMPUTE_NODE_TOKEN=<enrollment-token>
EOF
sudo chmod 0600 /etc/compute/worker.env

sudo install -m 0644 config/systemd/compute-worker.service /etc/systemd/system/compute-worker.service
sudo systemctl daemon-reload
sudo systemctl enable --now compute-worker.service
```

> **Security**: Always keep secrets (`COMPUTE_ADMIN_PASSWORD`, `COMPUTE_JWT_SECRET`, `COMPUTE_NODE_TOKEN`) inside mode-`0600` env files, never in systemd `ExecStart=` lines or shell command arguments.

---

## Verify Your Installation

```bash
compute cluster doctor
compute status
sudo systemctl status computed.service
```

To authenticate the CLI against your running control plane:

```bash
compute --server http://127.0.0.1:8080 auth login --username admin
```

---

## Clean Uninstall & Reset

Stop local services, run `HostJanitor` cleanup, and remove local state directories:

```bash
sudo compute cluster reset --yes
```

From a git checkout, you can also remove systemd units, binaries, sysctls, and all data:

```bash
sudo make uninstall-systemd   # Remove systemd units, env files, binaries, and /etc/compute/daemon.json
sudo make host-unprepare      # Remove /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf
sudo make purge               # Full reset (uninstall-systemd + host-unprepare + Docker teardown + clean-all)
```
