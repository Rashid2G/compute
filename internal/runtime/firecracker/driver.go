// Package firecracker implements the runtime.Driver interface backed by
// Firecracker microVMs, optional Jailer isolation, and the compute-agent vsock protocol.
package firecracker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	fcclient "github.com/Rashid2G/compute/internal/firecracker"
	fcnode "github.com/Rashid2G/compute/internal/node/runtime/firecracker"
	"github.com/Rashid2G/compute/internal/runtime"
	"github.com/Rashid2G/compute/internal/storage"
)

const (
	defaultFirecrackerBin = "firecracker"
	defaultJailerBin      = "jailer"
	defaultChrootBaseDir  = "/srv/jailer"
	defaultSocketTimeout  = 5 * time.Second
	defaultStopTimeout    = 10 * time.Second
	defaultGracefulWait   = 2 * time.Second
	defaultIfaceID        = "eth0"
	defaultRootfsDriveID  = "rootfs"
	defaultVsockID        = "vsock0"
	defaultPollInterval   = 50 * time.Millisecond
)

// APIClient abstracts the Firecracker HTTP-over-UDS client (*internal/firecracker.Client).
type APIClient interface {
	SetMachineConfig(ctx context.Context, cfg fcclient.MachineConfig) error
	SetBootSource(ctx context.Context, bs fcclient.BootSource) error
	AttachDrive(ctx context.Context, drive fcclient.Drive) error
	AttachNetworkInterface(ctx context.Context, iface fcclient.NetworkInterface) error
	SetVsock(ctx context.Context, vsock fcclient.VsockConfig) error
	StartInstance(ctx context.Context) error
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
	CreateSnapshot(ctx context.Context, snapshotPath, memFilePath string) error
	LoadSnapshotWithOptions(ctx context.Context, params fcclient.SnapshotLoadParams) error
	SendCtrlAltDel(ctx context.Context) error
}

// AgentClient abstracts the host-side compute-agent vsock client (*internal/agent.Client).
type AgentClient interface {
	Ping(ctx context.Context) error
	WaitReady(ctx context.Context, pollInterval time.Duration) error
	Exec(ctx context.Context, req agent.Request) (*agent.Response, error)
	StartStreamSession(ctx context.Context, req agent.Request) (*agent.StreamSession, error)
	Shutdown(ctx context.Context) error
}

// Process represents a running Firecracker or Jailer process managed by Driver.
type Process interface {
	PID() int
	APISock() string
	VsockUDS() string
	Exited() <-chan struct{}
	Wait() error
	Stop(timeout time.Duration) error
	Cleanup() error
}

// LaunchOptions configures a direct (non-jailer) Firecracker process launch.
type LaunchOptions struct {
	ID         string
	BinaryPath string
	SocketPath string
	LogPath    string
	Dir        string
}

// Launcher abstracts spawning Firecracker directly or inside Jailer.
type Launcher interface {
	LaunchDirect(ctx context.Context, opts LaunchOptions) (Process, error)
	LaunchJailer(ctx context.Context, opts fcnode.JailerOptions) (Process, error)
}

// Config configures a Firecracker runtime.Driver. Nil function/interface fields
// default to the production Firecracker, Jailer, agent, and storage implementations.
type Config struct {
	FirecrackerBin     string
	JailerBin          string
	ChrootBaseDir      string
	WorkDir            string
	UseJailer          bool
	VsockPort          int
	SocketWaitTimeout  time.Duration
	DefaultStopTimeout time.Duration

	ProbeFunc          func(ctx context.Context) runtime.Capabilities
	Launcher           Launcher
	APIClientFactory   func(socketPath string) APIClient
	AgentClientFactory func(udsPath string, port int) AgentClient
	ConsoleOpener      func(ctx context.Context, inst *runtime.SandboxInstance, opts runtime.ConsoleOpts) (io.ReadWriteCloser, error)
	ProcessAlive       func(pid int) bool
	SignalProcess      func(pid int, sig syscall.Signal) error
	WaitForSocket      func(socketPath string, timeout time.Duration) error
	CopyFile           func(src, dst string) error
}

// Driver implements runtime.Driver for Firecracker microVMs.
type Driver struct {
	cfg Config

	mu     sync.Mutex
	procs  map[string]Process
	paused map[string]bool
}

