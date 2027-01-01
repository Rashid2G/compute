// Package podman implements cri.Runtime backed by rootful Podman CLI invocations
// (strict argv slices, zero shell interpolation), --network none + CNI veth netns
// attachment, XFS pquota-gated disk quotas, and PTY-capable podman exec.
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
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/isolation"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	LabelManaged   = "compute.managed"
	LabelSandboxID = "compute.sandbox_id"

	// DefaultImageRef is the fully-qualified default container image for Podman
	// sandboxes when no image_ref is specified.
	DefaultImageRef = "docker.io/library/alpine:3.20"

	defaultPodmanBin    = "podman"
	defaultStorageDir   = "/var/lib/containers/storage"
	defaultPidsLimit    = 512
	defaultStopTimeout  = 10 * time.Second
	defaultProbeTimeout = 3 * time.Second
	defaultWaitDelay    = 250 * time.Millisecond
	maxRunnerOutputSize = 16 * 1024 * 1024
)

var (
	envKeyRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	imageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,511}$`)
	volumeIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

// CommandResult captures stdout, stderr, and exit status from a CLI execution.
type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// CommandRunner abstracts subprocess execution for unit testing without a live Podman daemon.
type CommandRunner interface {
	Run(ctx context.Context, bin string, args []string, stdin io.Reader) (CommandResult, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(ctx context.Context, bin string, args []string, stdin io.Reader) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// Kill the entire process group on cancellation/timeout and bound pipe draining
	// so descendant processes (e.g. rootless podman's catatonit) cannot hold
	// stdout/stderr open and stall cmd.Run past the deadline.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = defaultWaitDelay
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout := &limitedBuffer{limit: maxRunnerOutputSize}
	stderr := &limitedBuffer{limit: maxRunnerOutputSize}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.Bytes(),
		Stderr: stderr.Bytes(),
	}
	if err != nil {
		if ctx.Err() != nil {
			res.ExitCode = -1
			return res, ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			return res, nil
		}
		return res, err
	}
	return res, nil
}

// CreateArgsOptions controls Podman `create` / `run` argument building.
type CreateArgsOptions struct {
	SupportsDiskQuota bool
	SELinuxRelabel    bool
	DefaultPidsLimit  int
	CgroupParent      string
}

// LoopMounter abstracts loop-mounting disk image files (e.g. local-ext4 CSI volumes)
// into host directories so Podman containers can bind-mount them as directories.
type LoopMounter interface {
	MountLoop(ctx context.Context, imagePath, targetDir string, readOnly bool) error
	Unmount(ctx context.Context, targetDir string) error
}

type runnerLoopMounter struct {
	runner CommandRunner
}

func (m runnerLoopMounter) MountLoop(ctx context.Context, imagePath, targetDir string, readOnly bool) error {
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("mkdir loop mount target %s: %w", targetDir, err)
	}
	opts := "loop"
	if readOnly {
		opts = "loop,ro"
	}
	res, err := m.runner.Run(ctx, "mount", []string{"-o", opts, imagePath, targetDir}, nil)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("mount -o %s %s %s failed: %s", opts, imagePath, targetDir, cmdErrDetail(res, err))
	}
	return nil
}

func (m runnerLoopMounter) Unmount(ctx context.Context, targetDir string) error {
	res, err := m.runner.Run(ctx, "umount", []string{targetDir}, nil)
	if err != nil || res.ExitCode != 0 {
		detail := strings.ToLower(cmdErrDetail(res, err))
		if strings.Contains(detail, "not mounted") || strings.Contains(detail, "no mount point") {
			return nil
		}
		return fmt.Errorf("umount %s failed: %s", targetDir, cmdErrDetail(res, err))
	}
	return nil
}

// Config configures the Podman cri.Runtime driver.
type Config struct {
	BinaryPath       string
	StateDir         string
	StorageDir       string
	CgroupParent     string
	DefaultPidsLimit int
	StopTimeout      time.Duration

	// Optional hooks for unit testing.
	Runner             CommandRunner
	NetNS              NetNSAttacher
	Mounter            LoopMounter
	ProbePQuotaFn      func(storageDir string) bool
	SELinuxEnforcingFn func() bool
	StartInteractive   func(ctx context.Context, bin string, args []string, rows, cols uint16) (PTYStream, error)
}

// Driver implements cri.Runtime for Podman containers.
type Driver struct {
	cfg Config

	mu              sync.RWMutex
	probedDiskQuota bool
	diskQuotaOK     bool
	mounted         map[string]bool
	sbLocks         map[string]*sync.Mutex
}

var _ cri.Runtime = (*Driver)(nil)

// NewDriver constructs a Podman cri.Runtime driver with sensible defaults.
func NewDriver(cfg Config) *Driver {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = defaultPodmanBin
	}
	if strings.TrimSpace(cfg.StorageDir) == "" {
		cfg.StorageDir = defaultStorageDir
	}
	if cfg.DefaultPidsLimit <= 0 {
		cfg.DefaultPidsLimit = defaultPidsLimit
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	if cfg.Runner == nil {
		cfg.Runner = execCommandRunner{}
	}
	if cfg.NetNS == nil {
		cfg.NetNS = NewNetNSAttacher()
	}
	if cfg.Mounter == nil {
		cfg.Mounter = runnerLoopMounter{runner: cfg.Runner}
	}
	if cfg.ProbePQuotaFn == nil {
		cfg.ProbePQuotaFn = isolation.ProbeXFSPQuota
	}
	if cfg.SELinuxEnforcingFn == nil {
		cfg.SELinuxEnforcingFn = SELinuxEnforcing
	}
	if cfg.StartInteractive == nil {
		cfg.StartInteractive = startInteractivePTY
	}
	return &Driver{
		cfg:     cfg,
		mounted: make(map[string]bool),
		sbLocks: make(map[string]*sync.Mutex),
	}
}

func (d *Driver) lockSandbox(sandboxID string) func() {
	d.mu.Lock()
	m, ok := d.sbLocks[sandboxID]
	if !ok {
		m = &sync.Mutex{}
		d.sbLocks[sandboxID] = m
	}
	d.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// SELinuxEnforcing reports whether the host has SELinux enabled in enforcing mode.
func SELinuxEnforcing() bool {
	data, err := os.ReadFile("/sys/fs/selinux/enforce")
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) == "1"
}

// Kind returns model.RuntimePodman.
func (d *Driver) Kind() model.RuntimeKind {
	return model.RuntimePodman
}

// ContainerName returns the deterministic Podman container name for sandboxID.
func ContainerName(sandboxID string) string {
	return "cmp-" + strings.TrimSpace(sandboxID)
}

// HostVethName returns a deterministic <=15-char Linux veth interface name for sandboxID.
// Matches cni.VethName exactly.
func HostVethName(sandboxID string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(sandboxID)))
	return "cmpveth-" + hex.EncodeToString(h[:])[:7]
}

// Capabilities probes Podman availability, storage graphroot, and XFS pquota support.
// Podman supports RAM-resident Pause/Resume (`podman pause`/`unpause`) but not
// disk+memory Hibernate by default.
func (d *Driver) Capabilities(ctx context.Context) model.RuntimeCapability {
	caps := model.RuntimeCapability{
		Name:              model.RuntimePodman,
		SupportsPause:     true,
		SupportsHibernate: false,
		SupportsDiskQuota: false,
		SupportsSnapshots: false,
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	verRes, err := d.cfg.Runner.Run(probeCtx, d.cfg.BinaryPath, []string{"--version"}, nil)
	if err != nil || verRes.ExitCode != 0 {
		caps.Details = fmt.Sprintf("podman binary %q unavailable", d.cfg.BinaryPath)
		return caps
	}
	caps.Version = firstLine(string(verRes.Stdout))

	storageDir := d.cfg.StorageDir
	infoRes, infoErr := d.cfg.Runner.Run(probeCtx, d.cfg.BinaryPath, []string{"info", "--format", "json"}, nil)
	if infoErr == nil && infoRes.ExitCode == 0 && len(bytes.TrimSpace(infoRes.Stdout)) > 0 {
		var info struct {
			Store struct {
				GraphRoot string `json:"graphRoot"`
			} `json:"store"`
		}
		if json.Unmarshal(infoRes.Stdout, &info) == nil && strings.TrimSpace(info.Store.GraphRoot) != "" {
			storageDir = strings.TrimSpace(info.Store.GraphRoot)
		}
	}

	pquota := d.cfg.ProbePQuotaFn(storageDir)
	d.mu.Lock()
	d.probedDiskQuota = true
	d.diskQuotaOK = pquota
	d.mu.Unlock()

	caps.SupportsDiskQuota = pquota
	caps.Available = true
	return caps
}

// BuildCreateArgs builds the strict `podman create` argv slice without any shell interpolation.
func BuildCreateArgs(cfg cri.SandboxConfig, opts CreateArgsOptions) ([]string, error) {
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return nil, err
	}
	imageRef := strings.TrimSpace(cfg.ImageRef)
	if imageRef == "" {
		imageRef = DefaultImageRef
	}
	if err := validateImageRef(imageRef); err != nil {
		return nil, err
	}

	args := []string{
		"create",
		"--init",
		"--name", ContainerName(cfg.ID),
		"--label", fmt.Sprintf("%s=true", LabelManaged),
		"--label", fmt.Sprintf("%s=%s", LabelSandboxID, cfg.ID),
		"--network", "none",
	}

	if cp := strings.TrimSpace(opts.CgroupParent); cp != "" {
		args = append(args, "--cgroup-parent="+cp)
	}

	if len(cfg.Labels) > 0 {
		keys := sortedKeys(cfg.Labels)
		for _, k := range keys {
			if k == LabelManaged || k == LabelSandboxID {
				continue
			}
			args = append(args, "--label", fmt.Sprintf("%s=%s", k, cfg.Labels[k]))
		}
	}

	if cfg.Resources.MilliVCPU > 0 {
		cpus := float64(cfg.Resources.MilliVCPU) / 1000.0
		args = append(args, "--cpus", strconv.FormatFloat(cpus, 'f', -1, 64))
	}
	if cfg.Resources.MemoryMB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", cfg.Resources.MemoryMB))
	}

	pidsLimit := opts.DefaultPidsLimit
	if pidsLimit <= 0 {
		pidsLimit = defaultPidsLimit
	}
	args = append(args, "--pids-limit", strconv.Itoa(pidsLimit))

	// Only pass --storage-opt size=... when the host XFS pquota probe succeeded.
	if cfg.Resources.DiskMB > 0 && opts.SupportsDiskQuota {
		args = append(args, "--storage-opt", fmt.Sprintf("size=%dM", cfg.Resources.DiskMB))
	}

	if user := strings.TrimSpace(cfg.User); user != "" {
		if err := validateNoFlagOrControl("user", user); err != nil {
			return nil, err
		}
		args = append(args, "--user", user)
	}
	if wd := strings.TrimSpace(cfg.WorkDir); wd != "" {
		if err := validateNoFlagOrControl("workdir", wd); err != nil {
			return nil, err
		}
		args = append(args, "--workdir", wd)
	}
	if hostname := strings.TrimSpace(cfg.Name); hostname != "" {
		if err := validateNoFlagOrControl("hostname", hostname); err != nil {
			return nil, err
		}
		args = append(args, "--hostname", hostname)
	}

	// NOTE: Podman forbids --dns alongside --network none; DNS servers are
	// mounted via a read-only /etc/resolv.conf bind mount prepared in Create().

	for _, k := range sortedKeys(cfg.Env) {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("%w: invalid env key %q", cri.ErrInvalidConfig, k)
		}
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, cfg.Env[k]))
	}

	for _, vol := range cfg.Volumes {
		if strings.TrimSpace(vol.HostPath) == "" || strings.TrimSpace(vol.MountPath) == "" {
			return nil, fmt.Errorf("%w: volume host_path and mount_path are required", cri.ErrInvalidConfig)
		}
		if err := validateMountPath(vol.HostPath); err != nil {
			return nil, fmt.Errorf("%w: invalid volume host_path %q: %v", cri.ErrInvalidConfig, vol.HostPath, err)
		}
		if err := validateMountPath(vol.MountPath); err != nil {
			return nil, fmt.Errorf("%w: invalid volume mount_path %q: %v", cri.ErrInvalidConfig, vol.MountPath, err)
		}
		opt := fmt.Sprintf("type=bind,source=%s,target=%s", vol.HostPath, vol.MountPath)
		if vol.ReadOnly {
			opt += ",readonly"
		}
		if opts.SELinuxRelabel {
			opt += ",relabel=shared"
		}
		args = append(args, "--mount", opt)
	}

	if len(cfg.Cmd) > 0 {
		args = append(args, "--", imageRef)
		args = append(args, cfg.Cmd...)
	} else {
		args = append(args, "--entrypoint", "", "--", imageRef, "/bin/sleep", "infinity")
	}

	return args, nil
}

func validateImageRef(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || !imageRefRe.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("%w: invalid image_ref %q", cri.ErrInvalidConfig, ref)
	}
	return nil
}

func validateNoFlagOrControl(field, val string) error {
	if strings.HasPrefix(val, "-") || strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("%w: invalid %s %q", cri.ErrInvalidConfig, field, val)
	}
	return nil
}

func validateMountPath(p string) error {
	if strings.ContainsAny(p, ",\r\n\x00") {
		return errors.New("path must not contain commas or control characters")
	}
	return nil
}

func validateVolumeID(volID string) error {
	if volID == "" || !volumeIDRe.MatchString(volID) || strings.Contains(volID, "..") {
		return fmt.Errorf("%w: invalid volume id %q", cri.ErrInvalidConfig, volID)
	}
	return nil
}

// BuildExecArgs constructs the strict `podman exec` argv slice without shell interpolation.
func BuildExecArgs(containerID string, req cri.ExecSpec, interactive bool) ([]string, error) {
	if strings.TrimSpace(containerID) == "" || strings.HasPrefix(strings.TrimSpace(containerID), "-") {
		return nil, fmt.Errorf("%w: invalid container ID %q", cri.ErrInvalidConfig, containerID)
	}

	args := []string{"exec"}
	if interactive || len(req.Stdin) > 0 {
		args = append(args, "-i")
	}
	if req.TTY {
		args = append(args, "-t")
	}
	if user := strings.TrimSpace(req.User); user != "" {
		if err := validateNoFlagOrControl("user", user); err != nil {
			return nil, err
		}
		args = append(args, "--user", user)
	}
	if wd := strings.TrimSpace(req.WorkDir); wd != "" {
		if err := validateNoFlagOrControl("workdir", wd); err != nil {
			return nil, err
		}
		args = append(args, "--workdir", wd)
	}
	for _, k := range sortedKeys(req.Env) {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("%w: invalid env key %q", cri.ErrInvalidConfig, k)
		}
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, req.Env[k]))
	}

	args = append(args, containerID)

	if len(req.Cmd) > 0 {
		args = append(args, req.Cmd...)
	} else if strings.TrimSpace(req.Command) != "" {
		args = append(args, "/bin/sh", "-c", req.Command)
	} else {
		return nil, fmt.Errorf("%w: exec cmd or command is required", cri.ErrInvalidConfig)
	}

	return args, nil
}

// Create runs `podman create` and persists handle.json under <stateDir>/sandboxes/<id>/.
func (d *Driver) Create(ctx context.Context, cfg cri.SandboxConfig) (*cri.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return nil, err
	}
	stateDir, err := d.checkedStateDir(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	unlock := d.lockSandbox(cfg.ID)
	defer unlock()

	if _, err := cri.LoadHandle(stateDir, cfg.ID); err == nil {
		return nil, fmt.Errorf("%w: %s", cri.ErrAlreadyExists, cfg.ID)
	} else if !errors.Is(err, cri.ErrNotFound) {
		return nil, err
	}

	cfg.StateDir = stateDir
	if strings.TrimSpace(cfg.ImageRef) == "" {
		cfg.ImageRef = DefaultImageRef
	}

	// Support cached oci-tar artifacts passed via cfg.RootfsPath by loading the
	// OCI image tarball into Podman's local storage before `podman create`.
	if tarPath := strings.TrimSpace(cfg.RootfsPath); tarPath != "" {
		loadedRef, err := d.loadOCIArchive(ctx, tarPath)
		if err != nil {
			return nil, fmt.Errorf("podman load oci-tar %s for %s: %w", tarPath, cfg.ID, err)
		}
		if loadedRef != "" {
			cfg.ImageRef = loadedRef
		}
	}

	sbxDir, err := cri.SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	_, statDirErr := os.Stat(sbxDir)
	createdDir := errors.Is(statDirErr, os.ErrNotExist)

	// Keep an unmodified copy of cfg for launch.json so original ext4 image
	// paths survive Stop -> Start cycles without being overwritten by mount dirs.
	persistedCfg := cfg
	persistedCfg.Volumes = append([]cri.VolumeMount(nil), cfg.Volumes...)

	createCfg := cfg
	createCfg.Volumes = append([]cri.VolumeMount(nil), cfg.Volumes...)

	var mountedDirs []string
	var createdContainerID string
	cleanupOnErr := true
	defer func() {
		if !cleanupOnErr {
			return
		}
		bgCtx := context.WithoutCancel(ctx)
		if createdContainerID != "" {
			_, _ = d.cfg.Runner.Run(bgCtx, d.cfg.BinaryPath, []string{"rm", "-f", createdContainerID}, nil)
		}
		allUnmounted := true
		for _, mDir := range mountedDirs {
			if uErr := d.cfg.Mounter.Unmount(bgCtx, mDir); uErr != nil {
				allUnmounted = false
			} else {
				d.markMounted(mDir, false)
			}
		}
		if createdDir && allUnmounted {
			_ = os.RemoveAll(sbxDir)
		}
	}()

	if len(cfg.Network.DNS) > 0 && stateDir != "" {
		if err := os.MkdirAll(sbxDir, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir sandbox dir: %w", err)
		}
		var resolv strings.Builder
		for _, srv := range cfg.Network.DNS {
			s := strings.TrimSpace(srv)
			if s == "" {
				continue
			}
			if strings.ContainsAny(s, " \t\r\n\x00") {
				return nil, fmt.Errorf("%w: invalid DNS server %q", cri.ErrInvalidConfig, srv)
			}
			resolv.WriteString("nameserver ")
			resolv.WriteString(s)
			resolv.WriteByte('\n')
		}
		if resolv.Len() > 0 {
			resolvPath := filepath.Join(sbxDir, "resolv.conf")
			if err := os.WriteFile(resolvPath, []byte(resolv.String()), 0o644); err != nil {
				return nil, fmt.Errorf("write resolv.conf: %w", err)
			}
			createCfg.Volumes = append(createCfg.Volumes, cri.VolumeMount{
				HostPath:  resolvPath,
				MountPath: "/etc/resolv.conf",
				ReadOnly:  true,
			})
		}
	}

	// Loop-mount any regular disk-image files (e.g. local-ext4 CSI volumes)
	// into <stateDir>/sandboxes/<id>/mounts/<volID> so Podman bind-mounts a
	// real directory instead of a raw .ext4 file.
	if stateDir != "" && len(createCfg.Volumes) > 0 {
		seenVolIDs := make(map[string]bool)
		for i := range createCfg.Volumes {
			vol := &createCfg.Volumes[i]
			if !isLoopMountableImage(vol.HostPath, vol.FSType) {
				continue
			}
			volID := strings.TrimSpace(vol.ID)
			if volID == "" {
				volID = fmt.Sprintf("vol-%d", i)
			} else if err := validateVolumeID(volID); err != nil {
				return nil, err
			}
			if seenVolIDs[volID] {
				return nil, fmt.Errorf("%w: duplicate volume id %q", cri.ErrInvalidConfig, volID)
			}
			seenVolIDs[volID] = true

			mountDir := filepath.Join(sbxDir, "mounts", volID)
			if err := d.cfg.Mounter.MountLoop(ctx, vol.HostPath, mountDir, vol.ReadOnly); err != nil {
				return nil, fmt.Errorf("podman loop-mount volume %s for %s: %w", volID, cfg.ID, err)
			}
			d.markMounted(mountDir, true)
			mountedDirs = append(mountedDirs, mountDir)
			vol.HostPath = mountDir
		}
	}

	seLinux := false
	if d.cfg.SELinuxEnforcingFn != nil {
		seLinux = d.cfg.SELinuxEnforcingFn()
	}
	args, err := BuildCreateArgs(createCfg, CreateArgsOptions{
		SupportsDiskQuota: d.supportsDiskQuota(),
		SELinuxRelabel:    seLinux,
		DefaultPidsLimit:  d.cfg.DefaultPidsLimit,
		CgroupParent:      d.cfg.CgroupParent,
	})
	if err != nil {
		return nil, err
	}

	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, args, nil)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("podman create %s failed: %s", cfg.ID, cmdErrDetail(res, err))
	}

	containerID := strings.TrimSpace(string(res.Stdout))
	if containerID == "" {
		containerID = ContainerName(cfg.ID)
	}
	createdContainerID = containerID

	if err := cri.SaveSandboxConfig(stateDir, persistedCfg); err != nil {
		return nil, err
	}

	handle := &cri.Handle{
		SandboxID:   cfg.ID,
		Runtime:     model.RuntimePodman,
		ContainerID: containerID,
		StateDir:    stateDir,
		State:       string(cri.StateCreated),
		CreatedAt:   time.Now().UTC(),
	}
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return nil, err
	}
	cleanupOnErr = false
	return handle, nil
}

// loadOCIArchive runs `podman load -q -i <tarPath>` and extracts the loaded image reference.
func (d *Driver) loadOCIArchive(ctx context.Context, tarPath string) (string, error) {
	fi, err := os.Stat(tarPath)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return "", fmt.Errorf("%w: oci-tar path %q is a directory", cri.ErrInvalidConfig, tarPath)
	}
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"load", "-q", "-i", tarPath}, nil)
	if err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("podman load failed: %s", cmdErrDetail(res, err))
	}
	return parsePodmanLoadRef(string(res.Stdout)), nil
}

func parsePodmanLoadRef(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"Loaded image(s):", "Loaded image:", "Loaded image ID:"} {
			if strings.HasPrefix(line, prefix) {
				rest := strings.TrimSpace(strings.TrimPrefix(line, prefix))
				// Podman may list comma-separated refs; pick the first non-empty one.
				if parts := strings.Split(rest, ","); len(parts) > 0 {
					if ref := strings.TrimSpace(parts[0]); ref != "" {
						return ref
					}
				}
			}
		}
	}
	return ""
}

// Start remounts any loop volumes, starts the Podman container, and attaches the CNI veth.
func (d *Driver) Start(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	cfg, err := cri.LoadSandboxConfig(stateDir, sandboxID)
	if err != nil {
		return fmt.Errorf("podman load sandbox config %s: %w", sandboxID, err)
	}

	// Idempotently remount any loop-mounted ext4 volumes that were unmounted on Stop.
	var remountedDirs []string
	if stateDir != "" && len(cfg.Volumes) > 0 {
		sbxDir, err := cri.SandboxDir(stateDir, sandboxID)
		if err != nil {
			return err
		}
		for i, vol := range cfg.Volumes {
			if !isLoopMountableImage(vol.HostPath, vol.FSType) {
				continue
			}
			volID := strings.TrimSpace(vol.ID)
			if volID == "" {
				volID = fmt.Sprintf("vol-%d", i)
			} else if err := validateVolumeID(volID); err != nil {
				return err
			}
			mountDir := filepath.Join(sbxDir, "mounts", volID)
			if d.isMountActive(mountDir) {
				continue
			}
			if err := d.cfg.Mounter.MountLoop(ctx, vol.HostPath, mountDir, vol.ReadOnly); err != nil {
				for _, mDir := range remountedDirs {
					if uErr := d.cfg.Mounter.Unmount(context.WithoutCancel(ctx), mDir); uErr == nil {
						d.markMounted(mDir, false)
					}
				}
				return fmt.Errorf("podman remount volume %s for %s: %w", volID, sandboxID, err)
			}
			d.markMounted(mountDir, true)
			remountedDirs = append(remountedDirs, mountDir)
		}
	}

	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"start", handle.ContainerID}, nil)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("podman start %s failed: %s", sandboxID, cmdErrDetail(res, err))
	}

	pid, pidOK := d.inspectPID(ctx, handle.ContainerID)
	needsNetNS := strings.TrimSpace(cfg.Network.BridgeName) != "" && strings.TrimSpace(cfg.Network.IP) != ""
	if (!pidOK || pid <= 0) && needsNetNS {
		_, _ = d.cfg.Runner.Run(context.WithoutCancel(ctx), d.cfg.BinaryPath, []string{"stop", "-t", "1", handle.ContainerID}, nil)
		return fmt.Errorf("podman start %s: container PID unavailable for CNI netns attachment", sandboxID)
	}
	handle.PID = pid

	// Attach CNI veth pair into container netns so Podman shares nftables/WireGuard policy.
	// Only attach when both BridgeName and sandbox IP are known so cni.Manager.Reconcile()
	// hits its idempotency fast-path with zero flap or error.
	if needsNetNS && pid > 0 {
		netCfg := cfg.Network
		if strings.TrimSpace(netCfg.VethName) == "" {
			netCfg.VethName = HostVethName(sandboxID)
		}
		hostVeth, nErr := d.cfg.NetNS.AttachToPID(ctx, sandboxID, pid, netCfg)
		if nErr != nil {
			_, _ = d.cfg.Runner.Run(context.WithoutCancel(ctx), d.cfg.BinaryPath, []string{"stop", "-t", "1", handle.ContainerID}, nil)
			return fmt.Errorf("podman attach CNI veth for %s: %w", sandboxID, nErr)
		}
		handle.HostVeth = hostVeth
		handle.NetNSPath = fmt.Sprintf("/proc/%d/ns/net", pid)
	}

	handle.State = string(cri.StateRunning)
	handle.StartedAt = time.Now().UTC()
	return cri.SaveHandle(stateDir, handle)
}

// Stop stops the Podman container gracefully and detaches any host CNI veth.
func (d *Driver) Stop(ctx context.Context, sandboxID string, timeout time.Duration) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	if timeout <= 0 {
		timeout = d.cfg.StopTimeout
	}
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}

	secs := int(math.Ceil(timeout.Seconds()))
	if secs < 1 {
		secs = 1
	}
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"stop", "-t", strconv.Itoa(secs), handle.ContainerID}, nil)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("podman stop %s failed: %s", sandboxID, cmdErrDetail(res, err))
	}

	if handle.HostVeth != "" {
		_ = d.cfg.NetNS.Detach(ctx, handle.HostVeth)
	}
	if err := d.unmountSandboxMounts(ctx, stateDir, sandboxID); err != nil {
		return fmt.Errorf("podman stop %s: unmount volumes: %w", sandboxID, err)
	}
	handle.PID = 0
	handle.HostVeth = ""
	handle.NetNSPath = ""
	handle.State = string(cri.StateStopped)
	return cri.SaveHandle(stateDir, handle)
}

// Pause freezes container processes via `podman pause`.
func (d *Driver) Pause(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"pause", handle.ContainerID}, nil)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("podman pause %s failed: %s", sandboxID, cmdErrDetail(res, err))
	}
	handle.State = string(cri.StatePaused)
	return cri.SaveHandle(stateDir, handle)
}

// Resume thaws paused container processes via `podman unpause`.
func (d *Driver) Resume(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"unpause", handle.ContainerID}, nil)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("podman unpause %s failed: %s", sandboxID, cmdErrDetail(res, err))
	}
	handle.State = string(cri.StateRunning)
	return cri.SaveHandle(stateDir, handle)
}

// Hibernate is not supported by Podman containers (only RAM-resident Pause/Resume is supported).
func (d *Driver) Hibernate(_ context.Context, _ string, _ string) error {
	return fmt.Errorf("%w: podman does not support disk+memory hibernate", cri.ErrNotSupported)
}

// Restore is not supported by Podman containers.
func (d *Driver) Restore(_ context.Context, _ cri.SandboxConfig, _ string) (*cri.Handle, error) {
	return nil, fmt.Errorf("%w: podman does not support hibernate restore", cri.ErrNotSupported)
}

// Delete removes the container (`podman rm -f`), detaches CNI veth, unmounts loop volumes,
// and deletes node-local state ONLY after all loop mounts are cleanly unmounted.
func (d *Driver) Delete(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	containerID := ContainerName(sandboxID)
	hostVeth := HostVethName(sandboxID)

	if handle, err := cri.LoadHandle(stateDir, sandboxID); err == nil {
		if handle.Runtime != "" && handle.Runtime != model.RuntimePodman {
			return cri.ErrNotFound
		}
		if handle.ContainerID != "" {
			containerID = handle.ContainerID
		}
		if handle.HostVeth != "" {
			hostVeth = handle.HostVeth
		}
	}

	if containerID != "" {
		res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"rm", "-f", containerID}, nil)
		if err != nil || (res.ExitCode != 0 && !isPodmanNotFound(res)) {
			return fmt.Errorf("podman rm -f %s failed: %s", containerID, cmdErrDetail(res, err))
		}
	}
	if hostVeth != "" {
		_ = d.cfg.NetNS.Detach(ctx, hostVeth)
	}

	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}
	// CRITICAL: Never call os.RemoveAll(sbDir) if any loop mount failed to unmount,
	// or RemoveAll would traverse into the mounted persistent ext4 volume and wipe user data.
	if err := d.unmountSandboxMounts(ctx, stateDir, sandboxID); err != nil {
		return fmt.Errorf("podman delete %s: aborting directory removal because volume unmount failed: %w", sandboxID, err)
	}
	return os.RemoveAll(sbDir)
}

func (d *Driver) unmountSandboxMounts(ctx context.Context, stateDir, sandboxID string) error {
	if stateDir == "" || d.cfg.Mounter == nil {
		return nil
	}
	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}
	mountsDir := filepath.Join(sbDir, "mounts")
	entries, err := os.ReadDir(mountsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		target := filepath.Join(mountsDir, entry.Name())
		if err := d.cfg.Mounter.Unmount(ctx, target); err != nil {
			errs = append(errs, fmt.Errorf("unmount %s: %w", target, err))
			continue
		}
		d.markMounted(target, false)
	}
	return errors.Join(errs...)
}

func (d *Driver) markMounted(mountDir string, active bool) {
	clean := filepath.Clean(mountDir)
	d.mu.Lock()
	if active {
		d.mounted[clean] = true
	} else {
		delete(d.mounted, clean)
	}
	d.mu.Unlock()
}

func (d *Driver) isMountActive(mountDir string) bool {
	clean := filepath.Clean(mountDir)
	d.mu.RLock()
	active := d.mounted[clean]
	d.mu.RUnlock()
	if active {
		return true
	}
	return isPathMountedOnHost(clean)
}

func isPathMountedOnHost(target string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	clean := filepath.Clean(target)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 && filepath.Clean(fields[4]) == clean {
			return true
		}
	}
	return false
}

func isPodmanNotFound(res CommandResult) bool {
	detail := strings.ToLower(string(res.Stderr))
	return strings.Contains(detail, "no such container") ||
		strings.Contains(detail, "no container with name or id") ||
		strings.Contains(detail, "not found")
}

func isLoopMountableImage(hostPath, fsType string) bool {
	p := strings.TrimSpace(hostPath)
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return false
	}
	lower := strings.ToLower(p)
	if strings.HasSuffix(lower, ".ext4") || strings.HasSuffix(lower, ".img") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(fsType), "ext4")
}

// Status queries `podman inspect` to report live container state.
func (d *Driver) Status(ctx context.Context, sandboxID string) (cri.RuntimeStatus, error) {
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return cri.RuntimeStatus{}, err
	}
	if handle.Runtime != "" && handle.Runtime != model.RuntimePodman {
		return cri.RuntimeStatus{}, cri.ErrNotFound
	}
	st := cri.RuntimeStatus{
		SandboxID:   handle.SandboxID,
		Runtime:     model.RuntimePodman,
		PID:         handle.PID,
		ContainerID: handle.ContainerID,
		State:       cri.RuntimeState(handle.State),
		UpdatedAt:   time.Now().UTC(),
	}
	if !handle.StartedAt.IsZero() {
		t := handle.StartedAt
		st.StartedAt = &t
	}
	if liveState, pid, ok := d.inspectState(ctx, handle.ContainerID); ok {
		st.State = liveState
		st.PID = pid
	}
	return st, nil
}

// List enumerates all Podman sandboxes persisted under StateDir.
func (d *Driver) List(ctx context.Context) ([]cri.RuntimeStatus, error) {
	stateDir := d.resolveStateDir("")
	entries, err := os.ReadDir(filepath.Join(stateDir, "sandboxes"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []cri.RuntimeStatus
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		handle, err := cri.LoadHandle(stateDir, entry.Name())
		if err != nil || handle.Runtime != model.RuntimePodman {
			continue
		}
		if st, sErr := d.Status(ctx, entry.Name()); sErr == nil {
			out = append(out, st)
		}
	}
	return out, nil
}

// Exec runs a non-streaming command inside the container via `podman exec`, honoring User & binary I/O.
func (d *Driver) Exec(ctx context.Context, sandboxID string, req cri.ExecSpec) (*cri.ExecResult, error) {
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return nil, err
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	args, err := BuildExecArgs(handle.ContainerID, req, false)
	if err != nil {
		return nil, err
	}

	var stdin io.Reader
	if len(req.Stdin) > 0 {
		stdin = bytes.NewReader(req.Stdin)
	}
	start := time.Now()
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, args, stdin)
	if err != nil {
		return nil, err
	}
	return &cri.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   res.Stdout,
		Stderr:   res.Stderr,
		Duration: time.Since(start),
	}, nil
}

// ExecStream attaches stream to `podman exec` (using a PTY when req.TTY is true).
func (d *Driver) ExecStream(ctx context.Context, sandboxID string, req cri.ExecSpec, stream io.ReadWriteCloser) error {
	if stream == nil {
		return fmt.Errorf("%w: stream is required", cri.ErrInvalidConfig)
	}
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return err
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	args, err := BuildExecArgs(handle.ContainerID, req, true)
	if err != nil {
		return err
	}

	if req.TTY {
		ptyConn, err := d.cfg.StartInteractive(ctx, d.cfg.BinaryPath, args, req.Rows, req.Cols)
		if err != nil {
			return err
		}
		defer ptyConn.Close()
		if rs, ok := stream.(cri.ResizeHandlerSetter); ok {
			rs.SetResizeHandler(func(rows, cols uint16) {
				_ = ptyConn.Resize(rows, cols)
			})
			defer rs.SetResizeHandler(nil)
		}
		outDone := make(chan error, 1)
		stdinErr := make(chan error, 1)
		go func() {
			_, e := io.Copy(ptyConn, stream)
			if e != nil && !errors.Is(e, io.EOF) {
				stdinErr <- e
			}
		}()
		go func() {
			_, e := io.Copy(stream, ptyConn)
			outDone <- e
		}()
		select {
		case <-ctx.Done():
			_ = ptyConn.Close()
			return ctx.Err()
		case err := <-outDone:
			_ = ptyConn.Close()
			return err
		case err := <-stdinErr:
			select {
			case oErr := <-outDone:
				_ = ptyConn.Close()
				return oErr
			default:
				_ = ptyConn.Close()
				return err
			}
		}
	}

	cmd := exec.CommandContext(ctx, d.cfg.BinaryPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = defaultWaitDelay

	// Use StdinPipe + detached copy goroutine instead of cmd.Stdin = stream so
	// cmd.Wait() does not deadlock waiting for a bidirectional stream's Read to
	// return EOF after the remote command has already exited.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("podman exec stdin pipe: %w", err)
	}
	lw := &lockedWriter{w: stream}
	cmd.Stdout = lw
	cmd.Stderr = lw

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return err
	}

	go func() {
		_, _ = io.Copy(stdinPipe, stream)
		_ = stdinPipe.Close()
	}()

	waitErr := cmd.Wait()
	_ = stdinPipe.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return waitErr
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Console opens an interactive PTY shell inside the container via `podman exec -it`.
func (d *Driver) Console(ctx context.Context, sandboxID string, rows, cols uint16, stream io.ReadWriteCloser) error {
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	return d.ExecStream(ctx, sandboxID, cri.ExecSpec{
		Cmd:  []string{"/bin/sh"},
		TTY:  true,
		Rows: rows,
		Cols: cols,
	}, stream)
}

func (d *Driver) supportsDiskQuota() bool {
	d.mu.RLock()
	probed := d.probedDiskQuota
	ok := d.diskQuotaOK
	d.mu.RUnlock()
	if probed {
		return ok
	}
	ok = d.cfg.ProbePQuotaFn(d.cfg.StorageDir)
	d.mu.Lock()
	d.probedDiskQuota = true
	d.diskQuotaOK = ok
	d.mu.Unlock()
	return ok
}

func (d *Driver) inspectPID(ctx context.Context, containerID string) (int, bool) {
	_, pid, ok := d.inspectState(ctx, containerID)
	return pid, ok
}

func (d *Driver) inspectState(ctx context.Context, containerID string) (cri.RuntimeState, int, bool) {
	res, err := d.cfg.Runner.Run(ctx, d.cfg.BinaryPath, []string{"inspect", "--format", "json", containerID}, nil)
	if err != nil {
		return cri.StateUnknown, 0, false
	}
	if res.ExitCode != 0 {
		if isPodmanNotFound(res) {
			return cri.StateStopped, 0, true
		}
		return cri.StateUnknown, 0, false
	}
	var items []struct {
		State struct {
			Status  string `json:"Status"`
			Running bool   `json:"Running"`
			Paused  bool   `json:"Paused"`
			Pid     int    `json:"Pid"`
		} `json:"State"`
	}
	if err := json.Unmarshal(res.Stdout, &items); err != nil || len(items) == 0 {
		return cri.StateUnknown, 0, false
	}
	s := items[0].State
	switch {
	case s.Paused:
		return cri.StatePaused, s.Pid, true
	case s.Running:
		return cri.StateRunning, s.Pid, true
	case strings.EqualFold(s.Status, "created"):
		return cri.StateCreated, s.Pid, true
	default:
		return cri.StateStopped, 0, true
	}
}

func (d *Driver) resolveStateDir(override string) string {
	if strings.TrimSpace(override) != "" {
		return override
	}
	if strings.TrimSpace(d.cfg.StateDir) != "" {
		return d.cfg.StateDir
	}
	return "/var/lib/compute"
}

func (d *Driver) checkedStateDir(override string) (string, error) {
	ov := strings.TrimSpace(override)
	drv := strings.TrimSpace(d.cfg.StateDir)
	if ov != "" && drv != "" && filepath.Clean(ov) != filepath.Clean(drv) {
		return "", fmt.Errorf("%w: sandbox state_dir %q does not match driver state_dir %q", cri.ErrInvalidConfig, ov, drv)
	}
	return d.resolveStateDir(ov), nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func firstLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[0])
}

func cmdErrDetail(res CommandResult, err error) string {
	if err != nil {
		return err.Error()
	}
	if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
		return msg
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}
