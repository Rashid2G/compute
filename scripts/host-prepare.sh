#!/usr/bin/env bash
# Idempotent host kernel & sysctl preparation for Compute.
#
# Loads the kernel modules and IPv4 forwarding sysctl required by Compute's
# Firecracker/QEMU runtimes, atomic nftables firewall, and WireGuard overlay
# mesh, and persists them under /etc/modules-load.d/compute.conf and
# /etc/sysctl.d/99-compute.conf (unless --no-persist is passed).
#
# Deliberately does NOT load br_netfilter (Compute isolates per-network bridges
# and L3 forwarding natively via atomic nftables without forcing bridge frames
# through legacy iptables chains).
#
# Usage:
#   sudo ./scripts/host-prepare.sh [--no-persist | --revert]
set -euo pipefail

export PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin"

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
            ${SUDO} rm -f "${f}"
            echo "  removed ${f}"
        fi
    done
    if command -v sysctl >/dev/null 2>&1; then
        ${SUDO} sysctl --system >/dev/null 2>&1 || true
    fi
    echo "==> Host preparation reverted (loaded kernel modules left active for running services)."
    exit 0
fi

echo "==> Loading Compute kernel modules"
for module in kvm vhost_vsock wireguard tun nf_tables; do
    if [ -d "/sys/module/${module}" ]; then
        echo "  already loaded: ${module}"
        continue
    fi
    if command -v modprobe >/dev/null 2>&1 && ${SUDO} modprobe "${module}" 2>/dev/null; then
        echo "  loaded: ${module}"
    else
        echo "  [WARN] could not load ${module}; module may be built-in or unavailable in this kernel" >&2
    fi
done

# On bare-metal x86_64 hosts, ensure the CPU-specific KVM module is probed so /dev/kvm appears.
if [ "$(uname -m)" = "x86_64" ] && [ ! -c /dev/kvm ] && command -v modprobe >/dev/null 2>&1; then
    if grep -qw vmx /proc/cpuinfo 2>/dev/null; then
        ${SUDO} modprobe kvm_intel 2>/dev/null || true
    elif grep -qw svm /proc/cpuinfo 2>/dev/null; then
        ${SUDO} modprobe kvm_amd 2>/dev/null || true
    fi
fi

echo "==> Applying sysctls"
${SUDO} sysctl -w net.ipv4.ip_forward=1 >/dev/null

if [ "${PERSIST}" -eq 1 ]; then
    echo "==> Persisting kernel modules and sysctls for boot"
    ${SUDO} mkdir -p /etc/modules-load.d /etc/sysctl.d
    MODS_TMP="$(mktemp)"
    SYSCTL_TMP="$(mktemp)"
    trap 'rm -f "${MODS_TMP}" "${SYSCTL_TMP}"' EXIT
    cat > "${MODS_TMP}" <<'EOF'
# Managed by Compute host-prepare.sh
kvm
vhost_vsock
wireguard
tun
nf_tables
EOF
    cat > "${SYSCTL_TMP}" <<'EOF'
# Managed by Compute host-prepare.sh
net.ipv4.ip_forward = 1
EOF
    ${SUDO} install -m 0644 "${MODS_TMP}" /etc/modules-load.d/compute.conf
    ${SUDO} install -m 0644 "${SYSCTL_TMP}" /etc/sysctl.d/99-compute.conf
    ${SUDO} sysctl -p /etc/sysctl.d/99-compute.conf >/dev/null 2>&1 || true
    echo "  wrote /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf"
else
    echo "==> Skipping boot persistence (--no-persist)"
fi

echo "==> Per-network bridges (cmpbr-*) and WireGuard mesh (wg-compute) are reconciled dynamically by computed / compute-worker."
echo "==> Host preparation complete."
