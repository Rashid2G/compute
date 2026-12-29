// Package firecracker implements cri.Runtime backed by Firecracker microVMs,
// cgroups v2, token-bucket rate limiters, virtio-rng, virtio-balloon, and
// compute-agent over virtio-vsock.
package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/bootstrap"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/isolation"
	fcclient "github.com/Rashid2G/compute/internal/firecracker"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultFirecrackerBin    = "firecracker"
	defaultSocketTimeout     = 5 * time.Second
	defaultStopTimeout       = 10 * time.Second
	defaultAgentReadyTimeout = 10 * time.Second
	defaultProbeTimeout      = 3 * time.Second
	defaultWaitDelay         = 250 * time.Millisecond
	defaultBootArgs          = "console=ttyS0 reboot=k panic=1 pci=off"
	defaultDriveBWMBs        = 200 // sensible default drive bandwidth cap when IOPS is configured
)

// APIClient abstracts the Firecracker HTTP-over-UDS client for testability.
type APIClient interface {
	SetMachineConfig(ctx context.Context, cfg fcclient.MachineConfig) error
	SetBootSource(ctx context.Context, bs fcclient.BootSource) error
	AttachDrive(ctx context.Context, drive fcclient.Drive) error
	AttachNetworkInterface(ctx context.Context, iface fcclient.NetworkInterface) error
	SetVsock(ctx context.Context, vsock fcclient.VsockConfig) error
	SetEntropy(ctx context.Context) error
	SetBalloon(ctx context.Context, balloon fcclient.BalloonConfig) error
	StartInstance(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	CreateSnapshot(ctx context.Context, snapshotPath, memFilePath string) error
	LoadSnapshotWithOptions(ctx context.Context, params fcclient.SnapshotLoadParams) error
	SendCtrlAltDel(ctx context.Context) error
}

// AgentClient abstracts the compute-agent vsock client for testability.
type AgentClient interface {
	Ping(ctx context.Context) error
	Exec(ctx context.Context, req agent.Request) (*agent.Response, error)
	StartBinaryStreamSession(ctx context.Context, req agent.Request) (*agent.BinaryStreamSession, error)
	Shutdown(ctx context.Context) error
}

// Config configures the Firecracker cri.Runtime driver.
type Config struct {
	BinaryPath        string
	StateDir          string
	CgroupRoot        string
	VsockPort         int
	SocketWaitTimeout time.Duration
	StopTimeout       time.Duration
	AgentReadyTimeout time.Duration
	DisableAgentWait  bool
	EnableBalloon     bool
	CPUVendor         string

	// Optional hooks for unit testing.
	APIClientFactory   func(socketPath string) APIClient
	AgentClientFactory func(vsockUDS string, port int) AgentClient
	LaunchProcess      func(binaryPath, socketPath, vmID, logPath string) (*exec.Cmd, error)
	WaitForSocket      func(socketPath string, timeout time.Duration) error
	ProcessAlive       func(pid int) bool
	LookPath           func(file string) (string, error)
	Stat               func(path string) (os.FileInfo, error)
}

// Driver implements cri.Runtime for Firecracker microVMs.
type Driver struct {
	cfg     Config
	cgroups *isolation.CgroupManager

	mu    sync.Mutex
	procs map[string]*exec.Cmd
}

var _ cri.Runtime = (*Driver)(nil)

// NewDriver constructs a Firecracker cri.Runtime driver with sensible defaults.
func NewDriver(cfg Config) *Driver {
	if strings.TrimSpace(cfg.BinaryPath) == "" {
		cfg.BinaryPath = defaultFirecrackerBin
	}
	if cfg.VsockPort <= 0 {
		cfg.VsockPort = agent.DefaultVsockPort
	}
	if cfg.SocketWaitTimeout <= 0 {
		cfg.SocketWaitTimeout = defaultSocketTimeout
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	if cfg.AgentReadyTimeout <= 0 {
		cfg.AgentReadyTimeout = defaultAgentReadyTimeout
	}
	if cfg.APIClientFactory == nil {
		cfg.APIClientFactory = func(socketPath string) APIClient {
			return fcclient.NewClient(socketPath)
		}
	}
	if cfg.AgentClientFactory == nil {
		cfg.AgentClientFactory = func(vsockUDS string, port int) AgentClient {
			return agent.NewClient(vsockUDS, port)
		}
	}
	if cfg.LaunchProcess == nil {
		cfg.LaunchProcess = fcclient.LaunchProcess
	}
	if cfg.WaitForSocket == nil {
		cfg.WaitForSocket = fcclient.WaitForSocket
	}
	if cfg.ProcessAlive == nil {
		cfg.ProcessAlive = defaultProcessAlive
	}
	if cfg.LookPath == nil {
		cfg.LookPath = exec.LookPath
	}
	if cfg.Stat == nil {
		cfg.Stat = os.Stat
	}

	return &Driver{
		cfg:     cfg,
		cgroups: isolation.NewCgroupManager(cfg.CgroupRoot),
		procs:   make(map[string]*exec.Cmd),
	}
}

// Kind returns model.RuntimeFirecracker.
func (d *Driver) Kind() model.RuntimeKind {
	return model.RuntimeFirecracker
}

// Capabilities probes host Firecracker availability and returns accurate capabilities.
// Firecracker supports both RAM-resident Pause/Resume and disk+memory Hibernate/Restore.
func (d *Driver) Capabilities(ctx context.Context) model.RuntimeCapability {
	caps := model.RuntimeCapability{
		Name:              model.RuntimeFirecracker,
		SupportsPause:     true,
		SupportsHibernate: true,
		SupportsDiskQuota: true,
		SupportsSnapshots: true,
	}

	binPath, err := d.resolveBinary()
	if err != nil {
		caps.Details = fmt.Sprintf("firecracker binary %q not found: %v", d.cfg.BinaryPath, err)
		return caps
	}

	if _, err := d.cfg.Stat("/dev/kvm"); err != nil {
		caps.Details = fmt.Sprintf("/dev/kvm unavailable: %v", err)
		return caps
	}

	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, binPath, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = defaultWaitDelay
	out, err := cmd.Output()
	if err == nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) > 0 {
			caps.Version = strings.TrimSpace(lines[0])
		}
	}

	caps.Available = true
	return caps
}

