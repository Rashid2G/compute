// Package qemu implements cri.Runtime backed by QEMU system emulation/KVM,
// QMP lifecycle control, virtio-rng, virtio-balloon, vhost-vsock, cloud-init
// NoCloud seed ISOs, and cgroups v2 isolation.
package qemu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/bootstrap"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/isolation"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	defaultQEMUBinAmd64      = "qemu-system-x86_64"
	defaultQEMUBinArm64      = "qemu-system-aarch64"
	defaultSocketTimeout     = 5 * time.Second
	defaultStopTimeout       = 15 * time.Second
	defaultAgentReadyTimeout = 10 * time.Second
	defaultProbeTimeout      = 3 * time.Second
	defaultWaitDelay         = 250 * time.Millisecond
)

// AgentClient abstracts the compute-agent AF_VSOCK client for testability.
type AgentClient interface {
	Ping(ctx context.Context) error
	Exec(ctx context.Context, req agent.Request) (*agent.Response, error)
	StartBinaryStreamSession(ctx context.Context, req agent.Request) (*agent.BinaryStreamSession, error)
	Shutdown(ctx context.Context) error
}

// LaunchArgsOptions controls QEMU command-line generation for BuildArgs.
type LaunchArgsOptions struct {
	Arch        string
	UseKVM      bool
	QMPSock     string
	SerialSock  string
	PIDFile     string
	SeedISOPath string
	IncomingURI string
	EnableVsock bool
	VsockCID    uint32
}

// Config configures the QEMU cri.Runtime driver.
type Config struct {
	BinaryPath                   string
	StateDir                     string
	CgroupRoot                   string
	VsockPort                    uint32
	AllowTCGFallback             bool
	SocketWaitTimeout            time.Duration
	StopTimeout                  time.Duration
	AgentReadyTimeout            time.Duration
	DisableAgentWait             bool
	DisableDefaultImagesFallback bool

	// Optional hooks for unit testing.
	QMPDialFn          func(ctx context.Context, sockPath string) (QMPConn, error)
	AgentClientFactory func(cid, port uint32) AgentClient
	ConsoleDialFn      func(ctx context.Context, sockPath string) (io.ReadWriteCloser, error)
	ProcessAlive       func(pid int) bool
	LookPath           func(file string) (string, error)
	Stat               func(path string) (os.FileInfo, error)
}

// Driver implements cri.Runtime for QEMU virtual machines.
type Driver struct {
	cfg                Config
	cgroups            *isolation.CgroupManager
	customProcessAlive bool

	mu      sync.Mutex
	procs   map[string]*trackedProc
	sbLocks map[string]*sync.Mutex
}

type trackedProc struct {
	cmd             *exec.Cmd
	done            chan struct{}
	exitErr         error
	intentionalStop atomic.Bool
}

func (tp *trackedProc) exited() bool {
	if tp == nil || tp.done == nil {
		return false
	}
	select {
	case <-tp.done:
		return true
	default:
		return false
	}
}

var _ cri.Runtime = (*Driver)(nil)

// ResolveQEMUBinary resolves a usable QEMU system/KVM binary across Linux
// distributions (Debian/Ubuntu/Arch qemu-system-<arch>, RHEL/Rocky/AlmaLinux
// /usr/libexec/qemu-kvm, etc.).
func ResolveQEMUBinary(explicit, arch string, lookPath func(string) (string, error), stat func(string) (os.FileInfo, error)) (string, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if stat == nil {
		stat = os.Stat
	}

	checkCandidate := func(cand string) (string, bool) {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return "", false
		}
		if filepath.IsAbs(cand) {
			fi, err := stat(cand)
			if err != nil {
				return "", false
			}
			if fi == nil || (!fi.IsDir() && fi.Mode().Perm()&0o111 != 0) {
				return cand, true
			}
			return "", false
		}
		if found, err := lookPath(cand); err == nil && strings.TrimSpace(found) != "" {
			return found, true
		}
		return "", false
	}

	if exp := strings.TrimSpace(explicit); exp != "" {
		if found, ok := checkCandidate(exp); ok {
			return found, nil
		}
		return "", fmt.Errorf("explicit qemu binary %q not found", exp)
	}

	a := strings.ToLower(strings.TrimSpace(arch))
	if a == "" {
		a = goruntime.GOARCH
	}
	primary := defaultQEMUBinAmd64
	if a == "arm64" || a == "aarch64" {
		primary = defaultQEMUBinArm64
	}

	candidates := []string{
		primary,
		"qemu-kvm",
		"/usr/libexec/qemu-kvm",
		"/usr/bin/qemu-kvm",
	}
	for _, cand := range candidates {
		if found, ok := checkCandidate(cand); ok {
			return found, nil
		}
	}
	return "", fmt.Errorf("qemu binary not found (tried %s)", strings.Join(candidates, ", "))
}