// NewDriver constructs a Firecracker runtime.Driver with production defaults for unset fields.
func NewDriver(cfg Config) *Driver {
	if cfg.FirecrackerBin == "" {
		cfg.FirecrackerBin = defaultFirecrackerBin
	}
	if cfg.JailerBin == "" {
		cfg.JailerBin = defaultJailerBin
	}
	if cfg.ChrootBaseDir == "" {
		cfg.ChrootBaseDir = defaultChrootBaseDir
	}
	if cfg.VsockPort <= 0 {
		cfg.VsockPort = agent.DefaultVsockPort
	}
	if cfg.SocketWaitTimeout <= 0 {
		cfg.SocketWaitTimeout = defaultSocketTimeout
	}
	if cfg.DefaultStopTimeout <= 0 {
		cfg.DefaultStopTimeout = defaultStopTimeout
	}
	if cfg.ProbeFunc == nil {
		bin := cfg.FirecrackerBin
		jbin := cfg.JailerBin
		cfg.ProbeFunc = func(context.Context) runtime.Capabilities {
			return runtime.ProbeFirecracker(bin, jbin)
		}
	}
	if cfg.Launcher == nil {
		cfg.Launcher = defaultLauncher{}
	}
	if cfg.APIClientFactory == nil {
		cfg.APIClientFactory = func(socketPath string) APIClient {
			return fcclient.NewClient(socketPath)
		}
	}
	if cfg.AgentClientFactory == nil {
		cfg.AgentClientFactory = func(udsPath string, port int) AgentClient {
			return agent.NewClient(udsPath, port)
		}
	}
	if cfg.ProcessAlive == nil {
		cfg.ProcessAlive = defaultProcessAlive
	}
	if cfg.SignalProcess == nil {
		cfg.SignalProcess = defaultSignalProcess
	}
	if cfg.WaitForSocket == nil {
		cfg.WaitForSocket = fcclient.WaitForSocket
	}
	if cfg.CopyFile == nil {
		cfg.CopyFile = storage.CloneFileCOW
	}

	return &Driver{
		cfg:    cfg,
		procs:  make(map[string]Process),
		paused: make(map[string]bool),
	}
}

// Kind returns runtime.KindFirecracker.
func (d *Driver) Kind() runtime.Kind {
	return runtime.KindFirecracker
}

// Probe reports Firecracker host availability and supported capabilities.
func (d *Driver) Probe(ctx context.Context) runtime.Capabilities {
	caps := d.cfg.ProbeFunc(ctx)
	caps.Kind = runtime.KindFirecracker
	caps.RequiresKVM = true
	caps.SupportsSuspend = true
	caps.SupportsDiskExport = true
	caps.SupportsConsole = true
	caps.SupportsBridgeNet = true
	if caps.Features == nil {
		caps.Features = map[string]bool{}
	}
	if _, ok := caps.Features["vsock"]; !ok {
		caps.Features["vsock"] = true
	}
	if _, ok := caps.Features["jailer"]; !ok {
		caps.Features["jailer"] = fcnode.IsJailerAvailable(d.cfg.JailerBin)
	}
	return caps
}

// Prepare creates the sandbox directory and writes Firecracker's config.json artifact.
func (d *Driver) Prepare(ctx context.Context, spec runtime.SandboxSpec) (*runtime.PreparedSandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateSandboxID(spec.ID); err != nil {
		return nil, err
	}
	if spec.VCPUs <= 0 {
		return nil, fmt.Errorf("%w: vcpus must be > 0", runtime.ErrInvalidSpec)
	}
	if spec.MemoryMB <= 0 {
		return nil, fmt.Errorf("%w: memory_mb must be > 0", runtime.ErrInvalidSpec)
	}
	if spec.KernelPath == "" {
		return nil, fmt.Errorf("%w: kernel_path is required for firecracker", runtime.ErrInvalidSpec)
	}
	if spec.RootfsPath == "" {
		return nil, fmt.Errorf("%w: rootfs_path is required for firecracker", runtime.ErrInvalidSpec)
	}
	for _, drive := range spec.ExtraDrives {
		if err := validateSandboxID(drive.ID); err != nil {
			return nil, fmt.Errorf("%w: invalid drive id %q", runtime.ErrInvalidSpec, drive.ID)
		}
		if drive.HostPath == "" {
			return nil, fmt.Errorf("%w: drive %q host_path is required", runtime.ErrInvalidSpec, drive.ID)
		}
	}

	dir, err := d.sandboxDir(spec.ID, spec.RootDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("create sandbox dir %s: %w", dir, err)
	}

	socketPath := filepath.Join(dir, "fc.sock")
	vsockPath := filepath.Join(dir, "vsock.sock")
	configPath := filepath.Join(dir, "config.json")
	logPath := filepath.Join(dir, "firecracker.log")
	guestCID := agent.AllocateGuestCID(spec.ID)

	var tapName, mac string
	if spec.Net != nil {
		tapName = spec.Net.TAPName
		mac = spec.Net.MAC
	}

	vmCfg, err := fcnode.BuildVMConfigWithCID(
		spec.KernelPath,
		spec.RootfsPath,
		spec.BootArgs,
		spec.VCPUs,
		spec.MemoryMB,
		tapName,
		mac,
		vsockPath,
		guestCID,
	)
	if err != nil {
		return nil, fmt.Errorf("build firecracker config: %w", err)
	}
	for _, ed := range spec.ExtraDrives {
		vmCfg.Drives = append(vmCfg.Drives, fcnode.Drive{
			DriveID:      ed.ID,
			PathOnHost:   ed.HostPath,
			IsRootDevice: false,
			IsReadOnly:   ed.ReadOnly,
		})
	}

	cfgBytes, err := vmCfg.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("marshal firecracker config: %w", err)
	}
	if err := os.WriteFile(configPath, cfgBytes, 0644); err != nil {
		return nil, fmt.Errorf("write firecracker config %s: %w", configPath, err)
	}

	meta := copyMap(spec.Metadata)
	meta["vcpus"] = strconv.Itoa(spec.VCPUs)
	meta["memory_mb"] = strconv.Itoa(spec.MemoryMB)
	meta["boot_args"] = vmCfg.BootSource.BootArgs
	meta["use_jailer"] = strconv.FormatBool(spec.UseJailer || d.cfg.UseJailer)
	if len(spec.ExtraDrives) > 0 {
		if rawDrives, err := json.Marshal(spec.ExtraDrives); err == nil {
			meta["extra_drives"] = string(rawDrives)
		}
	}

	return &runtime.PreparedSandbox{
		ID:         spec.ID,
		Kind:       runtime.KindFirecracker,
		Dir:        dir,
		KernelPath: spec.KernelPath,
		RootfsPath: spec.RootfsPath,
		SocketPath: socketPath,
		VsockPath:  vsockPath,
		VsockCID:   guestCID,
		ConfigPath: configPath,
		LogPath:    logPath,
		Metadata:   meta,
	}, nil
}

