#!/usr/bin/env bash
# Read-only preflight checks for a Compute host.
# Reports missing capabilities, kernel modules, runtimes, or port conflicts
# with actionable remediation without mutating host state.
#
# Usage:
#   ./scripts/preflight.sh [--mode auto|native|docker]
set -uo pipefail

MODE="auto"
while [ $# -gt 0 ]; do
    case "$1" in
        --mode)
            MODE="${2:?--mode requires a value: auto, native, or docker}"
            shift 2
            ;;
        --mode=*)
            MODE="${1#*=}"
            shift
            ;;
        -h|--help)
            awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
            exit 0
            ;;
        *)
            echo "Unknown option: $1 (usage: preflight.sh [--mode auto|native|docker])" >&2
            exit 2
            ;;
    esac
done

case "${MODE}" in
    auto|native|docker) ;;
    *)
        echo "Error: invalid --mode '${MODE}' (expected auto, native, or docker)" >&2
        exit 2
        ;;
esac

FAILED=0
WARNED=0

say_ok()   { printf '  [OK]   %s\n' "$*"; }
say_warn() { printf '  [WARN] %s\n' "$*"; WARNED=$((WARNED + 1)); }
say_fail() { printf '  [FAIL] %s\n' "$*"; FAILED=$((FAILED + 1)); }
say_info() { printf '  [INFO] %s\n' "$*"; }

section() { printf '\n==> %s\n' "$*"; }

EFFECTIVE_MODE="${MODE}"
if [ "${EFFECTIVE_MODE}" = "auto" ]; then
    if command -v computed >/dev/null 2>&1 || [ -f /etc/systemd/system/computed.service ] || [ -f /etc/systemd/system/compute-worker.service ] || ! command -v docker >/dev/null 2>&1; then
        EFFECTIVE_MODE="native"
    elif [ -f docker-compose.yml ] && [ -f .env ]; then
        EFFECTIVE_MODE="docker"
    else
        EFFECTIVE_MODE="native"
    fi
fi

if [ "${EFFECTIVE_MODE}" = "docker" ] && [ -f .env ]; then
    set -a
    # shellcheck disable=SC1091
    . ./.env
    set +a
fi

if [ "${EFFECTIVE_MODE}" = "native" ]; then
    if [ "$(id -u)" -eq 0 ]; then
        DATA_DIR="${COMPUTE_DATA_DIR:-/var/lib/compute}"
    else
        DATA_DIR="${COMPUTE_DATA_DIR:-${HOME}/.compute}"
    fi
else
    DATA_DIR="${COMPUTE_HOST_DATA_DIR:-./data}"
fi

BIND_ADDRESS="${COMPUTE_BIND_ADDRESS:-127.0.0.1}"
API_PORT="${COMPUTE_API_PORT:-8080}"
if [ -n "${COMPUTE_LISTEN:-}" ]; then
    case "${COMPUTE_LISTEN}" in
        *:*)
            BIND_ADDRESS="${COMPUTE_LISTEN%:*}"
            [ -n "${BIND_ADDRESS}" ] || BIND_ADDRESS="0.0.0.0"
            API_PORT="${COMPUTE_LISTEN##*:}"
            ;;
    esac
fi
DNS_ENABLED="${COMPUTE_DNS_ENABLED:-false}"
DNS_LISTEN="${COMPUTE_DNS_LISTEN:-127.0.0.1:1053}"
INGRESS_LISTEN="${COMPUTE_INGRESS_LISTEN:-${COMPUTE_EDGE_LISTEN:-}}"

have_cmd() {
    command -v "$1" >/dev/null 2>&1 || [ -x "/sbin/$1" ] || [ -x "/usr/sbin/$1" ] || [ -x "/usr/local/bin/$1" ]
}

resolve_cmd() {
    PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin" command -v "$1" 2>/dev/null || true
}

version_ge() {
    [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]
}

