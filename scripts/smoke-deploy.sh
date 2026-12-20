#!/usr/bin/env bash
# Fast post-deploy smoke test for a live Compute host.
# Verifies daemon health/readiness, sandbox boot, exec, DNS + internet egress,
# metadata isolation, and clean teardown (~15-30s).
set -euo pipefail

COMPUTE_BIN="${COMPUTE_BIN:-compute}"
DAEMON_URL="${COMPUTE_DAEMON:-http://127.0.0.1:18080}"
SMOKE_IMAGE="${SMOKE_IMAGE:-ubuntu-24}"
SMOKE_DISK_MB="${SMOKE_DISK_MB:-4096}"
SMOKE_MEMORY_MB="${SMOKE_MEMORY_MB:-512}"
SMOKE_TIMEOUT="${SMOKE_TIMEOUT:-30}"

# Normalize bare host:port into http://host:port for curl checks.
case "$DAEMON_URL" in
  http://*|https://*) BASE_URL="${DAEMON_URL%/}" ;;
  unix://*) BASE_URL="" ;;
  *) BASE_URL="http://${DAEMON_URL%/}" ;;
esac

BOX="smoke-deploy-$(date +%s)-$$"
CREATED=0

cleanup() {
  if [ "$CREATED" -eq 1 ]; then
    echo "==> Cleaning up smoke sandbox $BOX..."
    "$COMPUTE_BIN" sandbox delete "$BOX" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

if [ -n "$BASE_URL" ]; then
  echo "==> [1/5] Checking daemon health and readiness ($BASE_URL)..."
  curl -fsS "${BASE_URL}/api/v1/health" >/dev/null
  curl -fsS "${BASE_URL}/api/v1/ready" >/dev/null
else
  echo "==> [1/5] Checking daemon readiness via $COMPUTE_BIN doctor..."
  "$COMPUTE_BIN" doctor >/dev/null
fi

echo "==> [2/5] Booting ephemeral sandbox $BOX ($SMOKE_IMAGE)..."
"$COMPUTE_BIN" sandbox create \
  --name "$BOX" \
  --image "$SMOKE_IMAGE" \
  --tier 1vcpu \
  --memory "$SMOKE_MEMORY_MB" \
  --disk "$SMOKE_DISK_MB" \
  --start >/dev/null
CREATED=1

echo "==> [3/5] Waiting for guest exec readiness..."
READY=0
for _ in $(seq 1 "$SMOKE_TIMEOUT"); do
  if "$COMPUTE_BIN" sandbox exec "$BOX" -- true >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 1
done
if [ "$READY" -ne 1 ]; then
  echo "ERROR: sandbox $BOX did not become exec-ready within ${SMOKE_TIMEOUT}s" >&2
  exit 1
fi

echo "==> [4/5] Verifying DNS resolution, internet egress, and metadata isolation..."
"$COMPUTE_BIN" sandbox exec "$BOX" -- sh -euc '
  getent hosts archive.ubuntu.com >/dev/null
  curl -fsSI --max-time 10 http://archive.ubuntu.com/ubuntu/dists/noble/InRelease >/dev/null
  if curl -fsS --max-time 3 http://169.254.169.254/ >/dev/null 2>&1; then
    echo "ERROR: sandbox reached link-local metadata IP 169.254.169.254" >&2
    exit 1
  fi
'

echo "==> [5/5] Verifying file write/read round-trip..."
"$COMPUTE_BIN" sandbox exec "$BOX" -- sh -euc '
  printf "smoke-ok\n" > /tmp/compute-smoke.txt
  test "$(cat /tmp/compute-smoke.txt)" = "smoke-ok"
'

echo "OK: post-deploy smoke test passed for $BOX"