// Create validates cfg, prepares the node-local sandbox directory, and persists handle.json.
func (d *Driver) Create(ctx context.Context, cfg cri.SandboxConfig) (*cri.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stateDir := d.resolveStateDir(cfg.StateDir)
	if strings.TrimSpace(cfg.KernelPath) == "" {
		cfg.KernelPath = bootstrap.ResolveKernelPath(stateDir, "")
	}
	if strings.TrimSpace(cfg.RootfsPath) == "" {
		cfg.RootfsPath = bootstrap.ResolveFirecrackerRootfs(stateDir, "")
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}

	sbDir, err := cri.SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		return nil, fmt.Errorf("firecracker: create sandbox dir %s: %w", sbDir, err)
	}

	// Create a per-sandbox writable rootfs copy so concurrent VMs never clobber the base image.
	// If a pre-staged/migrated rootfs.ext4 already exists in sbDir, reuse it without overwriting.
	sandboxRootfs := filepath.Join(sbDir, "rootfs.ext4")
	if existing, err := os.Stat(sandboxRootfs); err == nil && !existing.IsDir() && existing.Size() > 0 {
		cfg.RootfsPath = sandboxRootfs
	} else if fi, statErr := os.Stat(cfg.RootfsPath); statErr == nil && !fi.IsDir() &&
		filepath.Clean(cfg.RootfsPath) != filepath.Clean(sandboxRootfs) {
		if err := cloneFile(cfg.RootfsPath, sandboxRootfs); err != nil {
			return nil, fmt.Errorf("firecracker: copy rootfs for sandbox %s: %w", cfg.ID, err)
		}
		cfg.RootfsPath = sandboxRootfs
	}

	cid := cfg.VsockCID
	if cid < 3 {
		cid = agent.AllocateGuestCID(cfg.ID)
		cfg.VsockCID = cid
	}
	cfg.StateDir = stateDir

	if err := cri.SaveSandboxConfig(stateDir, cfg); err != nil {
		return nil, err
	}

	cgPath, _ := d.cgroups.ScopePath(cfg.ID)
	handle := &cri.Handle{
		SandboxID:   cfg.ID,
		Runtime:     model.RuntimeFirecracker,
		APISockPath: filepath.Join(sbDir, "fc.sock"),
		VsockPath:   filepath.Join(sbDir, "vsock.sock"),
		CgroupPath:  cgPath,
		VsockCID:    cid,
		StateDir:    stateDir,
		State:       string(cri.StateCreated),
		CreatedAt:   time.Now().UTC(),
	}
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return nil, err
	}
	return handle, nil
}

