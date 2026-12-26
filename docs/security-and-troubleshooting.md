# Security & Troubleshooting

## Defense-in-Depth Security Model

1. **Hardware & Process Isolation**: Firecracker and QEMU sandboxes use Linux KVM hardware virtualization; all three runtimes (Firecracker, QEMU, Podman) apply cgroup v2 resource controls (`cpu.max`, `cpu.weight`, `memory.max`, `pids.max`, `io.max`) under `/sys/fs/cgroup/compute.slice`.
2. **Atomic `nftables` Firewalling**: Every sandbox interface is protected by `table inet compute_cni` and `table bridge compute_cni_l2` — L2 MAC/IP/ARP anti-spoofing, rogue DHCP drop, peer isolation, **IMDS (`169.254.169.254/32`) and RFC1918 LAN egress blocking**, and loopback drops. Zero `iptables` rules are used.
3. **Secret Env Files (`0600`)**: Control-plane secrets (`COMPUTE_ADMIN_PASSWORD`, `COMPUTE_JWT_SECRET`) live in `/etc/compute/compute.env` (mode `0600`). Worker enrollment tokens (`COMPUTE_NODE_TOKEN`) live in `/etc/compute/worker.env` (mode `0600`). The public installer script at `/api/v1/join/install.sh` never embeds tokens.
4. **SHA-256 Verification Everywhere**: Both worker binary downloads (`/api/v1/downloads/{filename}.sha256`) and content-addressed VM/OCI artifacts (`internal/artifact` / `internal/csi`) are verified with SHA-256 checksums before use.
5. **Path Traversal Protection**: `internal/apiserver` rejects download requests containing `..` or `%2e` before routing.
6. **Per-Tenant Quotas & APF Rate Limiting**: Admission checks enforce tenant sandbox, volume, and network quotas; `TenantRateLimiter` applies per-tenant rate limiting (`rate_limit_rps` / `rate_limit_burst`).

---

## `compute cluster doctor` Check-by-Check Guide

Run the built-in diagnostic command on any control-plane or worker host:

```bash
compute cluster doctor
# JSON output:
compute cluster doctor --json
```

You can also invoke `computed doctor` or `compute-worker doctor`.

| Check | Severity | Meaning & Remediation |
| --- | --- | --- |
| `os` | Critical (Warning non-Linux) | Runtimes and CNI require Linux; `control-plane` mode runs on any OS. |
| `arch` | Critical | Supported architectures: `amd64`, `arm64`. |
| `runtimes` | Critical | Reports available runtimes (`firecracker`, `qemu`, `podman`). Install Firecracker/QEMU (with `/dev/kvm`) or Podman. |
| `kvm` | Warning | `/dev/kvm` read/write probe. Load `kvm` module and ensure access permissions for Firecracker/QEMU. |
| `firecracker` | Warning | Resolves `COMPUTE_FIRECRACKER_BIN` / PATH / `/usr/local/bin/firecracker`. Install Firecracker or set the env var. |
| `qemu` | Warning | Checks `qemu-system-x86_64` / `qemu-system-aarch64` / `qemu-kvm` **and** `qemu-img`. Install `qemu-utils` (Debian/Ubuntu) or `qemu-img` (RHEL/Rocky/Fedora). |
| `podman` | Warning | Checks Podman binary availability for container sandboxes on non-KVM hosts. |
| `compute_agent` | Warning | Looks next to executable, `/usr/local/bin/compute-agent`, `/usr/local/libexec/compute/compute-agent`, `/usr/bin/compute-agent`. Required for Firecracker/QEMU guest exec & console. |
| `vm_images` | Warning | Verifies `vmlinux`, `rootfs.ext4`, and `qemu.qcow2` exist and are non-empty. Fix: `compute cluster images`. |
| `vhost_vsock` | Warning | Checks `/dev/vhost-vsock`. Fix: `sudo modprobe vhost_vsock` (required for QEMU guest agent). |
| `podman_pquota` | Info | Checks XFS `prjquota` on `podman_storage_dir`. Without it, Podman disk quotas are disabled. |
| `ip_forward` | Warning | Verifies `/proc/sys/net/ipv4/ip_forward` is `1`. Fix: `sudo sysctl -w net.ipv4.ip_forward=1` and persist in `/etc/sysctl.d/99-compute.conf`. |
| `cgroup_v2` | Warning | Verifies unified `/sys/fs/cgroup/cgroup.controllers`. Boot with unified cgroup v2 hierarchy. |
| `nftables` | Warning | Checks `nft` binary and `nft list tables` netlink access. Run with `CAP_NET_ADMIN` and ensure `nf_tables` is loaded. |
| `wireguard` | Info | Checks `/sys/module/wireguard` or `ip link show type wireguard`. Fix: `sudo modprobe wireguard`. |
| `disk_space` | Warning | Probes `Statfs(state_dir)` against `min_free_disk_mb` (default `512` MB). Free disk space or adjust `COMPUTE_MIN_FREE_DISK_MB`. |
| `legacy_iptables` | Warning | Scans `FORWARD`/`INPUT` for stale v1 `COMPUTE_EGRESS`, `COMPUTE_HOST_IN`, `COMPUTE_ISO_FWD`, `COMPUTE_ISO_IN`, `COMPUTE_ISO_OUT` rules. Remove them; Compute now uses atomic `nftables` exclusively. |

