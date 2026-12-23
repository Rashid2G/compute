package qemu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Rashid2G/compute/internal/agent"
	"github.com/Rashid2G/compute/internal/runtime"
)

const (
	defaultQEMUBinAmd64  = "qemu-system-x86_64"
	defaultQEMUBinArm64  = "qemu-system-aarch64"
	defaultSocketTimeout = 5 * time.Second
	defaultStopTimeout   = 10 * time.Second
	defaultCIDRetries    = 5

	metaSerialSock    = "serial_sock"
	metaBaseRootfs    = "base_rootfs"
	metaOVMFVars      = "ovmf_vars"
	metaStartupScript = "startup_script"
	metaForce         = "force"
	metaCloneFromDisk = "clone_from_disk"
	metaQMPSock       = "qmp_sock"
)

var (
	defaultOVMFCodePaths = []string{
		"/usr/share/OVMF/OVMF_CODE.fd",
		"/usr/share/OVMF/OVMF_CODE_4M.fd",
		"/usr/share/edk2/ovmf/OVMF_CODE.fd",
		"/usr/share/AAVMF/AAVMF_CODE.fd",
		"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",
	}
	defaultOVMFVarsPaths = []string{
		"/usr/share/OVMF/OVMF_VARS.fd",
		"/usr/share/OVMF/OVMF_VARS_4M.fd",
		"/usr/share/edk2/ovmf/OVMF_VARS.fd",
		"/usr/share/AAVMF/AAVMF_VARS.fd",
	}

	safeMachineRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	safeRunAsRe   = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)
	validDisplays = map[string]bool{
		"":          true,
		"none":      true,
		"vnc":       true,
		"spice-app": true,
		"gtk":       true,
		"sdl":       true,
		"curses":    true,
	}
)

// RuntimeConfig holds typed QEMU-specific options parsed from SandboxSpec.Metadata.
type RuntimeConfig struct {
	UEFI    bool   `json:"uefi,omitempty"`
	ISOPath string `json:"iso_path,omitempty"`
	Machine string `json:"machine,omitempty"`
	Display string `json:"display,omitempty"`
	Emulate bool   `json:"emulate,omitempty"`
	RunAs   string `json:"run_as,omitempty"`
}

// ParseRuntimeConfig extracts and strictly validates QEMU runtime options from metadata.
func ParseRuntimeConfig(meta map[string]string) (RuntimeConfig, error) {
	var rc RuntimeConfig
	if len(meta) == 0 {
		return rc, nil
	}

	if v, ok := meta["uefi"]; ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return rc, fmt.Errorf("%w: invalid uefi value %q: %v", runtime.ErrInvalidSpec, v, err)
		}
		rc.UEFI = b
	}

	if v, ok := meta["emulate"]; ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return rc, fmt.Errorf("%w: invalid emulate value %q: %v", runtime.ErrInvalidSpec, v, err)
		}
		rc.Emulate = b
	}

	if v, ok := meta["iso_path"]; ok && strings.TrimSpace(v) != "" {
		iso := strings.TrimSpace(v)
		if !filepath.IsAbs(iso) {
			return rc, fmt.Errorf("%w: iso_path must be an absolute path: %q", runtime.ErrInvalidSpec, iso)
		}
		if strings.ContainsAny(iso, "\x00,\n\r") || strings.HasPrefix(iso, "-") {
			return rc, fmt.Errorf("%w: iso_path contains forbidden characters: %q", runtime.ErrInvalidSpec, iso)
		}
		rc.ISOPath = filepath.Clean(iso)
	}

	if v, ok := meta["machine"]; ok && strings.TrimSpace(v) != "" {
		m := strings.TrimSpace(v)
		if strings.HasPrefix(m, "-") || !safeMachineRe.MatchString(m) {
			return rc, fmt.Errorf("%w: invalid machine type %q", runtime.ErrInvalidSpec, m)
		}
		rc.Machine = m
	}

	if v, ok := meta["display"]; ok && strings.TrimSpace(v) != "" {
		d := strings.ToLower(strings.TrimSpace(v))
		if !validDisplays[d] {
			return rc, fmt.Errorf("%w: unsupported display mode %q", runtime.ErrInvalidSpec, d)
		}
		rc.Display = d
	}

	if v, ok := meta["run_as"]; ok && strings.TrimSpace(v) != "" {
		u := strings.TrimSpace(v)
		if strings.HasPrefix(u, "-") || !safeRunAsRe.MatchString(u) {
			return rc, fmt.Errorf("%w: invalid run_as value %q", runtime.ErrInvalidSpec, u)
		}
		rc.RunAs = u
	}

	return rc, nil
}

// ProcessHandle represents a spawned QEMU process.
type ProcessHandle interface {
	PID() int
	Exited() <-chan struct{}
	Wait() error
	Signal(sig syscall.Signal) error
	Kill() error
	Stderr() string
}

// LaunchRequest describes a QEMU invocation passed to ProcessStarter.
type LaunchRequest struct {
	Binary     string
	Args       []string
	ExtraFiles []*os.File
	LogPath    string
}

// ProcessStarter spawns a QEMU process using an argv slice and optional ExtraFiles.
type ProcessStarter interface {
	Start(ctx context.Context, req LaunchRequest) (ProcessHandle, error)
}

type execProcessHandle struct {
	cmd    *exec.Cmd
	exited chan struct{}
	errMu  sync.Mutex
	err    error
	stderr *bytes.Buffer
	logF   *os.File
}

func (p *execProcessHandle) PID() int {
	if p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

func (p *execProcessHandle) Exited() <-chan struct{} {
	return p.exited
}

func (p *execProcessHandle) Wait() error {
	<-p.exited
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.err
}

func (p *execProcessHandle) Signal(sig syscall.Signal) error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Signal(sig)
}

func (p *execProcessHandle) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