// Start launches the Firecracker process, applies cgroup v2 isolation, configures
// machine/boot/drives/network/vsock/entropy/balloon, and issues InstanceStart.
func (d *Driver) Start(ctx context.Context, sandboxID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stateDir := d.resolveStateDir("")
	cfg, err := cri.LoadSandboxConfig(stateDir, sandboxID)
	if err != nil {
		return err
	}
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}

	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}
	apiSock := handle.APISockPath
	if apiSock == "" {
		apiSock = filepath.Join(sbDir, "fc.sock")
	}
	vsockPath := handle.VsockPath
	if vsockPath == "" {
		vsockPath = filepath.Join(sbDir, "vsock.sock")
	}
	logPath := filepath.Join(sbDir, "firecracker.log")

	_ = os.Remove(apiSock)
	_ = os.Remove(vsockPath)

	fcBin, _ := d.resolveBinary()
	if fcBin == "" {
		fcBin = d.cfg.BinaryPath
	}
	fcInstanceID := strings.ReplaceAll(sandboxID, "_", "-")
	cmd, err := d.cfg.LaunchProcess(fcBin, apiSock, fcInstanceID, logPath)
	if err != nil {
		return fmt.Errorf("firecracker: launch process: %w", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			d.killAndReap(sandboxID, cmd)
			_ = d.cgroups.Teardown(sandboxID)
			_ = os.Remove(apiSock)
			_ = os.Remove(vsockPath)
		}
	}()

	if err := d.cfg.WaitForSocket(apiSock, d.cfg.SocketWaitTimeout); err != nil {
		return fmt.Errorf("firecracker: wait for api socket: %w", err)
	}

	// Best-effort cgroup v2 isolation (succeeds on Linux cgroup v2 hosts or test root).
	cgLimits := isolation.CgroupLimits{
		MilliVCPU: cfg.Resources.MilliVCPU,
		MemoryMB:  cfg.Resources.MemoryMB,
		PidsMax:   isolation.DefaultPidsMax,
	}
	if cgPath, cgErr := d.cgroups.Setup(sandboxID, cgLimits); cgErr == nil {
		handle.CgroupPath = cgPath
		if cmd.Process != nil {
			_ = d.cgroups.Assign(sandboxID, cmd.Process.Pid)
		}
	}

	client := d.cfg.APIClientFactory(apiSock)

	vcpus := milliVCPUToCount(cfg.Resources.MilliVCPU)
	memMB := int(cfg.Resources.MemoryMB)
	if memMB <= 0 {
		memMB = 256
	}
	cpuTemplate := isolation.SelectCPUTemplate(runtime.GOARCH, d.cfg.CPUVendor, cfg.CPUTemplate)
	if cpuTemplate == isolation.CPUTemplateNone {
		cpuTemplate = ""
	}
	if err := client.SetMachineConfig(ctx, fcclient.MachineConfig{
		VCPUCount:   vcpus,
		MemSizeMiB:  memMB,
		CPUTemplate: cpuTemplate,
	}); err != nil {
		return fmt.Errorf("firecracker: set machine config: %w", err)
	}

	baseBootArgs := strings.TrimSpace(cfg.BootArgs)
	if baseBootArgs == "" {
		baseBootArgs = defaultBootArgs
	}
	hostname := strings.TrimSpace(cfg.Name)
	if hostname == "" {
		hostname = cfg.ID
	}
	bootArgs := bootstrap.BuildBootArgs(bootstrap.BootArgsOptions{
		BaseArgs: baseBootArgs,
		InitPath: "/sbin/init",
		Hostname: hostname,
		IP:       cfg.Network.IP,
		CIDR:     cfg.Network.CIDR,
		Gateway:  cfg.Network.Gateway,
		DNS:      cfg.Network.DNS,
	})
	if err := client.SetBootSource(ctx, fcclient.BootSource{
		KernelImagePath: cfg.KernelPath,
		BootArgs:        bootArgs,
	}); err != nil {
		return fmt.Errorf("firecracker: set boot source: %w", err)
	}

	var driveBW int64
	if cfg.Resources.IOPS > 0 {
		driveBW = defaultDriveBWMBs
	}
	driveRL := isolation.DriveRateLimiter(cfg.Resources.IOPS, driveBW)

	if err := client.AttachDrive(ctx, fcclient.Drive{
		DriveID:      "rootfs",
		PathOnHost:   cfg.RootfsPath,
		IsRootDevice: true,
		IsReadOnly:   false,
		RateLimiter:  driveRL,
	}); err != nil {
		return fmt.Errorf("firecracker: attach rootfs drive: %w", err)
	}

	for i, vol := range cfg.Volumes {
		driveID := strings.TrimSpace(vol.ID)
		if driveID == "" {
			driveID = fmt.Sprintf("vol%d", i)
		}
		if err := client.AttachDrive(ctx, fcclient.Drive{
			DriveID:      driveID,
			PathOnHost:   vol.HostPath,
			IsRootDevice: false,
			IsReadOnly:   vol.ReadOnly,
			RateLimiter:  driveRL,
		}); err != nil {
			return fmt.Errorf("firecracker: attach volume %s: %w", driveID, err)
		}
	}

	if strings.TrimSpace(cfg.Network.TapName) != "" {
		nicRL := isolation.NICRateLimiter(cfg.Resources.NetMbps)
		if err := client.AttachNetworkInterface(ctx, fcclient.NetworkInterface{
			IfaceID:       "eth0",
			GuestMAC:      cfg.Network.MAC,
			HostDevName:   cfg.Network.TapName,
			RxRateLimiter: nicRL,
			TxRateLimiter: nicRL,
		}); err != nil {
			return fmt.Errorf("firecracker: attach network interface: %w", err)
		}
	}

	cid := handle.VsockCID
	if cid < 3 {
		cid = agent.AllocateGuestCID(sandboxID)
		handle.VsockCID = cid
	}
	if err := client.SetVsock(ctx, fcclient.VsockConfig{
		VsockID:  "vsock0",
		GuestCID: cid,
		UdsPath:  vsockPath,
	}); err != nil {
		return fmt.Errorf("firecracker: set vsock: %w", err)
	}

	// Attach virtio-rng entropy device so guest crypto/SSH/TLS does not block on boot.
	if err := client.SetEntropy(ctx); err != nil {
		return fmt.Errorf("firecracker: set entropy device: %w", err)
	}

	// Attach virtio-balloon memory ballooning device (deflate on OOM for safe reclaim).
	if d.cfg.EnableBalloon || memMB >= 256 {
		_ = client.SetBalloon(ctx, fcclient.BalloonConfig{
			AmountMiB:             0,
			DeflateOnOOM:          true,
			StatsPollingIntervals: 5,
		})
	}

	if err := client.StartInstance(ctx); err != nil {
		return fmt.Errorf("firecracker: start instance: %w", err)
	}

	d.mu.Lock()
	d.procs[sandboxID] = cmd
	d.mu.Unlock()

	if cmd.Process != nil {
		handle.PID = cmd.Process.Pid
	}
	handle.APISockPath = apiSock
	handle.VsockPath = vsockPath
	handle.State = string(cri.StateRunning)
	handle.StartedAt = time.Now().UTC()
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return err
	}

	cleanupOnErr = false
	d.watchProcess(sandboxID, cmd)
	if !d.cfg.DisableAgentWait && d.cfg.AgentReadyTimeout > 0 {
		_ = d.waitForAgent(ctx, vsockPath, d.cfg.AgentReadyTimeout)
	}
	return nil
}

