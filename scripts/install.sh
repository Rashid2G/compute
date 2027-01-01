#!/usr/bin/env bash
# Unified cross-distro installer for Compute (all-in-one, control-plane, worker, cli).
#
# Supports Ubuntu (22.04/24.04+), Debian (12/13), Fedora (41-45), Arch Linux,
# and Rocky Linux 9 / AlmaLinux 9 / RHEL 9 on x86_64 and aarch64.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
#   sudo ./scripts/install.sh [options]
#
# Roles:
#   --role all-in-one     Control plane (computed) + embedded node engine + compute CLI +
#                         compute-worker + compute-agent + VM runtimes (Firecracker, QEMU,
#                         Podman) + host kernel/sysctl prep + VM base images + systemd +
#                         auto-login CLI config [default]
#   --role control-plane  Control plane only (computed --mode control-plane) + compute CLI +
#                         systemd computed.service (no KVM/QEMU/Firecracker/Podman/images)
#   --role worker         Standalone worker node (compute-worker, compute, compute-agent) +
#                         worker OS/runtime dependencies + host kernel/sysctl prep + VM base
#                         images + systemd compute-worker.service connected to --server <url>
#   --role cli            Installs ONLY the compute CLI binary (supports --user without root)
#
# Options:
#   --role <role>               Installation role: all-in-one (default), control-plane, worker, cli
#   --mode <mode>               Legacy alias for --role (all-in-one, control-plane, or master)
#   --worker                    Shorthand for --role worker
#   --system                    System-wide install (/usr/local/bin, /var/lib/compute, /etc/compute) [default]
#   --user                      Rootless user install (~/.local/bin, ~/.compute)
#   --systemd                   Configure, enable, and start systemd unit
#   --no-systemd                Skip systemd unit installation
#   --server <url>              Control-plane URL for --role worker (or COMPUTE_SERVER_URL)
#   --token <token>             Node enrollment token for --role worker (or COMPUTE_NODE_TOKEN)
#   --node-name <name>          Human-readable worker node name (or COMPUTE_NODE_NAME)
#   --pool <pool>               Worker node pool ID (default: default; or COMPUTE_NODE_POOL)
#   --wireguard-endpoint <ep>   Advertised WireGuard UDP endpoint host:port (or COMPUTE_WIREGUARD_ENDPOINT)
#   --labels <k=v,...>          Comma-separated worker node labels (or COMPUTE_NODE_LABELS)
#   --listen <addr>             Control-plane listen address (default: 127.0.0.1:8080, or 0.0.0.0:8080 with --expose)
#   --expose                    Expose control-plane API & Web UI on 0.0.0.0:8080 with strong admin password
#   --public-url <url>          Externally reachable control-plane URL for summary/worker join hints
#   --admin-password <pw>       Initial administrator password (saved to 0600 compute.env)
#   --binary-dir <dir>          Install prebuilt binaries from a local directory
#   --from-source               Build binaries from the current Compute git checkout (make build)
#   --bin-dir <dir>             Override binary installation directory
#   --data-dir <dir>            Override data directory (default: /var/lib/compute or ~/.compute)
#   --config-dir <dir>          Override configuration directory (default: /etc/compute or ~/.compute)
#   --no-deps                   Skip automatic OS package installation
#   --skip-firecracker          Skip downloading Firecracker and Jailer binaries
#   --skip-qemu                 Skip QEMU OS packages and qemu.qcow2 base image generation
#   --skip-podman               Skip Podman OS packages and registry shortname configuration
#   --skip-images               Skip VM base image preparation (compute cluster images)
#   --skip-host-prepare         Skip kernel module loading and sysctl persistence
#   --no-start                  Install and configure without starting services immediately
#   --version <ver>             Release version to download (default: 0.1.0; or COMPUTE_VERSION)
#   --insecure-skip-verify      Skip SHA-256 checksum verification (airgapped/dev environments only)
#   -h, --help                  Show this help message
set -euo pipefail

export PATH="${PATH}:/sbin:/usr/sbin:/usr/local/sbin:/usr/local/bin:/usr/local/go/bin"

SCRIPT_DIR=""
if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
    SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
fi
REPO_ROOT=""
if [ -n "${SCRIPT_DIR}" ] && [ -f "${SCRIPT_DIR}/../go.mod" ] && [ -d "${SCRIPT_DIR}/../cmd/compute" ]; then
    REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
fi

VERSION="${COMPUTE_VERSION:-0.1.0}"
VERSION="${VERSION#v}"
RELEASE_BASE_URL="${COMPUTE_RELEASE_BASE_URL:-https://github.com/Rashid2G/compute/releases/download/v${VERSION}}"
INSECURE_SKIP_VERIFY="${COMPUTE_INSECURE_SKIP_VERIFY:-0}"

FIRECRACKER_VERSION="v1.17.0"
FIRECRACKER_SHA256_X86_64="06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558"
FIRECRACKER_SHA256_AARCH64="e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256"

ROLE="${COMPUTE_ROLE:-${COMPUTE_MODE:-all-in-one}}"
ROLE_EXPLICIT=0
INSTALL_SCOPE="system" # system | user
INSTALL_SYSTEMD="auto" # auto | 1 | 0

FROM_SOURCE=0
BINARY_DIR=""
BIN_DIR=""
DATA_DIR=""
CONFIG_DIR=""

NO_DEPS=0
SKIP_FIRECRACKER=0
SKIP_QEMU=0
SKIP_PODMAN=0
SKIP_IMAGES=0
SKIP_HOST_PREPARE=0
NO_START=0

EXPOSE_NETWORK=0
EXPOSE_EXPLICIT=0
LISTEN_ADDR="${COMPUTE_LISTEN:-}"
LISTEN_EXPLICIT=0
PUBLIC_URL="${COMPUTE_PUBLIC_URL:-}"
ADMIN_USERNAME="${COMPUTE_ADMIN_USERNAME:-admin}"
ADMIN_PASSWORD="${COMPUTE_ADMIN_PASSWORD:-}"
GENERATED_ADMIN_PASSWORD=""

SERVER_URL="${COMPUTE_SERVER_URL:-}"
NODE_TOKEN="${COMPUTE_NODE_TOKEN:-}"
NODE_NAME="${COMPUTE_NODE_NAME:-}"
NODE_POOL="${COMPUTE_NODE_POOL:-}"
WIREGUARD_ENDPOINT="${COMPUTE_WIREGUARD_ENDPOINT:-}"
NODE_LABELS="${COMPUTE_NODE_LABELS:-}"

