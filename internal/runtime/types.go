// Package runtime defines the multi-runtime driver contract, capability model,
// host probing helpers, and thread-safe driver registry for Compute sandboxes.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// Kind identifies a sandbox execution backend.
type Kind string

const (
	// KindFirecracker runs sandboxes as Firecracker microVMs.
	KindFirecracker Kind = "firecracker"
	// KindQEMU runs sandboxes as full QEMU virtual machines.
	KindQEMU Kind = "qemu"
	// KindPodman runs sandboxes as OCI containers via Podman.
	KindPodman Kind = "podman"
)

// Sentinel errors returned by runtime drivers, registry, and sandbox services.
var (
	// ErrUnsupported indicates the runtime driver does not support the requested operation.
	ErrUnsupported = errors.New("operation unsupported by runtime")
	// ErrNotFound indicates the requested runtime driver or sandbox instance does not exist.
	ErrNotFound = errors.New("runtime or sandbox not found")
	// ErrRuntimeUnavailable indicates the runtime backend is not available on this host.
	ErrRuntimeUnavailable = errors.New("runtime unavailable on host")
	// ErrInvalidSpec indicates a sandbox spec or operation request failed validation.
	ErrInvalidSpec = errors.New("invalid sandbox spec")
)

// NormalizeKind maps user-supplied runtime aliases to a canonical Kind.
// Empty string defaults to KindFirecracker.
func NormalizeKind(raw string) (Kind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "firecracker", "microvm":
		return KindFirecracker, nil
	case "qemu", "full-vm", "fullvm":
		return KindQEMU, nil
	case "podman", "container", "oci":
		return KindPodman, nil
	default:
		return "", fmt.Errorf("%w: unknown runtime kind %q", ErrInvalidSpec, raw)
	}
}

// ValidKind reports whether k is one of the known canonical runtime kinds.
func ValidKind(k Kind) bool {
	switch k {
	case KindFirecracker, KindQEMU, KindPodman:
		return true
	default:
		return false
	}
}

// Capabilities describes host availability and feature support for a runtime driver.
type Capabilities struct {
	Kind               Kind            `json:"kind"`
	Available          bool            `json:"available"`
	Version            string          `json:"version,omitempty"`
	RequiresKVM        bool            `json:"requires_kvm"`
	SupportsSuspend    bool            `json:"supports_suspend"`
	SupportsDiskExport bool            `json:"supports_disk_export"`
	SupportsConsole    bool            `json:"supports_console"`
	SupportsBridgeNet  bool            `json:"supports_bridge_net"`
	ReasonUnavailable  string          `json:"reason_unavailable,omitempty"`
	Features           map[string]bool `json:"features,omitempty"`
}

// DriveSpec describes an additional block volume attached to a sandbox.
type DriveSpec struct {
	ID       string `json:"id"`
	HostPath string `json:"host_path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// SandboxSpec defines the runtime-agnostic specification for preparing or resuming a sandbox.
type SandboxSpec struct {
	ID           string            `json:"id"`
	Name         string            `json:"name,omitempty"`
	Kind         Kind              `json:"kind"`
	VCPUs        int               `json:"vcpus"`
	MemoryMB     int               `json:"memory_mb"`
	DiskSizeMB   int64             `json:"disk_size_mb,omitempty"`
	KernelPath   string            `json:"kernel_path,omitempty"`
	RootfsPath   string            `json:"rootfs_path,omitempty"`
	Image        string            `json:"image,omitempty"`
	BootArgs     string            `json:"boot_args,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Command      []string          `json:"command,omitempty"`
	WorkDir      string            `json:"work_dir,omitempty"`
	RootDir      string            `json:"root_dir,omitempty"`
	ExtraDrives  []DriveSpec       `json:"extra_drives,omitempty"`
	Net          *NetAttachment    `json:"net,omitempty"`
	UseJailer    bool              `json:"use_jailer,omitempty"`
	SSHPublicKey string            `json:"ssh_public_key,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// PreparedSandbox holds materialized runtime artifacts returned by Driver.Prepare.
type PreparedSandbox struct {
	ID         string            `json:"id"`
	Kind       Kind              `json:"kind"`
	Dir        string            `json:"dir"`
	KernelPath string            `json:"kernel_path,omitempty"`
	RootfsPath string            `json:"rootfs_path,omitempty"`
	SocketPath string            `json:"socket_path,omitempty"`
	VsockPath  string            `json:"vsock_path,omitempty"`
	VsockCID   uint32            `json:"vsock_cid,omitempty"`
	ConfigPath string            `json:"config_path,omitempty"`
	LogPath    string            `json:"log_path,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
}

// SandboxInstance identifies an existing sandbox instance managed by a runtime driver.
type SandboxInstance struct {
	ID         string            `json:"id"`
	Kind       Kind              `json:"kind"`
	Dir        string            `json:"dir,omitempty"`
	RootfsPath string            `json:"rootfs_path,omitempty"`
	Handle     RuntimeHandle     `json:"handle"`
	Net        *NetAttachment    `json:"net,omitempty"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	CreatedAt  time.Time         `json:"created_at,omitempty"`
}

// NetAttachment describes the host/guest network configuration attached to a sandbox.
type NetAttachment struct {
	TAPName    string   `json:"tap_name,omitempty"`
	BridgeName string   `json:"bridge_name,omitempty"`
	NetNSPath  string   `json:"netns_path,omitempty"`
	IP         string   `json:"ip,omitempty"`
	CIDR       string   `json:"cidr,omitempty"`
	Gateway    string   `json:"gateway,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	DNSServers []string `json:"dns_servers,omitempty"`
	MTU        int      `json:"mtu,omitempty"`
}

