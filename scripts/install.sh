#!/usr/bin/env bash
# Single-script installer for Compute (daemon + CLI).
#
# Installs `computed` (daemon) and `compute` (CLI) along with standard data
# directories (/var/lib/compute for system installs, ~/.compute for user
# installs) and starts the daemon immediately. Base images (Firecracker kernel,
# Ubuntu 24.04 rootfs, optional QEMU cloud image) and the internal SSH key are
# bootstrapped automatically by `computed` in the background after startup.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
#   sudo ./scripts/install.sh [options]
#
# Options:
#   --system              System-wide install (/usr/local/bin, /var/lib/compute, /etc/compute) [default; requires root]
#   --user                Install for current user (~/.local/bin, ~/.compute) without root
#   --systemd             Configure, enable on boot, and start computed as a systemd service (system or --user)
#   --no-systemd          Install binaries and config without setting up a systemd service
#   --mode <mode>         Daemon mode: all-in-one (default) or master (control-plane only)
#   --version <ver>       Release version to download (default: 0.1.0)
#   --ref <git-ref>       Git ref for raw helper script fetches (default: main; or COMPUTE_GIT_REF)
#   --insecure-skip-verify Skip SHA-256 checksum verification (airgapped/local dev only)
#   --from-source         Build binaries from the current git checkout using Go
#   --binary-dir <dir>    Install pre-built binaries from a local directory
#   --bin-dir <dir>       Override binary installation directory
#   --data-dir <dir>      Override data directory (default: /var/lib/compute or ~/.compute)
#   --config-dir <dir>    Override config directory (default: /etc/compute or ~/.compute)
#   --share-dir <dir>     Override helper scripts directory
#   --skip-firecracker    Skip installing Firecracker/Jailer binaries if missing
#   --expose              Expose API on 0.0.0.0:18080 with auto-detected LAN/Tailscale URL & generated admin password
#   --listen <addr>       Override daemon listen address (default: 127.0.0.1:18080, or 0.0.0.0:18080 with --expose)
#   --public-url <url>    Set externally reachable control-plane URL for worker invites & previews
#   --admin-password <pw> Set initial administrator password (auto-generated when --expose is used)
#   --no-start            Install files and enable systemd unit on boot, but do not start computed now
#   --wait                Wait for background image bootstrap to complete after starting
#   --docker              Legacy Docker Compose bootstrap mode (prepare host/images in ./data)
#   --worker              Prepare host & images for a standalone compute-worker node
#   --images-only         Only bootstrap kernel, rootfs, cloud image, and SSH key
#   --skip-preflight      Skip read-only preflight checks (legacy/docker mode)
#   --skip-host-prepare   Skip loading kernel modules and sysctl settings
#   --skip-cloudimg       Skip downloading the Ubuntu 24.04 QEMU cloud image
#   --force               Force rebuild/re-download of images (legacy/docker mode)
#   --up                  Start the Docker Compose stack (implies --docker)
#   -h, --help            Show this help message
set -euo pipefail

export PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin:/usr/local/go/bin"

SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
    SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
REPO_ROOT=""
if [ -n "${SCRIPT_DIR}" ] && [ -f "${SCRIPT_DIR}/../go.mod" ]; then
    REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
fi

VERSION="${COMPUTE_VERSION:-0.1.0}"
GIT_REF="${COMPUTE_GIT_REF:-main}"
RELEASE_BASE_URL="${COMPUTE_RELEASE_BASE_URL:-https://github.com/Rashid2G/compute/releases/download/v${VERSION}}"
RAW_REPO_URL="${COMPUTE_RAW_REPO_URL:-https://raw.githubusercontent.com/Rashid2G/compute/${GIT_REF}}"
INSECURE_SKIP_VERIFY="${COMPUTE_INSECURE_SKIP_VERIFY:-0}"

FIRECRACKER_VERSION="v1.17.0"
FIRECRACKER_SHA256_X86_64="06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558"
FIRECRACKER_SHA256_AARCH64="e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256"

INSTALL_SCOPE="system" # system | user
INSTALL_SYSTEMD="auto" # auto | 1 | 0
DAEMON_MODE="${COMPUTE_MODE:-all-in-one}"
FROM_SOURCE=0
BINARY_DIR=""
BIN_DIR=""
DATA_DIR=""
CONFIG_DIR=""
SHARE_DIR=""
SKIP_FIRECRACKER=0
EXPOSE_NETWORK=0
LISTEN_ADDR="${COMPUTE_LISTEN:-}"
PUBLIC_URL="${COMPUTE_PUBLIC_URL:-}"
ADMIN_PASSWORD="${COMPUTE_ADMIN_PASSWORD:-}"
GENERATED_ADMIN_PASSWORD=""
NO_START=0
WAIT_READY=0

# Legacy / Docker Compose flags
DOCKER_MODE=0
WORKER_MODE=0
IMAGES_ONLY=0
SKIP_PREFLIGHT=0
SKIP_HOST_PREPARE=0
SKIP_CLOUDIMG="${COMPUTE_SKIP_CLOUDIMG:-0}"
FORCE_REBUILD="${FORCE_REBUILD:-0}"
START_STACK=0

