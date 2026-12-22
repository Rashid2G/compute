package image

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Bootstrap modes accepted by COMPUTE_IMAGES_MODE.
const (
	// ModeAuto installs missing base images automatically: if
	// COMPUTE_IMAGE_MANIFEST_URL is set it downloads the verified manifest,
	// otherwise it installs the pinned Firecracker CI kernel and builds the
	// Ubuntu 24.04 rootfs via chroot. Existing valid artifacts are reused.
	ModeAuto = "auto"
	// ModeDownload fetches the versioned manifest and verifies every artifact.
	ModeDownload = "download"
	// ModePrebuilt validates images that are already present (for example from
	// a local build or a manually copied release bundle).
	ModePrebuilt = "prebuilt"
	// ModeBuild is ModePrebuilt with messages that point at the build scripts.
	ModeBuild = "build"
	// ModeNone skips image validation. Readiness will report the missing files.
	ModeNone = "none"
)

const (
	stateFileName    = ".installed.json"
	manifestMaxBytes = 1 << 20

	defaultKernelVersion     = "6.1.155"
	defaultKernelURLAMD64    = "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/x86_64/vmlinux-" + defaultKernelVersion
	defaultKernelSHA256AMD64 = "e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2"
	defaultKernelURLARM64    = "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15/aarch64/vmlinux-" + defaultKernelVersion
	defaultKernelSHA256ARM64 = "e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591"

	defaultCloudImgName     = "ubuntu-24.04-cloudimg.img"
	defaultCloudImgURLAMD64 = "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"
	defaultCloudImgURLARM64 = "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-arm64.img"

	defaultRootfsSizeMB = 2048
)

// StepUpdate reports progress for one bootstrap step.
type StepUpdate struct {
	Step   string
	Status string // "running", "done", "failed", "skipped"
	Detail string
	Err    error
}

// Manifest is the versioned image bundle descriptor published alongside the
// kernel and rootfs release assets.
type Manifest struct {
	SchemaVersion int              `json:"schema_version"`
	Version       string           `json:"version"`
	Arch          string           `json:"arch"`
	Kernel        ManifestArtifact `json:"kernel"`
	Rootfs        ManifestArtifact `json:"rootfs"`
}

// ManifestArtifact describes one downloadable file and its checksum.
type ManifestArtifact struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// BootstrapOptions controls image installation. Zero values are replaced with
// the daemon defaults.
type BootstrapOptions struct {
	Mode            string
	ManifestURL     string
	ImagesDir       string
	KernelName      string
	RootfsName      string
	SSHKeyPath      string
	KernelSrc       string
	KernelURL       string
	KernelSHA256    string
	RootfsSizeMB    int
	IncludeCloudImg bool
	CloudImgName    string
	CloudImgSrc     string
	CloudImgURL     string
	CloudImgSHA256  string
	BuildRootfs     func(ctx context.Context, opts BootstrapOptions, dstPath string) error
	HTTPClient      *http.Client
	Logf            func(format string, args ...any)
	OnStep          func(StepUpdate)
	CurrentArch     string
	SkipSSHKeyGen   bool
	AllowPlainHTTP  bool
}

func (o BootstrapOptions) emitStep(step, status, detail string, err error) {
	if o.OnStep != nil {
		o.OnStep(StepUpdate{Step: step, Status: status, Detail: detail, Err: err})
	}
}

// ArtifactState records one verified file for idempotency and diagnostics.
type ArtifactState struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256,omitempty"`
	Size   int64  `json:"size"`
}

// State is written to <images>/.installed.json after a successful bootstrap.
type State struct {
	SchemaVersion int           `json:"schema_version"`
	Mode          string        `json:"mode"`
	Version       string        `json:"version,omitempty"`
	Arch          string        `json:"arch"`
	Kernel        ArtifactState `json:"kernel"`
	Rootfs        ArtifactState `json:"rootfs"`
	SSHKey        string        `json:"ssh_key"`
	InstalledAt   time.Time     `json:"installed_at"`
}

// Result reports what Bootstrap did.
type Result struct {
	State        State
	Downloaded   []string
	GeneratedKey bool
	KeyPath      string
}

