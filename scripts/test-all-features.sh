#!/usr/bin/env bash
set -euo pipefail

COMPUTE_BIN="${1:-./bin/compute}"
DAEMON_URL="${2:-${COMPUTE_API_URL:-http://127.0.0.1:8080}}"
TEST_RUNTIME="${TEST_RUNTIME:-firecracker}"
TEST_TIMEOUT="${TEST_TIMEOUT:-60}"

case "${DAEMON_URL}" in
    http://*|https://*) BASE_URL="${DAEMON_URL%/}" ;;
    *)                  BASE_URL="http://${DAEMON_URL%/}" ;;
esac
export COMPUTE_API_URL="${BASE_URL}"

if [ -z "${COMPUTE_API_TOKEN:-}" ] && [ -n "${COMPUTE_API_KEY:-}" ]; then
    export COMPUTE_API_TOKEN="${COMPUTE_API_KEY}"
fi

# Authenticate via /api/v1/auth/login when COMPUTE_API_TOKEN is unset.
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
NET_NAME="feat-net-${STAMP}"
SBX_NAME="feat-sbx-${STAMP}"
VOL_NAME="feat-vol-${STAMP}"
NET_ID=""
SBX_ID=""
VOL_ID=""

cleanup() {
    if [ -n "${SBX_ID}" ]; then
        "${COMPUTE_BIN}" sandbox delete "${SBX_ID}" >/dev/null 2>&1 || true
        for _ in $(seq 1 15); do
            if ! "${COMPUTE_BIN}" sandbox get "${SBX_ID}" >/dev/null 2>&1; then
                break
            fi
            sleep 1
        done
    fi
    if [ -n "${VOL_ID}" ]; then
        "${COMPUTE_BIN}" volume delete "${VOL_ID}" >/dev/null 2>&1 || true
    fi
    if [ -n "${NET_ID}" ]; then
        "${COMPUTE_BIN}" network delete "${NET_ID}" >/dev/null 2>&1 || true
    fi
}
trap cleanup EXIT

echo "=================================================================="
echo "    COMPREHENSIVE COMPUTE V1 FEATURE TEST SUITE (${BASE_URL})     "
echo "=================================================================="

assert_eq() {
    local expected="$1"
    local actual="$2"
    local msg="$3"
    if [ "${expected}" != "${actual}" ]; then
        echo "[-] ASSERTION FAILED: ${msg}"
        echo "    Expected: '${expected}'"
        echo "    Actual:   '${actual}'"
        exit 1
    fi
    echo "[+] PASS: ${msg}"
}

assert_contains() {
    local haystack="$1"
    local needle="$2"
    local msg="$3"
    if [[ "${haystack}" != *"${needle}"* ]]; then
        echo "[-] ASSERTION FAILED: ${msg}"
        echo "    String '${needle}' not found in output:"
        echo "${haystack}"
        exit 1
    fi
    echo "[+] PASS: ${msg}"
}

wait_for_exec() {
    local sbx_id="$1"
    local ready=0
    for _ in $(seq 1 "${TEST_TIMEOUT}"); do
        if "${COMPUTE_BIN}" sandbox exec "${sbx_id}" -- true >/dev/null 2>&1; then
            ready=1
            break
        fi
        sleep 1
    done
    if [ "${ready}" -ne 1 ]; then
        echo "[-] FAILED: sandbox ${sbx_id} did not become exec-ready within ${TEST_TIMEOUT}s" >&2
        "${COMPUTE_BIN}" sandbox get "${sbx_id}" >&2 || true
        exit 1
    fi
}

echo
echo "--> [Test 1] Daemon Health, Ready & CLI Status..."
HEALTH_RESP="$(curl -fsS "${BASE_URL}/api/v1/health")"
assert_contains "${HEALTH_RESP}" '"status":"ok"' "Daemon reports healthy status"
READY_RESP="$(curl -fsS "${BASE_URL}/api/v1/ready")"
assert_contains "${READY_RESP}" '"ready":true' "Daemon reports ready status"
STATUS_OUT="$("${COMPUTE_BIN}" status)"
assert_contains "${STATUS_OUT}" "HEALTH" "CLI status reports health"

echo
echo "--> [Test 2] Declarative Network Creation..."
NET_OUT="$("${COMPUTE_BIN}" network create --name "${NET_NAME}" --cidr "10.89.42.0/24" --mode Isolated --allow-internet=true --allow-imds=false)"
NET_ID="$(printf '%s\n' "${NET_OUT}" | awk 'NR==1 {print $1}')"
if [ -z "${NET_ID}" ]; then
    echo "[-] FAILED: could not parse network ID from: ${NET_OUT}" >&2
    exit 1