while [ $# -gt 0 ]; do
    case "$1" in
        --system)
            INSTALL_SCOPE="system"
            shift
            ;;
        --user)
            INSTALL_SCOPE="user"
            shift
            ;;
        --systemd)
            INSTALL_SYSTEMD="1"
            shift
            ;;
        --no-systemd)
            INSTALL_SYSTEMD="0"
            shift
            ;;
        --mode)
            DAEMON_MODE="${2:?--mode requires a value (all-in-one or master)}"
            shift 2
            ;;
        --version)
            VERSION="${2:?--version requires a value}"
            RELEASE_BASE_URL="${COMPUTE_RELEASE_BASE_URL:-https://github.com/Rashid2G/compute/releases/download/v${VERSION}}"
            shift 2
            ;;
        --ref)
            GIT_REF="${2:?--ref requires a git ref (e.g. main or v0.1.0)}"
            RAW_REPO_URL="${COMPUTE_RAW_REPO_URL:-https://raw.githubusercontent.com/Rashid2G/compute/${GIT_REF}}"
            shift 2
            ;;
        --insecure-skip-verify)
            INSECURE_SKIP_VERIFY=1
            shift
            ;;
        --from-source)
            FROM_SOURCE=1
            shift
            ;;
        --binary-dir)
            BINARY_DIR="${2:?--binary-dir requires a path}"
            shift 2
            ;;
        --bin-dir)
            BIN_DIR="${2:?--bin-dir requires a path}"
            shift 2
            ;;
        --data-dir)
            DATA_DIR="${2:?--data-dir requires a path}"
            shift 2
            ;;
        --config-dir)
            CONFIG_DIR="${2:?--config-dir requires a path}"
            shift 2
            ;;
        --share-dir)
            SHARE_DIR="${2:?--share-dir requires a path}"
            shift 2
            ;;
        --skip-firecracker)
            SKIP_FIRECRACKER=1
            shift
            ;;
        --expose)
            EXPOSE_NETWORK=1
            shift
            ;;
        --listen)
            LISTEN_ADDR="${2:?--listen requires a value}"
            shift 2
            ;;
        --public-url)
            PUBLIC_URL="${2:?--public-url requires a value}"
            shift 2
            ;;
        --admin-password)
            ADMIN_PASSWORD="${2:?--admin-password requires a value}"
            shift 2
            ;;
        --no-start)
            NO_START=1
            shift
            ;;
        --wait)
            WAIT_READY=1
            shift
            ;;
        --docker)
            DOCKER_MODE=1
            shift
            ;;
        --worker)
            WORKER_MODE=1
            DOCKER_MODE=1
            shift
            ;;
        --images-only)
            IMAGES_ONLY=1
            DOCKER_MODE=1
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
            DOCKER_MODE=1
            shift
            ;;
        -h|--help)
            awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
            exit 0
            ;;
        *)
            echo "Unknown option: $1 (run install.sh --help for usage)" >&2
            exit 2
            ;;
    esac
done

run_docker_bootstrap_mode() {
    if [ -z "${REPO_ROOT}" ]; then
        if [ "${WORKER_MODE}" -eq 1 ]; then
            cat >&2 <<'EOF'
Error: --worker in scripts/install.sh is only for legacy Docker Compose worker
image pre-building inside a Compute git checkout.

Recommended zero-checkout way to add a worker node:
  1. On your control plane, generate an invite:
       compute node invite --wait
  2. Copy and run the printed join command on this worker host:
       curl -fsSL <control-plane-url>/join/install.sh | sudo COMPUTE_JOIN_TOKEN=<token> sh -s -- --control-plane <control-plane-url>
EOF
            exit 1
        fi
        echo "Error: --docker/--images-only mode must be run from a Compute repository checkout." >&2
        exit 1
    fi
    cd "${REPO_ROOT}"

    if [ -f .env ]; then
        set -a
        # shellcheck disable=SC1091
        . ./.env
        set +a
    fi

    local d_dir="${DATA_DIR:-${COMPUTE_HOST_DATA_DIR:-./data}}"
    local img_dir="${COMPUTE_IMAGES_DIR:-${d_dir}/images}"
    local rootfs_size_mb="${COMPUTE_ROOTFS_SIZE_MB:-2048}"

    echo "==================================================================="
    echo "  Compute Host Preparation & Base Image Bootstrap (Docker Mode)"
    echo "==================================================================="
    echo "  Data directory:   ${d_dir}"
    echo "  Images directory: ${img_dir}"
    echo "  Rootfs size:      ${rootfs_size_mb} MB"
    echo "==================================================================="

    if [ "${IMAGES_ONLY}" -eq 0 ] && [ "${SKIP_HOST_PREPARE}" -eq 0 ]; then
        echo ""
        echo "==> [1/5] Preparing host kernel modules and sysctls..."
        ./scripts/host-prepare.sh
    fi

    if [ "${IMAGES_ONLY}" -eq 0 ] && [ "${SKIP_PREFLIGHT}" -eq 0 ]; then
        echo ""
        echo "==> [2/5] Running host preflight checks..."
        ./scripts/preflight.sh --mode docker
    fi

    echo ""
    echo "==> [3/5] Installing Firecracker kernel (${img_dir}/vmlinux)..."
    mkdir -p "${d_dir}" "${img_dir}/ssh" "${d_dir}/vms" "${d_dir}/containers/storage" "${COMPUTE_WORKER_DATA_DIR:-${d_dir}/worker}" 2>/dev/null || \
        sudo mkdir -p "${d_dir}" "${img_dir}/ssh" "${d_dir}/vms" "${d_dir}/containers/storage" "${COMPUTE_WORKER_DATA_DIR:-${d_dir}/worker}"
    if [ "$(id -u)" -ne 0 ] && { [ ! -w "${img_dir}" ] || [ ! -w "${img_dir}/ssh" ]; }; then
        sudo chown -R "$(id -u):$(id -g)" "${img_dir}" 2>/dev/null || true
    fi
    chmod 700 "${img_dir}/ssh" 2>/dev/null || true

    COMPUTE_KERNEL_SRC="${COMPUTE_KERNEL_SRC:-}" \
    COMPUTE_KERNEL_URL="${COMPUTE_KERNEL_URL:-}" \
    COMPUTE_KERNEL_SHA256="${COMPUTE_KERNEL_SHA256:-}" \
    ./scripts/build-kernel.sh "${img_dir}"

    echo ""
    echo "==> [4/5] Building Ubuntu 24.04 rootfs & internal SSH key (${img_dir}/ubuntu-24.04.ext4)..."
    FORCE_REBUILD="${FORCE_REBUILD}" ./scripts/build-rootfs.sh "${img_dir}" "${rootfs_size_mb}"

    if [ "${SKIP_CLOUDIMG}" -eq 0 ]; then
        echo ""
        echo "==> [5/5] Installing Ubuntu 24.04 QEMU cloud image (${img_dir}/ubuntu-24.04-cloudimg.img)..."
        COMPUTE_CLOUDIMG_SRC="${COMPUTE_CLOUDIMG_SRC:-}" \
        COMPUTE_CLOUDIMG_URL="${COMPUTE_CLOUDIMG_URL:-}" \
        COMPUTE_CLOUDIMG_SHA256="${COMPUTE_CLOUDIMG_SHA256:-}" \
        FORCE_REBUILD="${FORCE_REBUILD}" \
        ./scripts/build-cloudimg.sh "${img_dir}"
    fi

    if [ "${WORKER_MODE}" -eq 1 ] && [ "${START_STACK}" -eq 1 ]; then
        docker compose -f docker-compose.worker.yml up -d
    elif [ "${START_STACK}" -eq 1 ]; then
        docker compose up -d
    fi
}

