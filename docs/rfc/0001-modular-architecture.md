# Compute Clean-Slate Modular Architecture (K8s-Inspired, Owned-Infrastructure First)

> **Product Direction**: Compute is pre-1.0 and built for **owned infrastructure**—starting effortlessly on a user's personal machine (laptop/desktop/homelab server) and scaling seamlessly to spare laptops, mini-PCs, or external cloud servers over LAN, NAT, or Tailscale.
> **Compatibility Policy**: **Zero legacy compatibility baggage.** Delete all v1 worker protocol shims, dual `internal/db` vs `internal/store` superset tables, `nod_host_local` special-casing, legacy `iptables` fallbacks, and dead `internal/node/*` prototypes. Build the single cleanest, best-engineered design from first principles while keeping Compute's zero-external-dependency footprint (static Go binaries + embedded SQLite WAL).

---

## 1. Design Goals for Owned & Personal Infrastructure

1. **Zero-Friction Local Start, Seamless Horizontal Scale**: Running `computed` on a personal machine embeds a full `compute-node` over an in-process `nodelink` transport—zero external services, zero special-case local code paths. Joining a spare laptop or cloud server runs the exact same `compute-node` over an outbound binary-multiplexed WebSocket (`yamux` over WS/TLS) that traverses home NAT/CGNAT/Tailscale with zero open inbound ports.
2. **Resilient to Intermittent / Sleeping Nodes**: Spare laptops sleep, change Wi-Fi IPs, or reboot. `NodeLease` + `Watch(since_rv)` + WireGuard endpoint roaming handle disconnect/reconnect cleanly without split-brain, dangling VMs, or stale IPs.
3. **Every Subsystem Owns Exactly One Contract**: Strict separation between API Gateway (`apiserver`), Authoritative State & Watch Bus (`store`), Single Unified Scheduler (`scheduler`), Level-Triggered Controllers (`controller`), Node Transport (`nodelink`), Uniform Node Reconciler (`nodeagent`), and Node Plugins (`cri`, `cni`, `csi`, `janitor`).
4. **Declarative Everything**: API handlers only validate, enforce auth/quota, and atomically persist `Spec`. Controllers and `compute-node` agents continuously converge host/cluster state so `Status -> Spec`.

---

## 2. Declarative Resource Model (`pkg/model`)

Every first-class object embeds `ObjectMeta` with strict `Spec` / `Binding` / `Status` separation and Optimistic Concurrency Control (`ResourceVersion`):

```go
type ObjectMeta struct {
    ID              string            `json:"id"`
    Name            string            `json:"name"`
    TenantID        string            `json:"tenant_id"`
    Labels          map[string]string `json:"labels,omitempty"`
    Annotations     map[string]string `json:"annotations,omitempty"`
    Generation      int64             `json:"generation"`       // bumped ONLY on Spec changes
    ResourceVersion int64             `json:"resource_version"` // monotonic global SQLite sequence
    Finalizers      []string          `json:"finalizers,omitempty"`
    DeletionTime    *time.Time        `json:"deletion_time,omitempty"`
    CreatedAt       time.Time         `json:"created_at"`
    UpdatedAt       time.Time         `json:"updated_at"`
}

type ResourceVector struct {
    MilliVCPU int64 `json:"milli_vcpu"` // 1000 = 1 vCPU
    MemoryMB  int64 `json:"memory_mb"`
    DiskMB    int64 `json:"disk_mb"`
    IOPS      int64 `json:"iops,omitempty"`
    NetMbps   int64 `json:"net_mbps,omitempty"`
    GPUs      int64 `json:"gpus,omitempty"`
}

type Condition struct {
    Type               string    `json:"type"`
    Status             string    `json:"status"` // True | False | Unknown
    Reason             string    `json:"reason,omitempty"`
    Message            string    `json:"message,omitempty"`
    ObservedGeneration int64     `json:"observed_generation"`
    LastTransitionTime time.Time `json:"last_transition_time"`
}
```

### First-Class Objects
- **`Node`**: `Spec{PoolID, Labels, Taints, Unschedulable, DesiredRuntimes, ResourceCaps}` | `Status{Phase, Conditions(Ready, RuntimeReady, MemoryPressure, DiskPressure, NetworkReady), Capacity, Allocatable, ActualUsage, Runtimes[], WireGuardPubKey, WireGuardEndpoint, Arch, OS}`.
- **`NodeLease`**: Lightweight 5s liveness lease (`NodeID`, `HolderID`, `LeaseDurationSec`, `RenewTime`, `Transitions`).
- **`Sandbox`**: `Spec{DesiredState(Running|Stopped|Suspended), Runtime(firecracker|qemu|podman), ImageRef, Resources(Requests/Limits), Networks[], Volumes[], SSHKeyVersion, EnvSecretRef, StartupScript, Placement(PoolID, NodeSelector, Tolerations, Affinity), RestartPolicy, TTLSeconds, Protected}` | `Binding{NodeID, BoundAt, Epoch}` | `Status{Phase, ObservedGeneration, Conditions(Scheduled, ArtifactReady, StorageReady, NetworkReady, RuntimeReady, GuestAgentReady), Endpoints(OverlayIP, MAC, IngressURLs), Reason, Message}`.
  - Internal hypervisor handles (`PID`, `VsockPath`, `QMPPath`, `ContainerID`, `TAP`) stay node-local—never mixed into user spec JSON.