port_in_use() {
    local port="$1" proto="${2:-tcp}" bind_addr="${3:-}"
    command -v ss >/dev/null 2>&1 || return 1
    local addrs
    if [ "${proto}" = "udp" ]; then
        addrs="$(ss -H -lun 2>/dev/null | awk '{print $4}')"
    else
        addrs="$(ss -H -ltn 2>/dev/null | awk '{print $4}')"
    fi
    [ -n "${addrs}" ] || return 1
    if [ -z "${bind_addr}" ] || [ "${bind_addr}" = "0.0.0.0" ] || [ "${bind_addr}" = "*" ] || [ "${bind_addr}" = "::" ] || [ "${bind_addr}" = "[::]" ]; then
        printf '%s\n' "${addrs}" | grep -Eq "[:.]${port}$"
        return $?
    fi
    local escaped_bind
    escaped_bind="$(printf '%s' "${bind_addr}" | sed 's/[.[\\*^$()+?{|]/\\&/g')"
    printf '%s\n' "${addrs}" | grep -Eq "^(0\.0\.0\.0|\\*|\\[::\\]|::|${escaped_bind})(:|\\.)${port}$"
}

section "Operating system and architecture"
say_info "preflight mode: ${EFFECTIVE_MODE} (requested: ${MODE})"
if [ "$(uname -s)" = "Linux" ]; then
    say_ok "Linux $(uname -r)"
else
    say_fail "Compute requires Linux (found $(uname -s))"
fi

ARCH="$(uname -m)"
case "${ARCH}" in
    x86_64|amd64)
        QEMU_SYS_BIN="qemu-system-x86_64"
        say_ok "architecture x86_64"
        ;;
    aarch64|arm64)
        QEMU_SYS_BIN="qemu-system-aarch64"
        say_ok "architecture arm64"
        ;;
    *)
        QEMU_SYS_BIN="qemu-system-x86_64"
        say_fail "unsupported architecture ${ARCH}: use x86_64 or arm64"
        ;;
esac

DOCKER_OK=0
if [ "${EFFECTIVE_MODE}" = "native" ]; then
    section "Compute binaries, runtimes, and systemd"
    for bin_name in computed compute compute-worker compute-agent; do
        bin_found="$(resolve_cmd "${bin_name}")"
        if [ -n "${bin_found}" ]; then
            say_ok "${bin_name} binary found: ${bin_found}"
        else
            say_info "${bin_name} not yet installed in PATH (run sudo ./scripts/install.sh)"
        fi
    done

    if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
        say_ok "systemd is active"
    else
        say_warn "systemd is not active; computed/compute-worker can run as a foreground or background daemon"
    fi

    # Sandbox runtimes: Firecracker, QEMU (including RHEL/Rocky/Alma /usr/libexec/qemu-kvm), Podman
    RUNTIMES_AVAILABLE=0
    fc_found="$(resolve_cmd firecracker)"
    if [ -n "${fc_found}" ]; then
        say_ok "Firecracker runtime binary found: ${fc_found}"
        RUNTIMES_AVAILABLE=$((RUNTIMES_AVAILABLE + 1))
    else
        say_info "Firecracker not yet installed (scripts/install.sh downloads Firecracker v1.17.0 automatically)"
    fi

    qemu_found="$(resolve_cmd "${QEMU_SYS_BIN}")"
    if [ -z "${qemu_found}" ] && [ -x /usr/libexec/qemu-kvm ]; then
        qemu_found="/usr/libexec/qemu-kvm"
    fi
    if [ -n "${qemu_found}" ]; then
        say_ok "QEMU runtime binary found: ${qemu_found}"
        RUNTIMES_AVAILABLE=$((RUNTIMES_AVAILABLE + 1))
    else
        say_info "QEMU binary (${QEMU_SYS_BIN} or /usr/libexec/qemu-kvm) not installed (optional; scripts/install.sh installs it)"
    fi
    if have_cmd qemu-img; then
        say_ok "qemu-img available"
    else
        say_info "qemu-img not found (needed to generate qemu.qcow2 base image for QEMU sandboxes)"
    fi

    podman_found="$(resolve_cmd podman)"
    if [ -n "${podman_found}" ]; then
        say_ok "Podman container runtime found: ${podman_found}"
        RUNTIMES_AVAILABLE=$((RUNTIMES_AVAILABLE + 1))
    else
        say_info "Podman not installed (optional container runtime; scripts/install.sh installs it)"
    fi

    for net_cmd in ip nft; do
        if have_cmd "${net_cmd}"; then
            say_ok "${net_cmd} available"
        else
            say_warn "${net_cmd} not found (install iproute2 and nftables for Compute CNI networking)"
        fi
    done
    if have_cmd wg; then
        say_ok "wg (wireguard-tools) available"
    else
        say_info "wg CLI not found (optional; Compute configures wg-compute directly over netlink)"
    fi
