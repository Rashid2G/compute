package api

import "encoding/json"

// WorkerMessage is the common envelope for worker stream frames.
type WorkerMessage struct {
	Version        int    `json:"protocol_version"`
	Type           string `json:"type"`
	ID             string `json:"id"`
	Seq            int64  `json:"seq,omitempty"`
	TraceID        string `json:"trace_id,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	WorkerID       string `json:"worker_id,omitempty"`
	JobID          string `json:"job_id,omitempty"`
}

type WorkerHello struct {
	WorkerMessage
	Features     []string                     `json:"features,omitempty"`
	Runtimes     map[string]RuntimeCapability `json:"runtimes,omitempty"`
	Token        string                       `json:"token,omitempty"`
	Name         string                       `json:"name"`
	PoolID       string                       `json:"pool_id,omitempty"`
	Architecture string                       `json:"architecture"`
	AgentVersion string                       `json:"agent_version,omitempty"`
	Capabilities map[string]interface{}       `json:"capabilities,omitempty"`
}
type WorkerHelloAck struct {
	WorkerMessage
	Accepted            bool   `json:"accepted"`
	WorkerID            string `json:"worker_id"`
	PoolID              string `json:"pool_id,omitempty"`
	HeartbeatIntervalMS int    `json:"heartbeat_interval_ms"`
}
type WorkerHeartbeat struct {
	WorkerMessage
	Status       string                 `json:"status"`
	Capabilities map[string]interface{} `json:"capabilities,omitempty"`
	Metrics      map[string]interface{} `json:"metrics,omitempty"`
}
type WorkerHeartbeatAck struct {
	WorkerMessage
	ServerTime      int64 `json:"server_time"`
	NextHeartbeatMS int   `json:"next_heartbeat_ms,omitempty"`
}
type WorkerCapabilities struct {
	WorkerMessage
	Features     []string                     `json:"features,omitempty"`
	Runtimes     map[string]RuntimeCapability `json:"runtimes,omitempty"`
	Capabilities map[string]interface{}       `json:"capabilities"`
}
type WorkerAssignment struct {
	WorkerMessage
	LeaseID   string  `json:"lease_id"`
	AttemptID string  `json:"attempt_id"`
	OwnerID   string  `json:"owner_id,omitempty"`
	Spec      JobSpec `json:"spec"`
}
type JobSpec struct {
	ImageID        string            `json:"image_id"`
	Architecture   string            `json:"architecture"`
	VCPUs          int               `json:"vcpus"`
	MemoryMB       int               `json:"memory_mb"`
	DiskMB         int               `json:"disk_mb"`
	Command        []string          `json:"command,omitempty"`
	CWD            string            `json:"cwd,omitempty"`
	Files          string            `json:"files,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	NetworkPolicy  string            `json:"network_policy,omitempty"`
	RepoURL        string            `json:"repo_url,omitempty"`
	RepoName       string            `json:"repo_name,omitempty"`
	Branch         string            `json:"branch,omitempty"`
	CommitSHA      string            `json:"commit_sha,omitempty"`
	Source         string            `json:"source,omitempty"`

	// TargetTemplate is the template name to produce upon successful image build.
	TargetTemplate string `json:"target_template,omitempty"`
	// TargetDescription is an optional description for the produced template.
	TargetDescription string `json:"target_description,omitempty"`
	// Packages lists packages requested for pre-installation.
	Packages []string `json:"packages,omitempty"`
	// Script contains custom build/configuration script commands.
	Script string `json:"script,omitempty"`

	// Environment specifies the declarative host environment for the job.
	Environment *JobEnvironmentSpec `json:"environment,omitempty"`

	// AuthorizedOwnerIDs and AllowCrossOwner are populated by the control plane
	// after authenticating the job submission. They are never trusted directly
	// from client input and let the worker consume org-owned images.
	AuthorizedOwnerIDs []string `json:"authorized_owner_ids,omitempty"`
	AllowCrossOwner    bool     `json:"allow_cross_owner,omitempty"`
}