func (o *BootstrapOptions) normalize() {
	o.Mode = strings.ToLower(strings.TrimSpace(o.Mode))
	if o.Mode == "" {
		if strings.TrimSpace(o.ManifestURL) != "" {
			o.Mode = ModeDownload
		} else {
			o.Mode = ModeAuto
		}
	}
	if o.ImagesDir == "" {
		o.ImagesDir = "/var/lib/compute/images"
	}
	if o.KernelName == "" {
		o.KernelName = "vmlinux"
	}
	if o.RootfsName == "" {
		o.RootfsName = "ubuntu-24.04.ext4"
	}
	if o.CloudImgName == "" {
		o.CloudImgName = defaultCloudImgName
	}
	if o.SSHKeyPath == "" {
		o.SSHKeyPath = filepath.Join(o.ImagesDir, "ssh", "id_ed25519")
	}
	if o.RootfsSizeMB <= 0 {
		o.RootfsSizeMB = defaultRootfsSizeMB
	}
	if o.BuildRootfs == nil {
		o.BuildRootfs = buildRootfsChroot
	}
	if o.CurrentArch == "" {
		o.CurrentArch = runtime.GOARCH
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Timeout: 0}
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
}

// Bootstrap makes the base images and internal SSH key ready. It is
// idempotent: verified files are reused, missing paths are recreated, and
// downloads are written to a temporary file and atomically renamed only after
// the checksum matches.
func Bootstrap(ctx context.Context, opts BootstrapOptions) (*Result, error) {
	opts.normalize()
	switch opts.Mode {
	case ModeAuto, ModeDownload, ModePrebuilt, ModeBuild, ModeNone:
	default:
		return nil, fmt.Errorf("invalid COMPUTE_IMAGES_MODE=%q: expected auto, download, prebuilt, build, or none", opts.Mode)
	}

	if err := os.MkdirAll(opts.ImagesDir, 0755); err != nil {
		return nil, fmt.Errorf("create images dir %s: %w", opts.ImagesDir, err)
	}

	result := &Result{}
	kernelPath := filepath.Join(opts.ImagesDir, opts.KernelName)
	rootfsPath := filepath.Join(opts.ImagesDir, opts.RootfsName)

	useManifest := opts.Mode == ModeDownload || (opts.Mode == ModeAuto && strings.TrimSpace(opts.ManifestURL) != "")

	var manifest *Manifest
	var err error
	if useManifest {
		manifest, err = fetchManifest(ctx, opts)
		if err != nil {
			return nil, err
		}
		if err := verifyManifest(manifest, opts.CurrentArch); err != nil {
			return nil, err
		}
		opts.Logf("[images] manifest %s (%s): kernel=%s rootfs=%s", manifest.Version, manifest.Arch, opts.KernelName, opts.RootfsName)
	}

	sshKeyEnsured := false
	if opts.Mode == ModeAuto && !opts.SkipSSHKeyGen {
		opts.emitStep("ssh_key", "running", "ensuring internal SSH key", nil)
		generated, err := ensureSSHKey(opts.SSHKeyPath)
		if err != nil {
			opts.emitStep("ssh_key", "failed", err.Error(), err)
			return nil, err
		}
		result.GeneratedKey = generated
		sshKeyEnsured = true
		if generated {
			opts.emitStep("ssh_key", "done", "generated "+opts.SSHKeyPath, nil)
		} else {
			opts.emitStep("ssh_key", "done", "already present: "+opts.SSHKeyPath, nil)
		}
	}

	switch {
	case useManifest:
		manifestOpts := opts
		manifestOpts.Mode = ModeDownload
		opts.emitStep("kernel", "running", "ensuring kernel "+opts.KernelName, nil)
		kernelState, downloaded, err := ensureArtifact(ctx, manifestOpts, manifestArtifact(manifest, true), kernelPath, "kernel")
		if err != nil {
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, err
		}
		if downloaded {
			result.Downloaded = append(result.Downloaded, kernelPath)
		}
		if err := validateKernel(kernelPath); err != nil {
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, fmt.Errorf("kernel validation failed: %w", err)
		}
		opts.emitStep("kernel", "done", kernelPath, nil)

		opts.emitStep("rootfs", "running", "ensuring rootfs "+opts.RootfsName, nil)
		rootfsState, downloaded, err := ensureArtifact(ctx, manifestOpts, manifestArtifact(manifest, false), rootfsPath, "rootfs")
		if err != nil {
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, err
		}
		if downloaded {
			result.Downloaded = append(result.Downloaded, rootfsPath)
		}
		result.State.Kernel = kernelState
		result.State.Rootfs = rootfsState
		if err := validateRootfs(rootfsPath); err != nil {
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, fmt.Errorf("rootfs validation failed: %w", err)
		}
		ensureRootfsAliasSymlink(opts.ImagesDir, rootfsPath)
		opts.emitStep("rootfs", "done", rootfsPath, nil)
	case opts.Mode == ModeAuto:
		opts.emitStep("kernel", "running", "ensuring Firecracker kernel "+opts.KernelName, nil)
		kernelState, downloaded, err := ensureAutoKernel(ctx, opts, kernelPath)
		if err != nil {
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, err
		}
		if downloaded {
			result.Downloaded = append(result.Downloaded, kernelPath)
		}
		if err := validateKernel(kernelPath); err != nil {
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, fmt.Errorf("kernel validation failed: %w", err)
		}
		opts.emitStep("kernel", "done", kernelPath, nil)

		opts.emitStep("rootfs", "running", "ensuring Ubuntu 24.04 rootfs "+opts.RootfsName, nil)
		rootfsState, built, err := ensureAutoRootfs(ctx, opts, rootfsPath)
		if err != nil {
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, err
		}
		if built {
			result.Downloaded = append(result.Downloaded, rootfsPath)
		}
		result.State.Kernel = kernelState
		result.State.Rootfs = rootfsState
		if err := validateRootfs(rootfsPath); err != nil {
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, fmt.Errorf("rootfs validation failed: %w", err)
		}
		ensureRootfsAliasSymlink(opts.ImagesDir, rootfsPath)
		opts.emitStep("rootfs", "done", rootfsPath, nil)
	case opts.Mode != ModeNone:
		opts.emitStep("kernel", "running", "validating kernel "+opts.KernelName, nil)
		kernelState, downloaded, err := ensureArtifact(ctx, opts, nil, kernelPath, "kernel")
		if err != nil {
			err = annotateModeError(opts.Mode, err)
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, err
		}
		if downloaded {
			result.Downloaded = append(result.Downloaded, kernelPath)
		}
		if err := validateKernel(kernelPath); err != nil {
			opts.emitStep("kernel", "failed", err.Error(), err)
			return nil, fmt.Errorf("kernel validation failed: %w", err)
		}
		opts.emitStep("kernel", "done", kernelPath, nil)

		opts.emitStep("rootfs", "running", "validating rootfs "+opts.RootfsName, nil)
		rootfsState, downloaded, err := ensureArtifact(ctx, opts, nil, rootfsPath, "rootfs")
		if err != nil {
			err = annotateModeError(opts.Mode, err)
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, err
		}
		if downloaded {
			result.Downloaded = append(result.Downloaded, rootfsPath)
		}
		result.State.Kernel = kernelState
		result.State.Rootfs = rootfsState

		if err := validateRootfs(rootfsPath); err != nil {
			opts.emitStep("rootfs", "failed", err.Error(), err)
			return nil, fmt.Errorf("rootfs validation failed: %w", err)
		}
		opts.emitStep("rootfs", "done", rootfsPath, nil)
	default:
		opts.emitStep("kernel", "skipped", "COMPUTE_IMAGES_MODE=none", nil)
		opts.emitStep("rootfs", "skipped", "COMPUTE_IMAGES_MODE=none", nil)
	}

	if !opts.SkipSSHKeyGen && !sshKeyEnsured {
		opts.emitStep("ssh_key", "running", "ensuring internal SSH key", nil)
		generated, err := ensureSSHKey(opts.SSHKeyPath)
		if err != nil {
			opts.emitStep("ssh_key", "failed", err.Error(), err)
			return nil, err
		}
		result.GeneratedKey = generated
		if generated {
			opts.emitStep("ssh_key", "done", "generated "+opts.SSHKeyPath, nil)
		} else {
			opts.emitStep("ssh_key", "done", "already present: "+opts.SSHKeyPath, nil)
		}
	} else if opts.SkipSSHKeyGen {
		opts.emitStep("ssh_key", "skipped", "skipped by configuration", nil)
	}
	result.KeyPath = opts.SSHKeyPath

	if opts.IncludeCloudImg && (opts.Mode == ModeAuto || opts.Mode == ModeDownload) {
		cloudPath := filepath.Join(opts.ImagesDir, opts.CloudImgName)
		opts.emitStep("cloudimg", "running", "ensuring QEMU cloud image "+opts.CloudImgName, nil)
		installed, err := ensureCloudImage(ctx, opts, cloudPath)
		if err != nil {
			// Cloud image is optional for Firecracker microVMs; log warning and continue.
			opts.Logf("[images] warning: optional QEMU cloud image install failed: %v", err)
			opts.emitStep("cloudimg", "failed", err.Error(), err)
		} else {
			if installed {
				result.Downloaded = append(result.Downloaded, cloudPath)
			}
			opts.emitStep("cloudimg", "done", cloudPath, nil)
		}
	} else {
		opts.emitStep("cloudimg", "skipped", "optional QEMU cloud image not requested", nil)
	}

	result.State.SchemaVersion = 1
	result.State.Mode = opts.Mode
	result.State.Arch = opts.CurrentArch
	result.State.SSHKey = opts.SSHKeyPath
	result.State.InstalledAt = time.Now().UTC()
	if manifest != nil {
		result.State.Version = manifest.Version
	}
	if err := writeState(opts.ImagesDir, result.State); err != nil {
		return nil, err
	}
	opts.Logf("[images] bootstrap complete (mode=%s, key=%s)", opts.Mode, opts.SSHKeyPath)
	return result, nil
}