---

## `HostJanitor` Leak Cleanup

`internal/janitor` runs deterministically on every node to remove orphaned artifacts left behind after crashes or abnormal restarts—without touching active workloads or unrelated host interfaces:

- **Safe prefixes only**: `cmptap-`, `cmpveth-`, and `cmpbr-`.
- **Explicitly protected**: `docker`, `br-`, `tailscale`, `eth`, `ens`, `enp`, `wg-compute`, and `lo`.
- Also prunes stale cgroup scopes under `/sys/fs/cgroup/compute.slice` and expired migration staging directories after the grace period (`5m`).

---

## Distro-Specific Troubleshooting

### Fedora / Rocky / Alma / RHEL

- **SELinux**: If `computed` or `compute-worker` hits permission denials reading binaries or state directories, verify file contexts (`restorecon -Rv /var/lib/compute /usr/local/bin/compute*`) and inspect denials with `ausearch -m avc -ts recent`.
- **`firewalld`**: Ensure `firewalld` does not conflict with `table inet compute_cni` / `table bridge compute_cni_l2`, and allow TCP `8080` (control plane) and UDP `51820` (WireGuard mesh if cross-node) where needed.
- **Rocky `sudo secure_path`**: On Rocky/RHEL, `sudo` may exclude `/usr/local/bin` from `PATH`. Invoke `/usr/local/bin/compute` directly or add `/usr/local/bin` to `secure_path` via `visudo`.

### Debian / Arch Linux

- **Podman short-name registries**: If Podman fails to pull unqualified image names (e.g. `alpine:latest`), configure `unqualified-search-registries = ["docker.io"]` in `/etc/containers/registries.conf` or use fully qualified names (`docker.io/library/alpine:latest`).

### KVM & `vhost_vsock`

- Load required modules and persist them in `/etc/modules-load.d/compute.conf`:
  ```bash
  sudo modprobe kvm vhost_vsock wireguard tun nf_tables
  ls -l /dev/kvm /dev/vhost-vsock
  ```

### WSL2

- Nested virtualization must be enabled in `.wslconfig` (`nestedVirtualization=true`) for `/dev/kvm` to appear inside WSL2.
- Systemd must be enabled in `/etc/wsl.conf` (`[boot]\nsystemd=true`) to use `computed.service` / `compute-worker.service`.
- Use `compute cluster doctor` to confirm `WSL2`, `SYSTEMD`, `kvm`, `vhost_vsock`, and `nftables` status.

---

## Related Guides

- [networking-and-ingress.md](networking-and-ingress.md) — `nftables` tables, bridge DNS, and WireGuard mesh
- [configuration.md](configuration.md) — systemd units, env vars, and logging
- [storage-and-artifacts.md](storage-and-artifacts.md) — `ArtifactCache` LRU eviction and `local-ext4` volumes