func (p *execProcessHandle) Stderr() string {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	if p.stderr == nil {
		return ""
	}
	return p.stderr.String()
}

type defaultProcessStarter struct{}

func (defaultProcessStarter) Start(ctx context.Context, req LaunchRequest) (ProcessHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Do not bind the long-lived QEMU VM process to the startup request context;
	// ctx only bounds startup readiness wait.
	cmd := exec.Command(req.Binary, req.Args...)
	cmd.ExtraFiles = req.ExtraFiles

	var stderrBuf bytes.Buffer
	var logF *os.File
	if req.LogPath != "" {
		if f, err := os.OpenFile(req.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			logF = f
			cmd.Stdout = f
			cmd.Stderr = io.MultiWriter(f, &stderrBuf)
		} else {
			cmd.Stderr = &stderrBuf
		}
	} else {
		cmd.Stderr = &stderrBuf
	}

	if err := cmd.Start(); err != nil {
		if logF != nil {
			_ = logF.Close()
		}
		return nil, err
	}

	h := &execProcessHandle{
		cmd:    cmd,
		exited: make(chan struct{}),
		stderr: &stderrBuf,
		logF:   logF,
	}
	go func() {
		err := cmd.Wait()
		h.errMu.Lock()
		h.err = err
		h.errMu.Unlock()
		if h.logF != nil {
			_ = h.logF.Close()
		}
		close(h.exited)
	}()
	return h, nil
}

// AgentClient is the minimal interface used by Driver.Exec to invoke compute-agent.
type AgentClient interface {
	Exec(ctx context.Context, req agent.Request) (*agent.Response, error)
}

// Config configures a QEMU runtime.Driver. Nil hooks default to production implementations.
type Config struct {
	QEMUBin            string
	QEMUImgBin         string
	WorkDir            string
	AgentBinaryPath    string
	ResolveAgentBinary func() string
	VsockPort          int
	OVMFCodePaths      []string
	OVMFVarsPaths      []string
	SocketWaitTimeout  time.Duration
	DefaultStopTimeout time.Duration
	SandboxSeccomp     bool

	ProbeFunc          func(ctx context.Context) runtime.Capabilities
	CmdRunner          CommandRunner
	ProcessStarter     ProcessStarter
	OpenTAPFn          func(name string) (*os.File, error)
	OpenVhostVsockFn   func() (*os.File, error)
	QMPDialFn          func(ctx context.Context, sockPath string) (QMPConn, error)
	AgentClientFactory func(cid, port uint32) AgentClient
	ConsoleDialFn      func(ctx context.Context, sockPath string) (io.ReadWriteCloser, error)
	ProcessAlive       func(pid int) bool
	SignalProcess      func(pid int, sig syscall.Signal) error
	WaitForSocket      func(sockPath string, timeout time.Duration) error
	StatFn             func(path string) (os.FileInfo, error)
}

// Driver implements runtime.Driver for full QEMU virtual machines.
type Driver struct {
	cfg   Config
	cids  *CIDRegistry
	qcow2 *QCow2Manager

	mu    sync.Mutex
	procs map[string]ProcessHandle
}

var _ runtime.Driver = (*Driver)(nil)