func manifestArtifact(m *Manifest, kernel bool) *ManifestArtifact {
	if m == nil {
		return nil
	}
	if kernel {
		return &m.Kernel
	}
	return &m.Rootfs
}

func annotateModeError(mode string, err error) error {
	if mode == ModeBuild {
		return fmt.Errorf("%w (COMPUTE_IMAGES_MODE=build expects images installed by 'make build-images' or scripts/build-kernel.sh + scripts/build-rootfs.sh under COMPUTE_HOST_DATA_DIR/images, or set COMPUTE_IMAGES_MODE=auto/download)", err)
	}
	if mode == ModePrebuilt {
		return fmt.Errorf("%w (COMPUTE_IMAGES_MODE=prebuilt expects the kernel/rootfs under COMPUTE_HOST_DATA_DIR/images)", err)
	}
	return err
}

func ensureAutoKernel(ctx context.Context, opts BootstrapOptions, path string) (ArtifactState, bool, error) {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if err := validateKernel(path); err != nil {
			return ArtifactState{}, false, fmt.Errorf("existing kernel at %s is invalid: %w (remove it to re-download)", path, err)
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return ArtifactState{}, false, fmt.Errorf("checksum %s: %w", path, err)
		}
		opts.Logf("[images] kernel already present: %s", path)
		return ArtifactState{File: filepath.Base(path), SHA256: sum, Size: info.Size()}, false, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ArtifactState{}, false, fmt.Errorf("stat %s: %w", path, err)
	}

	if src := strings.TrimSpace(opts.KernelSrc); src != "" {
		opts.Logf("[images] installing kernel from %s -> %s", src, path)
		if err := installLocalKernel(src, path, opts.KernelSHA256); err != nil {
			return ArtifactState{}, false, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return ArtifactState{}, false, err
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return ArtifactState{}, false, err
		}
		return ArtifactState{File: filepath.Base(path), SHA256: sum, Size: info.Size()}, true, nil
	}

	var artifact ManifestArtifact
	if customURL := strings.TrimSpace(opts.KernelURL); customURL != "" {
		if err := validateArtifactURL(customURL, "COMPUTE_KERNEL_URL", opts.AllowPlainHTTP); err != nil {
			return ArtifactState{}, false, err
		}
		if strings.TrimSpace(opts.KernelSHA256) == "" {
			return ArtifactState{}, false, errors.New("COMPUTE_KERNEL_URL requires COMPUTE_KERNEL_SHA256 so the download can be verified")
		}
		if err := validateChecksum(opts.KernelSHA256); err != nil {
			return ArtifactState{}, false, fmt.Errorf("COMPUTE_KERNEL_SHA256: %w", err)
		}
		artifact = ManifestArtifact{URL: customURL, SHA256: strings.ToLower(strings.TrimSpace(opts.KernelSHA256))}
		opts.Logf("[images] downloading custom kernel -> %s", path)
	} else {
		var err error
		artifact, err = defaultKernelArtifact(opts.CurrentArch)
		if err != nil {
			return ArtifactState{}, false, err
		}
		opts.Logf("[images] downloading Firecracker CI kernel %s (%s) -> %s", defaultKernelVersion, opts.CurrentArch, path)
	}

	if err := downloadVerified(ctx, opts.HTTPClient, &artifact, path); err != nil {
		return ArtifactState{}, false, err
	}
	if err := validateKernel(path); err != nil {
		_ = os.Remove(path)
		return ArtifactState{}, false, fmt.Errorf("downloaded kernel validation failed: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return ArtifactState{}, false, err
	}
	return ArtifactState{File: filepath.Base(path), SHA256: artifact.SHA256, Size: info.Size()}, true, nil
}

