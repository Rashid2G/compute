#!/usr/bin/env bash
# End-to-end host installation and image bootstrap script for Compute.
#
# Prepares a fresh Linux host (kernel modules, sysctls, preflight checks) and
# builds/verifies the Firecracker kernel (vmlinux), Ubuntu 24.04 ext4 rootfs
# (ubuntu-24.04.ext4), Ubuntu 24.04 QEMU cloud image (ubuntu-24.04-cloudimg.img),
# and internal Ed25519 SSH key under ./data/images so `docker compose up -d`
# starts `computed` immediately without an init container.
#
# Usage:
#   ./scripts/install.sh [options]
#
# Options:
#   --worker              Prepare host & images for a standalone compute-worker node
#   --images-only         Only bootstrap kernel, rootfs, cloud image, and SSH key (skip preflight & host-prepare)
#   --skip-preflight      Skip read-only preflight checks
#   --skip-host-prepare   Skip loading kernel modules and sysctl settings
#   --skip-cloudimg       Skip downloading the Ubuntu 24.04 QEMU cloud image
#   --force               Force rebuild/re-download of Ubuntu 24.04 images even if present
#   --up                  Start the Docker Compose stack (all-in-one, or worker when --worker is set)
#   -h, --help            Show this help message
set -euo pipefail

export PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"

WORKER_MODE=0
IMAGES_ONLY=0
SKIP_PREFLIGHT=0
SKIP_HOST_PREPARE=0
SKIP_CLOUDIMG="${COMPUTE_SKIP_CLOUDIMG:-0}"
FORCE_REBUILD="${FORCE_REBUILD:-0}"
START_STACK=0

while [ $# -gt 0 ]; do
    case "$1" in
        --worker)
            WORKER_MODE=1
            shift
            ;;
        --images-only)
            IMAGES_ONLY=1
            shift
            ;;
        --skip-preflight)
            SKIP_PREFLIGHT=1
            shift
            ;;
        --skip-host-prepare)
            SKIP_HOST_PREPARE=1
            shift
            ;;
        --skip-cloudimg)
            SKIP_CLOUDIMG=1
            shift
            ;;
        --force)
            FORCE_REBUILD=1
            shift
            ;;
        --up)
            START_STACK=1
            shift
            ;;
        -h|--help)
            sed -n '2,20p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "Unknown option: $1 (run ./scripts/install.sh --help for usage)" >&2
            exit 2
            ;;
    esac
done

# Load .env when present so custom paths and image settings are respected.
if [ -f .env ]; then
    set -a
    # shellcheck disable=SC1091
    . ./.env
    set +a
fi

DATA_DIR="${COMPUTE_HOST_DATA_DIR:-./data}"
IMAGES_DIR="${COMPUTE_IMAGES_DIR:-${DATA_DIR}/images}"
ROOTFS_SIZE_MB="${COMPUTE_ROOTFS_SIZE_MB:-2048}"

echo "==================================================================="
echo "  Compute Host Installation & Base Image Bootstrap"
echo "==================================================================="
echo "  Data directory:   ${DATA_DIR}"
echo "  Images directory: ${IMAGES_DIR}"
echo "  Rootfs size:      ${ROOTFS_SIZE_MB} MB"
echo "==================================================================="

if [ "${IMAGES_ONLY}" -eq 0 ] && [ "${SKIP_HOST_PREPARE}" -eq 0 ]; then
    echo ""
    echo "==> [1/5] Preparing host kernel modules and sysctls..."
    ./scripts/host-prepare.sh
else
    echo ""
    echo "==> [1/5] Skipping host kernel module/sysctl preparation."
fi

if [ "${IMAGES_ONLY}" -eq 0 ] && [ "${SKIP_PREFLIGHT}" -eq 0 ]; then
    echo ""
    echo "==> [2/5] Running host preflight checks..."
    ./scripts/preflight.sh
else
    echo ""
    echo "==> [2/5] Skipping preflight checks."
fi

echo ""
echo "==> [3/5] Installing Firecracker kernel (${IMAGES_DIR}/vmlinux)..."
mkdir -p "${DATA_DIR}" "${IMAGES_DIR}/ssh" "${DATA_DIR}/vms" "${DATA_DIR}/containers/storage" "${COMPUTE_WORKER_DATA_DIR:-${DATA_DIR}/worker}" 2>/dev/null || sudo mkdir -p "${DATA_DIR}" "${IMAGES_DIR}/ssh" "${DATA_DIR}/vms" "${DATA_DIR}/containers/storage" "${COMPUTE_WORKER_DATA_DIR:-${DATA_DIR}/worker}"
if [ "$(id -u)" -ne 0 ] && { [ ! -w "${IMAGES_DIR}" ] || [ ! -w "${IMAGES_DIR}/ssh" ]; }; then
    sudo chown -R "$(id -u):$(id -g)" "${IMAGES_DIR}" 2>/dev/null || true