// HardwareSpec defines compute hardware requirements for a job environment.
type HardwareSpec struct {
	VCPUs    int `json:"vcpus,omitempty"`
	MemoryMB int `json:"memory_mb,omitempty"`
	DiskMB   int `json:"disk_mb,omitempty"`
}

// JobEnvironmentSpec provides a clean declarative environment specification for hosting jobs.
type JobEnvironmentSpec struct {
	Template    string       `json:"template,omitempty"`
	BaseImage   string       `json:"base_image,omitempty"`
	Packages    []string     `json:"packages,omitempty"`
	SetupScript string       `json:"setup_script,omitempty"`
	Hardware    HardwareSpec `json:"hardware,omitempty"`
}
type WorkerAssignmentAck struct {
	WorkerMessage
	LeaseID  string `json:"lease_id"`
	Accepted bool   `json:"accepted"`
}
type WorkerAssignmentReject struct {
	WorkerMessage
	LeaseID string `json:"lease_id"`
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}
type WorkerWorkloadEvent struct {
	WorkerMessage
	AttemptID string                 `json:"attempt_id"`
	Event     string                 `json:"event"`
	Data      map[string]interface{} `json:"data,omitempty"`
}
type WorkerLogChunk struct {
	WorkerMessage
	AttemptID string `json:"attempt_id"`
	Stream    string `json:"stream"`
	Data      string `json:"data"`
	Truncated bool   `json:"truncated,omitempty"`
}
type WorkerArtifactBegin struct {
	WorkerMessage
	AttemptID  string `json:"attempt_id"`
	ArtifactID string `json:"artifact_id"`
	Name       string `json:"name"`
	MediaType  string `json:"media_type,omitempty"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
}
type WorkerArtifactChunk struct {
	WorkerMessage
	ArtifactID string `json:"artifact_id"`
	Offset     int64  `json:"offset"`
	Data       string `json:"data"`
}
type WorkerArtifactEnd struct {
	WorkerMessage
	ArtifactID string `json:"artifact_id"`
	SizeBytes  int64  `json:"size_bytes"`
	SHA256     string `json:"sha256"`
}
type WorkerCancel struct {
	WorkerMessage
	LeaseID   string `json:"lease_id"`
	AttemptID string `json:"attempt_id"`
	Reason    string `json:"reason,omitempty"`
}
type WorkerCancelAck struct {
	WorkerMessage
	LeaseID  string `json:"lease_id"`
	Accepted bool   `json:"accepted"`
}
type WorkerDrain struct {
	WorkerMessage
	Deadline int64  `json:"deadline,omitempty"`
	Reason   string `json:"reason,omitempty"`
}
type WorkerReconcile struct {
	WorkerMessage
	ActiveLeases []string `json:"active_leases"`
}
type WorkerReconcileResponse struct {
	WorkerMessage
	Leases []WorkerLeaseState `json:"leases"`
}
type WorkerLeaseState struct {
	LeaseID string `json:"lease_id"`
	JobID   string `json:"job_id"`
	State   string `json:"state"`
}
type WorkerError struct {
	WorkerMessage
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// WorkerRPCRequest invokes a synchronous RPC method on a connected worker.
type WorkerRPCRequest struct {
	WorkerMessage
	RequestID string          `json:"request_id"`
	Method    string          `json:"method"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// WorkerRPCResponse returns the result or error for a WorkerRPCRequest.
type WorkerRPCResponse struct {
	WorkerMessage
	RequestID string          `json:"request_id"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     string          `json:"error,omitempty"`
	Code      string          `json:"code,omitempty"`
}

// WorkerTunnelOpen asks a worker to dial targetAddr on its host/bridge network.
type WorkerTunnelOpen struct {
	WorkerMessage
	TunnelID   string `json:"tunnel_id"`
	TargetAddr string `json:"target_addr"`
	TimeoutMS  int    `json:"timeout_ms,omitempty"`
}

// WorkerTunnelData carries base64-encoded TCP stream bytes over the worker WebSocket.
type WorkerTunnelData struct {
	WorkerMessage
	TunnelID string `json:"tunnel_id"`
	Data     string `json:"data,omitempty"`
	EOF      bool   `json:"eof,omitempty"`
}

// WorkerTunnelClose closes a tunneled TCP stream.
type WorkerTunnelClose struct {
	WorkerMessage
	TunnelID string `json:"tunnel_id"`
	Error    string `json:"error,omitempty"`
}

// WorkerVMCreateRequest carries sandbox creation fields plus resolved control-plane SSH keys.
type WorkerVMCreateRequest struct {
	Name              string         `json:"name"`
	OwnerID           string         `json:"owner_id,omitempty"`
	Tier              string         `json:"tier,omitempty"`
	VCPUs             int            `json:"vcpus"`
	MemoryMB          int            `json:"memory_mb,omitempty"`
	DiskMB            int            `json:"disk_mb,omitempty"`
	DiskGB            int            `json:"disk_gb,omitempty"`
	Description       string         `json:"description,omitempty"`
	AutoStart         bool           `json:"auto_start,omitempty"`
	Image             string         `json:"image,omitempty"`
	Template          string         `json:"template,omitempty"`
	CloneFrom         string         `json:"clone_from,omitempty"`
	IPAddress         string         `json:"ip_address,omitempty"`
	MACAddress        string         `json:"mac_address,omitempty"`
	PublicIP          *bool          `json:"public_ip,omitempty"`
	PublicIPEnabled   *bool          `json:"public_ip_enabled,omitempty"`
	DedicatedIP       *bool          `json:"dedicated_ip,omitempty"`
	NetworkIsolation  string         `json:"network_isolation,omitempty"`
	Isolated          *bool          `json:"isolated,omitempty"`
	NetworkIsolated   *bool          `json:"network_isolated,omitempty"`
	DHCP              *bool          `json:"dhcp,omitempty"`
	SSHPublicKey      string         `json:"ssh_public_key,omitempty"`
	AuthorizedSSHKeys []string       `json:"authorized_ssh_keys,omitempty"`
	SSHPassword       string         `json:"ssh_password,omitempty"`
	Protected         *bool          `json:"protected,omitempty"`
	StartupScript     string         `json:"startup_script,omitempty"`
	Command           string         `json:"command,omitempty"`
	BuildCommand      string         `json:"build_command,omitempty"`
	ExecUser          string         `json:"exec_user,omitempty"`
	PoolID            string         `json:"pool_id,omitempty"`
	WorkerID          string         `json:"worker_id,omitempty"`
	Runtime           string         `json:"runtime,omitempty"`
	RuntimeConfig     map[string]any `json:"runtime_config,omitempty"`
	NetworkID         string         `json:"network_id,omitempty"`
}

// WorkerVMIDRequest identifies a sandbox for lifecycle RPCs.
type WorkerVMIDRequest struct {
	VMID              string   `json:"vm_id"`
	Force             bool     `json:"force,omitempty"`
	AuthorizedSSHKeys []string `json:"authorized_ssh_keys,omitempty"`
}

// WorkerVMExecRequest executes a command inside a sandbox on a worker.
type WorkerVMExecRequest struct {
	VMID           string `json:"vm_id"`
	Command        string `json:"command"`
	User           string `json:"user,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	StdinBase64    string `json:"stdin_base64,omitempty"`
}

// WorkerVMFilesRequest runs a filesystem operation inside a sandbox on a worker.
type WorkerVMFilesRequest struct {
	VMID    string `json:"vm_id"`
	Action  string `json:"action"` // "read", "write", "list", "mkdir", "remove"
	Path    string `json:"path"`
	Content string `json:"content,omitempty"`
	Format  string `json:"format,omitempty"`
}

// WorkerVMProcessesRequest inspects or controls guest processes on a worker.
type WorkerVMProcessesRequest struct {
	VMID    string            `json:"vm_id"`
	Action  string            `json:"action"` // "list", "start", "kill"
	Command string            `json:"command,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	PID     int               `json:"pid,omitempty"`
	Signal  string            `json:"signal,omitempty"`
}

// WorkerVMSSHSyncRequest reconciles authorized_keys for a sandbox on a worker.
type WorkerVMSSHSyncRequest struct {
	VMID       string   `json:"vm_id"`
	PublicKeys []string `json:"public_keys"`
}

// WorkerVMArtifactMapRequest asks a worker to scan an artifact for sparse non-zero chunks and optional hashes.
type WorkerVMArtifactMapRequest struct {
	VMID          string `json:"vm_id"`
	Kind          string `json:"kind,omitempty"`
	ChunkSize     int    `json:"chunk_size,omitempty"`
	IncludeHashes bool   `json:"include_hashes,omitempty"`
}

// MigrationChunkSpec describes a single non-zero chunk extent inside a VM artifact.
type MigrationChunkSpec struct {
	Offset int64  `json:"offset"`
	Length int    `json:"length"`
	SHA256 string `json:"sha256,omitempty"`
}

// WorkerVMArtifactMapResponse describes the non-zero chunks and size of a VM artifact.
type WorkerVMArtifactMapResponse struct {
	TotalSize int64                `json:"total_size"`
	ChunkSize int                  `json:"chunk_size"`
	Chunks    []MigrationChunkSpec `json:"chunks"`
}

// WorkerVMExportDiskRequest requests a gzipped chunk of a VM disk or snapshot file.
type WorkerVMExportDiskRequest struct {
	VMID   string `json:"vm_id"`
	Kind   string `json:"kind,omitempty"` // "disk" (default), "snapshot", "mem"
	Offset int64  `json:"offset"`
	Length int    `json:"length"`
}

// WorkerVMExportDiskResponse returns a base64-encoded gzipped chunk of a VM disk/snapshot.
type WorkerVMExportDiskResponse struct {
	Offset    int64  `json:"offset"`
	RawLength int    `json:"raw_length"`
	TotalSize int64  `json:"total_size"`
	Data      string `json:"data"`
	EOF       bool   `json:"eof"`
	Gzipped   bool   `json:"gzipped"`
	SHA256    string `json:"sha256,omitempty"`
}

// WorkerBaseImageMapRequest asks a node to scan a base rootfs image for sparse non-zero chunks and hashes.
type WorkerBaseImageMapRequest struct {
	Image         string `json:"image,omitempty"`
	ChunkSize     int    `json:"chunk_size,omitempty"`
	IncludeHashes bool   `json:"include_hashes,omitempty"`
}

// WorkerVMImportDiskRequest streams a disk chunk to a target worker and optionally registers the VM.
type WorkerVMImportDiskRequest struct {
	VMID              string          `json:"vm_id"`
	Kind              string          `json:"kind,omitempty"` // "disk" (default)
	Offset            int64           `json:"offset"`
	TotalSize         int64           `json:"total_size"`
	Data              string          `json:"data"`
	Gzipped           bool            `json:"gzipped"`
	SHA256            string          `json:"sha256,omitempty"`
	Init              bool            `json:"init,omitempty"`
	SeedBaseImage     bool            `json:"seed_base_image,omitempty"`
	NoTruncate        bool            `json:"no_truncate,omitempty"`
	Resize            bool            `json:"resize,omitempty"`
	WriteZero         bool            `json:"write_zero,omitempty"`
	RawLength         int             `json:"raw_length,omitempty"`
	Finalize          bool            `json:"finalize,omitempty"`
	VM                json.RawMessage `json:"vm,omitempty"`
	AuthorizedSSHKeys []string        `json:"authorized_ssh_keys,omitempty"`
}

// WorkerVMCloneRequest clones an existing sandbox on a worker node.
type WorkerVMCloneRequest struct {
	SourceVMID string                `json:"source_vm_id"`
	Create     WorkerVMCreateRequest `json:"create"`
}

// WorkerVMUpdateConfigRequest updates mutable sandbox configuration on a worker.
type WorkerVMUpdateConfigRequest struct {
	VMID               string  `json:"vm_id"`
	PublicIP           *bool   `json:"public_ip,omitempty"`
	PublicIPEnabled    *bool   `json:"public_ip_enabled,omitempty"`
	DedicatedIP        *bool   `json:"dedicated_ip,omitempty"`
	Protected          *bool   `json:"protected,omitempty"`
	NetworkIsolation   *string `json:"network_isolation,omitempty"`
	Isolated           *bool   `json:"isolated,omitempty"`
	Description        *string `json:"description,omitempty"`
	SSHPasswordEnabled *bool   `json:"ssh_password_enabled,omitempty"`
	PoolID             *string `json:"pool_id,omitempty"`
}

// WorkerNetworkDNSSync pushes authoritative DNS records for a virtual network
// to a connected worker (type: "network.dns.sync").
type WorkerNetworkDNSSync struct {
	WorkerMessage
	NetworkID   string            `json:"network_id"`
	NetworkName string            `json:"network_name"`
	GatewayIP   string            `json:"gateway_ip,omitempty"`
	EgressMode  string            `json:"egress_mode,omitempty"`
	Records     map[string]string `json:"records,omitempty"`
}

// WorkerWGPeer describes a remote WireGuard peer participating in a mesh network.
type WorkerWGPeer struct {
	NodeID     string   `json:"node_id"`
	PublicKey  string   `json:"public_key"`
	Endpoint   string   `json:"endpoint"`
	AllowedIPs []string `json:"allowed_ips,omitempty"`
}

// WorkerNetworkWGSync pushes WireGuard peer state for a virtual network
// to a connected worker (type: "network.wg.sync").
type WorkerNetworkWGSync struct {
	WorkerMessage
	NetworkID string         `json:"network_id"`
	Peers     []WorkerWGPeer `json:"peers,omitempty"`
}

// WorkerShellOpen asks a worker to start an interactive PTY shell session or run a
// non-interactive command on the host (type: "worker.shell.open").
type WorkerShellOpen struct {
	WorkerMessage
	SessionID string            `json:"session_id"`
	Shell     string            `json:"shell,omitempty"`
	Command   string            `json:"command,omitempty"`
	Rows      uint16            `json:"rows,omitempty"`
	Cols      uint16            `json:"cols,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
}

// WorkerShellData carries base64-encoded PTY stream bytes over the worker WebSocket
// (type: "worker.shell.data").
type WorkerShellData struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	Data      string `json:"data,omitempty"`
	EOF       bool   `json:"eof,omitempty"`
}