// NewDriver constructs a QEMU cri.Runtime driver with sensible defaults.
func NewDriver(cfg Config) *Driver {
	if cfg.VsockPort == 0 {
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
	if cfg.QMPDialFn == nil {
		cfg.QMPDialFn = func(ctx context.Context, sockPath string) (QMPConn, error) {
			return DialQMP(ctx, sockPath)
		}
	}
	if cfg.AgentClientFactory == nil {
		cfg.AgentClientFactory = func(cid, port uint32) AgentClient {
			return agent.NewClientWithDialer(agent.KernelVsockDialer{
				CID:  cid,
				Port: port,
			})
		}
	}
	if cfg.ConsoleDialFn == nil {
		cfg.ConsoleDialFn = func(ctx context.Context, sockPath string) (io.ReadWriteCloser, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		}
	}
	customAlive := cfg.ProcessAlive != nil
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
		cfg:                cfg,
		cgroups:            isolation.NewCgroupManager(cfg.CgroupRoot),
		customProcessAlive: customAlive,
		procs:              make(map[string]*trackedProc),
		sbLocks:            make(map[string]*sync.Mutex),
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

// Kind returns model.RuntimeQEMU.
func (d *Driver) Kind() model.RuntimeKind {
	return model.RuntimeQEMU
}

// Capabilities reports QEMU host availability and supported capabilities.
func (d *Driver) Capabilities(ctx context.Context) model.RuntimeCapability {
	caps := model.RuntimeCapability{
		Name:              model.RuntimeQEMU,
		SupportsPause:     true,
		SupportsHibernate: true,
		SupportsDiskQuota: true,
		SupportsSnapshots: true,
	}

	binPath, err := ResolveQEMUBinary(d.cfg.BinaryPath, goruntime.GOARCH, d.cfg.LookPath, d.cfg.Stat)
	if err != nil {
		caps.Details = fmt.Sprintf("qemu binary not found: %v", err)
		return caps
	}

	_, kvmErr := d.cfg.Stat("/dev/kvm")
	if kvmErr != nil && !d.cfg.AllowTCGFallback {
		caps.Details = fmt.Sprintf("/dev/kvm unavailable and TCG fallback disabled: %v", kvmErr)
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
	if kvmErr != nil {
		caps.Details = "running with TCG emulation (/dev/kvm absent)"
	}
	return caps
}

// BuildArgs constructs the QEMU argv slice for cfg and opts. Zero shell interpolation.
func BuildArgs(cfg cri.SandboxConfig, opts LaunchArgsOptions) []string {
	arch := strings.ToLower(strings.TrimSpace(opts.Arch))
	if arch == "" {
		arch = goruntime.GOARCH
	}

	machine := "q35"
	if arch == "arm64" || arch == "aarch64" {
		machine = "virt"
	}

	vcpus := milliVCPUToCount(cfg.Resources.MilliVCPU)
	memMB := int(cfg.Resources.MemoryMB)
	if memMB <= 0 {
		memMB = 512
	}

	args := []string{
		"-name", cfg.ID,
		"-machine", machine,
	}
	if opts.UseKVM {
		args = append(args, "-enable-kvm", "-cpu", "host")
	} else {
		args = append(args, "-accel", "tcg", "-cpu", "max")
	}

	args = append(args,
		"-smp", strconv.Itoa(vcpus),
		"-m", strconv.Itoa(memMB),
		"-display", "none",
		"-nographic",
		"-device", "virtio-rng-pci",
		"-device", "virtio-balloon-pci",
	)

	if opts.PIDFile != "" {
		args = append(args, "-pidfile", opts.PIDFile)
	}
	if opts.QMPSock != "" {
		args = append(args, "-qmp", fmt.Sprintf("unix:%s,server=on,wait=off", escapeQEMUOpt(opts.QMPSock)))
	}
	if opts.SerialSock != "" {
		args = append(args,
			"-chardev", fmt.Sprintf("socket,id=serial0,path=%s,server=on,wait=off", escapeQEMUOpt(opts.SerialSock)),
			"-serial", "chardev:serial0",
		)
	}

	if kernel := strings.TrimSpace(cfg.KernelPath); kernel != "" {
		baseBootArgs := strings.TrimSpace(cfg.BootArgs)
		if baseBootArgs == "" {
			if arch == "arm64" || arch == "aarch64" {
				baseBootArgs = "console=ttyAMA0 root=/dev/vda rw"
			} else {
				baseBootArgs = "console=ttyS0 root=/dev/vda rw"
			}
		}
		hostname := strings.TrimSpace(cfg.Name)
		if hostname == "" {
			hostname = cfg.ID
		}
		appendArgs := bootstrap.BuildBootArgs(bootstrap.BootArgsOptions{
			BaseArgs: baseBootArgs,
			InitPath: "/sbin/init",
			Hostname: hostname,
			IP:       cfg.Network.IP,
			CIDR:     cfg.Network.CIDR,
			Gateway:  cfg.Network.Gateway,
			DNS:      cfg.Network.DNS,
		})
		args = append(args, "-kernel", kernel, "-append", appendArgs)
	}

	if rootfs := strings.TrimSpace(cfg.RootfsPath); rootfs != "" {
		format := DetectDiskFormat(rootfs)
		args = append(args, "-drive", fmt.Sprintf("file=%s,format=%s,if=virtio,cache=writeback", escapeQEMUOpt(rootfs), format))
	}

	for _, vol := range cfg.Volumes {
		if strings.TrimSpace(vol.HostPath) == "" {
			continue
		}
		ro := "off"
		if vol.ReadOnly {
			ro = "on"
		}
		volFmt := DetectDiskFormat(vol.HostPath)
		args = append(args, "-drive", fmt.Sprintf("file=%s,format=%s,if=virtio,readonly=%s", escapeQEMUOpt(vol.HostPath), volFmt, ro))
	}

	if opts.SeedISOPath != "" {
		args = append(args, "-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,format=raw", escapeQEMUOpt(opts.SeedISOPath)))
	}

	if tap := strings.TrimSpace(cfg.Network.TapName); tap != "" {
		args = append(args, "-netdev", fmt.Sprintf("tap,id=net0,ifname=%s,script=no,downscript=no", escapeQEMUOpt(tap)))
		dev := "virtio-net-pci,netdev=net0"
		if mac := strings.TrimSpace(cfg.Network.MAC); mac != "" {
			dev += ",mac=" + escapeQEMUOpt(mac)
		}
		args = append(args, "-device", dev)
	} else {
		args = append(args, "-nic", "none")
	}

	if opts.EnableVsock && opts.VsockCID >= 3 {
		args = append(args, "-device", fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", opts.VsockCID))
	}

	if opts.IncomingURI != "" {
		args = append(args, "-incoming", opts.IncomingURI)
	}

	return args
}

// Create prepares the sandbox directory, generates cloud-init cidata.iso, and saves handle.json.
func (d *Driver) Create(ctx context.Context, cfg cri.SandboxConfig) (*cri.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return nil, err
	}
	unlock := d.lockSandbox(cfg.ID)
	defer unlock()
	return d.createLocked(ctx, cfg)
}

func (d *Driver) createLocked(ctx context.Context, cfg cri.SandboxConfig) (*cri.Handle, error) {
	stateDir, err := d.checkedStateDir(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	if _, err := cri.LoadHandle(stateDir, cfg.ID); err == nil {
		return nil, fmt.Errorf("%w: %s", cri.ErrAlreadyExists, cfg.ID)
	} else if !errors.Is(err, cri.ErrNotFound) {
		return nil, err
	}

	cfg.StateDir = stateDir
	allowFallback := !d.cfg.DisableDefaultImagesFallback
	if strings.TrimSpace(cfg.KernelPath) == "" {
		if cand := bootstrap.ResolveKernelPathFrom(stateDir, "", allowFallback); fileNonEmpty(cand) {
			cfg.KernelPath = cand
		}
	}
	if strings.TrimSpace(cfg.RootfsPath) == "" {
		if cand := bootstrap.ResolveQemuImageFrom(stateDir, "", allowFallback); fileNonEmpty(cand) {
			cfg.RootfsPath = cand
		}
	}
	if strings.TrimSpace(cfg.RootfsPath) == "" {
		return nil, fmt.Errorf("%w: no rootfs/disk image found for qemu sandbox %s; run 'compute cluster images' to download kernel and build VM base images", cri.ErrInvalidConfig, cfg.ID)
	}
	sbDir, err := cri.SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return nil, err
	}
	_, statDirErr := os.Stat(sbDir)
	createdDir := errors.Is(statDirErr, os.ErrNotExist)
	if err := os.MkdirAll(sbDir, 0o750); err != nil {
		return nil, fmt.Errorf("qemu: create sandbox dir: %w", err)
	}

	cleanupOnErr := true
	createdOverlay := false
	overlayPath := filepath.Join(sbDir, "disk.qcow2")
	seedPath := filepath.Join(sbDir, "cidata.iso")
	defer func() {
		if !cleanupOnErr {
			return
		}
		if createdDir {
			_ = os.RemoveAll(sbDir)
			return
		}
		if createdOverlay {
			_ = os.Remove(overlayPath)
		}
		_ = os.Remove(seedPath)
		_ = os.Remove(filepath.Join(sbDir, "launch.json"))
		_ = cri.DeleteHandle(stateDir, cfg.ID)
	}()

	// Create a per-sandbox QCOW2 copy-on-write overlay when a backing image exists on disk.
	// If a pre-staged/migrated disk.qcow2 already exists in sbDir, reuse it without overwriting.
	if fileNonEmpty(overlayPath) {
		cfg.RootfsPath = overlayPath
	} else if rootfs := strings.TrimSpace(cfg.RootfsPath); rootfs != "" &&
		filepath.Clean(rootfs) != filepath.Clean(overlayPath) && fileNonEmpty(rootfs) {
		if err := createQCOW2Overlay(ctx, rootfs, overlayPath); err != nil {
			return nil, fmt.Errorf("qemu: create overlay disk for %s: %w", cfg.ID, err)
		}
		createdOverlay = true
		cfg.RootfsPath = overlayPath
	}

	cid := cfg.VsockCID
	if cid < 3 {
		cid = agent.AllocateGuestCID(cfg.ID)
		cfg.VsockCID = cid
	}

	hostname := strings.TrimSpace(cfg.Name)
	if hostname == "" {
		hostname = cfg.ID
	}
	staticIP := cfg.Network.CIDR
	if staticIP == "" {
		staticIP = cfg.Network.IP
	}
	// StartupScript is executed uniformly by nodeagent across all runtimes via
	// rt.Exec (avoiding double execution via cloud-init runcmd).
	if err := GenerateSeedISO(seedPath, CloudInitConfig{
		InstanceID:   cfg.ID,
		Hostname:     hostname,
		SSHPublicKey: cfg.SSHPublicKey,
		StaticIP:     staticIP,
		Gateway:      cfg.Network.Gateway,
		DNSServers:   cfg.Network.DNS,
		MAC:          cfg.Network.MAC,
	}); err != nil {
		return nil, fmt.Errorf("qemu: generate seed ISO: %w", err)
	}

	if err := cri.SaveSandboxConfig(stateDir, cfg); err != nil {
		return nil, err
	}

	cgPath, _ := d.cgroups.ScopePath(cfg.ID)
	handle := &cri.Handle{
		SandboxID:  cfg.ID,
		Runtime:    model.RuntimeQEMU,
		QMPPath:    filepath.Join(sbDir, "qmp.sock"),
		SerialPath: filepath.Join(sbDir, "serial.sock"),
		CgroupPath: cgPath,
		VsockCID:   cid,
		StateDir:   stateDir,
		State:      string(cri.StateCreated),
		CreatedAt:  time.Now().UTC(),
	}
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return nil, err
	}
	cleanupOnErr = false
	return handle, nil
}

// Start launches the QEMU process, assigns cgroups v2, and waits for QMP readiness.
func (d *Driver) Start(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()
	return d.startWithIncomingLocked(ctx, sandboxID, "")
}

func (d *Driver) startWithIncomingLocked(ctx context.Context, sandboxID, incomingURI string) error {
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
	if d.isSandboxRunning(sandboxID, handle.PID) {
		return fmt.Errorf("%w: qemu sandbox %s is already running (pid %d)", cri.ErrAlreadyExists, sandboxID, handle.PID)
	}

	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}

	_, kvmErr := d.cfg.Stat("/dev/kvm")
	useKVM := kvmErr == nil
	if !useKVM && !d.cfg.AllowTCGFallback {
		return fmt.Errorf("%w: /dev/kvm unavailable and TCG fallback disabled", cri.ErrUnavailable)
	}
	_, vsockErr := d.cfg.Stat("/dev/vhost-vsock")

	qmpSock := handle.QMPPath
	if qmpSock == "" {
		qmpSock = filepath.Join(sbDir, "qmp.sock")
	}
	serialSock := handle.SerialPath
	if serialSock == "" {
		serialSock = filepath.Join(sbDir, "serial.sock")
	}
	pidFile := filepath.Join(sbDir, "qemu.pid")
	seedISO := filepath.Join(sbDir, "cidata.iso")
	if _, statErr := os.Stat(seedISO); statErr != nil {
		seedISO = ""
	}

	_ = os.Remove(qmpSock)
	_ = os.Remove(serialSock)

	vsockCID := handle.VsockCID
	if vsockErr != nil {
		vsockCID = 0
	}

	args := BuildArgs(cfg, LaunchArgsOptions{
		Arch:        goruntime.GOARCH,
		UseKVM:      useKVM,
		QMPSock:     qmpSock,
		SerialSock:  serialSock,
		PIDFile:     pidFile,
		SeedISOPath: seedISO,
		IncomingURI: incomingURI,
		EnableVsock: vsockErr == nil,
		VsockCID:    vsockCID,
	})

	binPath, err := ResolveQEMUBinary(d.cfg.BinaryPath, goruntime.GOARCH, d.cfg.LookPath, d.cfg.Stat)
	if err != nil {
		return fmt.Errorf("%w: %v", cri.ErrUnavailable, err)
	}

	cmd := exec.Command(binPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logFile, logErr := os.OpenFile(filepath.Join(sbDir, "qemu.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if logErr == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return fmt.Errorf("qemu: start process: %w", err)
	}
	// Child inherited the log file descriptor; close parent copy immediately.
	if logFile != nil {
		_ = logFile.Close()
	}

	tp := d.trackProcess(sandboxID, stateDir, cmd, qmpSock, serialSock)

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			d.killAndReap(sandboxID, tp)
			_ = d.cgroups.Teardown(sandboxID)
			_ = os.Remove(qmpSock)
			_ = os.Remove(serialSock)
		}
	}()

	if err := waitForSocket(ctx, qmpSock, d.cfg.SocketWaitTimeout, tp); err != nil {
		return fmt.Errorf("qemu: wait for QMP socket: %w", err)
	}

	if cgPath, cgErr := d.cgroups.Setup(sandboxID, isolation.CgroupLimits{
		MilliVCPU: cfg.Resources.MilliVCPU,
		MemoryMB:  cfg.Resources.MemoryMB,
		PidsMax:   isolation.DefaultPidsMax,
	}); cgErr == nil {
		handle.CgroupPath = cgPath
		if cmd.Process != nil {
			if aErr := d.cgroups.Assign(sandboxID, cmd.Process.Pid); aErr != nil {
				slog.Warn("qemu: cgroup assign failed", "sandbox_id", sandboxID, "pid", cmd.Process.Pid, "err", aErr)
			}
		}
	} else {
		slog.Warn("qemu: cgroup setup failed", "sandbox_id", sandboxID, "err", cgErr)
	}

	// When restoring from a hibernation state file (-incoming), QEMU loads the
	// snapshot into a paused runstate (since Hibernate stopped vCPUs before
	// migrating). Wait for incoming load to finish and issue QMP `cont` BEFORE
	// clearing cleanupOnErr so any failure rolls back the half-restored VM.
	if incomingURI != "" {
		qc, qErr := d.cfg.QMPDialFn(ctx, qmpSock)
		if qErr != nil {
			return fmt.Errorf("qemu: dial QMP after incoming restore: %w", qErr)
		}
		resumed := false
		deadline := time.Now().Add(d.cfg.SocketWaitTimeout)
		var lastErr error
		for time.Now().Before(deadline) {
			if tp.exited() {
				_ = qc.Close()
				return fmt.Errorf("qemu: process exited during incoming restore: %v", tp.exitErr)
			}
			st, sErr := qc.QueryStatus(ctx)
			if sErr != nil {
				lastErr = sErr
			} else if st != nil {
				if st.Running {
					resumed = true
					break
				}
				if st.Status != "inmigrate" {
					if cErr := qc.Cont(ctx); cErr != nil {
						_ = qc.Close()
						return fmt.Errorf("qemu: QMP cont after incoming restore: %w", cErr)
					}
					resumed = true
					break
				}
			}
			select {
			case <-ctx.Done():
				_ = qc.Close()
				return ctx.Err()
			case <-tp.done:
				_ = qc.Close()
				return fmt.Errorf("qemu: process exited during incoming restore: %v", tp.exitErr)
			case <-time.After(25 * time.Millisecond):
			}
		}
		_ = qc.Close()
		if !resumed {
			if lastErr != nil {
				return fmt.Errorf("qemu: incoming restore did not reach running state: %w", lastErr)
			}
			return fmt.Errorf("qemu: timeout waiting for incoming restore to complete")
		}
	}

	if cmd.Process != nil {
		handle.PID = cmd.Process.Pid
	}
	handle.QMPPath = qmpSock
	handle.SerialPath = serialSock
	handle.VsockCID = vsockCID
	handle.State = string(cri.StateRunning)
	handle.StartedAt = time.Now().UTC()
	if err := cri.SaveHandle(stateDir, handle); err != nil {
		return err
	}

	if vsockErr == nil && handle.VsockCID >= 3 && !d.cfg.DisableAgentWait && d.cfg.AgentReadyTimeout > 0 {
		if err := d.waitForAgent(ctx, handle.VsockCID, d.cfg.AgentReadyTimeout, tp); err != nil {
			if ctx.Err() != nil || tp.exited() {
				return fmt.Errorf("qemu: agent failed during boot: %w", err)
			}
			slog.Warn("qemu: guest agent not ready before timeout", "sandbox_id", sandboxID, "err", err)
		}
	}

	cleanupOnErr = false
	return nil
}