if [ "${DOCKER_MODE}" -eq 1 ]; then
    run_docker_bootstrap_mode
    exit 0
fi

# ---------------------------------------------------------------------------
# Native Single-Script Installer (Daemon + CLI; images bootstrap after start)
# ---------------------------------------------------------------------------

# Validate --mode early before touching any files or writing daemon.json.
DAEMON_MODE="$(printf '%s' "${DAEMON_MODE}" | tr '[:upper:]' '[:lower:]')"
case "${DAEMON_MODE}" in
    all-in-one|master) ;;
    *)
        echo "Error: invalid --mode '${DAEMON_MODE}' (expected 'all-in-one' or 'master')." >&2
        exit 2
        ;;
esac

sha256_file() {
    local file="$1"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "${file}" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "${file}" | awk '{print $1}'
    else
        return 1
    fi
}

json_escape() {
    local s="$1"
    s="${s//\\/\\\\}"
    s="${s//\"/\\\"}"
    s="${s//$'\t'/\\t}"
    s="${s//$'\r'/\\r}"
    s="${s//$'\n'/\\n}"
    printf '%s' "${s}"
}

write_env_var_atomic() {
    local file="$1"
    local key="$2"
    local val="$3"
    local dir tmp
    dir="$(dirname "${file}")"
    mkdir -p "${dir}"
    (
        umask 077
        tmp="$(mktemp "${dir}/.$(basename "${file}").tmp.XXXXXX")"
        if [ -f "${file}" ]; then
            while IFS= read -r line || [ -n "${line}" ]; do
                case "${line}" in
                    "${key}="*) ;;
                    *) printf '%s\n' "${line}" >> "${tmp}" ;;
                esac
            done < "${file}"
        fi
        printf '%s=%s\n' "${key}" "${val}" >> "${tmp}"
        chmod 0600 "${tmp}"
        mv -f "${tmp}" "${file}"
    )
}

check_host_dependencies() {
    local missing_cmds=()
    local apt_pkgs=()
    local dnf_pkgs=()
    local pacman_pkgs=()

    local check_list=("curl" "tar")
    if [ "${DAEMON_MODE}" != "master" ]; then
        check_list=("ip" "nft" "mkfs.ext4" "ssh-keygen" "curl" "tar")
    fi

    for cmd in "${check_list[@]}"; do
        if ! command -v "${cmd}" >/dev/null 2>&1; then
            missing_cmds+=("${cmd}")
            case "${cmd}" in
                ip)         apt_pkgs+=("iproute2"); dnf_pkgs+=("iproute"); pacman_pkgs+=("iproute2") ;;
                nft)        apt_pkgs+=("nftables"); dnf_pkgs+=("nftables"); pacman_pkgs+=("nftables") ;;
                mkfs.ext4)  apt_pkgs+=("e2fsprogs"); dnf_pkgs+=("e2fsprogs"); pacman_pkgs+=("e2fsprogs") ;;
                ssh-keygen) apt_pkgs+=("openssh-client"); dnf_pkgs+=("openssh-clients"); pacman_pkgs+=("openssh") ;;
                curl)       apt_pkgs+=("curl"); dnf_pkgs+=("curl"); pacman_pkgs+=("curl") ;;
                tar)        apt_pkgs+=("tar"); dnf_pkgs+=("tar"); pacman_pkgs+=("tar") ;;
            esac
        fi
    done

    if [ "${#missing_cmds[@]}" -gt 0 ]; then
        echo "  [WARN] Missing recommended host tools: ${missing_cmds[*]}" >&2
        if command -v apt-get >/dev/null 2>&1; then
            echo "         Install with: sudo apt-get update && sudo apt-get install -y ${apt_pkgs[*]}" >&2
        elif command -v dnf >/dev/null 2>&1; then
            echo "         Install with: sudo dnf install -y ${dnf_pkgs[*]}" >&2
        elif command -v pacman >/dev/null 2>&1; then
            echo "         Install with: sudo pacman -S --needed ${pacman_pkgs[*]}" >&2
        else
            echo "         Install the packages providing: ${missing_cmds[*]}" >&2
        fi
    fi

    if [ "${DAEMON_MODE}" != "master" ]; then
        local qemu_bin="qemu-system-x86_64"
        if [ "$(uname -m)" = "aarch64" ] || [ "$(uname -m)" = "arm64" ]; then
            qemu_bin="qemu-system-aarch64"
        fi
        if ! command -v "${qemu_bin}" >/dev/null 2>&1 || ! command -v qemu-img >/dev/null 2>&1; then
            echo "  [INFO] Optional QEMU full-VM runtime incomplete (${qemu_bin} / qemu-img missing)." >&2
            if command -v apt-get >/dev/null 2>&1; then
                echo "         To enable --full-vm sandboxes: sudo apt-get install -y qemu-system-x86 qemu-utils" >&2
            elif command -v dnf >/dev/null 2>&1; then
                echo "         To enable --full-vm sandboxes: sudo dnf install -y qemu-kvm qemu-img" >&2
            fi
        fi
        if ! command -v podman >/dev/null 2>&1; then
            echo "  [INFO] Optional Podman container runtime not found." >&2
            if command -v apt-get >/dev/null 2>&1; then
                echo "         To enable --container sandboxes: sudo apt-get install -y podman" >&2
            elif command -v dnf >/dev/null 2>&1; then
                echo "         To enable --container sandboxes: sudo dnf install -y podman" >&2
            fi
        fi
        if [ ! -c /dev/kvm ]; then
            echo "  [WARN] /dev/kvm not found: Firecracker/QEMU microVMs require hardware virtualization (VT-x/AMD-V or nested virtualization)." >&2
            echo "         Podman container sandboxes can still run without /dev/kvm." >&2
        elif [ ! -r /dev/kvm ] || [ ! -w /dev/kvm ]; then
            if [ "${INSTALL_SCOPE}" = "user" ]; then
                echo "  [WARN] /dev/kvm is not read/write for $(id -un); add your user to the kvm group:" >&2
                echo "         sudo usermod -aG kvm $(id -un) && newgrp kvm" >&2
            fi
        fi
    fi
}

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
if [ "${OS}" != "linux" ]; then
    echo "Error: Compute daemon requires Linux (detected: ${OS})." >&2
    exit 1