else
    section "Docker and Compose"
    if command -v docker >/dev/null 2>&1; then
        DOCKER_VERSION="$(docker version --format '{{.Server.Version}}' 2>/dev/null || true)"
        if [ -n "${DOCKER_VERSION}" ]; then
            DOCKER_OK=1
            if version_ge "${DOCKER_VERSION}" "24.0.0"; then
                say_ok "Docker Engine ${DOCKER_VERSION}"
            else
                say_fail "Docker Engine ${DOCKER_VERSION} is too old (need 24.0+)"
            fi
            if docker info --format '{{json .SecurityOptions}}' 2>/dev/null | grep -q rootless; then
                say_fail "rootless Docker is not supported; use rootful Docker Engine"
            else
                say_ok "rootful Docker Engine"
            fi
        else
            say_fail "cannot talk to the Docker daemon (is it running? is your user in the docker group?)"
        fi
    else
        say_fail "docker not found: install Docker Engine 24+ (https://docs.docker.com/engine/install/)"
    fi

    if docker compose version >/dev/null 2>&1; then
        COMPOSE_VERSION="$(docker compose version --short 2>/dev/null | sed 's/^v//')"
        if version_ge "${COMPOSE_VERSION}" "2.20.0"; then
            say_ok "Docker Compose ${COMPOSE_VERSION}"
        else
            say_fail "Docker Compose ${COMPOSE_VERSION} is too old (need 2.20+ for cgroup: host)"
        fi
    else
        say_fail "docker compose v2 not found: install the Compose plugin"
    fi
fi

section "Virtualization (KVM)"
if [ -c /dev/kvm ]; then
    if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
        say_ok "/dev/kvm character device is read/write"
    elif [ "${EFFECTIVE_MODE}" = "native" ]; then
        say_warn "/dev/kvm is not read/write for $(id -un); root systemd services can access it (for rootless --user installs, run: sudo usermod -aG kvm $(id -un))"
    elif [ "${DOCKER_OK}" = "1" ]; then
        say_warn "/dev/kvm is not read/write for $(id -un); the privileged container receives /dev/kvm directly"
    else
        say_fail "/dev/kvm is not read/write for $(id -un): add your user to the kvm group (sudo usermod -aG kvm $(id -un))"
    fi
else
    if have_cmd podman; then
        say_warn "/dev/kvm missing: Firecracker/QEMU microVMs require VT-x/AMD-V, though Podman container sandboxes can still run"
    else
        say_fail "/dev/kvm missing: enable VT-x/AMD-V (or install Podman for container-only sandboxes)"
    fi
fi
if grep -Eq 'vmx|svm' /proc/cpuinfo 2>/dev/null; then
    say_ok "CPU virtualization flags (vmx/svm) reported by /proc/cpuinfo"
elif [ "${ARCH}" = "aarch64" ] || [ "${ARCH}" = "arm64" ]; then
    say_info "ARM64 host (/proc/cpuinfo does not report x86 vmx/svm flags)"
else
    say_warn "no vmx/svm flags in /proc/cpuinfo (nested virtualization may be disabled)"
fi

