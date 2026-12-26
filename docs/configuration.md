# Configuration Reference

Compute uses layered configuration for both `computed` (control plane + optional embedded node) and `compute-worker` (standalone node daemon).

**Precedence** (lowest to highest):

1. Built-in defaults (`internal/config/config.go`)
2. JSON config file (`--config /etc/compute/daemon.json`)
3. `COMPUTE_*` environment variables (`internal/config/env.go`)
4. CLI flags

Unknown JSON fields are rejected strictly (`DisallowUnknownFields`).

---

## Control Plane Config (`ControlPlaneConfig` / `daemon.json`)

Default location for systemd installs: `/etc/compute/daemon.json`. See [`config/daemon.example.json`](../config/daemon.example.json) for a full template:

```json
{
  "mode": "all-in-one",
  "listen_addr": "127.0.0.1:8080",
  "data_dir": "/var/lib/compute",
  "db_path": "/var/lib/compute/compute.db",
  "artifacts_dir": "/var/lib/compute/artifacts",
  "admin_username": "admin",
  "token_ttl": "24h",
  "allowed_origin": "",
  "rate_limit_rps": 100,
  "rate_limit_burst": 200,
  "dns_enabled": false,
  "dns_listen_addr": ":53",
  "dns_base_domain": "",
  "dns_ingress_ip": "",
  "ingress_listen_addr": "",
  "tls_cert_file": "",
  "tls_key_file": "",
  "log_format": "json",
  "log_level": "info",
  "no_host_net": false,
  "node": {
    "pool_id": "default",
    "state_dir": "/var/lib/compute/node",
    "host_uplink_iface": "",
    "wireguard_endpoint": "",
    "no_cni": false,
    "no_dns": false,
    "dns_upstreams": ["1.1.1.1", "8.8.8.8"],
    "firecracker_bin": "/usr/local/bin/firecracker",
    "qemu_bin": "qemu-system-x86_64",
    "podman_bin": "podman",
    "podman_storage_dir": "/var/lib/compute/node/podman",
    "cgroup_root": "/sys/fs/cgroup/compute.slice",
    "min_free_disk_mb": 512
  }
}
```

### `ControlPlaneConfig` Fields

| JSON Field | Default | Description |
| --- | --- | --- |
| `mode` | `"all-in-one"` | `"all-in-one"` (embeds `nodeagent`) or `"control-plane"` (remote workers only) |
| `listen_addr` | `"127.0.0.1:8080"` | HTTP/WS listen address (`compute cluster init` defaults to `0.0.0.0:8080`) |
| `data_dir` | `"./data"` | Base directory; derives `db_path`, `artifacts_dir`, and `node.state_dir` |
| `db_path` | `<data_dir>/compute.db` | SQLite WAL database path |
| `artifacts_dir` | `<data_dir>/artifacts` | Content-addressed artifact blob store directory |
| `admin_username` | `"admin"` | Bootstrap admin account username |
| `admin_password` | *(env secret)* | Bootstrap admin password (keep in mode-`0600` env file) |
| `jwt_secret` | *(generated/env)* | HS256 JWT signing secret (keep in mode-`0600` env file) |
| `token_ttl` | `"24h"` | Positive Go duration for issued JWT tokens |
| `allowed_origin` | `""` | CORS `Access-Control-Allow-Origin` override |
| `rate_limit_rps` | `100` | Per-tenant APF steady-state requests per second |
| `rate_limit_burst` | `200` | Per-tenant APF burst token bucket size |
| `dns_enabled` | `false` | Enable optional authoritative Edge DNS responder |
| `dns_listen_addr` | `"127.0.0.1:1053"` | Edge DNS UDP/TCP bind address (typically `:53` when enabled) |
| `dns_base_domain` | `""` | Comma-separated zone(s); required when `dns_enabled` is `true` |
| `dns_ingress_ip` | `""` | Optional IP returned for zone apex / `api` / `gui` / `www` |
| `ingress_listen_addr` | `""` | Optional separate listen address for the L7 ingress reverse proxy |
| `tls_cert_file` | `""` | TLS certificate path (must be paired with `tls_key_file`) |
| `tls_key_file` | `""` | TLS private key path (must be paired with `tls_cert_file`) |
| `log_format` | `"json"` | `"json"` or `"text"` |
| `log_level` | `"info"` | `"debug"`, `"info"`, `"warn"`, or `"error"` |
| `no_host_net` | `false` | Disable privileged CNI/host mutation in `all-in-one` mode |
| `node` | *(see below)* | Embedded node configuration (used only when `mode == "all-in-one"`) |

---

## Node Config (`NodeConfig`)

Used both as the nested `node` block in `ControlPlaneConfig` and as the top-level JSON config for standalone `compute-worker`:

