package podman

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/runtime"
)

const (
	// LabelManaged marks containers created and owned by Compute.
	LabelManaged = "compute.managed"
	// LabelSandboxID records the Compute sandbox ID owning a container.
	LabelSandboxID = "compute.sandbox_id"
	// CgroupParent is the default cgroup slice for Compute-managed containers.
	CgroupParent = "/compute.slice"

	defaultPodmanBin    = "podman"
	defaultGraphRoot    = "/var/lib/containers/storage"
	defaultPullPolicy   = "missing"
	defaultPidsLimit    = 512
	defaultStopTimeout  = 10 * time.Second
	defaultConsoleShell = "/bin/sh"
	defaultExportFormat = "docker-archive"

	metaImage         = "podman.image"
	metaName          = "podman.name"
	metaVCPUs         = "podman.vcpus"
	metaMemoryMB      = "podman.memory_mb"
	metaDiskSizeMB    = "podman.disk_size_mb"
	metaPullPolicy    = "podman.pull_policy"
	metaRuntimeConfig = "runtime_config"
	metaExtraDrives   = "podman.extra_drives"
	metaLabels        = "podman.labels"
	metaHostVeth      = "host_veth"
	metaForceStop     = "force"
	metaConsoleMode   = "console_mode"
)

var (
	sandboxIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	envKeyRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostnameRe  = regexp.MustCompile(`[^a-zA-Z0-9-]+`)
)

// CommandSpec describes a subprocess invocation executed via CommandRunner.
type CommandSpec struct {
	Name  string
	Args  []string
	Stdin io.Reader
	Env   []string
	Dir   string
	PTY   bool
	Rows  uint16
	Cols  uint16
}

// CommandResult captures stdout, stderr, and exit code from a completed command.
// When a subprocess runs and exits with a non-zero status, Run returns the result
// with ExitCode populated and a nil error.
type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// CommandRunner abstracts subprocess execution so all driver lifecycle paths can
// be unit-tested without requiring root or a running Podman daemon.
type CommandRunner interface {
	Run(ctx context.Context, spec CommandSpec) (CommandResult, error)
	StartInteractive(ctx context.Context, spec CommandSpec) (io.ReadWriteCloser, error)
}