// Stop gracefully stops the microVM via agent Shutdown / CtrlAltDel, escalating to SIGTERM/SIGKILL.
func (d *Driver) Stop(ctx context.Context, sandboxID string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = d.cfg.StopTimeout
	}
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}

	if handle.PID > 0 && d.cfg.ProcessAlive(handle.PID) {
		if handle.VsockPath != "" {
			shutCtx, cancel := context.WithTimeout(ctx, minDuration(timeout/2, 2*time.Second))
			_ = d.cfg.AgentClientFactory(handle.VsockPath, d.cfg.VsockPort).Shutdown(shutCtx)
			cancel()
		}
		if handle.APISockPath != "" {
			ctrlCtx, cancel := context.WithTimeout(ctx, minDuration(timeout/2, 2*time.Second))
			_ = d.cfg.APIClientFactory(handle.APISockPath).SendCtrlAltDel(ctrlCtx)
			cancel()
		}

		d.waitOrKill(sandboxID, handle.PID, timeout)
	}

	_ = d.cgroups.Teardown(sandboxID)
	if handle.APISockPath != "" {
		_ = os.Remove(handle.APISockPath)
	}
	if handle.VsockPath != "" {
		_ = os.Remove(handle.VsockPath)
	}

	handle.PID = 0
	handle.State = string(cri.StateStopped)
	return cri.SaveHandle(stateDir, handle)
}