| JSON Field | Default | Description |
| --- | --- | --- |
| `server_url` | `""` | Control-plane WebSocket URL (`ws://<host>:8080/api/v1/nodelink`); required standalone |
| `token` | `""` | Node enrollment token (`COMPUTE_NODE_TOKEN`) |
| `node_id` | `"nod_<node_name>"` | Stable node identifier |
| `node_name` | `<hostname>` | Human-readable node name |
| `pool_id` | `"default"` | Node pool identifier |
| `state_dir` | `<data_dir>/node` | Node state directory; required standalone |
| `labels` | `{}` | Node metadata map (`key=value`) for scheduler placement |
| `wireguard_endpoint` | `""` | Advertised WireGuard UDP `host:port` endpoint |
| `host_uplink_iface` | `""` | Host uplink interface for NAT masquerade (auto-detected if empty) |
| `no_cni` | `false` | Disable host CNI/nftables mutation |
| `no_dns` | `false` | Disable scoped per-bridge DNS |
| `dns_upstreams` | *(system/configured)* | Upstream DNS resolver IPs |
| `firecracker_bin` | `"firecracker"` | Path or name of Firecracker binary |
| `qemu_bin` | `""` | Path or name of QEMU binary |
| `podman_bin` | `"podman"` | Path or name of Podman binary |
| `podman_storage_dir` | `<state_dir>/podman` | Podman graphroot/storage directory |
| `cgroup_root` | `"/sys/fs/cgroup/compute.slice"` | cgroup v2 hierarchy root |
| `artifact_base_url` | `""` | Override control-plane base URL for artifact pulls |
| `min_free_disk_mb` | `512` | Minimum free disk threshold for `disk_space` check / LRU eviction |
| `log_format` | `"json"` | `"json"` or `"text"` |
| `log_level` | `"info"` | `"debug"`, `"info"`, `"warn"`, or `"error"` |

---

## Secret Environment Files (Mode `0600`)

Keep credentials and enrollment tokens out of `daemon.json` and unit files:

- **Control plane**: `/etc/compute/compute.env` (`chmod 600`)
  ```dotenv
  COMPUTE_ADMIN_PASSWORD=<strong-secret>
  COMPUTE_JWT_SECRET=<strong-random-hex>
  ```
- **Worker node**: `/etc/compute/worker.env` (`chmod 600`)
  ```dotenv
  COMPUTE_SERVER_URL=ws://<control-plane>:8080/api/v1/nodelink
  COMPUTE_NODE_TOKEN=<enrollment-token>
  ```

---

## Complete `COMPUTE_*` Environment Variables

Every variable recognized by `internal/config/env.go`:

### Control-Plane Variables

| Variable | Type | Maps To |
| --- | --- | --- |
| `COMPUTE_DATA_DIR` | string | `data_dir` (also derives `db_path`, `artifacts_dir`, `node.state_dir`, `node.podman_storage_dir`) |
| `COMPUTE_MODE` | string | `mode` (`all-in-one` \| `control-plane`) |
| `COMPUTE_LISTEN` | string | `listen_addr` |
| `COMPUTE_DB_PATH` | string | `db_path` |
| `COMPUTE_ARTIFACTS_DIR` | string | `artifacts_dir` |
| `COMPUTE_ADMIN_USERNAME` | string | `admin_username` |
| `COMPUTE_ADMIN_PASSWORD` | string | `admin_password` |
| `COMPUTE_JWT_SECRET` | string | `jwt_secret` |
| `COMPUTE_TOKEN_TTL` | duration | `token_ttl` |
| `COMPUTE_ALLOWED_ORIGIN` | string | `allowed_origin` |
| `COMPUTE_RATE_LIMIT_RPS` | float | `rate_limit_rps` |
| `COMPUTE_RATE_LIMIT_BURST` | int | `rate_limit_burst` |
| `COMPUTE_DNS_ENABLED` | bool | `dns_enabled` (`true`/`false`, `1`/`0`, `yes`/`no`, `on`/`off`) |
| `COMPUTE_DNS_LISTEN` | string | `dns_listen_addr` |
| `COMPUTE_DNS_BASE_DOMAIN` | string | `dns_base_domain` (comma-separated) |
| `COMPUTE_DNS_INGRESS_IP` | string | `dns_ingress_ip` |
| `COMPUTE_INGRESS_LISTEN` | string | `ingress_listen_addr` |
| `COMPUTE_TLS_CERT_FILE` | string | `tls_cert_file` |
| `COMPUTE_TLS_KEY_FILE` | string | `tls_key_file` |
| `COMPUTE_LOG_FORMAT` | string | `log_format` (`json` \| `text`) |
| `COMPUTE_LOG_LEVEL` | string | `log_level` (`debug` \| `info` \| `warn` \| `error`) |
| `COMPUTE_NO_HOST_NET` | bool | `no_host_net` |