// Stop requests graceful ACPI powerdown via QMP, then QMP quit, then SIGKILL.
func (d *Driver) Stop(ctx context.Context, sandboxID string, timeout time.Duration) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()
	return d.stopLocked(ctx, sandboxID, timeout)
}

func (d *Driver) stopLocked(ctx context.Context, sandboxID string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = d.cfg.StopTimeout
	}
	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}

	d.mu.Lock()
	tp := d.procs[sandboxID]
	d.mu.Unlock()
	if tp != nil {
		tp.intentionalStop.Store(true)
	}

	sleepCtx := func(dur time.Duration) bool {
		if ctx == nil {
			time.Sleep(dur)
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(dur):
			return true
		}
	}

	if handle.PID > 0 && d.cfg.ProcessAlive(handle.PID) {
		if handle.QMPPath != "" {
			if qc, qErr := d.cfg.QMPDialFn(ctx, handle.QMPPath); qErr == nil {
				_ = qc.SystemPowerdown(ctx)
				_ = qc.Close()
			}
		}

		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if !d.cfg.ProcessAlive(handle.PID) {
				break
			}
			if !sleepCtx(50 * time.Millisecond) {
				break
			}
		}

		if d.cfg.ProcessAlive(handle.PID) && handle.QMPPath != "" {
			qCtx, qCancel := context.WithTimeout(context.Background(), 2*time.Second)
			if qc, qErr := d.cfg.QMPDialFn(qCtx, handle.QMPPath); qErr == nil {
				_ = qc.Quit(qCtx)
				_ = qc.Close()
			}
			qCancel()
			quitDeadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(quitDeadline) && d.cfg.ProcessAlive(handle.PID) {
				time.Sleep(25 * time.Millisecond)
			}
		}
		if d.cfg.ProcessAlive(handle.PID) && d.pidMatchesQEMU(sandboxID, handle.PID) {
			_ = syscall.Kill(handle.PID, syscall.SIGKILL)
			killDeadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(killDeadline) && d.cfg.ProcessAlive(handle.PID) {
				time.Sleep(25 * time.Millisecond)
			}
		}
	}

	if tp != nil && tp.done != nil {
		select {
		case <-tp.done:
		case <-time.After(500 * time.Millisecond):
		}
	}
	d.reap(sandboxID)
	_ = d.cgroups.Teardown(sandboxID)
	if handle.QMPPath != "" {
		_ = os.Remove(handle.QMPPath)
	}
	if handle.SerialPath != "" {
		_ = os.Remove(handle.SerialPath)
	}

	handle.PID = 0
	handle.State = string(cri.StateStopped)
	return cri.SaveHandle(stateDir, handle)
}

