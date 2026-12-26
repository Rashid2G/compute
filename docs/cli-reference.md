# CLI Reference (`compute`)

`compute` is the primary interface for managing Compute clusters, sandboxes, nodes, networks, volumes, jobs, artifacts, migrations, ingress routes, and port-forwards.

```text
compute [global flags] <command> [subcommand] [flags]
```

Global flags can appear before or after subcommands (respecting `--` as end-of-flags).

---

## Global Flags & Environment Variables

| Flag | Environment Variable | Description |
| --- | --- | --- |
| `--server <url>` | `COMPUTE_API_URL` | Control-plane API URL. |
| `--token <token>` | `COMPUTE_API_TOKEN` | Bearer token or API key. |
| `--profile <name>` | `COMPUTE_PROFILE` | Profile name in `config.json`. |
| `--tenant <id>` | `COMPUTE_TENANT` | Default tenant ID. |
| `--config <path>` | `COMPUTE_CONFIG` | Path to CLI `config.json`. |
| `--json` | — | Emit structured JSON output. |
| `-h`, `--help` | — | Show help and exit. |

`compute cluster join` also reads `COMPUTE_NODE_TOKEN` when `--token` is omitted.

---

## Command Summary

| Command | Aliases | Subcommands |
| --- | --- | --- |
| `auth` | — | `login`, `whoami`, `token` |
| `cluster` | `bootstrap` | `init`, `join`, `doctor`, `images`, `token`, `reset` |
| `sandbox` | `sbx`, `vm` | `list`, `create`, `get`, `start`, `stop`, `pause`, `resume`, `hibernate`, `delete`, `exec`, `console`, `ssh`, `watch` |
| `node` | `nodes` | `list`, `get`, `cordon`, `uncordon`, `delete`, `token` |
| `network` | `net`, `networks` | `list`, `create`, `get`, `delete`, `endpoints` |
| `volume` | `vol`, `volumes` | `list`, `create`, `get`, `resize`, `delete`, `snapshot`, `attach`, `detach` |
| `job` | `jobs` | `list`, `create`, `get`, `delete` |
| `artifact` | `artifacts` | `list`, `create`, `get`, `delete` |
| `migration` | `migrations` | `list`, `create`, `get`, `delete` |
| `ingress` | — | `list`, `create`, `delete` |
| `port` | `ports` | `list`, `create`, `delete` |
| `status` | — | Cluster health, readiness, and resource overview |
| `version` | — | CLI and server version (`--client` skips server query) |

---

## `status` & `version`

```bash
compute status
compute status --json
compute version
compute version --client
```

---

## `auth`

Manage CLI authentication and saved profiles.

- `compute auth login [--username <u>] [--password <p>] [--api-key <key>] [--set-current=true]`
- `compute auth whoami`
- `compute auth token`

```bash
compute --server http://127.0.0.1:8080 auth login --username admin
compute auth login --api-key "<token>" --profile prod
compute auth whoami
compute auth token
```

---

## `cluster` (alias: `bootstrap`)

Initialize clusters, join workers, run host checks, manage base images, and reset local state.

### `cluster init`

Flags: `--mode <all-in-one|control-plane>` (default `all-in-one`), `--listen <addr>` (default `0.0.0.0:8080`), `--data-dir <dir>` (default `/var/lib/compute`), `--admin-password <pw>` (default `admin`), `--skip-images`, `--systemd`, `--no-systemd`.

```bash
sudo compute cluster init --mode all-in-one --listen 127.0.0.1:8080
sudo compute cluster init --mode control-plane --skip-images
```

### `cluster join <server-url>`

Flags: `--token <tok>` (or `COMPUTE_NODE_TOKEN`), `--node-name <name>`, `--pool <pool>` (default `default`), `--state-dir <dir>` (default `/var/lib/compute-worker`), `--wireguard-endpoint <host:port>`, `--skip-images`, `--systemd`, `--no-systemd`.

```bash
sudo COMPUTE_NODE_TOKEN="<token>" compute cluster join http://<control-plane>:8080 --node-name laptop-1 --pool default
```

### `cluster doctor`

Flags: `--data-dir <dir>` (default `/var/lib/compute`).

```bash
compute cluster doctor
compute cluster doctor --json
```

### `cluster images`

Flags: `--images-dir <dir>` (default `/var/lib/compute/images`), `--skip-qemu`.

```bash
sudo compute cluster images
sudo compute cluster images --skip-qemu
```

### `cluster token`

- `compute cluster token create [--name <n>] [--pool <p>] [--single-use] [--ttl <sec>] [--label k=v]` (defaults: `--name worker-join`, `--pool default`, `--ttl 86400`)
- `compute cluster token list` (alias: `ls`)
- `compute cluster token delete <token-id>` (alias: `rm`)

```bash
compute cluster token create --name worker-1 --pool default --single-use --ttl 3600
compute cluster token list
compute cluster token delete <token-id>
```

### `cluster reset`

Flags: `--data-dir <dir>` (default `/var/lib/compute`), `--state-dir <dir>` (default `/var/lib/compute-worker`), `--yes`.

```bash
sudo compute cluster reset --yes
```

---

## `sandbox` (aliases: `sbx`, `vm`)

### Subcommands

