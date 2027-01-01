#!/usr/bin/env bash
# Fast post-deploy smoke test for a live Compute host.
# Verifies /api/v1/health, /api/v1/ready, `compute status`, isolated network +
# sandbox boot, guest exec, DNS + internet egress, IMDS 169.254.169.254
# isolation, file write/read round-trip, and clean teardown.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

if [ -z "${COMPUTE_BIN:-}" ]; then
    if command -v compute >/dev/null 2>&1; then
        COMPUTE_BIN="compute"
    elif [ -x "${ROOT_DIR}/bin/compute" ]; then
        COMPUTE_BIN="${ROOT_DIR}/bin/compute"
    else
        echo "ERROR: compute CLI not found in PATH or ${ROOT_DIR}/bin/compute" >&2
        exit 1
    fi
fi

DAEMON_URL="${COMPUTE_API_URL:-${COMPUTE_DAEMON:-http://127.0.0.1:8080}}"
SMOKE_RUNTIME="${SMOKE_RUNTIME:-firecracker}"
SMOKE_IMAGE="${SMOKE_IMAGE:-}"
SMOKE_CIDR="${SMOKE_CIDR:-10.88.99.0/24}"
SMOKE_VCPU_MILLI="${SMOKE_VCPU_MILLI:-1000}"
SMOKE_MEMORY_MB="${SMOKE_MEMORY_MB:-512}"
SMOKE_DISK_MB="${SMOKE_DISK_MB:-4096}"
SMOKE_TIMEOUT="${SMOKE_TIMEOUT:-45}"

case "${DAEMON_URL}" in
    http://*|https://*) BASE_URL="${DAEMON_URL%/}" ;;
    *)                  BASE_URL="http://${DAEMON_URL%/}" ;;
esac
export COMPUTE_API_URL="${BASE_URL}"

# Support legacy COMPUTE_API_KEY env var if set by caller.
if [ -z "${COMPUTE_API_TOKEN:-}" ] && [ -n "${COMPUTE_API_KEY:-}" ]; then
    export COMPUTE_API_TOKEN="${COMPUTE_API_KEY}"
fi

# Authenticate via /api/v1/auth/login when COMPUTE_API_TOKEN is unset and
# COMPUTE_ADMIN_PASSWORD (or /etc/compute/compute.env when root) is available.
if [ -z "${COMPUTE_API_TOKEN:-}" ]; then
    ADMIN_PASS="${COMPUTE_ADMIN_PASSWORD:-}"
    if [ -z "${ADMIN_PASS}" ] && [ -r /etc/compute/compute.env ]; then
        ADMIN_PASS="$(sed -n 's/^COMPUTE_ADMIN_PASSWORD=//p' /etc/compute/compute.env | tail -n1)"
    fi
    if [ -n "${ADMIN_PASS}" ]; then
        ADMIN_USER="${COMPUTE_ADMIN_USERNAME:-admin}"
        if command -v jq >/dev/null 2>&1; then
            LOGIN_PAYLOAD="$(jq -nc --arg u "${ADMIN_USER}" --arg p "${ADMIN_PASS}" '{username:$u,password:$p}')"
        else
            ESC_USER="${ADMIN_USER//\\/\\\\}"
            ESC_USER="${ESC_USER//\"/\\\"}"
            ESC_PASS="${ADMIN_PASS//\\/\\\\}"
            ESC_PASS="${ESC_PASS//\"/\\\"}"
            LOGIN_PAYLOAD="{\"username\":\"${ESC_USER}\",\"password\":\"${ESC_PASS}\"}"
        fi
        LOGIN_RESP="$(curl -fsS -X POST "${BASE_URL}/api/v1/auth/login" \
            -H "Content-Type: application/json" \
            -d "${LOGIN_PAYLOAD}" 2>/dev/null || true)"
        if [ -n "${LOGIN_RESP}" ]; then
            TOKEN="$(printf '%s' "${LOGIN_RESP}" | sed -n 's/.*"token"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')"
            if [ -n "${TOKEN}" ]; then
                export COMPUTE_API_TOKEN="${TOKEN}"
            fi
        fi
    fi
fi

STAMP="$(date +%s)-$$"
NET_NAME="smoke-net-${STAMP}"
BOX_NAME="smoke-sbx-${STAMP}"
NET_ID=""
SBX_ID=""