- **`Job`**: `Spec{Template: SandboxSpec, Command, Env, Retries, TimeoutSec, OutputArtifact}` | `Status{Phase, Attempts, ActiveSandboxID, ExitCode, Conditions}`. `JobController` schedules Jobs by creating ephemeral `Sandbox` objects—inheriting all runtimes, fair queueing, capacity ledger, networking, artifacts, and cleanup automatically.
- **`Network` & `NetworkEndpoint`**: Single control-plane IPAM (`CIDR`, `VNI`, `Mode(Isolated|Shared|Overlay)`, `EgressPolicy`, `DNSZone`) and per-sandbox `NetworkEndpoint{SandboxID, NetworkID, NodeID, IP, MAC, Gateway}`.
- **`Volume`, `VolumeAttachment`, `VolumeSnapshot`**: First-class portable/node-affined storage objects with `StorageClass`, `NodeAffinity`, `SizeMB`, and `Finalizers` (`compute.io/volume-in-use`, `compute.io/storage-cleanup`).
- **`Artifact`**: Content-addressed (`Digest` SHA-256, `Kind(rootfs-ext4|qcow2|oci-tar|kernel|snapshot)`, `Arch`, `SizeBytes`, `ChunkHashes`, `Visibility`). Unifies base images, custom images, templates, and OCI archives.
- **`Migration`**: `Spec{SandboxID, TargetNodeID, TargetPoolID, Strategy(Cold|PreCopy), StartAfter}` | `Status{Phase, SourceNodeID, TargetNodeID, TargetClaimID, BytesTransferred, Conditions}`.
- **`IngressRoute` & `PortForward`**: Declarative exposure rules watched directly by `internal/ingress` and node `internal/cni`.

---

## 3. Architecture & Subsystem Boundaries

```mermaid
flowchart TB
  Clients["CLI / Web UI / SDK"] -->|"REST / WS"| APIServer

  subgraph ControlPlane["Control Plane (computed — zero KVM/host privileges)"]
    APIServer["internal/apiserver\n(AuthN/AuthZ, Quota Admission, Per-Tenant APF, Clean REST/WS)"]
    Store["internal/store\n(Single SQLite WAL, Clean 0001 Schema, OCC RV, WatchBroker, WorkQueue)"]
    Scheduler["internal/scheduler\n(Authoritative Allocated Ledger, DRR Fair Queue, PreFilter/Filter/Score/Bind)"]
    Controllers["internal/controller\n(node, job, network, volume, artifact, migration, ingress)"]
    ArtifactSvc["internal/artifact\n(Content-Addressed Blob & Chunk Server, optional S3)"]
    Ingress["internal/ingress\n(Watch-Driven L7 Reverse Proxy, Serve Listeners, Edge DNS, Tailscale)"]
    NodeLinkHub["internal/nodelink\n(TLS/mTLS + yamux-over-WS Hub: Watch, Lease, Status, Binary Streams)"]

    APIServer --> Store
    Scheduler <--> Store
    Controllers <--> Store
    Ingress <--> Store
    NodeLinkHub <--> Store
    ArtifactSvc <--> Store
  end

  subgraph UniformNode["Uniform Node Engine (embedded in computed all-in-one OR standalone compute-worker)"]
    NodeAgent["internal/nodeagent\n(Scoped Watch Cache, Level-Triggered Reconciler, Lease Renewer)"]
    CRI["internal/cri\n(firecracker | qemu | podman + shared cgroupv2/jailer/rate-limiter/balloon)"]
    CNI["internal/cni\n(netlink + atomic nftables + WireGuard mesh + scoped bridge DNS)"]
    CSI["internal/csi\n(SHA-256 ArtifactCache + VolumeDrivers: local-ext4/lvm/zfs/nfs)"]
    Janitor["internal/janitor\n(Deterministic orphan TAP/veth/cgroup/chroot/PID/staging GC)"]

    NodeAgent --> CRI
    NodeAgent --> CNI
    NodeAgent --> CSI
    NodeAgent --> Janitor
  end

  NodeLinkHub <==>|"In-Process Pipe (all-in-one)\nOR Outbound yamux/WS (worker)"| NodeAgent
  CSI -.->|"SHA-256 Chunked Pull/Push"| ArtifactSvc
  Ingress -.->|"Raw Binary Tunnel Stream"| NodeAgent
```