print_help() {
    if [ -n "${BASH_SOURCE[0]:-}" ] && [ -f "${BASH_SOURCE[0]}" ]; then
        awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
        return 0
    fi
    cat <<'EOF'
Unified cross-distro installer for Compute (all-in-one, control-plane, worker, cli).

Usage:
  curl -fsSL https://raw.githubusercontent.com/Rashid2G/compute/main/scripts/install.sh | sudo bash
  sudo ./scripts/install.sh [--role <all-in-one|control-plane|worker|cli>] [options]

Key options:
  --role <all-in-one|control-plane|worker|cli>  Installation role (default: all-in-one)
  --system / --user                             Install scope (default: --system)
  --systemd / --no-systemd                      Systemd unit setup (default: auto)
  --server <url> --token <token>                Control-plane URL & token (for --role worker)
  --listen <addr> / --expose                    Control-plane listen address (default: 127.0.0.1:8080)
  --admin-password <pw>                         Initial admin password
  --binary-dir <dir> / --from-source            Local binary source overrides
  --no-deps / --skip-firecracker / --skip-qemu / --skip-podman / --skip-images
  --no-start / --version <ver> / --insecure-skip-verify / -h, --help
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        --role)
            ROLE="${2:?--role requires a value (all-in-one, control-plane, worker, or cli)}"
            ROLE_EXPLICIT=1
            shift 2
            ;;
        --role=*)
            ROLE="${1#*=}"
            ROLE_EXPLICIT=1
            shift
            ;;
        --mode)
            ROLE="${2:?--mode requires a value (all-in-one, control-plane, or master)}"
            ROLE_EXPLICIT=1
            shift 2
            ;;
        --mode=*)
            ROLE="${1#*=}"
            ROLE_EXPLICIT=1
            shift
            ;;
        --worker)
            ROLE="worker"
            ROLE_EXPLICIT=1
            shift
            ;;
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
        --server)
            SERVER_URL="${2:?--server requires a control-plane URL}"
            shift 2
            ;;
        --server=*)
            SERVER_URL="${1#*=}"
            shift
            ;;
        --token)
            NODE_TOKEN="${2:?--token requires an enrollment token}"
            shift 2
            ;;
        --token=*)
            NODE_TOKEN="${1#*=}"
            shift
            ;;
        --node-name)
            NODE_NAME="${2:?--node-name requires a value}"
            shift 2
            ;;
        --node-name=*)
            NODE_NAME="${1#*=}"
            shift
            ;;
        --pool)
            NODE_POOL="${2:?--pool requires a value}"
            shift 2
            ;;
        --pool=*)
            NODE_POOL="${1#*=}"
            shift
            ;;
        --wireguard-endpoint)
            WIREGUARD_ENDPOINT="${2:?--wireguard-endpoint requires host:port}"
            shift 2
            ;;
        --wireguard-endpoint=*)
            WIREGUARD_ENDPOINT="${1#*=}"
            shift
            ;;
        --labels)
            NODE_LABELS="${2:?--labels requires k=v,...}"
            shift 2
            ;;
        --labels=*)
            NODE_LABELS="${1#*=}"
            shift
            ;;
        --listen)
            LISTEN_ADDR="${2:?--listen requires host:port}"
            LISTEN_EXPLICIT=1
            shift 2
            ;;
        --listen=*)
            LISTEN_ADDR="${1#*=}"
            LISTEN_EXPLICIT=1
            shift
            ;;
        --expose)
            EXPOSE_NETWORK=1
            EXPOSE_EXPLICIT=1
            shift
            ;;
        --public-url)
            PUBLIC_URL="${2:?--public-url requires a URL}"
            shift 2
            ;;
        --public-url=*)
            PUBLIC_URL="${1#*=}"
            shift
            ;;
        --admin-password)
            ADMIN_PASSWORD="${2:?--admin-password requires a value}"
            shift 2
            ;;
        --admin-password=*)
            ADMIN_PASSWORD="${1#*=}"
            shift
            ;;
        --binary-dir)
            BINARY_DIR="${2:?--binary-dir requires a directory path}"
            shift 2
            ;;
        --binary-dir=*)
            BINARY_DIR="${1#*=}"
            shift
            ;;
        --from-source)
            FROM_SOURCE=1
            shift
            ;;
        --bin-dir)
            BIN_DIR="${2:?--bin-dir requires a directory path}"
            shift 2
            ;;
        --bin-dir=*)
            BIN_DIR="${1#*=}"
            shift
            ;;
        --data-dir)
            DATA_DIR="${2:?--data-dir requires a directory path}"
            shift 2
            ;;
        --data-dir=*)
            DATA_DIR="${1#*=}"
            shift
            ;;
        --config-dir)
            CONFIG_DIR="${2:?--config-dir requires a directory path}"
            shift 2
            ;;
        --config-dir=*)
            CONFIG_DIR="${1#*=}"
            shift
            ;;
        --no-deps)
            NO_DEPS=1
            shift
            ;;
        --skip-firecracker)
            SKIP_FIRECRACKER=1
            shift
            ;;
        --skip-qemu)
            SKIP_QEMU=1
            shift
            ;;
        --skip-podman)
            SKIP_PODMAN=1
            shift
            ;;
        --skip-images)
            SKIP_IMAGES=1
            shift
            ;;
        --skip-host-prepare)
            SKIP_HOST_PREPARE=1
            shift
            ;;
        --no-start)
            NO_START=1
            shift
            ;;
        --version)
            VERSION="${2:?--version requires a value}"
            VERSION="${VERSION#v}"
            RELEASE_BASE_URL="${COMPUTE_RELEASE_BASE_URL:-https://github.com/Rashid2G/compute/releases/download/v${VERSION}}"
            shift 2
            ;;
        --version=*)
            VERSION="${1#*=}"
            VERSION="${VERSION#v}"
            RELEASE_BASE_URL="${COMPUTE_RELEASE_BASE_URL:-https://github.com/Rashid2G/compute/releases/download/v${VERSION}}"
            shift
            ;;
        --insecure-skip-verify)
            INSECURE_SKIP_VERIFY="1"
            shift
            ;;
        -h|--help)
            print_help
            exit 0
            ;;
        *)
            echo "Error: unknown option '$1' (run install.sh --help for usage)." >&2
            exit 2
            ;;
    esac
done

# Normalize role (supporting legacy --mode master / controlplane / allinone).
ROLE="$(printf '%s' "${ROLE}" | tr '[:upper:]' '[:lower:]')"
case "${ROLE}" in
    all-in-one|allinone|standalone|local)
        ROLE="all-in-one"
        ;;
    control-plane|controlplane|master)
        ROLE="control-plane"
        ;;
    worker|node)
        ROLE="worker"
        ;;
    cli|client)
        ROLE="cli"
        ;;
    *)
        echo "Error: invalid --role '${ROLE}' (expected all-in-one, control-plane, worker, or cli)." >&2
        exit 2
        ;;
esac

# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------

log_step() {
    printf '\n==> %s\n' "$*"
}

log_info() {
    printf '  %s\n' "$*"
}

log_warn() {
    printf '  [WARN] %s\n' "$*" >&2
}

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

random_secret() {
    local bytes="${1:-24}"
    if command -v openssl >/dev/null 2>&1; then
        openssl rand -base64 "${bytes}" | tr '+/' '-_' | tr -d '=\n'
    else
        head -c "${bytes}" /dev/urandom | od -An -tx1 | tr -d ' \n'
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

read_env_var() {
    local file="$1"
    local key="$2"
    [ -f "${file}" ] || return 1
    local line
    while IFS= read -r line || [ -n "${line}" ]; do
        case "${line}" in
            "${key}="*)
                printf '%s' "${line#"${key}="}"
                return 0
                ;;
        esac
    done < "${file}"
    return 1
}

write_env_var_atomic() {
    local file="$1"
    local key="$2"
    local val="$3"
    local dir tmp line
    # Strip CR/LF to prevent env-file line injection.
    val="${val//$'\r'/}"
    val="${val//$'\n'/}"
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

# load_env_file_safe exports KEY=VALUE pairs from a mode-0600 env file without
# shell evaluation (immune to $(), backticks, semicolons, or spaces).
load_env_file_safe() {
    local file="$1"
    [ -f "${file}" ] || return 0
    local line key val
    while IFS= read -r line || [ -n "${line}" ]; do
        case "${line}" in
            ""|\#*) continue ;;
            *=*)
                key="${line%%=*}"
                val="${line#*=}"
                case "${key}" in
                    [A-Za-z_][A-Za-z0-9_]*)
                        export "${key}=${val}"
                        ;;
                esac
                ;;
        esac
    done < "${file}"
}

is_wsl2() {
    grep -qiE 'microsoft|wsl' /proc/version 2>/dev/null
}

is_loopback_listen_addr() {
    case "$1" in
        127.*|localhost:*|"[::1]:"*|unix://*) return 0 ;;
        *) return 1 ;;
    esac
}

detect_host_ip() {
    local ts_ip lan_ip hn_ip
    if command -v tailscale >/dev/null 2>&1; then
        ts_ip="$(tailscale ip -4 2>/dev/null | head -n1 || true)"
        if [ -n "${ts_ip}" ]; then
            printf '%s\n' "${ts_ip}"
            return 0
        fi
    fi
    if command -v ip >/dev/null 2>&1; then
        lan_ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") {print $(i+1); exit}}' || true)"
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

# Convert any server URL (bare host:port, http(s)://, or ws(s)://.../api/v1/nodelink)
# into a clean http(s)://<host>[:port][/prefix] base URL for HTTP downloads.
normalize_http_server_url() {
    local raw="$1"
    raw="${raw#"${raw%%[![:space:]]*}"}"
    raw="${raw%"${raw##*[![:space:]]}"}"
    [ -n "${raw}" ] || return 1

    case "${raw}" in
        ws://*)  raw="http://${raw#ws://}" ;;
        wss://*) raw="https://${raw#wss://}" ;;
        http://*|https://*) ;;
        *)       raw="http://${raw}" ;;
    esac
    raw="${raw%/}"
    raw="${raw%/api/v1/nodelink}"
    raw="${raw%/}"
    printf '%s' "${raw}"
}

# Convert any server URL into canonical ws(s)://<host>[:port][/prefix]/api/v1/nodelink
# expected by compute-worker's outbound WebSocket client.
normalize_nodelink_ws_url() {
    local http_base
    http_base="$(normalize_http_server_url "$1")" || return 1
    local ws_base
    case "${http_base}" in
        https://*) ws_base="wss://${http_base#https://}" ;;
        http://*)  ws_base="ws://${http_base#http://}" ;;
        *)         return 1 ;;
    esac
    printf '%s/api/v1/nodelink' "${ws_base}"
}

http_url_from_listen() {
    local addr="$1"
    case "${addr}" in
        0.0.0.0:*)   printf 'http://127.0.0.1:%s' "${addr#0.0.0.0:}" ;;
        "[::]:"*)    printf 'http://127.0.0.1:%s' "${addr#\[::\]:}" ;;
        :*)          printf 'http://127.0.0.1%s' "${addr}" ;;
        http://*|https://*) printf '%s' "${addr%/}" ;;
        *)           printf 'http://%s' "${addr}" ;;
    esac
}

detect_qemu_binary() {
    local arch_bin="qemu-system-x86_64"
    if [ "${ARCH}" = "arm64" ]; then
        arch_bin="qemu-system-aarch64"
    fi
    if command -v "${arch_bin}" >/dev/null 2>&1; then
        command -v "${arch_bin}"
        return 0
    fi
    if [ -x /usr/libexec/qemu-kvm ]; then
        printf '/usr/libexec/qemu-kvm'
        return 0
    fi
    if command -v qemu-kvm >/dev/null 2>&1; then
        command -v qemu-kvm
        return 0
    fi
    return 1
}

# ---------------------------------------------------------------------------
# Platform, Privilege & Path Validation
# ---------------------------------------------------------------------------

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
if [ "${OS}" != "linux" ]; then
    echo "Error: Compute installer requires Linux (detected: ${OS})." >&2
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
        echo "Error: --system install requires root privileges (re-run with sudo, or pass --user for ~/.local/bin)." >&2
        exit 1
    fi
    BIN_DIR="${BIN_DIR:-/usr/local/bin}"
    CONFIG_DIR="${CONFIG_DIR:-/etc/compute}"
    DATA_DIR="${DATA_DIR:-${COMPUTE_DATA_DIR:-/var/lib/compute}}"
