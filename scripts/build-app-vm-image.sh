#!/usr/bin/env bash
# build-app-vm-image.sh — Build a Firecracker-compatible Ubuntu 24.04 rootfs that
# runs the full Compute application (daemon + Web GUI + CLI) on boot.
#
# Usage: sudo ./scripts/build-app-vm-image.sh [output.ext4] [size_mb]
#
# The resulting image is a bootable ext4 rootfs for the Firecracker kernel in
# data/images/vmlinux. It starts `computed` on :18080 and the embedded Web GUI
# on :8080 inside the microVM.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_IMG="${1:-${REPO_ROOT}/data/images/app-server.ext4}"
SIZE_MB="${2:-3072}"
SUITE="${UBUNTU_SUITE:-noble}"
MIRROR="${UBUNTU_MIRROR:-http://archive.ubuntu.com/ubuntu}"
KEYRING="/usr/share/keyrings/ubuntu-archive-keyring.gpg"
MNT="$(mktemp -d /tmp/compute-appvm-mnt-XXXXXX)"
TMP_IMG=""
BIN_SRC="${REPO_ROOT}/bin"

case "$(uname -m)" in
    x86_64 | amd64) DEB_ARCH="amd64" ;;
    aarch64 | arm64) DEB_ARCH="arm64" ;;
    *)
        echo "unsupported architecture: $(uname -m) (expected x86_64 or aarch64)" >&2
        exit 2
        ;;
esac

log() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }

cleanup() {
    for d in dev/pts dev proc sys; do
        mountpoint -q "${MNT}/${d}" && (umount "${MNT}/${d}" 2>/dev/null || umount -l "${MNT}/${d}") || true
    done
    mountpoint -q "${MNT}" && (umount "${MNT}" 2>/dev/null || umount -l "${MNT}") || true
    if ! mountpoint -q "${MNT}" 2>/dev/null; then
        rmdir "${MNT}" 2>/dev/null || true
    fi
    if [[ -n "${TMP_IMG}" && -f "${TMP_IMG}" ]]; then
        rm -f "${TMP_IMG}" 2>/dev/null || true
    fi
}
trap cleanup EXIT

if [[ $EUID -ne 0 ]]; then
    echo "This script must run as root (it mounts a loopback image)." >&2
    exit 1
fi

for b in "${BIN_SRC}/compute" "${BIN_SRC}/computed" "${BIN_SRC}/compute-worker" "${BIN_SRC}/compute-agent"; do
    if [[ ! -x "$b" ]]; then
        echo "Missing binary: $b. Run 'make build' first." >&2
        exit 1
    fi
done

[[ -f "${KEYRING}" ]] || { echo "missing keyring ${KEYRING}" >&2; exit 1; }

log "Creating ${SIZE_MB}MB ext4 image at ${OUT_IMG} (${DEB_ARCH})"
mkdir -p "$(dirname "${OUT_IMG}")"
TMP_IMG="$(mktemp "$(dirname "${OUT_IMG}")/.$(basename "${OUT_IMG}").part.XXXXXX")"
truncate -s "${SIZE_MB}M" "${TMP_IMG}"
mkfs.ext4 -F -q -L compute-app "${TMP_IMG}"

log "Mounting image"
mount -o loop "${TMP_IMG}" "${MNT}"

log "Bootstrapping Ubuntu ${SUITE} (minbase, ${DEB_ARCH})"
debootstrap --variant=minbase --arch="${DEB_ARCH}" --keyring="${KEYRING}" "${SUITE}" "${MNT}" "${MIRROR}" >/tmp/debootstrap-appvm.log 2>&1
mount -t proc proc "${MNT}/proc"
mount -t sysfs sysfs "${MNT}/sys"
mount --bind /dev "${MNT}/dev"
mount --bind /dev/pts "${MNT}/dev/pts"

log "Configuring apt and installing runtime packages"
cat >"${MNT}/etc/apt/sources.list" <<EOF
deb ${MIRROR} ${SUITE} main universe
deb ${MIRROR} ${SUITE}-updates main universe
deb ${MIRROR} ${SUITE}-security main universe
EOF