fi

RAW_ARCH="$(uname -m)"
case "${RAW_ARCH}" in
    x86_64|amd64)
        ARCH="amd64"
        FC_ARCH="x86_64"
        FC_SHA256="${FIRECRACKER_SHA256_X86_64}"
        ;;
    aarch64|arm64)
        ARCH="arm64"
        FC_ARCH="aarch64"
        FC_SHA256="${FIRECRACKER_SHA256_AARCH64}"
        ;;
    *)
        echo "Error: unsupported architecture '${RAW_ARCH}' (expected x86_64 or aarch64)." >&2
        exit 1
        ;;
esac

if [ "${INSTALL_SCOPE}" = "system" ]; then
    if [ "$(id -u)" -ne 0 ]; then
        echo "Error: system install requires root privileges (re-run with sudo, or pass --user for a rootless ~/.local/bin install)." >&2
        exit 1
    fi
    BIN_DIR="${BIN_DIR:-/usr/local/bin}"
    SHARE_DIR="${SHARE_DIR:-/usr/local/share/compute}"
    CONFIG_DIR="${CONFIG_DIR:-/etc/compute}"
    DATA_DIR="${DATA_DIR:-${COMPUTE_DATA_DIR:-/var/lib/compute}}"
else
    BIN_DIR="${BIN_DIR:-${HOME}/.local/bin}"
    SHARE_DIR="${SHARE_DIR:-${HOME}/.compute/share}"
    CONFIG_DIR="${CONFIG_DIR:-${HOME}/.compute}"
    DATA_DIR="${DATA_DIR:-${COMPUTE_DATA_DIR:-${HOME}/.compute}}"
fi

TMP_WORK="$(mktemp -d)"
cleanup() {
    rm -rf "${TMP_WORK}"
}
trap cleanup EXIT

echo "==================================================================="
echo "  Compute Installer (v${VERSION}, linux/${ARCH}, ${INSTALL_SCOPE})"
echo "==================================================================="
echo "  Binaries:   ${BIN_DIR}"
echo "  Data dir:   ${DATA_DIR}"
echo "  Config dir: ${CONFIG_DIR}"
echo "  Helpers:    ${SHARE_DIR}"
echo "==================================================================="

check_host_dependencies

echo ""
echo "==> [1/5] Creating standard Compute directories..."
mkdir -p \
    "${BIN_DIR}" \
    "${SHARE_DIR}" \
    "${CONFIG_DIR}" \
    "${DATA_DIR}/data" \
    "${DATA_DIR}/images/ssh" \
    "${DATA_DIR}/vms" \
    "${DATA_DIR}/templates" \
    "${DATA_DIR}/volumes"
chmod 700 "${DATA_DIR}/images/ssh"