// Start launches a prepared Firecracker microVM (via Jailer or direct API socket) and starts execution.
func (d *Driver) Start(ctx context.Context, prep *runtime.PreparedSandbox, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if err := ctx.Err(); err != nil {
		return runtime.RuntimeHandle{}, err
	}
	if prep == nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: prepared sandbox is nil", runtime.ErrInvalidSpec)
	}
	if err := validateSandboxID(prep.ID); err != nil {
		return runtime.RuntimeHandle{}, err
	}

	vcpus := parseIntMeta(prep.Metadata, "vcpus", 1)
	memMB := parseIntMeta(prep.Metadata, "memory_mb", 512)
	bootArgs := prep.Metadata["boot_args"]
	if bootArgs == "" {
		bootArgs = "console=ttyS0 reboot=k panic=1 pci=off nomodule 8250.nr_uarts=1 quiet root=/dev/vda rw"
	}
	useJailer := d.cfg.UseJailer || prep.Metadata["use_jailer"] == "true"
	extraDrives := parseExtraDrivesMeta(prep.Metadata["extra_drives"])

	cid := prep.VsockCID
	if cid < 3 {
		cid = agent.AllocateGuestCID(prep.ID)
	}

	if useJailer {
		var tapName, mac, netNS string
		if net != nil {
			tapName = net.TAPName
			mac = net.MAC
			netNS = net.NetNSPath
		}
		jDrives := make([]fcnode.ExtraDrive, 0, len(extraDrives))
		for _, ed := range extraDrives {
			jDrives = append(jDrives, fcnode.ExtraDrive{
				DriveID:    ed.ID,
				HostPath:   ed.HostPath,
				IsReadOnly: ed.ReadOnly,
			})
		}

		proc, err := d.cfg.Launcher.LaunchJailer(ctx, fcnode.JailerOptions{
			ID:            prep.ID,
			Firecracker:   d.cfg.FirecrackerBin,
			Jailer:        d.cfg.JailerBin,
			ChrootBaseDir: d.cfg.ChrootBaseDir,
			VCPUs:         vcpus,
			MemoryMB:      memMB,
			KernelSrcPath: prep.KernelPath,
			RootfsSrcPath: prep.RootfsPath,
			BootArgs:      bootArgs,
			TapName:       tapName,
			MAC:           mac,
			NetNS:         netNS,
			ExtraDrives:   jDrives,
		})
		if err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("launch jailed firecracker: %w", err)
		}

		apiSock := proc.APISock()
		if apiSock == "" {
			apiSock = prep.SocketPath
		}
		vsockUDS := proc.VsockUDS()
		if vsockUDS == "" {
			vsockUDS = prep.VsockPath
		}
		if err := d.cfg.WaitForSocket(apiSock, d.cfg.SocketWaitTimeout); err != nil {
			_ = proc.Stop(defaultGracefulWait)
			_ = proc.Cleanup()
			return runtime.RuntimeHandle{}, fmt.Errorf("wait for jailed api socket: %w", err)
		}

		d.trackProcess(prep.ID, proc)
		return runtime.RuntimeHandle{
			PID:        proc.PID(),
			RuntimeID:  prep.ID,
			SocketPath: apiSock,
			VsockPath:  vsockUDS,
			VsockCID:   cid,
		}, nil
	}

	if prep.KernelPath == "" || prep.RootfsPath == "" {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: kernel_path and rootfs_path are required", runtime.ErrInvalidSpec)
	}
	socketPath := prep.SocketPath
	if socketPath == "" && prep.Dir != "" {
		socketPath = filepath.Join(prep.Dir, "fc.sock")
	}
	vsockPath := prep.VsockPath
	if vsockPath == "" && prep.Dir != "" {
		vsockPath = filepath.Join(prep.Dir, "vsock.sock")
	}

	proc, err := d.cfg.Launcher.LaunchDirect(ctx, LaunchOptions{
		ID:         prep.ID,
		BinaryPath: d.cfg.FirecrackerBin,
		SocketPath: socketPath,
		LogPath:    prep.LogPath,
		Dir:        prep.Dir,
	})
	if err != nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("launch firecracker: %w", err)
	}

	cleanup := func() {
		_ = proc.Stop(defaultGracefulWait)
		_ = proc.Cleanup()
	}

	if err := d.cfg.WaitForSocket(socketPath, d.cfg.SocketWaitTimeout); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("wait for firecracker api socket: %w", err)
	}

	api := d.cfg.APIClientFactory(socketPath)
	if err := api.SetMachineConfig(ctx, fcclient.MachineConfig{
		VCPUCount:  vcpus,
		MemSizeMiB: memMB,
	}); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("configure machine: %w", err)
	}
	if err := api.SetBootSource(ctx, fcclient.BootSource{
		KernelImagePath: prep.KernelPath,
		BootArgs:        bootArgs,
	}); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("configure boot source: %w", err)
	}
	if err := api.AttachDrive(ctx, fcclient.Drive{
		DriveID:      defaultRootfsDriveID,
		PathOnHost:   prep.RootfsPath,
		IsRootDevice: true,
		IsReadOnly:   false,
	}); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("attach rootfs drive: %w", err)
	}
	for _, ed := range extraDrives {
		if err := api.AttachDrive(ctx, fcclient.Drive{
			DriveID:      ed.ID,
			PathOnHost:   ed.HostPath,
			IsRootDevice: false,
			IsReadOnly:   ed.ReadOnly,
		}); err != nil {
			cleanup()
			return runtime.RuntimeHandle{}, fmt.Errorf("attach drive %s: %w", ed.ID, err)
		}
	}
	if net != nil && net.TAPName != "" {
		if err := api.AttachNetworkInterface(ctx, fcclient.NetworkInterface{
			IfaceID:     defaultIfaceID,
			GuestMAC:    net.MAC,
			HostDevName: net.TAPName,
		}); err != nil {
			cleanup()
			return runtime.RuntimeHandle{}, fmt.Errorf("attach network interface: %w", err)
		}
	}
	if vsockPath != "" {
		if err := api.SetVsock(ctx, fcclient.VsockConfig{
			VsockID:  defaultVsockID,
			GuestCID: cid,
			UdsPath:  vsockPath,
		}); err != nil {
			cleanup()
			return runtime.RuntimeHandle{}, fmt.Errorf("configure vsock: %w", err)
		}
	}
	if err := api.StartInstance(ctx); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("start firecracker instance: %w", err)
	}

	d.trackProcess(prep.ID, proc)
	return runtime.RuntimeHandle{
		PID:        proc.PID(),
		RuntimeID:  prep.ID,
		SocketPath: socketPath,
		VsockPath:  vsockPath,
		VsockCID:   cid,
	}, nil
}