// MountSpec describes a host bind mount attached to a container sandbox.
type MountSpec struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// RuntimeConfig holds typed Podman-specific runtime options passed via
// SandboxSpec.Metadata["runtime_config"] (JSON).
type RuntimeConfig struct {
	Cmd           []string          `json:"cmd,omitempty"`
	Entrypoint    []string          `json:"entrypoint,omitempty"`
	WorkDir       string            `json:"workdir,omitempty"`
	User          string            `json:"user,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	PullPolicy    string            `json:"pull_policy,omitempty"`
	PidsLimit     int               `json:"pids_limit,omitempty"`
	StorageSizeMB int64             `json:"storage_size_mb,omitempty"`
	Privileged    bool              `json:"privileged,omitempty"`
	Mounts        []MountSpec       `json:"mounts,omitempty"`
	ConsoleMode   string            `json:"console_mode,omitempty"`
}

// Config configures a rootful Podman runtime.Driver.
type Config struct {
	PodmanBin          string
	WorkDir            string
	CgroupParent       string
	DefaultPidsLimit   int
	DefaultStopTimeout time.Duration
	AllowPrivileged    bool

	Runner   CommandRunner
	NetNS    NetNSManager
	GetEUID  func() int
	ReadFile func(path string) ([]byte, error)
	Stat     func(path string) (os.FileInfo, error)
}

// Driver implements runtime.Driver for rootful Podman containers.
type Driver struct {
	cfg Config

	mu            sync.RWMutex
	probed        bool
	lastCaps      runtime.Capabilities
	cgroupManager string

	baseImageOnce sync.Once
	baseImageSem  chan struct{}
}

var _ runtime.Driver = (*Driver)(nil)

// New constructs a Podman runtime.Driver with production defaults for unset fields.
func New(cfg Config) *Driver {
	if strings.TrimSpace(cfg.PodmanBin) == "" {
		cfg.PodmanBin = defaultPodmanBin
	}
	if strings.TrimSpace(cfg.CgroupParent) == "" {
		cfg.CgroupParent = CgroupParent
	}
	if cfg.DefaultPidsLimit <= 0 {
		cfg.DefaultPidsLimit = defaultPidsLimit
	}
	if cfg.DefaultStopTimeout <= 0 {
		cfg.DefaultStopTimeout = defaultStopTimeout
	}
	if cfg.Runner == nil {
		cfg.Runner = newExecCommandRunner()
	}
	if cfg.NetNS == nil {
		cfg.NetNS = NewNetNSManager()
	}
	if cfg.GetEUID == nil {
		cfg.GetEUID = os.Geteuid
	}
	if cfg.ReadFile == nil {
		cfg.ReadFile = os.ReadFile
	}
	if cfg.Stat == nil {
		cfg.Stat = os.Stat
	}
	return &Driver{cfg: cfg}
}

// Kind returns runtime.KindPodman.
func (d *Driver) Kind() runtime.Kind {
	return runtime.KindPodman
}

// ContainerName returns the deterministic Podman container name for sandboxID.
func ContainerName(sandboxID string) string {
	return NetNSPrefix + strings.TrimSpace(sandboxID)
}

// Probe inspects Podman availability, rootful vs rootless mode, and XFS pquota
// support for hard container disk quota enforcement.
func (d *Driver) Probe(ctx context.Context) runtime.Capabilities {
	caps := runtime.Capabilities{
		Kind:               runtime.KindPodman,
		RequiresKVM:        false,
		SupportsSuspend:    true,
		SupportsDiskExport: true,
		SupportsConsole:    true,
		SupportsBridgeNet:  false,
		Features: map[string]bool{
			"rootful":         false,
			"rootless":        false,
			"xfs_pquota":      false,
			"disk_quota_hard": false,
		},
	}

	verRes, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"--version"},
	})
	if err != nil || verRes.ExitCode != 0 {
		detail := commandFailureDetail(verRes, err)
		caps.ReasonUnavailable = fmt.Sprintf("podman unavailable: %s", detail)
		d.storeCaps(caps, "")
		return caps
	}
	caps.Version = firstLine(string(verRes.Stdout))

	rootless := d.cfg.GetEUID() != 0
	graphRoot := defaultGraphRoot
	cgroupManager := ""

	infoRes, infoErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"info", "--format", "json"},
	})
	if infoErr == nil && infoRes.ExitCode == 0 && len(bytes.TrimSpace(infoRes.Stdout)) > 0 {
		var info podmanInfoJSON
		if jErr := json.Unmarshal(infoRes.Stdout, &info); jErr == nil {
			rootless = info.Host.Security.Rootless
			cgroupManager = strings.TrimSpace(info.Host.CgroupManager)
			if gr := strings.TrimSpace(info.Store.GraphRoot); gr != "" {
				graphRoot = gr
			}
		}
	}

	xfsPQuota := d.detectXFSPQuota(graphRoot)
	caps.Features["xfs_pquota"] = xfsPQuota
	caps.Features["disk_quota_hard"] = xfsPQuota

	if rootless {
		caps.Features["rootless"] = true
		caps.Features["rootful"] = false
		caps.SupportsBridgeNet = false
		caps.Available = false
		caps.ReasonUnavailable = "podman is running in rootless mode; rootful podman is required for bridge networking and pre-created netns"
		d.storeCaps(caps, cgroupManager)
		return caps
	}

	caps.Features["rootful"] = true
	caps.Features["rootless"] = false
	caps.SupportsBridgeNet = true
	caps.Available = true
	d.storeCaps(caps, cgroupManager)
	return caps
}

func (d *Driver) storeCaps(caps runtime.Capabilities, cgroupManager string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.probed = true
	d.lastCaps = caps
	if cgroupManager != "" {
		d.cgroupManager = cgroupManager
	}
}

func (d *Driver) ensureHostInfo(ctx context.Context) {
	d.mu.RLock()
	alreadyProbed := d.probed
	d.mu.RUnlock()
	if alreadyProbed {
		return
	}
	infoRes, infoErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"info", "--format", "json"},
	})
	graphRoot := defaultGraphRoot
	cgroupManager := ""
	if infoErr == nil && infoRes.ExitCode == 0 && len(bytes.TrimSpace(infoRes.Stdout)) > 0 {
		var info podmanInfoJSON
		if jErr := json.Unmarshal(infoRes.Stdout, &info); jErr == nil {
			cgroupManager = strings.TrimSpace(info.Host.CgroupManager)
			if gr := strings.TrimSpace(info.Store.GraphRoot); gr != "" {
				graphRoot = gr
			}
		}
	}
	xfsPQuota := d.detectXFSPQuota(graphRoot)
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.probed && infoErr == nil && infoRes.ExitCode == 0 {
		d.probed = true
		if d.lastCaps.Features == nil {
			d.lastCaps.Features = map[string]bool{}
		}
		d.lastCaps.Features["xfs_pquota"] = xfsPQuota
		d.lastCaps.Features["disk_quota_hard"] = xfsPQuota
		d.cgroupManager = cgroupManager
	}
}

func (d *Driver) effectiveCgroupParent() string {
	d.mu.RLock()
	cm := d.cgroupManager
	d.mu.RUnlock()

	parent := strings.TrimSpace(d.cfg.CgroupParent)
	if parent == "" {
		parent = CgroupParent
	}
	switch strings.ToLower(cm) {
	case "cgroupfs":
		if strings.HasSuffix(parent, ".slice") {
			trimmed := strings.TrimSuffix(parent, ".slice")
			trimmed = strings.Trim(trimmed, "/")
			if trimmed == "" {
				trimmed = "compute"
			}
			return "/" + trimmed
		}
	case "systemd":
		if strings.HasPrefix(parent, "/") && strings.HasSuffix(parent, ".slice") {
			return strings.TrimPrefix(parent, "/")
		}
	}
	return parent
}

func (d *Driver) xfsPQuotaEnabled() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.probed {
		return false
	}
	return d.lastCaps.Features["xfs_pquota"]
}

func (d *Driver) detectXFSPQuota(graphRoot string) bool {
	data, err := d.cfg.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	return parseXFSPQuotaFromMounts(string(data), graphRoot)
}

func parseXFSPQuotaFromMounts(mountsContent, targetPath string) bool {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" || cleanTarget == "." {
		cleanTarget = defaultGraphRoot
	}

	var (
		bestLen    = -1
		bestFSType string
		bestOpts   string
	)
	for _, line := range strings.Split(mountsContent, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		mountPoint := filepath.Clean(unescapeMountPath(fields[1]))
		if !pathMatchesMount(cleanTarget, mountPoint) {
			continue
		}
		if len(mountPoint) > bestLen {
			bestLen = len(mountPoint)
			bestFSType = fields[2]
			bestOpts = fields[3]
		}
	}
	if bestLen < 0 || !strings.EqualFold(bestFSType, "xfs") {
		return false
	}
	hasPQuota := false
	for _, opt := range strings.Split(bestOpts, ",") {
		switch strings.TrimSpace(opt) {
		case "pquota", "prjquota":
			hasPQuota = true
		case "noquota":
			return false
		}
	}
	return hasPQuota
}

func unescapeMountPath(s string) string {
	r := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return r.Replace(s)
}

func pathMatchesMount(target, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(target, "/")
	}
	return target == mountPoint || strings.HasPrefix(target, mountPoint+"/")
}

// Prepare validates the sandbox spec and OCI image reference, and pulls the image
// when required by pull_policy ("always" or "missing").
func (d *Driver) Prepare(ctx context.Context, spec runtime.SandboxSpec) (*runtime.PreparedSandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateSandboxID(spec.ID); err != nil {
		return nil, err
	}
	if spec.Kind != "" && spec.Kind != runtime.KindPodman {
		return nil, fmt.Errorf("%w: podman driver cannot prepare kind %q", runtime.ErrInvalidSpec, spec.Kind)
	}
	imageRef := strings.TrimSpace(spec.Image)
	if err := validateImageRef(imageRef); err != nil {
		return nil, err
	}

	rc, err := d.parseAndValidateRuntimeConfig(spec)
	if err != nil {
		return nil, err
	}

	pullPolicy := rc.PullPolicy
	if pullPolicy == "" {
		pullPolicy = defaultPullPolicy
	}
	rc.PullPolicy = pullPolicy

	if err := d.ensureImage(ctx, imageRef, pullPolicy); err != nil {
		return nil, err
	}

	meta := make(map[string]string, len(spec.Metadata)+8)
	for k, v := range spec.Metadata {
		meta[k] = v
	}
	meta[metaImage] = imageRef
	meta[metaPullPolicy] = pullPolicy
	if strings.TrimSpace(spec.Name) != "" {
		meta[metaName] = strings.TrimSpace(spec.Name)
	}
	if spec.VCPUs > 0 {
		meta[metaVCPUs] = strconv.Itoa(spec.VCPUs)
	}
	if spec.MemoryMB > 0 {
		meta[metaMemoryMB] = strconv.Itoa(spec.MemoryMB)
	}
	if spec.DiskSizeMB > 0 {
		meta[metaDiskSizeMB] = strconv.FormatInt(spec.DiskSizeMB, 10)
	}
	rcJSON, err := json.Marshal(rc)
	if err != nil {
		return nil, fmt.Errorf("marshal runtime config: %w", err)
	}
	meta[metaRuntimeConfig] = string(rcJSON)

	if len(spec.Labels) > 0 {
		lblJSON, err := json.Marshal(spec.Labels)
		if err != nil {
			return nil, fmt.Errorf("marshal labels: %w", err)
		}
		meta[metaLabels] = string(lblJSON)
	}
	if len(spec.ExtraDrives) > 0 {
		drvJSON, err := json.Marshal(spec.ExtraDrives)
		if err != nil {
			return nil, fmt.Errorf("marshal extra drives: %w", err)
		}
		meta[metaExtraDrives] = string(drvJSON)
	}

	dir := ""
	if strings.TrimSpace(d.cfg.WorkDir) != "" {
		dir = filepath.Join(d.cfg.WorkDir, spec.ID)
	}

	return &runtime.PreparedSandbox{
		ID:       spec.ID,
		Kind:     runtime.KindPodman,
		Dir:      dir,
		Metadata: meta,
	}, nil
}

// DefaultBaseImageRef is the default Podman sandbox image built with base
// binaries and common utilities when no custom image is specified.
const DefaultBaseImageRef = "localhost/compute-base:ubuntu-24.04"

const (
	defaultBaseImageVersionLabel = "compute.base_image.version"
	defaultBaseImageVersion      = "3"
	defaultKeepaliveScript       = "if [ -x /usr/sbin/sshd ]; then mkdir -p /run/sshd && [ -f /etc/ssh/ssh_host_ed25519_key ] || ssh-keygen -A >/dev/null 2>&1; /usr/sbin/sshd >/dev/null 2>&1 || true; fi; exec sleep infinity"
)

const defaultBaseContainerfile = `FROM docker.io/library/ubuntu:24.04
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    wget \
    git \
    jq \
    less \
    nano \
    vim-tiny \
    procps \
    iproute2 \
    iputils-ping \
    dnsutils \
    net-tools \
    openssh-client \
    openssh-server \
    tar \
    gzip \
    xz-utils \
    unzip \
    zip \
    sudo \
    python3 \
    tzdata \
  && rm -rf /var/lib/apt/lists/* \
  && mkdir -p /run/sshd /etc/ssh/sshd_config.d \
  && ssh-keygen -A \
  && printf 'PubkeyAuthentication yes\nPermitRootLogin prohibit-password\nUsePAM no\n' > /etc/ssh/sshd_config.d/compute.conf \
  && (id -u compute >/dev/null 2>&1 || useradd -m -s /bin/bash compute) \
  && usermod -p '*' compute \
  && echo 'compute ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/compute \
  && chmod 0440 /etc/sudoers.d/compute \
  && mkdir -p /home/compute/.ssh /root/.ssh \
  && chown -R compute:compute /home/compute/.ssh \
  && chmod 0700 /home/compute/.ssh /root/.ssh
LABEL compute.base_image.version="3"
`

// isLocalOnlyImageRef reports whether imageRef uses Podman's local-only
// "localhost/" prefix (without an explicit registry port such as
// "localhost:5000/"). Such images live only in local container storage and
// cannot be pulled from a remote registry.
func isLocalOnlyImageRef(imageRef string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(imageRef)), "localhost/")
}

func (d *Driver) lockBaseImage(ctx context.Context) (func(), error) {
	d.baseImageOnce.Do(func() {
		d.baseImageSem = make(chan struct{}, 1)
	})
	select {
	case d.baseImageSem <- struct{}{}:
		return func() { <-d.baseImageSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *Driver) ensureImage(ctx context.Context, imageRef, pullPolicy string) error {
	if strings.EqualFold(imageRef, DefaultBaseImageRef) {
		return d.ensureDefaultBaseImage(ctx, imageRef, pullPolicy)
	}
	if isLocalOnlyImageRef(imageRef) {
		switch pullPolicy {
		case "always", "missing", "never":
		default:
			return fmt.Errorf("%w: invalid pull_policy %q (must be always, missing, or never)", runtime.ErrInvalidSpec, pullPolicy)
		}
		exists, err := d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: local image %q not present in local Podman storage (images with the localhost/ prefix cannot be pulled from a remote registry)", runtime.ErrNotFound, imageRef)
		}
		return nil
	}
	switch pullPolicy {
	case "always":
		return d.pullImage(ctx, imageRef)
	case "missing":
		exists, err := d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
		return d.pullImage(ctx, imageRef)
	case "never":
		exists, err := d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: image %q not present locally and pull_policy is \"never\"", runtime.ErrNotFound, imageRef)
		}
		return nil
	default:
		return fmt.Errorf("%w: invalid pull_policy %q (must be always, missing, or never)", runtime.ErrInvalidSpec, pullPolicy)
	}
}

func (d *Driver) ensureDefaultBaseImage(ctx context.Context, imageRef, pullPolicy string) error {
	switch pullPolicy {
	case "always":
		unlock, err := d.lockBaseImage(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		return d.buildDefaultBaseImage(ctx, imageRef)
	case "missing":
		exists, err := d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if exists && !d.defaultBaseImageNeedsRebuild(ctx, imageRef) {
			return nil
		}
		unlock, err := d.lockBaseImage(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		// Re-check after acquiring the build lock so concurrent sandbox
		// creations share a single base-image build instead of racing.
		exists, err = d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if exists && !d.defaultBaseImageNeedsRebuild(ctx, imageRef) {
			return nil
		}
		return d.buildDefaultBaseImage(ctx, imageRef)
	case "never":
		exists, err := d.imageExists(ctx, imageRef)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: image %q not present locally and pull_policy is \"never\"", runtime.ErrNotFound, imageRef)
		}
		return nil
	default:
		return fmt.Errorf("%w: invalid pull_policy %q (must be always, missing, or never)", runtime.ErrInvalidSpec, pullPolicy)
	}
}

func (d *Driver) buildDefaultBaseImage(ctx context.Context, imageRef string) error {
	tmpDir, err := os.MkdirTemp("", "compute-podman-base-*")
	if err != nil {
		return fmt.Errorf("create temp dir for default base image: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	cfPath := filepath.Join(tmpDir, "Containerfile")
	if err := os.WriteFile(cfPath, []byte(defaultBaseContainerfile), 0o600); err != nil {
		return fmt.Errorf("write default base Containerfile: %w", err)
	}

	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"build", "-t", imageRef, "-f", cfPath, tmpDir},
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("build default base image %q: %s", imageRef, commandFailureDetail(res, err))
	}
	return nil
}

func (d *Driver) defaultBaseImageNeedsRebuild(ctx context.Context, imageRef string) bool {
	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"image", "inspect", "--format", "json", imageRef},
	})
	if err != nil || res.ExitCode != 0 {
		return false
	}
	trimmed := bytes.TrimSpace(res.Stdout)
	if len(trimmed) == 0 {
		return false
	}
	var entries []struct {
		Labels map[string]string `json:"Labels"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(trimmed, &entries); err != nil || len(entries) == 0 {
		return false
	}
	ver := strings.TrimSpace(entries[0].Labels[defaultBaseImageVersionLabel])
	if ver == "" {
		ver = strings.TrimSpace(entries[0].Config.Labels[defaultBaseImageVersionLabel])
	}
	return ver != defaultBaseImageVersion
}

func (d *Driver) imageExists(ctx context.Context, imageRef string) (bool, error) {
	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"image", "exists", imageRef},
	})
	if err != nil {
		return false, fmt.Errorf("check image %q: %w", imageRef, err)
	}
	if res.ExitCode == 0 {
		return true, nil
	}
	if res.ExitCode == 1 {
		return false, nil
	}
	return false, fmt.Errorf("check image %q failed (exit %d): %s", imageRef, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
}

func (d *Driver) pullImage(ctx context.Context, imageRef string) error {
	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"pull", imageRef},
	})
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("pull image %q: %s", imageRef, commandFailureDetail(res, err))
	}
	return nil
}

// Start pre-creates the sandbox network namespace (when BridgeName is specified),
// launches the container via rootful `podman run -d`, and rolls back the netns on failure.
func (d *Driver) Start(ctx context.Context, prep *runtime.PreparedSandbox, netCfg *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if err := ctx.Err(); err != nil {
		return runtime.RuntimeHandle{}, err
	}
	if prep == nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: prepared sandbox is nil", runtime.ErrInvalidSpec)
	}
	if err := validateSandboxID(prep.ID); err != nil {
		return runtime.RuntimeHandle{}, err
	}

	imageRef := strings.TrimSpace(prep.Metadata[metaImage])
	if err := validateImageRef(imageRef); err != nil {
		return runtime.RuntimeHandle{}, err
	}

	var rc RuntimeConfig
	if raw := strings.TrimSpace(prep.Metadata[metaRuntimeConfig]); raw != "" {
		parsedRC, err := unmarshalRuntimeConfig(raw)
		if err != nil {
			return runtime.RuntimeHandle{}, err
		}
		rc = parsedRC
	}
	if err := d.validateRuntimeConfig(&rc); err != nil {
		return runtime.RuntimeHandle{}, err
	}

	d.ensureHostInfo(ctx)

	vcpus := parseIntMeta(prep.Metadata[metaVCPUs])
	memoryMB := parseIntMeta(prep.Metadata[metaMemoryMB])
	diskSizeMB := parseInt64Meta(prep.Metadata[metaDiskSizeMB])

	var userLabels map[string]string
	if raw := strings.TrimSpace(prep.Metadata[metaLabels]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &userLabels); err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("%w: invalid labels JSON: %v", runtime.ErrInvalidSpec, err)
		}
	}

	var extraDrives []runtime.DriveSpec
	if raw := strings.TrimSpace(prep.Metadata[metaExtraDrives]); raw != "" {
		if err := json.Unmarshal([]byte(raw), &extraDrives); err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("%w: invalid extra_drives JSON: %v", runtime.ErrInvalidSpec, err)
		}
	}

	containerName := ContainerName(prep.ID)

	var (
		netArg          string
		dnsServers      []string
		createdNetNS    bool
		createdHostVeth string
	)
	if netCfg != nil && strings.TrimSpace(netCfg.BridgeName) != "" {
		netnsPath, hostVeth, err := d.cfg.NetNS.CreateAndAttach(ctx, prep.ID, *netCfg)
		if err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("setup netns for sandbox %q: %w", prep.ID, err)
		}
		createdNetNS = true
		createdHostVeth = hostVeth
		netArg = "--network=ns:" + netnsPath
		dnsServers = netCfg.DNSServers
	} else if netCfg != nil && strings.TrimSpace(netCfg.NetNSPath) != "" {
		nsPath := strings.TrimSpace(netCfg.NetNSPath)
		if strings.ContainsAny(nsPath, "\x00\n\r") || strings.HasPrefix(nsPath, "-") {
			return runtime.RuntimeHandle{}, fmt.Errorf("%w: invalid netns_path %q", runtime.ErrInvalidSpec, nsPath)
		}
		netArg = "--network=ns:" + nsPath
		dnsServers = netCfg.DNSServers
	} else {
		netArg = "--network=none"
	}

	cleanupNetNSOnErr := func() {
		if createdNetNS {
			_ = d.cfg.NetNS.Cleanup(context.WithoutCancel(ctx), prep.ID, createdHostVeth)
		}
	}

	args := []string{
		"run", "-d",
		"--name", containerName,
		"--label", fmt.Sprintf("%s=true", LabelManaged),
		"--label", fmt.Sprintf("%s=%s", LabelSandboxID, prep.ID),
		"--cgroup-parent=" + d.effectiveCgroupParent(),
	}

	// Attach caller labels without allowing override of Compute ownership labels.
	for _, k := range sortedKeys(userLabels) {
		if k == LabelManaged || k == LabelSandboxID {
			continue
		}
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, userLabels[k]))
	}

	if vcpus > 0 {
		args = append(args, fmt.Sprintf("--cpus=%d", vcpus))
	}
	if memoryMB > 0 {
		args = append(args, fmt.Sprintf("--memory=%dm", memoryMB))
	}

	pidsLimit := rc.PidsLimit
	if pidsLimit <= 0 {
		pidsLimit = d.cfg.DefaultPidsLimit
	}
	if pidsLimit > 0 {
		args = append(args, fmt.Sprintf("--pids-limit=%d", pidsLimit))
	}

	args = append(args, netArg)

	if hostname := sanitizeHostname(firstNonEmpty(prep.Metadata[metaName], prep.ID)); hostname != "" {
		args = append(args, "--hostname", hostname)
	}
	for _, srv := range dnsServers {
		srv = strings.TrimSpace(srv)
		if srv == "" {
			continue
		}
		if net.ParseIP(srv) == nil {
			cleanupNetNSOnErr()
			return runtime.RuntimeHandle{}, fmt.Errorf("%w: invalid DNS server IP %q", runtime.ErrInvalidSpec, srv)
		}
		args = append(args, "--dns", srv)
	}

	effectiveDiskMB := rc.StorageSizeMB
	if effectiveDiskMB <= 0 {
		effectiveDiskMB = diskSizeMB
	}
	if effectiveDiskMB > 0 && d.xfsPQuotaEnabled() {
		args = append(args, "--storage-opt", fmt.Sprintf("size=%dM", effectiveDiskMB))
	}

	if rc.WorkDir != "" {
		args = append(args, "--workdir", rc.WorkDir)
	}
	if rc.User != "" {
		args = append(args, "--user", rc.User)
	}

	for _, k := range sortedKeys(rc.Env) {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, rc.Env[k]))
	}

	for _, m := range rc.Mounts {
		opt := fmt.Sprintf("type=bind,source=%s,target=%s", m.Source, m.Target)
		if m.ReadOnly {
			opt += ",readonly"
		}
		args = append(args, "--mount", opt)
	}
	for _, drv := range extraDrives {
		if err := validateMount(MountSpec{Source: drv.HostPath, Target: "/mnt/" + drv.ID, ReadOnly: drv.ReadOnly}); err != nil {
			cleanupNetNSOnErr()
			return runtime.RuntimeHandle{}, err
		}
		opt := fmt.Sprintf("type=bind,source=%s,target=/mnt/%s", drv.HostPath, drv.ID)
		if drv.ReadOnly {
			opt += ",readonly"
		}
		args = append(args, "--mount", opt)
	}

	// Default keepalive: when neither cmd nor entrypoint is provided, clear the
	// image entrypoint, launch sshd if installed, and run "sleep infinity" so
	// interactive and SSH sandboxes stay up.
	hasCmd := len(rc.Cmd) > 0
	hasEntrypoint := len(rc.Entrypoint) > 0
	if !hasCmd && !hasEntrypoint {
		args = append(args, "--entrypoint", "")
		args = append(args, imageRef, "/bin/sh", "-c", defaultKeepaliveScript)
	} else {
		if hasEntrypoint {
			if len(rc.Entrypoint) == 1 {
				args = append(args, "--entrypoint", rc.Entrypoint[0])
			} else {
				epJSON, err := json.Marshal(rc.Entrypoint)
				if err != nil {
					cleanupNetNSOnErr()
					return runtime.RuntimeHandle{}, fmt.Errorf("marshal entrypoint: %w", err)
				}
				args = append(args, "--entrypoint", string(epJSON))
			}
		}
		args = append(args, imageRef)
		if hasCmd {
			args = append(args, rc.Cmd...)
		}
	}

	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: args,
	})
	if err != nil || res.ExitCode != 0 {
		// If the Compute-managed container already exists (e.g. stopped and restarted),
		// resume it with `podman start` so container filesystem state is preserved.
		stderrLower := strings.ToLower(string(res.Stderr))
		if strings.Contains(stderrLower, "already in use") || strings.Contains(stderrLower, "already exists") {
			if info, mErr := d.requireManaged(ctx, &runtime.SandboxInstance{ID: prep.ID, Kind: runtime.KindPodman}, containerName); mErr == nil {
				if !info.State.Running {
					startRes, startErr := d.cfg.Runner.Run(ctx, CommandSpec{
						Name: d.cfg.PodmanBin,
						Args: []string{"start", containerName},
					})
					if startErr != nil || startRes.ExitCode != 0 {
						cleanupNetNSOnErr()
						return runtime.RuntimeHandle{}, fmt.Errorf("podman start existing container %q: %s", containerName, commandFailureDetail(startRes, startErr))
					}
					if refreshed, iErr := d.inspectContainer(ctx, containerName); iErr == nil {
						info = refreshed
					}
				}
				rtID := strings.TrimSpace(info.ID)
				if rtID == "" {
					rtID = containerName
				}
				return runtime.RuntimeHandle{
					RuntimeID:   rtID,
					PID:         info.State.Pid,
					ConsolePath: containerName,
				}, nil
			}
		}
		cleanupNetNSOnErr()
		return runtime.RuntimeHandle{}, fmt.Errorf("podman run for sandbox %q: %s", prep.ID, commandFailureDetail(res, err))
	}

	runtimeID := strings.TrimSpace(string(res.Stdout))
	if runtimeID == "" {
		runtimeID = containerName
	}

	pid := 0
	if info, iErr := d.inspectContainer(ctx, runtimeID); iErr == nil {
		pid = info.State.Pid
	}

	return runtime.RuntimeHandle{
		RuntimeID:   runtimeID,
		PID:         pid,
		ConsolePath: containerName,
	}, nil
}

// Stop verifies the container carries compute.managed=true before stopping it
// (or killing it when inst.Metadata["force"] == "true").
func (d *Driver) Stop(ctx context.Context, inst *runtime.SandboxInstance, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return err
	}

	if _, err := d.requireManaged(ctx, inst, ref); err != nil {
		return err
	}

	force := strings.EqualFold(strings.TrimSpace(inst.Metadata[metaForceStop]), "true")
	var args []string
	if force {
		args = []string{"kill", ref}
	} else {
		if timeout <= 0 {
			timeout = d.cfg.DefaultStopTimeout
		}
		secs := int(math.Ceil(timeout.Seconds()))
		if secs < 1 {
			secs = 1
		}
		args = []string{"stop", "-t", strconv.Itoa(secs), ref}
	}

	res, runErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: args,
	})
	if runErr != nil || res.ExitCode != 0 {
		return fmt.Errorf("stop container %q: %s", ref, commandFailureDetail(res, runErr))
	}
	return nil
}

// Delete verifies the container carries compute.managed=true before running
// `podman rm -f`, and always cleans up the sandbox's named netns and host veth.
func (d *Driver) Delete(ctx context.Context, inst *runtime.SandboxInstance) error {
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return err
	}

	hostVeth := strings.TrimSpace(inst.Metadata[metaHostVeth])
	if hostVeth == "" && inst.ID != "" {
		hostVeth = HostVethName(inst.ID)
	}
	cleanupNetNS := func() error {
		if strings.TrimSpace(inst.ID) == "" {
			return nil
		}
		return d.cfg.NetNS.Cleanup(context.WithoutCancel(ctx), inst.ID, hostVeth)
	}

	_, managedErr := d.requireManaged(ctx, inst, ref)
	if managedErr != nil {
		nsErr := cleanupNetNS()
		if errors.Is(managedErr, runtime.ErrNotFound) {
			return nsErr
		}
		return errors.Join(managedErr, nsErr)
	}

	res, runErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"rm", "-f", ref},
	})
	var rmErr error
	if runErr != nil || res.ExitCode != 0 {
		rmErr = fmt.Errorf("remove container %q: %s", ref, commandFailureDetail(res, runErr))
	}
	nsErr := cleanupNetNS()
	return errors.Join(rmErr, nsErr)
}

// Status inspects the container state for a Compute-managed container only.
func (d *Driver) Status(ctx context.Context, inst *runtime.SandboxInstance) (runtime.RuntimeState, error) {
	if err := ctx.Err(); err != nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}

	info, err := d.requireManaged(ctx, inst, ref)
	if err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			return runtime.NewRuntimeState(runtime.StateStopped, 0, "container not found"), nil
		}
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}
	return mapInspectState(info), nil
}

// Reconcile queries only containers labeled compute.managed=true so user-owned
// Podman containers are never inspected or modified.
func (d *Driver) Reconcile(ctx context.Context, known []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"ps", "-a", "--filter", "label=" + LabelManaged + "=true", "--format", "json"},
	})
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("list managed containers: %s", commandFailureDetail(res, err))
	}

	var entries []podmanPSEntry
	trimmed := bytes.TrimSpace(res.Stdout)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if jErr := json.Unmarshal(trimmed, &entries); jErr != nil {
			return nil, fmt.Errorf("parse podman ps json: %w", jErr)
		}
	}

	liveByID := make(map[string]podmanPSEntry, len(entries))
	for _, entry := range entries {
		// Defense in depth: never emit events for non-managed containers even if
		// a caller or older Podman version ignored the --filter flag.
		if entry.Labels[LabelManaged] != "true" {
			continue
		}
		sbID := strings.TrimSpace(entry.Labels[LabelSandboxID])
		if sbID == "" {
			sbID = sandboxIDFromNames(entry.Names)
		}
		if sbID == "" {
			continue
		}
		liveByID[sbID] = entry
	}

	knownIDs := make(map[string]struct{}, len(known))
	events := make([]runtime.ReconcileEvent, 0, len(known)+len(liveByID))

	for i := range known {
		inst := known[i]
		if inst.Kind != "" && inst.Kind != runtime.KindPodman {
			continue
		}
		knownIDs[inst.ID] = struct{}{}

		entry, ok := liveByID[inst.ID]
		if !ok {
			events = append(events, runtime.ReconcileEvent{
				SandboxID: inst.ID,
				Kind:      runtime.KindPodman,
				State:     runtime.NewRuntimeState(runtime.StateStopped, 0, "container missing"),
				Action:    "missing",
				Detail:    "managed container not found in podman ps",
			})
			continue
		}

		st := mapPSState(entry)
		action := "none"
		switch st.State() {
		case runtime.StateStopped:
			action = "mark_stopped"
		case runtime.StatePaused:
			action = "mark_paused"
		case runtime.StateUnknown:
			action = "investigate"
		}
		events = append(events, runtime.ReconcileEvent{
			SandboxID: inst.ID,
			Kind:      runtime.KindPodman,
			State:     st,
			Action:    action,
			Detail:    st.Detail,
		})
	}

	orphanIDs := make([]string, 0)
	for sbID := range liveByID {
		if _, ok := knownIDs[sbID]; !ok {
			orphanIDs = append(orphanIDs, sbID)
		}
	}
	sort.Strings(orphanIDs)

	for _, sbID := range orphanIDs {
		entry := liveByID[sbID]
		st := mapPSState(entry)
		events = append(events, runtime.ReconcileEvent{
			SandboxID: sbID,
			Kind:      runtime.KindPodman,
			State:     st,
			Action:    "orphan",
			Detail:    fmt.Sprintf("managed container %s not in known sandbox set", firstNonEmpty(entry.ID, ContainerName(sbID))),
		})
	}

	return events, nil
}

// Exec runs a command inside a Compute-managed container via `podman exec`.
func (d *Driver) Exec(ctx context.Context, inst *runtime.SandboxInstance, req runtime.ExecRequest) (runtime.ExecResult, error) {
	if err := ctx.Err(); err != nil {
		return runtime.ExecResult{}, err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	if len(req.Command) == 0 {
		return runtime.ExecResult{}, fmt.Errorf("%w: exec command must not be empty", runtime.ErrInvalidSpec)
	}
	if err := validateWorkDir(req.WorkDir); err != nil {
		return runtime.ExecResult{}, err
	}
	if err := validateUser(req.User); err != nil {
		return runtime.ExecResult{}, err
	}
	if err := validateEnv(req.Env); err != nil {
		return runtime.ExecResult{}, err
	}

	if _, err := d.requireManaged(ctx, inst, ref); err != nil {
		return runtime.ExecResult{}, err
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	args := []string{"exec"}
	var stdin io.Reader
	if len(req.Stdin) > 0 {
		args = append(args, "-i")
		stdin = bytes.NewReader(req.Stdin)
	}
	if strings.TrimSpace(req.User) != "" {
		args = append(args, "-u", strings.TrimSpace(req.User))
	}
	if req.WorkDir != "" {
		args = append(args, "-w", req.WorkDir)
	}
	for _, k := range sortedKeys(req.Env) {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, req.Env[k]))
	}
	args = append(args, ref)
	args = append(args, req.Command...)

	start := time.Now()
	res, runErr := d.cfg.Runner.Run(execCtx, CommandSpec{
		Name:  d.cfg.PodmanBin,
		Args:  args,
		Stdin: stdin,
	})
	dur := time.Since(start)
	if runErr != nil {
		return runtime.ExecResult{
			ExitCode: res.ExitCode,
			Stdout:   res.Stdout,
			Stderr:   res.Stderr,
			Duration: dur,
		}, fmt.Errorf("podman exec in %q: %w", ref, runErr)
	}
	return runtime.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		Duration: dur,
	}, nil
}

// OpenConsole opens an interactive stream to a Compute-managed container using
// `podman exec -it <container> /bin/sh` (or `podman attach <container>` when
// inst.Metadata["console_mode"] == "attach").
func (d *Driver) OpenConsole(ctx context.Context, inst *runtime.SandboxInstance, opts runtime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return nil, err
	}
	if _, err := d.requireManaged(ctx, inst, ref); err != nil {
		return nil, err
	}

	var args []string
	if strings.EqualFold(strings.TrimSpace(inst.Metadata[metaConsoleMode]), "attach") {
		args = []string{"attach", ref}
	} else {
		args = []string{"exec", "-it", ref, defaultConsoleShell}
	}
	rows := opts.Rows
	cols := opts.Cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	stream, err := d.cfg.Runner.StartInteractive(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: args,
		PTY:  true,
		Rows: rows,
		Cols: cols,
	})
	if err != nil {
		return nil, fmt.Errorf("open console for container %q: %w", ref, err)
	}
	return stream, nil
}

// ExportTemplate commits a stopped Compute-managed container to an image and saves
// it as an archive, returning the file path, size, and SHA-256 digest.
func (d *Driver) ExportTemplate(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.ExportDest) (runtime.ExportResult, error) {
	if err := ctx.Err(); err != nil {
		return runtime.ExportResult{}, err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return runtime.ExportResult{}, err
	}
	outPath := strings.TrimSpace(dest.OutputPath)
	if outPath == "" || strings.ContainsRune(outPath, '\x00') {
		return runtime.ExportResult{}, fmt.Errorf("%w: invalid export output_path", runtime.ErrInvalidSpec)
	}

	info, err := d.requireManaged(ctx, inst, ref)
	if err != nil {
		return runtime.ExportResult{}, err
	}
	st := mapInspectState(info)
	if st.Running || st.Paused {
		return runtime.ExportResult{}, fmt.Errorf("%w: cannot export container %q while state is %s; stop it first", runtime.ErrInvalidSpec, ref, st.State())
	}

	imageName := strings.TrimSpace(dest.Name)
	if imageName == "" {
		imageName = fmt.Sprintf("compute-template/%s:latest", sanitizeTemplateName(inst.ID))
	}
	if err := validateImageRef(imageName); err != nil {
		return runtime.ExportResult{}, err
	}

	commitRes, commitErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"commit", ref, imageName},
	})
	if commitErr != nil || commitRes.ExitCode != 0 {
		return runtime.ExportResult{}, fmt.Errorf("commit container %q: %s", ref, commandFailureDetail(commitRes, commitErr))
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return runtime.ExportResult{}, fmt.Errorf("create export dir: %w", err)
	}

	format := strings.TrimSpace(dest.Format)
	saveArgs := []string{"save", "-o", outPath}
	if format != "" {
		if strings.HasPrefix(format, "-") || strings.ContainsAny(format, "\x00\n\r \t") {
			return runtime.ExportResult{}, fmt.Errorf("%w: invalid export format %q", runtime.ErrInvalidSpec, format)
		}
		saveArgs = append(saveArgs, "--format", format)
	} else {
		format = defaultExportFormat
	}
	saveArgs = append(saveArgs, imageName)

	saveRes, saveErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: saveArgs,
	})
	if saveErr != nil || saveRes.ExitCode != 0 {
		return runtime.ExportResult{}, fmt.Errorf("save image %q to %q: %s", imageName, outPath, commandFailureDetail(saveRes, saveErr))
	}

	sizeBytes, digest, err := fileSizeAndSHA256(outPath)
	if err != nil {
		return runtime.ExportResult{}, fmt.Errorf("hash exported archive %q: %w", outPath, err)
	}

	return runtime.ExportResult{
		Path:      outPath,
		Digest:    digest,
		SizeBytes: sizeBytes,
		Format:    format,
	}, nil
}

// Suspend freezes a running Compute-managed container via `podman pause`.
func (d *Driver) Suspend(ctx context.Context, inst *runtime.SandboxInstance, _ runtime.SuspendDest) (runtime.SuspendResult, error) {
	if err := ctx.Err(); err != nil {
		return runtime.SuspendResult{}, err
	}
	ref, err := resolveContainerRef(inst)
	if err != nil {
		return runtime.SuspendResult{}, err
	}
	info, err := d.requireManaged(ctx, inst, ref)
	if err != nil {
		return runtime.SuspendResult{}, err
	}
	st := mapInspectState(info)
	if st.Paused {
		return runtime.SuspendResult{}, nil
	}
	if !st.Running {
		return runtime.SuspendResult{}, fmt.Errorf("%w: cannot pause container %q in state %s", runtime.ErrInvalidSpec, ref, st.State())
	}
	res, runErr := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"pause", ref},
	})
	if runErr != nil || res.ExitCode != 0 {
		return runtime.SuspendResult{}, fmt.Errorf("pause container %q: %s", ref, commandFailureDetail(res, runErr))
	}
	return runtime.SuspendResult{}, nil
}

// Resume unfreezes a paused Compute-managed container via `podman unpause`.
func (d *Driver) Resume(ctx context.Context, spec runtime.SandboxSpec, _ runtime.SuspendDest, _ *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if err := ctx.Err(); err != nil {
		return runtime.RuntimeHandle{}, err
	}
	if err := validateSandboxID(spec.ID); err != nil {
		return runtime.RuntimeHandle{}, err
	}
	ref := ContainerName(spec.ID)
	info, err := d.requireManaged(ctx, &runtime.SandboxInstance{ID: spec.ID, Kind: runtime.KindPodman}, ref)
	if err != nil {
		return runtime.RuntimeHandle{}, err
	}
	st := mapInspectState(info)
	if !st.Paused && !st.Running {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: cannot resume container %q from state %s", runtime.ErrInvalidSpec, ref, st.State())
	}
	if st.Paused {
		res, runErr := d.cfg.Runner.Run(ctx, CommandSpec{
			Name: d.cfg.PodmanBin,
			Args: []string{"unpause", ref},
		})
		if runErr != nil || res.ExitCode != 0 {
			return runtime.RuntimeHandle{}, fmt.Errorf("unpause container %q: %s", ref, commandFailureDetail(res, runErr))
		}
		if refreshed, iErr := d.inspectContainer(ctx, ref); iErr == nil {
			info = refreshed
		}
	}
	rtID := strings.TrimSpace(info.ID)
	if rtID == "" {
		rtID = ref
	}
	return runtime.RuntimeHandle{
		RuntimeID:   rtID,
		PID:         info.State.Pid,
		ConsolePath: ref,
	}, nil
}

func (d *Driver) requireManaged(ctx context.Context, inst *runtime.SandboxInstance, ref string) (podmanInspectEntry, error) {
	info, err := d.inspectContainer(ctx, ref)
	if err != nil {
		return podmanInspectEntry{}, err
	}
	if info.Config.Labels[LabelManaged] != "true" {
		return podmanInspectEntry{}, fmt.Errorf("refusing to operate on unmanaged container %q: missing %s=true label", ref, LabelManaged)
	}
	if lblID := strings.TrimSpace(info.Config.Labels[LabelSandboxID]); lblID != "" && strings.TrimSpace(inst.ID) != "" && lblID != strings.TrimSpace(inst.ID) {
		return podmanInspectEntry{}, fmt.Errorf("refusing to operate on container %q: %s=%q does not match sandbox %q", ref, LabelSandboxID, lblID, inst.ID)
	}
	return info, nil
}

func (d *Driver) inspectContainer(ctx context.Context, ref string) (podmanInspectEntry, error) {
	res, err := d.cfg.Runner.Run(ctx, CommandSpec{
		Name: d.cfg.PodmanBin,
		Args: []string{"inspect", "--format", "json", ref},
	})
	if err != nil {
		return podmanInspectEntry{}, fmt.Errorf("inspect container %q: %w", ref, err)
	}
	if res.ExitCode != 0 {
		stderr := strings.ToLower(string(res.Stderr))
		if strings.Contains(stderr, "no such container") ||
			strings.Contains(stderr, "no container with name or id") ||
			strings.Contains(stderr, "not found") {
			return podmanInspectEntry{}, fmt.Errorf("%w: container %q", runtime.ErrNotFound, ref)
		}
		return podmanInspectEntry{}, fmt.Errorf("inspect container %q failed (exit %d): %s", ref, res.ExitCode, strings.TrimSpace(string(res.Stderr)))
	}

	var entries []podmanInspectEntry
	if jErr := json.Unmarshal(bytes.TrimSpace(res.Stdout), &entries); jErr != nil {
		return podmanInspectEntry{}, fmt.Errorf("parse podman inspect json for %q: %w", ref, jErr)
	}
	if len(entries) == 0 {
		return podmanInspectEntry{}, fmt.Errorf("%w: container %q", runtime.ErrNotFound, ref)
	}
	return entries[0], nil
}

func unmarshalRuntimeConfig(raw string) (RuntimeConfig, error) {
	var rc RuntimeConfig
	// Normalize string cmd/entrypoint (e.g. from CLI `--cmd`) into []string cleanly.
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rawMap); err != nil {
		return RuntimeConfig{}, fmt.Errorf("%w: invalid runtime_config JSON: %v", runtime.ErrInvalidSpec, err)
	}
	for _, field := range []string{"cmd", "entrypoint"} {
		if val, ok := rawMap[field]; ok {
			var asStr string
			if json.Unmarshal(val, &asStr) == nil {
				asStr = strings.TrimSpace(asStr)
				if asStr == "" {
					delete(rawMap, field)
				} else if field == "cmd" {
					encoded, _ := json.Marshal([]string{"/bin/sh", "-c", asStr})
					rawMap[field] = encoded
				} else {
					encoded, _ := json.Marshal([]string{asStr})
					rawMap[field] = encoded
				}
			}
		}
	}
	normalized, err := json.Marshal(rawMap)
	if err != nil {
		return RuntimeConfig{}, fmt.Errorf("%w: invalid runtime_config JSON: %v", runtime.ErrInvalidSpec, err)
	}
	if err := json.Unmarshal(normalized, &rc); err != nil {
		return RuntimeConfig{}, fmt.Errorf("%w: invalid runtime_config JSON: %v", runtime.ErrInvalidSpec, err)
	}
	return rc, nil
}

func (d *Driver) parseAndValidateRuntimeConfig(spec runtime.SandboxSpec) (RuntimeConfig, error) {
	var rc RuntimeConfig
	if raw := strings.TrimSpace(spec.Metadata[metaRuntimeConfig]); raw != "" {
		parsedRC, err := unmarshalRuntimeConfig(raw)
		if err != nil {
			return RuntimeConfig{}, err
		}
		rc = parsedRC
	}

	if len(rc.Cmd) == 0 && len(spec.Command) > 0 {
		rc.Cmd = append([]string(nil), spec.Command...)
	}
	if rc.WorkDir == "" && strings.TrimSpace(spec.WorkDir) != "" {
		rc.WorkDir = strings.TrimSpace(spec.WorkDir)
	}
	if len(spec.Env) > 0 {
		merged := make(map[string]string, len(spec.Env)+len(rc.Env))
		for k, v := range spec.Env {
			merged[k] = v
		}
		for k, v := range rc.Env {
			merged[k] = v
		}
		rc.Env = merged
	}
	if rc.StorageSizeMB <= 0 && spec.DiskSizeMB > 0 {
		rc.StorageSizeMB = spec.DiskSizeMB
	}
	if rc.ConsoleMode == "" && spec.Metadata[metaConsoleMode] != "" {
		rc.ConsoleMode = strings.TrimSpace(spec.Metadata[metaConsoleMode])
	}

	if err := d.validateRuntimeConfig(&rc); err != nil {
		return RuntimeConfig{}, err
	}
	return rc, nil
}

func (d *Driver) validateRuntimeConfig(rc *RuntimeConfig) error {
	if rc.Privileged && !d.cfg.AllowPrivileged {
		return fmt.Errorf("%w: privileged containers are disabled", runtime.ErrInvalidSpec)
	}
	rc.PullPolicy = strings.ToLower(strings.TrimSpace(rc.PullPolicy))
	switch rc.PullPolicy {
	case "", "always", "missing", "never":
	default:
		return fmt.Errorf("%w: invalid pull_policy %q (must be always, missing, or never)", runtime.ErrInvalidSpec, rc.PullPolicy)
	}
	if rc.PidsLimit < 0 {
		return fmt.Errorf("%w: pids_limit must be >= 0, got %d", runtime.ErrInvalidSpec, rc.PidsLimit)
	}
	if rc.StorageSizeMB < 0 {
		return fmt.Errorf("%w: storage_size_mb must be >= 0, got %d", runtime.ErrInvalidSpec, rc.StorageSizeMB)
	}
	if err := validateWorkDir(rc.WorkDir); err != nil {
		return err
	}
	if err := validateUser(rc.User); err != nil {
		return err
	}
	if err := validateEnv(rc.Env); err != nil {
		return err
	}
	for _, m := range rc.Mounts {
		if err := validateMount(m); err != nil {
			return err
		}
	}
	for _, arg := range rc.Entrypoint {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("%w: entrypoint argument contains NUL byte", runtime.ErrInvalidSpec)
		}
	}
	for _, arg := range rc.Cmd {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("%w: cmd argument contains NUL byte", runtime.ErrInvalidSpec)
		}
	}
	return nil
}

func validateSandboxID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: sandbox id must not be empty", runtime.ErrInvalidSpec)
	}
	if !sandboxIDRe.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("%w: invalid sandbox id %q", runtime.ErrInvalidSpec, id)
	}
	return nil
}

func validateImageRef(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return fmt.Errorf("%w: image reference must not be empty", runtime.ErrInvalidSpec)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: image reference %q must not start with '-'", runtime.ErrInvalidSpec, ref)
	}
	for _, r := range ref {
		if r < 0x21 || r == 0x7f {
			return fmt.Errorf("%w: image reference %q contains whitespace or control characters", runtime.ErrInvalidSpec, ref)
		}
		switch r {
		case ';', '|', '&', '`', '$', '(', ')', '<', '>', '\'', '"', '\\', '*', '?', '{', '}', '[', ']':
			return fmt.Errorf("%w: image reference %q contains forbidden shell metacharacter %q", runtime.ErrInvalidSpec, ref, r)
		}
	}
	return nil
}

func validateWorkDir(wd string) error {
	if wd == "" {
		return nil
	}
	if strings.HasPrefix(wd, "-") {
		return fmt.Errorf("%w: workdir %q must not start with '-'", runtime.ErrInvalidSpec, wd)
	}
	if strings.ContainsAny(wd, "\x00\n\r") {
		return fmt.Errorf("%w: workdir contains invalid control character", runtime.ErrInvalidSpec)
	}
	if !filepath.IsAbs(wd) {
		return fmt.Errorf("%w: workdir %q must be an absolute path", runtime.ErrInvalidSpec, wd)
	}
	return nil
}

func validateUser(user string) error {
	if user == "" {
		return nil
	}
	if strings.HasPrefix(user, "-") || strings.ContainsAny(user, " \t\n\r\x00;") {
		return fmt.Errorf("%w: invalid user %q", runtime.ErrInvalidSpec, user)
	}
	return nil
}

func validateEnv(env map[string]string) error {
	for k, v := range env {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("%w: invalid environment variable key %q", runtime.ErrInvalidSpec, k)
		}
		if strings.ContainsRune(v, '\x00') {
			return fmt.Errorf("%w: environment variable %q value contains NUL byte", runtime.ErrInvalidSpec, k)
		}
	}
	return nil
}

func validateMount(m MountSpec) error {
	if strings.TrimSpace(m.Source) == "" || strings.TrimSpace(m.Target) == "" {
		return fmt.Errorf("%w: mount source and target must not be empty", runtime.ErrInvalidSpec)
	}
	if !filepath.IsAbs(m.Source) || !filepath.IsAbs(m.Target) {
		return fmt.Errorf("%w: mount source and target must be absolute paths", runtime.ErrInvalidSpec)
	}
	if strings.ContainsAny(m.Source, ",\x00\n\r") || strings.ContainsAny(m.Target, ",\x00\n\r") {
		return fmt.Errorf("%w: mount path contains forbidden character", runtime.ErrInvalidSpec)
	}
	return nil
}

func resolveContainerRef(inst *runtime.SandboxInstance) (string, error) {
	if inst == nil {
		return "", fmt.Errorf("%w: sandbox instance is nil", runtime.ErrInvalidSpec)
	}
	if rid := strings.TrimSpace(inst.Handle.RuntimeID); rid != "" {
		if strings.HasPrefix(rid, "-") || strings.ContainsAny(rid, " \t\n\r\x00") {
			return "", fmt.Errorf("%w: invalid runtime_id %q", runtime.ErrInvalidSpec, rid)
		}
		return rid, nil
	}
	if err := validateSandboxID(inst.ID); err != nil {
		return "", err
	}
	return ContainerName(inst.ID), nil
}

func mapInspectState(info podmanInspectEntry) runtime.RuntimeState {
	status := strings.ToLower(strings.TrimSpace(info.State.Status))
	switch {
	case info.State.Paused || status == "paused":
		return runtime.NewRuntimeState(runtime.StatePaused, info.State.Pid, firstNonEmpty(info.State.Status, "paused"))
	case info.State.Running || status == "running":
		return runtime.NewRuntimeState(runtime.StateRunning, info.State.Pid, firstNonEmpty(info.State.Status, "running"))
	case status == "exited" || status == "stopped" || status == "created" || status == "dead" || status == "removing":
		return runtime.NewRuntimeState(runtime.StateStopped, info.State.Pid, info.State.Status)
	default:
		return runtime.NewRuntimeState(runtime.StateUnknown, info.State.Pid, firstNonEmpty(info.State.Status, "unknown"))
	}
}

func mapPSState(entry podmanPSEntry) runtime.RuntimeState {
	state := strings.ToLower(strings.TrimSpace(entry.State))
	detail := firstNonEmpty(entry.Status, entry.State)
	switch state {
	case "running":
		return runtime.NewRuntimeState(runtime.StateRunning, entry.Pid, detail)
	case "paused":
		return runtime.NewRuntimeState(runtime.StatePaused, entry.Pid, detail)
	case "exited", "stopped", "created", "dead", "removing":
		return runtime.NewRuntimeState(runtime.StateStopped, entry.Pid, detail)
	default:
		return runtime.NewRuntimeState(runtime.StateUnknown, entry.Pid, firstNonEmpty(detail, "unknown"))
	}
}

func sandboxIDFromNames(names []string) string {
	for _, n := range names {
		n = strings.TrimPrefix(strings.TrimSpace(n), "/")
		if strings.HasPrefix(n, NetNSPrefix) {
			return strings.TrimPrefix(n, NetNSPrefix)
		}
	}
	return ""
}

func sanitizeHostname(raw string) string {
	h := hostnameRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(raw)), "-")
	h = strings.Trim(h, "-")
	if len(h) > 63 {
		h = strings.Trim(h[:63], "-")
	}
	return h
}

func sanitizeTemplateName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, s)
	s = strings.Trim(s, "-.")
	if s == "" {
		return "sandbox"
	}
	return s
}

func fileSizeAndSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func commandFailureDetail(res CommandResult, err error) string {
	if err != nil {
		if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
			return fmt.Sprintf("%v: %s", err, msg)
		}
		return err.Error()
	}
	msg := strings.TrimSpace(string(res.Stderr))
	if msg == "" {
		msg = strings.TrimSpace(string(res.Stdout))
	}
	if msg == "" {
		return fmt.Sprintf("exit code %d", res.ExitCode)
	}
	return fmt.Sprintf("exit code %d: %s", res.ExitCode, msg)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func sortedKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseIntMeta(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return n
}

func parseInt64Meta(s string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

type podmanInfoJSON struct {
	Host struct {
		CgroupManager string `json:"cgroupManager"`
		Security      struct {
			Rootless bool `json:"rootless"`
		} `json:"security"`
	} `json:"host"`
	Store struct {
		GraphRoot string `json:"graphRoot"`
	} `json:"store"`
}

type podmanInspectEntry struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status  string `json:"status"`
		Running bool   `json:"running"`
		Paused  bool   `json:"paused"`
		Pid     int    `json:"pid"`
	} `json:"state"`
	Config struct {
		Labels map[string]string `json:"labels"`
	} `json:"config"`
}

type podmanPSEntry struct {
	ID     string            `json:"id"`
	Names  []string          `json:"names"`
	State  string            `json:"state"`
	Status string            `json:"status"`
	Pid    int               `json:"pid"`
	Labels map[string]string `json:"labels"`
}

type execCommandRunner struct{}

func newExecCommandRunner() CommandRunner {
	return &execCommandRunner{}
}

func (r *execCommandRunner) Run(ctx context.Context, spec CommandSpec) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = spec.Stdin
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir

	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			res.ExitCode = -1
			return res, ctxErr
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		res.ExitCode = -1
		return res, err
	}
	return res, nil
}

func (r *execCommandRunner) StartInteractive(ctx context.Context, spec CommandSpec) (io.ReadWriteCloser, error) {
	if spec.PTY {
		if stream, err := startInteractivePTY(ctx, spec); err == nil {
			return stream, nil
		}
	}

	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	cmd.Env = spec.Env
	cmd.Dir = spec.Dir

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
		_ = pw.Close()
	}()

	return &interactiveStream{
		cmd:   cmd,
		stdin: stdin,
		out:   pr,
		done:  done,
	}, nil
}

type interactiveStream struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   io.ReadCloser
	done  <-chan struct{}
	once  sync.Once
}

func (s *interactiveStream) Read(p []byte) (int, error) {
	return s.out.Read(p)
}

func (s *interactiveStream) Write(p []byte) (int, error) {
	return s.stdin.Write(p)
}

func (s *interactiveStream) Close() error {
	var closeErr error
	s.once.Do(func() {
		_ = s.stdin.Close()
		if s.cmd.Process != nil {
			_ = s.cmd.Process.Kill()
		}
		<-s.done
		closeErr = s.out.Close()
	})
	return closeErr
}