### Key Subsystem Invariants
1. **Single Store (`internal/store`)**:
   - Clean-slate `0001_init.sql` SQLite WAL schema (delete legacy `internal/db` completely).
   - Single `WithTx` serializer + `readerDB` pool, `UPDATE ... WHERE id=? AND resource_version=?` OCC, and transactional `resource_events` outbox feeding an in-memory `WatchBroker` (`Watch(kind, filter, sinceRV)`).
   - Zero DB mutations inside `GET` endpoints; zero SQL inside HTTP handlers.
2. **Single Scheduler & Authoritative Capacity Ledger (`internal/scheduler`)**:
   - `Allocatable = Capacity - SystemReserved` (disk probed via `Statfs(stateDir)`, never `/`).
   - `Allocated` computed strictly from committed `Binding`s in `Store` (`DiskMB` for all bound non-terminating sandboxes/volumes/migration claims; `MilliVCPU/MemoryMB/IOPS/NetMbps/GPUs` for `DesiredState=Running` or active phases).
   - `Stopped -> Running` transitions reserve compute capacity atomically before `nodeagent` boots the sandbox.
   - Heartbeat/lease usage drives telemetry & `MemoryPressure`/`DiskPressure` taints—never overwrites `Allocated`.
   - Per-tenant **Deficit Round-Robin (DRR)** fair queue replaces global FIFO `serverOpQueue` (eliminates cross-tenant starvation).
3. **Uniform Node Agent (`internal/nodeagent`) & Binary `nodelink`**:
   - `--mode all-in-one` embeds `nodeagent` over an in-memory `nodelink` pipe; `--mode worker` connects outbound via `yamux`-over-WebSocket. Zero `nod_host_local` branching anywhere!
   - Control plane pushes ZERO imperative `vm.create`/`vm.start`/`vm.list` RPCs; `nodeagent` watches its scoped desired objects, reconciles idempotently, reports `Status`/`Conditions`/`ObservedGeneration`, and clears finalizers only after teardown completes.
   - Interactive operations (`ExecStream`, `Console`, `Tunnel`, `DiskTransfer`) run over raw binary `yamux` streams (no base64 JSON encoding).
4. **CRI (`internal/cri`) & Guest Agent (`cmd/compute-agent`)**:
   - Firecracker, QEMU, and Podman all implement one `cri.Runtime` interface (retiring `internal/vm/manager.go` completely).
   - Shared `internal/cri/isolation` provides cgroup v2 (`cpu.max`, `cpu.weight`, `memory.max`, `pids.max`, `io.max`), Firecracker drive/NIC rate limiters, `virtio-rng`, `virtio-balloon`, and portable CPU templates.
   - Explicit capabilities distinguish `Pause` (RAM-resident) vs `Hibernate` (disk+mem snapshot) and `DiskQuota` (XFS pquota probe for Podman).
   - `compute-agent` honors `Request.User` (`Credential{Uid, Gid}`), binary-safe stdin/stdout/stderr streaming, and PTY `Resize(rows, cols)`.
5. **CNI (`internal/cni`)**:
   - Pure `netlink` bridge/TAP/veth management (`cmpbr-<vni>`, `cmptap-<id>`, `cmpveth-<id>`), zero shell-outs.
   - Single atomic `nftables` transaction covering **all three runtimes**: L2 MAC/IP anti-spoof, peer isolation, default egress firewall (blocking IMDS/LAN/bridge daemon), public IP NAT, AND DNAT port-forwards (zero `iptables`).
   - Wired `WireGuard` mesh (`wg-compute`) with automatic endpoint roaming so shared subnets span personal laptops and cloud workers seamlessly.
   - Scoped per-bridge DNS on `<gateway-ip>:53` (no `:53` wildcard collision with edge DNS).
6. **CSI (`internal/csi`) & `ArtifactService` (`internal/artifact`)**:
   - Content-addressed `ArtifactCache` with single-flight pulls, SHA-256 verification, startup disk-scanned refcounts (QCOW2 + ext4 + OCI), and LRU eviction under `DiskPressure`.
   - Custom images/templates build via isolated ephemeral `Job`s on any capable node and distribute to any node automatically.
   - `VolumeDriver` (`local-ext4`, extensible to `lvm-thin`/`zfs`/`nfs`) runs on any node via `VolumeController`.
   - `MigrationController` reserves dual capacity claims in the scheduler, transfers sparse SHA-256 delta chunks, switches `Binding` + `NetworkEndpoint` atomically, and guarantees source cleanup via finalizers.