// Pause suspends vCPU execution in-place while keeping guest RAM resident.
func (d *Driver) Pause(ctx context.Context, sandboxID string) error {
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	if handle.APISockPath == "" {
		return fmt.Errorf("%w: missing API socket for %s", cri.ErrInvalidConfig, sandboxID)
	}
	if err := d.cfg.APIClientFactory(handle.APISockPath).Pause(ctx); err != nil {
		return fmt.Errorf("firecracker: pause %s: %w", sandboxID, err)
	}
	handle.State = string(cri.StatePaused)
	return cri.SaveHandle(stateDir, handle)
}

// Resume resumes a paused microVM.
func (d *Driver) Resume(ctx context.Context, sandboxID string) error {
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	if handle.APISockPath == "" {
		return fmt.Errorf("%w: missing API socket for %s", cri.ErrInvalidConfig, sandboxID)
	}
	if err := d.cfg.APIClientFactory(handle.APISockPath).Resume(ctx); err != nil {
		return fmt.Errorf("firecracker: resume %s: %w", sandboxID, err)
	}
	handle.State = string(cri.StateRunning)
	return cri.SaveHandle(stateDir, handle)
}

// Hibernate pauses the microVM, writes vm.snap and mem.snap into snapshotDir, and stops the process.
func (d *Driver) Hibernate(ctx context.Context, sandboxID string, snapshotDir string) error {
	if strings.TrimSpace(snapshotDir) == "" {
		return fmt.Errorf("%w: snapshotDir is required", cri.ErrInvalidConfig)
	}
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(snapshotDir, 0o750); err != nil {
		return fmt.Errorf("firecracker: create snapshot dir: %w", err)
	}

	client := d.cfg.APIClientFactory(handle.APISockPath)
	if err := client.Pause(ctx); err != nil {
		return fmt.Errorf("firecracker: pause before hibernate: %w", err)
	}

	snapPath := filepath.Join(snapshotDir, "vm.snap")
	memPath := filepath.Join(snapshotDir, "mem.snap")
	if err := client.CreateSnapshot(ctx, snapPath, memPath); err != nil {
		_ = client.Resume(ctx)
		return fmt.Errorf("firecracker: create snapshot: %w", err)
	}

	if handle.PID > 0 {
		d.waitOrKill(sandboxID, handle.PID, 2*time.Second)
	}
	_ = d.cgroups.Teardown(sandboxID)
	_ = os.Remove(handle.APISockPath)
	_ = os.Remove(handle.VsockPath)

	handle.PID = 0
	handle.State = string(cri.StateHibernated)
	return cri.SaveHandle(stateDir, handle)
}

