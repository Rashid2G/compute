#!/usr/bin/env bash
# build-base-image.sh — Build a bootable Firecracker base rootfs (Ubuntu 24.04)
# with SSH enabled and the Compute guest init.
#
# Usage: sudo ./scripts/build-base-image.sh [output.ext4] [size_mb]
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_IMG="${1:-${REPO_ROOT}/data/images/rootfs.ext4}"
SIZE_MB="${2:-2048}"
MNT="$(mktemp -d /tmp/compute-base-mnt-XXXXXX)"
TMP_IMG=""
ALLOW_MISSING_AGENT="${ALLOW_MISSING_AGENT:-0}"

case "$(uname -m)" in
    x86_64 | amd64) DEB_ARCH="amd64" ;;
    aarch64 | arm64) DEB_ARCH="arm64" ;;
    *)
        echo "unsupported architecture: $(uname -m) (expected x86_64 or aarch64)" >&2
        exit 2
        ;;
esac

SUITE="${UBUNTU_SUITE:-noble}"
MIRROR="${UBUNTU_MIRROR:-http://archive.ubuntu.com/ubuntu}"
KEYRING="/usr/share/keyrings/ubuntu-archive-keyring.gpg"

log() { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
cleanup() {
    for d in dev/pts dev proc sys; do mountpoint -q "${MNT}/${d}" && umount "${MNT}/${d}" 2>/dev/null || (mountpoint -q "${MNT}/${d}" && umount -l "${MNT}/${d}") || true; done
    mountpoint -q "${MNT}" && (umount "${MNT}" 2>/dev/null || umount -l "${MNT}") || true
    if ! mountpoint -q "${MNT}" 2>/dev/null; then
        rmdir "${MNT}" 2>/dev/null || true
    fi
    if [[ -n "${TMP_IMG}" && -f "${TMP_IMG}" ]]; then
        rm -f "${TMP_IMG}" 2>/dev/null || true
    fi
}
trap cleanup EXIT

[[ $EUID -eq 0 ]] || { echo "run as root" >&2; exit 1; }
command -v debootstrap >/dev/null || { echo "debootstrap not installed" >&2; exit 1; }
[[ -f "${KEYRING}" ]] || { echo "missing keyring ${KEYRING}" >&2; exit 1; }

resolve_agent_bin() {
    if [[ -n "${COMPUTE_AGENT_BIN:-}" && -f "${COMPUTE_AGENT_BIN}" ]]; then
        printf '%s\n' "${COMPUTE_AGENT_BIN}"
        return 0
    fi
    for cand in "${REPO_ROOT}/bin/compute-agent" /usr/local/bin/compute-agent /usr/local/libexec/compute/compute-agent /usr/bin/compute-agent; do
        if [[ -f "${cand}" ]]; then
            printf '%s\n' "${cand}"
            return 0
        fi
    done
    return 1
}

AGENT_BIN="$(resolve_agent_bin || true)"
if [[ -z "${AGENT_BIN}" ]] && command -v go >/dev/null 2>&1 && [[ -f "${REPO_ROOT}/cmd/compute-agent/main.go" ]]; then
    AGENT_BIN="${REPO_ROOT}/bin/compute-agent"
    mkdir -p "$(dirname "${AGENT_BIN}")"
    log "Building compute-agent (${DEB_ARCH})"
    (cd "${REPO_ROOT}" && CGO_ENABLED=0 GOOS=linux GOARCH="${DEB_ARCH}" go build -ldflags="-s -w" -o "${AGENT_BIN}" ./cmd/compute-agent)
fi
if [[ -z "${AGENT_BIN}" || ! -f "${AGENT_BIN}" ]] && [[ "${ALLOW_MISSING_AGENT}" != "1" ]]; then
    echo "compute-agent binary not found; build it or set ALLOW_MISSING_AGENT=1" >&2
    exit 1
fi

log "Creating ${SIZE_MB}MB image ${OUT_IMG} (${DEB_ARCH})"
mkdir -p "$(dirname "${OUT_IMG}")"
TMP_IMG="$(mktemp "$(dirname "${OUT_IMG}")/.$(basename "${OUT_IMG}").part.XXXXXX")"
truncate -s "${SIZE_MB}M" "${TMP_IMG}"
mkfs.ext4 -F -q -L compute-rootfs "${TMP_IMG}"
mount -o loop "${TMP_IMG}" "${MNT}"

log "Bootstrapping ubuntu ${SUITE} (${DEB_ARCH})"
debootstrap --variant=minbase --arch="${DEB_ARCH}" --keyring="${KEYRING}" "${SUITE}" "${MNT}" "${MIRROR}" >/tmp/debootstrap-base.log 2>&1
mount -t proc proc "${MNT}/proc"
mount -t sysfs sysfs "${MNT}/sys"
mount --bind /dev "${MNT}/dev"
mount --bind /dev/pts "${MNT}/dev/pts"

log "Installing guest packages"
cat >"${MNT}/etc/apt/sources.list" <<EOF
deb ${MIRROR} ${SUITE} main universe
deb ${MIRROR} ${SUITE}-updates main universe
deb ${MIRROR} ${SUITE}-security main universe
EOF
chroot "${MNT}" /bin/bash -c 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq && apt-get install -y -qq --no-install-recommends iputils-ping bind9-dnsutils netcat-openbsd traceroute iproute2 net-tools curl wget less nano vim-tiny htop lsof psmisc file unzip zip tar gzip xz-utils rsync openssh-server openssh-client jq git ca-certificates sudo procps util-linux bash coreutils findutils grep sed gawk hostname locales libcap2-bin tzdata netbase python3 nodejs npm && rm -rf /var/lib/apt/lists/*' >>/tmp/debootstrap-base.log 2>&1

log "Configuring users, ping permissions, and SSH"
chroot "${MNT}" /bin/bash -c '
    chmod u+s /bin/ping /usr/bin/ping 2>/dev/null || true
    setcap cap_net_raw+ep /bin/ping 2>/dev/null || setcap cap_net_raw+ep /usr/bin/ping 2>/dev/null || true
    mkdir -p /etc/sysctl.d
    echo "net.ipv4.ping_group_range = 0 2147483647" > /etc/sysctl.d/99-compute.conf
    if [ -f /etc/sysctl.conf ]; then
        grep -q "^net.ipv4.ping_group_range" /etc/sysctl.conf || echo "net.ipv4.ping_group_range = 0 2147483647" >> /etc/sysctl.conf
    fi
    if ! id compute >/dev/null 2>&1; then useradd -m -s /bin/bash -u 1000 compute; fi
    usermod -aG sudo compute
    mkdir -p /etc/sudoers.d
    echo "compute ALL=(ALL) NOPASSWD: ALL" > /etc/sudoers.d/compute
    chmod 0440 /etc/sudoers.d/compute
    usermod -p '!' root
    usermod -p '!' compute
    mkdir -p /root/.ssh /home/compute/.ssh /run/sshd
    chmod 700 /root/.ssh /home/compute/.ssh
    chmod 1777 /tmp /var/tmp
    chmod 1777 /run/lock /dev/shm 2>/dev/null || true
    chown -R compute:compute /home/compute
    sed -i "s/^#\?PermitRootLogin.*/PermitRootLogin yes/" /etc/ssh/sshd_config
    sed -i "s/^#\?PasswordAuthentication.*/PasswordAuthentication no/" /etc/ssh/sshd_config
    sed -i "s/^#\?PubkeyAuthentication.*/PubkeyAuthentication yes/" /etc/ssh/sshd_config
    sed -i "s/^#\?UsePAM.*/UsePAM no/" /etc/ssh/sshd_config
    grep -q "^UsePAM no" /etc/ssh/sshd_config || echo "UsePAM no" >> /etc/ssh/sshd_config
    grep -q "^KbdInteractiveAuthentication no" /etc/ssh/sshd_config || echo "KbdInteractiveAuthentication no" >> /etc/ssh/sshd_config
    ssh-keygen -A
'

if [[ -n "${AGENT_BIN}" && -f "${AGENT_BIN}" ]]; then
    install -d "${MNT}/usr/local/bin"
    install -m 0755 "${AGENT_BIN}" "${MNT}/usr/local/bin/compute-agent"
fi

cat >"${MNT}/sbin/init" <<'INIT'
#!/bin/bash
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
mount -t proc proc /proc 2>/dev/null || true
mount -t sysfs sysfs /sys 2>/dev/null || true
mount -t devtmpfs devtmpfs /dev 2>/dev/null || true
mkdir -p /dev/pts /dev/shm /run /run/sshd /run/lock
mount -t devpts devpts /dev/pts -o mode=620,ptmxmode=666,gid=5 2>/dev/null || true
mount -t tmpfs tmpfs /dev/shm -o mode=1777 2>/dev/null || true
mount -t tmpfs tmpfs /run 2>/dev/null || true
mkdir -p /run/sshd /run/lock
chmod 1777 /dev/shm /run/lock 2>/dev/null || true
sysctl -w net.ipv4.ping_group_range="0 2147483647" >/dev/null 2>&1 || echo "0 2147483647" > /proc/sys/net/ipv4/ping_group_range 2>/dev/null || true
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
        CIP=$(echo "$IP_SPEC" | cut -d: -f1); GW=$(echo "$IP_SPEC" | cut -d: -f3)
        MASK=$(echo "$IP_SPEC" | cut -d: -f4); KHST=$(echo "$IP_SPEC" | cut -d: -f5)
        DEV=$(echo "$IP_SPEC" | cut -d: -f6); [ -z "$DEV" ] && DEV="eth0"
        PREFIX=24
        case "$MASK" in 255.255.255.0) PREFIX=24;; 255.255.0.0) PREFIX=16;; 255.0.0.0) PREFIX=8;; [0-9]*) PREFIX="$MASK";; esac
        ip addr flush dev "$DEV" 2>/dev/null || true
        ip addr add "${CIP}/${PREFIX}" dev "$DEV" 2>/dev/null || true
        [ -n "$GW" ] && (ip route replace default via "$GW" dev "$DEV" 2>/dev/null || ip route add default via "$GW" dev "$DEV" 2>/dev/null || true)
        [ -n "$KHST" ] && hostname "$KHST" 2>/dev/null || true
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
if [ -x /usr/local/bin/compute-agent ]; then
    exec /usr/local/bin/compute-agent -port 1024
