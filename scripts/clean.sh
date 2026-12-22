#!/usr/bin/env bash
# Clean script for Compute repository, build artifacts, and runtime state.
#
# Usage:
#   ./scripts/clean.sh [clean | clean-vms | clean-images | clean-all]
#   make clean | make clean-vms | make clean-images | make clean-all
#
# Targets:
#   clean           Remove build binaries and temporary artifacts
#   clean-vms       Stop processes/VMs, tear down Compute network/bridge/nftables,
#                   and remove VMs, disks, volumes, snapshots, templates, containers,
#                   databases, logs, and sockets (preserves base kernel/rootfs images)
#   clean-images    Remove base kernel, rootfs images, and internal SSH keys
#   clean-all       Everything in clean-vms + clean-images + data directories
#   (Aliases: clean-hard -> clean-vms, clean-hard-all -> clean-all)
#
# Options:
#   --native              Also clean native state under /var/lib/compute and ~/.compute
#   --images-dir <path>   Override images directory to clean
#   --native-dir <path>   Add an extra native data directory to clean (with --native)
#   --dry-run             Show what would be removed without deleting anything
#   -h, --help            Show this help message
#   -y, --yes             Non-interactive mode (proceed without confirmation)
#   -f, --force           Force execution without warnings
set -euo pipefail

export PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${ROOT}"

# Load .env when present so custom data/images paths are respected.
if [ -f .env ]; then
    set -a
    # shellcheck disable=SC1091
    . ./.env
    set +a
fi

DATA_DIR="${COMPUTE_HOST_DATA_DIR:-./data}"
IMAGES_DIR="${COMPUTE_IMAGES_DIR:-${DATA_DIR}/images}"
BRIDGE_NAME="${COMPUTE_BRIDGE_NAME:-mft3br0}"

SUDO=""
if [ "$(id -u)" -ne 0 ]; then
    if command -v sudo >/dev/null 2>&1; then
        SUDO="sudo"
    fi
fi

safe_rm() {
    for target in "$@"; do
        [ -e "${target}" ] || [ -L "${target}" ] || continue
        if [ "${DRY_RUN}" -eq 1 ]; then
            echo "  [dry-run] would remove: ${target}"
            continue
        fi
        if rm -rf "${target}" 2>/dev/null; then
            :
        elif [ -n "${SUDO}" ]; then
            ${SUDO} rm -rf "${target}" 2>/dev/null || true
        fi
    done
}

show_help() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

TARGET=""
FORCE=0
CLEAN_NATIVE=0
DRY_RUN=0
CLI_IMAGES_DIR=""
EXTRA_NATIVE_DIRS=()

while [ $# -gt 0 ]; do
    case "$1" in
        clean)
            TARGET="clean"
            shift
            ;;
        clean-vms|clean-hard|--hard|hard)
            TARGET="clean-vms"
            shift
            ;;
        clean-images)
            TARGET="clean-images"
            shift
            ;;
        clean-all|clean-hard-all|--hard-all|--all|hard-all|all)
            TARGET="clean-all"
            shift
            ;;
        --native)
            CLEAN_NATIVE=1
            shift
            ;;
        --images-dir)
            if [ $# -lt 2 ]; then
                echo "Error: --images-dir requires a path argument" >&2
                exit 2
            fi
            CLI_IMAGES_DIR="$2"
            shift 2
            ;;
        --native-dir)
            if [ $# -lt 2 ]; then
                echo "Error: --native-dir requires a path argument" >&2
                exit 2
            fi
            EXTRA_NATIVE_DIRS+=("$2")
            shift 2
            ;;
        --dry-run)
            DRY_RUN=1
            shift
            ;;
        -y|--yes|-f|--force)
            FORCE=1
            shift
            ;;
        -h|--help)
            show_help
            exit 0
            ;;
        *)
            echo "Error: Unknown argument '$1' (run ./scripts/clean.sh --help for usage)" >&2
            exit 2
            ;;
    esac
done

