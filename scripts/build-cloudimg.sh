#!/usr/bin/env bash
# Install the Ubuntu 24.04 LTS cloud image for QEMU full-VM sandboxes.
#
# Downloads the official Ubuntu 24.04 (Noble) cloud image for the host
# architecture and installs it atomically as <images_dir>/ubuntu-24.04-cloudimg.img
# so `compute vm create --full-vm` works out of the box.
#
# Usage:
#   ./scripts/build-cloudimg.sh [images_dir]
#
# Environment overrides (for air-gapped hosts or custom images):
#   COMPUTE_CLOUDIMG_SRC=/path/to/image.img  Copy a local cloud image instead of downloading.
#   COMPUTE_CLOUDIMG_URL=https://...         Download from a custom URL.
#   COMPUTE_CLOUDIMG_SHA256=<hex>            Optional expected SHA-256 checksum.
#   FORCE_REBUILD=1                          Re-download/re-install even if already present.
set -euo pipefail

DEST_DIR="${1:-/var/lib/compute/images}"
OUT="${DEST_DIR}/qemu.qcow2"
FORCE_REBUILD="${FORCE_REBUILD:-0}"

case "$(uname -m)" in
    x86_64 | amd64)
        IMG_ARCH="amd64"
        DEFAULT_URL="https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"
        ;;
    aarch64 | arm64)
        IMG_ARCH="arm64"
        DEFAULT_URL="https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-arm64.img"
        ;;
    *)
        echo "unsupported architecture: $(uname -m) (expected x86_64 or aarch64)" >&2
        exit 2
        ;;
esac

URL="${COMPUTE_CLOUDIMG_URL:-${DEFAULT_URL}}"
SHA256="${COMPUTE_CLOUDIMG_SHA256:-}"

require() {
    if ! command -v "$1" >/dev/null 2>&1; then
        echo "missing required command '$1': install it and re-run" >&2
        exit 1
    fi
}
require mktemp
require sha256sum
require od

file_sha256() {
    sha256sum "$1" | awk '{print $1}'
}

is_qcow2() {
    [ -f "$1" ] || return 1
    local magic
    magic="$(od -An -tx1 -N 4 "$1" 2>/dev/null | tr -d ' \n' || true)"
    [ "${magic}" = "514649fb" ]
}

mkdir -p "${DEST_DIR}"

if [ "${FORCE_REBUILD}" != "1" ] && is_qcow2 "${OUT}"; then
    if [ -z "${SHA256}" ] || [ "$(file_sha256 "${OUT}")" = "${SHA256}" ]; then
        ln -sf qemu.qcow2 "${DEST_DIR}/ubuntu-24.04-cloudimg.qcow2"
        ln -sf qemu.qcow2 "${DEST_DIR}/ubuntu-24.04-cloudimg.img"
        echo "==> QEMU image already present and verified: ${OUT}"
        exit 0
    fi
fi

tmp="$(mktemp "${DEST_DIR}/.qemu.qcow2.XXXXXX")"
trap 'rm -f "${tmp:-}"' EXIT

if [ -n "${COMPUTE_CLOUDIMG_SRC:-}" ]; then
    echo "==> Installing QEMU image from ${COMPUTE_CLOUDIMG_SRC}..."
    if [ ! -f "${COMPUTE_CLOUDIMG_SRC}" ]; then
        echo "COMPUTE_CLOUDIMG_SRC does not exist: ${COMPUTE_CLOUDIMG_SRC}" >&2
        exit 1
    fi
    cp "${COMPUTE_CLOUDIMG_SRC}" "${tmp}"
elif [ -f "${DEST_DIR}/rootfs.ext4" ] && [ -z "${COMPUTE_CLOUDIMG_URL:-}" ] && command -v qemu-img >/dev/null 2>&1; then
    echo "==> Converting ${DEST_DIR}/rootfs.ext4 (with compute-agent) to ${OUT}..."
    qemu-img convert -f raw -O qcow2 "${DEST_DIR}/rootfs.ext4" "${tmp}"
else
    require curl
    echo "==> Downloading Ubuntu 24.04 QEMU cloud image (${IMG_ARCH})..."
    curl --fail --location --retry 3 --retry-delay 2 --connect-timeout 20 \
        --output "${tmp}" "${URL}"
fi

if [ ! -s "${tmp}" ]; then
    echo "QEMU image is empty: ${tmp}" >&2
    exit 1
fi

if [ -n "${SHA256}" ]; then
    got="$(file_sha256 "${tmp}")"
    if [ "${got}" != "${SHA256}" ]; then
        echo "QEMU image checksum mismatch" >&2
        echo "  expected ${SHA256}" >&2
        echo "  got      ${got}" >&2
        exit 1
    fi
fi

if ! is_qcow2 "${tmp}"; then
    if command -v qemu-img >/dev/null 2>&1; then
        tmp_conv="$(mktemp "${DEST_DIR}/.qemu.qcow2.conv.XXXXXX")"
        qemu-img convert -f raw -O qcow2 "${tmp}" "${tmp_conv}"
        mv -f "${tmp_conv}" "${tmp}"
    else
        echo "QEMU image is not in QCOW2 format and qemu-img is unavailable" >&2
        exit 1
    fi
fi

chmod 0644 "${tmp}"
mv -f "${tmp}" "${OUT}"
trap - EXIT

ln -sf qemu.qcow2 "${DEST_DIR}/ubuntu-24.04-cloudimg.qcow2"
ln -sf qemu.qcow2 "${DEST_DIR}/ubuntu-24.04-cloudimg.img"

echo "==> QEMU image installed: ${OUT}"
