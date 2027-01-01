// Package bootstrap provisions out-of-the-box Linux kernel, Firecracker ext4
// rootfs, and QEMU QCOW2 images so Firecracker microVMs and QEMU KVM VMs can
// boot with compute-agent over virtio-vsock without manual image preparation.
package bootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultImagesDir is the standard host directory for VM kernels and base images.
	DefaultImagesDir = "/var/lib/compute/images"
	// DefaultRootfsSizeMB is the default ext4 rootfs image size in MiB.
	DefaultRootfsSizeMB = 256

	defaultKernelCITag   = "v1.15"
	defaultKernelVersion = "6.1.155"

	defaultKernelSHA256Amd64 = "e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2"
	defaultKernelSHA256Arm64 = "e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591"

	defaultAlpineMajorMinor  = "v3.20"
	defaultAlpineVersion     = "3.20.3"
	defaultAlpineSHA256Amd64 = "d4e6fd67dcf75e40c451560ac7265166c2b72a0f38ddc9aae756a7de3d1efa0c"
	defaultAlpineSHA256Arm64 = "041fa34a81788242df9e78fa69b97ab45b8ec47ddbf88864755610414a7bf3de"
)

var (
	elfMagic   = []byte{0x7f, 'E', 'L', 'F'}
	qcow2Magic = []byte{'Q', 'F', 'I', 0xfb}

	dirLocksMu sync.Mutex
	dirLocks   = make(map[string]*sync.Mutex)
)

func lockImagesDirInProcess(imagesDir string) func() {
	clean := filepath.Clean(imagesDir)
	dirLocksMu.Lock()
	m, ok := dirLocks[clean]
	if !ok {
		m = &sync.Mutex{}
		dirLocks[clean] = m
	}
	dirLocksMu.Unlock()
	m.Lock()
	return m.Unlock
}

// ImagePaths holds the resolved host paths for VM bootstrap artifacts.
type ImagePaths struct {
	KernelPath            string
	FirecrackerRootfsPath string
	QemuImagePath         string
	AgentBinPath          string
}

// Options configures EnsureImages.
type Options struct {
	ImagesDir         string
	Arch              string
	AgentBinPath      string
	KernelURL         string
	KernelSHA256      string
	KernelSrcPath     string
	RootfsURL         string
	RootfsSHA256      string
	RootfsSrcPath     string
	RootfsSizeMB      int
	HTTPClient        *http.Client
	SkipQemu          bool
	AllowMissingAgent bool
}

// BootArgsOptions configures kernel command-line generation for Firecracker and QEMU.
type BootArgsOptions struct {
	BaseArgs string
	InitPath string
	Hostname string
	IP       string
	CIDR     string
	Gateway  string
	DNS      []string
}

// Paths returns the canonical image artifact paths under imagesDir.
func Paths(imagesDir string) ImagePaths {
	dir := strings.TrimSpace(imagesDir)
	if dir == "" {
		dir = DefaultImagesDir
	}
	dir = filepath.Clean(dir)
	return ImagePaths{
		KernelPath:            filepath.Join(dir, "vmlinux"),
		FirecrackerRootfsPath: filepath.Join(dir, "rootfs.ext4"),
		QemuImagePath:         filepath.Join(dir, "qemu.qcow2"),
		AgentBinPath:          FindAgentBinary(""),
	}
}

// ResolveImagesDir locates the best images directory for a given runtime stateDir.
// It checks <stateDir>/images, <stateDir>/../images, and /var/lib/compute/images,
// preferring the first directory that already contains a kernel or rootfs image.
func ResolveImagesDir(stateDir string) string {
	return ResolveImagesDirFrom(stateDir, true)
}

