#!/usr/bin/env bash
# Change the Compute admin password.
#
# Prompts for the new password (input is hidden, never taken from argv or the
# environment), writes COMPUTE_ADMIN_PASSWORD to the daemon's env file, then asks
# for confirmation before restarting the daemon. computed re-syncs the admin
# account's password hash from COMPUTE_ADMIN_PASSWORD on startup, so the new
# password takes effect only after the restart.
#
# Usage:
#   ./scripts/set-admin-password.sh [--mode auto|systemd|user|docker|dev]
#                                   [--env-file PATH]
#   make admin-password
#
# Modes (default: auto-detect):
#   systemd   system unit; env file from the unit's EnvironmentFile
#             (default /etc/compute/compute.env); sudo is used when required
#   user      user unit (~/.config/systemd/user/computed.service)
#   docker    Docker Compose stack; env file ./.env
#   dev       local `make dev` / `sudo make dev` run; env file ./.env
#
# Options:
#   --env-file PATH   Override the env file to update
#   -h, --help        Show this help message
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

MODE="auto"
ENV_FILE=""

usage() {
    awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "${BASH_SOURCE[0]}"
}

while [ $# -gt 0 ]; do
    case "$1" in
        --mode)
            MODE="${2:?--mode requires a value: auto, systemd, user, docker, or dev}"
            shift 2
            ;;
        --mode=*)
            MODE="${1#*=}"
            shift
            ;;
        --env-file)
            ENV_FILE="${2:?--env-file requires a path}"
            shift 2
            ;;
        --env-file=*)
            ENV_FILE="${1#*=}"
            shift
            ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            echo "Unknown option: $1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

die() {
    echo "Error: $*" >&2
    exit 1
}

if [ ! -t 0 ]; then
    die "this script is interactive and must be run from a terminal"
fi

SYSTEM_UNIT="/etc/systemd/system/computed.service"
USER_UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/computed.service"

if [ "$MODE" = "auto" ]; then
    if [ -f "$SYSTEM_UNIT" ]; then
        MODE="systemd"
    elif [ -f "$USER_UNIT" ]; then
        MODE="user"
    elif [ -f "$ROOT/docker-compose.yml" ] && command -v docker >/dev/null 2>&1 \
        && [ -n "$(docker compose -f "$ROOT/docker-compose.yml" ps -q computed 2>/dev/null || true)" ]; then
        MODE="docker"
    elif pgrep -f '(^|/)bin/computed([[:space:]]|$)' >/dev/null 2>&1; then
        MODE="dev"
    else
        die "could not detect how computed is run; pass --mode systemd|user|docker|dev"
    fi
fi

unit_env_file() {
    # Print the EnvironmentFile= path declared in a unit file, if any.
    local unit="$1" line
    line="$(grep -E '^EnvironmentFile=' "$unit" 2>/dev/null | tail -n 1 || true)"
    line="${line#EnvironmentFile=}"
    line="${line#-}"
    line="${line#\"}"
    line="${line%\"}"
    printf '%s' "$line"
}

SUDO=""
case "$MODE" in
    systemd)
        [ -n "$ENV_FILE" ] || ENV_FILE="$(unit_env_file "$SYSTEM_UNIT")"
        [ -n "$ENV_FILE" ] || ENV_FILE="/etc/compute/compute.env"
        ;;
    user)
        [ -n "$ENV_FILE" ] || ENV_FILE="$(unit_env_file "$USER_UNIT")"
        [ -n "$ENV_FILE" ] || ENV_FILE="$HOME/.compute/compute.env"
        ;;
    docker)
        [ -n "$ENV_FILE" ] || ENV_FILE="$ROOT/.env"
        command -v docker >/dev/null 2>&1 || die "docker is not installed or not in PATH"
        ;;
    dev)
        [ -n "$ENV_FILE" ] || ENV_FILE="$ROOT/.env"
        ;;
    *)
        die "invalid --mode '$MODE' (expected auto, systemd, user, docker, or dev)"
        ;;
esac