fi
while true; do /sbin/getty -L 115200 ttyS0 vt100 || sleep 1; done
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

PUBKEY=""
for candidate in "${REPO_ROOT}/data/images/ssh/id_ed25519.pub" /root/.ssh/id_ed25519.pub; do
    [[ -f "$candidate" ]] && { PUBKEY="$(cat "$candidate")"; break; }
done
if [[ -n "$PUBKEY" ]]; then
    echo "$PUBKEY" >"${MNT}/root/.ssh/authorized_keys"
    echo "$PUBKEY" >"${MNT}/home/compute/.ssh/authorized_keys"
    chmod 600 "${MNT}/root/.ssh/authorized_keys" "${MNT}/home/compute/.ssh/authorized_keys"
    chown -R 1000:1000 "${MNT}/home/compute"
fi

sync
for d in dev/pts dev proc sys; do mountpoint -q "${MNT}/${d}" && umount "${MNT}/${d}" || true; done
mountpoint -q "${MNT}" && umount "${MNT}"
chmod 0644 "${TMP_IMG}"
mv -f "${TMP_IMG}" "${OUT_IMG}"
TMP_IMG=""
if [[ "$(basename "${OUT_IMG}")" == "rootfs.ext4" ]]; then
    ln -sf rootfs.ext4 "$(dirname "${OUT_IMG}")/ubuntu-24.04.ext4"
fi
cleanup
trap - EXIT
log "Base image ready: ${OUT_IMG}"