echo ""
echo "==> [2/5] Installing Compute binaries (computed, compute)..."
install_binaries_from_dir() {
    local src_dir="$1"
    for bin in computed compute; do
        if [ ! -f "${src_dir}/${bin}" ]; then
            echo "Error: required binary '${bin}' not found in ${src_dir}" >&2
            exit 1
        fi
        install -m 0755 "${src_dir}/${bin}" "${BIN_DIR}/${bin}"
    done
    for opt_bin in compute-worker compute-agent compute-bench; do
        if [ -f "${src_dir}/${opt_bin}" ]; then
            install -m 0755 "${src_dir}/${opt_bin}" "${BIN_DIR}/${opt_bin}"
        fi
    done
    # Remove stale user-scoped binaries in ~/.local/bin that would shadow a system install.
    if [ "${INSTALL_SCOPE}" = "system" ]; then
        local shadow_dirs=()
        if [ -n "${HOME:-}" ] && [ "${HOME}/.local/bin" != "${BIN_DIR}" ]; then
            shadow_dirs+=("${HOME}/.local/bin")
        fi
        if [ -n "${SUDO_USER:-}" ]; then
            local sudo_home=""
            sudo_home="$(getent passwd "${SUDO_USER}" 2>/dev/null | cut -d: -f6 || true)"
            if [ -n "${sudo_home}" ] && [ "${sudo_home}/.local/bin" != "${BIN_DIR}" ] && [ "${sudo_home}/.local/bin" != "${HOME:-}/.local/bin" ]; then
                shadow_dirs+=("${sudo_home}/.local/bin")
            fi
        fi
        local sdir sbin
        for sdir in "${shadow_dirs[@]}"; do
            [ -d "${sdir}" ] && [ ! -L "${sdir}" ] || continue
            for sbin in compute computed compute-worker compute-agent compute-bench; do
                if [ -e "${sdir}/${sbin}" ] || [ -L "${sdir}/${sbin}" ]; then
                    rm -f "${sdir}/${sbin}"
                    echo "  removed stale user binary ${sdir}/${sbin} (was shadowing ${BIN_DIR}/${sbin})"
                fi
            done
        done
    fi
    # Populate the control-plane /downloads/ mirror so remote nodes can download
    # compute-worker directly from this instance without relying on GitHub Releases.
    # Stage into both <data_dir>/data/downloads (matched by filepath.Dir(db_path)/downloads)
    # and <data_dir>/downloads for compatibility with default/fallback paths.
    stage_worker_download() {
        local bin_src="$1"
        local dl_name="$2"
        local sha=""
        sha="$(sha256_file "${bin_src}" 2>/dev/null || true)"
        for dl_dir in "${DATA_DIR}/data/downloads" "${DATA_DIR}/downloads"; do
            mkdir -p "${dl_dir}"
            install -m 0755 "${bin_src}" "${dl_dir}/${dl_name}"
            if [ -n "${sha}" ]; then
                printf '%s  %s\n' "${sha}" "${dl_name}" > "${dl_dir}/${dl_name}.sha256"
            fi
        done
    }

    if [ -f "${BIN_DIR}/compute-worker" ]; then
        stage_worker_download "${BIN_DIR}/compute-worker" "compute-worker-linux-${ARCH}"
    fi
    for cross_bin in "${src_dir}"/compute-worker-linux-* "${src_dir}"/downloads/compute-worker-linux-*; do
        [ -f "${cross_bin}" ] || continue
        case "${cross_bin}" in
            *.sha256) continue ;;
        esac
        stage_worker_download "${cross_bin}" "$(basename "${cross_bin}")"
    done
    if [ -f "${BIN_DIR}/compute-agent" ]; then
        stage_worker_download "${BIN_DIR}/compute-agent" "compute-agent-linux-${ARCH}"
    fi
    for cross_bin in "${src_dir}"/compute-agent-linux-* "${src_dir}"/downloads/compute-agent-linux-*; do
        [ -f "${cross_bin}" ] || continue
        case "${cross_bin}" in
            *.sha256) continue ;;
        esac
        stage_worker_download "${cross_bin}" "$(basename "${cross_bin}")"
    done
}

if [ -n "${BINARY_DIR}" ]; then
    install_binaries_from_dir "${BINARY_DIR}"
elif [ "${FROM_SOURCE}" -eq 1 ]; then
    if [ -z "${REPO_ROOT}" ]; then
        echo "Error: --from-source requires running inside a Compute git checkout." >&2
        exit 1
    fi
    echo "  building binaries from source in ${REPO_ROOT}..."
    (cd "${REPO_ROOT}" && make build)
    install_binaries_from_dir "${REPO_ROOT}/bin"
elif [ -n "${REPO_ROOT}" ] && command -v go >/dev/null 2>&1; then
    echo "  building binaries from local checkout in ${REPO_ROOT}..."
    (cd "${REPO_ROOT}" && make build)
    install_binaries_from_dir "${REPO_ROOT}/bin"
elif [ -n "${REPO_ROOT}" ] && [ -f "${REPO_ROOT}/bin/computed" ] && [ -f "${REPO_ROOT}/bin/compute" ]; then
    echo "  [WARN] 'go' not found in PATH; installing pre-built binaries from ${REPO_ROOT}/bin" >&2
    install_binaries_from_dir "${REPO_ROOT}/bin"
else
    command -v curl >/dev/null 2>&1 || { echo "Error: curl is required to download release binaries." >&2; exit 1; }
    command -v tar >/dev/null 2>&1 || { echo "Error: tar is required to extract release binaries." >&2; exit 1; }
    TARBALL="compute-suite_${VERSION}_linux_${ARCH}.tar.gz"
    echo "  downloading ${RELEASE_BASE_URL}/${TARBALL}..."
    curl -fsSL -o "${TMP_WORK}/${TARBALL}" "${RELEASE_BASE_URL}/${TARBALL}"
    if [ "${INSECURE_SKIP_VERIFY}" = "1" ]; then
        echo "  [WARN] skipping SHA-256 verification (--insecure-skip-verify)" >&2
    else
        if ! curl -fsSL -o "${TMP_WORK}/checksums.txt" "${RELEASE_BASE_URL}/checksums.txt"; then
            echo "Error: failed to download ${RELEASE_BASE_URL}/checksums.txt for SHA-256 verification (pass --insecure-skip-verify to bypass in airgapped/dev environments)." >&2
            exit 1
        fi
        expected_sha="$(awk -v f="${TARBALL}" '$2 == f || $2 == ("*" f) {print $1; exit}' "${TMP_WORK}/checksums.txt")"
        if [ -z "${expected_sha}" ]; then
            echo "Error: ${TARBALL} not found in checksums.txt (pass --insecure-skip-verify to bypass)." >&2
            exit 1
        fi
        if ! got_sha="$(sha256_file "${TMP_WORK}/${TARBALL}")"; then
            echo "Error: neither sha256sum nor shasum is installed to verify ${TARBALL} (install coreutils/perl or pass --insecure-skip-verify)." >&2
            exit 1
        fi
        if [ "${got_sha}" != "${expected_sha}" ]; then
            echo "Error: SHA-256 mismatch for ${TARBALL} (expected ${expected_sha}, got ${got_sha})" >&2
            exit 1
        fi
        echo "  verified SHA-256 checksum."
    fi
    mkdir -p "${TMP_WORK}/extract"
    tar -xzf "${TMP_WORK}/${TARBALL}" -C "${TMP_WORK}/extract"
    install_binaries_from_dir "${TMP_WORK}/extract"
fi

# Install rootfs chroot builder helper so computed can build Ubuntu 24.04 rootfs after startup.
if [ -n "${REPO_ROOT}" ] && [ -f "${REPO_ROOT}/scripts/build-rootfs-chroot.sh" ]; then
    install -m 0755 "${REPO_ROOT}/scripts/build-rootfs-chroot.sh" "${SHARE_DIR}/build-rootfs-chroot.sh"