// RuntimeHandle holds live process or container identifiers returned by Start/Resume.
type RuntimeHandle struct {
	PID         int    `json:"pid,omitempty"`
	RuntimeID   string `json:"runtime_id,omitempty"`
	SocketPath  string `json:"socket_path,omitempty"`
	ConsolePath string `json:"console_path,omitempty"`
	VsockPath   string `json:"vsock_path,omitempty"`
	VsockCID    uint32 `json:"vsock_cid,omitempty"`
}

// State is the normalized runtime lifecycle state.
type State string

const (
	// StateRunning indicates the sandbox runtime process/container is active.
	StateRunning State = "running"
	// StateStopped indicates the sandbox runtime process/container has exited or is not running.
	StateStopped State = "stopped"
	// StatePaused indicates the sandbox execution is paused or suspended.
	StatePaused State = "paused"
	// StateUnknown indicates the driver could not reliably determine the sandbox state.
	StateUnknown State = "unknown"
)

// RuntimeState describes the observed state of a sandbox instance.
type RuntimeState struct {
	Running bool   `json:"running"`
	Stopped bool   `json:"stopped"`
	Paused  bool   `json:"paused"`
	Unknown bool   `json:"unknown"`
	PID     int    `json:"pid,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// NewRuntimeState builds a RuntimeState with consistent status flags.
func NewRuntimeState(state State, pid int, detail string) RuntimeState {
	rs := RuntimeState{
		PID:    pid,
		Detail: detail,
	}
	switch state {
	case StateRunning:
		rs.Running = true
	case StateStopped:
		rs.Stopped = true
	case StatePaused:
		rs.Paused = true
	default:
		rs.Unknown = true
	}
	return rs
}

// State returns the normalized State enum corresponding to the flags.
func (s RuntimeState) State() State {
	switch {
	case s.Running:
		return StateRunning
	case s.Paused:
		return StatePaused
	case s.Stopped:
		return StateStopped
	default:
		return StateUnknown
	}
}

// ReconcileEvent reports a state observation produced by Driver.Reconcile.
type ReconcileEvent struct {
	SandboxID string       `json:"sandbox_id"`
	Kind      Kind         `json:"kind"`
	State     RuntimeState `json:"state"`
	Action    string       `json:"action,omitempty"`
	Detail    string       `json:"detail,omitempty"`
	Err       error        `json:"-"`
}

// ExecRequest specifies a command to run inside a sandbox.
type ExecRequest struct {
	Command []string          `json:"command"`
	User    string            `json:"user,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"work_dir,omitempty"`
	Stdin   []byte            `json:"stdin,omitempty"`
	Timeout time.Duration     `json:"timeout,omitempty"`
}

// ExecResult contains the outcome of executing a command inside a sandbox.
type ExecResult struct {
	ExitCode int           `json:"exit_code"`
	Stdout   []byte        `json:"stdout,omitempty"`
	Stderr   []byte        `json:"stderr,omitempty"`
	Duration time.Duration `json:"duration,omitempty"`
}

// ConsoleOpts configures an interactive console stream.
type ConsoleOpts struct {
	Rows        uint16 `json:"rows,omitempty"`
	Cols        uint16 `json:"cols,omitempty"`
	AttachStdin bool   `json:"attach_stdin,omitempty"`
}

// ExportDest specifies where and how to export a sandbox disk/template.
type ExportDest struct {
	OutputPath string `json:"output_path"`
	Format     string `json:"format,omitempty"`
	Name       string `json:"name,omitempty"`
}

// ExportResult describes an exported template artifact.
type ExportResult struct {
	Path      string `json:"path"`
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"size_bytes"`
	Format    string `json:"format"`
}

// SuspendDest specifies snapshot file locations for Suspend and Resume.
type SuspendDest struct {
	SnapshotPath string `json:"snapshot_path,omitempty"`
	MemFilePath  string `json:"mem_file_path,omitempty"`
	Dir          string `json:"dir,omitempty"`
}

// SuspendResult describes the snapshot artifacts written by Suspend.
type SuspendResult struct {
	SnapshotPath string `json:"snapshot_path"`
	MemFilePath  string `json:"mem_file_path"`
	SizeBytes    int64  `json:"size_bytes"`
}

// Driver is the runtime backend contract implemented by Firecracker, QEMU, and Podman drivers.
type Driver interface {
	Kind() Kind
	Probe(ctx context.Context) Capabilities
	Prepare(ctx context.Context, spec SandboxSpec) (*PreparedSandbox, error)
	Start(ctx context.Context, prep *PreparedSandbox, net *NetAttachment) (RuntimeHandle, error)
	Stop(ctx context.Context, inst *SandboxInstance, timeout time.Duration) error
	Delete(ctx context.Context, inst *SandboxInstance) error
	Status(ctx context.Context, inst *SandboxInstance) (RuntimeState, error)
	Reconcile(ctx context.Context, known []SandboxInstance) ([]ReconcileEvent, error)
	Exec(ctx context.Context, inst *SandboxInstance, req ExecRequest) (ExecResult, error)
	OpenConsole(ctx context.Context, inst *SandboxInstance, opts ConsoleOpts) (io.ReadWriteCloser, error)
	ExportTemplate(ctx context.Context, inst *SandboxInstance, dest ExportDest) (ExportResult, error)
	Suspend(ctx context.Context, inst *SandboxInstance, dest SuspendDest) (SuspendResult, error)
	Resume(ctx context.Context, spec SandboxSpec, src SuspendDest, net *NetAttachment) (RuntimeHandle, error)
}
