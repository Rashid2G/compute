# Multi-Node Clusters & Personal Device Expansion

Compute is designed for **owned infrastructure**: start on a single machine with `computed --mode all-in-one` and expand horizontally to spare laptops, mini-PCs, homelab servers, or cloud VMs across LAN, NAT/CGNAT, or Tailscale.

Every remote node runs the exact same uniform `compute-worker` (`internal/nodeagent`) engine as the embedded local node in `computed`. Workers dial **outbound** to the control plane over a binary-multiplexed `yamux`-over-WebSocket transport (`/api/v1/nodelink`), so worker nodes require **zero open inbound firewall ports**.

---

## Cluster Topologies

| Topology | Control Plane | Worker Nodes | Typical Use |
| --- | --- | --- | --- |
| **All-in-One (default)** | `computed --mode all-in-one` (embeds `nodeagent` via in-process pipe) | Optional additional `compute-worker` nodes | Personal workstation or single server that can later grow |
| **Dedicated Control Plane** | `computed --mode control-plane` (zero KVM/host privileges required) | 1..N `compute-worker` nodes | Homelab/cloud control plane scheduling across heterogeneous workers |
| **Hybrid Personal + Server** | `computed` on a home server, VPS, or Tailnet node | Laptops, mini-PCs, and cloud VMs behind NAT/CGNAT | Combining always-on servers with burst capacity on personal devices |

---

## Step 1: Initialize the Control Plane

On your primary machine, install and run `computed` listening on `:8080`:

```bash
# All-in-one (control plane + embedded local node)
sudo compute cluster init --listen 0.0.0.0:8080

# Or control-plane-only (no /dev/kvm required on the control plane)
sudo compute cluster init --mode control-plane --listen 0.0.0.0:8080
```

Verify control-plane health and readiness:

```bash
curl -fsS http://<control-plane>:8080/api/v1/health
curl -fsS http://<control-plane>:8080/api/v1/ready
```

For authentication, systemd units, TLS, and `/etc/compute/compute.env` (mode `0600`), see [configuration.md](configuration.md).

---

## Step 2: Create a Join Token

Generate an enrollment token from the CLI (or from **Nodes -> Create Join Token** in the Web Dashboard):

```bash
compute cluster token create --pool default
```

Manage existing tokens:

```bash
compute cluster token list
compute cluster token delete <token-id>
```

Tokens are issued through `POST /api/v1/node-tokens` and stored hashed on the control plane. The plaintext token is returned only once at creation time.

---

## Step 3: Join a Worker Node

### Option A: Zero-Checkout One-Liner (Recommended)

Run the printed command on the target Linux host (Ubuntu, Fedora, Debian, Arch Linux, or Rocky/Alma/RHEL):

```bash
curl -fsSL http://<control-plane>:8080/api/v1/join/install.sh \
  | sudo COMPUTE_NODE_TOKEN="<token>" bash -s -- \
      --role worker \
      --server http://<control-plane>:8080
```

What this installer does:

1. Downloads `compute`, `compute-worker`, and `compute-agent` for the host architecture (`amd64` or `arm64`) directly from the control plane's read-only mirror at `GET /api/v1/downloads/{filename}` (no external GitHub release download required).
2. Verifies every downloaded binary against its corresponding `.sha256` checksum from `/api/v1/downloads/{filename}.sha256`.
3. Installs host runtime dependencies, persists kernel modules (`kvm`, `vhost_vsock`, `wireguard`, `tun`, `nf_tables`) and sysctl settings (`net.ipv4.ip_forward=1`).
4. Writes worker enrollment settings into `/etc/compute/worker.env` with mode `0600` (`COMPUTE_SERVER_URL=ws://<control-plane>:8080/api/v1/nodelink`, `COMPUTE_NODE_TOKEN=<token>`).
5. Installs, enables, and starts `compute-worker.service` via systemd.

> **Security**: The served script at `/api/v1/join/install.sh` is public and unauthenticated, and never embeds secrets or tokens. Pass `COMPUTE_NODE_TOKEN` via environment variable as shown above.

### Option B: Existing `compute` Binary

If the `compute` binary is already installed on the target host:

```bash
sudo compute cluster join http://<control-plane>:8080 --token "<token>"
```

You can also pass pool and labels directly when running `compute-worker` standalone:

