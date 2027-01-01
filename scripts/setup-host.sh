#!/usr/bin/env bash
set -euo pipefail

export PATH="${PATH}:/usr/local/sbin:/usr/sbin:/sbin"

# Compute Host Readiness & Setup Script (DEPRECATED)
# Prefer `sudo ./scripts/install.sh --systemd`, `sudo compute cluster init --systemd`,
# or `sudo ./scripts/host-prepare.sh`.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DRY_RUN="${DRY_RUN:-0}"

while [ $# -gt 0 ]; do
    case "$1" in
        --dry-run|--check-only)
            DRY_RUN=1
            shift
            ;;
        -h|--help)
            echo "Usage: ./scripts/setup-host.sh [--dry-run]"
            echo "Deprecated: use 'sudo ./scripts/install.sh --systemd', 'sudo compute cluster init --systemd', or 'sudo ./scripts/host-prepare.sh'."
            exit 0
            ;;
        *)
            shift
            ;;
    esac
done

SUDO=""
if [ "$(id -u)" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
        SUDO="sudo"
    else
        echo "Error: this script requires root privileges or sudo." >&2
        exit 1
    fi
fi

echo "==================================================================="
echo "  [DEPRECATED] scripts/setup-host.sh is deprecated."
echo "  Use 'sudo ./scripts/install.sh --systemd' (native systemd),"
echo "  'sudo compute cluster init --systemd', or"
echo "  'sudo ./scripts/host-prepare.sh' (kernel modules & sysctls)."
echo "==================================================================="
echo "  Compute Host Environment & Readiness Verification"
echo "==================================================================="

echo "==> Running Preflight System Checks..."

OS_NAME="$(uname -s)"
KERNEL_VER="$(uname -r)"
if [ "${OS_NAME}" != "Linux" ]; then
    echo "  [FAIL] Operating system is ${OS_NAME}. Compute requires Linux." >&2
    exit 1
fi
echo "  [OK] Operating System: Linux (kernel ${KERNEL_VER})"

if [ -e /dev/kvm ]; then
    if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
        echo "  [OK] Hardware Virtualization: /dev/kvm exists and is read/write accessible"
    else
        echo "  [WARN] /dev/kvm exists but is not read/write for $(id -un)."
        echo "         Add your user to the kvm group:"
        echo "           sudo usermod -aG kvm $(id -un) && newgrp kvm"
        echo "         (Or install computed via 'sudo ./scripts/install.sh --systemd'.)"
    fi
else
    echo "  [WARN] /dev/kvm device not found. Ensure nested virtualization is enabled on host."
fi

if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
    echo "  [OK] Cgroups v2 unified hierarchy detected (/sys/fs/cgroup/cgroup.controllers)"
else
    echo "  [WARN] Cgroups v2 not detected. Memory and CPU limits may run in fallback mode."
fi

for tool in ip curl; do
    if command -v "${tool}" >/dev/null 2>&1; then
        echo "  [OK] Tool available: ${tool}"
    else
        echo "  [FAIL] Required tool missing: ${tool}. Please install via package manager." >&2
        exit 1
    fi
done

if command -v nft >/dev/null 2>&1; then
    echo "  [OK] Firewall tool: nftables detected"
else
    echo "  [WARN] nftables (nft) not found. Install nftables for CNI isolation and NAT."
fi

if command -v firecracker >/dev/null 2>&1; then
    echo "  [OK] Firecracker binary found: $(command -v firecracker)"
elif [ -x /usr/local/bin/firecracker ]; then
    echo "  [OK] Firecracker binary found: /usr/local/bin/firecracker"
else
    echo "  [INFO] Firecracker not found (install via 'sudo ./scripts/install.sh --systemd')."
fi

QEMU_BIN="qemu-system-x86_64"
if [ "$(uname -m)" = "aarch64" ] || [ "$(uname -m)" = "arm64" ]; then
    QEMU_BIN="qemu-system-aarch64"
fi
if command -v "${QEMU_BIN}" >/dev/null 2>&1 && command -v qemu-img >/dev/null 2>&1; then
    echo "  [OK] QEMU runtime found: $(command -v "${QEMU_BIN}"), $(command -v qemu-img)"
else
    echo "  [INFO] QEMU runtime not installed on host."
fi
if command -v podman >/dev/null 2>&1; then
    echo "  [OK] Podman runtime found: $(command -v podman)"
else
    echo "  [INFO] Podman runtime not installed on host."
fi

if [ "${DRY_RUN}" = "1" ] || [ "${CHECK_ONLY:-0}" = "1" ]; then
    echo ""
    echo "==> Dry run / Check-only mode complete."
    exit 0
fi

echo ""
echo "==> Initializing Platform Directories..."
for dir in /var/lib/compute/artifacts /var/lib/compute/images /var/lib/compute/node /etc/compute; do
    if [ ! -d "${dir}" ]; then
        $SUDO mkdir -p "${dir}"
        echo "  Created directory: ${dir}"
    else
        echo "  Directory exists: ${dir}"
    fi
done

echo ""
echo "==> Preparing kernel modules and sysctls via scripts/host-prepare.sh..."
if [ -x "${SCRIPT_DIR}/host-prepare.sh" ]; then
    $SUDO "${SCRIPT_DIR}/host-prepare.sh"
elif [ -f "${SCRIPT_DIR}/host-prepare.sh" ]; then
    $SUDO bash "${SCRIPT_DIR}/host-prepare.sh"
else
    $SUDO sysctl -w net.ipv4.ip_forward=1 >/dev/null
fi

echo ""
echo "==================================================================="
echo "  Compute Host Readiness Complete!"
echo "==================================================================="
echo "  Data Directories: /var/lib/compute/{artifacts,images,node}"
echo "  Configuration:    /etc/compute"
echo ""
echo "  Next Steps:"
echo "    1. Bootstrap VM images:   compute cluster images"
echo "    2. Start control plane:   sudo ./scripts/install.sh --systemd (or: sudo compute cluster init --systemd)"
echo "    3. Launch a sandbox:      compute sandbox create --name my-vm --runtime firecracker"
echo "    4. Run a command:         compute sandbox exec <sandbox-id> -- uname -a"
echo "    5. Open interactive TTY:  compute sandbox console <sandbox-id>"
echo "==================================================================="