func defaultKernelArtifact(arch string) (ManifestArtifact, error) {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "amd64", "x86_64", "x64":
		return ManifestArtifact{URL: defaultKernelURLAMD64, SHA256: defaultKernelSHA256AMD64}, nil
	case "arm64", "aarch64":
		return ManifestArtifact{URL: defaultKernelURLARM64, SHA256: defaultKernelSHA256ARM64}, nil
	default:
		return ManifestArtifact{}, fmt.Errorf("unsupported host architecture %q for automatic kernel download (expected amd64 or arm64)", arch)
	}
}

func installLocalKernel(src, dst, expectedSHA256 string) error {
	if expectedSHA256 != "" {
		if err := validateChecksum(expectedSHA256); err != nil {
			return fmt.Errorf("COMPUTE_KERNEL_SHA256: %w", err)
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open COMPUTE_KERNEL_SRC %s: %w", src, err)
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(out, hasher), in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("copy %s: %w", src, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, closeErr)
	}
	if expectedSHA256 != "" {
		got := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(got, expectedSHA256) {
			_ = os.Remove(tmp)
			return fmt.Errorf("kernel checksum mismatch for %s: got %s, expected %s", src, got, expectedSHA256)
		}
	}
	if err := validateKernel(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("COMPUTE_KERNEL_SRC %s is not an ELF kernel: %w", src, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install %s: %w", dst, err)
	}
	return nil
}

func ensureAutoRootfs(ctx context.Context, opts BootstrapOptions, path string) (ArtifactState, bool, error) {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if err := validateRootfs(path); err != nil {
			return ArtifactState{}, false, fmt.Errorf("existing rootfs at %s is invalid: %w (remove it to rebuild)", path, err)
		}
		opts.Logf("[images] rootfs already present: %s", path)
		return ArtifactState{File: filepath.Base(path), Size: info.Size()}, false, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ArtifactState{}, false, fmt.Errorf("stat %s: %w", path, err)
	}

	opts.Logf("[images] building Ubuntu 24.04 rootfs (%d MB sparse) -> %s", opts.RootfsSizeMB, path)
	if err := opts.BuildRootfs(ctx, opts, path); err != nil {
		return ArtifactState{}, false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return ArtifactState{}, false, fmt.Errorf("stat built rootfs %s: %w", path, err)
	}
	return ArtifactState{File: filepath.Base(path), Size: info.Size()}, true, nil
}

func ensureRootfsAliasSymlink(imagesDir, rootfsPath string) {
	if filepath.Base(rootfsPath) != "ubuntu-24.04.ext4" {
		return
	}
	alias := filepath.Join(imagesDir, "ubuntu-24.ext4")
	if _, err := os.Lstat(alias); errors.Is(err, os.ErrNotExist) {
		_ = os.Symlink("ubuntu-24.04.ext4", alias)
	}
}

func resolveRootfsBuilderScript(findOnDisk func() (string, error)) (string, func(), error) {
	if findOnDisk != nil {
		if scriptPath, err := findOnDisk(); err == nil && strings.TrimSpace(scriptPath) != "" {
			return scriptPath, func() {}, nil
		}
	}
	if len(embeddedBuildRootfsChrootScript) == 0 {
		if findOnDisk != nil {
			_, err := findOnDisk()
			return "", nil, err
		}
		return "", nil, fmt.Errorf("embedded rootfs builder script is empty")
	}
	f, err := os.CreateTemp("", "compute-build-rootfs-chroot-*.sh")
	if err != nil {
		return "", nil, fmt.Errorf("materialize embedded rootfs builder script: %w", err)
	}
	tmpPath := f.Name()
	if _, err := f.Write(embeddedBuildRootfsChrootScript); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", nil, fmt.Errorf("write embedded rootfs builder script: %w", err)
	}
	if err := f.Chmod(0o700); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return "", nil, fmt.Errorf("chmod embedded rootfs builder script: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, fmt.Errorf("close embedded rootfs builder script: %w", err)
	}
	return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
}