// Restore launches a fresh Firecracker process and loads vm.snap + mem.snap from snapshotDir.
func (d *Driver) Restore(ctx context.Context, cfg cri.SandboxConfig, snapshotDir string) (*cri.Handle, error) {
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(snapshotDir) == "" {
		return nil, fmt.Errorf("%w: snapshotDir is required", cri.ErrInvalidConfig)
	}

	stateDir := d.resolveStateDir(cfg.StateDir)
	cfg.StateDir = stateDir
	sbDir, err := cri.SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		return nil, fmt.Errorf("firecracker: create sandbox dir: %w", err)
	}
	if err := cri.SaveSandboxConfig(stateDir, cfg); err != nil {
		return nil, err
	}

	apiSock := filepath.Join(sbDir, "fc.sock")
	vsockPath := filepath.Join(sbDir, "vsock.sock")
	logPath := filepath.Join(sbDir, "firecracker.log")
	_ = os.Remove(apiSock)
	_ = os.Remove(vsockPath)

	fcBin, _ := d.resolveBinary()
	if fcBin == "" {
		fcBin = d.cfg.BinaryPath
	}
	fcInstanceID := strings.ReplaceAll(cfg.ID, "_", "-")
	cmd, err := d.cfg.LaunchProcess(fcBin, apiSock, fcInstanceID, logPath)
	if err != nil {
		return nil, fmt.Errorf("firecracker: launch restore process: %w", err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			d.killAndReap(cfg.ID, cmd)
			_ = d.cgroups.Teardown(cfg.ID)
			_ = os.Remove(apiSock)
			_ = os.Remove(vsockPath)
		}
	}()

	if err := d.cfg.WaitForSocket(apiSock, d.cfg.SocketWaitTimeout); err != nil {
		return nil, fmt.Errorf("firecracker: wait for restore socket: %w", err)
	}

	cgPath := ""
	if p, cgErr := d.cgroups.Setup(cfg.ID, isolation.CgroupLimits{
		MilliVCPU: cfg.Resources.MilliVCPU,
		MemoryMB:  cfg.Resources.MemoryMB,
		PidsMax:   isolation.DefaultPidsMax,
	}); cgErr == nil {
		cgPath = p
		if cmd.Process != nil {
			_ = d.cgroups.Assign(cfg.ID, cmd.Process.Pid)
		}
	}

	params := fcclient.SnapshotLoadParams{
		SnapshotPath:  filepath.Join(snapshotDir, "vm.snap"),
		MemFilePath:   filepath.Join(snapshotDir, "mem.snap"),
		ResumeVM:      true,
		VsockOverride: &fcclient.VsockOverride{UdsPath: vsockPath},
	}
	if strings.TrimSpace(cfg.Network.TapName) != "" {
		params.NetworkOverrides = []fcclient.NetworkOverride{
			{IfaceID: "eth0", HostDevName: cfg.Network.TapName},
		}
	}

	client := d.cfg.APIClientFactory(apiSock)
	if err := client.LoadSnapshotWithOptions(ctx, params); err != nil {
		return nil, fmt.Errorf("firecracker: load snapshot: %w", err)
	}

	d.mu.Lock()
	d.procs[cfg.ID] = cmd
	d.mu.Unlock()

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	cid := cfg.VsockCID
	if cid < 3 {
		cid = agent.AllocateGuestCID(cfg.ID)
	}
	handle := &cri.Handle{
		SandboxID:   cfg.ID,
		Runtime:     model.RuntimeFirecracker,
		PID:         pid,
		APISockPath: apiSock,
		VsockPath:   vsockPath,
		CgroupPath:  cgPath,
		VsockCID:    cid,
		StateDir:    stateDir,
		State:       string(cri.StateRunning),
		CreatedAt:   time.Now().UTC(),
		StartedAt:   time.Now().UTC(),
	}
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return nil, err
	}

	cleanupOnErr = false
	d.watchProcess(cfg.ID, cmd)
	if !d.cfg.DisableAgentWait && d.cfg.AgentReadyTimeout > 0 {
		_ = d.waitForAgent(ctx, vsockPath, d.cfg.AgentReadyTimeout)
	}
	return handle, nil
}

// Delete stops any running process, tears down cgroups, and removes node-local sandbox state.
func (d *Driver) Delete(ctx context.Context, sandboxID string) error {
	stateDir := d.resolveStateDir("")
	if handle, err := cri.LoadHandle(stateDir, sandboxID); err == nil {
		if handle.PID > 0 && d.cfg.ProcessAlive(handle.PID) {
			d.waitOrKill(sandboxID, handle.PID, 2*time.Second)
		}
		if handle.APISockPath != "" {
			_ = os.Remove(handle.APISockPath)
		}
		if handle.VsockPath != "" {
			_ = os.Remove(handle.VsockPath)
		}
	}
	_ = d.cgroups.Teardown(sandboxID)
	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}
	return os.RemoveAll(sbDir)
}

// Status reports the current observed status of sandboxID.
func (d *Driver) Status(_ context.Context, sandboxID string) (cri.RuntimeStatus, error) {
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return cri.RuntimeStatus{}, err
	}
	if handle.Runtime != "" && handle.Runtime != model.RuntimeFirecracker {
		return cri.RuntimeStatus{}, cri.ErrNotFound
	}
	return d.handleToStatus(handle), nil
}

// List enumerates all Firecracker sandboxes persisted under StateDir.
func (d *Driver) List(_ context.Context) ([]cri.RuntimeStatus, error) {
	stateDir := d.resolveStateDir("")
	sandboxesDir := filepath.Join(stateDir, "sandboxes")
	entries, err := os.ReadDir(sandboxesDir)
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
		if err != nil || handle.Runtime != model.RuntimeFirecracker {
			continue
		}
		out = append(out, d.handleToStatus(handle))
	}
	return out, nil
}