chroot "${MNT}" /bin/bash -c 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq && apt-get install -y -qq --no-install-recommends openssh-server iproute2 procps curl ca-certificates jq less nano util-linux iputils-ping tzdata logrotate netbase && rm -rf /var/lib/apt/lists/*' >>/tmp/debootstrap-appvm.log 2>&1

log "Creating users and SSH configuration"
chroot "${MNT}" /bin/bash -c '
    (userdel -r ubuntu 2>/dev/null || true)
    if ! id compute >/dev/null 2>&1; then
        useradd -m -s /bin/bash -u 1000 compute
    fi
    usermod -p '!' root
    usermod -p '!' compute
    mkdir -p /root/.ssh /home/compute/.ssh /run/sshd /var/log/compute
    chmod 700 /root/.ssh /home/compute/.ssh
    chown -R compute:compute /home/compute
    sed -i "s/^#\?PermitRootLogin.*/PermitRootLogin yes/" /etc/ssh/sshd_config
    sed -i "s/^#\?PasswordAuthentication.*/PasswordAuthentication no/" /etc/ssh/sshd_config
    sed -i "s/^#\?UsePAM.*/UsePAM no/" /etc/ssh/sshd_config
    sed -i "s/^#\?PubkeyAuthentication.*/PubkeyAuthentication yes/" /etc/ssh/sshd_config
    grep -q "^UsePAM no" /etc/ssh/sshd_config || echo "UsePAM no" >> /etc/ssh/sshd_config
    grep -q "^KbdInteractiveAuthentication no" /etc/ssh/sshd_config || echo "KbdInteractiveAuthentication no" >> /etc/ssh/sshd_config
    ssh-keygen -A
'

log "Installing Compute binaries, config, and startup init"
install -d "${MNT}/opt/compute/bin" "${MNT}/usr/local/bin" "${MNT}/etc/compute"
install -m0755 "${BIN_SRC}/compute" "${MNT}/opt/compute/bin/compute"
install -m0755 "${BIN_SRC}/computed" "${MNT}/opt/compute/bin/computed"
install -m0755 "${BIN_SRC}/compute-worker" "${MNT}/opt/compute/bin/compute-worker"
install -m0755 "${BIN_SRC}/compute-agent" "${MNT}/usr/local/bin/compute-agent"
install -m0755 "${BIN_SRC}/compute-bench" "${MNT}/opt/compute/bin/compute-bench" 2>/dev/null || true

cat >"${MNT}/sbin/init" <<'INIT'
#!/bin/bash
# Compute app VM init: mounts pseudo filesystems, configures networking from
# compute.* (or legacy ip=) bootargs, starts sshd and computed (with embedded
# Web GUI), and execs compute-agent as PID 1.
export PATH=/opt/compute/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
mount -t proc proc /proc 2>/dev/null || true
mount -t sysfs sysfs /sys 2>/dev/null || true
mount -t devtmpfs devtmpfs /dev 2>/dev/null || true
mkdir -p /dev/pts /dev/shm /run /var/log/compute /var/lib/compute/data /var/lib/compute/images /var/lib/compute/vms
mount -t devpts devpts /dev/pts -o mode=620,ptmxmode=666,gid=5 2>/dev/null || true
mount -t tmpfs tmpfs /dev/shm -o mode=1777 2>/dev/null || true
mount -t tmpfs tmpfs /run 2>/dev/null || true
mount -t tmpfs tmpfs /tmp -o mode=1777 2>/dev/null || true
mkdir -p /run/sshd /run/lock

ip link set lo up 2>/dev/null || true
ip link set eth0 up 2>/dev/null || true

GUEST_HOST=""
GUEST_IP=""
GUEST_GW=""
GUEST_DNS=""
if [ -r /proc/cmdline ]; then
    for arg in $(cat /proc/cmdline); do
        case "$arg" in
            compute.hostname=*) GUEST_HOST="${arg#compute.hostname=}" ;;
            compute.ip=*)       GUEST_IP="${arg#compute.ip=}" ;;
            compute.gw=*)       GUEST_GW="${arg#compute.gw=}" ;;
            compute.dns=*)      GUEST_DNS="${arg#compute.dns=}" ;;
        esac
    done
fi

if [ -n "$GUEST_HOST" ]; then
    hostname "$GUEST_HOST" 2>/dev/null || true
    printf '127.0.0.1 localhost %s\n' "$GUEST_HOST" > /etc/hosts
fi