// Stop gracefully shuts down the microVM and terminates the host Firecracker process.
func (d *Driver) Stop(ctx context.Context, inst *runtime.SandboxInstance, timeout time.Duration) error {
	if inst == nil || inst.ID == "" {
		return fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	if timeout <= 0 {
		timeout = d.cfg.DefaultStopTimeout
	}

	// Best-effort graceful guest shutdown via agent, then Ctrl+Alt+Del.
	graceWait := timeout / 3
	if graceWait > defaultGracefulWait {
		graceWait = defaultGracefulWait
	}
	if graceWait > 0 && inst.Handle.VsockPath != "" {
		shutCtx, cancel := context.WithTimeout(ctx, graceWait)
		_ = d.cfg.AgentClientFactory(inst.Handle.VsockPath, d.cfg.VsockPort).Shutdown(shutCtx)
		cancel()
	}
	if graceWait > 0 && inst.Handle.SocketPath != "" {
		cadCtx, cancel := context.WithTimeout(ctx, graceWait)
		_ = d.cfg.APIClientFactory(inst.Handle.SocketPath).SendCtrlAltDel(cadCtx)
		cancel()
	}

	d.mu.Lock()
	proc := d.procs[inst.ID]
	delete(d.procs, inst.ID)
	delete(d.paused, inst.ID)
	d.mu.Unlock()

	if proc != nil {
		return proc.Stop(timeout)
	}

	if inst.Handle.PID > 0 && d.cfg.ProcessAlive(inst.Handle.PID) {
		return d.stopExternalPID(inst.Handle.PID, timeout)
	}
	return nil
}

func (d *Driver) stopExternalPID(pid int, timeout time.Duration) error {
	_ = d.cfg.SignalProcess(pid, syscall.SIGTERM)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !d.cfg.ProcessAlive(pid) {
			return nil
		}
		time.Sleep(defaultPollInterval)
	}
	_ = d.cfg.SignalProcess(pid, syscall.SIGKILL)
	if !d.cfg.ProcessAlive(pid) {
		return nil
	}
	return fmt.Errorf("process %d did not exit within %v after SIGTERM, sent SIGKILL", pid, timeout)
}