// Pause halts guest vCPUs via QMP `stop`.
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
	qc, err := d.cfg.QMPDialFn(ctx, handle.QMPPath)
	if err != nil {
		return err
	}
	defer qc.Close()
	if err := qc.Stop(ctx); err != nil {
		return err
	}
	handle.State = string(cri.StatePaused)
	return cri.SaveHandle(stateDir, handle)
}

// Resume resumes guest vCPUs via QMP `cont`.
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
	qc, err := d.cfg.QMPDialFn(ctx, handle.QMPPath)
	if err != nil {
		return err
	}
	defer qc.Close()
	if err := qc.Cont(ctx); err != nil {
		return err
	}
	handle.State = string(cri.StateRunning)
	return cri.SaveHandle(stateDir, handle)
}

// Hibernate pauses the VM, migrates RAM/device state into snapshotDir/vm.state via QMP,
// polls query-migrate until completed, exits QEMU cleanly, and snapshots disk state.
func (d *Driver) Hibernate(ctx context.Context, sandboxID string, snapshotDir string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	if strings.TrimSpace(snapshotDir) == "" {
		return fmt.Errorf("%w: snapshotDir is required", cri.ErrInvalidConfig)
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	handle, err := cri.LoadHandle(stateDir, sandboxID)
	if err != nil {
		return err
	}
	if handle.QMPPath == "" {
		return fmt.Errorf("%w: missing QMP socket for %s", cri.ErrInvalidConfig, sandboxID)
	}
	if err := os.MkdirAll(snapshotDir, 0o750); err != nil {
		return err
	}

	qc, err := d.cfg.QMPDialFn(ctx, handle.QMPPath)
	if err != nil {
		return err
	}
	defer qc.Close()

	if err := qc.Stop(ctx); err != nil {
		return fmt.Errorf("qemu: stop before hibernate: %w", err)
	}
	stateFile := filepath.Join(snapshotDir, "vm.state")
	rollback := func() {
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = qc.Cont(rbCtx)
		rbCancel()
		_ = os.Remove(stateFile)
	}

	if err := qc.Migrate(ctx, fmt.Sprintf("file:%s", stateFile)); err != nil {
		rollback()
		return fmt.Errorf("qemu: migrate to file: %w", err)
	}

	// QMP `migrate` is asynchronous; poll `query-migrate` until completed so
	// `quit` never truncates vm.state mid-write.
	for {
		info, qErr := qc.QueryMigrate(ctx)
		if qErr != nil {
			rollback()
			return fmt.Errorf("qemu: query-migrate: %w", qErr)
		}
		switch strings.ToLower(strings.TrimSpace(info.Status)) {
		case "completed":
			goto migrateDone
		case "failed", "cancelled", "cancelling":
			rollback()
			return fmt.Errorf("qemu: migration %s: %s", info.Status, info.ErrorDesc)
		}
		select {
		case <-ctx.Done():
			rollback()
			return fmt.Errorf("qemu: hibernate cancelled while migrating: %w", ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}

migrateDone:
	d.mu.Lock()
	tp := d.procs[sandboxID]
	d.mu.Unlock()
	if tp != nil {
		tp.intentionalStop.Store(true)
	}

	if qErr := qc.Quit(ctx); qErr != nil {
		slog.Warn("qemu: QMP quit after hibernate failed; escalating to signal", "sandbox_id", sandboxID, "err", qErr)
	}

	if handle.PID > 0 {
		quitDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(quitDeadline) && d.cfg.ProcessAlive(handle.PID) {
			time.Sleep(25 * time.Millisecond)
		}
		if d.cfg.ProcessAlive(handle.PID) && d.pidMatchesQEMU(sandboxID, handle.PID) {
			_ = syscall.Kill(handle.PID, syscall.SIGKILL)
			killDeadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(killDeadline) && d.cfg.ProcessAlive(handle.PID) {
				time.Sleep(25 * time.Millisecond)
			}
		}
	}
	if tp != nil && tp.done != nil {
		select {
		case <-tp.done:
		case <-time.After(500 * time.Millisecond):
		}
	}

	d.reap(sandboxID)
	_ = d.cgroups.Teardown(sandboxID)
	if handle.QMPPath != "" {
		_ = os.Remove(handle.QMPPath)
	}
	if handle.SerialPath != "" {
		_ = os.Remove(handle.SerialPath)
	}

	// Preserve disk.qcow2 and cidata.iso alongside vm.state so Restore into a
	// fresh sandbox ID has matching block/CDROM device state.
	if sbDir, dirErr := cri.SandboxDir(stateDir, sandboxID); dirErr == nil && filepath.Clean(snapshotDir) != filepath.Clean(sbDir) {
		if diskSrc := filepath.Join(sbDir, "disk.qcow2"); fileNonEmpty(diskSrc) {
			if cpErr := copyFileAtomic(diskSrc, filepath.Join(snapshotDir, "disk.qcow2")); cpErr != nil {
				slog.Warn("qemu: failed to copy disk.qcow2 into snapshot dir", "sandbox_id", sandboxID, "err", cpErr)
			}
		}
		if isoSrc := filepath.Join(sbDir, "cidata.iso"); fileNonEmpty(isoSrc) {
			_ = copyFileAtomic(isoSrc, filepath.Join(snapshotDir, "cidata.iso"))
		}
	}

	handle.PID = 0
	handle.State = string(cri.StateHibernated)
	return cri.SaveHandle(stateDir, handle)
}

// Restore recreates or reuses handle state and launches QEMU with `-incoming file:<snapshotDir>/vm.state`.
func (d *Driver) Restore(ctx context.Context, cfg cri.SandboxConfig, snapshotDir string) (*cri.Handle, error) {
	if err := cri.ValidateSandboxID(cfg.ID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(snapshotDir) == "" {
		return nil, fmt.Errorf("%w: snapshotDir is required", cri.ErrInvalidConfig)
	}
	stateDir, err := d.checkedStateDir(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	unlock := d.lockSandbox(cfg.ID)
	defer unlock()

	sbDir, err := cri.SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return nil, err
	}

	createdNew := false
	existingHandle, loadErr := cri.LoadHandle(stateDir, cfg.ID)
	if loadErr == nil {
		if d.isSandboxRunning(cfg.ID, existingHandle.PID) {
			return nil, fmt.Errorf("%w: qemu sandbox %s is already running (pid %d)", cri.ErrAlreadyExists, cfg.ID, existingHandle.PID)
		}
		// Ensure disk.qcow2 is present if previously moved/cleaned.
		if snapDisk := filepath.Join(snapshotDir, "disk.qcow2"); fileNonEmpty(snapDisk) && !fileNonEmpty(filepath.Join(sbDir, "disk.qcow2")) {
			if cpErr := copyFileAtomic(snapDisk, filepath.Join(sbDir, "disk.qcow2")); cpErr != nil {
				return nil, fmt.Errorf("qemu: restore disk.qcow2: %w", cpErr)
			}
		}
	} else if errors.Is(loadErr, cri.ErrNotFound) {
		createdNew = true
		if err := os.MkdirAll(sbDir, 0o750); err != nil {
			return nil, fmt.Errorf("qemu: create restore sandbox dir: %w", err)
		}
		if snapDisk := filepath.Join(snapshotDir, "disk.qcow2"); fileNonEmpty(snapDisk) && !fileNonEmpty(filepath.Join(sbDir, "disk.qcow2")) {
			if cpErr := copyFileAtomic(snapDisk, filepath.Join(sbDir, "disk.qcow2")); cpErr != nil {
				_ = os.RemoveAll(sbDir)
				return nil, fmt.Errorf("qemu: stage snapshot disk.qcow2: %w", cpErr)
			}
		}
		if _, err := d.createLocked(ctx, cfg); err != nil {
			_ = os.RemoveAll(sbDir)
			return nil, err
		}
		if snapISO := filepath.Join(snapshotDir, "cidata.iso"); fileNonEmpty(snapISO) {
			_ = copyFileAtomic(snapISO, filepath.Join(sbDir, "cidata.iso"))
		}
	} else {
		return nil, loadErr
	}

	stateFile := filepath.Join(snapshotDir, "vm.state")
	if err := d.startWithIncomingLocked(ctx, cfg.ID, fmt.Sprintf("file:%s", stateFile)); err != nil {
		if createdNew {
			_ = os.RemoveAll(sbDir)
		}
		return nil, err
	}
	return cri.LoadHandle(stateDir, cfg.ID)
}

// Delete stops the QEMU process, tears down cgroups, and removes the sandbox directory.
func (d *Driver) Delete(ctx context.Context, sandboxID string) error {
	if err := cri.ValidateSandboxID(sandboxID); err != nil {
		return err
	}
	unlock := d.lockSandbox(sandboxID)
	defer unlock()

	stateDir := d.resolveStateDir("")
	if handle, err := cri.LoadHandle(stateDir, sandboxID); err == nil {
		if handle.Runtime != "" && handle.Runtime != model.RuntimeQEMU {
			return cri.ErrNotFound
		}
		_ = d.stopLocked(ctx, sandboxID, 2*time.Second)
	}
	sbDir, err := cri.SandboxDir(stateDir, sandboxID)
	if err != nil {
		return err
	}
	return os.RemoveAll(sbDir)
}

// Status returns the current observed status of sandboxID.
func (d *Driver) Status(_ context.Context, sandboxID string) (cri.RuntimeStatus, error) {
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return cri.RuntimeStatus{}, err
	}
	if handle.Runtime != "" && handle.Runtime != model.RuntimeQEMU {
		return cri.RuntimeStatus{}, cri.ErrNotFound
	}
	return d.handleToStatus(handle), nil
}

// List enumerates all QEMU sandboxes persisted under StateDir.
func (d *Driver) List(_ context.Context) ([]cri.RuntimeStatus, error) {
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
		if err != nil || handle.Runtime != model.RuntimeQEMU {
			continue
		}
		out = append(out, d.handleToStatus(handle))
	}
	return out, nil
}

// Exec runs a command inside the guest via compute-agent over AF_VSOCK.
func (d *Driver) Exec(ctx context.Context, sandboxID string, req cri.ExecSpec) (*cri.ExecResult, error) {
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return nil, err
	}
	if handle.VsockCID < 3 {
		return nil, fmt.Errorf("%w: qemu sandbox %s has no vsock CID", cri.ErrUnavailable, sandboxID)
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	start := time.Now()
	timeoutSec := 0
	if req.Timeout > 0 {
		timeoutSec = int((req.Timeout + time.Second - 1) / time.Second)
	}
	res, err := d.execWithRetry(ctx, handle.VsockCID, agent.Request{
		Cmd:        req.Cmd,
		Command:    req.Command,
		User:       req.User,
		WorkDir:    req.WorkDir,
		Env:        req.Env,
		StdinBytes: req.Stdin,
		Binary:     true,
		TimeoutSec: timeoutSec,
	})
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

// ExecStream streams command execution via compute-agent over AF_VSOCK.
func (d *Driver) ExecStream(ctx context.Context, sandboxID string, req cri.ExecSpec, stream io.ReadWriteCloser) error {
	if stream == nil {
		return fmt.Errorf("%w: stream is required", cri.ErrInvalidConfig)
	}
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return err
	}
	if handle.VsockCID < 3 {
		return fmt.Errorf("%w: qemu sandbox %s has no vsock CID", cri.ErrUnavailable, sandboxID)
	}

	sess, err := d.execStreamWithRetry(ctx, handle.VsockCID, agent.Request{
		Cmd:     req.Cmd,
		Command: req.Command,
		User:    req.User,
		WorkDir: req.WorkDir,
		Env:     req.Env,
		PTY:     req.TTY,
		Rows:    req.Rows,
		Cols:    req.Cols,
	})
	if err != nil {
		return err
	}
	defer sess.Close()
	if rs, ok := stream.(cri.ResizeHandlerSetter); ok {
		rs.SetResizeHandler(func(rows, cols uint16) {
			_ = sess.SendResize(rows, cols)
		})
		defer rs.SetResizeHandler(nil)
	}

	guestDone := make(chan error, 1)
	stdinErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rErr := stream.Read(buf)
			if n > 0 {
				if wErr := sess.SendStdin(buf[:n]); wErr != nil {
					stdinErr <- wErr
					return
				}
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					_ = sess.SendEOF()
					return
				}
				stdinErr <- rErr
				return
			}
		}
	}()
	go func() {
		for {
			frame, rErr := sess.ReadFrame()
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					guestDone <- nil
					return
				}
				guestDone <- rErr
				return
			}
			switch frame.Type {
			case agent.BinFrameStdout, agent.BinFrameStderr:
				if len(frame.Data) > 0 {
					if _, wErr := stream.Write(frame.Data); wErr != nil {
						guestDone <- wErr
						return
					}
				}
			case agent.BinFrameExit:
				guestDone <- nil
				return
			case agent.BinFrameError:
				guestDone <- errors.New(string(frame.Data))
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		_ = sess.Close()
		return ctx.Err()
	case err := <-guestDone:
		_ = sess.Close()
		return err
	case err := <-stdinErr:
		select {
		case gErr := <-guestDone:
			_ = sess.Close()
			return gErr
		default:
			_ = sess.Close()
			return err
		}
	}
}