fi
chmod 700 "${IMAGES_DIR}/ssh" 2>/dev/null || true

COMPUTE_KERNEL_SRC="${COMPUTE_KERNEL_SRC:-}" \
COMPUTE_KERNEL_URL="${COMPUTE_KERNEL_URL:-}" \
COMPUTE_KERNEL_SHA256="${COMPUTE_KERNEL_SHA256:-}" \
./scripts/build-kernel.sh "${IMAGES_DIR}"

echo ""
echo "==> [4/5] Building Ubuntu 24.04 rootfs & internal SSH key (${IMAGES_DIR}/ubuntu-24.04.ext4)..."
FORCE_REBUILD="${FORCE_REBUILD}" ./scripts/build-rootfs.sh "${IMAGES_DIR}" "${ROOTFS_SIZE_MB}"

if [ "${SKIP_CLOUDIMG}" -eq 0 ]; then
    echo ""
    echo "==> [5/5] Installing Ubuntu 24.04 QEMU cloud image (${IMAGES_DIR}/ubuntu-24.04-cloudimg.img)..."
    COMPUTE_CLOUDIMG_SRC="${COMPUTE_CLOUDIMG_SRC:-}" \
    COMPUTE_CLOUDIMG_URL="${COMPUTE_CLOUDIMG_URL:-}" \
    COMPUTE_CLOUDIMG_SHA256="${COMPUTE_CLOUDIMG_SHA256:-}" \
    FORCE_REBUILD="${FORCE_REBUILD}" \
    ./scripts/build-cloudimg.sh "${IMAGES_DIR}"
else
    echo ""
    echo "==> [5/5] Skipping Ubuntu 24.04 QEMU cloud image installation."
fi

echo ""
echo "==================================================================="
echo "  Compute Installation Complete!"
echo "==================================================================="
echo "  Kernel:     ${IMAGES_DIR}/vmlinux"
echo "  Rootfs:     ${IMAGES_DIR}/ubuntu-24.04.ext4"
if [ "${SKIP_CLOUDIMG}" -eq 0 ]; then
    echo "  Cloud Img:  ${IMAGES_DIR}/ubuntu-24.04-cloudimg.img"
fi
echo "  SSH Key:    ${IMAGES_DIR}/ssh/id_ed25519"
echo "==================================================================="

if [ "${WORKER_MODE}" -eq 1 ]; then
    if [ "${START_STACK}" -eq 1 ]; then
        echo ""
        echo "==> Starting Compute worker via docker-compose.worker.yml..."
        docker compose -f docker-compose.worker.yml up -d
        echo "==> Compute worker started. Check health with:"
        echo "    curl -fsS http://127.0.0.1:${COMPUTE_WORKER_HEALTH_PORT:-18081}/healthz"
    else
        echo ""
        echo "Next steps (Standalone Worker):"
        echo "  1. Create a token on master: compute worker token create --name docker-worker"
        echo "  2. Configure .env (COMPUTE_CONTROL_PLANE and COMPUTE_WORKER_TOKEN)"
        echo "  3. Start worker container:   docker compose -f docker-compose.worker.yml up -d   (or: make up-worker)"
        echo "  4. Check worker readiness:   curl -fsS http://127.0.0.1:${COMPUTE_WORKER_HEALTH_PORT:-18081}/readyz"
    fi
elif [ "${START_STACK}" -eq 1 ]; then
    echo ""
    echo "==> Starting Compute stack via Docker Compose..."
    docker compose up -d
    echo "==> Compute daemon started. Verify readiness with:"
    echo "    curl -fsS http://127.0.0.1:${COMPUTE_API_PORT:-18080}/api/v1/ready | python3 -m json.tool"
    echo ""
    echo "Default Credentials & Access (Loopback):"
    echo "  Web Dashboard: http://127.0.0.1:${COMPUTE_API_PORT:-18080}/"
    echo "  Default Login: admin / admin"
    echo "  Default Guest: compute (passwordless sudo; SSH key: ${IMAGES_DIR}/ssh/id_ed25519)"
else
    echo ""
    echo "Next steps:"
    echo "  1. Start the daemon:     docker compose up -d   (or: make up)"
    echo "  2. Check readiness:      curl -fsS http://127.0.0.1:${COMPUTE_API_PORT:-18080}/api/v1/ready | python3 -m json.tool"
    echo "  3. Open Web Dashboard:   http://127.0.0.1:${COMPUTE_API_PORT:-18080}/"
    echo "  4. Default Login:        admin / admin"
    echo "  5. Default Guest VM:     user 'compute' (passwordless sudo; SSH key: ${IMAGES_DIR}/ssh/id_ed25519)"
fi