if [ -n "${CLI_IMAGES_DIR}" ]; then
    IMAGES_DIR="${CLI_IMAGES_DIR}"
fi

collect_native_dirs() {
    local dirs=("/var/lib/compute")
    if [ -n "${HOME:-}" ]; then
        dirs+=("${HOME}/.compute")
    fi
    if [ -n "${SUDO_USER:-}" ]; then
        local sudo_home
        sudo_home="$(getent passwd "${SUDO_USER}" 2>/dev/null | cut -d: -f6 || true)"
        if [ -n "${sudo_home}" ] && [ "${sudo_home}/.compute" != "${HOME:-}/.compute" ]; then
            dirs+=("${sudo_home}/.compute")
        fi
    fi
    local extra
    for extra in "${EXTRA_NATIVE_DIRS[@]}"; do
        [ -n "${extra}" ] && dirs+=("${extra}")
    done
    printf '%s\n' "${dirs[@]}" | awk '!seen[$0]++'
}

if [ -z "${TARGET}" ]; then
    TARGET="clean"
    echo "Notice: No clean target specified. Defaulting to 'clean'."
    echo "        Use 'clean-vms', 'clean-images', or 'clean-all' for deeper cleanup."
fi

clean_binaries_and_build() {
    echo "==> Cleaning binaries and build artifacts..."
    safe_rm bin/ dist/ coverage.out coverage*.out benchmark-results.json benchmark-*.json
    safe_rm compute computed compute-worker compute-bench compute-agent
    safe_rm ./*.test
    safe_rm web/dist web/tsconfig.tsbuildinfo ./*.tsbuildinfo
    echo "  [OK] Binaries, test coverage, and build output removed."
}

stop_processes() {
    echo "==> Stopping running services, containers, and processes..."
    if [ "${DRY_RUN}" -eq 1 ]; then
        echo "  [dry-run] would stop systemd services, Docker Compose stacks, and Compute processes"
        return
    fi

    if command -v systemctl >/dev/null 2>&1; then
        for unit in computed.service compute-worker.service; do
            if systemctl is-active --quiet "${unit}" 2>/dev/null; then
                echo "  Stopping systemd service: ${unit}"
                ${SUDO} systemctl stop "${unit}" 2>/dev/null || true
            fi
        done
    fi

    if command -v docker >/dev/null 2>&1; then
        if [ -f docker-compose.yml ]; then
            echo "  Stopping Docker Compose stack..."
            if [ "${TARGET}" = "clean-all" ]; then
                docker compose --profile gui --profile worker --profile dev down -v --remove-orphans --rmi local 2>/dev/null || true
            else
                docker compose --profile gui --profile worker --profile dev down -v --remove-orphans 2>/dev/null || true
            fi
        fi
        for compose_file in docker-compose.master.yml docker-compose.worker.yml; do
            if [ -f "${compose_file}" ]; then
                if [ "${TARGET}" = "clean-all" ]; then
                    docker compose -f "${compose_file}" down -v --remove-orphans --rmi local 2>/dev/null || true
                else
                    docker compose -f "${compose_file}" down -v --remove-orphans 2>/dev/null || true
                fi
            fi
        done
    fi

    for proc in computed compute-worker firecracker jailer; do
        pids=$(pgrep -x "${proc}" 2>/dev/null || true)
        if [ -n "${pids}" ]; then
            echo "  Stopping process ${proc} (PIDs: ${pids})..."
            kill ${pids} 2>/dev/null || true
            sleep 0.5
            for pid in ${pids}; do
                if kill -0 "${pid}" 2>/dev/null; then
                    kill -9 "${pid}" 2>/dev/null || true
                fi
            done
        fi
    done
    echo "  [OK] All Compute services and processes stopped."
}

clean_network() {
    echo "==> Cleaning TAP network devices and sandbox bridge..."
    if [ "${DRY_RUN}" -eq 1 ]; then
        echo "  [dry-run] would remove Compute TAP devices, bridge ${BRIDGE_NAME}, and inet compute nftables table"
        return
    fi
    if command -v ip >/dev/null 2>&1; then
        for tap in $(ip -o link show 2>/dev/null | awk -F': ' '{print $2}' | grep -E '^mftap-|^fc-tap' || true); do
            echo "  Deleting TAP device: ${tap}"
            if ! ip link delete "${tap}" 2>/dev/null; then
                if [ -n "${SUDO}" ]; then
                    ${SUDO} ip link delete "${tap}" 2>/dev/null || true
                fi
            fi
        done

        if ip link show "${BRIDGE_NAME}" >/dev/null 2>&1; then
            echo "  Removing bridge: ${BRIDGE_NAME}"
            if ! (ip link set "${BRIDGE_NAME}" down && ip link delete "${BRIDGE_NAME}" type bridge) 2>/dev/null; then
                if [ -n "${SUDO}" ]; then
                    ${SUDO} ip link set "${BRIDGE_NAME}" down 2>/dev/null || true
                    ${SUDO} ip link delete "${BRIDGE_NAME}" type bridge 2>/dev/null || true
                fi
            fi
        fi
    fi

    if command -v nft >/dev/null 2>&1; then
        NFT_CMD=""
        if [ "$(id -u)" -eq 0 ]; then
            NFT_CMD="nft"
        elif [ -n "${SUDO}" ]; then
            NFT_CMD="${SUDO} nft"
        fi
        if [ -n "${NFT_CMD}" ] && ${NFT_CMD} list table inet compute >/dev/null 2>&1; then
            echo "  Deleting nftables table: inet compute"
            ${NFT_CMD} delete table inet compute 2>/dev/null || true
        fi
    fi

    if command -v iptables >/dev/null 2>&1; then
        IPT_CMD=""
        if [ "$(id -u)" -eq 0 ]; then
            IPT_CMD="iptables"
        elif [ -n "${SUDO}" ]; then
            IPT_CMD="${SUDO} iptables"
        fi

        if [ -n "${IPT_CMD}" ]; then
            while ${IPT_CMD} -D FORWARD -i "${BRIDGE_NAME}" -j ACCEPT 2>/dev/null; do :; done
            while ${IPT_CMD} -D FORWARD -o "${BRIDGE_NAME}" -j ACCEPT 2>/dev/null; do :; done
            SUBNET="${COMPUTE_SUBNET:-172.16.0.0/16}"
            while ${IPT_CMD} -t nat -D POSTROUTING -s "${SUBNET}" ! -o "${BRIDGE_NAME}" -j MASQUERADE 2>/dev/null; do :; done
        fi
    fi
    echo "  [OK] Network devices and firewall rules cleaned."
}

clean_runtime_state() {
    echo "==> Cleaning runtime VM state, databases, disks, sockets, and logs..."
    safe_rm vms/ snapshots/ disks/ srv-jailer/
    safe_rm ./compute*.sock ./compute*.pid ./computed*.log ./compute-worker*.log
    safe_rm ./state.db ./state.db-shm ./state.db-wal ./compute.db ./compute.db-shm ./compute.db-wal ./audit.db ./audit.db-shm ./audit.db-wal

    if [ -d "${DATA_DIR}" ]; then
        safe_rm "${DATA_DIR}/vms"
        safe_rm "${DATA_DIR}/snapshots"
        safe_rm "${DATA_DIR}/disks"
        safe_rm "${DATA_DIR}/volumes"
        safe_rm "${DATA_DIR}/templates"
        safe_rm "${DATA_DIR}/containers"
        safe_rm "${DATA_DIR}/downloads"
        safe_rm "${DATA_DIR}/data"
        safe_rm "${DATA_DIR}/logs"
        safe_rm "${DATA_DIR}/cache"
        safe_rm "${DATA_DIR}"/*.db "${DATA_DIR}"/*.db-shm "${DATA_DIR}"/*.db-wal
    fi

    # Clean partial build artifacts inside images directory if any
    if [ -d "${IMAGES_DIR}" ]; then
        safe_rm "${IMAGES_DIR}"/.*.part.* "${IMAGES_DIR}"/*.part "${IMAGES_DIR}"/*.tmp
    fi

    # Optional native state cleanup (/var/lib/compute and ~/.compute)
    if [ "${CLEAN_NATIVE}" -eq 1 ]; then
        while IFS= read -r native_dir; do
            [ -d "${native_dir}" ] || continue
            echo "  Cleaning native runtime state in ${native_dir}..."
            safe_rm "${native_dir}/vms" "${native_dir}/snapshots" "${native_dir}/disks" \
                "${native_dir}/volumes" "${native_dir}/templates" "${native_dir}/containers" \
                "${native_dir}/downloads" "${native_dir}/data" "${native_dir}/logs" "${native_dir}/cache" \
                "${native_dir}"/*.db "${native_dir}"/*.db-shm "${native_dir}"/*.db-wal
        done < <(collect_native_dirs)
    fi

    # Clean temporary directories created in /tmp
    echo "==> Cleaning temporary build and test directories in /tmp..."
    safe_rm /tmp/compute-* /tmp/fc-res-* /tmp/j-res-* /tmp/compute-sandboxes 2>/dev/null || true

    # Clean Compute cgroups if present
    if [ -d "/sys/fs/cgroup/compute" ]; then
        if [ "${DRY_RUN}" -eq 1 ]; then
            echo "  [dry-run] would remove cgroup: /sys/fs/cgroup/compute"
        elif ! rmdir /sys/fs/cgroup/compute 2>/dev/null; then
            if [ -n "${SUDO}" ]; then
                ${SUDO} rmdir /sys/fs/cgroup/compute 2>/dev/null || true
            fi
        fi
    fi

    echo "  [OK] Runtime state, databases, disks, and temporary files cleaned."
}

clean_images() {
    echo "==> Cleaning base images, rootfs builds, kernels, and SSH keys..."
    safe_rm "${IMAGES_DIR}"
    if [ "${CLEAN_NATIVE}" -eq 1 ]; then
        while IFS= read -r native_dir; do
            [ -d "${native_dir}/images" ] || continue
            echo "  Removing native images: ${native_dir}/images"
            safe_rm "${native_dir}/images"
        done < <(collect_native_dirs)
    fi
    echo "  [OK] Base images removed."
}

echo "==================================================================="
echo "  Compute Project Cleanup: [${TARGET}]"
echo "==================================================================="

if [ "${TARGET}" != "clean" ] && [ "${FORCE}" -eq 0 ] && [ "${DRY_RUN}" -eq 0 ] && [ -t 0 ]; then
    printf "This will stop Compute processes and remove state (%s). Continue? [y/N] " "${TARGET}"
    read -r reply
    case "${reply}" in
        y|Y|yes|YES) ;;
        *)
            echo "Aborted."
            exit 0
            ;;
    esac
fi

case "${TARGET}" in
    clean)
        clean_binaries_and_build
        ;;

    clean-vms)
        stop_processes
        clean_network
        clean_binaries_and_build
        clean_runtime_state
        echo ""
        echo "==> [PRESERVED] Base images & rootfs preserved in ${IMAGES_DIR}:"
        if [ -d "${IMAGES_DIR}" ]; then
            ls -lh "${IMAGES_DIR}" 2>/dev/null || true
        else
            echo "  (No base images directory currently present)"
        fi
        ;;

    clean-images)
        clean_images
        ;;

    clean-all)
        stop_processes
        clean_network
        clean_binaries_and_build
        clean_runtime_state
        clean_images
        safe_rm "${DATA_DIR}"
        if [ "${CLEAN_NATIVE}" -eq 1 ]; then
            while IFS= read -r native_dir; do
                [ -d "${native_dir}" ] || continue
                echo "  Removing native directory: ${native_dir}"
                safe_rm "${native_dir}"
            done < <(collect_native_dirs)
        fi
        echo "  [OK] Everything cleaned including base images, rootfs, and data directory."
        ;;
esac

echo "==================================================================="
echo "  Cleanup [${TARGET}] complete!"
echo "==================================================================="