section "cgroups v2"
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
    CONTROLLERS="$(cat /sys/fs/cgroup/cgroup.controllers)"
    say_ok "cgroup v2 unified hierarchy (${CONTROLLERS:-no controllers listed})"
    for want in cpu memory pids; do
        case " ${CONTROLLERS} " in
            *" ${want} "*) ;;
            *) say_warn "cgroup controller '${want}' is not enabled at root; resource limits may be best-effort" ;;
        esac
    done
else
    say_fail "cgroup v2 not mounted at /sys/fs/cgroup (cgroup v1 hosts are unsupported)"
fi

section "Kernel modules and sysctls"
module_available() {
    local modprobe_bin modinfo_bin
    modprobe_bin="$(resolve_cmd modprobe)"
    modinfo_bin="$(resolve_cmd modinfo)"
    if [ -n "${modprobe_bin}" ] && "${modprobe_bin}" -n "$1" >/dev/null 2>&1; then
        return 0
    fi
    [ -n "${modinfo_bin}" ] && "${modinfo_bin}" "$1" >/dev/null 2>&1
}

for module in kvm vhost_vsock wireguard tun nf_tables; do
    if [ -d "/sys/module/${module}" ]; then
        say_ok "module ${module} loaded"
    elif [ "${module}" = "kvm" ] && [ -c /dev/kvm ]; then
        say_ok "KVM built into kernel (/dev/kvm present)"
    elif [ "${module}" = "tun" ] && [ -c /dev/net/tun ]; then
        say_ok "TUN available (/dev/net/tun present)"
    elif module_available "${module}"; then
        say_warn "module ${module} available but not loaded: run sudo ./scripts/host-prepare.sh"
    elif [ "${module}" = "vhost_vsock" ]; then
        say_warn "module vhost_vsock unavailable; QEMU in-guest compute-agent requires vhost_vsock"
    elif [ "${module}" = "wireguard" ]; then
        say_warn "module wireguard unavailable; cross-node overlay mesh requires kernel WireGuard support"
    elif [ "${module}" = "kvm" ]; then
        say_warn "module kvm unavailable; hardware-virtualized VMs will not run without KVM"
    else
        say_fail "module ${module} unavailable: install linux-modules-extra or enable ${module} in your kernel"
    fi
done

SYSCTL_BIN="$(resolve_cmd sysctl)"
if [ -n "${SYSCTL_BIN}" ]; then
    if [ "$("${SYSCTL_BIN}" -n net.ipv4.ip_forward 2>/dev/null || echo 0)" = "1" ]; then
        say_ok "net.ipv4.ip_forward=1"
    else
        say_warn "net.ipv4.ip_forward is 0 (run sudo ./scripts/host-prepare.sh or sudo ./scripts/install.sh)"
    fi
fi

section "Host utilities"
missing_tools=""
for cmd in curl tar; do
    if have_cmd "${cmd}"; then
        say_ok "${cmd} available"
    else
        missing_tools="${missing_tools} ${cmd}"
    fi
done
if have_cmd sha256sum || have_cmd shasum; then
    say_ok "SHA-256 checksum tool available"
else
    missing_tools="${missing_tools} sha256sum"
fi
for opt_cmd in mkfs.ext4 ssh-keygen; do
    if have_cmd "${opt_cmd}"; then
        say_ok "${opt_cmd} available"
    else
        say_info "${opt_cmd} not installed (scripts/install.sh installs e2fsprogs and openssh automatically)"
    fi
done
if [ -n "${missing_tools}" ]; then
    say_fail "missing required host utilities:${missing_tools}"
fi

section "Network ports"
say_info "Control-plane API & embedded Web UI bind ${BIND_ADDRESS}:${API_PORT}"
case "${BIND_ADDRESS}" in
    127.0.0.1|localhost|::1|"[::1]") ;;
    *)
        say_warn "API binds a non-loopback address (${BIND_ADDRESS}): ensure a strong COMPUTE_ADMIN_PASSWORD in /etc/compute/compute.env"
        ;;
