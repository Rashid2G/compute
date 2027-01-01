# Runtimes (Firecracker, QEMU, Podman)

Compute runs all three workloads through a single `cri.Runtime` interface (`internal/cri`). Every node advertises real, probed capabilities for each runtime so the scheduler places sandboxes only on compatible nodes.

---

## Capabilities Matrix

| Capability | Firecracker (`internal/cri/firecracker`) | QEMU (`internal/cri/qemu`) | Podman (`internal/cri/podman`) |
| --- | --- | --- | --- |
| **Isolation Model** | Hardware microVM (`/dev/kvm`) | Full KVM VM (optional TCG fallback) | Rootful OCI container (`--network none` + CNI veth netns) |
| **Pause / Resume** (RAM-resident) | Yes | Yes (QMP) | Yes (`podman pause` / `unpause`) |
| **Hibernate / Restore** (disk + mem) | Yes | Yes | No |
| **Snapshots** | Yes | Yes | No |
| **Disk Quotas** | Yes | Yes | Dynamic — enabled only when XFS `pquota` probe passes |
| **Default Image / Kernel** | `vmlinux` + `rootfs.ext4` | `vmlinux` + `qemu.qcow2` (fallback: `rootfs.ext4`) | `docker.io/library/alpine:3.20` |
| **Guest Control** | `compute-agent` over `virtio-vsock` (`1024`) | `compute-agent` over `AF_VSOCK` (`1024`) + QMP | `podman exec` / PTY |
| **Entropy / Balloon** | `virtio-rng`, `virtio-balloon` | `virtio-rng-pci`, `virtio-balloon-pci` | N/A |

Node-local runtime handles (`PID`, `ContainerID`, `VsockPath`, `QMPPath`, `APISockPath`, `CgroupPath`, `NetNSPath`, `HostVeth`) are persisted in `<stateDir>/sandboxes/<id>/handle.json` and never mixed into the user-facing `Sandbox` spec.

---

## Firecracker (`firecracker`)

- **Binary & Requirement**: Requires `firecracker` (`v1.17.0` installed by `scripts/install.sh`) and `/dev/kvm`.
- **Rootfs Copy-on-Launch**: Copies the base `rootfs.ext4` to `<stateDir>/sandboxes/<id>/rootfs.ext4` so concurrent microVMs never mutate the base image.
- **CPU Templates**: Selected via `isolation.SelectCPUTemplate`:
  - `amd64` (Intel & AMD): defaults to **`T2`** for cross-host snapshot portability (`C3` is supported when explicitly requested on Intel; falls back to `T2` on AMD).
  - `arm64`: defaults to **`None`** (`V1N1` if explicitly requested).
- **Rate Limiters**: `isolation.DriveRateLimiter` (IOPS & MB/s token buckets, 1000 ms refill window) and `isolation.NICRateLimiter` (Mbps converted to bytes/sec).
- **Boot Args**: Defaults to `console=ttyS0 reboot=k panic=1 pci=off`, augmented with `compute.hostname`, `compute.ip`, `compute.gw`, and `compute.dns` for `/sbin/init`.

---

## QEMU (`qemu`)

- **Binary Discovery (`ResolveQEMUBinary`)**: Automatically detects `qemu-system-x86_64` / `qemu-system-aarch64` (Ubuntu/Debian/Fedora/Arch) as well as `qemu-kvm`, `/usr/libexec/qemu-kvm`, and `/usr/bin/qemu-kvm` (Rocky/Alma/RHEL 9).
- **Hardware Acceleration & TCG Fallback**: Uses `-machine q35 -enable-kvm -cpu host` on `x86_64` (`-machine virt` on `arm64`). When `AllowTCGFallback` is enabled and `/dev/kvm` is absent, falls back to `-accel tcg -cpu max`.
- **Devices & Control**: Attaches `virtio-rng-pci`, `virtio-balloon-pci`, QMP socket, serial console socket, TAP `virtio-net-pci`, optional cloud-init NoCloud seed ISO (CD-ROM, read-only), and `virtio` block drives (`raw` for `.raw`/`.ext4`/`.img`, `qcow2` otherwise).
- **Guest Agent**: Connects to `compute-agent` over kernel `AF_VSOCK` port `1024`.

