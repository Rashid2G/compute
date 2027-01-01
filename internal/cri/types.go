// Package cri defines the unified Container/VM Runtime Interface implemented by
// Firecracker, QEMU, and Podman drivers in Compute.
package cri

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

var (
	// ErrNotFound indicates a sandbox or runtime handle does not exist on this node.
	ErrNotFound = errors.New("cri: sandbox not found")
	// ErrAlreadyExists indicates a sandbox with the same ID already exists.
	ErrAlreadyExists = errors.New("cri: sandbox already exists")
	// ErrInvalidConfig indicates an invalid SandboxConfig or ExecSpec.
	ErrInvalidConfig = errors.New("cri: invalid configuration")
	// ErrNotSupported indicates an operation is unsupported by a specific runtime.
	ErrNotSupported = errors.New("cri: operation not supported by runtime")
	// ErrUnavailable indicates the runtime binary or host prerequisite is unavailable.
	ErrUnavailable = errors.New("cri: runtime unavailable")
)

var validSandboxIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// RuntimeState describes the node-observed lifecycle state of a sandbox.
type RuntimeState string

const (
	StateCreated    RuntimeState = "Created"
	StateRunning    RuntimeState = "Running"
	StatePaused     RuntimeState = "Paused"
	StateHibernated RuntimeState = "Hibernated"
	StateStopped    RuntimeState = "Stopped"
	StateUnknown    RuntimeState = "Unknown"
)

// VolumeMount describes a host block device or directory attached to a sandbox.
type VolumeMount struct {
	ID        string `json:"id"`
	HostPath  string `json:"host_path"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	FSType    string `json:"fstype,omitempty"`
}

// NetworkAttachment carries node-local CNI network device and addressing details.
type NetworkAttachment struct {
	TapName    string   `json:"tap_name,omitempty"`
	VethName   string   `json:"veth_name,omitempty"`
	BridgeName string   `json:"bridge_name,omitempty"`
	IP         string   `json:"ip,omitempty"`
	CIDR       string   `json:"cidr,omitempty"`
	Gateway    string   `json:"gateway,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	DNS        []string `json:"dns,omitempty"`
	MTU        int      `json:"mtu,omitempty"`
	NetNSPath  string   `json:"netns_path,omitempty"`
}

// SandboxConfig specifies everything a cri.Runtime needs to create and run a sandbox.
type SandboxConfig struct {
	ID            string               `json:"id"`
	Name          string               `json:"name,omitempty"`
	TenantID      string               `json:"tenant_id,omitempty"`
	Resources     model.ResourceVector `json:"resources"`
	RootfsPath    string               `json:"rootfs_path,omitempty"`
	KernelPath    string               `json:"kernel_path,omitempty"`
	ImageRef      string               `json:"image_ref,omitempty"`
	Volumes       []VolumeMount        `json:"volumes,omitempty"`
	Network       NetworkAttachment    `json:"network,omitempty"`
	SSHPublicKey  string               `json:"ssh_public_key,omitempty"`
	StartupScript string               `json:"startup_script,omitempty"`
	Env           map[string]string    `json:"env,omitempty"`
	VsockCID      uint32               `json:"vsock_cid,omitempty"`
	StateDir      string               `json:"state_dir"`
	CPUTemplate   string               `json:"cpu_template,omitempty"`

	// Optional runtime-specific execution parameters.
	BootArgs string            `json:"boot_args,omitempty"`
	User     string            `json:"user,omitempty"`
	WorkDir  string            `json:"workdir,omitempty"`
	Cmd      []string          `json:"cmd,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// Handle stores node-local runtime execution handles persisted in
// <stateDir>/sandboxes/<id>/handle.json. It is NEVER mixed into user spec JSON.
type Handle struct {
	SandboxID   string            `json:"sandbox_id"`
	Runtime     model.RuntimeKind `json:"runtime"`
	PID         int               `json:"pid,omitempty"`
	ContainerID string            `json:"container_id,omitempty"`
	VsockPath   string            `json:"vsock_path,omitempty"`
	QMPPath     string            `json:"qmp_path,omitempty"`
	APISockPath string            `json:"api_sock_path,omitempty"`
	CgroupPath  string            `json:"cgroup_path,omitempty"`

	// Additional node-local paths useful for console/network cleanup.
	SerialPath string    `json:"serial_path,omitempty"`
	NetNSPath  string    `json:"netns_path,omitempty"`
	HostVeth   string    `json:"host_veth,omitempty"`
	VsockCID   uint32    `json:"vsock_cid,omitempty"`
	StateDir   string    `json:"state_dir,omitempty"`
	State      string    `json:"state,omitempty"`
	CreatedAt  time.Time `json:"created_at,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
}

// RuntimeStatus reports the observed node-local state of a sandbox.
type RuntimeStatus struct {
	SandboxID   string            `json:"sandbox_id"`
	Runtime     model.RuntimeKind `json:"runtime"`
	State       RuntimeState      `json:"state"`
	PID         int               `json:"pid,omitempty"`
	ContainerID string            `json:"container_id,omitempty"`
	Message     string            `json:"message,omitempty"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	UpdatedAt   time.Time         `json:"updated_at"`
}

// ExecSpec defines a command to execute inside a running sandbox.
type ExecSpec struct {
	Cmd     []string          `json:"cmd,omitempty"`
	Command string            `json:"command,omitempty"`
	User    string            `json:"user,omitempty"`
	WorkDir string            `json:"workdir,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Stdin   []byte            `json:"stdin,omitempty"`
	Timeout time.Duration     `json:"timeout,omitempty"`
	TTY     bool              `json:"tty,omitempty"`
	Rows    uint16            `json:"rows,omitempty"`
	Cols    uint16            `json:"cols,omitempty"`
}