// NewDriver constructs a QEMU runtime.Driver with production defaults for unset fields.
func NewDriver(cfg Config) *Driver {
	if strings.TrimSpace(cfg.QEMUBin) == "" {
		if goruntime.GOARCH == "arm64" {
			cfg.QEMUBin = defaultQEMUBinArm64
		} else {
			cfg.QEMUBin = defaultQEMUBinAmd64
		}
	}
	if strings.TrimSpace(cfg.QEMUImgBin) == "" {
		cfg.QEMUImgBin = defaultQEMUImgBin
	}
	if cfg.VsockPort <= 0 {
		cfg.VsockPort = agent.DefaultVsockPort
	}
	if len(cfg.OVMFCodePaths) == 0 {
		cfg.OVMFCodePaths = defaultOVMFCodePaths
	}
	if len(cfg.OVMFVarsPaths) == 0 {
		cfg.OVMFVarsPaths = defaultOVMFVarsPaths
	}
	if cfg.SocketWaitTimeout <= 0 {
		cfg.SocketWaitTimeout = defaultSocketTimeout
	}
	if cfg.DefaultStopTimeout <= 0 {
		cfg.DefaultStopTimeout = defaultStopTimeout
	}
	if cfg.StatFn == nil {
		cfg.StatFn = os.Stat
	}
	if cfg.ProbeFunc == nil {
		bin := cfg.QEMUBin
		cfg.ProbeFunc = func(context.Context) runtime.Capabilities {
			return runtime.ProbeQEMU(bin)
		}
	}
	if cfg.ProcessStarter == nil {
		cfg.ProcessStarter = defaultProcessStarter{}
	}
	if cfg.OpenTAPFn == nil {
		cfg.OpenTAPFn = OpenTAP
	}
	if cfg.OpenVhostVsockFn == nil {
		cfg.OpenVhostVsockFn = OpenVhostVsock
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
	if cfg.ProcessAlive == nil {
		cfg.ProcessAlive = defaultProcessAlive
	}
	if cfg.SignalProcess == nil {
		cfg.SignalProcess = defaultSignalProcess
	}
	if cfg.WaitForSocket == nil {
		cfg.WaitForSocket = defaultWaitForSocket
	}

	return &Driver{
		cfg:   cfg,
		cids:  NewCIDRegistry(),
		qcow2: NewQCow2Manager(cfg.QEMUImgBin, cfg.CmdRunner),
		procs: make(map[string]ProcessHandle),
	}
}

// CIDs returns the driver's guest CID registry.
func (d *Driver) CIDs() *CIDRegistry {
	return d.cids
}

// QCow2 returns the driver's qcow2 overlay manager and backing-file refcounter.
func (d *Driver) QCow2() *QCow2Manager {
	return d.qcow2
}

// Kind returns runtime.KindQEMU.
func (d *Driver) Kind() runtime.Kind {
	return runtime.KindQEMU
}

// Probe reports QEMU host availability plus OVMF UEFI and vhost-vsock feature flags.
func (d *Driver) Probe(ctx context.Context) runtime.Capabilities {
	caps := d.cfg.ProbeFunc(ctx)
	caps.Kind = runtime.KindQEMU
	caps.SupportsSuspend = true
	if caps.Features == nil {
		caps.Features = make(map[string]bool)
	}
	_, ovmfOK := d.findFirstExisting(d.cfg.OVMFCodePaths)
	caps.Features["ovmf"] = ovmfOK

	_, err := d.cfg.StatFn("/dev/vhost-vsock")
	caps.Features["vhost_vsock"] = err == nil
	return caps
}

// Prepare creates the sandbox directory, qcow2 overlay (tracking backing-file refcount),
// pure-Go NoCloud cidata.iso seed image, and allocates a guest CID.
func (d *Driver) Prepare(ctx context.Context, spec runtime.SandboxSpec) (*runtime.PreparedSandbox, error) {
	if strings.TrimSpace(spec.ID) == "" {
		return nil, fmt.Errorf("%w: sandbox ID is required", runtime.ErrInvalidSpec)
	}
	if spec.VCPUs <= 0 {
		return nil, fmt.Errorf("%w: vcpus must be > 0", runtime.ErrInvalidSpec)
	}
	if spec.MemoryMB <= 0 {
		return nil, fmt.Errorf("%w: memory_mb must be > 0", runtime.ErrInvalidSpec)
	}

	rc, err := ParseRuntimeConfig(spec.Metadata)
	if err != nil {
		return nil, err
	}

	dir := spec.RootDir
	if dir == "" {
		if d.cfg.WorkDir == "" {
			return nil, fmt.Errorf("%w: sandbox root_dir or driver WorkDir is required", runtime.ErrInvalidSpec)
		}
		dir = filepath.Join(d.cfg.WorkDir, spec.ID)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create sandbox dir %q: %w", dir, err)
	}

	overlayPath := ""
	baseRootfs := ""
	cloneFromDisk := strings.TrimSpace(spec.Metadata[metaCloneFromDisk])
	if cloneFromDisk != "" {
		overlayPath = filepath.Join(dir, "disk.qcow2")
		if err := d.qcow2.CloneDisk(ctx, cloneFromDisk, overlayPath, spec.DiskSizeMB); err != nil {
			return nil, fmt.Errorf("clone qcow2 disk: %w", err)
		}
	} else if strings.TrimSpace(spec.RootfsPath) != "" {
		baseRootfs = filepath.Clean(spec.RootfsPath)
		overlayPath = filepath.Join(dir, "disk.qcow2")
		if err := d.qcow2.CreateOverlay(ctx, baseRootfs, overlayPath, spec.DiskSizeMB); err != nil {
			return nil, fmt.Errorf("prepare qcow2 overlay: %w", err)
		}
	}

	cid, err := d.cids.Allocate(spec.ID)
	if err != nil {
		if overlayPath != "" {
			_ = os.Remove(overlayPath)
			d.qcow2.UnregisterOverlay(overlayPath)
		}
		return nil, err
	}

	hostname := spec.Name
	if hostname == "" {
		hostname = spec.ID
	}
	agentPath := strings.TrimSpace(d.cfg.AgentBinaryPath)
	if agentPath == "" && d.cfg.ResolveAgentBinary != nil {
		agentPath = strings.TrimSpace(d.cfg.ResolveAgentBinary())
	}
	ciCfg := CloudInitConfig{
		InstanceID:      spec.ID,
		Hostname:        hostname,
		SSHPublicKey:    spec.SSHPublicKey,
		StartupScript:   spec.Metadata[metaStartupScript],
		AgentBinaryPath: agentPath,
		AgentPort:       uint32(d.cfg.VsockPort),
	}
	if spec.Net != nil {
		if spec.Net.CIDR != "" {
			ciCfg.StaticIP = spec.Net.CIDR
		} else {
			ciCfg.StaticIP = spec.Net.IP
		}
		ciCfg.Gateway = spec.Net.Gateway
		ciCfg.DNSServers = spec.Net.DNSServers
		ciCfg.MAC = spec.Net.MAC
	}

	seedPath := filepath.Join(dir, "cidata.iso")
	if err := GenerateSeedISO(seedPath, ciCfg); err != nil {
		d.cids.Release(spec.ID)
		if overlayPath != "" {
			_ = os.Remove(overlayPath)
			d.qcow2.UnregisterOverlay(overlayPath)
		}
		return nil, fmt.Errorf("generate cloud-init seed ISO: %w", err)
	}

	meta := make(map[string]string, len(spec.Metadata)+5)
	for k, v := range spec.Metadata {
		if k == metaCloneFromDisk {
			continue
		}
		meta[k] = v
	}
	meta["vcpus"] = strconv.Itoa(spec.VCPUs)
	meta["memory_mb"] = strconv.Itoa(spec.MemoryMB)
	meta[metaSerialSock] = filepath.Join(dir, "serial.sock")
	if baseRootfs != "" {
		meta[metaBaseRootfs] = baseRootfs
	}
	if rc.UEFI {
		if varsSrc, ok := d.findFirstExisting(d.cfg.OVMFVarsPaths); ok {
			varsDst := filepath.Join(dir, "OVMF_VARS.fd")
			if err := copyFile(varsSrc, varsDst); err != nil {
				d.cids.Release(spec.ID)
				_ = os.Remove(seedPath)
				if overlayPath != "" {
					_ = os.Remove(overlayPath)
					d.qcow2.UnregisterOverlay(overlayPath)
				}
				return nil, fmt.Errorf("copy OVMF vars firmware: %w", err)
			}
			meta[metaOVMFVars] = varsDst
		}
	}

	return &runtime.PreparedSandbox{
		ID:         spec.ID,
		Kind:       runtime.KindQEMU,
		Dir:        dir,
		RootfsPath: overlayPath,
		SocketPath: filepath.Join(dir, "qmp.sock"),
		VsockCID:   cid,
		ConfigPath: seedPath,
		LogPath:    filepath.Join(dir, "qemu.log"),
		Metadata:   meta,
	}, nil
}

// Start launches the QEMU process with safe argv construction, optional pre-opened
// TAP and vhost-vsock file descriptors via ExtraFiles, and automatic CID retry on EADDRINUSE.
func (d *Driver) Start(ctx context.Context, prep *runtime.PreparedSandbox, netCfg *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if prep == nil || strings.TrimSpace(prep.ID) == "" {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: prepared sandbox is required", runtime.ErrInvalidSpec)
	}

	rc, err := ParseRuntimeConfig(prep.Metadata)
	if err != nil {
		return runtime.RuntimeHandle{}, err
	}

	qmpSock := prep.SocketPath
	if qmpSock == "" {
		qmpSock = filepath.Join(prep.Dir, "qmp.sock")
	}
	serialSock := prep.Metadata[metaSerialSock]
	if serialSock == "" {
		serialSock = filepath.Join(prep.Dir, "serial.sock")
	}
	pidFile := filepath.Join(prep.Dir, "qemu.pid")

	cid := prep.VsockCID
	if cid < MinGuestCID {
		cid, err = d.cids.Allocate(prep.ID)
		if err != nil {
			return runtime.RuntimeHandle{}, err
		}
	} else {
		if rErr := d.cids.Reserve(prep.ID, cid); rErr != nil {
			cid, err = d.cids.Allocate(prep.ID)
			if err != nil {
				return runtime.RuntimeHandle{}, err
			}
		}
	}

	ovmfCode := ""
	ovmfVars := prep.Metadata[metaOVMFVars]
	if rc.UEFI {
		code, ok := d.findFirstExisting(d.cfg.OVMFCodePaths)
		if !ok {
			return runtime.RuntimeHandle{}, fmt.Errorf("%w: UEFI requested but no OVMF firmware found", runtime.ErrRuntimeUnavailable)
		}
		ovmfCode = code
	}

	var tapFile *os.File
	if netCfg != nil && strings.TrimSpace(netCfg.TAPName) != "" && d.cfg.OpenTAPFn != nil {
		f, err := d.cfg.OpenTAPFn(netCfg.TAPName)
		if err != nil {
			return runtime.RuntimeHandle{}, fmt.Errorf("open TAP %q: %w", netCfg.TAPName, err)
		}
		tapFile = f
		defer func() { _ = tapFile.Close() }()
	}

	var lastErr error
	for attempt := 0; attempt < defaultCIDRetries; attempt++ {
		var vhostFile *os.File
		if d.cfg.OpenVhostVsockFn != nil && cid >= MinGuestCID {
			vf, vErr := d.cfg.OpenVhostVsockFn()
			if vErr != nil {
				if errors.Is(vErr, os.ErrNotExist) || errors.Is(vErr, syscall.ENOENT) || errors.Is(vErr, syscall.ENODEV) {
					// Host kernel lacks /dev/vhost-vsock; continue booting QEMU without
					// vhost-vsock (QMP, serial console, and TAP/SSH remain available).
					d.cids.Release(prep.ID)
					cid = 0
				} else {
					return runtime.RuntimeHandle{}, fmt.Errorf("open /dev/vhost-vsock: %w", vErr)
				}
			} else {
				vhostFile = vf
			}
		}

		extraFiles := make([]*os.File, 0, 2)
		tapFDNum := -1
		vhostFDNum := -1
		if tapFile != nil {
			tapFDNum = 3 + len(extraFiles)
			extraFiles = append(extraFiles, tapFile)
		}
		if vhostFile != nil {
			vhostFDNum = 3 + len(extraFiles)
			extraFiles = append(extraFiles, vhostFile)
		}

		args := d.buildArgs(prep, rc, netCfg, cid, qmpSock, serialSock, pidFile, tapFDNum, vhostFDNum, ovmfCode, ovmfVars)

		_ = os.Remove(qmpSock)
		_ = os.Remove(serialSock)

		proc, startErr := d.cfg.ProcessStarter.Start(ctx, LaunchRequest{
			Binary:     d.cfg.QEMUBin,
			Args:       args,
			ExtraFiles: extraFiles,
			LogPath:    prep.LogPath,
		})
		// Parent no longer needs its duplicate of vhost-vsock FD once child started (or failed).
		if vhostFile != nil {
			_ = vhostFile.Close()
		}

		if startErr != nil {
			lastErr = startErr
			if isCIDCollision(startErr.Error()) && attempt+1 < defaultCIDRetries {
				newCID, allocErr := d.cids.ReallocateAfterCollision(prep.ID)
				if allocErr != nil {
					return runtime.RuntimeHandle{}, fmt.Errorf("CID reallocation failed: %w (last start error: %v)", allocErr, startErr)
				}
				cid = newCID
				continue
			}
			return runtime.RuntimeHandle{}, fmt.Errorf("start qemu: %w", startErr)
		}

		// Wait for QMP socket or early exit (which indicates a CID collision on vhost-vsock).
		waitErr := d.waitForQMPSockOrExit(ctx, qmpSock, proc)
		if waitErr != nil {
			_ = proc.Kill()
			<-proc.Exited()
			combined := waitErr.Error() + " " + proc.Stderr()
			lastErr = fmt.Errorf("%w: %s", waitErr, strings.TrimSpace(proc.Stderr()))
			if isCIDCollision(combined) && attempt+1 < defaultCIDRetries {
				newCID, allocErr := d.cids.ReallocateAfterCollision(prep.ID)
				if allocErr != nil {
					return runtime.RuntimeHandle{}, fmt.Errorf("CID reallocation failed: %w (last error: %v)", allocErr, lastErr)
				}
				cid = newCID
				continue
			}
			return runtime.RuntimeHandle{}, fmt.Errorf("qemu failed to become ready: %w", lastErr)
		}

		pid := proc.PID()
		if pid > 0 {
			_ = os.WriteFile(pidFile, []byte(strconv.Itoa(pid)+"\n"), 0o644)
		}
		prep.VsockCID = cid

		d.mu.Lock()
		d.procs[prep.ID] = proc
		d.mu.Unlock()

		return runtime.RuntimeHandle{
			PID:         pid,
			RuntimeID:   prep.ID,
			SocketPath:  qmpSock,
			ConsolePath: serialSock,
			VsockCID:    cid,
		}, nil
	}

	return runtime.RuntimeHandle{}, fmt.Errorf("qemu failed after %d CID collision retries: %w", defaultCIDRetries, lastErr)
}

func (d *Driver) buildArgs(
	prep *runtime.PreparedSandbox,
	rc RuntimeConfig,
	netCfg *runtime.NetAttachment,
	cid uint32,
	qmpSock, serialSock, pidFile string,
	tapFDNum, vhostFDNum int,
	ovmfCode, ovmfVars string,
) []string {
	vcpus := parsePositiveInt(prep.Metadata["vcpus"], 1)
	memMB := parsePositiveInt(prep.Metadata["memory_mb"], 512)

	machine := rc.Machine
	if machine == "" {
		if goruntime.GOARCH == "arm64" {
			machine = "virt"
		} else {
			machine = "q35"
		}
	}
	if rc.Emulate {
		machine += ",accel=tcg"
	} else {
		machine += ",accel=kvm"
	}

	display := rc.Display
	if display == "" {
		display = "none"
	}

	args := []string{
		"-name", prep.ID,
		"-machine", machine,
		"-cpu", cpuArg(rc.Emulate),
		"-smp", strconv.Itoa(vcpus),
		"-m", strconv.Itoa(memMB),
		"-display", display,
	}
	if display == "none" {
		args = append(args, "-nographic")
	}

	args = append(args,
		"-pidfile", pidFile,
		"-qmp", fmt.Sprintf("unix:%s,server=on,wait=off", qmpSock),
		"-chardev", fmt.Sprintf("socket,id=serial0,path=%s,server=on,wait=off", serialSock),
		"-serial", "chardev:serial0",
	)

	if rc.UEFI && ovmfCode != "" {
		args = append(args,
			"-drive", fmt.Sprintf("if=pflash,format=raw,readonly=on,file=%s", ovmfCode),
		)
		if ovmfVars != "" {
			args = append(args,
				"-drive", fmt.Sprintf("if=pflash,format=raw,file=%s", ovmfVars),
			)
		}
	}

	if prep.RootfsPath != "" {
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,format=qcow2,if=virtio,cache=writeback", prep.RootfsPath),
		)
	}

	if prep.ConfigPath != "" {
		args = append(args,
			"-drive", fmt.Sprintf("file=%s,media=cdrom,readonly=on,format=raw", prep.ConfigPath),
		)
	}

	if rc.ISOPath != "" {
		args = append(args, "-cdrom", rc.ISOPath, "-boot", "order=dc")
	}

	if netCfg != nil && strings.TrimSpace(netCfg.TAPName) != "" {
		if tapFDNum >= 3 {
			args = append(args, "-netdev", fmt.Sprintf("tap,id=net0,fd=%d", tapFDNum))
		} else {
			args = append(args, "-netdev", fmt.Sprintf("tap,id=net0,ifname=%s,script=no,downscript=no", netCfg.TAPName))
		}
		dev := "virtio-net-pci,netdev=net0"
		if mac := strings.TrimSpace(netCfg.MAC); mac != "" {
			dev += ",mac=" + mac
		}
		args = append(args, "-device", dev)
	}

	if cid >= MinGuestCID {
		vsockDev := fmt.Sprintf("vhost-vsock-pci,guest-cid=%d", cid)
		if vhostFDNum >= 3 {
			vsockDev += fmt.Sprintf(",vhostfd=%d", vhostFDNum)
		}
		args = append(args, "-device", vsockDev)
	}

	if d.cfg.SandboxSeccomp {
		args = append(args, "-sandbox", "on")
	}
	if rc.RunAs != "" {
		args = append(args, "-runas", rc.RunAs)
	}
	return args
}