# Use sudo only when the env file (or its directory, when it must be created)
# is not writable by the current user.
if [ -e "$ENV_FILE" ]; then
    [ -w "$ENV_FILE" ] || SUDO="sudo"
else
    [ -w "$(dirname "$ENV_FILE")" ] || SUDO="sudo"
fi
if [ -n "$SUDO" ] && ! command -v sudo >/dev/null 2>&1; then
    die "$ENV_FILE is not writable and sudo is not available; re-run as root"
fi

echo "Changing the Compute admin password"
echo "  mode:     $MODE"
echo "  env file: $ENV_FILE"
echo

# --- Prompt for the new password (hidden) ---------------------------------
read -r -s -p "New admin password: " PASSWORD
echo
read -r -s -p "Confirm new admin password: " PASSWORD2
echo

[ -n "$PASSWORD" ] || die "password must not be empty"
[ "$PASSWORD" = "$PASSWORD2" ] || die "passwords do not match"
unset PASSWORD2
[ "${#PASSWORD}" -ge 8 ] || die "password must be at least 8 characters"
case "$PASSWORD" in
    *\'*) die "password must not contain a single quote (')" ;;
    *[[:cntrl:]]*) die "password must not contain control characters" ;;
esac

# --- Update COMPUTE_ADMIN_PASSWORD in the env file -------------------------
umask 077
TMP="$(mktemp)"
trap 'rm -f "$TMP"' EXIT

# Single quotes keep the value literal for systemd EnvironmentFile and Docker
# Compose .env parsing; the password is passed via ENVIRON, not interpolated.
if [ -e "$ENV_FILE" ]; then
    ${SUDO:+"$SUDO"} cat "$ENV_FILE" >"$TMP"
else
    : >"$TMP"
fi
NEW_PASSWORD="$PASSWORD" awk '
    BEGIN { line = "COMPUTE_ADMIN_PASSWORD=\047" ENVIRON["NEW_PASSWORD"] "\047" }
    /^[[:space:]]*COMPUTE_ADMIN_PASSWORD[[:space:]]*=/ {
        if (!done) { print line; done = 1 }
        next
    }
    { print }
    END { if (!done) print line }
' "$TMP" >"$TMP.new"
mv "$TMP.new" "$TMP"
unset PASSWORD

if [ -n "$SUDO" ] && [ ! -e "$ENV_FILE" ]; then
    $SUDO install -d -m 0755 "$(dirname "$ENV_FILE")"
    $SUDO install -m 0600 /dev/null "$ENV_FILE"
elif [ ! -e "$ENV_FILE" ]; then
    mkdir -p "$(dirname "$ENV_FILE")"
    install -m 0600 /dev/null "$ENV_FILE"
fi
# tee into the existing file keeps its owner and mode.
${SUDO:+"$SUDO"} tee "$ENV_FILE" <"$TMP" >/dev/null
echo "Updated COMPUTE_ADMIN_PASSWORD in $ENV_FILE"
echo

# --- Restart (with confirmation) -------------------------------------------
if [ "$MODE" = "dev" ]; then
    echo "The new password takes effect after restarting your 'make dev' / 'sudo make dev' process."
    echo "Stop the running process (Ctrl+C) and start it again."
    exit 0
fi

restart_cmd=()
case "$MODE" in
    systemd) restart_cmd=(${SUDO:+"$SUDO"} systemctl restart computed.service) ;;
    user)    restart_cmd=(systemctl --user restart computed.service) ;;
    docker)  restart_cmd=(docker compose -f "$ROOT/docker-compose.yml" up -d --force-recreate computed) ;;
esac

echo "The new password takes effect only after the daemon restarts."
echo "A restart briefly interrupts the API and web UI."
read -r -p "Restart computed now? [y/N] " answer
case "$answer" in
    y|Y|yes|YES|Yes)
        echo "+ ${restart_cmd[*]}"
        "${restart_cmd[@]}"
        echo "computed restarted. Sign in with the new password."
        ;;
    *)
        echo "Not restarting. Apply the new password later with:"
        echo "  ${restart_cmd[*]}"
        ;;
esac