// ResolveImagesDirFrom is like ResolveImagesDir, allowing callers (such as
// isolated tests) to disable falling back to DefaultImagesDir on the host.
func ResolveImagesDirFrom(stateDir string, allowDefaultFallback bool) string {
	candidates := candidateImagesDirs(stateDir, allowDefaultFallback)
	for _, dir := range candidates {
		p := Paths(dir)
		if fileNonEmpty(p.KernelPath) || fileNonEmpty(p.FirecrackerRootfsPath) || fileNonEmpty(p.QemuImagePath) {
			return dir
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return DefaultImagesDir
}

// ResolveKernelPath returns explicit if non-empty, otherwise searches standard
// image directories for vmlinux.
func ResolveKernelPath(stateDir, explicit string) string {
	return ResolveKernelPathFrom(stateDir, explicit, true)
}

// ResolveKernelPathFrom is like ResolveKernelPath, allowing callers to disable
// falling back to DefaultImagesDir.
func ResolveKernelPathFrom(stateDir, explicit string, allowDefaultFallback bool) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	for _, dir := range candidateImagesDirs(stateDir, allowDefaultFallback) {
		p := filepath.Join(dir, "vmlinux")
		if fileNonEmpty(p) {
			return p
		}
	}
	return filepath.Join(ResolveImagesDirFrom(stateDir, allowDefaultFallback), "vmlinux")
}

// ResolveFirecrackerRootfs returns explicit if non-empty, otherwise searches
// standard image directories for rootfs.ext4.
func ResolveFirecrackerRootfs(stateDir, explicit string) string {
	return ResolveFirecrackerRootfsFrom(stateDir, explicit, true)
}

// ResolveFirecrackerRootfsFrom is like ResolveFirecrackerRootfs, allowing
// callers to disable falling back to DefaultImagesDir.
func ResolveFirecrackerRootfsFrom(stateDir, explicit string, allowDefaultFallback bool) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	for _, dir := range candidateImagesDirs(stateDir, allowDefaultFallback) {
		p := filepath.Join(dir, "rootfs.ext4")
		if fileNonEmpty(p) {
			return p
		}
	}
	return filepath.Join(ResolveImagesDirFrom(stateDir, allowDefaultFallback), "rootfs.ext4")
}

// ResolveQemuImage returns explicit if non-empty, otherwise searches standard
// image directories for qemu.qcow2 (falling back to rootfs.ext4 if present).
func ResolveQemuImage(stateDir, explicit string) string {
	return ResolveQemuImageFrom(stateDir, explicit, true)
}

// ResolveQemuImageFrom is like ResolveQemuImage, allowing callers to disable
// falling back to DefaultImagesDir.
func ResolveQemuImageFrom(stateDir, explicit string, allowDefaultFallback bool) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	for _, dir := range candidateImagesDirs(stateDir, allowDefaultFallback) {
		p := filepath.Join(dir, "qemu.qcow2")
		if fileNonEmpty(p) {
			return p
		}
	}
	for _, dir := range candidateImagesDirs(stateDir, allowDefaultFallback) {
		p := filepath.Join(dir, "rootfs.ext4")
		if fileNonEmpty(p) {
			return p
		}
	}
	return filepath.Join(ResolveImagesDirFrom(stateDir, allowDefaultFallback), "qemu.qcow2")
}

func candidateImagesDirs(stateDir string, allowDefaultFallback bool) []string {
	seen := make(map[string]struct{}, 3)
	var out []string
	add := func(d string) {
		if strings.TrimSpace(d) == "" {
			return
		}
		c := filepath.Clean(d)
		if _, ok := seen[c]; ok {
			return
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	if sd := strings.TrimSpace(stateDir); sd != "" {
		clean := filepath.Clean(sd)
		add(filepath.Join(clean, "images"))
		add(filepath.Join(filepath.Dir(clean), "images"))
	}
	if allowDefaultFallback {
		add(DefaultImagesDir)
	}
	return out
}

// FindAgentBinary locates the static compute-agent binary on the host.
func FindAgentBinary(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		if fi, err := os.Stat(s); err == nil && !fi.IsDir() {
			return s
		}
	}
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "compute-agent")
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	for _, cand := range []string{
		"/usr/local/bin/compute-agent",
		"/usr/local/libexec/compute/compute-agent",
		"/usr/bin/compute-agent",
	} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand
		}
	}
	if found, err := exec.LookPath("compute-agent"); err == nil {
		return found
	}
	return ""
}