// Exec runs a non-streaming command inside the microVM over virtio-vsock.
func (d *Driver) Exec(ctx context.Context, sandboxID string, req cri.ExecSpec) (*cri.ExecResult, error) {
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return nil, err
	}
	if handle.VsockPath == "" {
		return nil, fmt.Errorf("%w: missing vsock path for %s", cri.ErrInvalidConfig, sandboxID)
	}

	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	start := time.Now()
	agentReq := agent.Request{
		Cmd:        req.Cmd,
		Command:    req.Command,
		User:       req.User,
		WorkDir:    req.WorkDir,
		Env:        req.Env,
		StdinBytes: req.Stdin,
		Binary:     true,
		TimeoutSec: int(req.Timeout.Seconds()),
	}
	res, err := d.execWithRetry(ctx, handle.VsockPath, agentReq)
	if err != nil {
		return nil, err
	}

	stdout := res.StdoutBytes
	if len(stdout) == 0 && res.Stdout != "" {
		stdout = []byte(res.Stdout)
	}
	stderr := res.StderrBytes
	if len(stderr) == 0 && res.Stderr != "" {
		stderr = []byte(res.Stderr)
	}
	return &cri.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   stdout,
		Stderr:   stderr,
		Duration: time.Since(start),
	}, nil
}

// ExecStream bridges a bidirectional stream to compute-agent's binary exec_stream over vsock.
func (d *Driver) ExecStream(ctx context.Context, sandboxID string, req cri.ExecSpec, stream io.ReadWriteCloser) error {
	if stream == nil {
		return fmt.Errorf("%w: stream is required", cri.ErrInvalidConfig)
	}
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	agentReq := agent.Request{
		Cmd:     req.Cmd,
		Command: req.Command,
		User:    req.User,
		WorkDir: req.WorkDir,
		Env:     req.Env,
		PTY:     req.TTY,
		Rows:    req.Rows,
		Cols:    req.Cols,
	}
	sess, err := d.execStreamWithRetry(ctx, handle.VsockPath, agentReq)
	if err != nil {
		return err
	}
	defer sess.Close()
	return bridgeBinarySession(ctx, sess, stream)
}

// Console opens an interactive PTY shell inside the microVM over vsock.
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