// Delete stops the sandbox, cleans up any jailer mounts/chroots, and removes its sandbox directory.
func (d *Driver) Delete(ctx context.Context, inst *runtime.SandboxInstance) error {
	if inst == nil || inst.ID == "" {
		return fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}

	d.mu.Lock()
	proc := d.procs[inst.ID]
	d.mu.Unlock()

	stopErr := d.Stop(ctx, inst, d.cfg.DefaultStopTimeout)
	var cleanupErr error
	if proc != nil {
		cleanupErr = proc.Cleanup()
	}

	if inst.Handle.SocketPath != "" {
		_ = os.Remove(inst.Handle.SocketPath)
	}
	if inst.Handle.VsockPath != "" {
		_ = os.Remove(inst.Handle.VsockPath)
	}
	if inst.Dir != "" {
		if err := os.RemoveAll(inst.Dir); err != nil && cleanupErr == nil {
			cleanupErr = fmt.Errorf("remove sandbox dir %s: %w", inst.Dir, err)
		}
	}

	if cleanupErr != nil {
		return cleanupErr
	}
	return stopErr
}

// Status inspects the tracked process or recorded PID to report the sandbox's runtime state.
func (d *Driver) Status(ctx context.Context, inst *runtime.SandboxInstance) (runtime.RuntimeState, error) {
	if err := ctx.Err(); err != nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, err.Error()), err
	}
	if inst == nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, "nil instance"), fmt.Errorf("%w: sandbox instance is nil", runtime.ErrInvalidSpec)
	}

	d.mu.Lock()
	proc := d.procs[inst.ID]
	isPaused := d.paused[inst.ID]
	d.mu.Unlock()

	if proc != nil {
		select {
		case <-proc.Exited():
			d.mu.Lock()
			delete(d.procs, inst.ID)
			delete(d.paused, inst.ID)
			d.mu.Unlock()
			return runtime.NewRuntimeState(runtime.StateStopped, 0, "process exited"), nil
		default:
			if isPaused {
				return runtime.NewRuntimeState(runtime.StatePaused, proc.PID(), "paused"), nil
			}
			return runtime.NewRuntimeState(runtime.StateRunning, proc.PID(), "running"), nil
		}
	}

	if inst.Handle.PID > 0 {
		if d.cfg.ProcessAlive(inst.Handle.PID) {
			if isPaused {
				return runtime.NewRuntimeState(runtime.StatePaused, inst.Handle.PID, "paused"), nil
			}
			return runtime.NewRuntimeState(runtime.StateRunning, inst.Handle.PID, "process alive"), nil
		}
		return runtime.NewRuntimeState(runtime.StateStopped, 0, "process not running"), nil
	}

	return runtime.NewRuntimeState(runtime.StateStopped, 0, "no runtime pid"), nil
}

// Reconcile checks each known Firecracker sandbox and emits drift events.
func (d *Driver) Reconcile(ctx context.Context, known []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error) {
	events := make([]runtime.ReconcileEvent, 0, len(known))
	for i := range known {
		if err := ctx.Err(); err != nil {
			return events, err
		}
		inst := known[i]
		st, err := d.Status(ctx, &inst)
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
			Kind:      runtime.KindFirecracker,
			State:     st,
			Action:    action,
			Detail:    st.Detail,
			Err:       err,
		})
	}
	return events, nil
}

// Exec runs a command inside the microVM using compute-agent over virtio-vsock.
func (d *Driver) Exec(ctx context.Context, inst *runtime.SandboxInstance, req runtime.ExecRequest) (runtime.ExecResult, error) {
	if inst == nil {
		return runtime.ExecResult{}, fmt.Errorf("%w: sandbox instance is nil", runtime.ErrInvalidSpec)
	}
	if len(req.Command) == 0 {
		return runtime.ExecResult{}, fmt.Errorf("%w: exec command must not be empty", runtime.ErrInvalidSpec)
	}
	if inst.Handle.VsockPath == "" {
		return runtime.ExecResult{}, fmt.Errorf("%w: vsock path unavailable for sandbox %s", runtime.ErrNotFound, inst.ID)
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	timeoutSec := 0
	if req.Timeout > 0 {
		timeoutSec = int((req.Timeout + time.Second - 1) / time.Second)
	}

	agentReq := agent.Request{
		Action:     agent.ActionExec,
		Cmd:        req.Command,
		Env:        req.Env,
		WorkDir:    req.WorkDir,
		Stdin:      string(req.Stdin),
		TimeoutSec: timeoutSec,
	}

	start := time.Now()
	res, err := d.cfg.AgentClientFactory(inst.Handle.VsockPath, d.cfg.VsockPort).Exec(execCtx, agentReq)
	elapsed := time.Since(start)
	if res == nil {
		return runtime.ExecResult{Duration: elapsed}, err
	}

	duration := elapsed
	if res.DurationMS > 0 {
		duration = time.Duration(res.DurationMS) * time.Millisecond
	}
	return runtime.ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   []byte(res.Stdout),
		Stderr:   []byte(res.Stderr),
		Duration: duration,
	}, err
}