- `list` (alias: `ls`)
- `create` — `--name <n>` (required), `--count <n>` (default `1`; bulk API when `> 1`), `--runtime <firecracker|qemu|podman>` (default `firecracker`), `--image <ref>`, `--milli-vcpu <m>` (default `1000`), `--memory-mb <mb>` (default `512`), `--disk-mb <mb>` (default `4096`), `--network <id>`, `--pool <id>`, `--node <id>`, `--desired-state <Running|Stopped|Suspended>` (default `Running`), `--label k=v` (repeatable)
- `get <sandbox-id>` (alias: `inspect`)
- `start | stop | pause | resume | hibernate | delete <sandbox-id> [...]` (`delete` alias: `rm`; multiple IDs use the bulk API)
- `exec [--user <u>] [--workdir <dir>] [--timeout <sec>] [--env K=V] <sandbox-id> -- <cmd...>`
- `console [--rows <n>] [--cols <n>] <sandbox-id>` (defaults: `24x80`)
- `ssh [--user <u>] [-i <identity>] [--print] <sandbox-id> [args...]` (default user: `root`)
- `watch [--since-rv <rv>] [--limit <n>]`

```bash
compute sbx create --name web --runtime firecracker --milli-vcpu 1000 --memory-mb 512 --label role=api
compute sbx create --name bench --count 5 --runtime podman --image docker.io/library/alpine:3.20
compute sbx exec <sandbox-id> --user root --workdir /tmp -- uname -a
compute sbx console <sandbox-id> --rows 40 --cols 120
compute sbx hibernate <sandbox-id>
compute sbx watch --limit 10
```

---

## `node` (alias: `nodes`)

- `list` (alias: `ls`)
- `get <node-id>` (alias: `inspect`)
- `cordon <node-id>` / `uncordon <node-id>`
- `delete <node-id>` (alias: `rm`)
- `token create --name <n> [--pool <p>] [--single-use] [--ttl <sec>] [--label k=v]` (default TTL: `3600`)
- `token list` (alias: `ls`)

```bash
compute node list
compute node cordon <node-id>
compute node uncordon <node-id>
compute node token create --name gpu-box --label gpu=true --single-use
```

---

## `network` (aliases: `net`, `networks`)

- `list` (alias: `ls`)
- `create --name <n> --cidr <cidr> [--gateway <ip>] [--vni <n>] [--mode <Isolated|Shared|Overlay>] [--dns-zone <zone>] [--mtu <n>] [--allow-internet=true] [--allow-lan=false] [--allow-imds=false]`
- `get <network-id>` (alias: `inspect`)
- `delete <network-id>` (alias: `rm`)
- `endpoints <network-id>` (alias: `ep`)

```bash
compute net create --name dev-mesh --cidr 10.42.0.0/24 --mode Overlay --dns-zone dev.local
compute net endpoints <network-id>
```

---

## `volume` (aliases: `vol`, `volumes`)

- `list` (alias: `ls`)
- `create --name <n> [--size-mb <mb>] [--storage-class <cls>] [--node <node-id>] [--read-only]` (default: `1024` MB)
- `get <volume-id>` (alias: `inspect`)
- `resize <volume-id> --size-mb <mb>`
- `delete <volume-id>` (alias: `rm`)
- `snapshot <volume-id> [--name <n>] [--description <d>] [--list]` (alias: `snap`)
- `attach <volume-id> --sandbox <sandbox-id> [--mount <path>] [--read-only]` (default mount: `/mnt/data`)
- `detach <volume-id>`

```bash
compute vol create --name pgdata --size-mb 8192 --storage-class local-ext4
compute vol attach <volume-id> --sandbox <sandbox-id> --mount /var/lib/postgresql/data
compute vol snapshot <volume-id> --name pre-upgrade
```

---

## `job` (alias: `jobs`)

- `list` (alias: `ls`)
- `create --name <n> [--image <ref>] [--runtime <firecracker|qemu|podman>] [--command <csv>] [--retries <n>] [--timeout <sec>] [--milli-vcpu <m>] [--memory-mb <mb>] [--disk-mb <mb>] [-- cmd...]`
- `get <job-id>` (alias: `inspect`)
- `delete <job-id>` (alias: `rm`)

```bash
compute job create --name build --runtime podman --image docker.io/library/alpine:3.20 --command "sh,-c,echo ok"
```

---

## `artifact` (alias: `artifacts`)

- `list` (alias: `ls`)
- `create --name <n> --digest <sha256> [--kind <kind>] [--arch <arch>] [--size <bytes>] [--source-url <url>] [--visibility <private|...>]` (defaults: `--kind rootfs-ext4`, `--arch amd64`, `--visibility private`)
- `get <artifact-id>` (alias: `inspect`)
- `delete <artifact-id>` (alias: `rm`)

---

## `migration` (alias: `migrations`)

- `list` (alias: `ls`)
- `create [--name <n>] --sandbox <sandbox-id> [--target-node <node-id>] [--target-pool <pool-id>] [--strategy <Cold|PreCopy>]` (default strategy: `Cold`)
- `get <migration-id>` (alias: `inspect`)
- `delete <migration-id>` (alias: `rm`)

```bash
compute migration create --sandbox <sandbox-id> --target-node <node-id> --strategy Cold
```

---

## `ingress` & `port` (alias: `ports`)

### `ingress`

- `list` (alias: `ls`)
- `create --name <n> --sandbox <sandbox-id> --host <hostname> [--path <prefix>] [--port <n>] [--tls] [--public]` (default port: `80`)
- `delete <ingress-id>` (alias: `rm`)

### `port`

- `list` (alias: `ls`)
- `create --name <n> --sandbox <sandbox-id> [--protocol <tcp|udp>] [--listen <port>] --target <port> [--public]` (default protocol: `tcp`)
- `delete <port-id>` (alias: `rm`)

```bash
compute ingress create --name web --sandbox <sandbox-id> --host app.example.com --port 3000 --tls --public
compute port create --name ssh --sandbox <sandbox-id> --protocol tcp --listen 2222 --target 22
```