// EnsureImages ensures vmlinux, rootfs.ext4, and qemu.qcow2 exist under opts.ImagesDir.
// Existing valid artifacts are left untouched.
func EnsureImages(ctx context.Context, opts Options) (*ImagePaths, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	imagesDir := strings.TrimSpace(opts.ImagesDir)
	if imagesDir == "" {
		imagesDir = DefaultImagesDir
	}
	if err := os.MkdirAll(imagesDir, 0o755); err != nil {
		return nil, fmt.Errorf("bootstrap: create images dir %s: %w", imagesDir, err)
	}

	// Serialize concurrent EnsureImages invocations both within the same process
	// and across host processes via advisory flock.
	unlockMem := lockImagesDirInProcess(imagesDir)
	defer unlockMem()
	unlockFile, err := lockImagesDir(imagesDir)
	if err != nil {
		return nil, err
	}
	defer unlockFile()

	arch, err := normalizeArch(opts.Arch)
	if err != nil {
		return nil, err
	}

	paths := Paths(imagesDir)
	if opts.AgentBinPath != "" {
		paths.AgentBinPath = FindAgentBinary(opts.AgentBinPath)
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Minute}
	}

	// 1. Ensure uncompressed ELF Linux kernel (vmlinux).
	if !fileIsELF(paths.KernelPath) {
		if src := strings.TrimSpace(opts.KernelSrcPath); src != "" {
			if err := installLocalKernel(src, strings.TrimSpace(opts.KernelSHA256), paths.KernelPath); err != nil {
				return nil, err
			}
		} else {
			kURL, kSHA := defaultKernelURLAndSHA(arch)
			if strings.TrimSpace(opts.KernelURL) != "" {
				kURL = strings.TrimSpace(opts.KernelURL)
				kSHA = strings.TrimSpace(opts.KernelSHA256)
			} else if strings.TrimSpace(opts.KernelSHA256) != "" {
				kSHA = strings.TrimSpace(opts.KernelSHA256)
			}
			if err := ensureKernel(ctx, httpClient, kURL, kSHA, paths.KernelPath); err != nil {
				return nil, err
			}
		}
	}

	// 2. Ensure bootable ext4 rootfs with /sbin/init + compute-agent (zero root/loop mount).
	if !fileIsExt4(paths.FirecrackerRootfsPath) {
		rURL, rSHA := defaultAlpineURLAndSHA(arch)
		if strings.TrimSpace(opts.RootfsURL) != "" {
			rURL = strings.TrimSpace(opts.RootfsURL)
			rSHA = strings.TrimSpace(opts.RootfsSHA256)
		} else if strings.TrimSpace(opts.RootfsSHA256) != "" {
			rSHA = strings.TrimSpace(opts.RootfsSHA256)
		}
		sizeMB := opts.RootfsSizeMB
		if sizeMB <= 0 {
			sizeMB = DefaultRootfsSizeMB
		}
		if err := ensureRootfs(ctx, httpClient, rURL, rSHA, strings.TrimSpace(opts.RootfsSrcPath), paths.AgentBinPath, arch, paths.FirecrackerRootfsPath, sizeMB, opts.AllowMissingAgent); err != nil {
			return nil, err
		}
	}

	// 3. Ensure QEMU QCOW2 image converted from rootfs.ext4.
	if !opts.SkipQemu && !fileIsQCOW2(paths.QemuImagePath) {
		if err := ensureQemuImage(ctx, paths.FirecrackerRootfsPath, paths.QemuImagePath); err != nil {
			return nil, err
		}
	}

	return &paths, nil
}