func cpuArg(emulate bool) string {
	if emulate {
		return "max"
	}
	return "host"
}

func parsePositiveInt(s string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func isCIDCollision(msg string) bool {
	low := strings.ToLower(msg)
	return strings.Contains(low, "address already in use") ||
		strings.Contains(low, "eaddrinuse") ||
		strings.Contains(low, "unable to set guest cid")
}

func (d *Driver) waitForQMPSockOrExit(ctx context.Context, sockPath string, proc ProcessHandle) error {
	deadline := time.Now().Add(d.cfg.SocketWaitTimeout)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		if _, err := d.cfg.StatFn(sockPath); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-proc.Exited():
			err := proc.Wait()
			if err != nil {
				return fmt.Errorf("process exited prematurely: %w", err)
			}
			return errors.New("process exited prematurely before creating QMP socket")
		case <-ticker.C:
			if time.Now().After(deadline) {
				return fmt.Errorf("timed out waiting for QMP socket %q", sockPath)
			}
		}
	}
}

func defaultWaitForSocket(sockPath string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for socket %q", sockPath)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Stop attempts graceful QMP system_powerdown, then QMP quit, and finally SIGKILL.
func (d *Driver) Stop(ctx context.Context, inst *runtime.SandboxInstance, timeout time.Duration) error {
	if inst == nil {
		return fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	force := inst.Metadata[metaForce] == "true" || timeout <= 0
	if timeout < 0 {
		timeout = 0
	}

	d.mu.Lock()
	proc := d.procs[inst.ID]
	d.mu.Unlock()

	pid := d.resolvePID(inst, proc)
	qmpSock := d.resolveQMPSock(inst)

	if !force && qmpSock != "" && d.cfg.QMPDialFn != nil {
		qmpCtx, cancel := context.WithTimeout(ctx, minDuration(timeout, 2*time.Second))
		qc, err := d.cfg.QMPDialFn(qmpCtx, qmpSock)
		cancel()
		if err == nil {
			// Skip ACPI powerdown when vCPUs are already paused since the guest
			// cannot handle ACPI events while halted; escalate straight to quit.
			isPaused := false
			stCtx, stCancel := context.WithTimeout(ctx, time.Second)
			if qs, qErr := qc.QueryStatus(stCtx); qErr == nil && qs != nil {
				switch strings.ToLower(qs.Status) {
				case "paused", "suspended", "inmigrate":
					isPaused = true
				}
			}
			stCancel()

			if !isPaused {
				pdCtx, pdCancel := context.WithTimeout(ctx, minDuration(timeout, 2*time.Second))
				_ = qc.SystemPowerdown(pdCtx)
				pdCancel()
				_ = qc.Close()

				if d.waitStopped(proc, pid, timeout) {
					d.removeProc(inst.ID)
					return nil
				}
			} else {
				_ = qc.Close()
			}
		}
	}

	// Escalate to QMP quit if still running.
	if qmpSock != "" && d.cfg.QMPDialFn != nil {
		qCtx, qCancel := context.WithTimeout(ctx, time.Second)
		qc, err := d.cfg.QMPDialFn(qCtx, qmpSock)
		qCancel()
		if err == nil {
			quitCtx, quitCancel := context.WithTimeout(ctx, time.Second)
			_ = qc.Quit(quitCtx)
			quitCancel()
			_ = qc.Close()

			if d.waitStopped(proc, pid, time.Second) {
				d.removeProc(inst.ID)
				return nil
			}
		}
	}

	// Final escalation: SIGKILL.
	if proc != nil {
		_ = proc.Kill()
		<-proc.Exited()
	} else if pid > 0 && d.cfg.ProcessAlive(pid) {
		_ = d.cfg.SignalProcess(pid, syscall.SIGKILL)
		_ = d.waitStopped(nil, pid, 2*time.Second)
	}

	d.removeProc(inst.ID)
	return nil
}

// Delete stops the VM if running, removes runtime artifacts (PID/QMP/serial/cidata.iso/overlay),
// unregisters the backing-file refcount, and releases the guest CID.
func (d *Driver) Delete(ctx context.Context, inst *runtime.SandboxInstance) error {
	if inst == nil {
		return fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}

	st, _ := d.Status(ctx, inst)
	if st.Running || st.Paused {
		_ = d.Stop(ctx, inst, d.cfg.DefaultStopTimeout)
	}

	dir := inst.Dir
	if dir != "" {
		for _, name := range []string{"qemu.pid", "qmp.sock", "serial.sock", "cidata.iso", "OVMF_VARS.fd"} {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	if inst.Handle.SocketPath != "" {
		_ = os.Remove(inst.Handle.SocketPath)
	}
	if inst.Handle.ConsolePath != "" {
		_ = os.Remove(inst.Handle.ConsolePath)
	}
	if inst.RootfsPath != "" {
		_ = os.Remove(inst.RootfsPath)
		d.qcow2.UnregisterOverlay(inst.RootfsPath)
	} else if dir != "" {
		overlayPath := filepath.Join(dir, "disk.qcow2")
		_ = os.Remove(overlayPath)
		d.qcow2.UnregisterOverlay(overlayPath)
	}

	d.cids.Release(inst.ID)
	d.removeProc(inst.ID)
	return nil
}

// Status reports the VM state via QMP query-status with fallback to process liveness.
func (d *Driver) Status(ctx context.Context, inst *runtime.SandboxInstance) (runtime.RuntimeState, error) {
	if inst == nil {
		return runtime.NewRuntimeState(runtime.StateUnknown, 0, "nil instance"), fmt.Errorf("%w: nil instance", runtime.ErrInvalidSpec)
	}

	d.mu.Lock()
	proc := d.procs[inst.ID]
	d.mu.Unlock()

	pid := d.resolvePID(inst, proc)
	qmpSock := d.resolveQMPSock(inst)

	if qmpSock != "" && d.cfg.QMPDialFn != nil {
		qCtx, cancel := context.WithTimeout(ctx, time.Second)
		qc, err := d.cfg.QMPDialFn(qCtx, qmpSock)
		cancel()
		if err == nil {
			sCtx, sCancel := context.WithTimeout(ctx, time.Second)
			qs, qErr := qc.QueryStatus(sCtx)
			sCancel()
			_ = qc.Close()
			if qErr == nil && qs != nil {
				switch strings.ToLower(qs.Status) {
				case "running":
					return runtime.NewRuntimeState(runtime.StateRunning, pid, qs.Status), nil
				case "paused", "suspended", "inmigrate":
					return runtime.NewRuntimeState(runtime.StatePaused, pid, qs.Status), nil
				case "shutdown", "prelaunch", "finish-migrate", "postmigrate":
					return runtime.NewRuntimeState(runtime.StateStopped, pid, qs.Status), nil
				default:
					if qs.Running {
						return runtime.NewRuntimeState(runtime.StateRunning, pid, qs.Status), nil
					}
					return runtime.NewRuntimeState(runtime.StatePaused, pid, qs.Status), nil
				}
			}
		}
	}

	if proc != nil {
		select {
		case <-proc.Exited():
			return runtime.NewRuntimeState(runtime.StateStopped, 0, "process exited"), nil
		default:
			return runtime.NewRuntimeState(runtime.StateRunning, pid, "process active"), nil
		}
	}

	if pid > 0 && d.cfg.ProcessAlive(pid) {
		return runtime.NewRuntimeState(runtime.StateRunning, pid, "pid alive"), nil
	}

	return runtime.NewRuntimeState(runtime.StateStopped, 0, "not running"), nil
}

// Reconcile checks each known sandbox instance against live QMP sockets and processes,
// preserving CID reservations for active VMs.
func (d *Driver) Reconcile(ctx context.Context, known []runtime.SandboxInstance) ([]runtime.ReconcileEvent, error) {
	events := make([]runtime.ReconcileEvent, 0, len(known))
	for i := range known {
		inst := known[i]
		st, err := d.Status(ctx, &inst)
		ev := runtime.ReconcileEvent{
			SandboxID: inst.ID,
			Kind:      runtime.KindQEMU,
			State:     st,
			Err:       err,
		}
		if st.Running || st.Paused {
			ev.Action = "keep"
			ev.Detail = "active QEMU VM"
			if inst.Handle.VsockCID >= MinGuestCID {
				_ = d.cids.Reserve(inst.ID, inst.Handle.VsockCID)
			}
		} else {
			ev.Action = "stopped"
			ev.Detail = "QEMU VM not running"
		}
		events = append(events, ev)
	}
	return events, nil
}

// Exec executes a command inside the guest VM via compute-agent over AF_VSOCK.
func (d *Driver) Exec(ctx context.Context, inst *runtime.SandboxInstance, req runtime.ExecRequest) (runtime.ExecResult, error) {
	if inst == nil {
		return runtime.ExecResult{}, fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	if len(req.Command) == 0 {
		return runtime.ExecResult{}, fmt.Errorf("%w: exec command is required", runtime.ErrInvalidSpec)
	}

	cid := inst.Handle.VsockCID
	if cid < MinGuestCID {
		var ok bool
		cid, ok = d.cids.Lookup(inst.ID)
		if !ok {
			return runtime.ExecResult{}, fmt.Errorf("QEMU guest agent unavailable for %q: no guest CID assigned (use serial console fallback)", inst.ID)
		}
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}

	ac := d.cfg.AgentClientFactory(cid, uint32(d.cfg.VsockPort))
	if ac == nil {
		return runtime.ExecResult{}, fmt.Errorf("QEMU guest agent client is nil for %q", inst.ID)
	}

	start := time.Now()
	resp, err := ac.Exec(execCtx, agent.Request{
		Cmd:        req.Command,
		User:       req.User,
		Env:        req.Env,
		WorkDir:    req.WorkDir,
		Stdin:      string(req.Stdin),
		TimeoutSec: int(req.Timeout.Seconds()),
	})
	if err != nil {
		return runtime.ExecResult{}, fmt.Errorf("QEMU guest agent exec failed (cid=%d port=%d; unreachable guest agent? try OpenConsole serial fallback): %w", cid, d.cfg.VsockPort, err)
	}

	dur := time.Since(start)
	if resp.DurationMS > 0 {
		dur = time.Duration(resp.DurationMS) * time.Millisecond
	}
	return runtime.ExecResult{
		ExitCode: resp.ExitCode,
		Stdout:   []byte(resp.Stdout),
		Stderr:   []byte(resp.Stderr),
		Duration: dur,
	}, nil
}

// OpenConsole connects to the VM's serial Unix domain socket (serial.sock).
func (d *Driver) OpenConsole(ctx context.Context, inst *runtime.SandboxInstance, _ runtime.ConsoleOpts) (io.ReadWriteCloser, error) {
	if inst == nil {
		return nil, fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	sockPath := inst.Handle.ConsolePath
	if sockPath == "" {
		sockPath = inst.Metadata[metaSerialSock]
	}
	if sockPath == "" && inst.Dir != "" {
		sockPath = filepath.Join(inst.Dir, "serial.sock")
	}
	if sockPath == "" {
		return nil, fmt.Errorf("%w: serial console socket path not configured", runtime.ErrNotFound)
	}

	conn, err := d.cfg.ConsoleDialFn(ctx, sockPath)
	if err != nil {
		return nil, fmt.Errorf("dial serial console socket %q: %w", sockPath, err)
	}
	return conn, nil
}

// ExportTemplate flattens a stopped VM's qcow2 overlay into a standalone qcow2 image
// and returns its path, SHA-256 digest, and size in bytes.
func (d *Driver) ExportTemplate(ctx context.Context, inst *runtime.SandboxInstance, dest runtime.ExportDest) (runtime.ExportResult, error) {
	if inst == nil {
		return runtime.ExportResult{}, fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	if strings.TrimSpace(dest.OutputPath) == "" {
		return runtime.ExportResult{}, fmt.Errorf("%w: export output_path is required", runtime.ErrInvalidSpec)
	}

	st, _ := d.Status(ctx, inst)
	if st.Running || st.Paused {
		return runtime.ExportResult{}, fmt.Errorf("cannot export template while QEMU VM %q is %s; stop it first", inst.ID, st.State())
	}

	overlayPath := inst.RootfsPath
	if overlayPath == "" && inst.Dir != "" {
		overlayPath = filepath.Join(inst.Dir, "disk.qcow2")
	}
	if overlayPath == "" {
		return runtime.ExportResult{}, fmt.Errorf("%w: overlay disk path is required for export", runtime.ErrInvalidSpec)
	}

	if err := os.MkdirAll(filepath.Dir(dest.OutputPath), 0o755); err != nil {
		return runtime.ExportResult{}, fmt.Errorf("create export directory: %w", err)
	}

	if err := d.qcow2.ConvertStandalone(ctx, overlayPath, dest.OutputPath); err != nil {
		return runtime.ExportResult{}, err
	}

	digest, size, err := sha256File(dest.OutputPath)
	if err != nil {
		return runtime.ExportResult{}, fmt.Errorf("hash exported image %q: %w", dest.OutputPath, err)
	}

	return runtime.ExportResult{
		Path:      dest.OutputPath,
		Digest:    "sha256:" + digest,
		SizeBytes: size,
		Format:    "qcow2",
	}, nil
}

// Suspend pauses guest vCPU execution via QMP `stop`.
func (d *Driver) Suspend(ctx context.Context, inst *runtime.SandboxInstance, _ runtime.SuspendDest) (runtime.SuspendResult, error) {
	if inst == nil || strings.TrimSpace(inst.ID) == "" {
		return runtime.SuspendResult{}, fmt.Errorf("%w: sandbox instance is required", runtime.ErrInvalidSpec)
	}
	qmpSock := d.resolveQMPSock(inst)
	if qmpSock == "" {
		return runtime.SuspendResult{}, fmt.Errorf("%w: QMP socket path not configured for %q", runtime.ErrNotFound, inst.ID)
	}
	if d.cfg.QMPDialFn == nil {
		return runtime.SuspendResult{}, fmt.Errorf("%w: QMP dialer not configured", runtime.ErrRuntimeUnavailable)
	}

	qCtx, cancel := context.WithTimeout(ctx, defaultSocketTimeout)
	defer cancel()

	qc, err := d.cfg.QMPDialFn(qCtx, qmpSock)
	if err != nil {
		return runtime.SuspendResult{}, fmt.Errorf("connect to QEMU QMP socket %q to pause %q: %w", qmpSock, inst.ID, err)
	}
	defer func() { _ = qc.Close() }()

	if err := qc.Stop(qCtx); err != nil {
		return runtime.SuspendResult{}, fmt.Errorf("pause QEMU sandbox %q via QMP stop: %w", inst.ID, err)
	}
	return runtime.SuspendResult{}, nil
}

// Resume resumes paused guest vCPU execution via QMP `cont`.
func (d *Driver) Resume(ctx context.Context, spec runtime.SandboxSpec, src runtime.SuspendDest, _ *runtime.NetAttachment) (runtime.RuntimeHandle, error) {
	if strings.TrimSpace(spec.ID) == "" {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: sandbox ID is required", runtime.ErrInvalidSpec)
	}

	dir := spec.RootDir
	if dir == "" {
		dir = src.Dir
	}
	if dir == "" && d.cfg.WorkDir != "" {
		dir = filepath.Join(d.cfg.WorkDir, spec.ID)
	}

	qmpSock := ""
	if spec.Metadata != nil {
		qmpSock = strings.TrimSpace(spec.Metadata[metaQMPSock])
	}
	if qmpSock == "" && dir != "" {
		qmpSock = filepath.Join(dir, "qmp.sock")
	}
	if qmpSock == "" {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: QMP socket path not configured for %q", runtime.ErrNotFound, spec.ID)
	}
	if d.cfg.QMPDialFn == nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("%w: QMP dialer not configured", runtime.ErrRuntimeUnavailable)
	}

	qCtx, cancel := context.WithTimeout(ctx, defaultSocketTimeout)
	defer cancel()

	qc, err := d.cfg.QMPDialFn(qCtx, qmpSock)
	if err != nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("connect to QEMU QMP socket %q to resume %q (process may have exited; stop and start the sandbox instead): %w", qmpSock, spec.ID, err)
	}
	defer func() { _ = qc.Close() }()

	if err := qc.Cont(qCtx); err != nil {
		return runtime.RuntimeHandle{}, fmt.Errorf("resume QEMU sandbox %q via QMP cont: %w", spec.ID, err)
	}

	d.mu.Lock()
	proc := d.procs[spec.ID]
	d.mu.Unlock()

	pid := d.resolvePID(&runtime.SandboxInstance{ID: spec.ID, Dir: dir}, proc)
	serialSock := ""
	if spec.Metadata != nil {
		serialSock = strings.TrimSpace(spec.Metadata[metaSerialSock])
	}
	if serialSock == "" && dir != "" {
		serialSock = filepath.Join(dir, "serial.sock")
	}
	cid, _ := d.cids.Lookup(spec.ID)

	return runtime.RuntimeHandle{
		PID:         pid,
		RuntimeID:   spec.ID,
		SocketPath:  qmpSock,
		ConsolePath: serialSock,
		VsockCID:    cid,
	}, nil
}

func (d *Driver) resolveQMPSock(inst *runtime.SandboxInstance) string {
	if inst.Handle.SocketPath != "" {
		return inst.Handle.SocketPath
	}
	if inst.Dir != "" {
		return filepath.Join(inst.Dir, "qmp.sock")
	}
	return ""
}

func (d *Driver) resolvePID(inst *runtime.SandboxInstance, proc ProcessHandle) int {
	if proc != nil && proc.PID() > 0 {
		return proc.PID()
	}
	if inst.Handle.PID > 0 {
		return inst.Handle.PID
	}
	if inst.Dir != "" {
		raw, err := os.ReadFile(filepath.Join(inst.Dir, "qemu.pid"))
		if err == nil {
			if pid, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && pid > 0 {
				return pid
			}
		}
	}
	return 0
}

func (d *Driver) waitStopped(proc ProcessHandle, pid int, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		if proc != nil {
			select {
			case <-proc.Exited():
				return true
			default:
			}
		} else if pid <= 0 || !d.cfg.ProcessAlive(pid) {
			return true
		}

		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func (d *Driver) removeProc(id string) {
	d.mu.Lock()
	delete(d.procs, id)
	d.mu.Unlock()
}

func (d *Driver) findFirstExisting(paths []string) (string, bool) {
	for _, p := range paths {
		if _, err := d.cfg.StatFn(p); err == nil {
			return p, true
		}
	}
	return "", false
}

func minDuration(a, b time.Duration) time.Duration {
	if a <= 0 || b < a {
		return b
	}
	return a
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
