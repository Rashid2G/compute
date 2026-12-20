# Compute Architecture & Engineering Decisions

Compute (`on-demand-vms`) is a lightweight, zero-external-dependency platform for running hardware-isolated **Firecracker microVM sandboxes** and **distributed compute jobs**. Everything builds to static Go binaries and minimal Docker containers with embedded SQLite (WAL) persistence—requiring no Kubernetes, RabbitMQ, Consul, or external Postgres.

---

## 1. Deployment Modes & System Topology

Compute supports two deployment topologies from the same `computed` and `compute-worker` binaries:

1. **All-in-One (`COMPUTE_MODE=all-in-one`, default)**: A single `computed` container runs the control plane, embedded Web UI, SQLite database, and local Firecracker/KVM runtime on host networking (`docker-compose.yml`). Remote workers can still join optionally.
2. **Decoupled Master + Worker (`COMPUTE_MODE=master` + `compute-worker`)**:
   - **`compute-master`** (`docker-compose.master.yml`, `Dockerfile.master`): Runs `computed --mode master` as a non-root UID 1000 user in a standard bridged container (`cap_drop: ["ALL"]`, `no-new-privileges:true`), with **no `/dev/kvm`**, **no `privileged: true`**, and **no `network_mode: host`**.
   - **`compute-worker`** (`docker-compose.worker.yml`, `Dockerfile.worker`): Runs on each KVM compute host with `/dev/kvm`, `network_mode: host`, `cgroup: host`, and Firecracker + Jailer. Workers connect **outbound** to the master over WebSocket (`/api/v1/worker/connect`)—requiring **zero inbound firewall ports** on worker hosts.

```mermaid
flowchart LR
  User["User / CLI / SDK / Browser"] -->|"HTTPS / WSS :18080"| Master["compute-master (computed --mode master, unprivileged)"]
  subgraph MasterState["Master State (SQLite WAL)"]
    DB["state.db (VMs, Users, Auth, Tokens, Pools, Jobs, Routes)"]
    Key["master.key + ssh/id_ed25519"]
  end
  Master --- MasterState
  Worker1["compute-worker #1 (KVM + Firecracker + Jailer)"] -->|"Outbound WebSocket RPC & TCP Tunnel"| Master
  Worker2["compute-worker #N (KVM + Firecracker + Jailer)"] -->|"Outbound WebSocket RPC & TCP Tunnel"| Master
  subgraph Worker1Host["Worker #1 Host Resources"]
    WDB1["worker.db + vms/ + images/"]
    VM1["MicroVMs (mft3br0 NAT + cgroups v2)"]
  end
  Worker1 --- Worker1Host
```

---

## 2. Module Boundaries

| Package / Binary | Responsibility | Runs On |
| --- | --- | --- |
| `cmd/computed` | HTTP REST/WebSocket API, RBAC/JWT/API-key auth, scheduler, embedded GUI (`internal/gui`), ingress reverse proxy (`serve`), `NodeExecutor` routing | Master / All-in-One |
| `cmd/computed/executor.go` | `NodeExecutor` interface unifying `localNodeExecutor` (direct `vm.Manager`) and `remoteNodeExecutor` (WS RPC + tunnel), plus `reconcileWorkerState` | Master / All-in-One |
| `cmd/compute-worker` | Standalone worker daemon (`run`, `check`, `init-images`, `version`) and `/healthz` + `/readyz` HTTP probe server (`127.0.0.1:18081` default) | Worker / All-in-One |
| `cmd/compute` | End-user CLI + standalone GUI proxy | Client / Operator |
| `cmd/compute-agent` | In-guest agent embedded inside guest rootfs | Inside Firecracker Guest |
| `internal/config` & `internal/doctor` | Layered config (`Default -> JSON -> COMPUTE_* env -> CLI flags`), `ModeAllInOne` vs `ModeMaster` normalization, and role-aware readiness checks | All |
| `internal/scheduler` | `WorkerRegistry` (live WS sessions, heartbeats, status), pool/node placement (`least_loaded`, `round_robin`, `bin_pack`, `spread`), hard/soft limits | Master / All-in-One |
| `internal/worker` | Worker WS client (`Client`), capability/Firecracker version detection, exponential backoff reconnect, `worker.drain`/`worker.undrain`, RPC handlers, SSRF-hardened TCP tunnel (`validateTunnelTarget`) | Worker |
| `internal/vm`, `internal/network`, `internal/storage`, `internal/firecracker` | MicroVM lifecycle, Firecracker API client, Jailer chroot, cgroups v2, bridge/TAP/NAT/egress firewall, ext4 COW & snapshot state | Worker / All-in-One |
| `internal/store`, `internal/db`, `internal/master/audit` | Unified SQLite WAL schema with Goose migrations, AES secret encryption (`master.key`), and tamper-evident audit logging | Master & Worker (`worker.db`) |

---

## 3. State Ownership & Recovery