// WorkerShellResize updates the PTY window dimensions for an active host shell session
// (type: "worker.shell.resize").
type WorkerShellResize struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	Rows      uint16 `json:"rows"`
	Cols      uint16 `json:"cols"`
}

// WorkerShellClose terminates a host shell session or reports process exit
// (type: "worker.shell.close").
type WorkerShellClose struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// WorkerConsoleOpen asks a worker to attach an interactive console stream to a
// sandbox (type: "worker.console.open"). Distinct from worker.shell.open so
// older workers never confuse a sandbox console request with a host shell.
type WorkerConsoleOpen struct {
	WorkerMessage
	SessionID   string `json:"session_id"`
	VMID        string `json:"vm_id"`
	Rows        uint16 `json:"rows,omitempty"`
	Cols        uint16 `json:"cols,omitempty"`
	Term        string `json:"term,omitempty"`
	AttachStdin bool   `json:"attach_stdin,omitempty"`
}

// WorkerConsoleData carries base64-encoded sandbox console stream bytes over the
// worker WebSocket (type: "worker.console.data").
type WorkerConsoleData struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	Data      string `json:"data,omitempty"`
	EOF       bool   `json:"eof,omitempty"`
}

// WorkerConsoleResize updates the PTY window dimensions for an active sandbox
// console session (type: "worker.console.resize").
type WorkerConsoleResize struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	Rows      uint16 `json:"rows"`
	Cols      uint16 `json:"cols"`
}

