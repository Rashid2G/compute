# Sandbox DNS Names & SSH by Hostname

Every sandbox can be given a stable, routable hostname of the form:

```text
<sandbox>.<username>.<base-domain>
```

For example, with `COMPUTE_DNS_BASE_DOMAIN=sandboxes.example.com`, a sandbox named `myvm` owned by `alice` is reachable at:

```bash
ssh compute@myvm.alice.sandboxes.example.com
```

> **Note:** `*.ts.net` domains cannot be delegated as split-DNS zones from tailnet clients because MagicDNS answers `*.ts.net` authoritatively. Use a custom/private zone (e.g. `sbx.internal` or `sandboxes.example.com`) for nested per-user subdomains. See [domain-options.md](domain-options.md).

For the full host networking stack (pure netlink `cmpbr-<vni>` bridges, atomic `nftables`, WireGuard mesh `wg-compute`, scoped per-bridge DNS, L7 Ingress, and L4 `compute port`), see [networking-and-ingress.md](networking-and-ingress.md).

---

## Configuration

Enable the optional authoritative Edge DNS responder (`internal/ingress/dns.go`) via `/etc/compute/daemon.json` or environment variables:

```json
{
  "listen_addr": "0.0.0.0:8080",
  "dns_enabled": true,
  "dns_listen_addr": ":53",
  "dns_base_domain": "sandboxes.example.com",
  "dns_ingress_ip": "100.64.0.10",
  "ingress_listen_addr": ":80"
}
```

Or in `/etc/compute/compute.env`:

```dotenv
COMPUTE_DNS_ENABLED=true
COMPUTE_DNS_LISTEN=:53
COMPUTE_DNS_BASE_DOMAIN=sandboxes.example.com
COMPUTE_DNS_INGRESS_IP=100.64.0.10
COMPUTE_INGRESS_LISTEN=:80
```

> **No Port Collision with Scoped Bridge DNS**: Per-network bridge DNS binds strictly to `<gateway-ip>:53` rather than wildcard `:53`, so it coexists cleanly with Edge DNS.

---

## What Edge DNS Answers

| Name | Answer |
| --- | --- |
| `<zone>` (apex) | `dns_ingress_ip` (or control-plane host IP) |
| `api.<zone>` | Control-plane API (`:8080` or proxied via `ingress_listen_addr`) |
| `gui.<zone>`, `www.<zone>` | Embedded Web Dashboard |
| `<sandbox>.<username>.<zone>` | Sandbox IP (overlay/guest IP) |

Anything else inside the zone returns `NXDOMAIN`.

---

## Why SSH Routing Happens in DNS

SSH carries no hostname (`Host:` header or TLS SNI), so a TCP listener cannot distinguish subdomains. Answering `<sandbox>.<username>.<zone>` with the sandbox's own routable IP lets standard `ssh` and `compute ssh` connect directly.

---

## HTTP Ingress & Reserved Labels

The built-in L7 Ingress reverse proxy (`internal/ingress/proxy.go`) handles HTTP/WebSocket routing by `Host` header:

| Host | Served By |
| --- | --- |
| `<zone>` apex, `gui.<zone>`, `www.<zone>` | Embedded Web Dashboard (`computed` on `:8080`) |
| `api.<zone>` | Control-plane REST/WS API (`computed` on `:8080`) |
| `<route-host>` | Declarative `IngressRoute` (`compute ingress create`) proxied over `nodelink` binary tunnel |

See [networking-and-ingress.md](networking-and-ingress.md) for L7 Ingress, Tailscale Serve, and L4 DNAT port forwards.

---

## Making the Zone Reachable

- **Tailscale split DNS (recommended for private zones)**: In Tailscale Admin -> DNS -> Nameservers, add a custom nameserver pointing to the control plane's tailnet IP and restrict it to your zone (e.g. `sbx.internal`).
- **DNS provider delegation**: Create an `NS` record and glue `A` record pointing the delegated subdomain to the control-plane host (exposing UDP/TCP `53`).
- **LAN**: Point clients or your router's conditional forwarder to the control-plane host's LAN IP.