else
    BIN_DIR="${BIN_DIR:-${HOME}/.local/bin}"
    CONFIG_DIR="${CONFIG_DIR:-${HOME}/.compute}"
    DATA_DIR="${DATA_DIR:-${COMPUTE_DATA_DIR:-${HOME}/.compute}}"
fi

IMAGES_DIR="${COMPUTE_IMAGES_DIR:-${DATA_DIR}/images}"
WORKER_ENV_FILE="${CONFIG_DIR}/worker.env"
COMPUTE_ENV_FILE="${CONFIG_DIR}/compute.env"
DAEMON_CONFIG="${CONFIG_DIR}/daemon.json"

# Validate worker parameters early (recovering stored values on upgrade re-runs).
if [ "${ROLE}" = "worker" ]; then
    if [ -z "${SERVER_URL}" ] && [ -f "${WORKER_ENV_FILE}" ]; then
        SERVER_URL="$(read_env_var "${WORKER_ENV_FILE}" "COMPUTE_SERVER_URL" || true)"
    fi
    if [ -z "${NODE_TOKEN}" ] && [ -f "${WORKER_ENV_FILE}" ]; then
        NODE_TOKEN="$(read_env_var "${WORKER_ENV_FILE}" "COMPUTE_NODE_TOKEN" || true)"
    fi
    if [ -z "${SERVER_URL}" ]; then
        echo "Error: --role worker requires --server <control-plane-url> (or COMPUTE_SERVER_URL)." >&2
        echo "       On your control plane, generate a join token with: compute cluster token create" >&2
        exit 2
    fi
    if [ -z "${NODE_TOKEN}" ]; then
        echo "Error: --role worker requires --token <secret> (or COMPUTE_NODE_TOKEN)." >&2
        echo "       On your control plane, generate a join token with: compute cluster token create" >&2
        exit 2
    fi
fi

TMP_WORK="$(mktemp -d)"
cleanup() {
    rm -rf "${TMP_WORK}"
}
trap cleanup EXIT

echo "==================================================================="
echo "  Compute Installer (v${VERSION}, linux/${ARCH})"
echo "==================================================================="
echo "  Role:       ${ROLE}"
echo "  Scope:      ${INSTALL_SCOPE}"
echo "  Binaries:   ${BIN_DIR}"
if [ "${ROLE}" != "cli" ]; then
    echo "  Data dir:   ${DATA_DIR}"
    echo "  Config dir: ${CONFIG_DIR}"
fi
echo "==================================================================="

# ---------------------------------------------------------------------------
# Distro Detection & Automatic Dependency Installation
# ---------------------------------------------------------------------------

DISTRO_ID="unknown"
DISTRO_LIKE=""
DISTRO_PRETTY="Linux"

detect_distro() {
    if [ -r /etc/os-release ]; then
        local line k v
        while IFS= read -r line || [ -n "${line}" ]; do
            case "${line}" in
                *=*)
                    k="${line%%=*}"
                    v="${line#*=}"
                    v="${v#\"}"
                    v="${v%\"}"
                    v="${v#\'}"
                    v="${v%\'}"
                    case "${k}" in
                        ID)          DISTRO_ID="$(printf '%s' "${v}" | tr '[:upper:]' '[:lower:]')" ;;
                        ID_LIKE)     DISTRO_LIKE="$(printf '%s' "${v}" | tr '[:upper:]' '[:lower:]')" ;;
                        PRETTY_NAME) DISTRO_PRETTY="${v}" ;;
                    esac
                    ;;
            esac
        done < /etc/os-release
    fi
}

detect_distro_family() {
    local combined=" ${DISTRO_ID} ${DISTRO_LIKE} "
    case "${combined}" in
        *" ubuntu "*|*" debian "*)
            printf 'debian'
            ;;
        *" fedora "*)
            if [ "${DISTRO_ID}" = "fedora" ]; then
                printf 'fedora'
            else
                printf 'rhel'
            fi
            ;;
        *" rhel "*|*" rocky "*|*" almalinux "*|*" centos "*|*" ol "*)
            printf 'rhel'
            ;;
        *" arch "*|*" archlinux "*|*" manjaro "*)
            printf 'arch'
            ;;
        *)
            if command -v apt-get >/dev/null 2>&1; then
                printf 'debian'
            elif command -v pacman >/dev/null 2>&1; then
                printf 'arch'
            elif command -v dnf >/dev/null 2>&1; then
                printf 'rhel'
            else
                printf 'unknown'
            fi
            ;;
    esac
}