cleanup() {
    if [ -n "${SBX_ID}" ]; then
        echo "==> Cleaning up smoke sandbox ${SBX_ID} (${BOX_NAME})..."
        "${COMPUTE_BIN}" sandbox delete "${SBX_ID}" >/dev/null 2>&1 || true
        local _i
        for _i in $(seq 1 15); do
            if ! "${COMPUTE_BIN}" sandbox get "${SBX_ID}" >/dev/null 2>&1; then
                break
            fi
            sleep 1
        done
    fi
    if [ -n "${NET_ID}" ]; then
        echo "==> Cleaning up smoke network ${NET_ID} (${NET_NAME})..."
        "${COMPUTE_BIN}" network delete "${NET_ID}" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

echo "==> [1/5] Checking daemon health, readiness, and CLI status (${BASE_URL})..."
curl -fsS "${BASE_URL}/api/v1/health" >/dev/null
curl -fsS "${BASE_URL}/api/v1/ready" >/dev/null
"${COMPUTE_BIN}" status >/dev/null

echo "==> [2/5] Creating isolated smoke network ${NET_NAME} (${SMOKE_CIDR}) and sandbox ${BOX_NAME} (${SMOKE_RUNTIME})..."
NET_OUT="$("${COMPUTE_BIN}" network create \
    --name "${NET_NAME}" \
    --cidr "${SMOKE_CIDR}" \
    --mode Isolated \
    --allow-internet=true \
    --allow-imds=false)"
NET_ID="$(printf '%s\n' "${NET_OUT}" | awk 'NR==1 {print $1}')"
if [ -z "${NET_ID}" ]; then
    echo "ERROR: failed to parse network ID from: ${NET_OUT}" >&2
    exit 1
fi

CREATE_ARGS=(
    sandbox create
    --name "${BOX_NAME}"
    --runtime "${SMOKE_RUNTIME}"
    --milli-vcpu "${SMOKE_VCPU_MILLI}"
    --memory-mb "${SMOKE_MEMORY_MB}"
    --disk-mb "${SMOKE_DISK_MB}"
    --network "${NET_ID}"
)
if [ -n "${SMOKE_IMAGE}" ]; then
    CREATE_ARGS+=(--image "${SMOKE_IMAGE}")
fi

CREATE_OUT="$("${COMPUTE_BIN}" "${CREATE_ARGS[@]}")"
SBX_ID="$(printf '%s\n' "${CREATE_OUT}" | awk 'NR==1 {print $1}')"
if [ -z "${SBX_ID}" ]; then
    echo "ERROR: failed to parse sandbox ID from: ${CREATE_OUT}" >&2
    exit 1
fi

echo "==> [3/5] Waiting for guest exec readiness (${SBX_ID})..."
READY=0
for _ in $(seq 1 "${SMOKE_TIMEOUT}"); do
    if "${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- true >/dev/null 2>&1; then
        READY=1
        break
    fi
    sleep 1
done
if [ "${READY}" -ne 1 ]; then
    echo "ERROR: sandbox ${SBX_ID} (${BOX_NAME}) did not become exec-ready within ${SMOKE_TIMEOUT}s" >&2
    "${COMPUTE_BIN}" sandbox get "${SBX_ID}" >&2 || true
    exit 1
fi

echo "==> [4/5] Verifying DNS resolution, internet egress, and metadata isolation..."
"${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- sh -euc '
    if command -v nslookup >/dev/null 2>&1; then
        nslookup dl-cdn.alpinelinux.org >/dev/null 2>&1 || nslookup example.com >/dev/null
    elif command -v getent >/dev/null 2>&1; then
        getent hosts example.com >/dev/null
    fi

    if command -v curl >/dev/null 2>&1; then
        curl -fsSI --max-time 10 http://example.com/ >/dev/null
        if curl -fsS --max-time 3 http://169.254.169.254/ >/dev/null 2>&1; then
            echo "ERROR: sandbox reached link-local metadata IP 169.254.169.254" >&2
            exit 1
        fi
    elif command -v wget >/dev/null 2>&1; then
        wget -q -T 10 --spider http://example.com/
        if wget -q -T 3 -O /dev/null http://169.254.169.254/ 2>/dev/null; then
            echo "ERROR: sandbox reached link-local metadata IP 169.254.169.254" >&2
            exit 1
        fi
    else
        echo "ERROR: neither curl nor wget found inside guest rootfs" >&2
        exit 1
    fi
'

echo "==> [5/5] Verifying file write/read round-trip..."
"${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- sh -euc '
    printf "smoke-ok\n" > /tmp/compute-smoke.txt
    test "$(cat /tmp/compute-smoke.txt)" = "smoke-ok"
'

echo "OK: post-deploy smoke test passed for ${SBX_ID} (${BOX_NAME})"