// WorkerConsoleClose terminates a sandbox console session or reports exit/error
// (type: "worker.console.close").
type WorkerConsoleClose struct {
	WorkerMessage
	SessionID string `json:"session_id"`
	ExitCode  int    `json:"exit_code,omitempty"`
	Error     string `json:"error,omitempty"`
}

// WorkerHostProbeResult is returned by the "host.probe" worker RPC.
type WorkerHostProbeResult struct {
	WorkerID        string                       `json:"worker_id,omitempty"`
	HomeDir         string                       `json:"home_dir,omitempty"`
	HostControlMode string                       `json:"host_control_mode,omitempty"`
	Features        []string                     `json:"features,omitempty"`
	Runtimes        map[string]RuntimeCapability `json:"runtimes,omitempty"`
	Capabilities    map[string]interface{}       `json:"capabilities,omitempty"`
	OS              string                       `json:"os,omitempty"`
	Distro          string                       `json:"distro,omitempty"`
	PackageManager  string                       `json:"package_manager,omitempty"`
	RuntimeReady    bool                         `json:"runtime_ready"`
	RuntimeError    string                       `json:"runtime_error,omitempty"`
	DoctorOK        bool                         `json:"doctor_ok"`
	DoctorSummary   string                       `json:"doctor_summary,omitempty"`
}