---

## Podman (`podman`)

- **Rootful CLI Invocation**: Runs `podman` using strict argv slices with zero shell interpolation.
- **Default Image**: `docker.io/library/alpine:3.20` (fully qualified so it works even on distros without shortname config).
- **Network Isolation**: Creates containers with `--network none` and attaches the CNI `cmpveth-<hash>` interface inside the container's network namespace.
- **DNS**: Because Podman forbids `--dns` with `--network none`, DNS nameservers are provided via a read-only `/etc/resolv.conf` bind mount.
- **Disk Quotas (XFS `pquota`)**: `isolation.ProbeXFSPQuota` inspects `/proc/mounts` for Podman's `graphRoot`. `--storage-opt size=<N>M` is passed **only** when the underlying filesystem is XFS mounted with `pquota`.
- **SELinux**: When `/sys/fs/selinux/enforce` is `1`, volume bind mounts automatically append `,relabel=shared`.
- **Resource Limits**: Passes `--cpus`, `--memory`, `--pids-limit` (default `512`), and optional `--cgroup-parent`.

---

## Default Bootstrap Images (`internal/bootstrap`)

Running `compute cluster images` provisions three artifacts under `/var/lib/compute/images` (or `<stateDir>/images`):

| Artifact | Default Source / Details |
| --- | --- |
| **`vmlinux`** | Uncompressed ELF Linux kernel `6.1.155` (Firecracker CI `v1.15`, SHA-256 verified for `amd64` and `arm64`). |
| **`rootfs.ext4`** | 256 MiB ext4 rootfs built from Alpine `3.20.3` with POSIX `/sbin/init` and the static `compute-agent` binary installed at `/usr/local/bin/compute-agent`. |
| **`qemu.qcow2`** | QCOW2 image converted from `rootfs.ext4` via `qemu-img` (skipped when `--skip-qemu` is passed). |

The generated `/sbin/init` mounts `/proc`, `/sys`, `/dev`, `/dev/pts`, `/run`, and `/tmp`; reads `compute.hostname`, `compute.ip`, `compute.gw`, and `compute.dns` from `/proc/cmdline`; configures `eth0` and `/etc/resolv.conf`; and runs `/usr/local/bin/compute-agent -port 1024` in a respawn loop.

---

## Shared cgroup v2 Isolation (`internal/cri/isolation`)

Firecracker and QEMU share a unified `CgroupManager` writing `<rootPath>/sandbox-<id>.scope`:

| File | Behavior |
| --- | --- |
| `cpu.max` | `<quota> <period>` derived from `MilliVCPU`. |
| `cpu.weight` | Normalized to `[1, 10000]` (default `100`). |
| `memory.max` | `(memoryMB + safetyBufferMB) * 1024 * 1024` (default safety buffer: `64` MiB for hypervisor overhead). |
| `pids.max` | Default `512`. |
| `io.max` | Optional block I/O limit string (e.g., `8:0 rbps=10485760 wbps=10485760`). |

---

## In-Guest Agent (`compute-agent`)

`compute-agent` (`cmd/compute-agent`) is a static Go binary compiled with `CGO_ENABLED=0`:

- Listens on **`virtio-vsock` port `1024`** by default (`-port`), with an optional TCP fallback (`-tcp-port`) when vsock is unavailable.
- When running as PID 1 (or invoked as `compute-init`), sets up the guest environment and reaps zombie processes automatically.
- Handles `Ping`, non-streaming `Exec`, binary-safe streaming `ExecStream`/PTY `Console` with resize, user credential drop, and graceful `Shutdown`.