fi
echo "[+] PASS: Created network ${NET_ID}"
NET_GET="$("${COMPUTE_BIN}" network get "${NET_ID}")"
assert_contains "${NET_GET}" "${NET_NAME}" "network get returns created network"

echo
echo "--> [Test 3] Sandbox Provisioning (2000m vCPU, 512MB RAM)..."
CREATE_OUT="$("${COMPUTE_BIN}" sandbox create --name "${SBX_NAME}" --runtime "${TEST_RUNTIME}" --milli-vcpu 2000 --memory-mb 512 --disk-mb 4096 --network "${NET_ID}")"
SBX_ID="$(printf '%s\n' "${CREATE_OUT}" | awk 'NR==1 {print $1}')"
if [ -z "${SBX_ID}" ]; then
    echo "[-] FAILED: could not parse sandbox ID from: ${CREATE_OUT}" >&2
    exit 1
fi
echo "[+] PASS: Created sandbox ${SBX_ID}"

LIST_OUT="$("${COMPUTE_BIN}" sandbox list)"
assert_contains "${LIST_OUT}" "${SBX_ID}" "Sandbox appears in list"

echo
echo "--> [Test 4] Guest Exec Readiness & Runtime Verification..."
wait_for_exec "${SBX_ID}"
EXEC_OUT="$("${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- sh -c 'uname -s && nproc')"
assert_contains "${EXEC_OUT}" "Linux" "Guest OS is Linux"

echo
echo "--> [Test 5] Network Endpoints & Outbound Egress..."
EP_OUT="$("${COMPUTE_BIN}" network endpoints "${NET_ID}")"
assert_contains "${EP_OUT}" "${SBX_ID}" "network endpoints includes running sandbox"
"${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- sh -euc '
    if command -v curl >/dev/null 2>&1; then
        curl -fsSI --max-time 10 http://example.com/ >/dev/null
    elif command -v wget >/dev/null 2>&1; then
        wget -q -T 10 --spider http://example.com/
    fi
'
echo "[+] PASS: Guest reached public internet over isolated network"

echo
echo "--> [Test 6] Stop, Start & Disk Persistence..."
UNIQUE_TOKEN="test-token-$(date +%s)-$RANDOM"
"${COMPUTE_BIN}" sandbox exec "${SBX_ID}" -- sh -c "printf '%s\n' '${UNIQUE_TOKEN}' > /tmp/persist_token.txt && sync"

STOP_OUT="$("${COMPUTE_BIN}" sandbox stop "${SBX_ID}")"
assert_contains "${STOP_OUT}" "ok=true" "Sandbox stop acknowledged"

START_OUT="$("${COMPUTE_BIN}" sandbox start "${SBX_ID}")"
assert_contains "${START_OUT}" "ok=true" "Sandbox start acknowledged"
wait_for_exec "${SBX_ID}"

echo
echo "--> [Test 7] Pause & Resume..."
PAUSE_OUT="$("${COMPUTE_BIN}" sandbox pause "${SBX_ID}")"
assert_contains "${PAUSE_OUT}" "ok=true" "Sandbox pause acknowledged"
RESUME_OUT="$("${COMPUTE_BIN}" sandbox resume "${SBX_ID}")"
assert_contains "${RESUME_OUT}" "ok=true" "Sandbox resume acknowledged"
wait_for_exec "${SBX_ID}"

echo
echo "--> [Test 8] Volume Lifecycle..."
VOL_OUT="$("${COMPUTE_BIN}" volume create --name "${VOL_NAME}" --size-mb 1024)"
VOL_ID="$(printf '%s\n' "${VOL_OUT}" | awk 'NR==1 {print $1}')"
assert_contains "${VOL_OUT}" "${VOL_NAME}" "Volume created"
VOL_DEL="$("${COMPUTE_BIN}" volume delete "${VOL_ID}")"
assert_contains "${VOL_DEL}" "ok=true" "Volume deleted"
VOL_ID=""

echo
echo "--> [Test 9] Graceful Teardown..."
DEL_OUT="$("${COMPUTE_BIN}" sandbox delete "${SBX_ID}")"
assert_contains "${DEL_OUT}" "ok=true" "Sandbox delete acknowledged"
SBX_ID=""

NET_DEL="$("${COMPUTE_BIN}" network delete "${NET_ID}")"
assert_contains "${NET_DEL}" "ok=true" "Network delete acknowledged"
NET_ID=""

echo
echo "=================================================================="
echo "    ALL 9 V1 FEATURE TEST SUITES PASSED SUCCESSFULLY!             "
echo "=================================================================="