// ExecResult contains the captured output and exit status of a non-streaming Exec.
type ExecResult struct {
	ExitCode int           `json:"exit_code"`
	Stdout   []byte        `json:"stdout,omitempty"`
	Stderr   []byte        `json:"stderr,omitempty"`
	Duration time.Duration `json:"duration"`
}

// ResizeHandlerSetter is optionally implemented by streams passed to
// Runtime.ExecStream and Runtime.Console so drivers can wire terminal resize
// notifications (e.g. from nodelink FrameResize frames) into PTY/vsock sessions.
type ResizeHandlerSetter interface {
	SetResizeHandler(fn func(rows, cols uint16))
}

// Runtime is the unified interface implemented by Firecracker, QEMU, and Podman.
type Runtime interface {
	Kind() model.RuntimeKind
	Capabilities(ctx context.Context) model.RuntimeCapability
	Create(ctx context.Context, cfg SandboxConfig) (*Handle, error)
	Start(ctx context.Context, sandboxID string) error
	Stop(ctx context.Context, sandboxID string, timeout time.Duration) error
	Pause(ctx context.Context, sandboxID string) error
	Resume(ctx context.Context, sandboxID string) error
	Hibernate(ctx context.Context, sandboxID string, snapshotDir string) error
	Restore(ctx context.Context, cfg SandboxConfig, snapshotDir string) (*Handle, error)
	Delete(ctx context.Context, sandboxID string) error
	Status(ctx context.Context, sandboxID string) (RuntimeStatus, error)
	List(ctx context.Context) ([]RuntimeStatus, error)
	Exec(ctx context.Context, sandboxID string, req ExecSpec) (*ExecResult, error)
	ExecStream(ctx context.Context, sandboxID string, req ExecSpec, stream io.ReadWriteCloser) error
	Console(ctx context.Context, sandboxID string, rows, cols uint16, stream io.ReadWriteCloser) error
}

// ValidateSandboxID ensures sandboxID is non-empty and free of path traversal characters.
func ValidateSandboxID(sandboxID string) error {
	if sandboxID == "" || strings.TrimSpace(sandboxID) != sandboxID || !validSandboxIDRe.MatchString(sandboxID) || strings.Contains(sandboxID, "..") {
		return fmt.Errorf("%w: invalid sandbox id %q", ErrInvalidConfig, sandboxID)
	}
	return nil
}

// SandboxDir returns the node-local directory for a sandbox: <stateDir>/sandboxes/<id>.
func SandboxDir(stateDir, sandboxID string) (string, error) {
	if err := ValidateSandboxID(sandboxID); err != nil {
		return "", err
	}
	root := strings.TrimSpace(stateDir)
	if root == "" {
		return "", fmt.Errorf("%w: state_dir is required", ErrInvalidConfig)
	}
	return filepath.Join(filepath.Clean(root), "sandboxes", sandboxID), nil
}

// HandlePath returns the node-local handle file path: <stateDir>/sandboxes/<id>/handle.json.
func HandlePath(stateDir, sandboxID string) (string, error) {
	dir, err := SandboxDir(stateDir, sandboxID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "handle.json"), nil
}

// SaveHandle atomically persists a Handle to <stateDir>/sandboxes/<id>/handle.json.
func SaveHandle(stateDir string, h *Handle) error {
	if h == nil {
		return fmt.Errorf("%w: handle is nil", ErrInvalidConfig)
	}
	path, err := HandlePath(stateDir, h.SandboxID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create sandbox handle dir: %w", err)
	}
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal handle: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write handle %s: %w", path, err)
	}
	return nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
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
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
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
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// LoadHandle reads a persisted Handle from <stateDir>/sandboxes/<id>/handle.json.
func LoadHandle(stateDir, sandboxID string) (*Handle, error) {
	path, err := HandlePath(stateDir, sandboxID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, sandboxID)
		}
		return nil, fmt.Errorf("read handle %s: %w", path, err)
	}
	var h Handle
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, fmt.Errorf("decode handle %s: %w", path, err)
	}
	return &h, nil
}

// DeleteHandle removes handle.json for sandboxID if it exists.
func DeleteHandle(stateDir, sandboxID string) error {
	path, err := HandlePath(stateDir, sandboxID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SaveSandboxConfig persists node-local launch configuration in <stateDir>/sandboxes/<id>/launch.json.
func SaveSandboxConfig(stateDir string, cfg SandboxConfig) error {
	dir, err := SandboxDir(stateDir, cfg.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create sandbox dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal sandbox config: %w", err)
	}
	data = append(data, '\n')
	path := filepath.Join(dir, "launch.json")
	if err := atomicWriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write launch config: %w", err)
	}
	return nil
}

// LoadSandboxConfig reads <stateDir>/sandboxes/<id>/launch.json.
func LoadSandboxConfig(stateDir, sandboxID string) (SandboxConfig, error) {
	dir, err := SandboxDir(stateDir, sandboxID)
	if err != nil {
		return SandboxConfig{}, err
	}
	path := filepath.Join(dir, "launch.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SandboxConfig{}, fmt.Errorf("%w: %s", ErrNotFound, sandboxID)
		}
		return SandboxConfig{}, fmt.Errorf("read launch config: %w", err)
	}
	var cfg SandboxConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return SandboxConfig{}, fmt.Errorf("decode launch config: %w", err)
	}
	return cfg, nil
}
