# Domain Options for `<sandbox>.<username>.<zone>`

This guide compares zone options for sandbox hostnames and L7 HTTP ingress using Compute's Edge DNS responder (`internal/ingress/dns.go`) and L7 Ingress proxy (`internal/ingress/proxy.go`).

For the full networking stack (bridges, atomic `nftables`, WireGuard mesh, and Ingress), see [networking-and-ingress.md](networking-and-ingress.md) and [dns-ssh.md](dns-ssh.md).

---

## Summary

| Option | Works? | Best For |
| --- | --- | --- |
| **A. Private zone (`*.internal`) via Tailscale split DNS** | **Yes (recommended)** | Zero-cost tailnet-only nested names |
| **B. Domain you own (split DNS and/or NS delegation)** | **Yes** | Nested names plus public TLS / LAN access |
| **C. Per-sandbox MagicDNS device names (`*.ts.net`)** | **Yes (single label)** | Tailscale-only fallback without nesting |
| **D. Public DNS provider A records per sandbox** | Not recommended | Adds API complexity without creating routing |
| **E. Tailscale `extraDNSRecords` under `ts.net`** | **No** | MagicDNS rejects `ts.net` overrides |

---

## Option A: Private Zone via Tailscale Split DNS (Recommended)

Use a reserved private zone such as `sbx.internal` in `/etc/compute/compute.env`:

```dotenv
COMPUTE_DNS_ENABLED=true
COMPUTE_DNS_LISTEN=:53
COMPUTE_DNS_BASE_DOMAIN=sbx.internal
COMPUTE_DNS_INGRESS_IP=100.64.0.10
```

Or in `/etc/compute/daemon.json`:

```json
{
  "listen_addr": "0.0.0.0:8080",
  "dns_enabled": true,
  "dns_listen_addr": ":53",
  "dns_base_domain": "sbx.internal",
  "dns_ingress_ip": "100.64.0.10"
}
```

Delegate `sbx.internal` in Tailscale Admin -> DNS -> Nameservers -> Add custom nameserver (`100.64.0.10`, restricted to search domain `sbx.internal`), then test:

```bash
dig @100.100.100.100 myvm.alice.sbx.internal A
dig @100.100.100.100 gui.sbx.internal A
ssh compute@myvm.alice.sbx.internal
```

---

## Option B: A Domain You Own

- **Tailnet-only**: Add `sandbox.<your-domain>` to `COMPUTE_DNS_BASE_DOMAIN` and configure Tailscale split DNS to point at the control plane's tailnet IP.
- **Public/LAN delegation**: Add `NS` + glue `A` records pointing to the control-plane host and expose UDP/TCP `53` and HTTP/HTTPS (`80`/`443` or your reverse proxy fronting `:8080` and `ingress_listen_addr`).

```dns
sandboxes.example.com.      IN NS  ns1.sandboxes.example.com.
ns1.sandboxes.example.com.  IN A   <public-ip-of-control-plane>
```

---

## TLS Termination

Either configure TLS directly on `computed` (`COMPUTE_TLS_CERT_FILE` and `COMPUTE_TLS_KEY_FILE` together), or terminate TLS with Caddy, nginx, Traefik, or **Tailscale Serve** fronting `http://127.0.0.1:8080`.

---

## Related Guides

- [networking-and-ingress.md](networking-and-ingress.md) — Netlink bridges, `nftables`, WireGuard, Ingress, and `compute port`
- [dns-ssh.md](dns-ssh.md) — Edge DNS records and SSH routing
- [configuration.md](configuration.md) — All `COMPUTE_DNS_*` and `COMPUTE_TLS_*` variables
