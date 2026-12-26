# Storage, Volumes & Content-Addressed Artifacts

Compute unifies persistent block volumes, copy-on-write VM disks, and content-addressed base/custom images across two subsystems:

- **Control Plane (`internal/artifact`)**: Content-addressed `Artifact` metadata registry and chunked SHA-256 blob server mounted at `/api/v1/artifacts/blobs/`.
- **Node Engine (`internal/csi`)**: `local-ext4` volume driver, COW/reflink disk helpers, and `ArtifactCache` with single-flight pulls and LRU eviction.

---

## Persistent Volumes (`local-ext4`)

Volumes are first-class declarative objects (`Volume`, `VolumeAttachment`, `VolumeSnapshot`) backed on worker nodes by the `local-ext4` driver (`internal/csi/driver_local_ext4.go`).

### Lifecycle Commands

```bash
# Create a 10 GB (10240 MB) volume
compute volume create --name data --size-mb 10240

# List and inspect volumes
compute volume list
compute volume get <volume-id>

# Grow a volume (PATCH /api/v1/volumes/{id}/resize)
compute volume resize <volume-id> --size-mb 20480

# Attach and detach a volume to/from a sandbox
compute volume attach <volume-id> --sandbox <sandbox-id>
compute volume detach <volume-id> --sandbox <sandbox-id>

# Create and list snapshots
compute volume snapshot create <volume-id> --name pre-upgrade
compute volume snapshot list <volume-id>

# Delete a volume
compute volume delete <volume-id>
```

### Finalizers & Safe Teardown

Volumes carry declarative finalizers to prevent accidental data loss or orphaned host files:

- **`compute.io/volume-in-use`**: Prevents deletion while a `VolumeAttachment` references the volume.
- **`compute.io/storage-cleanup`**: Ensures the owning node removes backing ext4 files before the control plane deletes the DB record.

### Sparse Files & Reflinks

`internal/csi` uses sparse file creation (`sparse_unix.go`) and copy-on-write reflinks when supported by the underlying filesystem (`reflink_linux.go`). Disk free space is probed directly on `state_dir` (`Statfs(stateDir)`), never `/`.

---

## Content-Addressed `Artifact` Registry

`internal/artifact` stores kernels, ext4 root filesystems, QCOW2 images, OCI tar archives, and VM snapshots as immutable content-addressed objects identified by **SHA-256 digest**.

| Kind | Description |
| --- | --- |
| `kernel` | Linux kernel binary (e.g. `vmlinux`) for Firecracker/QEMU |
| `rootfs-ext4` | Root filesystem image for Firecracker microVMs |
| `qcow2` | Base overlay disk image for QEMU microVMs |
| `oci-tar` | Container/OCI rootfs archive |
| `snapshot` | Hibernated VM disk/memory snapshot artifact |

### Control-Plane Registry & Chunked Blob Server

- Metadata API: `GET/POST /api/v1/artifacts`, `GET/DELETE /api/v1/artifacts/{id}`
- Chunked Blob Store: `/api/v1/artifacts/blobs/` (stored under `artifacts_dir` / `COMPUTE_ARTIFACTS_DIR`, default `<data_dir>/artifacts`)
- Every upload and download is verified against its SHA-256 digest so corrupted or tampered artifacts are rejected automatically.

```bash
compute artifact list
compute artifact get <artifact-id>
compute artifact delete <artifact-id>
```

### Node `ArtifactCache`: Single-Flight Pulls & LRU Eviction

On every node (embedded or remote `compute-worker`), `internal/csi/artifact_cache.go` manages local cached artifacts:

1. **Single-Flight Deduplication**: Concurrent sandbox boots requesting the same artifact digest share a single download stream instead of pulling duplicate copies.
2. **SHA-256 Verification**: Every pulled blob/chunk is verified before being promoted into the cache.
3. **Startup Refcount Scan**: On agent startup, the cache scans local QCOW2/ext4/OCI consumers to reconstruct accurate reference counts.
4. **LRU Eviction**: Under disk pressure or when approaching `min_free_disk_mb` (`COMPUTE_MIN_FREE_DISK_MB`), unreferenced artifacts are evicted least-recently-used first while active images remain pinned.

---

## Automated VM Base-Image Bootstrapping

Use `compute cluster images` (`internal/bootstrap`) to download the Linux kernel and build the default VM base images (`vmlinux`, `rootfs.ext4`, `qemu.qcow2`):

```bash
compute cluster images
```

`compute cluster doctor` verifies these three artifacts under `<state_dir>/images`, `<parent-of-state-dir>/images`, and the default bootstrap directory. If any are missing, it reports a `vm_images` warning with the exact remediation command:

```text
Run 'compute cluster images' to download kernel and build VM base images.
```

---

## Related Guides

- [configuration.md](configuration.md) — `artifacts_dir`, `artifact_base_url`, and `min_free_disk_mb`
- [multi-node.md](multi-node.md) — Cross-node migration with sparse SHA-256 delta transfers
- [security-and-troubleshooting.md](security-and-troubleshooting.md) — `disk_space`, `vm_images`, and `podman_pquota` doctor checks
