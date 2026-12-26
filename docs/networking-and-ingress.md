# Networking, Security Policies & Ingress

Compute's networking subsystem (`internal/cni` and `internal/ingress`) uses **pure netlink** interface management and **atomic `nftables`** transactions—with **zero `iptables` shell-outs**. Every runtime (Firecracker, QEMU, and Podman) receives the same L2/L3 anti-spoofing, isolation, egress firewall, NAT, and port-forwarding guarantees.

---

## Host Data Plane: Pure Netlink & Interface Naming

`internal/cni` creates and manages all virtual network devices directly via Linux netlink:

| Interface | Pattern | Purpose |
| --- | --- | --- |
| Bridge | `cmpbr-<vni>` | Per-network Linux bridge scoped to a VNI |
| VM TAP | `cmptap-*` | Deterministic hashed TAP device attached to Firecracker or QEMU microVMs |
| Container veth | `cmpveth-*` | Deterministic hashed veth pair attached to Podman container namespaces |
| Mesh Tunnel | `wg-compute` | Cross-node WireGuard overlay interface |

`HostJanitor` strictly limits cleanup to `cmptap-`, `cmpveth-`, and `cmpbr-` prefixes and explicitly protects `docker`, `br-`, `tailscale`, `eth`, `ens`, `enp`, `wg-compute`, and `lo`.

---

## Atomic `nftables` Policy (Zero `iptables`)

All Compute firewall and NAT rules live in two dedicated tables applied in a single atomic transaction:

1. **`table inet compute_cni`** — L3/L4 filtering, NAT masquerade, DNAT port-forwards, and TCP MSS clamping:
   - `input`: allows established/related, DHCP, gateway DNS on `<gateway-ip>:53`, and ICMP to the gateway; drops all other sandbox traffic targeting host ports.
   - `forward`: allows established/related, clamps TCP MSS (`1380`) over `wg-compute`, enforces peer isolation vs. shared/overlay acceptance, drops cross-bridge traffic, applies egress allow-CIDRs, and **blocks IMDS and private LAN egress** by default.
   - `prerouting`: DNAT rules for declarative `PortForward` resources.
   - `postrouting`: NAT masquerade for outbound sandbox traffic on the host uplink interface.
2. **`table bridge compute_cni_l2`** — L2 anti-spoofing and isolation:
   - Enforces per-interface **MAC anti-spoofing** (`l2_antispoof_mac`).
   - Drops IPv6 (`l2_drop_ipv6`) and restricts EtherTypes via allowlist (`l2_ether_allowlist`).
   - Drops rogue DHCP servers (`l2_drop_rogue_dhcp`) while allowing legitimate DHCP (`l2_allow_dhcp`).
   - Enforces **IP and ARP anti-spoofing** (`l2_antispoof_ip`, `l2_antispoof_arp_mac`, `l2_antispoof_arp_ip`).
   - Enforces L2 peer isolation drops (`l2_peer_isolated_drop`) on `Isolated` networks.

### Default Egress Protections

| Target | CIDR | Default Action |
| --- | --- | --- |
| Cloud Instance Metadata (IMDS) | `169.254.169.254/32` | **DROP** (`forward_imds_drop`) |
| Link-local | `169.254.0.0/16` | **DROP** |
| Private LAN (RFC 1918) | `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` | **DROP** (`forward_rfc1918_drop`, unless `AllowLAN` is enabled) |
| Loopback | `127.0.0.0/8` | **DROP** (`forward_loopback_drop`) |
| No-internet mode | All non-allowed destinations | **DROP** (`forward_no_internet_drop`) |

Because Compute owns only `compute_cni` and `compute_cni_l2`, unrelated host firewall rules managed by Docker, Podman, Tailscale, or `firewalld` are never flushed or altered.

> **Upgrading from older versions?** `compute cluster doctor` runs a `legacy_iptables` check to detect stale `COMPUTE_EGRESS`, `COMPUTE_HOST_IN`, `COMPUTE_ISO_FWD`, `COMPUTE_ISO_IN`, or `COMPUTE_ISO_OUT` rules and instructs you to remove them cleanly.

---

## Network Modes

| Mode | Scope | Peer-to-Peer | Typical Use |
| --- | --- | --- | --- |
| **`Isolated`** | Single node (`cmpbr-<vni>`) | Blocked at L2 & L3 | Multi-tenant sandboxes, untrusted builds |
| **`Shared`** | Single node (`cmpbr-<vni>`) | Allowed within same network | Local multi-sandbox stacks (app + DB) |
| **`Overlay`** | Multi-node (`cmpbr-<vni>` + `wg-compute`) | Allowed across nodes via WireGuard | Distributed services spanning laptops and servers |