ensure_podman_shortnames_conf() {
    [ "${SKIP_PODMAN}" -eq 0 ] || return 0
    [ "$(id -u)" -eq 0 ] || return 0

    local existing_configured=0
    local f
    for f in /etc/containers/registries.conf /etc/containers/registries.conf.d/*.conf; do
        [ -f "${f}" ] || continue
        if grep -Eq '^[[:space:]]*unqualified-search-registries[[:space:]]*=' "${f}" 2>/dev/null; then
            existing_configured=1
            break
        fi
    done

    if [ "${existing_configured}" -eq 0 ]; then
        mkdir -p /etc/containers/registries.conf.d
        cat > /etc/containers/registries.conf.d/99-compute-shortnames.conf <<'EOF'
# Managed by Compute installer so unqualified OCI image names resolve cleanly.
unqualified-search-registries = ["docker.io"]
EOF
        chmod 0644 /etc/containers/registries.conf.d/99-compute-shortnames.conf
        log_info "configured /etc/containers/registries.conf.d/99-compute-shortnames.conf (docker.io)"
    fi
}

install_os_dependencies() {
    detect_distro
    local family
    family="$(detect_distro_family)"

    if [ "${NO_DEPS}" -eq 1 ]; then
        log_info "skipping OS package installation (--no-deps)"
        return 0
    fi

    if [ "$(id -u)" -ne 0 ]; then
        local req_cmds=("curl" "tar")
        if [ "${ROLE}" = "all-in-one" ] || [ "${ROLE}" = "worker" ]; then
            req_cmds=("curl" "tar" "ip" "nft" "mkfs.ext4" "ssh-keygen")
        fi
        local missing=() cmd
        for cmd in "${req_cmds[@]}"; do
            if ! command -v "${cmd}" >/dev/null 2>&1; then
                missing+=("${cmd}")
            fi
        done
        if [ "${#missing[@]}" -gt 0 ]; then
            log_warn "non-root install: missing host commands (${missing[*]}). Install them with your OS package manager."
        fi
        return 0
    fi

    log_step "Installing OS dependencies (${DISTRO_PRETTY}, role=${ROLE})..."

    # Minimal requirements for control-plane and cli roles.
    if [ "${ROLE}" = "control-plane" ] || [ "${ROLE}" = "cli" ]; then
        if command -v curl >/dev/null 2>&1 && command -v tar >/dev/null 2>&1 && [ -d /etc/ssl/certs ]; then
            log_info "ca-certificates, curl, and tar already present"
            return 0
        fi
        case "${family}" in
            debian)
                DEBIAN_FRONTEND=noninteractive apt-get update -qq
                DEBIAN_FRONTEND=noninteractive apt-get install -y ca-certificates curl tar
                ;;
            fedora|rhel)
                dnf install -y ca-certificates curl tar
                ;;
            arch)
                pacman -Sy --noconfirm --needed ca-certificates curl tar
                ;;
            *)
                log_warn "unrecognized package manager for ${DISTRO_PRETTY}; ensure ca-certificates, curl, and tar are installed."
                ;;
        esac
        return 0
    fi

    # Full runtime & networking dependencies for all-in-one and worker roles.
    case "${family}" in
        debian)
            local pkgs=(
                ca-certificates
                curl
                tar
                iproute2
                nftables
                e2fsprogs
                openssh-client
                wireguard-tools
            )
            if [ "${SKIP_QEMU}" -eq 0 ]; then
                if [ "${ARCH}" = "arm64" ]; then
                    pkgs+=(qemu-system-arm qemu-utils)
                else
                    pkgs+=(qemu-system-x86 qemu-utils)
                fi
            fi
            if [ "${SKIP_PODMAN}" -eq 0 ]; then
                pkgs+=(podman uidmap slirp4netns)
            fi
            DEBIAN_FRONTEND=noninteractive apt-get update -qq
            DEBIAN_FRONTEND=noninteractive apt-get install -y "${pkgs[@]}"
            ensure_podman_shortnames_conf
            ;;
        fedora)
            local pkgs=(
                ca-certificates
                curl
                tar
                iproute
                nftables
                e2fsprogs
                openssh-clients
                wireguard-tools
            )
            if [ "${SKIP_PODMAN}" -eq 0 ]; then
                pkgs+=(podman)
            fi
            dnf install -y "${pkgs[@]}"
            if [ "${SKIP_QEMU}" -eq 0 ]; then
                local qemu_core_pkg="qemu-system-x86-core"
                if [ "${ARCH}" = "arm64" ]; then
                    qemu_core_pkg="qemu-system-aarch64-core"
                fi
                if ! dnf install -y "${qemu_core_pkg}" qemu-img; then
                    log_info "${qemu_core_pkg} unavailable; falling back to qemu-kvm qemu-img..."
                    dnf install -y qemu-kvm qemu-img
                fi
            fi
            ;;
        rhel)
            if ! command -v wg >/dev/null 2>&1; then
                dnf install -y epel-release || true
            fi
            local pkgs=(
                ca-certificates
                curl
                tar
                iproute
                nftables
                e2fsprogs
                openssh-clients
            )
            if [ "${SKIP_QEMU}" -eq 0 ]; then
                pkgs+=(qemu-kvm qemu-img)
            fi
            if [ "${SKIP_PODMAN}" -eq 0 ]; then
                pkgs+=(podman)
            fi
            dnf install -y "${pkgs[@]}"
            if ! command -v wg >/dev/null 2>&1; then
                dnf install -y wireguard-tools || log_warn "wireguard-tools package unavailable in enabled repos; kernel WireGuard netlink remains active."
            fi
            ;;
        arch)
            local pkgs=(
                ca-certificates
                curl
                tar
                iproute2
                nftables
                e2fsprogs
                openssh
                wireguard-tools
            )
            if [ "${SKIP_QEMU}" -eq 0 ]; then
                pkgs+=(qemu-base)
            fi
            if [ "${SKIP_PODMAN}" -eq 0 ]; then
                pkgs+=(podman)
            fi
            pacman -Sy --noconfirm --needed "${pkgs[@]}"
            ensure_podman_shortnames_conf
            ;;
        *)
            log_warn "unsupported distro '${DISTRO_PRETTY}' for automatic dependency installation; pass --no-deps after installing iproute2, nftables, e2fsprogs, openssh, wireguard-tools, QEMU, and Podman."
            ;;
    esac
}

install_os_dependencies

ensure_sudo_secure_path() {
    if [ "${INSTALL_SCOPE}" != "system" ] || [ "$(id -u)" -ne 0 ]; then
        return 0
    fi
    if [ "${BIN_DIR}" != "/usr/local/bin" ] || [ ! -d /etc/sudoers.d ] || [ ! -f /etc/sudoers ]; then
        return 0
    fi
    # Rocky/RHEL/AlmaLinux omit /usr/local/bin from sudo's default secure_path,
    # causing `sudo compute ...` to fail with "command not found".
    if grep -Eq '^[[:space:]]*Defaults[[:space:]]+secure_path[[:space:]]*=' /etc/sudoers && \
       ! grep -Eq '^[[:space:]]*Defaults[[:space:]]+secure_path[[:space:]]*=.*(/usr/local/bin)' /etc/sudoers; then
        local sudoers_file="/etc/sudoers.d/compute"
        if [ ! -f "${sudoers_file}" ]; then
            local tmp_sudoers
            tmp_sudoers="$(mktemp)"
            printf 'Defaults secure_path="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"\n' > "${tmp_sudoers}"
            chmod 0440 "${tmp_sudoers}"
            if command -v visudo >/dev/null 2>&1; then
                if visudo -cf "${tmp_sudoers}" >/dev/null 2>&1; then
                    install -m 0440 "${tmp_sudoers}" "${sudoers_file}"
                    rm -f "${tmp_sudoers}"
                    if command -v restorecon >/dev/null 2>&1; then
                        restorecon "${sudoers_file}" 2>/dev/null || true
                    fi
                    log_info "added /usr/local/bin to sudo secure_path (${sudoers_file})"
                else
                    rm -f "${tmp_sudoers}"
                fi
            else
                install -m 0440 "${tmp_sudoers}" "${sudoers_file}"
                rm -f "${tmp_sudoers}"
                if command -v restorecon >/dev/null 2>&1; then
                    restorecon "${sudoers_file}" 2>/dev/null || true
                fi
                log_info "added /usr/local/bin to sudo secure_path (${sudoers_file})"
            fi
        fi
    fi
}

ensure_sudo_secure_path

# ---------------------------------------------------------------------------
# Directories & Host Kernel / Sysctl Preparation
# ---------------------------------------------------------------------------

log_step "Preparing directories..."
mkdir -p "${BIN_DIR}"
if [ "${ROLE}" != "cli" ]; then
    mkdir -p \
        "${CONFIG_DIR}" \
        "${DATA_DIR}" \
        "${DATA_DIR}/artifacts" \
        "${DATA_DIR}/node" \
        "${IMAGES_DIR}"
fi

prepare_host_kernel_and_sysctl() {
    if [ "${ROLE}" != "all-in-one" ] && [ "${ROLE}" != "worker" ]; then
        return 0
    fi
    if [ "${SKIP_HOST_PREPARE}" -eq 1 ]; then
        log_info "skipping host kernel/sysctl preparation (--skip-host-prepare)"
        return 0
    fi
    if [ "$(id -u)" -ne 0 ]; then
        log_info "skipping persistent kernel module/sysctl setup (non-root --user install)"
        return 0
    fi

    log_step "Configuring host kernel modules and IPv4 forwarding..."
    mkdir -p /etc/modules-load.d /etc/sysctl.d

    cat > /etc/modules-load.d/compute.conf <<'EOF'
# Managed by Compute installer
kvm
vhost_vsock
wireguard
tun
nf_tables
EOF
    chmod 0644 /etc/modules-load.d/compute.conf

    cat > /etc/sysctl.d/99-compute.conf <<'EOF'
# Managed by Compute installer
net.ipv4.ip_forward = 1
EOF
    chmod 0644 /etc/sysctl.d/99-compute.conf

    if command -v modprobe >/dev/null 2>&1; then
        local mod
        for mod in kvm vhost_vsock wireguard tun nf_tables; do
            if [ ! -d "/sys/module/${mod}" ]; then
                modprobe "${mod}" 2>/dev/null || log_warn "kernel module '${mod}' could not be loaded (may be built-in or unavailable in this kernel)"
            fi
        done
        if [ "${ARCH}" = "amd64" ] && [ ! -c /dev/kvm ]; then
            if grep -qw vmx /proc/cpuinfo 2>/dev/null; then
                modprobe kvm_intel 2>/dev/null || true
            elif grep -qw svm /proc/cpuinfo 2>/dev/null; then
                modprobe kvm_amd 2>/dev/null || true
            fi
        fi
    fi

    if command -v sysctl >/dev/null 2>&1; then
        sysctl -w net.ipv4.ip_forward=1 >/dev/null 2>&1 || log_warn "failed to apply net.ipv4.ip_forward=1"
    else
        printf '1\n' > /proc/sys/net/ipv4/ip_forward 2>/dev/null || true
    fi
    log_info "persisted /etc/modules-load.d/compute.conf and /etc/sysctl.d/99-compute.conf"

    if [ ! -c /dev/kvm ]; then
        log_warn "/dev/kvm not detected: Firecracker and KVM-accelerated QEMU require VT-x/AMD-V (Podman containers remain available)."
    fi
}

prepare_host_kernel_and_sysctl

# ---------------------------------------------------------------------------
# Binary Acquisition & Staging
# ---------------------------------------------------------------------------

required_binaries_for_role() {
    case "${ROLE}" in
        all-in-one)    printf 'computed compute compute-worker compute-agent' ;;
        control-plane) printf 'computed compute' ;;
        worker)        printf 'compute-worker compute compute-agent' ;;
        cli)           printf 'compute' ;;
    esac
}

remove_shadowing_user_binaries() {
    [ "${INSTALL_SCOPE}" = "system" ] || return 0
    local shadow_dirs=()
    if [ -n "${HOME:-}" ] && [ "${HOME}/.local/bin" != "${BIN_DIR}" ]; then
        shadow_dirs+=("${HOME}/.local/bin")
    fi
    if [ -n "${SUDO_USER:-}" ] && [ "${SUDO_USER}" != "root" ]; then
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
            if [ -e "${BIN_DIR}/${sbin}" ] && { [ -e "${sdir}/${sbin}" ] || [ -L "${sdir}/${sbin}" ]; }; then
                rm -f "${sdir}/${sbin}"
                log_info "removed stale user binary ${sdir}/${sbin} (was shadowing ${BIN_DIR}/${sbin})"
            fi
        done
    done
}

stage_download_artifact() {
    local bin_src="$1"
    local dl_name="$2"
    [ -f "${bin_src}" ] || return 0
    local dl_dir="${DATA_DIR}/downloads"
    mkdir -p "${dl_dir}"
    install -m 0755 "${bin_src}" "${dl_dir}/${dl_name}"
    local sha=""
    sha="$(sha256_file "${bin_src}" 2>/dev/null || true)"
    if [ -n "${sha}" ]; then
        printf '%s  %s\n' "${sha}" "${dl_name}" > "${dl_dir}/${dl_name}.sha256"
        chmod 0644 "${dl_dir}/${dl_name}.sha256"
    fi
}

stage_control_plane_downloads() {
    local src_dir="$1"
    if [ "${ROLE}" != "all-in-one" ] && [ "${ROLE}" != "control-plane" ]; then
        return 0
    fi

    local base
    for base in compute compute-worker compute-agent; do
        if [ -f "${BIN_DIR}/${base}" ]; then
            stage_download_artifact "${BIN_DIR}/${base}" "${base}-linux-${ARCH}"
        elif [ -f "${src_dir}/${base}" ]; then
            stage_download_artifact "${src_dir}/${base}" "${base}-linux-${ARCH}"
        elif [ -f "${src_dir}/${base}-linux-${ARCH}" ]; then
            stage_download_artifact "${src_dir}/${base}-linux-${ARCH}" "${base}-linux-${ARCH}"
        fi
    done

    local cross_bin
    for cross_bin in \
        "${src_dir}"/compute-linux-* \
        "${src_dir}"/compute-worker-linux-* \
        "${src_dir}"/compute-agent-linux-* \
        "${src_dir}"/downloads/compute-linux-* \
        "${src_dir}"/downloads/compute-worker-linux-* \
        "${src_dir}"/downloads/compute-agent-linux-*; do
        [ -f "${cross_bin}" ] || continue
        case "${cross_bin}" in
            *.sha256) continue ;;
        esac
        stage_download_artifact "${cross_bin}" "$(basename "${cross_bin}")"
    done
    log_info "staged worker bootstrap binaries in ${DATA_DIR}/downloads/"
}

resolve_src_binary() {
    local src_dir="$1"
    local name="$2"
    if [ -f "${src_dir}/${name}" ]; then
        printf '%s' "${src_dir}/${name}"
        return 0
    fi
    if [ -f "${src_dir}/${name}-linux-${ARCH}" ]; then
        printf '%s' "${src_dir}/${name}-linux-${ARCH}"
        return 0
    fi
    return 1
}

install_binaries_from_dir() {
    local src_dir="$1"
    local req_list req_bin resolved
    req_list="$(required_binaries_for_role)"

    for req_bin in ${req_list}; do
        if ! resolved="$(resolve_src_binary "${src_dir}" "${req_bin}")"; then
            echo "Error: required binary '${req_bin}' not found in ${src_dir}" >&2
            exit 1
        fi
        install -m 0755 "${resolved}" "${BIN_DIR}/${req_bin}"
        log_info "installed ${BIN_DIR}/${req_bin}"
    done

    if [ "${ROLE}" = "all-in-one" ]; then
        if resolved="$(resolve_src_binary "${src_dir}" "compute-bench" || true)" && [ -n "${resolved}" ]; then
            install -m 0755 "${resolved}" "${BIN_DIR}/compute-bench"
            log_info "installed ${BIN_DIR}/compute-bench"
        fi
    fi

    remove_shadowing_user_binaries
    stage_control_plane_downloads "${src_dir}"
}

download_worker_binaries_from_server() {
    local http_base
    http_base="$(normalize_http_server_url "${SERVER_URL}")" || return 1
    local dl_url="${http_base}/api/v1/downloads"
    local out_dir="${TMP_WORK}/cp-downloads"
    mkdir -p "${out_dir}"

    log_info "attempting direct binary download from ${dl_url}/..."
    local item dl_name expected_sha got_sha
    for item in compute compute-worker compute-agent; do
        dl_name="${item}-linux-${ARCH}"
        if ! curl -fsSL --connect-timeout 5 --max-time 120 -o "${out_dir}/${dl_name}" "${dl_url}/${dl_name}" 2>/dev/null; then
            return 1
        fi
        if [ "${INSECURE_SKIP_VERIFY}" = "1" ]; then
            log_warn "skipping SHA-256 verification for ${dl_name} (--insecure-skip-verify)"
        else
            if ! curl -fsSL --connect-timeout 5 --max-time 30 -o "${out_dir}/${dl_name}.sha256" "${dl_url}/${dl_name}.sha256" 2>/dev/null; then
                log_warn "${dl_url}/${dl_name}.sha256 unavailable; falling back to GitHub Releases"
                return 1
            fi
            expected_sha="$(awk '{print $1; exit}' "${out_dir}/${dl_name}.sha256")"
            if [ -z "${expected_sha}" ]; then
                log_warn "empty checksum in ${dl_name}.sha256; falling back to GitHub Releases"
                return 1
            fi
            if ! got_sha="$(sha256_file "${out_dir}/${dl_name}")"; then
                echo "Error: neither sha256sum nor shasum is installed to verify ${dl_name} (pass --insecure-skip-verify to bypass)." >&2
                exit 1
            fi
            if [ "${got_sha}" != "${expected_sha}" ]; then
                echo "Error: SHA-256 mismatch for ${dl_url}/${dl_name} (expected ${expected_sha}, got ${got_sha})." >&2
                exit 1
            fi
        fi
        mv -f "${out_dir}/${dl_name}" "${out_dir}/${item}"
    done

    log_info "verified SHA-256 checksums from control-plane mirror"
    install_binaries_from_dir "${out_dir}"
    return 0
}

download_binaries_from_github() {
    command -v curl >/dev/null 2>&1 || { echo "Error: curl is required to download release binaries." >&2; exit 1; }
    command -v tar >/dev/null 2>&1 || { echo "Error: tar is required to extract release binaries." >&2; exit 1; }

    local tarball="compute-suite_${VERSION}_linux_${ARCH}.tar.gz"
    if [ "${ROLE}" = "cli" ]; then
        tarball="compute_${VERSION}_linux_${ARCH}.tar.gz"
    fi

    log_info "downloading ${RELEASE_BASE_URL}/${tarball}..."
    if ! curl -fsSL -o "${TMP_WORK}/${tarball}" "${RELEASE_BASE_URL}/${tarball}"; then
        if [ "${ROLE}" = "cli" ]; then
            tarball="compute-suite_${VERSION}_linux_${ARCH}.tar.gz"
            log_info "CLI-only tarball not found; downloading ${RELEASE_BASE_URL}/${tarball}..."
            curl -fsSL -o "${TMP_WORK}/${tarball}" "${RELEASE_BASE_URL}/${tarball}"
        else
            echo "Error: failed to download ${RELEASE_BASE_URL}/${tarball}" >&2
            exit 1
        fi
    fi

    if [ "${INSECURE_SKIP_VERIFY}" = "1" ]; then
        log_warn "skipping SHA-256 verification (--insecure-skip-verify)"
    else
        if ! curl -fsSL -o "${TMP_WORK}/checksums.txt" "${RELEASE_BASE_URL}/checksums.txt"; then
            echo "Error: failed to download ${RELEASE_BASE_URL}/checksums.txt (pass --insecure-skip-verify to bypass)." >&2
            exit 1
        fi
        local expected_sha got_sha
        expected_sha="$(awk -v f="${tarball}" '$2 == f || $2 == ("*" f) {print $1; exit}' "${TMP_WORK}/checksums.txt")"
        if [ -z "${expected_sha}" ]; then
            echo "Error: ${tarball} not found in checksums.txt (pass --insecure-skip-verify to bypass)." >&2
            exit 1
        fi
        if ! got_sha="$(sha256_file "${TMP_WORK}/${tarball}")"; then
            echo "Error: neither sha256sum nor shasum is installed to verify ${tarball}." >&2
            exit 1
        fi
        if [ "${got_sha}" != "${expected_sha}" ]; then
            echo "Error: SHA-256 mismatch for ${tarball} (expected ${expected_sha}, got ${got_sha})." >&2
            exit 1
        fi
        log_info "verified SHA-256 checksum (${tarball})"
    fi

    mkdir -p "${TMP_WORK}/extract"
    tar -xzf "${TMP_WORK}/${tarball}" -C "${TMP_WORK}/extract"
    install_binaries_from_dir "${TMP_WORK}/extract"
}

log_step "Installing Compute binaries (role=${ROLE})..."
if [ -n "${BINARY_DIR}" ]; then
    install_binaries_from_dir "${BINARY_DIR}"
elif [ "${FROM_SOURCE}" -eq 1 ]; then
    if [ -z "${REPO_ROOT}" ]; then
        echo "Error: --from-source requires running inside a Compute git checkout." >&2
        exit 1
    fi
    command -v go >/dev/null 2>&1 || { echo "Error: 'go' toolchain not found in PATH for --from-source build." >&2; exit 1; }
    log_info "building binaries from source in ${REPO_ROOT}..."
    (cd "${REPO_ROOT}" && make build)
    install_binaries_from_dir "${REPO_ROOT}/bin"
elif [ "${ROLE}" = "worker" ] && [ -n "${SERVER_URL}" ] && [ -z "${REPO_ROOT}" ]; then
    if ! download_worker_binaries_from_server; then
        log_info "control-plane /api/v1/downloads/ unavailable; falling back to GitHub Releases..."
        download_binaries_from_github
    fi
elif [ -n "${REPO_ROOT}" ] && command -v go >/dev/null 2>&1; then
    log_info "building binaries from local git checkout in ${REPO_ROOT}..."
    (cd "${REPO_ROOT}" && make build)
    install_binaries_from_dir "${REPO_ROOT}/bin"
elif [ -n "${REPO_ROOT}" ] && [ -d "${REPO_ROOT}/bin" ] && [ -f "${REPO_ROOT}/bin/compute" ]; then
    log_warn "'go' not found in PATH; installing prebuilt binaries from ${REPO_ROOT}/bin"
    install_binaries_from_dir "${REPO_ROOT}/bin"
else
    download_binaries_from_github
fi

# If --role cli, finish cleanly right here!
if [ "${ROLE}" = "cli" ]; then
    if [ "$(id -u)" -eq 0 ] && command -v restorecon >/dev/null 2>&1; then
        restorecon -RF "${BIN_DIR}/compute" 2>/dev/null || true
    fi
    echo ""
    echo "==================================================================="
    echo "  Compute CLI Installed!"
    echo "==================================================================="
    echo "  CLI binary:    ${BIN_DIR}/compute"
    echo ""
    echo "  Connect to a control plane:"
    echo "    compute --server http://<control-plane>:8080 auth login --username admin"
    echo "    compute status"
    if [ "${INSTALL_SCOPE}" = "user" ]; then
        case ":${PATH}:" in
            *":${BIN_DIR}:"*) ;;
            *)
                echo ""
                echo "  Add ${BIN_DIR} to your PATH:"
                echo "    export PATH=\"${BIN_DIR}:\$PATH\""
                ;;
        esac
    fi
    echo "==================================================================="
    exit 0
fi

# ---------------------------------------------------------------------------
# Firecracker + Jailer Runtime Installation
# ---------------------------------------------------------------------------

install_firecracker_runtime() {
    if [ "${ROLE}" = "control-plane" ]; then
        return 0
    fi
    log_step "Ensuring Firecracker microVM runtime..."
    if [ "${SKIP_FIRECRACKER}" -eq 1 ]; then
        log_info "skipped (--skip-firecracker)"
        return 0
    fi
    if [ -x "${BIN_DIR}/firecracker" ] && [ -x "${BIN_DIR}/jailer" ]; then
        log_info "firecracker and jailer already installed in ${BIN_DIR}"
        return 0
    fi
    if command -v firecracker >/dev/null 2>&1 && command -v jailer >/dev/null 2>&1; then
        log_info "firecracker already available: $(command -v firecracker)"
        return 0
    fi

    local fc_tgz="firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}.tgz"
    local fc_url="https://github.com/firecracker-microvm/firecracker/releases/download/${FIRECRACKER_VERSION}/${fc_tgz}"
    log_info "downloading Firecracker ${FIRECRACKER_VERSION} (${FC_ARCH})..."
    if curl -fsSL -o "${TMP_WORK}/${fc_tgz}" "${fc_url}"; then
        if [ "${INSECURE_SKIP_VERIFY}" = "1" ]; then
            log_warn "skipping Firecracker SHA-256 verification (--insecure-skip-verify)"
        else
            local got_fc
            if ! got_fc="$(sha256_file "${TMP_WORK}/${fc_tgz}")"; then
                echo "Error: neither sha256sum nor shasum is installed to verify Firecracker." >&2
                exit 1
            fi
            if [ "${got_fc}" != "${FC_SHA256}" ]; then
                echo "Error: Firecracker SHA-256 mismatch (expected ${FC_SHA256}, got ${got_fc})." >&2
                exit 1
            fi
        fi
        tar -xzf "${TMP_WORK}/${fc_tgz}" -C "${TMP_WORK}"
        install -m 0755 "${TMP_WORK}/release-${FIRECRACKER_VERSION}-${FC_ARCH}/firecracker-${FIRECRACKER_VERSION}-${FC_ARCH}" "${BIN_DIR}/firecracker"
        install -m 0755 "${TMP_WORK}/release-${FIRECRACKER_VERSION}-${FC_ARCH}/jailer-${FIRECRACKER_VERSION}-${FC_ARCH}" "${BIN_DIR}/jailer"
        log_info "installed ${BIN_DIR}/firecracker and ${BIN_DIR}/jailer"
    else
        log_warn "could not download Firecracker from ${fc_url}; QEMU/Podman runtimes remain available."
    fi
}

install_firecracker_runtime

# ---------------------------------------------------------------------------
# VM Base Images (vmlinux, rootfs.ext4, qemu.qcow2)
# ---------------------------------------------------------------------------

bootstrap_vm_images() {
    if [ "${ROLE}" != "all-in-one" ] && [ "${ROLE}" != "worker" ]; then
        return 0
    fi
    log_step "Preparing VM base images (${IMAGES_DIR})..."
    if [ "${SKIP_IMAGES}" -eq 1 ]; then
        log_info "skipped (--skip-images)"
        return 0
    fi

    local img_args=(cluster images --images-dir "${IMAGES_DIR}")
    if [ "${SKIP_QEMU}" -eq 1 ] || ! command -v qemu-img >/dev/null 2>&1; then
        img_args+=(--skip-qemu)
    fi
    "${BIN_DIR}/compute" "${img_args[@]}"
}

bootstrap_vm_images

# ---------------------------------------------------------------------------
# Configuration & Mode-0600 Secret Env Files
# ---------------------------------------------------------------------------

EFFECTIVE_ADMIN_PASSWORD=""
LISTEN_PORT="8080"

configure_control_plane() {
    log_step "Configuring control plane (${DAEMON_CONFIG})..."

    if [ "${EXPOSE_NETWORK}" -eq 1 ] && [ -z "${LISTEN_ADDR}" ]; then
        LISTEN_ADDR="0.0.0.0:8080"
    fi
    if [ -z "${LISTEN_ADDR}" ]; then
        LISTEN_ADDR="127.0.0.1:8080"
    fi

    LISTEN_PORT="${LISTEN_ADDR##*:}"
    case "${LISTEN_PORT}" in
        *[!0-9]*|"") LISTEN_PORT="8080" ;;
    esac

    if ! is_loopback_listen_addr "${LISTEN_ADDR}"; then
        EXPOSE_NETWORK=1
    fi

    local detected_ip=""
    detected_ip="$(detect_host_ip || true)"
    if [ "${EXPOSE_NETWORK}" -eq 1 ] && [ -z "${PUBLIC_URL}" ]; then
        if [ -n "${detected_ip}" ]; then
            PUBLIC_URL="http://${detected_ip}:${LISTEN_PORT}"
        fi
    fi

    # Resolve admin password & JWT secret in mode-0600 compute.env ONLY.
    local existing_pw=""
    existing_pw="$(read_env_var "${COMPUTE_ENV_FILE}" "COMPUTE_ADMIN_PASSWORD" || true)"

    if [ -n "${ADMIN_PASSWORD}" ]; then
        if [ "${EXPOSE_NETWORK}" -eq 1 ] && [ "${ADMIN_PASSWORD}" = "admin" ]; then
            GENERATED_ADMIN_PASSWORD="$(random_secret 24)"
            EFFECTIVE_ADMIN_PASSWORD="${GENERATED_ADMIN_PASSWORD}"
        else
            EFFECTIVE_ADMIN_PASSWORD="${ADMIN_PASSWORD}"
        fi
    elif [ -n "${existing_pw}" ] && { [ "${EXPOSE_NETWORK}" -eq 0 ] || [ "${existing_pw}" != "admin" ]; }; then
        EFFECTIVE_ADMIN_PASSWORD="${existing_pw}"
        log_info "preserving existing admin password in ${COMPUTE_ENV_FILE}"
    elif [ "${EXPOSE_NETWORK}" -eq 1 ]; then
        GENERATED_ADMIN_PASSWORD="$(random_secret 24)"
        EFFECTIVE_ADMIN_PASSWORD="${GENERATED_ADMIN_PASSWORD}"
    else
        EFFECTIVE_ADMIN_PASSWORD="admin"
    fi

    write_env_var_atomic "${COMPUTE_ENV_FILE}" "COMPUTE_ADMIN_USERNAME" "${ADMIN_USERNAME}"
    write_env_var_atomic "${COMPUTE_ENV_FILE}" "COMPUTE_ADMIN_PASSWORD" "${EFFECTIVE_ADMIN_PASSWORD}"

    local existing_jwt=""
    existing_jwt="$(read_env_var "${COMPUTE_ENV_FILE}" "COMPUTE_JWT_SECRET" || true)"
    if [ -z "${existing_jwt}" ]; then
        write_env_var_atomic "${COMPUTE_ENV_FILE}" "COMPUTE_JWT_SECRET" "$(random_secret 32)"
    fi
    log_info "secured credentials in ${COMPUTE_ENV_FILE} (mode 0600)"

    local should_write_cfg=1
    if [ -f "${DAEMON_CONFIG}" ] && [ "${ROLE_EXPLICIT}" -eq 0 ] && [ "${LISTEN_EXPLICIT}" -eq 0 ] && [ "${EXPOSE_EXPLICIT}" -eq 0 ]; then
        should_write_cfg=0
        log_info "preserving existing ${DAEMON_CONFIG}"
    fi

    if [ "${should_write_cfg}" -eq 1 ]; then
        local fc_path="" qemu_path="" podman_path=""
        if [ "${ROLE}" = "all-in-one" ]; then
            if [ -x "${BIN_DIR}/firecracker" ]; then
                fc_path="${BIN_DIR}/firecracker"
            elif command -v firecracker >/dev/null 2>&1; then
                fc_path="$(command -v firecracker)"
            fi
            qemu_path="$(detect_qemu_binary || true)"
            if command -v podman >/dev/null 2>&1; then
                podman_path="$(command -v podman)"
            fi
        fi

        local node_extra=""
        if [ -n "${fc_path}" ]; then
            node_extra="${node_extra}
    \"firecracker_bin\": \"$(json_escape "${fc_path}")\","
        fi
        if [ -n "${qemu_path}" ]; then
            node_extra="${node_extra}
    \"qemu_bin\": \"$(json_escape "${qemu_path}")\","
        fi
        if [ -n "${podman_path}" ]; then
            node_extra="${node_extra}
    \"podman_bin\": \"$(json_escape "${podman_path}")\","
        fi
        local wg_ep="${WIREGUARD_ENDPOINT}"
        if [ -z "${wg_ep}" ] && [ "${ROLE}" = "all-in-one" ] && [ "${EXPOSE_NETWORK}" -eq 1 ] && [ -n "${detected_ip}" ]; then
            wg_ep="${detected_ip}:51820"
        fi
        if [ -n "${wg_ep}" ]; then
            node_extra="${node_extra}
    \"wireguard_endpoint\": \"$(json_escape "${wg_ep}")\","
        fi

        local cfg_tmp
        cfg_tmp="$(mktemp "${CONFIG_DIR}/.daemon.json.tmp.XXXXXX")"
        cat > "${cfg_tmp}" <<EOF
{
  "mode": "$(json_escape "${ROLE}")",
  "listen_addr": "$(json_escape "${LISTEN_ADDR}")",
  "data_dir": "$(json_escape "${DATA_DIR}")",
  "db_path": "$(json_escape "${DATA_DIR}/compute.db")",
  "artifacts_dir": "$(json_escape "${DATA_DIR}/artifacts")",
  "log_format": "json",
  "log_level": "info",
  "node": {
    "state_dir": "$(json_escape "${DATA_DIR}/node")",
    "podman_storage_dir": "$(json_escape "${DATA_DIR}/node/podman")",${node_extra}
    "min_free_disk_mb": 512
  }
}
EOF
        chmod 0644 "${cfg_tmp}"
        mv -f "${cfg_tmp}" "${DAEMON_CONFIG}"
        log_info "wrote ${DAEMON_CONFIG}"
    fi
}

WORKER_WS_URL=""

configure_worker() {
    log_step "Configuring worker node (${WORKER_ENV_FILE})..."

    if ! WORKER_WS_URL="$(normalize_nodelink_ws_url "${SERVER_URL}")"; then
        echo "Error: invalid --server URL '${SERVER_URL}'." >&2
        exit 2
    fi

    write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_SERVER_URL" "${WORKER_WS_URL}"
    write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_NODE_TOKEN" "${NODE_TOKEN}"
    write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_STATE_DIR" "${DATA_DIR}/node"

    if [ -n "${NODE_NAME}" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_NODE_NAME" "${NODE_NAME}"
    fi
    if [ -n "${NODE_POOL}" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_NODE_POOL" "${NODE_POOL}"
    fi
    local wg_ep="${WIREGUARD_ENDPOINT}"
    if [ -z "${wg_ep}" ]; then
        local worker_ip=""
        worker_ip="$(detect_host_ip || true)"
        if [ -n "${worker_ip}" ]; then
            wg_ep="${worker_ip}:51820"
        fi
    fi
    if [ -n "${wg_ep}" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_WIREGUARD_ENDPOINT" "${wg_ep}"
    fi
    if [ -n "${NODE_LABELS}" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_NODE_LABELS" "${NODE_LABELS}"
    fi

    if [ -x "${BIN_DIR}/firecracker" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_FIRECRACKER_BIN" "${BIN_DIR}/firecracker"
    fi
    local qemu_path=""
    qemu_path="$(detect_qemu_binary || true)"
    if [ -n "${qemu_path}" ]; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_QEMU_BIN" "${qemu_path}"
    fi
    if command -v podman >/dev/null 2>&1; then
        write_env_var_atomic "${WORKER_ENV_FILE}" "COMPUTE_PODMAN_BIN" "$(command -v podman)"
    fi

    log_info "wrote worker credentials and runtime config to ${WORKER_ENV_FILE} (mode 0600)"
}

if [ "${ROLE}" = "worker" ]; then
    configure_worker
else
    configure_control_plane
fi

# ---------------------------------------------------------------------------
# SELinux File Contexts & firewalld Integration (Fedora / RHEL / Rocky / Alma)
# ---------------------------------------------------------------------------

configure_selinux_and_firewalld() {
    [ "$(id -u)" -eq 0 ] || return 0

    if command -v restorecon >/dev/null 2>&1; then
        restorecon -RF "${BIN_DIR}" "${CONFIG_DIR}" "${DATA_DIR}" 2>/dev/null || true
        log_info "restored SELinux file contexts on ${BIN_DIR}, ${CONFIG_DIR}, and ${DATA_DIR}"
    fi

    if command -v firewall-cmd >/dev/null 2>&1 && firewall-cmd --state >/dev/null 2>&1; then
        log_step "Configuring active firewalld rules..."
        local fw_changed=0

        if [ "${ROLE}" = "all-in-one" ] || [ "${ROLE}" = "worker" ]; then
            if firewall-cmd --permanent --add-port=51820/udp >/dev/null 2>&1; then
                fw_changed=1
                log_info "opened 51820/udp (WireGuard mesh)"
            fi
            if firewall-cmd --permanent --zone=trusted --add-interface=wg-compute >/dev/null 2>&1; then
                fw_changed=1
            fi
            if firewall-cmd --permanent --zone=trusted --add-interface='cmpbr-*' >/dev/null 2>&1 || \
               firewall-cmd --permanent --zone=trusted --add-interface='cmpbr-+' >/dev/null 2>&1; then
                fw_changed=1
            fi
            # Ensure firewalld permits forwarding from Compute's trusted zone
            # (cmpbr-* / wg-compute) to uplink interfaces while Compute's own
            # atomic nftables chains enforce per-network L3/IMDS/RFC1918 policy.
            if firewall-cmd --permanent --get-policies >/dev/null 2>&1; then
                if ! firewall-cmd --permanent --get-policies 2>/dev/null | grep -qw compute-trusted-fwd; then
                    firewall-cmd --permanent --new-policy=compute-trusted-fwd >/dev/null 2>&1 || true
                fi
                firewall-cmd --permanent --policy=compute-trusted-fwd --add-ingress-zone=trusted >/dev/null 2>&1 || true
                firewall-cmd --permanent --policy=compute-trusted-fwd --add-egress-zone=ANY >/dev/null 2>&1 || true
                firewall-cmd --permanent --policy=compute-trusted-fwd --set-target=ACCEPT >/dev/null 2>&1 || true
                fw_changed=1
                log_info "trusted wg-compute and cmpbr-* bridge forwarding in firewalld"
            fi
        fi

        if { [ "${ROLE}" = "all-in-one" ] || [ "${ROLE}" = "control-plane" ]; } && [ "${EXPOSE_NETWORK}" -eq 1 ]; then
            if firewall-cmd --permanent --add-port="${LISTEN_PORT}/tcp" >/dev/null 2>&1; then
                fw_changed=1
                log_info "opened ${LISTEN_PORT}/tcp (Compute control-plane API & Web UI)"
            fi
        fi

        if [ "${fw_changed}" -eq 1 ]; then
            firewall-cmd --reload >/dev/null 2>&1 || log_warn "firewall-cmd --reload reported an error"
        fi
    fi
}

configure_selinux_and_firewalld

# ---------------------------------------------------------------------------
# Systemd Service Installation & Startup
# ---------------------------------------------------------------------------

SHOULD_SETUP_SYSTEMD=0
if [ "${INSTALL_SYSTEMD}" = "1" ]; then
    SHOULD_SETUP_SYSTEMD=1
elif [ "${INSTALL_SYSTEMD}" = "auto" ]; then
    if [ "${INSTALL_SCOPE}" = "system" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1 && ! is_wsl2; then
        SHOULD_SETUP_SYSTEMD=1
    fi
fi

SERVICE_NAME="computed"
if [ "${ROLE}" = "worker" ]; then
    SERVICE_NAME="compute-worker"
fi

STARTED_SERVICE=0
MANAGED_BY="manual"

setup_and_start_service() {
    log_step "Configuring service (${SERVICE_NAME})..."

    if [ "${SHOULD_SETUP_SYSTEMD}" -eq 1 ]; then
        if ! command -v systemctl >/dev/null 2>&1 || [ ! -d /run/systemd/system ]; then
            echo "Error: --systemd was requested, but systemd is not active on this host." >&2
            exit 1
        fi

        local unit_path sysctl_args=()
        if [ "${INSTALL_SCOPE}" = "system" ]; then
            unit_path="/etc/systemd/system/${SERVICE_NAME}.service"
        else
            local user_unit_dir="${XDG_CONFIG_HOME:-${HOME}/.config}/systemd/user"
            mkdir -p "${user_unit_dir}"
            unit_path="${user_unit_dir}/${SERVICE_NAME}.service"
            sysctl_args=(--user)
        fi

        local user_line="" wanted_by="default.target" after_target="network.target"
        if [ "${INSTALL_SCOPE}" = "system" ]; then
            user_line="User=root"
            wanted_by="multi-user.target"
            after_target="network-online.target"
        fi

        if [ "${ROLE}" = "worker" ]; then
            cat > "${unit_path}" <<EOF
[Unit]
Description=Compute Worker Node Daemon
Documentation=https://github.com/Rashid2G/compute
After=${after_target}
Wants=${after_target}

[Service]
Type=simple
${user_line}
WorkingDirectory=${DATA_DIR}
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
EnvironmentFile=${WORKER_ENV_FILE}
ExecStart=${BIN_DIR}/compute-worker
KillMode=process
Restart=always
RestartSec=3s
TimeoutStopSec=30s
LimitNOFILE=65536
TasksMax=infinity
Delegate=yes

[Install]
WantedBy=${wanted_by}
EOF
        else
            cat > "${unit_path}" <<EOF
[Unit]
Description=Compute Control Plane Daemon
Documentation=https://github.com/Rashid2G/compute
After=${after_target}
Wants=${after_target}

[Service]
Type=simple
${user_line}
WorkingDirectory=${DATA_DIR}
Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
Environment=COMPUTE_DATA_DIR=${DATA_DIR}
EnvironmentFile=-${COMPUTE_ENV_FILE}
ExecStart=${BIN_DIR}/computed --config ${DAEMON_CONFIG}
KillMode=process
Restart=always
RestartSec=3s
TimeoutStopSec=30s
LimitNOFILE=65536
TasksMax=infinity
Delegate=yes

[Install]
WantedBy=${wanted_by}
EOF
        fi

        chmod 0644 "${unit_path}"
        if [ "${INSTALL_SCOPE}" = "system" ] && command -v restorecon >/dev/null 2>&1; then
            restorecon -F "${unit_path}" 2>/dev/null || true
        fi

        systemctl "${sysctl_args[@]}" daemon-reload
        systemctl "${sysctl_args[@]}" enable "${SERVICE_NAME}.service" >/dev/null
        MANAGED_BY="systemd"

        if [ "${NO_START}" -eq 0 ]; then
            systemctl "${sysctl_args[@]}" restart "${SERVICE_NAME}.service"
            STARTED_SERVICE=1
            log_info "enabled and started ${SERVICE_NAME}.service"
        else
            log_info "installed and enabled ${unit_path} (--no-start set)"
        fi
        return 0
    fi

    # Non-systemd path (e.g. WSL2 without systemd, container, --user, or --no-systemd).
    if [ "${INSTALL_SYSTEMD}" = "auto" ] && [ "${NO_START}" -eq 0 ]; then
        local log_file="${DATA_DIR}/${SERVICE_NAME}.log"
        local pid_file="${DATA_DIR}/${SERVICE_NAME}.pid"
        if [ -f "${pid_file}" ]; then
            local old_pid=""
            old_pid="$(cat "${pid_file}" 2>/dev/null || true)"
            if [ -n "${old_pid}" ] && kill -0 "${old_pid}" 2>/dev/null; then
                kill "${old_pid}" 2>/dev/null || true
                sleep 1
            fi
        fi
        if [ "${ROLE}" = "worker" ]; then
            (
                load_env_file_safe "${WORKER_ENV_FILE}"
                nohup "${BIN_DIR}/compute-worker" >> "${log_file}" 2>&1 &
                echo $! > "${pid_file}"
            )
        else
            (
                load_env_file_safe "${COMPUTE_ENV_FILE}"
                nohup "${BIN_DIR}/computed" --config "${DAEMON_CONFIG}" >> "${log_file}" 2>&1 &
                echo $! > "${pid_file}"
            )
        fi
        STARTED_SERVICE=1
        MANAGED_BY="background-daemon"
        log_info "started ${SERVICE_NAME} in background (pid $(cat "${pid_file}"), log: ${log_file})"
    else
        log_info "skipping service startup (--no-systemd or --no-start)"
    fi
}

setup_and_start_service

# ---------------------------------------------------------------------------
# Post-Start Readiness Check, Auto-Login & Doctor Verification
# ---------------------------------------------------------------------------

LOCAL_API_URL=""
if [ "${ROLE}" = "all-in-one" ] || [ "${ROLE}" = "control-plane" ]; then
    LOCAL_API_URL="$(http_url_from_listen "${LISTEN_ADDR}")"
fi

verify_and_autologin() {
    if [ "${STARTED_SERVICE}" -eq 0 ]; then
        return 0
    fi

    if [ "${ROLE}" = "worker" ]; then
        sleep 2
        if [ "${MANAGED_BY}" = "systemd" ] && [ "${INSTALL_SCOPE}" = "system" ]; then
            if ! systemctl is-active --quiet compute-worker.service; then
                echo "Error: compute-worker.service failed to stay active. Recent logs:" >&2
                journalctl -u compute-worker.service -n 25 --no-pager >&2 || true
                exit 1
            fi
        fi
        log_step "Running host readiness diagnostics (compute cluster doctor)..."
        "${BIN_DIR}/compute" cluster doctor --data-dir "${DATA_DIR}/node" || true
        return 0
    fi

    log_step "Waiting for Compute control plane readiness (${LOCAL_API_URL}/api/v1/ready)..."
    local ready=0 i
    for i in $(seq 1 60); do
        if curl -fsS --max-time 2 "${LOCAL_API_URL}/api/v1/ready" >/dev/null 2>&1; then
            ready=1
            break
        fi
        sleep 0.5
    done

    if [ "${ready}" -ne 1 ]; then
        echo "Error: computed did not become ready at ${LOCAL_API_URL}/api/v1/ready within 30s." >&2
        if [ "${MANAGED_BY}" = "systemd" ] && [ "${INSTALL_SCOPE}" = "system" ]; then
            journalctl -u computed.service -n 30 --no-pager >&2 || true
        elif [ -f "${DATA_DIR}/computed.log" ]; then
            tail -n 30 "${DATA_DIR}/computed.log" >&2 || true
        fi
        exit 1
    fi
    log_info "control plane is healthy and ready"

    # Auto-login CLI for invoking user (client.SaveConfig automatically writes to
    # ~${SUDO_USER}/.compute/config.json and chowns it when SUDO_USER is set).
    if printf '%s\n' "${EFFECTIVE_ADMIN_PASSWORD}" | \
        "${BIN_DIR}/compute" --server "${LOCAL_API_URL}" auth login --username "${ADMIN_USERNAME}" >/dev/null 2>&1; then
        if [ -n "${SUDO_USER:-}" ] && [ "${SUDO_USER}" != "root" ]; then
            log_info "configured CLI credentials for user '${SUDO_USER}'"
            # Also configure root's profile so `sudo compute status` works seamlessly.
            printf '%s\n' "${EFFECTIVE_ADMIN_PASSWORD}" | \
                env SUDO_USER="" HOME="/root" "${BIN_DIR}/compute" --server "${LOCAL_API_URL}" auth login --username "${ADMIN_USERNAME}" >/dev/null 2>&1 || true
        else
            log_info "configured CLI credentials"
        fi
    else
        log_warn "automatic CLI login did not complete; run: compute --server ${LOCAL_API_URL} auth login --username ${ADMIN_USERNAME}"
    fi

    if [ "${ROLE}" = "all-in-one" ]; then
        log_step "Running host readiness diagnostics (compute cluster doctor)..."
        "${BIN_DIR}/compute" cluster doctor --data-dir "${DATA_DIR}" || true
    fi
}

verify_and_autologin

# ---------------------------------------------------------------------------
# Final Summary
# ---------------------------------------------------------------------------

echo ""
echo "==================================================================="
echo "  Compute Installation Complete (${ROLE})"
echo "==================================================================="
if [ "${ROLE}" = "worker" ]; then
    echo "  Worker binary: ${BIN_DIR}/compute-worker"
    echo "  CLI binary:    ${BIN_DIR}/compute"
    echo "  Control plane: ${WORKER_WS_URL}"
    echo "  State dir:     ${DATA_DIR}/node"
    echo "  Secrets env:   ${WORKER_ENV_FILE} (mode 0600)"
    echo ""
    echo "  Useful commands:"
    echo "    compute cluster doctor --data-dir ${DATA_DIR}/node"
    if [ "${MANAGED_BY}" = "systemd" ]; then
        echo "    sudo systemctl status compute-worker"
        echo "    sudo journalctl -u compute-worker -f"
    fi
else
    DASHBOARD_URL="${LOCAL_API_URL}/"
    if [ -n "${PUBLIC_URL}" ]; then
        DASHBOARD_URL="${PUBLIC_URL%/}/"
    fi
    echo "  Daemon binary: ${BIN_DIR}/computed"
    echo "  CLI binary:    ${BIN_DIR}/compute"
    echo "  Data dir:      ${DATA_DIR}"
    echo "  Config:        ${DAEMON_CONFIG}"
    echo "  Secrets env:   ${COMPUTE_ENV_FILE} (mode 0600)"
    echo "  Web Dashboard: ${DASHBOARD_URL}"
    if [ -n "${GENERATED_ADMIN_PASSWORD}" ]; then
        echo "  Admin Login:   ${ADMIN_USERNAME} / ${GENERATED_ADMIN_PASSWORD}"
        echo "                 (saved in ${COMPUTE_ENV_FILE})"
    elif [ "${EFFECTIVE_ADMIN_PASSWORD}" = "admin" ] && [ "${EXPOSE_NETWORK}" -eq 0 ]; then
        echo "  Admin Login:   ${ADMIN_USERNAME} / admin (loopback-only default)"
    else
        echo "  Admin Login:   ${ADMIN_USERNAME} / (stored in ${COMPUTE_ENV_FILE})"
    fi
    echo ""
    echo "  Quickstart commands:"
    echo "    compute status"
    echo "    compute cluster doctor"
    if [ "${ROLE}" = "all-in-one" ]; then
        echo "    compute sandbox create --name demo --runtime firecracker"
    fi
    echo "    compute cluster token create"
    if [ "${NO_START}" -eq 1 ] || [ "${STARTED_SERVICE}" -eq 0 ]; then
        echo ""
        if [ "${MANAGED_BY}" = "systemd" ]; then
            echo "  Start service:"
            echo "    sudo systemctl start computed"
        else
            echo "  Start daemon manually (sourcing ${COMPUTE_ENV_FILE}):"
            echo "    sudo bash -c 'set -a && . ${COMPUTE_ENV_FILE} && set +a && exec ${BIN_DIR}/computed --config ${DAEMON_CONFIG}'"
        fi
    fi
fi

if [ "${INSTALL_SCOPE}" = "user" ]; then
    case ":${PATH}:" in
        *":${BIN_DIR}:"*) ;;
        *)
            echo ""
            echo "  Add ${BIN_DIR} to your PATH:"
            echo "    export PATH=\"${BIN_DIR}:\$PATH\""
            ;;
    esac
fi
echo "==================================================================="