### Master Control-Plane State
- **Primary database**: `<COMPUTE_DATA_DIR>/data/state.db` (override with `COMPUTE_DB_PATH`). Legacy single-node `compute.db` / `auth.db` files are automatically migrated idempotently by `internal/store/legacy_migrate.go`.
- **Cryptographic keys**: `<db_dir>/master.key` (`0600`) encrypts stored credentials/secrets; in master mode, `<db_dir>/ssh/id_ed25519` (`COMPUTE_SSH_KEY_PATH` overrides) stores the master's internal SSH identity whose public key is injected automatically during remote `vm.create` and SSH reconciliation RPCs.
- **Zero local runtime (`vmMgr == nil`)**: When running with `COMPUTE_MODE=master`, `NewMasterServer` skips host bridge setup, local Firecracker detection, and KVM cgroup probes. Host-local-only endpoints (raw local block volume mutations, local chroot image/template builds, and local bridge `network prune`) fail cleanly with HTTP `501 Not Implemented` while all worker-backed sandbox, job, serve/ingress, SSH/exec, webhook, and auth endpoints operate normally.

### Worker-Local State
- **Worker SQLite database**: `<COMPUTE_WORKER_STATE_DIR>/worker.db` (default `/var/lib/compute-worker/worker.db`). Workers never share or mount the master's SQLite file.
- **Process adoption & shutdown safety**: On worker startup, `newMicroVMSupervisor` runs `vmMgr.ReconcileAndPrune` to re-adopt running Firecracker PIDs (on bare metal) or prune dead sockets after a container reboot, calls `vmMgr.StartDesiredVMs` for VMs marked `desired_running=true`, and starts `vmMgr.StartStatusMonitor`. On `SIGTERM`, `FlushGuestFilesystems` syncs running guest disks before exit.
- **Reconciliation on reconnect & API trigger**: Whenever a worker finishes its WebSocket handshake (and on `POST /api/v1/workers/:id/reconcile` or `/api/v1/workers/reconcile-all`), the master sends `vm.list` to reconcile master DB VM state, guest IPs, and capacity counters against actual hypervisor state on the worker. When a worker disconnects without being `cordoned`, the master marks its persisted status `offline`.

---

## 4. Communication & Control/Data Flows

1. **Control-plane -> Worker RPC (`worker.rpc.req` / `worker.rpc.resp`)**:
   Single persistent WebSocket per worker carries JSON-RPC envelopes for synchronous & lifecycle calls (`vm.create`, `vm.start`, `vm.stop`, `vm.delete`, `vm.clone`, `vm.update_config`, `vm.save_state`, `vm.resume`, `vm.list`, `vm.sync_ssh_keys`, `vm.exec`, `vm.file.*`) alongside job control messages (`worker.assignment`, `worker.cancel`, `worker.drain`, `worker.undrain`).
2. **Double-boot prevention**: Remote `vm.create` creates the rootfs disk and DB record on the worker with `auto_start: false`; the control plane (`bulk_queue.go`) calls `s.startVM` once via `NodeExecutor` so networking, environments, port forwards, and startup scripts attach deterministically.
3. **Byte-stream tunneling (`worker.tunnel.*`)**: Interactive SSH sessions (`compute sandbox ssh`), Web UI terminals, SFTP/SCP transfers, and HTTP preview ingress (`compute sandbox expose` / `serve`) dial guest `ip:22` or HTTP ports through `s.dialVMAddress`, opening a multiplexed TCP tunnel over the worker's WebSocket without exposing the worker host on any LAN port.

---

## 5. Security & Isolation Design

- **Least-privilege control plane**: `compute-master` requires no kernel modules, no KVM device, no `nftables`/firewall capabilities, and runs non-root (`UID 1000`).
- **Bootstrap secret hygiene**: `master` refuses startup on non-loopback addresses (`0.0.0.0:18080`) if the default `admin` password is unchanged; enrollment token creation audits record only `token_prefix`, never the raw bearer token; unnamed tokens bind to the first enrolled worker name and allow deterministic reconnects after restart.
- **Tunnel SSRF defense**: `validateTunnelTarget` on `compute-worker` validates every `worker.tunnel.open` destination before dialing, rejecting invalid ports and non-unicast addresses (unspecified `0.0.0.0/::`, multicast, and link-local ranges including cloud metadata `169.254.169.254`).
- **Hypervisor containment (worker host)**: Optional Firecracker Jailer chroot (`COMPUTE_JAILER_ENABLED=true`), per-VM cgroup v2 CPU/memory/PID enforcement (`COMPUTE_CGROUP_ENFORCE`), ARP anti-spoofing (`arptables`/`ebtables`), and configurable guest egress firewall blocking private/link-local CIDRs by default.

---

## 6. Key Engineering Trade-offs & Scope

- **SQLite WAL over external RDBMS**: Chosen to uphold Goal #4 (zero external dependencies, single Docker compose deployment). Master control-plane state stays single-primary on fast local storage, while compute capacity scales horizontally across unlimited `compute-worker` nodes. Multi-master HA with active-active database replication is intentionally out of scope.
- **Role-explicit image & volume handling**: Because remote workers maintain independent `vms/` and ext4 COW overlays, local-only raw volume disk operations and host-chroot `image build` endpoints return HTTP `501` in `master` mode rather than silently corrupting or faking remote disk state.