// OpenConsole opens an interactive PTY stream to the microVM via compute-agent exec_stream.
func (d *Driver) OpenConsole(ctx context.Context, inst *runtime.SandboxInstance, opts runtime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if inst == nil {
		return nil, fmt.Errorf("%w: sandbox instance is nil", runtime.ErrInvalidSpec)
	}
	if d.cfg.ConsoleOpener != nil {
		return d.cfg.ConsoleOpener(ctx, inst, opts)
	}
	if inst.Handle.VsockPath == "" {
		return nil, fmt.Errorf("%w: vsock path unavailable for sandbox %s", runtime.ErrNotFound, inst.ID)
	}

	rows, cols := opts.Rows, opts.Cols
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}

	sess, err := d.cfg.AgentClientFactory(inst.Handle.VsockPath, d.cfg.VsockPort).StartStreamSession(ctx, agent.Request{
		Action: agent.ActionExecStream,
		Cmd:    []string{"/bin/sh"},
		PTY:    true,
		Rows:   rows,
		Cols:   cols,
	})
	if err != nil {
		return nil, fmt.Errorf("open console stream: %w", err)
	}
	return &streamConsole{sess: sess}, nil
}

// ExportTemplate copies a stopped microVM rootfs ext4 disk (reflink/sparse-aware)
// to dest.OutputPath and returns its byte size and SHA-256 digest.
func (d *Driver) ExportTemplate(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.ExportDest) (runtime.ExportResult, error) {
	if err := ctx.Err(); err != nil {
		return runtime.ExportResult{}, err
	}
	if inst == nil || inst.RootfsPath == "" {
		return runtime.ExportResult{}, fmt.Errorf("%w: sandbox rootfs_path is required", runtime.ErrInvalidSpec)
	}
	if dest.OutputPath == "" {
		return runtime.ExportResult{}, fmt.Errorf("%w: export output_path is required", runtime.ErrInvalidSpec)
	}

	st, err := d.Status(ctx, inst)
	if err != nil {
		return runtime.ExportResult{}, err
	}
	if st.Running || st.Paused {
		return runtime.ExportResult{}, fmt.Errorf("cannot export template while sandbox %s is %s", inst.ID, st.State())
	}

	if err := os.MkdirAll(filepath.Dir(dest.OutputPath), 0755); err != nil {
		return runtime.ExportResult{}, fmt.Errorf("create export dir: %w", err)
	}
	if err := d.cfg.CopyFile(inst.RootfsPath, dest.OutputPath); err != nil {
		return runtime.ExportResult{}, fmt.Errorf("copy rootfs to %s: %w", dest.OutputPath, err)
	}

	size, digest, err := hashFileSHA256(dest.OutputPath)
	if err != nil {
		return runtime.ExportResult{}, fmt.Errorf("hash exported rootfs %s: %w", dest.OutputPath, err)
	}

	format := dest.Format
	if format == "" {
		format = "ext4"
	}
	return runtime.ExportResult{
		Path:      dest.OutputPath,
		Digest:    "sha256:" + digest,
		SizeBytes: size,
		Format:    format,
	}, nil
}