type logLineWriter struct {
	logf func(string, ...any)
	buf  []byte
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		idx := -1
		for i, b := range w.buf {
			if b == '\n' {
				idx = i
				break
			}
		}
		if idx < 0 {
			break
		}
		line := strings.TrimSpace(string(w.buf[:idx]))
		w.buf = w.buf[idx+1:]
		if line != "" && w.logf != nil {
			w.logf("[rootfs] %s", line)
		}
	}
	return len(p), nil
}

func (w *logLineWriter) Flush() {
	if line := strings.TrimSpace(string(w.buf)); line != "" && w.logf != nil {
		w.logf("[rootfs] %s", line)
	}
	w.buf = nil
}

func buildRootfsChroot(ctx context.Context, opts BootstrapOptions, dstPath string) error {
	scriptPath, cleanup, err := resolveRootfsBuilderScript(findRootfsBuilderScript)
	if err != nil {
		return err
	}
	defer cleanup()

	args := []string{scriptPath, dstPath, strconv.Itoa(opts.RootfsSizeMB)}
	if strings.TrimSpace(opts.SSHKeyPath) != "" {
		args = append(args, opts.SSHKeyPath+".pub")
	}
	cmd := exec.CommandContext(ctx, "bash", args...)
	if opts.Logf != nil {
		lw := &logLineWriter{logf: opts.Logf}
		cmd.Stdout = lw
		cmd.Stderr = lw
		err = cmd.Run()
		lw.Flush()
		if err != nil {
			return fmt.Errorf("build rootfs via %s: %w", scriptPath, err)
		}
		return nil
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build rootfs via %s: %w", scriptPath, err)
	}
	return nil
}

