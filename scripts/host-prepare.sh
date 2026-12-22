#!/usr/bin/env bash
# Idempotent host preparation for Compute.
#
# Loads the kernel modules and sysctls required by Firecracker sandboxes, and
# persists them under /etc/modules-load.d/compute.conf and
# /etc/sysctl.d/99-compute.conf (unless --no-persist is passed). It
# deliberately does NOT enslave the default network interface: NAT mode keeps
# the host's normal connectivity and the daemon adds masquerade rules for the
# sandbox subnet.
#
# Usage:
#   sudo ./scripts/host-prepare.sh [--no-persist | --revert]
set -euo pipefail

PERSIST=1
REVERT=0
while [ $# -gt 0 ]; do
    case "$1" in
        --no-persist)
            PERSIST=0
            shift
            ;;
        --revert|--undo)
            REVERT=1
            shift
            ;;
        -h|--help)
            awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
            exit 0
            ;;
        *)
            echo "Unknown option: $1 (usage: host-prepare.sh [--no-persist | --revert])" >&2
            exit 2
            ;;
    esac
done

BRIDGE_NAME="${COMPUTE_BRIDGE_NAME:-mft3br0}"
BRIDGE_IP="${COMPUTE_BRIDGE_IP:-172.16.0.1/16}"
CREATE_BRIDGE="${COMPUTE_CREATE_BRIDGE:-0}"

SUDO=""
if [ "$(id -u)" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
        SUDO="sudo"
    else
        echo "Error: root privileges or sudo are required." >&2
        exit 1
    fi
fi

if [ "${REVERT}" -eq 1 ]; then
    echo "==> Reverting Compute host preparation"
    for f in /etc/modules-load.d/compute.conf /etc/sysctl.d/99-compute.conf; do
        if [ -f "${f}" ]; then
            $SUDO rm -f "${f}"
            echo "  removed ${f}"
        fi
    done
    if command -v sysctl >/dev/null 2>&1; then
        $SUDO sysctl --system >/dev/null 2>&1 || true
    fi
    if command -v ip >/dev/null 2>&1 && ip link show "${BRIDGE_NAME}" >/dev/null 2>&1; then
        $SUDO ip link set "${BRIDGE_NAME}" down 2>/dev/null || true
        $SUDO ip link delete "${BRIDGE_NAME}" type bridge 2>/dev/null || true
        echo "  removed bridge ${BRIDGE_NAME}"
    fi
    echo "==> Host preparation reverted (loaded kernel modules left active for other services)."
    exit 0
fi

echo "==> Loading kernel modules"
for module in tun bridge br_netfilter vhost_net vhost_vsock nf_nat; do
    if [ -d "/sys/module/${module}" ]; then
        echo "  already loaded: ${module}"
        continue
    fi
    if command -v modprobe >/dev/null 2>&1 && $SUDO modprobe "${module}" 2>/dev/null; then
        echo "  loaded: ${module}"
    else
        echo "  [WARN] could not load ${module}; install linux-modules-extra or enable it in the kernel" >&2
    fi
done

echo "==> Applying sysctls"
$SUDO sysctl -w net.ipv4.ip_forward=1 >/dev/null
if [ -d /sys/module/br_netfilter ]; then
    $SUDO sysctl -w net.bridge.bridge-nf-call-iptables=0 >/dev/null 2>&1 || true
    $SUDO sysctl -w net.bridge.bridge-nf-call-arptables=0 >/dev/null 2>&1 || true
fi

if [ "${PERSIST}" -eq 1 ]; then
    echo "==> Persisting kernel modules and sysctls for boot"
    $SUDO mkdir -p /etc/modules-load.d /etc/sysctl.d
    MODS_TMP="$(mktemp)"
    SYSCTL_TMP="$(mktemp)"
    trap 'rm -f "${MODS_TMP}" "${SYSCTL_TMP}"' EXIT
    cat > "${MODS_TMP}" <<'EOF'
# Managed by Compute host-prepare.sh
tun
bridge
br_netfilter
vhost_net
vhost_vsock
nf_nat
EOF
    cat > "${SYSCTL_TMP}" <<'EOF'
# Managed by Compute host-prepare.sh
net.ipv4.ip_forward = 1
net.bridge.bridge-nf-call-iptables = 0
net.bridge.bridge-nf-call-arptables = 0
EOF
    $SUDO install -m 0644 "${MODS_TMP}" /etc/modules-load.d/compute.conf
    $SUDO install -m 0644 "${SYSCTL_TMP}" /etc/sysctl.d/99-compute.conf
    $SUDO sysctl -p /etc/sysctl.d/99-compute.conf >/dev/null 2>&1 || true
    echo "  wrote /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf"
else
    echo "==> Skipping boot persistence (--no-persist)"
fi

if [ "${CREATE_BRIDGE}" = "1" ]; then
    echo "==> Ensuring bridge ${BRIDGE_NAME} (${BRIDGE_IP})"
    if ! ip link show "${BRIDGE_NAME}" >/dev/null 2>&1; then
        $SUDO ip link add "${BRIDGE_NAME}" type bridge
    fi
    if ! ip -o -4 addr show dev "${BRIDGE_NAME}" | grep -q "${BRIDGE_IP%%/*}"; then
        $SUDO ip addr add "${BRIDGE_IP}" dev "${BRIDGE_NAME}"
    fi
    $SUDO ip link set "${BRIDGE_NAME}" up
    echo "  bridge ready (NIC left untouched)"
else
    echo "==> Bridge ${BRIDGE_NAME} is created by computed at startup (COMPUTE_CREATE_BRIDGE=1 to pre-create)"
fi

echo "==> Host preparation complete."