```bash
compute-worker \
  --server ws://<control-plane>:8080/api/v1/nodelink \
  --token "<token>" \
  --pool gpu \
  --labels region=home,tier=laptop \
  --state-dir /var/lib/compute-worker
```

---

## Node Pools, Labels, Taints & Scheduling Control

Organize heterogeneous hardware (x86_64/arm64, KVM/non-KVM, laptops/servers) using pools, labels, and taints via `PATCH /api/v1/nodes/{id}` or the `compute node` CLI:

```bash
# List connected nodes and capacity
compute node list
compute node get <node-id>

# Prevent new sandboxes from scheduling on a node (draining/maintenance)
compute node cordon <node-id>

# Re-enable scheduling on a node
compute node uncordon <node-id>
```

| Field | Purpose |
| --- | --- |
| `pool_id` | Logical hardware group (e.g. `default`, `edge`, `gpu`, `laptops`) |
| `labels` | Key/value metadata matched by sandbox `placement.node_selector` |
| `taints` | Constraints preventing sandboxes without matching `tolerations` from landing on the node |
| `unschedulable` | Controlled by `cordon`/`uncordon`; stops new placements without killing running workloads |

The scheduler tracks authoritative `Allocatable = Capacity - SystemReserved` capacity and computes `Allocated` strictly from committed `Binding`s in SQLite, using per-tenant Deficit Round-Robin (DRR) fair queueing.

---

## WireGuard Mesh & Endpoint Roaming

Cross-node shared and overlay networks run over an encrypted WireGuard mesh interface:

- **Interface**: `wg-compute`
- **Default mesh CIDR**: `10.244.0.1/16`
- **Default UDP port**: `51820`
- **MTU / TCP MSS clamp**: `1420` / `1380`
- **Persistent keepalive**: `25s` (keeps NAT traversal mappings alive for personal devices behind home routers)

Curve25519 keypairs are generated in pure Go with RFC 7748 clamping (no external `wg` CLI required for key generation). When a laptop switches Wi-Fi networks or changes public IP, setting or updating `--wireguard-endpoint` (`COMPUTE_WIREGUARD_ENDPOINT`) lets peers roam automatically.

See [networking-and-ingress.md](networking-and-ingress.md) for bridge, nftables, DNS, and ingress details.

---

## Cross-Node Migration

Move a sandbox from one node to another using the declarative `Migration` resource:

```bash
compute migration create --sandbox <sandbox-id> --target-node <node-id>
compute migration list
compute migration get <migration-id>
compute migration delete <migration-id>
```

The `MigrationController` performs dual capacity reservation claims on the target node, transfers sparse SHA-256 delta chunks, atomically flips the sandbox `Binding` and `NetworkEndpoint`, and guarantees source-side teardown via finalizers.

---

## Disconnect, Sleep & Reconnect Resilience

Personal laptops and home servers sleep, change Wi-Fi IPs, or reboot. Compute handles intermittent nodes cleanly:

1. **Lightweight `NodeLease`**: Each `nodeagent` continuously renews a 5-second liveness lease (`RenewTime`, `LeaseDurationSec`, `Transitions`) over `/api/v1/nodelink`.
2. **Offline Detection**: When a lease expires, the control plane marks the node unready without immediately destroying its committed sandbox records or leaking IPs.
3. **Resume via Watch Replay**: On reconnect, `nodeagent` resumes its scoped `Watch(since_rv)` stream from its last observed `ResourceVersion`, converges local host state idempotently (`Status -> Spec`), and reports updated `Conditions`.
4. **Automatic Endpoint Roaming**: Updated WireGuard endpoints propagate to peers so overlay connectivity recovers as soon as the node wakes.

---

## Related Guides

- [networking-and-ingress.md](networking-and-ingress.md) — Netlink bridges, atomic `nftables`, WireGuard mesh, L7 Ingress, and Edge DNS
- [storage-and-artifacts.md](storage-and-artifacts.md) — Volumes, content-addressed `Artifact` registry, and base-image bootstrap
- [configuration.md](configuration.md) — `daemon.json`, `worker.env`, `COMPUTE_*` env vars, systemd units, and TLS
- [security-and-troubleshooting.md](security-and-troubleshooting.md) — `compute cluster doctor`, `HostJanitor`, and distro troubleshooting