Create and inspect networks with the CLI:

```bash
compute network list
compute network create --name app-net --cidr 10.200.0.0/24 --mode overlay
compute network get <network-id>
compute network delete <network-id>
```

Network endpoints are exposed at `GET /api/v1/networks/{id}/endpoints`.

---

## Scoped Per-Bridge DNS

Each network bridge runs a scoped DNS responder bound directly to `<gateway-ip>:53` (never binding a wildcard `:53`). This prevents port collisions with the optional Edge DNS responder, `systemd-resolved`, or dnsmasq on the host.

- Resolves peer sandbox names inside the same network.
- Forwards external queries to `dns_upstreams` (`COMPUTE_DNS_UPSTREAMS`, e.g. `1.1.1.1,8.8.8.8`).
- Can be disabled per node with `--no-dns` / `COMPUTE_NO_DNS=true`.

---

## WireGuard Mesh (`wg-compute`)

Multi-node overlay networks interconnect over `wg-compute`:

| Setting | Default | Notes |
| --- | --- | --- |
| Interface | `wg-compute` | Protected from `HostJanitor` cleanup |
| Mesh CIDR | `10.244.0.1/16` | Control-plane managed peer routes |
| Listen Port | UDP `51820` | Configurable via peer endpoint |
| MTU | `1420` | Leaves room for WireGuard UDP encapsulation |
| TCP MSS Clamp | `1380` | Prevents PMTU blackholes (`1420 - 40`) |
| Keepalive | `25s` | Keeps NAT mappings open for roaming laptops |

Keys are Curve25519 pairs generated in pure Go with RFC 7748 clamping.

---

## L7 Ingress Reverse Proxy

Expose HTTP/WebSocket applications running inside sandboxes declaratively using `IngressRoute` resources (`internal/ingress/proxy.go`):

```bash
compute ingress list
compute ingress create --sandbox <sandbox-id> --port 3000 --host app.example.com
compute ingress delete <ingress-id>
```

- Watched continuously by `internal/ingress` (no daemon restarts required).
- Supports a dedicated listener via `ingress_listen_addr` (`COMPUTE_INGRESS_LISTEN`), or shares the control-plane HTTP server.
- Routes traffic over raw binary `nodelink` tunnel streams to remote worker nodes with zero inbound ports required on workers.

---

## Edge DNS Responder & Tailscale Serve

### Edge DNS (`COMPUTE_DNS_ENABLED`)

Enable the optional authoritative Edge DNS responder (`internal/ingress/dns.go`) to resolve `<sandbox>.<username>.<base-domain>` and reserved labels (`api`, `gui`, `www`, zone apex):

```bash
COMPUTE_DNS_ENABLED=true
COMPUTE_DNS_LISTEN=:53
COMPUTE_DNS_BASE_DOMAIN=sbx.internal
COMPUTE_DNS_INGRESS_IP=100.64.0.10
```

See [dns-ssh.md](dns-ssh.md) and [domain-options.md](domain-options.md) for zone delegation choices (private Tailscale split DNS vs. owned domains vs. LAN forwarders).

### Tailscale Serve

`internal/ingress/tailscale.go` integrates with Tailscale Serve so private tailnet users can access the control plane or exposed sandbox apps over HTTPS (`https://<node>.<tailnet>.ts.net`) without exposing public ports.

---

## L4 Port Forwards (`compute port`)

Create host-level TCP/UDP DNAT port forwards into a sandbox endpoint:

```bash
compute port list
compute port create --sandbox <sandbox-id> --protocol tcp --listen-port 8080 --target-port 80
compute port delete <port-forward-id>
```

Port forwards are compiled atomically into `table inet compute_cni` (`prerouting` DNAT + `forward` accept rules).

---

## Related Guides

- [dns-ssh.md](dns-ssh.md) — Hostname scheme, Edge DNS answers, and SSH by hostname
- [domain-options.md](domain-options.md) — Comparing private zones, owned domains, and MagicDNS
- [multi-node.md](multi-node.md) — WireGuard mesh setup and roaming personal devices
- [security-and-troubleshooting.md](security-and-troubleshooting.md) — `nftables` diagnostics and `legacy_iptables` check
