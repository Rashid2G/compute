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
OUT="${DEST_DIR}/ubuntu-24.04-cloudimg.img"
OUT_QCOW2="${DEST_DIR}/ubuntu-24.04-cloudimg.qcow2"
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
require install
require mktemp

file_sha256() {
    sha256sum "$1" | awk '{print $1}'
}

is_valid_image() {
    [ -f "$1" ] && [ -s "$1" ]
}

mkdir -p "${DEST_DIR}"

if [ "${FORCE_REBUILD}" != "1" ]; then
    if is_valid_image "${OUT}"; then
        if [ -z "${SHA256}" ] || [ "$(file_sha256 "${OUT}")" = "${SHA256}" ]; then
            echo "==> QEMU cloud image already present: ${OUT}"
            exit 0
        fi
    elif is_valid_image "${OUT_QCOW2}" && [ -z "${COMPUTE_CLOUDIMG_SRC:-}" ]; then
        echo "==> QEMU cloud image already present: ${OUT_QCOW2}"
        exit 0
    fi
fi

tmp="$(mktemp "${DEST_DIR}/.ubuntu-24.04-cloudimg.XXXXXX")"
trap 'rm -f "${tmp:-}"' EXIT

if [ -n "${COMPUTE_CLOUDIMG_SRC:-}" ]; then
    echo "==> Installing QEMU cloud image from ${COMPUTE_CLOUDIMG_SRC}..."
    if [ ! -f "${COMPUTE_CLOUDIMG_SRC}" ]; then
        echo "COMPUTE_CLOUDIMG_SRC does not exist: ${COMPUTE_CLOUDIMG_SRC}" >&2
        exit 1
    fi
    install -m 0644 "${COMPUTE_CLOUDIMG_SRC}" "${tmp}"
else
    require curl
    echo "==> Downloading Ubuntu 24.04 QEMU cloud image (${IMG_ARCH})..."
    curl --fail --location --retry 3 --retry-delay 2 --connect-timeout 20 \
        --output "${tmp}" "${URL}"
fi

if [ ! -s "${tmp}" ]; then
    echo "downloaded QEMU cloud image is empty: ${tmp}" >&2
    exit 1
fi

if [ -n "${SHA256}" ]; then
    require sha256sum
    got="$(file_sha256 "${tmp}")"
    if [ "${got}" != "${SHA256}" ]; then
        echo "QEMU cloud image checksum mismatch" >&2
        echo "  expected ${SHA256}" >&2
        echo "  got      ${got}" >&2
        exit 1
    fi
fi

install -m 0644 "${tmp}" "${OUT}"
rm -f "${tmp}"
trap - EXIT

echo "==> QEMU cloud image installed: ${OUT}"