// Console connects to the guest via vsock PTY when available, falling back to the serial Unix socket
// only when vsock is unavailable or fails to connect (never on ctx cancellation or normal session end).
func (d *Driver) Console(ctx context.Context, sandboxID string, rows, cols uint16, stream io.ReadWriteCloser) error {
	if stream == nil {
		return fmt.Errorf("%w: stream is required", cri.ErrInvalidConfig)
	}
	handle, err := cri.LoadHandle(d.resolveStateDir(""), sandboxID)
	if err != nil {
		return err
	}
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	if handle.VsockCID >= 3 {
		err := d.ExecStream(ctx, sandboxID, cri.ExecSpec{
			Cmd:  []string{"/bin/sh"},
			TTY:  true,
			Rows: rows,
			Cols: cols,
		}, stream)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || (!errors.Is(err, agent.ErrVsockConnect) && !errors.Is(err, agent.ErrHandshake) && !errors.Is(err, cri.ErrUnavailable)) {
			return err
		}
	}

	if handle.SerialPath == "" {
		return fmt.Errorf("%w: no console transport available for %s", cri.ErrUnavailable, sandboxID)
	}
	conn, err := d.cfg.ConsoleDialFn(ctx, handle.SerialPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	guestDone := make(chan error, 1)
	stdinErr := make(chan error, 1)
	go func() {
		_, e := io.Copy(conn, stream)
		if e != nil && !errors.Is(e, io.EOF) {
			stdinErr <- e
		}
	}()
	go func() {
		_, e := io.Copy(stream, conn)
		guestDone <- e
	}()
	select {
	case <-ctx.Done():
		_ = conn.Close()
		return ctx.Err()
	case err := <-guestDone:
		_ = conn.Close()
		return err
	case err := <-stdinErr:
		_ = conn.Close()
		return err
	}
}

func (d *Driver) handleToStatus(h *cri.Handle) cri.RuntimeStatus {
	st := cri.RuntimeStatus{
		SandboxID: h.SandboxID,
		Runtime:   model.RuntimeQEMU,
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

func (d *Driver) checkedStateDir(override string) (string, error) {
	ov := strings.TrimSpace(override)
	drv := strings.TrimSpace(d.cfg.StateDir)
	if ov != "" && drv != "" && filepath.Clean(ov) != filepath.Clean(drv) {
		return "", fmt.Errorf("%w: sandbox state_dir %q does not match driver state_dir %q", cri.ErrInvalidConfig, ov, drv)
	}
	return d.resolveStateDir(ov), nil
}

func (d *Driver) isSandboxRunning(sandboxID string, handlePID int) bool {
	d.mu.Lock()
	tp := d.procs[sandboxID]
	d.mu.Unlock()
	if tp != nil && tp.cmd != nil && tp.cmd.Process != nil && !tp.exited() {
		if d.cfg.ProcessAlive(tp.cmd.Process.Pid) {
			return true
		}
	}
	if handlePID > 0 && d.cfg.ProcessAlive(handlePID) && d.pidMatchesQEMU(sandboxID, handlePID) {
		return true
	}
	return false
}

func (d *Driver) pidMatchesQEMU(sandboxID string, pid int) bool {
	d.mu.Lock()
	tp := d.procs[sandboxID]
	d.mu.Unlock()
	if tp != nil && tp.cmd != nil && tp.cmd.Process != nil && tp.cmd.Process.Pid == pid {
		return true
	}
	if d.customProcessAlive {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return false
	}
	cmdline := strings.ToLower(strings.ReplaceAll(string(data), "\x00", " "))
	return strings.Contains(cmdline, "qemu")
}

func (d *Driver) reap(sandboxID string) {
	d.mu.Lock()
	delete(d.procs, sandboxID)
	d.mu.Unlock()
}

// trackProcess spawns a single background reaper goroutine so terminated QEMU
// child processes are always waited on, never linger as <defunct> zombies, and
// unexpected crashes clean up stale sockets, cgroups, and handle.json state.
func (d *Driver) trackProcess(sandboxID, stateDir string, cmd *exec.Cmd, qmpSock, serialSock string) *trackedProc {
	if cmd == nil || cmd.Process == nil {
		return &trackedProc{cmd: cmd}
	}
	pid := cmd.Process.Pid
	tp := &trackedProc{
		cmd:  cmd,
		done: make(chan struct{}),
	}
	d.mu.Lock()
	d.procs[sandboxID] = tp
	d.mu.Unlock()

	go func() {
		tp.exitErr = cmd.Wait()
		close(tp.done)
		d.mu.Lock()
		if d.procs[sandboxID] == tp {
			delete(d.procs, sandboxID)
		}
		d.mu.Unlock()

		// On unexpected crash/OOM, clean up stale handle, sockets, and cgroups.
		if !tp.intentionalStop.Load() {
			unlock := d.lockSandbox(sandboxID)
			if h, err := cri.LoadHandle(stateDir, sandboxID); err == nil && h.PID == pid {
				_ = d.cgroups.Teardown(sandboxID)
				if qmpSock != "" {
					_ = os.Remove(qmpSock)
				}
				if serialSock != "" {
					_ = os.Remove(serialSock)
				}
				h.PID = 0
				if h.State == string(cri.StateRunning) || h.State == string(cri.StatePaused) {
					h.State = string(cri.StateStopped)
				}
				_ = cri.SaveHandle(stateDir, h)
			}
			unlock()
		}
	}()
	return tp
}

func (d *Driver) killAndReap(sandboxID string, tp *trackedProc) {
	if tp == nil || tp.cmd == nil || tp.cmd.Process == nil {
		return
	}
	tp.intentionalStop.Store(true)
	_ = tp.cmd.Process.Kill()
	if tp.done != nil {
		select {
		case <-tp.done:
		case <-time.After(2 * time.Second):
		}
	}
	d.mu.Lock()
	if d.procs[sandboxID] == tp {
		delete(d.procs, sandboxID)
	}
	d.mu.Unlock()
}

func waitForSocket(ctx context.Context, sockPath string, timeout time.Duration, tp *trackedProc) error {
	deadline := time.Now().Add(timeout)
	var doneCh <-chan struct{}
	if tp != nil {
		doneCh = tp.done
	}
	for {
		if tp != nil && tp.exited() {
			return fmt.Errorf("qemu process exited before socket %s appeared: %v", sockPath, tp.exitErr)
		}
		if _, err := os.Stat(sockPath); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for %s", sockPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-doneCh:
			return fmt.Errorf("qemu process exited before socket %s appeared: %v", sockPath, tp.exitErr)
		case <-time.After(25 * time.Millisecond):
		}
	}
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

func defaultProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if idx := strings.LastIndexByte(string(data), ')'); idx >= 0 && idx+2 < len(data) {
			if data[idx+2] == 'Z' {
				return false
			}
		}
	}
	return true
}

func (d *Driver) waitForAgent(ctx context.Context, cid uint32, timeout time.Duration, tp *trackedProc) error {
	deadline := time.Now().Add(timeout)
	client := d.cfg.AgentClientFactory(cid, d.cfg.VsockPort)
	var lastErr error
	var doneCh <-chan struct{}
	if tp != nil {
		doneCh = tp.done
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if tp != nil && tp.exited() {
			return fmt.Errorf("qemu process exited: %v", tp.exitErr)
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
		case <-doneCh:
			return fmt.Errorf("qemu process exited: %v", tp.exitErr)
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (d *Driver) execWithRetry(ctx context.Context, cid uint32, req agent.Request) (*agent.Response, error) {
	client := d.cfg.AgentClientFactory(cid, d.cfg.VsockPort)
	timeout := d.cfg.AgentReadyTimeout
	if d.cfg.DisableAgentWait || timeout <= 0 {
		return client.Exec(ctx, req)
	}
	deadline := time.Now().Add(timeout)
	for {
		res, err := client.Exec(ctx, req)
		if err == nil || !errors.Is(err, agent.ErrVsockConnect) {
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

func (d *Driver) execStreamWithRetry(ctx context.Context, cid uint32, req agent.Request) (*agent.BinaryStreamSession, error) {
	client := d.cfg.AgentClientFactory(cid, d.cfg.VsockPort)
	timeout := d.cfg.AgentReadyTimeout
	if d.cfg.DisableAgentWait || timeout <= 0 {
		return client.StartBinaryStreamSession(ctx, req)
	}
	deadline := time.Now().Add(timeout)
	for {
		sess, err := client.StartBinaryStreamSession(ctx, req)
		if err == nil || !errors.Is(err, agent.ErrVsockConnect) {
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

// DetectDiskFormat inspects the first 4 bytes of path for the QCOW2 magic
// header ("QFI\xfb"). If the file is readable, magic bytes are authoritative
// (handling .img cloud images and extensionless ArtifactCache blobs accurately).
// If the file cannot be opened (e.g. unit tests passing synthetic paths), it
// falls back to the filename extension.
func DetectDiskFormat(path string) string {
	f, err := os.Open(path)
	if err == nil {
		var hdr [4]byte
		n, _ := io.ReadFull(f, hdr[:])
		_ = f.Close()
		if n == 4 && hdr[0] == 'Q' && hdr[1] == 'F' && hdr[2] == 'I' && hdr[3] == 0xfb {
			return "qcow2"
		}
		return "raw"
	}
	lower := strings.ToLower(strings.TrimSpace(path))
	if strings.HasSuffix(lower, ".qcow2") || strings.HasSuffix(lower, ".qcow") {
		return "qcow2"
	}
	return "raw"
}

func escapeQEMUOpt(s string) string {
	return strings.ReplaceAll(s, ",", ",,")
}

func createQCOW2Overlay(ctx context.Context, basePath, overlayPath string) error {
	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return err
	}
	backingFmt := DetectDiskFormat(absBase)
	qemuImgBin, err := exec.LookPath("qemu-img")
	if err != nil {
		return fmt.Errorf("qemu-img not found in PATH: %w", err)
	}
	cmd := exec.CommandContext(ctx, qemuImgBin, "create", "-f", "qcow2", "-b", absBase, "-F", backingFmt, overlayPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(overlayPath)
		return fmt.Errorf("qemu-img create failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func fileNonEmpty(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}