func bridgeBinarySession(ctx context.Context, sess *agent.BinaryStreamSession, stream io.ReadWriteCloser) error {
	if rs, ok := stream.(cri.ResizeHandlerSetter); ok {
		rs.SetResizeHandler(func(rows, cols uint16) {
			_ = sess.SendResize(rows, cols)
		})
		defer rs.SetResizeHandler(nil)
	}
	errCh := make(chan error, 2)

	// stream -> guest stdin
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := stream.Read(buf)
			if n > 0 {
				if wErr := sess.SendStdin(buf[:n]); wErr != nil {
					errCh <- wErr
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					_ = sess.SendEOF()
					errCh <- nil
					return
				}
				errCh <- err
				return
			}
		}
	}()

	// guest stdout/stderr -> stream
	go func() {
		for {
			frame, err := sess.ReadFrame()
			if err != nil {
				if errors.Is(err, io.EOF) {
					errCh <- nil
					return
				}
				errCh <- err
				return
			}
			switch frame.Type {
			case agent.BinFrameStdout, agent.BinFrameStderr:
				if len(frame.Data) > 0 {
					if _, wErr := stream.Write(frame.Data); wErr != nil {
						errCh <- wErr
						return
					}
				}
			case agent.BinFrameExit:
				errCh <- nil
				return
			case agent.BinFrameError:
				errCh <- errors.New(string(frame.Data))
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

func (d *Driver) handleToStatus(h *cri.Handle) cri.RuntimeStatus {
	st := cri.RuntimeStatus{
		SandboxID: h.SandboxID,
		Runtime:   model.RuntimeFirecracker,
		PID:       h.PID,
		State:     cri.RuntimeState(h.State),
		UpdatedAt: time.Now().UTC(),
	}
	if !h.StartedAt.IsZero() {
		t := h.StartedAt
		st.StartedAt = &t
	}
	if h.PID > 0 && !d.cfg.ProcessAlive(h.PID) {
		if st.State == cri.StateRunning || st.State == cri.StatePaused {
			st.State = cri.StateStopped
		}
		st.PID = 0
	}
	if st.State == "" {
		st.State = cri.StateUnknown
	}
	return st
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

func (d *Driver) killAndReap(sandboxID string, cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	d.mu.Lock()
	delete(d.procs, sandboxID)
	d.mu.Unlock()
}

func (d *Driver) waitOrKill(sandboxID string, pid int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !d.cfg.ProcessAlive(pid) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if d.cfg.ProcessAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		termDeadline := time.Now().Add(time.Second)
		for time.Now().Before(termDeadline) {
			if !d.cfg.ProcessAlive(pid) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if d.cfg.ProcessAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	d.mu.Lock()
	delete(d.procs, sandboxID)
	d.mu.Unlock()
}

// watchProcess spawns a background reaper goroutine so terminated Firecracker
// child processes are always waited on and never linger as <defunct> zombies.
func (d *Driver) watchProcess(sandboxID string, cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	go func() {
		_ = cmd.Wait()
		d.mu.Lock()
		if d.procs[sandboxID] == cmd {
			delete(d.procs, sandboxID)
		}
		d.mu.Unlock()
	}()
}

func validateConfig(cfg cri.SandboxConfig) error {
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.KernelPath) == "" {
		return fmt.Errorf("%w: kernel_path is required for firecracker", cri.ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.RootfsPath) == "" {
		return fmt.Errorf("%w: rootfs_path is required for firecracker", cri.ErrInvalidConfig)
	}
	return nil
}

func milliVCPUToCount(milli int64) int {
	if milli <= 0 {
		return 1
	}
	n := int((milli + 999) / 1000)
	if n < 1 {
		return 1
	}
	return n
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if a < b {
		return a
	}
	return b
}

func defaultProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (d *Driver) waitForAgent(ctx context.Context, vsockPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := d.cfg.AgentClientFactory(vsockPath, d.cfg.VsockPort)
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		err := client.Ping(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (d *Driver) execWithRetry(ctx context.Context, vsockPath string, req agent.Request) (*agent.Response, error) {
	client := d.cfg.AgentClientFactory(vsockPath, d.cfg.VsockPort)
	timeout := d.cfg.AgentReadyTimeout
	if d.cfg.DisableAgentWait || timeout <= 0 {
		return client.Exec(ctx, req)
	}
	deadline := time.Now().Add(timeout)
	for {
		res, err := client.Exec(ctx, req)
		if err == nil || (!errors.Is(err, agent.ErrVsockConnect) && !errors.Is(err, agent.ErrHandshake)) {
			return res, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (d *Driver) execStreamWithRetry(ctx context.Context, vsockPath string, req agent.Request) (*agent.BinaryStreamSession, error) {
	client := d.cfg.AgentClientFactory(vsockPath, d.cfg.VsockPort)
	timeout := d.cfg.AgentReadyTimeout
	if d.cfg.DisableAgentWait || timeout <= 0 {
		return client.StartBinaryStreamSession(ctx, req)
	}
	deadline := time.Now().Add(timeout)
	for {
		sess, err := client.StartBinaryStreamSession(ctx, req)
		if err == nil || (!errors.Is(err, agent.ErrVsockConnect) && !errors.Is(err, agent.ErrHandshake)) {
			return sess, err
		}
		if time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// ResolveFirecrackerBinary resolves the Firecracker binary path, falling back
// to /usr/local/bin/firecracker and /usr/bin/firecracker when LookPath omits
// /usr/local/bin (e.g. under RHEL/Rocky sudo secure_path).
func ResolveFirecrackerBinary(explicit string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (string, error) {
	bin := strings.TrimSpace(explicit)
	if bin == "" {
		bin = defaultFirecrackerBin
	}
	if stat != nil && filepath.IsAbs(bin) {
		if fi, err := stat(bin); err == nil && (fi == nil || (!fi.IsDir() && fi.Mode().Perm()&0o111 != 0)) {
			return bin, nil
		}
	}
	if lookPath != nil {
		if p, err := lookPath(bin); err == nil {
			return p, nil
		}
	}
	if stat != nil && !filepath.IsAbs(bin) {
		for _, cand := range []string{"/usr/local/bin/" + bin, "/usr/bin/" + bin} {
			if fi, err := stat(cand); err == nil && (fi == nil || (!fi.IsDir() && fi.Mode().Perm()&0o111 != 0)) {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("%s not found", bin)
}

func (d *Driver) resolveBinary() (string, error) {
	return ResolveFirecrackerBinary(d.cfg.BinaryPath, d.cfg.LookPath, d.cfg.Stat)
}

func cloneFile(src, dst string) error {
	tmp := dst + ".tmp"
	_ = os.Remove(tmp)
	if cpBin, err := exec.LookPath("cp"); err == nil {
		if err := exec.Command(cpBin, "--reflink=auto", "--sparse=auto", "-f", src, tmp).Run(); err == nil {
			if err := os.Rename(tmp, dst); err == nil {
				return nil
			}
		}
		_ = os.Remove(tmp)
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