// Suspend pauses the microVM and creates a full Firecracker memory + state snapshot.
func (d *Driver) Suspend(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.SuspendDest) (runtime.SuspendResult, error) {
	if inst == nil || inst.ID == "" {
		return runtime.SuspendResult{}, fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	if inst.Handle.SocketPath == "" {
		return runtime.SuspendResult{}, fmt.Errorf("%w: api socket path unavailable for sandbox %s", runtime.ErrNotFound, inst.ID)
	}

	snapPath, memPath, err := resolveSuspendPaths(dest)
	if err != nil {
		return runtime.SuspendResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(snapPath), 0755); err != nil {
		return runtime.SuspendResult{}, fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(memPath), 0755); err != nil {
		return runtime.SuspendResult{}, fmt.Errorf("create memory snapshot dir: %w", err)
	}

	api := d.cfg.APIClientFactory(inst.Handle.SocketPath)
	if err := api.Pause(ctx); err != nil {
		return runtime.SuspendResult{}, fmt.Errorf("pause microvm: %w", err)
	}
	if err := api.CreateSnapshot(ctx, snapPath, memPath); err != nil {
		// Best-effort resume so the microVM is not left stranded paused.
		_ = api.Resume(context.Background())
		return runtime.SuspendResult{}, fmt.Errorf("create snapshot: %w", err)
	}

	d.mu.Lock()
	d.paused[inst.ID] = true
	d.mu.Unlock()

	var totalSize int64
	if fi, err := os.Stat(snapPath); err == nil {
		totalSize += fi.Size()
	}
	if fi, err := os.Stat(memPath); err == nil {
		totalSize += fi.Size()
	}

	return runtime.SuspendResult{
		SnapshotPath: snapPath,
		MemFilePath:  memPath,
		SizeBytes:    totalSize,
	}, nil
}

// Resume spawns a Firecracker process and restores a microVM from snapshot and memory files.
func (d *Driver) Resume(ctx context.Context, spec runtime.SandboxSpec, src runtime.SuspendDest, net *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if err := ctx.Err(); err != nil {
		return runtime.RuntimeHandle{}, err
	}
	if err := validateSandboxID(spec.ID); err != nil {
		return runtime.RuntimeHandle{}, err
	}

	snapPath, memPath, err := resolveSuspendPaths(src)
	if err != nil {
		return runtime.RuntimeHandle{}, err
	}

	dir, err := d.sandboxDir(spec.ID, spec.RootDir)
	if err != nil {
		return runtime.RuntimeHandle{}, err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("create sandbox dir %s: %w", dir, err)
	}

	cid := agent.AllocateGuestCID(spec.ID)
	useJailer := spec.UseJailer || d.cfg.UseJailer

	var proc Process
	var apiSock, vsockPath string
	loadSnapPath, loadMemPath := snapPath, memPath
	loadVsockPath := ""

	if useJailer {
		vcpus := spec.VCPUs
		if vcpus <= 0 {
			vcpus = 1
		}
		memMB := spec.MemoryMB
		if memMB <= 0 {
			memMB = 512
		}
		var tapName, mac, netNS string
		if net != nil {
			tapName = net.TAPName
			mac = net.MAC
			netNS = net.NetNSPath
		}
		jDrives := make([]fcnode.ExtraDrive, 0, len(spec.ExtraDrives))
		for _, ed := range spec.ExtraDrives {
			jDrives = append(jDrives, fcnode.ExtraDrive{
				DriveID:    ed.ID,
				HostPath:   ed.HostPath,
				IsReadOnly: ed.ReadOnly,
			})
		}

		proc, err = d.cfg.Launcher.LaunchJailer(ctx, fcnode.JailerOptions{
			ID:              spec.ID,
			Firecracker:     d.cfg.FirecrackerBin,
			Jailer:          d.cfg.JailerBin,
			ChrootBaseDir:   d.cfg.ChrootBaseDir,
			VCPUs:           vcpus,
			MemoryMB:        memMB,
			RootfsSrcPath:   spec.RootfsPath,
			TapName:         tapName,
			MAC:             mac,
			NetNS:           netNS,
			ExtraDrives:     jDrives,
			IsResume:        true,
			SnapshotSrcPath: snapPath,
			MemFileSrcPath:  memPath,
		})
		if err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("launch jailed firecracker for resume: %w", err)
		}
		apiSock = proc.APISock()
		vsockPath = proc.VsockUDS()
		loadSnapPath = "/snapshot"
		loadMemPath = "/mem"
		loadVsockPath = "/vsock.sock"
	} else {
		apiSock = filepath.Join(dir, "fc.sock")
		vsockPath = filepath.Join(dir, "vsock.sock")
		loadVsockPath = vsockPath
		proc, err = d.cfg.Launcher.LaunchDirect(ctx, LaunchOptions{
			ID:         spec.ID,
			BinaryPath: d.cfg.FirecrackerBin,
			SocketPath: apiSock,
			LogPath:    filepath.Join(dir, "firecracker.log"),
			Dir:        dir,
		})
		if err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("launch firecracker for resume: %w", err)
		}
	}

	cleanup := func() {
		_ = proc.Stop(defaultGracefulWait)
		_ = proc.Cleanup()
	}

	if err := d.cfg.WaitForSocket(apiSock, d.cfg.SocketWaitTimeout); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("wait for resume api socket: %w", err)
	}

	params := fcclient.SnapshotLoadParams{
		SnapshotPath: loadSnapPath,
		MemFilePath:  loadMemPath,
		ResumeVM:     true,
	}
	if net != nil && net.TAPName != "" {
		params.NetworkOverrides = []fcclient.NetworkOverride{
			{IfaceID: defaultIfaceID, HostDevName: net.TAPName},
		}
	}
	if loadVsockPath != "" {
		params.VsockOverride = &fcclient.VsockOverride{UdsPath: loadVsockPath}
	}

	if err := d.cfg.APIClientFactory(apiSock).LoadSnapshotWithOptions(ctx, params); err != nil {
		cleanup()
		return runtime.RuntimeHandle{}, fmt.Errorf("load snapshot: %w", err)
	}

	d.trackProcess(spec.ID, proc)
	return runtime.RuntimeHandle{
		PID:        proc.PID(),
		RuntimeID:  spec.ID,
		SocketPath: apiSock,
		VsockPath:  vsockPath,
		VsockCID:   cid,
	}, nil
}

func (d *Driver) trackProcess(id string, proc Process) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.procs[id] = proc
	delete(d.paused, id)
}

func (d *Driver) sandboxDir(id, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if d.cfg.WorkDir == "" {
		return "", fmt.Errorf("%w: root_dir or driver WorkDir is required", runtime.ErrInvalidSpec)
	}
	return filepath.Join(d.cfg.WorkDir, id), nil
}

func validateSandboxID(id string) error {
	if id == "" || strings.ContainsAny(id, "/\\") || strings.Contains(id, "..") {
		return fmt.Errorf("%w: invalid sandbox id %q", runtime.ErrInvalidSpec, id)
	}
	clean := filepath.Clean(id)
	if clean == "." || clean == ".." {
		return fmt.Errorf("%w: invalid sandbox id %q", runtime.ErrInvalidSpec, id)
	}
	return nil
}

