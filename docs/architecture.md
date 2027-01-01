# Compute Architecture

Compute uses a clean-slate, Kubernetes-inspired modular architecture built for **owned infrastructure**. It runs with zero external services (static Go binaries + embedded SQLite WAL), starts effortlessly on a single personal machine, and scales horizontally to spare laptops, homelab boxes, and cloud servers over LAN, NAT, or Tailscale.

> For the original design RFC, see [docs/rfc/0001-modular-architecture.md](rfc/0001-modular-architecture.md).

---

## Executables & System Map

Compute ships six focused Go binaries:

| Binary | Responsibility |
| --- | --- |
| **`compute`** | Primary CLI (Linux, macOS, Windows). Interacts with `computed` over REST/WebSocket to manage clusters, sandboxes, nodes, networks, volumes, jobs, artifacts, migrations, ingress routes, port-forwards, auth, and host diagnostics. |
| **`computed`** | Control-plane daemon + embedded Web GUI (`:8080`). Modes: `--mode all-in-one` (default; embeds the uniform `nodeagent` via an in-process `PipeTransport`) or `--mode control-plane` (zero KVM/host privileges). Serves REST/WS APIs, Prometheus `/metrics`, `/api/v1/nodelink`, `/api/v1/join/install.sh`, and `/api/v1/downloads/*`. |
| **`compute-worker`** | Standalone worker node daemon. Runs the exact same `nodeagent` engine + CRI (`firecracker`, `qemu`, `podman`) + CNI (`netlink`/`nftables`/WireGuard/bridge DNS) + CSI (`ArtifactCache` + `local-ext4`) + `HostJanitor`. Connects outbound over `yamux`-over-WebSocket using a join token (zero inbound worker ports). |
| **`compute-agent`** | Static in-guest Linux agent (`virtio-vsock` port `1024`, optional TCP fallback). Powers `exec`, binary streaming, PTY `console` + resize, user credential drop, PID 1 zombie reaping, and graceful shutdown inside Firecracker and QEMU VMs. |
| **`compute-bench`** | Concurrent sandbox lifecycle benchmark tool. |
| **`compute-typegen`** | Build-time Go-to-TypeScript schema generator producing `web/src/lib/types.generated.ts` from `pkg/model` and `pkg/api`. |

---

## System Diagram

```mermaid
flowchart TB
  Clients["compute CLI / Web GUI (:8080) / SDK"] -->|"REST / WS"| APIServer

  subgraph ControlPlane["Control Plane (computed)"]
    APIServer["internal/apiserver\nAuthN/AuthZ, Quotas, Rate Limits, REST/WS"]
    Store["internal/store\nSQLite WAL, OCC ResourceVersion, WatchBroker"]
    Scheduler["internal/scheduler\nAllocated Ledger, DRR Fair Queue, Filter/Score/Bind"]
    Controllers["internal/controller\nnode, job, network, volume, artifact, migration, ingress"]
    ArtifactSvc["internal/artifact\nContent-Addressed Blob & Chunk Server"]
    Ingress["internal/ingress\nWatch-Driven L7 Reverse Proxy & Edge DNS"]
    NodeLinkHub["internal/nodelink\nIn-Process Pipe OR yamux-over-WS Hub"]

    APIServer --> Store
    Scheduler <--> Store
    Controllers <--> Store
    Ingress <--> Store
    NodeLinkHub <--> Store
    ArtifactSvc <--> Store
  end

  subgraph UniformNode["Uniform Node Engine (embedded in all-in-one OR standalone compute-worker)"]
    NodeAgent["internal/nodeagent\nScoped Watch Cache, Reconciler, Lease Renewer"]
    CRI["internal/cri\nfirecracker | qemu | podman + isolation"]
    CNI["internal/cni\nnetlink + atomic nftables + WireGuard + bridge DNS"]
    CSI["internal/csi\nArtifactCache + local-ext4 VolumeDriver"]
    Janitor["internal/janitor\nOrphan TAP/veth/cgroup/staging GC"]

    NodeAgent --> CRI
    NodeAgent --> CNI
    NodeAgent --> CSI
    NodeAgent --> Janitor
  end

  NodeLinkHub <==>|"In-Process PipeTransport (all-in-one)\nOR Outbound yamux/WS /api/v1/nodelink (worker)"| NodeAgent
  CSI -.->|"SHA-256 Pull/Push"| ArtifactSvc
  Ingress -.->|"Raw Binary Tunnel Stream"| NodeAgent
```