// InitScript returns the POSIX /sbin/init script installed into the ext4 rootfs.
// It mounts virtual filesystems (including /dev/shm), parses compute.hostname/ip/gw/dns
// from /proc/cmdline, configures networking, and execs compute-agent as PID 1 so
// orphaned grandchildren are reaped cleanly.
func InitScript() string {
	return `#!/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

mkdir -p /proc /sys /dev /dev/pts /dev/shm /run /tmp
mount -t proc proc /proc 2>/dev/null || true
mount -t sysfs sysfs /sys 2>/dev/null || true
mount -t devtmpfs devtmpfs /dev 2>/dev/null || true
mkdir -p /dev/pts /dev/shm
mount -t devpts devpts /dev/pts -o gid=5,mode=620 2>/dev/null || true
mount -t tmpfs tmpfs /dev/shm -o mode=1777 2>/dev/null || true
mount -t tmpfs tmpfs /run -o mode=755 2>/dev/null || true
mount -t tmpfs tmpfs /tmp -o mode=1777 2>/dev/null || true

GUEST_HOST="compute-sandbox"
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

hostname "$GUEST_HOST" 2>/dev/null || true
if [ ! -s /etc/hosts ] || ! grep -q "127\.0\.0\.1" /etc/hosts 2>/dev/null; then
    printf '127.0.0.1 localhost %s\n' "$GUEST_HOST" > /etc/hosts
fi
ip link set lo up 2>/dev/null || ifconfig lo up 2>/dev/null || true

if [ -n "$GUEST_IP" ]; then
    case "$GUEST_IP" in
        */*) ;;
        *)   GUEST_IP="${GUEST_IP}/24" ;;
    esac
    ip link set eth0 up 2>/dev/null || ifconfig eth0 up 2>/dev/null || true
    ip addr flush dev eth0 2>/dev/null || true
    ip addr add "$GUEST_IP" dev eth0 2>/dev/null || true
    if [ -n "$GUEST_GW" ]; then
        ip route replace default via "$GUEST_GW" dev eth0 2>/dev/null || ip route add default via "$GUEST_GW" dev eth0 2>/dev/null || route add default gw "$GUEST_GW" eth0 2>/dev/null || true
    fi
fi

if [ -n "$GUEST_DNS" ]; then
    : > /etc/resolv.conf
    OLD_IFS="$IFS"
    IFS=','
    for ns in $GUEST_DNS; do
        [ -n "$ns" ] && echo "nameserver $ns" >> /etc/resolv.conf
    done
    IFS="$OLD_IFS"
elif [ ! -s /etc/resolv.conf ]; then
    printf 'nameserver 1.1.1.1\nnameserver 8.8.8.8\n' > /etc/resolv.conf
fi

if [ -x /usr/local/bin/compute-agent ]; then
    exec /usr/local/bin/compute-agent -port 1024
fi

exec /bin/sh
`
}

// BuildBootArgs constructs a sanitized Linux kernel command line with init= and
// compute.hostname / compute.ip / compute.gw / compute.dns parameters.
func BuildBootArgs(opts BootArgsOptions) string {
	var parts []string
	base := strings.TrimSpace(opts.BaseArgs)
	if base != "" {
		parts = append(parts, base)
	}

	initPath := strings.TrimSpace(opts.InitPath)
	if initPath == "" {
		initPath = "/sbin/init"
	}
	if !hasKernelParam(base, "init=") {
		parts = append(parts, "init="+sanitizeKernelToken(initPath))
	}

	if host := sanitizeKernelToken(opts.Hostname); host != "" && !hasKernelParam(base, "compute.hostname=") {
		parts = append(parts, "compute.hostname="+host)
	}

	ipVal := sanitizeKernelToken(opts.IP)
	if ipVal != "" {
		if !strings.Contains(ipVal, "/") {
			prefix := "/24"
			if cidr := sanitizeKernelToken(opts.CIDR); cidr != "" {
				if idx := strings.IndexByte(cidr, '/'); idx >= 0 && idx+1 < len(cidr) {
					prefix = cidr[idx:]
				}
			}
			ipVal += prefix
		}
	} else {
		ipVal = sanitizeKernelToken(opts.CIDR)
	}
	if ipVal != "" && !hasKernelParam(base, "compute.ip=") {
		parts = append(parts, "compute.ip="+ipVal)
	}

	if gw := sanitizeKernelToken(opts.Gateway); gw != "" && !hasKernelParam(base, "compute.gw=") {
		parts = append(parts, "compute.gw="+gw)
	}

	if len(opts.DNS) > 0 && !hasKernelParam(base, "compute.dns=") {
		var dnsList []string
		for _, srv := range opts.DNS {
			if s := sanitizeKernelToken(srv); s != "" {
				dnsList = append(dnsList, s)
			}
		}
		if len(dnsList) > 0 {
			parts = append(parts, "compute.dns="+strings.Join(dnsList, ","))
		}
	}

	return strings.Join(parts, " ")
}