func resolveSuspendPaths(dest runtime.SuspendDest) (snapshotPath, memFilePath string, err error) {
	snapshotPath = dest.SnapshotPath
	memFilePath = dest.MemFilePath
	if dest.Dir != "" {
		if snapshotPath == "" {
			snapshotPath = filepath.Join(dest.Dir, "snapshot")
		}
		if memFilePath == "" {
			memFilePath = filepath.Join(dest.Dir, "mem")
		}
	}
	if snapshotPath == "" || memFilePath == "" {
		return "", "", fmt.Errorf("%w: snapshot_path and mem_file_path (or dir) are required", runtime.ErrInvalidSpec)
	}
	return snapshotPath, memFilePath, nil
}

func hashFileSHA256(path string) (int64, string, error) {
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
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func copyMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src)+5)
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func parseIntMeta(meta map[string]string, key string, fallback int) int {
	if meta == nil {
		return fallback
	}
	v, err := strconv.Atoi(meta[key])
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func parseExtraDrivesMeta(raw string) []runtime.DriveSpec {
	if raw == "" {
		return nil
	}
	var drives []runtime.DriveSpec
	if err := json.Unmarshal([]byte(raw), &drives); err != nil {
		return nil
	}
	return drives
}

// defaultLauncher delegates direct launches to internal/firecracker and jailed launches to internal/node/runtime/firecracker.
type defaultLauncher struct{}

func (defaultLauncher) LaunchDirect(_ context.Context, opts LaunchOptions) (Process, error) {
	cmd, err := fcclient.LaunchProcess(opts.BinaryPath, opts.SocketPath, opts.ID, opts.LogPath)
	if err != nil {
		return nil, err
	}
	p := &directProcess{
		cmd:      cmd,
		apiSock:  opts.SocketPath,
		exitCh:   make(chan struct{}),
		stopKill: defaultSignalProcess,
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exitCh)
	}()
	return p, nil
}

func (defaultLauncher) LaunchJailer(ctx context.Context, opts fcnode.JailerOptions) (Process, error) {
	ip, err := fcnode.LaunchJailer(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &jailerProcess{ip: ip}, nil
}

type directProcess struct {
	cmd      *exec.Cmd
	apiSock  string
	vsockUDS string
	exitCh   chan struct{}
	waitErr  error
	stopKill func(pid int, sig syscall.Signal) error
}

func (p *directProcess) PID() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}
func (p *directProcess) APISock() string         { return p.apiSock }
func (p *directProcess) VsockUDS() string        { return p.vsockUDS }
func (p *directProcess) Exited() <-chan struct{} { return p.exitCh }
func (p *directProcess) Wait() error {
	<-p.exitCh
	return p.waitErr
}
func (p *directProcess) Stop(timeout time.Duration) error {
	pid := p.PID()
	if pid <= 0 {
		return nil
	}
	select {
	case <-p.exitCh:
		return nil
	default:
	}
	_ = p.stopKill(pid, syscall.SIGTERM)
	select {
	case <-p.exitCh:
		return nil
	case <-time.After(timeout):
		_ = p.stopKill(pid, syscall.SIGKILL)
		select {
		case <-p.exitCh:
		case <-time.After(500 * time.Millisecond):
		}
		return fmt.Errorf("firecracker pid %d did not terminate within %v, killed with SIGKILL", pid, timeout)
	}
}
func (p *directProcess) Cleanup() error {
	if p.apiSock != "" {
		_ = os.Remove(p.apiSock)
	}
	return nil
}

type jailerProcess struct {
	ip *fcnode.InstanceProcess
}

func (p *jailerProcess) PID() int                         { return p.ip.PID }
func (p *jailerProcess) APISock() string                  { return p.ip.APISock }
func (p *jailerProcess) VsockUDS() string                 { return p.ip.VsockUDS }
func (p *jailerProcess) Exited() <-chan struct{}          { return p.ip.Exited() }
func (p *jailerProcess) Wait() error                      { return p.ip.Wait() }
func (p *jailerProcess) Stop(timeout time.Duration) error { return p.ip.Stop(timeout) }
func (p *jailerProcess) Cleanup() error                   { return p.ip.Cleanup() }

type streamConsole struct {
	sess   *agent.StreamSession
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (c *streamConsole) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.buf.Len() > 0 {
		return c.buf.Read(p)
	}
	if c.closed {
		return 0, io.EOF
	}
	for {
		frame, err := c.sess.ReadFrame()
		if err != nil {
			return 0, err
		}
		switch frame.Type {
		case agent.FrameStdout, agent.FrameStderr:
			if frame.Data != "" {
				c.buf.WriteString(frame.Data)
				return c.buf.Read(p)
			}
		case agent.FrameExit:
			c.closed = true
			return 0, io.EOF
		case agent.FrameError:
			c.closed = true
			if frame.Error != "" {
				return 0, errors.New(frame.Error)
			}
			return 0, io.EOF
		}
	}
}

func (c *streamConsole) Write(p []byte) (int, error) {
	if err := c.sess.SendStdin(string(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *streamConsole) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return c.sess.Close()
}