7. **Observability & Janitor (`internal/telemetry`, `internal/janitor`)**:
   - Structured `log/slog` with correlation IDs (`request_id`, `tenant_id`, `resource_id`, `generation`, `node_id`).
   - Prometheus `/metrics` + OTLP tracing hook + single root `context.Context` graceful shutdown (`errgroup`).
   - Deterministic `HostJanitor` pruning orphaned interfaces, cgroups, chroots, zombie PIDs, and migration staging files without touching active workloads or unrelated host rules (Docker/Tailscale).

---

## 4. Target Package Layout

```text
cmd/
  computed/          # Thin binary (~300 LOC): control plane + optional embedded nodeagent
  compute-worker/    # Thin binary (~250 LOC): standalone nodeagent + CRI/CNI/CSI/Janitor
  compute/           # CLI updated cleanly to new API
  compute-agent/     # In-guest vsock agent (binary streaming, User drop, PTY resize)
  compute-typegen/   # Go -> TS codegen
  compute-bench/     # Benchmarks
pkg/
  model/             # ObjectMeta, Spec/Binding/Status, Conditions, ResourceVector
  api/               # Clean unified HTTP/WS API contracts
  client/            # Typed Go client + Watch helpers
internal/
  store/             # Single SQLite WAL store, clean 0001 schema, OCC, WatchBroker, WorkQueue
  apiserver/         # Router, AuthN/AuthZ, Quota Admission, Per-Tenant APF, domain handlers/
  scheduler/         # Authoritative Capacity Ledger, DRR Fair Queue, Scheduling Framework
  controller/        # node/, job/, network/, volume/, artifact/, migration/, ingress/
  nodelink/          # yamux-over-WS binary mux hub & client + in-process pipe transport
  nodeagent/         # Uniform kubelet-like node reconciler & lease renewer
  cri/               # Runtime interface + firecracker/, qemu/, podman/, isolation/
  cni/               # netlink, atomic nftables, WireGuard mesh, scoped bridge DNS
  csi/               # ArtifactCache, VolumeDrivers, refcounted COW/qcow2 manager
  artifact/          # Content-addressed artifact registry & chunk server
  ingress/           # Watch-driven L7 reverse proxy, serve listeners, edge DNS, Tailscale
  janitor/           # Deterministic host-state leak cleaner
  telemetry/         # slog, Prometheus /metrics, OTLP tracer
  doctor/            # Host readiness & upgrade diagnostics
  config/            # Layered config & real host capability probes
  gui/               # Rebuilt web/ static assets
```

---

## 5. Verification & GCP Physical Evidence Plan

Every module and milestone must be verified at **two levels**:
1. **Unit & Race Tests** (run locally or on GCP build/test host): `gofmt`, `go vet ./...`, `go test -race -count=1 ./...`, `cd web && npm run typecheck && npm run build && make test-web`, `shellcheck -S error scripts/*.sh`, `git diff --check`.
2. **Real Physical End-to-End Tests on GCP via `gcloud`** (nested-virtualization Ubuntu 24.04 VMs, e.g., `n2-standard-4` / `n2-standard-8` with `--enable-nested-virtualization` in a dedicated Compute-enabled GCP project—never touching `whiskdb-grad-poc-202604` / `whiskdb-poc-vm`!):
   - **Multi-node physical cluster** (1 control plane + 2 worker VMs, simulating a personal machine expanding to external nodes):
     - Boot, exec (with `User` & binary stdin), streaming PTY console + resize, SSH, stop/start, pause/hibernate, and delete across **Firecracker, QEMU, and Podman**.
     - Cross-node shared subnet over **WireGuard mesh** (sandbox on Worker A pinging/curling sandbox on Worker B via private overlay IP & scoped bridge DNS + verifying IMDS `169.254.169.254` blocked via `nftables`).
     - Custom image/template build via `Job` + content-addressed distribution to another worker + volume create/attach/snapshot on a remote worker.
     - Cross-node sandbox migration (verifying IPAM update, zero leaked TAPs/veths/containers/temp files on source via `HostJanitor` + `ip link` / `nft list ruleset` evidence).
     - Worker disconnect/sleep & reconnect resilience (lease expiry, clean status transition, automatic re-convergence on reconnect).
     - Multi-tenant fair scheduling under bulk load + Prometheus `/metrics` scrape.
     - **Web UI visual verification**: headless browser screenshots of the live dashboard (Nodes & Allocatable/Allocated capacity, Sandboxes across runtimes, Networks, Volumes, Jobs, Interactive Terminal).
   - **Mandatory Subagent Evidence**: Every implementing/verifying subagent must deliver concrete physical evidence (exact command output logs, `nft`/`ip`/`wg`/`curl`/Prometheus outputs, and UI/terminal screenshots saved out of git in the evidence directory) before a milestone is accepted, and **all temporary GCP VMs/disks/firewall rules must be deleted cleanly at the end**.