func findRootfsBuilderScript() (string, error) {
	var candidates []string
	if custom := strings.TrimSpace(os.Getenv("COMPUTE_ROOTFS_BUILDER")); custom != "" {
		candidates = append(candidates, custom)
	}
	candidates = append(candidates,
		"/usr/local/share/compute/build-rootfs-chroot.sh",
		filepath.Join("scripts", "build-rootfs-chroot.sh"),
	)
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		candidates = append(candidates,
			filepath.Join(home, ".compute", "share", "build-rootfs-chroot.sh"),
			filepath.Join(home, ".local", "share", "compute", "build-rootfs-chroot.sh"),
		)
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "share", "compute", "build-rootfs-chroot.sh"),
			filepath.Join(exeDir, "..", "scripts", "build-rootfs-chroot.sh"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("rootfs builder script build-rootfs-chroot.sh not found (checked %s); set COMPUTE_ROOTFS_BUILDER or use COMPUTE_IMAGES_MODE=download/build", strings.Join(candidates, ", "))
}

func validateArtifactURL(raw, envName string, allowPlainHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", envName, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("invalid %s scheme %q: expected https", envName, u.Scheme)
	}
	if u.Scheme == "http" && !allowPlainHTTP && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%s must use https (got %q); set COMPUTE_IMAGE_ALLOW_HTTP=true only for local testing", envName, raw)
	}
	return nil
}

func fetchManifest(ctx context.Context, opts BootstrapOptions) (*Manifest, error) {
	raw := strings.TrimSpace(opts.ManifestURL)
	if raw == "" {
		return nil, errors.New("COMPUTE_IMAGE_MANIFEST_URL is not set: publish a checksummed manifest and set its URL in .env, or use COMPUTE_IMAGES_MODE=build/prebuilt with locally built images")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid COMPUTE_IMAGE_MANIFEST_URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("invalid COMPUTE_IMAGE_MANIFEST_URL scheme %q: expected https", u.Scheme)
	}
	if u.Scheme == "http" && !opts.AllowPlainHTTP && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("COMPUTE_IMAGE_MANIFEST_URL must use https (got %q); set COMPUTE_IMAGE_ALLOW_HTTP=true only for local testing", raw)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download image manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download image manifest: %s returned %s", raw, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, manifestMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}
	if len(body) > manifestMaxBytes {
		return nil, fmt.Errorf("image manifest exceeds %d bytes", manifestMaxBytes)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("parse image manifest: %w", err)
	}
	return &m, nil
}

func verifyManifest(m *Manifest, currentArch string) error {
	if m == nil {
		return errors.New("empty image manifest")
	}
	if m.SchemaVersion != 1 {
		return fmt.Errorf("unsupported image manifest schema_version %d (expected 1)", m.SchemaVersion)
	}
	if strings.TrimSpace(m.Version) == "" {
		return errors.New("image manifest is missing version")
	}
	if !archMatches(m.Arch, currentArch) {
		return fmt.Errorf("image manifest arch %q does not match this host (%s)", m.Arch, currentArch)
	}
	for name, a := range map[string]ManifestArtifact{"kernel": m.Kernel, "rootfs": m.Rootfs} {
		if strings.TrimSpace(a.URL) == "" {
			return fmt.Errorf("image manifest %s.url is empty", name)
		}
		if err := validateChecksum(a.SHA256); err != nil {
			return fmt.Errorf("image manifest %s: %w", name, err)
		}
		if a.Size < 0 {
			return fmt.Errorf("image manifest %s.size is negative", name)
		}
	}
	return nil
}

func archMatches(manifestArch, current string) bool {
	normalize := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "x86_64", "amd64", "x64":
			return "amd64"
		case "aarch64", "arm64":
			return "arm64"
		}
		return s
	}
	return normalize(manifestArch) == normalize(current)
}

func validateChecksum(sum string) error {
	sum = strings.TrimSpace(strings.ToLower(sum))
	if len(sum) != sha256.Size*2 {
		return fmt.Errorf("sha256 must be %d hex characters", sha256.Size*2)
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return fmt.Errorf("sha256 is not valid hex: %w", err)
	}
	return nil
}