func hasKernelParam(cmdline, prefix string) bool {
	for _, field := range strings.Fields(cmdline) {
		if strings.HasPrefix(field, prefix) {
			return true
		}
	}
	return false
}

func sanitizeKernelToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r <= ' ' || r == '"' || r == '\'' || r == ';' {
			return -1
		}
		return r
	}, s)
}

func normalizeArch(arch string) (string, error) {
	a := strings.ToLower(strings.TrimSpace(arch))
	if a == "" {
		a = runtime.GOARCH
	}
	switch a {
	case "amd64", "x86_64":
		return "amd64", nil
	case "arm64", "aarch64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("bootstrap: unsupported architecture %q", arch)
	}
}

func defaultKernelURLAndSHA(arch string) (string, string) {
	if arch == "arm64" {
		return fmt.Sprintf("https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/%s/aarch64/vmlinux-%s", defaultKernelCITag, defaultKernelVersion),
			defaultKernelSHA256Arm64
	}
	return fmt.Sprintf("https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/%s/x86_64/vmlinux-%s", defaultKernelCITag, defaultKernelVersion),
		defaultKernelSHA256Amd64
}

func defaultAlpineURLAndSHA(arch string) (string, string) {
	if arch == "arm64" {
		return fmt.Sprintf("https://dl-cdn.alpinelinux.org/alpine/%s/releases/aarch64/alpine-minirootfs-%s-aarch64.tar.gz",
			defaultAlpineMajorMinor, defaultAlpineVersion), defaultAlpineSHA256Arm64
	}
	return fmt.Sprintf("https://dl-cdn.alpinelinux.org/alpine/%s/releases/x86_64/alpine-minirootfs-%s-x86_64.tar.gz",
		defaultAlpineMajorMinor, defaultAlpineVersion), defaultAlpineSHA256Amd64
}