elif command -v curl >/dev/null 2>&1; then
    if curl -fsSL -o "${TMP_WORK}/build-rootfs-chroot.sh" "${RAW_REPO_URL}/scripts/build-rootfs-chroot.sh"; then
        install -m 0755 "${TMP_WORK}/build-rootfs-chroot.sh" "${SHARE_DIR}/build-rootfs-chroot.sh"
    else
        echo "  [WARN] failed to download ${RAW_REPO_URL}/scripts/build-rootfs-chroot.sh; automatic rootfs chroot build may be unavailable (set --ref or COMPUTE_GIT_REF if using a custom branch)." >&2
    fi
fi

echo ""
echo "==> [3/5] Checking Firecracker runtime..."
if [ "${SKIP_FIRECRACKER}" -eq 1 ]; then
    echo "  skipped (--skip-firecracker)"
elif [ "${DAEMON_MODE}" = "master" ]; then
    echo "  skipped (--mode master; Firecracker runs on worker nodes)"
elif command -v firecracker >/dev/null 2>&1 || [ -x "${BIN_DIR}/firecracker" ]; then
    echo "  firecracker already installed: $(command -v firecracker 2>/dev/null || echo "${BIN_DIR}/firecracker")"
else
    if command -v curl >/dev/null 2>&1 && command -v tar >/dev/null 2>&1; then
        FC_TGZ="firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}.tgz"
        FC_URL="https://github.com/firecracker-microvm/firecracker/releases/download/${FIRECRACKER_VERSION}/${FC_TGZ}"
        echo "  downloading Firecracker ${FIRECRACKER_VERSION} (${FC_ARCH})..."
        if curl -fsSL -o "${TMP_WORK}/${FC_TGZ}" "${FC_URL}"; then
            if [ "${INSECURE_SKIP_VERIFY}" = "1" ]; then
                echo "  [WARN] skipping Firecracker SHA-256 verification (--insecure-skip-verify)" >&2
            else
                if ! got_fc="$(sha256_file "${TMP_WORK}/${FC_TGZ}")"; then
                    echo "Error: neither sha256sum nor shasum is installed to verify Firecracker (pass --insecure-skip-verify to bypass)." >&2
                    exit 1
                fi
                if [ "${got_fc}" != "${FC_SHA256}" ]; then
                    echo "Error: Firecracker SHA-256 mismatch (expected ${FC_SHA256}, got ${got_fc})" >&2
                    exit 1
                fi
            fi
            tar -xzf "${TMP_WORK}/${FC_TGZ}" -C "${TMP_WORK}"
            install -m 0755 "${TMP_WORK}/release-${FIRECRACKER_VERSION}-${FC_ARCH}/firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}" "${BIN_DIR}/firecracker"
            install -m 0755 "${TMP_WORK}/release-${FIRECRACKER_VERSION}-${FC_ARCH}/jailer-${FIRECRACKER_VERSION}-${FC_ARCH}" "${BIN_DIR}/jailer"
            echo "  installed ${BIN_DIR}/firecracker and ${BIN_DIR}/jailer"
        else
            echo "  [WARN] could not download Firecracker; install manually or use Podman/QEMU runtime." >&2
        fi
    else
        echo "  [WARN] curl/tar not found; skipping Firecracker download." >&2
    fi
fi

echo ""
echo "==> [4/5] Writing default configuration (${CONFIG_DIR}/daemon.json)..."

detect_host_ip() {
    # Prefer Tailscale IPv4 (100.64.0.0/10) if available, else primary outbound LAN IP.
    if command -v tailscale >/dev/null 2>&1; then
        ts_ip="$(tailscale ip -4 2>/dev/null | head -n1 || true)"
        if [ -n "${ts_ip}" ]; then
            printf '%s\n' "${ts_ip}"
            return 0
        fi
    fi
    if command -v ip >/dev/null 2>&1; then
        lan_ip="$(ip -4 route get 8.8.8.8 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") {print $(i+1); exit}}' || true)"
        if [ -n "${lan_ip}" ]; then
            printf '%s\n' "${lan_ip}"
            return 0
        fi
    fi
    if command -v hostname >/dev/null 2>&1; then
        hn_ip="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
        if [ -n "${hn_ip}" ]; then
            printf '%s\n' "${hn_ip}"
            return 0
        fi
    fi
    return 1
}

is_loopback_listen_addr() {
    case "$1" in
        127.*|localhost:*|"[::1]:"*|unix://*) return 0 ;;
        *) return 1 ;;
    esac
}

if [ "${EXPOSE_NETWORK}" -eq 1 ] && [ -z "${LISTEN_ADDR}" ]; then
    LISTEN_ADDR="0.0.0.0:18080"
fi
if [ -z "${LISTEN_ADDR}" ]; then
    LISTEN_ADDR="127.0.0.1:18080"
fi

LISTEN_PORT="${LISTEN_ADDR##*:}"
case "${LISTEN_PORT}" in
    *[!0-9]*|"") LISTEN_PORT="18080" ;;
esac

if ! is_loopback_listen_addr "${LISTEN_ADDR}"; then
    EXPOSE_NETWORK=1
fi

if [ "${EXPOSE_NETWORK}" -eq 1 ] && [ -z "${PUBLIC_URL}" ]; then
    DETECTED_IP="$(detect_host_ip || true)"
    if [ -n "${DETECTED_IP}" ]; then
        PUBLIC_URL="http://${DETECTED_IP}:${LISTEN_PORT}"
    fi
fi

