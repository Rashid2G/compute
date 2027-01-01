# Compute Documentation Handbook

Welcome to the Compute documentation. Compute is a CLI-first, Kubernetes-inspired microVM and container sandbox platform built for personal devices, homelabs, and multi-node server clusters.

## Start Here

| Guide | What You Will Learn |
| --- | --- |
| [Installation Guide](install.md) | Automated `scripts/install.sh` (roles: `all-in-one`, `control-plane`, `worker`, `cli`) and manual step-by-step setup for Ubuntu, Debian, Fedora, Arch Linux, and Rocky/Alma/RHEL 9. |
| [Architecture](architecture.md) | The 6 executables, control-plane vs. uniform `nodeagent` design, declarative resource model, and subsystem invariants. |
| [CLI Reference](cli-reference.md) | Every `compute` command, alias, subcommand, flag, global flag, and environment variable with copy-pasteable examples. |
| [Runtimes](runtimes.md) | Capabilities matrix and deep-dive for **Firecracker**, **QEMU**, and **Podman**, default bootstrap images, cgroup v2 isolation, rate limiters, and `compute-agent`. |

## Operations & Platform Guides

| Guide | What You Will Learn |
| --- | --- |
| [Multi-Node Clusters](multi-node.md) | Enrolling `compute-worker` nodes behind NAT/Tailscale, join tokens, node leases, WireGuard roaming, and sandbox migrations. |
| [Networking & Ingress](networking-and-ingress.md) | Isolated/Shared/Overlay networks, pure `netlink` + atomic `nftables`, scoped bridge DNS, L7 ingress routes, and port-forwards. |
| [Storage & Artifacts](storage-and-artifacts.md) | Content-addressed SHA-256 artifacts, single-flight `ArtifactCache`, and `local-ext4` persistent volumes and snapshots. |
| [Configuration](configuration.md) | Control-plane, worker, and CLI config files, environment variables, systemd units, and mode-`0600` secret files. |
| [Web GUI](web-gui.md) | Embedded React dashboard served by `computed` on `:8080`. |
| [API Reference](api-reference.md) | Declarative REST/WS endpoints, `Watch(since_rv)` streams, `/api/v1/nodelink`, `/api/v1/join/install.sh`, `/api/v1/downloads/*`, and `/metrics`. |
| [Security & Troubleshooting](security-and-troubleshooting.md) | Egress isolation, SELinux, `firewalld`, `compute cluster doctor`, janitor cleanup, and clean uninstall/reset. |

## Design Reference

- [RFC 0001: Clean-Slate Modular Architecture](rfc/0001-modular-architecture.md) — First-principles architecture specification, invariants, and verification plan.