func ensureArtifact(ctx context.Context, opts BootstrapOptions, artifact *ManifestArtifact, path, kind string) (ArtifactState, bool, error) {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if artifact == nil || strings.TrimSpace(artifact.SHA256) == "" {
			return ArtifactState{File: filepath.Base(path), Size: info.Size()}, false, nil
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return ArtifactState{}, false, fmt.Errorf("checksum %s: %w", path, err)
		}
		if strings.EqualFold(sum, artifact.SHA256) {
			opts.Logf("[images] %s already present and verified: %s", kind, path)
			return ArtifactState{File: filepath.Base(path), SHA256: sum, Size: info.Size()}, false, nil
		}
		if opts.Mode != ModeDownload {
			return ArtifactState{}, false, fmt.Errorf("%s checksum mismatch for %s: got %s, manifest expects %s", kind, path, sum, artifact.SHA256)
		}
		opts.Logf("[images] %s checksum mismatch, re-downloading: %s", kind, path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return ArtifactState{}, false, fmt.Errorf("stat %s: %w", path, err)
	}

	if opts.Mode != ModeDownload {
		return ArtifactState{}, false, fmt.Errorf("%s is missing at %s", kind, path)
	}
	if artifact == nil {
		return ArtifactState{}, false, fmt.Errorf("manifest has no %s artifact", kind)
	}
	if err := downloadVerified(ctx, opts.HTTPClient, artifact, path); err != nil {
		return ArtifactState{}, false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return ArtifactState{}, false, err
	}
	return ArtifactState{File: filepath.Base(path), SHA256: strings.ToLower(artifact.SHA256), Size: info.Size()}, true, nil
}

func downloadVerified(ctx context.Context, client *http.Client, artifact *ManifestArtifact, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, artifact.URL, nil)
	if err != nil {
		return fmt.Errorf("download %s: %w", artifact.URL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", artifact.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: server returned %s", artifact.URL, resp.Status)
	}

	tmp := dst + ".part"
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: %w", artifact.URL, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, closeErr)
	}
	if artifact.Size > 0 && written != artifact.Size {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: size mismatch: got %d bytes, manifest expects %d", artifact.URL, written, artifact.Size)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(got, artifact.SHA256) {
		_ = os.Remove(tmp)
		return fmt.Errorf("download %s: sha256 mismatch: got %s, manifest expects %s", artifact.URL, got, artifact.SHA256)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install %s: %w", dst, err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func validateKernel(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 4)
	if _, err := io.ReadFull(f, head); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if string(head) != "\x7fELF" {
		return fmt.Errorf("%s is not an ELF kernel image (magic %q)", path, head)
	}
	return nil
}

// ext4SuperblockMagic is the 16-bit little-endian 0xEF53 at offset 1024+56.
func validateRootfs(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(1024+56, io.SeekStart); err != nil {
		return err
	}
	magic := make([]byte, 2)
	if _, err := io.ReadFull(f, magic); err != nil {
		return fmt.Errorf("%s: not an ext4 filesystem: %w", path, err)
	}
	if magic[0] != 0x53 || magic[1] != 0xEF {
		return fmt.Errorf("%s is not an ext4 filesystem image (magic %#x%#x)", path, magic[1], magic[0])
	}
	return nil
}

// EnsureSSHKey generates an Ed25519 key pair at path if one does not exist,
// or validates an existing private key (recreating the .pub file if missing).
func EnsureSSHKey(path string) (bool, error) {
	return ensureSSHKey(path)
}