ENV_FILE="${CONFIG_DIR}/compute.env"
if [ "${EXPOSE_NETWORK}" -eq 1 ]; then
    if [ -z "${ADMIN_PASSWORD}" ] || [ "${ADMIN_PASSWORD}" = "admin" ]; then
        if [ -f "${ENV_FILE}" ] && grep -qE '^COMPUTE_ADMIN_PASSWORD=.+' "${ENV_FILE}" && ! grep -qE '^COMPUTE_ADMIN_PASSWORD=admin$' "${ENV_FILE}"; then
            echo "  preserving existing strong admin password in ${ENV_FILE}"
        else
            if command -v openssl >/dev/null 2>&1; then
                GENERATED_ADMIN_PASSWORD="$(openssl rand -base64 24 | tr '+/' '-_' | tr -d '=')"
            else
                GENERATED_ADMIN_PASSWORD="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
            fi
            ADMIN_PASSWORD="${GENERATED_ADMIN_PASSWORD}"
        fi
    fi
fi

if [ -n "${ADMIN_PASSWORD}" ] && [ "${ADMIN_PASSWORD}" != "admin" ]; then
    write_env_var_atomic "${ENV_FILE}" "COMPUTE_ADMIN_PASSWORD" "${ADMIN_PASSWORD}"
    echo "  saved admin password override to ${ENV_FILE} (mode 0600)"
fi

DAEMON_CONFIG="${CONFIG_DIR}/daemon.json"
if [ -f "${DAEMON_CONFIG}" ]; then
    echo "  preserving existing ${DAEMON_CONFIG}"
else
    FIRECRACKER_PATH=""
    if [ -x "${BIN_DIR}/firecracker" ]; then
        FIRECRACKER_PATH="${BIN_DIR}/firecracker"
    elif command -v firecracker >/dev/null 2>&1; then
        FIRECRACKER_PATH="$(command -v firecracker)"
    fi
    PUBLIC_URL_JSON_LINE=""
    if [ -n "${PUBLIC_URL}" ]; then
        PUBLIC_URL_JSON_LINE="    \"public_url\": \"$(json_escape "${PUBLIC_URL}")\","
    fi
    FIRECRACKER_JSON_LINE=""
    if [ -n "${FIRECRACKER_PATH}" ]; then
        FIRECRACKER_JSON_LINE="    \"firecracker_bin\": \"$(json_escape "${FIRECRACKER_PATH}")\","
    fi
    CFG_TMP="$(mktemp "${CONFIG_DIR}/.daemon.json.tmp.XXXXXX")"
    cat > "${CFG_TMP}" <<EOF
{
  "server": {
    "mode": "$(json_escape "${DAEMON_MODE}")",
    "listen": "$(json_escape "${LISTEN_ADDR}")",
${PUBLIC_URL_JSON_LINE}
    "db_path": "$(json_escape "${DATA_DIR}/data/state.db")",
${FIRECRACKER_JSON_LINE}
    "auth_enabled": true,
    "auto_bootstrap": true
  },
  "network": {
    "mode": "nat",
    "bridge_name": "mft3br0",
    "bridge_ip": "172.16.0.1/16",
    "subnet": "172.16.0.0/16",
    "gateway_ip": "172.16.0.1"
  },
  "defaults": {
    "vcpus": 1,
    "memory_mb": 2048,
    "disk_size_mb": 51200,
    "image": "ubuntu-24"
  },
  "images": {
    "images_dir": "$(json_escape "${DATA_DIR}/images")",
    "vms_dir": "$(json_escape "${DATA_DIR}/vms")",
    "default_kernel": "vmlinux",
    "default_rootfs": "ubuntu-24.04.ext4",
    "ssh_key_path": "$(json_escape "${DATA_DIR}/images/ssh/id_ed25519")"
  },
  "resources": {
    "max_running_vms": 0,
    "max_total_vcpus": 0,
    "max_total_memory_mb": 0,
    "max_total_disk_mb": 0,
    "min_free_disk_space_mb": 512
  },
  "jobs": {
    "local_execution": true,
    "max_concurrent": 2,
    "boot_timeout_seconds": 90
  }
}
EOF
    chmod 0644 "${CFG_TMP}"
    mv -f "${CFG_TMP}" "${DAEMON_CONFIG}"
    echo "  wrote ${DAEMON_CONFIG}"
fi

echo ""
echo "==> [5/5] Configuring & starting Compute daemon..."
STARTED_DAEMON=0
SHOULD_SETUP_SYSTEMD=0
if [ "${INSTALL_SYSTEMD}" = "1" ]; then
    SHOULD_SETUP_SYSTEMD=1
elif [ "${INSTALL_SYSTEMD}" = "auto" ] && [ "${INSTALL_SCOPE}" = "system" ]; then
    SHOULD_SETUP_SYSTEMD=1
fi

if [ "${SHOULD_SETUP_SYSTEMD}" -eq 1 ]; then
    if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
        if [ "${INSTALL_SYSTEMD}" = "1" ]; then
            echo "Error: --systemd was requested, but systemd is not active on this host." >&2
            exit 1
        fi
        echo "  systemd not active; start the daemon with:"
        echo "    COMPUTE_ADMIN_PASSWORD=admin ${BIN_DIR}/computed --config ${DAEMON_CONFIG}"
    elif "${BIN_DIR}/computed" service --help >/dev/null 2>&1; then
        SVC_ARGS=(
            service install
            --scope "${INSTALL_SCOPE}"
            --binary "${BIN_DIR}/computed"
            --config "${DAEMON_CONFIG}"
            --env-file "${ENV_FILE}"
            --data-dir "${DATA_DIR}"
            --mode "${DAEMON_MODE}"
            --preserve-config
        )
        if [ "${NO_START}" -eq 1 ]; then
            SVC_ARGS+=(--no-start)
        fi
        "${BIN_DIR}/computed" "${SVC_ARGS[@]}"
        if [ "${NO_START}" -eq 0 ]; then
            STARTED_DAEMON=1
        fi
    else
        # Fallback for older pre-built binaries without `computed service install`.
        if [ "${INSTALL_SCOPE}" = "system" ]; then
            UNIT_PATH="/etc/systemd/system/computed.service"
            cat > "${UNIT_PATH}" <<EOF