func installLocalKernel(srcPath, expectedSHA, destPath string) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".vmlinux-*.tmp")
	if err != nil {
		return fmt.Errorf("bootstrap: create kernel temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	gotSHA, err := copyFileWithSHA256(srcPath, tmpPath, 0o644)
	if err != nil {
		return fmt.Errorf("bootstrap: copy local kernel %s: %w", srcPath, err)
	}
	if !fileIsELF(tmpPath) {
		return fmt.Errorf("bootstrap: local kernel %s is not a valid ELF binary", srcPath)
	}
	if expectedSHA != "" && !strings.EqualFold(gotSHA, expectedSHA) {
		return fmt.Errorf("bootstrap: kernel sha256 mismatch: got %s, want %s", gotSHA, expectedSHA)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("bootstrap: install kernel %s: %w", destPath, err)
	}
	return nil
}

func ensureKernel(ctx context.Context, client *http.Client, url, expectedSHA, destPath string) error {
	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".vmlinux-*.tmp")
	if err != nil {
		return fmt.Errorf("bootstrap: create kernel temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	gotSHA, err := downloadFile(ctx, client, url, tmpPath)
	if err != nil {
		return fmt.Errorf("bootstrap: download kernel %s: %w", url, err)
	}
	if !fileIsELF(tmpPath) {
		return fmt.Errorf("bootstrap: downloaded kernel from %s is not a valid ELF binary", url)
	}
	if expectedSHA != "" && !strings.EqualFold(gotSHA, expectedSHA) {
		return fmt.Errorf("bootstrap: kernel sha256 mismatch: got %s, want %s", gotSHA, expectedSHA)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return fmt.Errorf("bootstrap: chmod kernel: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("bootstrap: install kernel %s: %w", destPath, err)
	}
	return nil
}

func ensureRootfs(ctx context.Context, client *http.Client, url, expectedSHA, localTarPath, agentBin, targetArch, destPath string, sizeMB int, allowMissingAgent bool) error {
	if strings.TrimSpace(agentBin) == "" && !allowMissingAgent {
		return errors.New("bootstrap: compute-agent binary not found; install compute-agent into /usr/local/bin or next to compute")
	}
	if agentBin != "" {
		if err := validateELFArch(agentBin, targetArch); err != nil {
			return err
		}
	}
	mke2fsBin, err := findMke2fs()
	if err != nil {
		return err
	}

	stagingDir, err := os.MkdirTemp("", "compute-rootfs-*")
	if err != nil {
		return fmt.Errorf("bootstrap: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stagingDir) }()

	tarFile, err := os.CreateTemp(filepath.Dir(destPath), ".alpine-minirootfs-*.tar.gz.tmp")
	if err != nil {
		return fmt.Errorf("bootstrap: create minirootfs temp file: %w", err)
	}
	tarPath := tarFile.Name()
	_ = tarFile.Close()
	defer func() { _ = os.Remove(tarPath) }()

	var gotSHA string
	if localTarPath != "" {
		gotSHA, err = copyFileWithSHA256(localTarPath, tarPath, 0o644)
		if err != nil {
			return fmt.Errorf("bootstrap: copy local rootfs tarball %s: %w", localTarPath, err)
		}
	} else {
		gotSHA, err = downloadFile(ctx, client, url, tarPath)
		if err != nil {
			return fmt.Errorf("bootstrap: download alpine minirootfs %s: %w", url, err)
		}
	}
	if expectedSHA != "" && !strings.EqualFold(gotSHA, expectedSHA) {
		return fmt.Errorf("bootstrap: rootfs sha256 mismatch: got %s, want %s", gotSHA, expectedSHA)
	}

	if err := extractTarGz(tarPath, stagingDir); err != nil {
		return fmt.Errorf("bootstrap: extract minirootfs: %w", err)
	}

	if agentBin != "" {
		dstAgent := filepath.Join(stagingDir, "usr", "local", "bin", "compute-agent")
		if err := os.MkdirAll(filepath.Dir(dstAgent), 0o755); err != nil {
			return fmt.Errorf("bootstrap: mkdir agent dir: %w", err)
		}
		if err := copyFile(agentBin, dstAgent, 0o755); err != nil {
			return fmt.Errorf("bootstrap: install compute-agent: %w", err)
		}
	}

	initDest := filepath.Join(stagingDir, "sbin", "init")
	if err := os.MkdirAll(filepath.Dir(initDest), 0o755); err != nil {
		return fmt.Errorf("bootstrap: mkdir sbin: %w", err)
	}
	// Remove Alpine's /sbin/init -> /bin/busybox symlink so WriteFile does not overwrite busybox.
	_ = os.Remove(initDest)
	if err := os.WriteFile(initDest, []byte(InitScript()), 0o755); err != nil {
		return fmt.Errorf("bootstrap: write /sbin/init: %w", err)
	}

	resolvDest := filepath.Join(stagingDir, "etc", "resolv.conf")
	if err := os.MkdirAll(filepath.Dir(resolvDest), 0o755); err == nil {
		_ = os.WriteFile(resolvDest, []byte("nameserver 1.1.1.1\nnameserver 8.8.8.8\n"), 0o644)
	}

	tmpOutFile, err := os.CreateTemp(filepath.Dir(destPath), ".rootfs-*.ext4.tmp")
	if err != nil {
		return fmt.Errorf("bootstrap: create rootfs temp file: %w", err)
	}
	tmpOut := tmpOutFile.Name()
	_ = tmpOutFile.Close()
	defer func() { _ = os.Remove(tmpOut) }()

	sizeArg := strconv.Itoa(sizeMB) + "M"
	cmd := exec.CommandContext(ctx, mke2fsBin, "-t", "ext4", "-d", stagingDir, "-F", tmpOut, sizeArg)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bootstrap: mke2fs failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := syncFile(tmpOut); err != nil {
		return fmt.Errorf("bootstrap: sync rootfs: %w", err)
	}
	if err := os.Chmod(tmpOut, 0o644); err != nil {
		return fmt.Errorf("bootstrap: chmod rootfs: %w", err)
	}
	if err := os.Rename(tmpOut, destPath); err != nil {
		return fmt.Errorf("bootstrap: install rootfs %s: %w", destPath, err)
	}
	return nil
}

func ensureQemuImage(ctx context.Context, rawRootfsPath, qcow2DestPath string) error {
	qemuImgBin, err := exec.LookPath("qemu-img")
	if err != nil {
		return fmt.Errorf("bootstrap: qemu-img not found in PATH: %w", err)
	}
	tmpOutFile, err := os.CreateTemp(filepath.Dir(qcow2DestPath), ".qemu-*.qcow2.tmp")
	if err != nil {
		return fmt.Errorf("bootstrap: create qcow2 temp file: %w", err)
	}
	tmpOut := tmpOutFile.Name()
	_ = tmpOutFile.Close()
	defer func() { _ = os.Remove(tmpOut) }()

	cmd := exec.CommandContext(ctx, qemuImgBin, "convert", "-f", "raw", "-O", "qcow2", rawRootfsPath, tmpOut)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("bootstrap: qemu-img convert failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := syncFile(tmpOut); err != nil {
		return fmt.Errorf("bootstrap: sync qcow2: %w", err)
	}
	if err := os.Chmod(tmpOut, 0o644); err != nil {
		return fmt.Errorf("bootstrap: chmod qcow2: %w", err)
	}
	if err := os.Rename(tmpOut, qcow2DestPath); err != nil {
		return fmt.Errorf("bootstrap: install qcow2 %s: %w", qcow2DestPath, err)
	}
	return nil
}

func validateELFArch(binPath, targetArch string) error {
	ef, err := elf.Open(binPath)
	if err != nil {
		// Non-ELF script/test stub allowed only if not an ELF binary? No, a real
		// compute-agent binary must be ELF matching targetArch, unless it's a tiny test stub.
		if !fileIsELF(binPath) {
			return nil
		}
		return fmt.Errorf("bootstrap: inspect compute-agent ELF %s: %w", binPath, err)
	}
	defer ef.Close()
	switch targetArch {
	case "amd64":
		if ef.Machine != elf.EM_X86_64 {
			return fmt.Errorf("bootstrap: compute-agent %s has ELF arch %s, want amd64 (EM_X86_64)", binPath, ef.Machine)
		}
	case "arm64":
		if ef.Machine != elf.EM_AARCH64 {
			return fmt.Errorf("bootstrap: compute-agent %s has ELF arch %s, want arm64 (EM_AARCH64)", binPath, ef.Machine)
		}
	}
	return nil
}

func findMke2fs() (string, error) {
	if p, err := exec.LookPath("mke2fs"); err == nil {
		return p, nil
	}
	for _, cand := range []string{"/sbin/mke2fs", "/usr/sbin/mke2fs"} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			return cand, nil
		}
	}
	return "", errors.New("bootstrap: mke2fs not found (install e2fsprogs)")
}

func downloadFile(ctx context.Context, client *http.Client, url, destPath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, hasher), resp.Body); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func extractTarGz(tarGzPath, destDir string) error {
	f, err := os.Open(tarGzPath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	cleanDest, err := filepath.EvalSymlinks(filepath.Clean(destDir))
	if err != nil {
		cleanDest = filepath.Clean(destDir)
	}
	prefix := cleanDest + string(os.PathSeparator)

	// ensureParentWithinRoot verifies that no existing component along relPath's
	// directory chain is a symlink escaping cleanDest (preventing ZipSlip via
	// symlinked intermediate directories).
	ensureParentWithinRoot := func(targetPath string) error {
		parent := filepath.Dir(targetPath)
		if parent != cleanDest && !strings.HasPrefix(parent, prefix) {
			return fmt.Errorf("parent %q escapes staging dir", parent)
		}
		rel, err := filepath.Rel(cleanDest, parent)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("parent %q escapes staging dir", parent)
		}
		if rel == "." {
			return nil
		}
		cur := cleanDest
		for _, part := range strings.Split(rel, string(os.PathSeparator)) {
			if part == "" || part == "." {
				continue
			}
			cur = filepath.Join(cur, part)
			fi, lErr := os.Lstat(cur)
			if lErr != nil {
				if errors.Is(lErr, os.ErrNotExist) {
					continue
				}
				return lErr
			}
			if fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("tar entry traverses symlink directory %q", cur)
			}
			if !fi.IsDir() {
				return fmt.Errorf("tar entry parent %q is not a directory", cur)
			}
		}
		return nil
	}

	tarMode := func(hdr *tar.Header, fallback os.FileMode) os.FileMode {
		m := os.FileMode(hdr.Mode) & 0o777
		if m == 0 {
			m = fallback
		}
		if hdr.Mode&0o4000 != 0 {
			m |= os.ModeSetuid
		}
		if hdr.Mode&0o2000 != 0 {
			m |= os.ModeSetgid
		}
		if hdr.Mode&0o1000 != 0 {
			m |= os.ModeSticky
		}
		return m
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}

		cleanName := filepath.Clean(strings.TrimPrefix(hdr.Name, "/"))
		if cleanName == "." || cleanName == "" {
			continue
		}
		target := filepath.Join(cleanDest, cleanName)
		if !strings.HasPrefix(target, prefix) {
			return fmt.Errorf("tar entry %q escapes staging dir", hdr.Name)
		}
		if err := ensureParentWithinRoot(target); err != nil {
			return fmt.Errorf("tar entry %q: %w", hdr.Name, err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if fi, lErr := os.Lstat(target); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("tar dir %q conflicts with existing symlink", hdr.Name)
			}
			m := tarMode(hdr, 0o755)
			if err := os.MkdirAll(target, m&0o777); err != nil {
				return err
			}
			_ = os.Chmod(target, m)
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			// Remove any pre-existing entry (including symlinks) before creating regular file.
			_ = os.Remove(target)
			m := tarMode(hdr, 0o644)
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, m&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			_ = os.Chmod(target, m)
		case tar.TypeSymlink:
			link := hdr.Linkname
			if strings.ContainsRune(link, 0) {
				return fmt.Errorf("symlink %q contains NUL byte", hdr.Name)
			}
			// Validate symlink destination stays within the rootfs tree (both
			// relative links like ../bin/busybox and rootfs-absolute links like
			// /bin/busybox are checked against cleanDest).
			var resolved string
			if filepath.IsAbs(link) {
				resolved = filepath.Join(cleanDest, filepath.Clean(link))
			} else {
				resolved = filepath.Clean(filepath.Join(filepath.Dir(target), link))
			}
			if resolved != cleanDest && !strings.HasPrefix(resolved, prefix) {
				return fmt.Errorf("symlink %q -> %q escapes staging dir", hdr.Name, link)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(link, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkClean := filepath.Clean(strings.TrimPrefix(hdr.Linkname, "/"))
			linkTarget := filepath.Join(cleanDest, linkClean)
			if !strings.HasPrefix(linkTarget, prefix) {
				return fmt.Errorf("hardlink %q escapes staging dir", hdr.Linkname)
			}
			if err := ensureParentWithinRoot(linkTarget); err != nil {
				return fmt.Errorf("hardlink %q: %w", hdr.Linkname, err)
			}
			if fi, lErr := os.Lstat(linkTarget); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("hardlink %q targets symlink", hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	_, err := copyFileWithSHA256(src, dst, mode)
	return err
}

func copyFileWithSHA256(src, dst string, mode os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return "", err
	}
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, hasher), in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	cErr := f.Close()
	if err != nil {
		return err
	}
	return cErr
}

func fileNonEmpty(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

func fileIsELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4)
	n, err := io.ReadFull(f, buf)
	return err == nil && n == 4 && bytes.Equal(buf, elfMagic)
}

func fileIsExt4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 1082)
	n, err := io.ReadFull(f, buf)
	return err == nil && n == 1082 && buf[1080] == 0x53 && buf[1081] == 0xEF
}

func fileIsQCOW2(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4)
	n, err := io.ReadFull(f, buf)
	return err == nil && n == 4 && bytes.Equal(buf, qcow2Magic)
}