func ensureCloudImage(ctx context.Context, opts BootstrapOptions, dst string) (bool, error) {
	// Check if either .img or .qcow2 already exists and is non-empty.
	if info, err := os.Stat(dst); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		if opts.CloudImgSHA256 == "" {
			opts.Logf("[images] QEMU cloud image already present: %s", dst)
			return false, nil
		}
		if sum, err := fileSHA256(dst); err == nil && strings.EqualFold(sum, opts.CloudImgSHA256) {
			opts.Logf("[images] QEMU cloud image already present and verified: %s", dst)
			return false, nil
		}
	}
	altQcow2 := strings.TrimSuffix(dst, ".img") + ".qcow2"
	if opts.CloudImgSrc == "" && altQcow2 != dst {
		if info, err := os.Stat(altQcow2); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			opts.Logf("[images] QEMU cloud image already present: %s", altQcow2)
			return false, nil
		}
	}

	if src := strings.TrimSpace(opts.CloudImgSrc); src != "" {
		opts.Logf("[images] installing QEMU cloud image from %s -> %s", src, dst)
		if err := copyFileAtomic(src, dst, opts.CloudImgSHA256); err != nil {
			return false, err
		}
		return true, nil
	}

	rawURL := strings.TrimSpace(opts.CloudImgURL)
	if rawURL == "" {
		switch strings.ToLower(strings.TrimSpace(opts.CurrentArch)) {
		case "amd64", "x86_64", "x64":
			rawURL = defaultCloudImgURLAMD64
		case "arm64", "aarch64":
			rawURL = defaultCloudImgURLARM64
		default:
			return false, fmt.Errorf("unsupported host architecture %q for QEMU cloud image", opts.CurrentArch)
		}
	} else {
		if err := validateArtifactURL(rawURL, "COMPUTE_CLOUDIMG_URL", opts.AllowPlainHTTP); err != nil {
			return false, err
		}
	}

	if opts.CloudImgSHA256 != "" {
		if err := validateChecksum(opts.CloudImgSHA256); err != nil {
			return false, fmt.Errorf("COMPUTE_CLOUDIMG_SHA256: %w", err)
		}
	}

	opts.Logf("[images] downloading Ubuntu 24.04 QEMU cloud image (%s) -> %s", opts.CurrentArch, dst)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return false, fmt.Errorf("download %s: %w", rawURL, err)
	}
	resp, err := opts.HTTPClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("download %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("download %s: server returned %s", rawURL, resp.Status)
	}

	tmp := dst + ".part"
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return false, fmt.Errorf("create %s: %w", tmp, err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, hasher), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("download %s: %w", rawURL, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("close %s: %w", tmp, closeErr)
	}
	if written == 0 {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("download %s: empty response", rawURL)
	}
	if opts.CloudImgSHA256 != "" {
		got := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(got, opts.CloudImgSHA256) {
			_ = os.Remove(tmp)
			return false, fmt.Errorf("download %s: sha256 mismatch: got %s, expected %s", rawURL, got, opts.CloudImgSHA256)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return false, fmt.Errorf("install %s: %w", dst, err)
	}
	return true, nil
}

func copyFileAtomic(src, dst, expectedSHA256 string) error {
	if expectedSHA256 != "" {
		if err := validateChecksum(expectedSHA256); err != nil {
			return fmt.Errorf("COMPUTE_CLOUDIMG_SHA256: %w", err)
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	tmp := dst + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("copy %s: %w", src, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close %s: %w", tmp, closeErr)
	}
	if written == 0 {
		_ = os.Remove(tmp)
		return fmt.Errorf("source file %s is empty", src)
	}
	if expectedSHA256 != "" {
		got := hex.EncodeToString(hasher.Sum(nil))
		if !strings.EqualFold(got, expectedSHA256) {
			_ = os.Remove(tmp)
			return fmt.Errorf("checksum mismatch for %s: got %s, expected %s", src, got, expectedSHA256)
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("install %s: %w", dst, err)
	}
	return nil
}

func ensureSSHKey(path string) (bool, error) {
	if data, err := os.ReadFile(path); err == nil {
		if _, err := ssh.ParsePrivateKey(data); err != nil {
			return false, fmt.Errorf("existing SSH key %s is invalid: %w (move it aside to regenerate)", path, err)
		}
		if _, err := os.Stat(path + ".pub"); errors.Is(err, os.ErrNotExist) {
			signer, err := ssh.ParsePrivateKey(data)
			if err != nil {
				return false, err
			}
			pub := ssh.MarshalAuthorizedKey(signer.PublicKey())
			if err := os.WriteFile(path+".pub", pub, 0644); err != nil {
				return false, err
			}
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read SSH key %s: %w", path, err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return false, err
	}
	block, err := ssh.MarshalPrivateKey(privKey, "compute-internal")
	if err != nil {
		return false, err
	}
	privPEM := pem.EncodeToMemory(block)
	sshPub, err := ssh.NewPublicKey(pubKey)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(path, privPEM, 0600); err != nil {
		return false, fmt.Errorf("write SSH key %s: %w", path, err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(sshPub), 0644); err != nil {
		return false, fmt.Errorf("write SSH public key: %w", err)
	}
	return true, nil
}

func writeState(dir string, state State) error {
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := filepath.Join(dir, stateFileName+".tmp")
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, stateFileName)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// LoadState reads <images>/.installed.json, returning os.ErrNotExist when the
// bootstrap has not run yet.
func LoadState(imagesDir string) (*State, error) {
	data, err := os.ReadFile(filepath.Join(imagesDir, stateFileName))
	if err != nil {
		return nil, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse %s: %w", stateFileName, err)
	}
	return &state, nil
}

func isLoopbackHost(host string) bool {
	switch strings.Trim(host, "[]") {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}