### One Code Path for Local and Remote Nodes

There is no special-case "local host" runtime path:

- **`computed --mode all-in-one`** (default) creates an in-memory `nodelink.PipeTransport()` pair and attaches an embedded `nodeagent` to the control plane's `nodelink.Hub`.
- **`computed --mode control-plane`** runs only the control plane with zero KVM or host networking privileges.
- **`compute-worker`** runs the exact same `nodeagent` and dials outbound to `ws(s)://<control-plane>:8080/api/v1/nodelink` using a join token. Sleeping laptops, Wi-Fi IP changes, and NAT/CGNAT traversal are handled automatically by `NodeLease`, `Watch(since_rv)`, and WireGuard endpoint roaming.

---

## Declarative Resource Model (`pkg/model`)

Every first-class resource embeds `ObjectMeta` with strict `Spec` / `Binding` / `Status` separation and Optimistic Concurrency Control (`ResourceVersion`):

- **`ObjectMeta`**: `ID`, `Name`, `TenantID`, `Labels`, `Annotations`, `Generation` (bumped only on `Spec` changes), `ResourceVersion` (monotonic SQLite sequence), `Finalizers`, `DeletionTime`, `CreatedAt`, `UpdatedAt`.
- **`ResourceVector`**: `MilliVCPU` (`1000` = 1 vCPU), `MemoryMB`, `DiskMB`, `IOPS`, `NetMbps`, `GPUs`.
- **`Condition`**: `Type`, `Status` (`True` | `False` | `Unknown`), `Reason`, `Message`, `ObservedGeneration`, `LastTransitionTime`.

### Core Resource Kinds

| Resource | Purpose |
| --- | --- |
| **`Node`** & **`NodeLease`** | Represents a host's pool, labels, taints, unschedulable state, capacities, runtimes, and WireGuard endpoint. `NodeLease` tracks node liveness. |
| **`Sandbox`** | Core compute unit specifying runtime (`firecracker`, `qemu`, `podman`), image ref, resource requests/limits, networks, volumes, placement, and `DesiredState` (`Running`, `Stopped`, `Suspended`). Hypervisor handles (`PID`, `VsockPath`, `QMPPath`, `ContainerID`, `TAP`) stay node-local in `<stateDir>/sandboxes/<id>/handle.json`. |
| **`Job`** | Runs a command to completion by creating ephemeral `Sandbox` objects, inheriting scheduling, fair queueing, networking, artifacts, and cleanup automatically. |
| **`Network`** & **`NetworkEndpoint`** | Control-plane IPAM (`Isolated`, `Shared`, `Overlay`) with CIDR, gateway, VNI, DNS zone, and egress policy (`AllowInternet`, `AllowLAN`, `AllowIMDS`). |
| **`Volume`**, **`VolumeAttachment`**, **`VolumeSnapshot`** | Persistent storage with `StorageClass` (`local-ext4`), node affinity, resize, and finalizer-guarded cleanup. |
| **`Artifact`** | Content-addressed (`Digest` SHA-256) rootfs, QCOW2, OCI tar, kernel, or snapshot artifact. |
| **`Migration`** | Cold or PreCopy sandbox migration across nodes with dual capacity claims, delta disk transfer, atomic `Binding` update, and source cleanup. |
| **`IngressRoute`** & **`PortForward`** | Declarative L7 HTTP/HTTPS routing and L4 TCP/UDP DNAT forwarding rules. |

---

## Key Subsystem Invariants