### Node / Worker Variables

| Variable | Type | Maps To |
| --- | --- | --- |
| `COMPUTE_SERVER_URL` | string | `server_url` |
| `COMPUTE_NODE_TOKEN` | string | `token` |
| `COMPUTE_NODE_ID` | string | `node_id` |
| `COMPUTE_NODE_NAME` | string | `node_name` |
| `COMPUTE_NODE_POOL` | string | `pool_id` |
| `COMPUTE_STATE_DIR` | string | `state_dir` |
| `COMPUTE_NODE_LABELS` | csv `k=v` | `labels` |
| `COMPUTE_WIREGUARD_ENDPOINT` | string | `wireguard_endpoint` |
| `COMPUTE_HOST_UPLINK_IFACE` | string | `host_uplink_iface` |
| `COMPUTE_NO_CNI` | bool | `no_cni` |
| `COMPUTE_NO_DNS` | bool | `no_dns` |
| `COMPUTE_DNS_UPSTREAMS` | csv | `dns_upstreams` |
| `COMPUTE_FIRECRACKER_BIN` | string | `firecracker_bin` |
| `COMPUTE_QEMU_BIN` | string | `qemu_bin` |
| `COMPUTE_PODMAN_BIN` | string | `podman_bin` |
| `COMPUTE_PODMAN_STORAGE_DIR` | string | `podman_storage_dir` |
| `COMPUTE_CGROUP_ROOT` | string | `cgroup_root` |
| `COMPUTE_ARTIFACT_BASE_URL` | string | `artifact_base_url` |
| `COMPUTE_MIN_FREE_DISK_MB` | int64 | `min_free_disk_mb` |
| `COMPUTE_LOG_FORMAT` | string | `log_format` |
| `COMPUTE_LOG_LEVEL` | string | `log_level` |

---

## CLI Flags

### `computed`

Subcommands: `computed version`, `computed doctor [--config <path>] [--data-dir <dir>]`.

| Flag | Description |
| --- | --- |
| `--config` | Path to JSON config file |
| `--mode` | `all-in-one` (default) or `control-plane` |
| `--listen` | HTTP listen address (default `127.0.0.1:8080`) |
| `--data-dir` | Data directory (default `./data`) |
| `--no-host-net` | Disable privileged CNI/host mutation in `all-in-one` mode |
| `--log-level` | `debug`, `info`, `warn`, `error` |
| `--log-format` | `json` or `text` |

### `compute-worker`

Subcommands: `compute-worker version`, `compute-worker doctor`.

| Flag | Description |
| --- | --- |
| `--config` | Path to JSON config file |
| `--server` | Control-plane WebSocket URL (`COMPUTE_SERVER_URL`) |
| `--token` | Node enrollment token (`COMPUTE_NODE_TOKEN`) |
| `--node-id` | Stable node ID (optional) |
| `--node-name` | Human-readable node name |
| `--pool` | Node pool ID (default `default`) |
| `--state-dir` | Node state directory |
| `--labels` | Comma-separated `key=value` labels |
| `--wireguard-endpoint` | Advertised WireGuard UDP endpoint (`host:port`) |
| `--no-cni` | Disable host CNI/nftables mutation |
| `--log-level` | `debug`, `info`, `warn`, `error` |
| `--log-format` | `json` or `text` |

---

## Systemd Units

Both units set `KillMode=process` so running sandbox hypervisor processes survive daemon restarts and upgrades, `LimitNOFILE=65536`, `TasksMax=infinity`, and `Restart=always`:

- **`config/systemd/computed.service`**: Loads `EnvironmentFile=-/etc/compute/compute.env`, runs `/usr/local/bin/computed --config /etc/compute/daemon.json`.
- **`config/systemd/compute-worker.service`**: Loads `EnvironmentFile=-/etc/compute/worker.env`, runs `/usr/local/bin/compute-worker --state-dir /var/lib/compute-worker`.

```bash
sudo systemctl status computed
sudo journalctl -u computed -f
sudo systemctl status compute-worker
sudo journalctl -u compute-worker -f
```

---

## TLS, Per-Tenant APF Rate Limiting & Prometheus Metrics

- **TLS**: Set both `tls_cert_file` and `tls_key_file` (or `COMPUTE_TLS_CERT_FILE` / `COMPUTE_TLS_KEY_FILE`) together. Setting only one fails validation on startup.
- **Per-Tenant APF Rate Limiting**: Every authenticated API request passes through `TenantRateLimiter` configured by `rate_limit_rps` (default `100`) and `rate_limit_burst` (default `200`).
- **Prometheus Metrics**: Scrape `GET /metrics` (unauthenticated) for control-plane HTTP, scheduler, node, and runtime telemetry.