[Unit]
Description=Compute Daemon
Documentation=https://github.com/Rashid2G/compute
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
WorkingDirectory=${DATA_DIR}
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
Environment=COMPUTE_DATA_DIR=${DATA_DIR}
Environment=COMPUTE_ADMIN_PASSWORD=admin
EnvironmentFile=-${ENV_FILE}
ExecStart=${BIN_DIR}/computed --config ${DAEMON_CONFIG}
KillMode=process
Restart=always
RestartSec=3s
TimeoutStopSec=30s
LimitNOFILE=65536
TasksMax=infinity

[Install]
WantedBy=multi-user.target
EOF
            chmod 0644 "${UNIT_PATH}"
            systemctl daemon-reload
            systemctl enable computed.service
            if [ "${NO_START}" -eq 0 ]; then
                systemctl restart computed.service
                STARTED_DAEMON=1
                echo "  enabled and started systemd service computed.service"
            else
                echo "  installed and enabled ${UNIT_PATH} (--no-start set; start with: sudo systemctl start computed)"
            fi
        else
            USER_UNIT_DIR="${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user"
            mkdir -p "${USER_UNIT_DIR}"
            UNIT_PATH="${USER_UNIT_DIR}/computed.service"
            cat > "${UNIT_PATH}" <<EOF
[Unit]
Description=Compute Daemon
Documentation=https://github.com/Rashid2G/compute
After=network.target
Wants=network.target

[Service]
Type=simple
WorkingDirectory=${DATA_DIR}
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
Environment=COMPUTE_DATA_DIR=${DATA_DIR}
Environment=COMPUTE_ADMIN_PASSWORD=admin
EnvironmentFile=-${ENV_FILE}
ExecStart=${BIN_DIR}/computed --config ${DAEMON_CONFIG}
KillMode=process
Restart=always
RestartSec=3s
TimeoutStopSec=30s

[Install]
WantedBy=default.target
EOF
            chmod 0644 "${UNIT_PATH}"
            systemctl --user daemon-reload
            systemctl --user enable computed.service
            if [ "${NO_START}" -eq 0 ]; then
                systemctl --user restart computed.service
                STARTED_DAEMON=1
                echo "  enabled and started user systemd service computed.service"
            else
                echo "  installed and enabled ${UNIT_PATH} (--no-start set; start with: systemctl --user start computed)"
            fi
        fi
    fi
else
    if [ "${NO_START}" -eq 1 ] || [ "${INSTALL_SYSTEMD}" = "0" ]; then
        echo "  skipping systemd setup; start the daemon with:"
        echo "    COMPUTE_ADMIN_PASSWORD=admin ${BIN_DIR}/computed --config ${DAEMON_CONFIG}"
    else
        echo "  user install without --systemd; start manually or enable as a user service:"
        echo "    ${BIN_DIR}/computed service install --user-service"
        echo "    # or run in foreground:"
        echo "    COMPUTE_ADMIN_PASSWORD=admin ${BIN_DIR}/computed --config ${DAEMON_CONFIG}"
    fi
fi

if [ "${WAIT_READY}" -eq 1 ] && [ "${STARTED_DAEMON}" -eq 1 ]; then
    echo ""
    echo "==> Waiting for background base-image bootstrap to finish..."
    "${BIN_DIR}/compute" setup status --wait
fi

echo ""
echo "==================================================================="
echo "  Compute Installed!"
echo "==================================================================="
echo "  Daemon:        ${BIN_DIR}/computed"
echo "  CLI:           ${BIN_DIR}/compute"
echo "  Data dir:      ${DATA_DIR}"
echo "  Config:        ${DAEMON_CONFIG}"
if [ -n "${PUBLIC_URL}" ]; then
    echo "  Web Dashboard: ${PUBLIC_URL}/  (listen: ${LISTEN_ADDR})"
else
    echo "  Web Dashboard: http://${LISTEN_ADDR}/"
fi
if [ -n "${GENERATED_ADMIN_PASSWORD}" ]; then
    echo "  Admin Login:   admin / ${GENERATED_ADMIN_PASSWORD}"
    echo "                 (saved to ${ENV_FILE} with mode 0600)"
elif [ -n "${COMPUTE_ADMIN_PASSWORD:-}" ]; then
    echo "  Admin Login:   admin / (configured via COMPUTE_ADMIN_PASSWORD)"
elif [ -f "${ENV_FILE}" ] && grep -qE '^COMPUTE_ADMIN_PASSWORD=.+' "${ENV_FILE}" 2>/dev/null; then
    echo "  Admin Login:   admin / (configured in ${ENV_FILE})"
elif [ "${EXPOSE_NETWORK}" -eq 0 ]; then
    echo "  Admin Login:   admin / admin (local-only default)"
fi
echo ""
if [ "${DAEMON_MODE}" = "master" ]; then
    echo "  Master mode active (no local microVMs or base images needed)."
    echo "  Invite worker nodes with: compute node invite --wait"
else
    echo "  Base images (kernel, Ubuntu 24.04 rootfs, SSH key) are installed"
    echo "  automatically by computed after startup."
fi
echo ""
echo "  Check progress:  compute setup status --wait"
echo "  Check readiness: compute doctor"
if [ "${EXPOSE_NETWORK}" -eq 1 ]; then
    echo "  Next: add a worker with \`compute node invite --wait\`"
else
    echo "  Next: add a worker with \`compute node invite --wait\`"
    echo "        (run \`sudo computed expose --restart\` first if workers join over LAN/Tailscale)"
fi
if [ "${INSTALL_SCOPE}" = "user" ]; then
    case ":${PATH}:" in
        *":${BIN_DIR}:"*) ;;
        *)
            echo ""
            echo "  Note: Add ${BIN_DIR} to your PATH:"
            echo "    export PATH=\"${BIN_DIR}:\$PATH\""
            ;;
    esac
fi
echo "==================================================================="