1. **Single Authoritative Store (`internal/store`)**: Embedded SQLite in WAL mode with `UPDATE ... WHERE id=? AND resource_version=?` OCC and a transactional event outbox powering the in-memory `WatchBroker` (`Watch(kind, filter, sinceRV)`). HTTP handlers never run raw SQL; `GET` endpoints never mutate state.
2. **Authoritative Scheduler (`internal/scheduler`)**: `Allocatable` is probed from the host (`Statfs` on `stateDir`). `Allocated` is computed strictly from committed `Binding`s in `Store`, never overwritten by telemetry heartbeats. A per-tenant **Deficit Round-Robin (DRR)** fair queue prevents bulk workloads from starving other tenants.
3. **Uniform `nodeagent` (`internal/nodeagent`) & Binary `nodelink` (`internal/nodelink`)**: The control plane never pushes imperative `vm.create` or `vm.start` RPCs. `nodeagent` watches its scoped desired objects, reconciles idempotently, reports `Status`/`Conditions`/`ObservedGeneration`, and clears finalizers only after teardown completes. Interactive `ExecStream`, `Console`, `Tunnel`, and `DiskTransfer` run over raw binary `yamux` streams (no base64 JSON).
4. **Unified CRI (`internal/cri`)**: Firecracker, QEMU, and Podman all implement `cri.Runtime`. Shared `internal/cri/isolation` manages cgroup v2 (`cpu.max`, `cpu.weight`, `memory.max`, `pids.max`, `io.max`), Firecracker rate limiters, CPU templates, and XFS `pquota` probing. See [docs/runtimes.md](runtimes.md).
5. **Atomic CNI (`internal/cni`)**: Pure `netlink` bridge/TAP/veth management and atomic `nftables` transactions across all three runtimes (MAC/IP anti-spoof, peer isolation, default egress firewall blocking IMDS/LAN, NAT, and DNAT port-forwards), WireGuard mesh with endpoint roaming, and scoped per-bridge DNS on `<gateway-ip>:53`.
6. **CSI (`internal/csi`) & Artifact Service (`internal/artifact`)**: Single-flight SHA-256 `ArtifactCache` with disk-scanned refcounts and LRU eviction, plus `local-ext4` `VolumeDriver`.
7. **Deterministic Janitor (`internal/janitor`)**: Prunes orphaned TAP/veth interfaces, cgroups, sandbox directories, and staging files without touching active workloads or unrelated host rules (such as Docker or Tailscale).
8. **Observability (`internal/telemetry`)**: Structured `log/slog` logging and Prometheus metrics at `/metrics`.

---

## Package Layout

```text
cmd/
  computed/          # Control-plane daemon + optional embedded nodeagent
  compute-worker/    # Standalone worker daemon
  compute/           # Primary CLI
  compute-agent/     # In-guest virtio-vsock agent
  compute-bench/     # Concurrent lifecycle benchmarks
  compute-typegen/   # Go -> TypeScript schema generator
pkg/
  model/             # ObjectMeta, Spec/Binding/Status, Conditions, ResourceVector
  api/               # Unified REST/WS request & response contracts
  client/            # Typed Go client + Watch helpers
  version/           # Build version metadata
internal/
  apiserver/         # HTTP/WS router, auth, quotas, rate limits, handlers
  artifact/          # Content-addressed blob & chunk server
  bootstrap/         # Default kernel (vmlinux), ext4 rootfs, and QCOW2 provisioning
  cni/               # netlink, atomic nftables, WireGuard mesh, scoped bridge DNS
  config/            # Layered JSON + env config and host probes
  controller/        # Level-triggered controllers (node, job, network, volume, artifact, migration, ingress)
  cri/               # Runtime interface + firecracker/, qemu/, podman/, isolation/
  csi/               # ArtifactCache + VolumeDrivers (local-ext4)
  doctor/            # Host readiness diagnostics
  firecracker/       # Firecracker HTTP-over-UDS client
  gui/               # Embedded static assets built from web/
  ingress/           # Watch-driven L7 reverse proxy and edge DNS
  janitor/           # Deterministic orphan resource cleanup
  nodeagent/         # Uniform node reconciler & lease renewer
  nodelink/          # In-process PipeTransport + yamux-over-WS hub/client
  scheduler/         # Capacity ledger, DRR fair queue, placement framework
  store/             # SQLite WAL store, OCC, WatchBroker, WorkQueue
  telemetry/         # slog + Prometheus /metrics
  typegen/           # TypeScript typegen engine
```