if [ -n "$GUEST_IP" ]; then
    case "$GUEST_IP" in */*) ;; *) GUEST_IP="${GUEST_IP}/24" ;; esac
    ip addr flush dev eth0 2>/dev/null || true
    ip addr add "$GUEST_IP" dev eth0 2>/dev/null || true
    [ -n "$GUEST_GW" ] && (ip route replace default via "$GUEST_GW" dev eth0 2>/dev/null || ip route add default via "$GUEST_GW" dev eth0 2>/dev/null || true)
else
    IP_SPEC=$(tr ' ' '\n' < /proc/cmdline | sed -n 's/^ip=//p' | head -n1)
    if [ -n "$IP_SPEC" ] && [ "$IP_SPEC" != "dhcp" ]; then
        CIP=$(echo "$IP_SPEC" | cut -d: -f1)
        GW=$(echo "$IP_SPEC" | cut -d: -f3)
        MASK=$(echo "$IP_SPEC" | cut -d: -f4)
        KHST=$(echo "$IP_SPEC" | cut -d: -f5)
        DEV=$(echo "$IP_SPEC" | cut -d: -f6)
        [ -z "$DEV" ] && DEV="eth0"
        PREFIX=24
        case "$MASK" in
            255.255.255.255) PREFIX=32 ;;
            255.255.255.0)   PREFIX=24 ;;
            255.255.0.0)     PREFIX=16 ;;
            255.0.0.0)       PREFIX=8 ;;
            [0-9]*)          PREFIX="$MASK" ;;
        esac
        ip addr flush dev "$DEV" 2>/dev/null || true
        ip addr add "${CIP}/${PREFIX}" dev "$DEV" 2>/dev/null || true
        [ -n "$GW" ] && (ip route replace default via "$GW" dev "$DEV" 2>/dev/null || ip route add default via "$GW" dev "$DEV" 2>/dev/null || true)
        if [ -n "$KHST" ]; then
            hostname "$KHST" 2>/dev/null || true
            printf '127.0.0.1 localhost %s\n' "$KHST" > /etc/hosts
        fi
    fi
fi

if [ -n "$GUEST_DNS" ]; then
    : > /etc/resolv.conf
    OLD_IFS="$IFS"; IFS=','
    for ns in $GUEST_DNS; do [ -n "$ns" ] && echo "nameserver $ns" >> /etc/resolv.conf; done
    IFS="$OLD_IFS"
else
    printf 'nameserver 1.1.1.1\nnameserver 8.8.8.8\n' > /etc/resolv.conf
fi

/usr/sbin/sshd 2>/dev/null || true

cd /opt/compute
COMPUTE_LISTEN_ADDR="${COMPUTE_LISTEN_ADDR:-0.0.0.0:18080}" \
COMPUTE_STATE_DIR="${COMPUTE_STATE_DIR:-/var/lib/compute}" \
./bin/computed >>/var/log/compute/computed.log 2>&1 &

# Exec compute-agent as PID 1 to serve vsock and reap orphaned children.
if [ -x /usr/local/bin/compute-agent ]; then
    exec /usr/local/bin/compute-agent -port 1024
fi
while true; do sleep 60; done
INIT
chmod +x "${MNT}/sbin/init"

cat >"${MNT}/etc/fstab" <<'FSTAB'
/dev/vda / ext4 defaults,noatime 0 1
proc /proc proc defaults 0 0
sysfs /sys sysfs defaults 0 0
devpts /dev/pts devpts gid=5,mode=620,ptmxmode=666 0 0
tmpfs /dev/shm tmpfs defaults 0 0
tmpfs /run tmpfs defaults 0 0
FSTAB

cat >"${MNT}/etc/motd" <<'MOTD'

  ____                            _        _    __     __  __  __
 / ___|___  _ __ ___  _ __  _   _| |_ ___ | |   \ \   / / |  \/  |
| |   / _ \| '_ ` _ \| '_ \| | | | __/ _ \| |    \ \ / /  | |\/| |
| |__| (_) | | | | | | |_) | |_| | ||  __/| |     \ V /   | |  | |
 \____\___/|_| |_| |_| .__/ \__,_|\__\___|_|      \_/    |_|  |_|
                     |_|
Compute application microVM — daemon :18080 · Web GUI :8080
MOTD

install -d "${MNT}/etc/profile.d"
cat >"${MNT}/etc/profile.d/compute.sh" <<'PROFILE'
export COMPUTE_DAEMON="${COMPUTE_DAEMON:-127.0.0.1:18080}"
export PATH="/opt/compute/bin:$PATH"
alias compute=/opt/compute/bin/compute
PROFILE

# Bake the host automation SSH public key when available.
PUBKEY=""
for candidate in "${REPO_ROOT}/data/images/ssh/id_ed25519.pub" /root/.ssh/id_ed25519.pub "${HOME}/.ssh/id_ed25519.pub"; do
    if [[ -f "$candidate" ]]; then PUBKEY="$(cat "$candidate")"; break; fi
done
if [[ -n "$PUBKEY" ]]; then
    echo "$PUBKEY" >"${MNT}/root/.ssh/authorized_keys"
    echo "$PUBKEY" >"${MNT}/home/compute/.ssh/authorized_keys"
    chmod 600 "${MNT}/root/.ssh/authorized_keys" "${MNT}/home/compute/.ssh/authorized_keys"
    chown -R 1000:1000 "${MNT}/home/compute"
fi

log "Cleaning up and unmounting"
rm -rf "${MNT}/var/cache/apt/archives/"*.deb 2>/dev/null || true
sync
for d in dev/pts dev proc sys; do
    mountpoint -q "${MNT}/${d}" && umount "${MNT}/${d}" || true
done
mountpoint -q "${MNT}" && umount "${MNT}"
chmod 0644 "${TMP_IMG}"
mv -f "${TMP_IMG}" "${OUT_IMG}"
TMP_IMG=""
cleanup
trap - EXIT

log "App VM image ready: ${OUT_IMG}"