esac
if port_in_use "${API_PORT}" tcp "${BIND_ADDRESS}"; then
    say_warn "TCP ${BIND_ADDRESS}:${API_PORT} is already in use (an existing computed daemon or another service)"
else
    say_ok "TCP ${BIND_ADDRESS}:${API_PORT} is free"
fi

if port_in_use 51820 udp; then
    say_info "UDP 51820 is in use (active wg-compute mesh or another WireGuard interface)"
else
    say_ok "UDP 51820 (WireGuard mesh default) is free"
fi

if [ -n "${INGRESS_LISTEN}" ] && [ "${INGRESS_LISTEN}" != "-" ]; then
    INGRESS_PORT="${INGRESS_LISTEN##*:}"
    [ -n "${INGRESS_PORT}" ] || INGRESS_PORT=80
    if port_in_use "${INGRESS_PORT}" tcp; then
        say_warn "TCP ${INGRESS_PORT} (ingress listener) is already in use"
    else
        say_ok "TCP ${INGRESS_PORT} (ingress listener) is free"
    fi
fi

if [ "${DNS_ENABLED}" = "true" ]; then
    DNS_PORT="${DNS_LISTEN##*:}"
    [ -n "${DNS_PORT}" ] || DNS_PORT=1053
    if port_in_use "${DNS_PORT}" udp; then
        say_warn "UDP ${DNS_PORT} (Edge DNS) is already in use"
    else
        say_ok "UDP ${DNS_PORT} (Edge DNS) is free"
    fi
fi

section "Data directory and disk space"
if [ -d "${DATA_DIR}" ]; then
    say_ok "data directory exists: ${DATA_DIR}"
else
    say_info "data directory ${DATA_DIR} does not exist yet; it will be created on install/startup"
fi
DISK_PARENT="${DATA_DIR}"
while [ ! -d "${DISK_PARENT}" ] && [ "${DISK_PARENT}" != "/" ]; do
    DISK_PARENT="$(dirname "${DISK_PARENT}")"
done
AVAIL_MB="$(df -Pm "${DISK_PARENT}" 2>/dev/null | awk 'NR==2 {print $4}')"
if [ -n "${AVAIL_MB}" ]; then
    if [ "${AVAIL_MB}" -ge 5120 ]; then
        say_ok "${AVAIL_MB} MB free under ${DISK_PARENT}"
    else
        say_warn "only ${AVAIL_MB} MB free under ${DISK_PARENT}; recommend at least 5 GB for VM images and disks"
    fi
else
    say_warn "could not determine free disk space under ${DISK_PARENT}"
fi

section "Security & firewall posture"
if command -v getenforce >/dev/null 2>&1; then
    say_info "SELinux: $(getenforce) (scripts/install.sh runs restorecon on binaries, config, and data dirs)"
fi
if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
    say_info "firewalld is active (scripts/install.sh configures 51820/udp and trusted wg-compute / cmpbr-* forwarding)"
fi
if [ -d /sys/kernel/security/apparmor ]; then
    say_info "AppArmor is enabled on host kernel"
fi

IPTABLES_BIN="$(resolve_cmd iptables)"
if [ -n "${IPTABLES_BIN}" ] && [ "$(id -u)" -eq 0 ]; then
    if "${IPTABLES_BIN}" -w -S FORWARD 2>/dev/null | grep -Eq 'COMPUTE_(EGRESS|HOST_IN|ISO_FWD|ISO_IN|ISO_OUT)'; then
        say_warn "found legacy COMPUTE_* iptables rules in FORWARD chain; remove stale rules (Compute uses atomic nftables exclusively)"
    fi
fi

printf '\n'
if [ "${FAILED}" -gt 0 ]; then
    printf 'Preflight failed: %d error(s), %d warning(s). Fix the errors above, then re-run.\n' "${FAILED}" "${WARNED}"
    exit 1
fi
printf 'Preflight passed with %d warning(s).\n' "${WARNED}"