// WorkerHostUninstallRequest is the payload for the "host.uninstall" worker RPC.
type WorkerHostUninstallRequest struct {
	KeepData    bool `json:"keep_data,omitempty"`
	PurgeLegacy bool `json:"purge_legacy,omitempty"`
}

// WorkerHostUninstallResult is returned by the "host.uninstall" worker RPC.
type WorkerHostUninstallResult struct {
	Accepted bool   `json:"accepted"`
	HomeDir  string `json:"home_dir,omitempty"`
	Message  string `json:"message,omitempty"`
}

// WorkerProvisionRequest is the payload for the "host.provision" worker RPC.
type WorkerProvisionRequest struct {
	OperationID       string   `json:"operation_id,omitempty"`
	Components        []string `json:"components"`
	InstallBaseImages bool     `json:"install_base_images,omitempty"`
	ImageMode         string   `json:"image_mode,omitempty"`
}

// WorkerProvisionComponentResult summarizes the outcome for a single component.
type WorkerProvisionComponentResult struct {
	Component string `json:"component"`
	Status    string `json:"status"` // "installed", "already_installed", "failed", "skipped"
	Message   string `json:"message,omitempty"`
}

// WorkerProvisionProgress streams incremental step progress and logs from a worker
// back to the master during a "host.provision" RPC (type: "worker.provision.progress").
type WorkerProvisionProgress struct {
	WorkerMessage
	OperationID string `json:"operation_id"`
	Component   string `json:"component,omitempty"`
	Step        string `json:"step,omitempty"`
	Status      string `json:"status,omitempty"`
	Progress    int    `json:"progress,omitempty"`
	LogLine     string `json:"log_line,omitempty"`
}

// WorkerProvisionResult is returned by the "host.provision" worker RPC.
type WorkerProvisionResult struct {
	OperationID  string                           `json:"operation_id,omitempty"`
	Components   []WorkerProvisionComponentResult `json:"components"`
	Runtimes     map[string]RuntimeCapability     `json:"runtimes,omitempty"`
	Capabilities map[string]interface{}           `json:"capabilities,omitempty"`
	Features     []string                         `json:"features,omitempty"`
	Logs         []string                         `json:"logs,omitempty"`
	RebootNeeded bool                             `json:"reboot_needed,omitempty"`
}
