package api

import "encoding/json"

// Message Type constants ('t' field in JSON frames)
const (
	TypeReq    = "req"
	TypeRes    = "res"
	TypeEvt    = "evt"
	TypeStream = "stream"
	TypeHello  = "hello"
	TypeBye    = "bye"
)

// Subprotocol constant
const Subprotocol = "compute.v1"

// Req represents a client-to-server RPC request.
type Req struct {
	Type   string          `json:"t"` // "req"
	ID     string          `json:"id"`
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params,omitempty"`
	Trace  string          `json:"trace,omitempty"`
	Idem   string          `json:"idem,omitempty"`
}

// Res represents a server-to-client RPC response.
type Res struct {
	Type    string          `json:"t"` // "res"
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
	TraceID string          `json:"trace_id,omitempty"`
}

// Evt represents a server-to-client subscription event.
type Evt struct {
	Type  string      `json:"t"` // "evt"
	Sub   string      `json:"sub"`
	Topic string      `json:"topic"`
	Seq   int64       `json:"seq"`
	Data  interface{} `json:"data"`
}

// StreamMsg represents a stream control message (open, close, resize, credit, exit).
type StreamMsg struct {
	Type   string      `json:"t"` // "stream"
	SID    uint32      `json:"sid"`
	Action string      `json:"action"` // open, close, resize, credit, exit
	Data   interface{} `json:"data,omitempty"`
}

// HelloMsg is the first frame sent by server upon WebSocket connect.
type HelloMsg struct {
	Type          string       `json:"t"` // "hello"
	ServerVersion string       `json:"server_version"`
	Session       SessionInfo  `json:"session"`
	Limits        ServerLimits `json:"limits"`
	HeartbeatMS   int          `json:"heartbeat_ms"`
}

type SessionInfo struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	Auth     string `json:"auth"` // "cookie" or "api_key"
	KeyID    string `json:"key_id,omitempty"`
}

type ServerLimits struct {
	MaxMessageBytes int `json:"max_message_bytes"`
	MaxInflight     int `json:"max_inflight"`
}

// ByeMsg is sent by the server before closing an invalid/revoked connection.
type ByeMsg struct {
	Type   string `json:"t"` // "bye"
	Code   int    `json:"code"`
	Reason string `json:"reason"`
}

// ===== Domain Payloads =====

type Port struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"` // "http" or "tcp"
	Public   bool   `json:"public"`
	Auth     string `json:"auth,omitempty"` // "none" or "api_key"
}

type VolumeMount struct {
	Volume   string `json:"volume"`
	SizeMB   int    `json:"size_mb"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only"`
}

type IdlePolicy struct {
	Mode         string `json:"mode"`                    // "none", "suspend", "stop"
	AfterSeconds int    `json:"after_seconds,omitempty"` // default 300
	WakeOn       string `json:"wake_on,omitempty"`       // "http" or "none"
	CPUThreshold int    `json:"cpu_threshold_percent,omitempty"`
}

type InstanceCreate struct {
	Name               string            `json:"name"`
	Kind               string            `json:"kind"` // "vm" or "container"
	Image              string            `json:"image"`
	Template           string            `json:"template,omitempty"`
	Size               string            `json:"size,omitempty"`
	VPC                string            `json:"vpc,omitempty"`
	IP                 string            `json:"ip,omitempty"`
	DiskMB             int               `json:"disk_mb,omitempty"`
	Volumes            []VolumeMount     `json:"volumes,omitempty"`
	Ports              []Port            `json:"ports,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	Secrets            map[string]string `json:"secrets,omitempty"`
	Cmd                []string          `json:"cmd,omitempty"`
	Entrypoint         []string          `json:"entrypoint,omitempty"`
	User               string            `json:"user,omitempty"`
	Workdir            string            `json:"workdir,omitempty"`
	Idle               IdlePolicy        `json:"idle,omitempty"`
	Restart            string            `json:"restart,omitempty"`
	Start              *bool             `json:"start,omitempty"`
	RegistryCredential string            `json:"registry_credential,omitempty"`
	StartupScript      string            `json:"startup_script,omitempty"`
	PoolID             string            `json:"pool_id,omitempty"`
	WorkerID           string            `json:"worker_id,omitempty"`
	Runtime            string            `json:"runtime,omitempty"`
	RuntimeConfig      map[string]any    `json:"runtime_config,omitempty"`
	NetworkID          string            `json:"network_id,omitempty"`
}

// RuntimeCapability describes the availability and feature flags of a sandbox
// runtime (e.g. firecracker, qemu, podman) on a worker or across the cluster.
type RuntimeCapability struct {
	Kind               string          `json:"kind"`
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

// ClusterCapabilitiesResponse reports cluster-wide runtime capabilities,
// defaults, protocol version, and active scheduling policy.
type ClusterCapabilitiesResponse struct {
	DefaultRuntime   string                       `json:"default_runtime"`
	ProtocolVersion  int                          `json:"protocol_version"`
	Runtimes         map[string]RuntimeCapability `json:"runtimes"`
	DefaultImages    map[string]string            `json:"default_images,omitempty"`
	SchedulingPolicy ClusterSchedulingPolicy      `json:"scheduling_policy"`
	Features         []string                     `json:"features,omitempty"`
}

type APIKeyCreateReq struct {
	Name      string `json:"name"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
}

type APIKeyCreateResp struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Token     string `json:"token"` // mfk_<key_id>_<secret> (Returned once!)
	Prefix    string `json:"prefix"`
	CreatedAt int64  `json:"created_at"`
}

type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type LoginResponse struct {
	User     UserInfo `json:"user"`
	CSRF     string   `json:"csrf_token"`
	MustWait int      `json:"must_wait_seconds,omitempty"`
}

type UserInfo struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
}

// Job REST payloads.
type JobCreateRequest struct {
	Type        string                 `json:"type"`
	PoolID      string                 `json:"pool_id,omitempty"`
	Priority    int                    `json:"priority,omitempty"`
	Source      string                 `json:"source,omitempty"`
	RepoID      string                 `json:"repo_id,omitempty"`
	RepoURL     string                 `json:"repo_url,omitempty"`
	RepoName    string                 `json:"repo_name,omitempty"`
	Branch      string                 `json:"branch,omitempty"`
	CommitSHA   string                 `json:"commit_sha,omitempty"`
	Spec        JobSpec                `json:"spec"`
	RetryPolicy map[string]interface{} `json:"retry_policy,omitempty"`
	DeadlineAt  *int64                 `json:"deadline_at,omitempty"`
}
type JobResponse struct {
	ID                  string              `json:"id"`
	OrganizationID      string              `json:"organization_id"`
	OwnerID             string              `json:"owner_id"`
	PoolID              string              `json:"pool_id,omitempty"`
	Type                string              `json:"type"`
	State               string              `json:"state"`
	Priority            int                 `json:"priority"`
	Spec                json.RawMessage     `json:"spec"`
	Result              json.RawMessage     `json:"result,omitempty"`
	Environment         *JobEnvironmentSpec `json:"environment,omitempty"`
	BaseImage           string              `json:"base_image,omitempty"`
	TemplateID          string              `json:"template_id,omitempty"`
	EnvSetupDurationMs  int64               `json:"env_setup_duration_ms,omitempty"`
	ExecutionDurationMs int64               `json:"execution_duration_ms,omitempty"`
	FailurePhase        string              `json:"failure_phase,omitempty"`
	Phases              []JobPhaseResponse  `json:"phases,omitempty"`
	QueuedAt            *int64              `json:"queued_at,omitempty"`
	StartedAt           *int64              `json:"started_at,omitempty"`
	FinishedAt          *int64              `json:"finished_at,omitempty"`
	CreatedAt           int64               `json:"created_at"`
	UpdatedAt           int64               `json:"updated_at"`
}

type JobPhaseResponse struct {
	ID          string `json:"id"`
	JobID       string `json:"job_id"`
	Phase       string `json:"phase"`
	StepIndex   int    `json:"step_index"`
	Status      string `json:"status"`
	ExitCode    int    `json:"exit_code"`
	DurationMs  int64  `json:"duration_ms"`
	Error       string `json:"error,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	CompletedAt *int64 `json:"completed_at,omitempty"`
}
type JobListResponse struct {
	Jobs       []JobResponse `json:"jobs"`
	NextCursor string        `json:"next_cursor,omitempty"`
}
type JobLogsRequest struct {
	AfterSequence int64  `json:"after_sequence,omitempty"`
	Limit         int    `json:"limit,omitempty"`
	Stream        string `json:"stream,omitempty"`
}
type JobArtifactsResponse struct {
	Artifacts []ArtifactResponse `json:"artifacts"`
}
type ArtifactResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
}
type WorkerTokenCreateRequest struct {
	Name      string `json:"name"`
	PoolID    string `json:"pool_id,omitempty"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
}
type WorkerTokenResponse struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Token     string `json:"token"`
	Prefix    string `json:"prefix"`
	PoolID    string `json:"pool_id,omitempty"`
	ExpiresAt *int64 `json:"expires_at,omitempty"`
	CreatedAt int64  `json:"created_at"`
}
type PoolCreateRequest struct {
	Name   string                 `json:"name"`
	Labels map[string]string      `json:"labels,omitempty"`
	Policy map[string]interface{} `json:"policy,omitempty"`
}
type PoolResponse struct {
	ID             string                 `json:"id"`
	OrganizationID string                 `json:"organization_id"`
	Name           string                 `json:"name"`
	Labels         map[string]string      `json:"labels"`
	Policy         map[string]interface{} `json:"policy"`
	CreatedAt      int64                  `json:"created_at"`
	UpdatedAt      int64                  `json:"updated_at"`
}

type AuthStatusResponse struct {
	AuthEnabled   bool   `json:"auth_enabled"`
	SignupEnabled bool   `json:"signup_enabled"`
	AdminUsername string `json:"admin_username,omitempty"`
}

// ClusterSchedulingPolicy governs cluster-wide CPU, RAM, and disk scheduling limits.
type ClusterSchedulingPolicy struct {
	Strategy               string  `json:"strategy"` // "least_loaded", "round_robin", "bin_pack", "spread"
	CPUWeight              float64 `json:"cpu_weight"`
	MemoryWeight           float64 `json:"memory_weight"`
	DiskWeight             float64 `json:"disk_weight"`
	CPUSoftOvercommitRatio float64 `json:"cpu_soft_overcommit_ratio"`
	CPUHardOvercommitRatio float64 `json:"cpu_hard_overcommit_ratio"`
	CPUShareWeightBase     int     `json:"cpu_share_weight_base"`
	MemoryHardGuarantee    bool    `json:"memory_hard_guarantee"`
	IdleRAMSnapshotEnabled bool    `json:"idle_ram_snapshot_enabled"`
	IdleThresholdSeconds   int     `json:"idle_threshold_seconds"`
	AutoReclaimOnPressure  bool    `json:"auto_reclaim_on_pressure"`
	HostReservedVCPUs      int     `json:"host_reserved_vcpus"`
	HostReservedMemoryMB   int     `json:"host_reserved_memory_mb"`
	HostReservedDiskMB     int     `json:"host_reserved_disk_mb"`
	DiskHardEnforcement    bool    `json:"disk_hard_enforcement"`
}

// DefaultSchedulingPolicy returns the safe default cluster scheduling policy.
func DefaultSchedulingPolicy() ClusterSchedulingPolicy {
	return ClusterSchedulingPolicy{
		Strategy:               "least_loaded",
		CPUWeight:              0.35,
		MemoryWeight:           0.40,
		DiskWeight:             0.25,
		CPUSoftOvercommitRatio: 1.5,
		CPUHardOvercommitRatio: 2.0,
		CPUShareWeightBase:     100,
		MemoryHardGuarantee:    true,
		IdleRAMSnapshotEnabled: true,
		IdleThresholdSeconds:   900,
		AutoReclaimOnPressure:  true,
		HostReservedVCPUs:      1,
		HostReservedMemoryMB:   512,
		HostReservedDiskMB:     2048,
		DiskHardEnforcement:    true,
	}
}

// UpdateWorkerRequest updates mutable worker node pool, allocation limits, status, and labels.
type UpdateWorkerRequest struct {
	PoolID          *string            `json:"pool_id,omitempty"`
	AllocatedVCPUs  *int               `json:"allocated_vcpus,omitempty"`
	AllocatedMemMB  *int               `json:"allocated_mem_mb,omitempty"`
	AllocatedDiskMB *int               `json:"allocated_disk_mb,omitempty"`
	Labels          *map[string]string `json:"labels,omitempty"`
	Status          *string            `json:"status,omitempty"`
}

// MigrateVMRequest migrates a sandbox disk to a target worker or pool.
type MigrateVMRequest struct {
	TargetWorkerID string `json:"target_worker_id,omitempty"`
	TargetPoolID   string `json:"target_pool_id,omitempty"`
	Start          *bool  `json:"start,omitempty"`
}

// MigratePoolRequest moves workers and/or sandboxes out of a pool.
type MigratePoolRequest struct {
	TargetPoolID     string `json:"target_pool_id,omitempty"`
	TargetWorkerID   string `json:"target_worker_id,omitempty"`
	MigrateWorkers   bool   `json:"migrate_workers,omitempty"`
	MigrateSandboxes bool   `json:"migrate_sandboxes,omitempty"`
}

// PoolMigrationResponse summarizes a pool migration operation.
type PoolMigrationResponse struct {
	SourcePoolID      string   `json:"source_pool_id"`
	TargetPoolID      string   `json:"target_pool_id"`
	WorkersMoved      int      `json:"workers_moved"`
	WorkersFailed     int      `json:"workers_failed"`
	SandboxesMigrated int      `json:"sandboxes_migrated"`
	SandboxesFailed   int      `json:"sandboxes_failed"`
	MovedWorkerIDs    []string `json:"moved_worker_ids"`
	MigratedVMIDs     []string `json:"migrated_vm_ids"`
	Errors            []string `json:"errors,omitempty"`
}

// MigrateWorkerRequest migrates all sandboxes off a worker node.
type MigrateWorkerRequest struct {
	TargetWorkerID string `json:"target_worker_id,omitempty"`
	TargetPoolID   string `json:"target_pool_id,omitempty"`
	CordonSource   bool   `json:"cordon_source,omitempty"`
}

// WorkerMigrationResponse summarizes a worker node migration operation.
type WorkerMigrationResponse struct {
	SourceWorkerID    string   `json:"source_worker_id"`
	TargetWorkerID    string   `json:"target_worker_id,omitempty"`
	TargetPoolID      string   `json:"target_pool_id,omitempty"`
	SandboxesMigrated int      `json:"sandboxes_migrated"`
	SandboxesFailed   int      `json:"sandboxes_failed"`
	MigratedVMIDs     []string `json:"migrated_vm_ids"`
	Errors            []string `json:"errors,omitempty"`
}

// BulkVMsRequest executes an action or deletion across multiple sandboxes.
type BulkVMsRequest struct {
	IDs    []string `json:"ids"`
	VMIDs  []string `json:"vm_ids,omitempty"`
	Action string   `json:"action,omitempty"` // "start", "stop", "save-state", "snapshot", "resume", "restart", "protect", "unprotect", "delete"
	Async  bool     `json:"async,omitempty"`
}

// BulkVMItemError reports a single failure in a bulk operation.
type BulkVMItemError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// BulkVMsResponse summarizes the outcome of a bulk VM operation.
type BulkVMsResponse struct {
	Action    string            `json:"action,omitempty"`
	Status    string            `json:"status,omitempty"`
	TaskID    string            `json:"task_id,omitempty"`
	Requested int               `json:"requested"`
	Queued    int               `json:"queued,omitempty"`
	Succeeded []string          `json:"succeeded"`
	Failed    []BulkVMItemError `json:"failed"`
	// Warnings reports items that were created but could not fully start, so a
	// queued bulk create does not silently look like a clean success.
	Warnings []BulkVMItemError `json:"warnings,omitempty"`
	// OperationIDs lists the durable operation records created for this
	// request, in item order. Each ID can be resolved through
	// GET /api/v1/operations/{id} while the work is still in flight.
	OperationIDs []string `json:"operation_ids,omitempty"`
}

// NetworkCreateRequest creates a named virtual network overlay.
type NetworkCreateRequest struct {
	Name       string `json:"name"`
	CIDR       string `json:"cidr,omitempty"`
	EgressMode string `json:"egress_mode,omitempty"`
	DNSEnabled *bool  `json:"dns_enabled,omitempty"`
}

// NetworkResponse describes a virtual network overlay and its allocation count.
type NetworkResponse struct {
	ID               string `json:"id"`
	OwnerID          string `json:"owner_id"`
	Name             string `json:"name"`
	CIDR             string `json:"cidr"`
	GatewayIP        string `json:"gateway_ip"`
	VNI              int    `json:"vni"`
	EgressMode       string `json:"egress_mode"`
	DNSEnabled       bool   `json:"dns_enabled"`
	AllocationsCount int    `json:"allocations_count"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
}

// NetworkAllocationResponse describes an IP/MAC allocation within a virtual network.
type NetworkAllocationResponse struct {
	ID        string `json:"id"`
	NetworkID string `json:"network_id"`
	IP        string `json:"ip"`
	VMID      string `json:"vm_id"`
	VMName    string `json:"vm_name,omitempty"`
	Runtime   string `json:"runtime,omitempty"`
	MAC       string `json:"mac"`
	NodeID    string `json:"node_id,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// NodeInviteCreateRequest creates a short-lived, hashed worker join invite token.
type NodeInviteCreateRequest struct {
	Name             string            `json:"name,omitempty"`
	PoolID           string            `json:"pool_id,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Runtimes         []string          `json:"runtimes,omitempty"`
	AutoProvision    bool              `json:"auto_provision,omitempty"`
	Reusable         bool              `json:"reusable,omitempty"`
	MaxUses          int               `json:"max_uses,omitempty"`
	ExpiresInSeconds int               `json:"expires_in_seconds,omitempty"`
	ControlPlaneURL  string            `json:"control_plane_url,omitempty"`
	WorkerHome       string            `json:"worker_home,omitempty"`
}

// NodeInviteResponse describes a node join invite. Token, InstallCommand, and
// DockerComposeCommand are populated only once on POST create and never returned
// on subsequent GET calls.
type NodeInviteResponse struct {
	ID                   string            `json:"id"`
	TokenPrefix          string            `json:"token_prefix"`
	Token                string            `json:"token,omitempty"`
	Name                 string            `json:"name,omitempty"`
	PoolID               string            `json:"pool_id"`
	Labels               map[string]string `json:"labels,omitempty"`
	Runtimes             []string          `json:"runtimes,omitempty"`
	AutoProvision        bool              `json:"auto_provision,omitempty"`
	Reusable             bool              `json:"reusable"`
	MaxUses              int               `json:"max_uses"`
	UseCount             int               `json:"use_count"`
	CreatedBy            string            `json:"created_by,omitempty"`
	ExpiresAt            int64             `json:"expires_at"`
	RevokedAt            *int64            `json:"revoked_at,omitempty"`
	CreatedAt            int64             `json:"created_at"`
	ControlPlaneURL      string            `json:"control_plane_url,omitempty"`
	ReachabilityWarning  string            `json:"reachability_warning,omitempty"`
	InstallCommand       string            `json:"install_command,omitempty"`
	UninstallCommand     string            `json:"uninstall_command,omitempty"`
	DockerComposeCommand string            `json:"docker_compose_command,omitempty"`
}

// TailscaleStatusResponse describes the host's Tailscale status and whether
// this Compute daemon is currently exposed on the private tailnet via
// `tailscale serve`.
type TailscaleStatusResponse struct {
	Available           bool     `json:"available"`
	Running             bool     `json:"running"`
	BackendState        string   `json:"backend_state,omitempty"`
	DNSName             string   `json:"dns_name,omitempty"`
	TailscaleIP         string   `json:"tailscale_ip,omitempty"`
	TailscaleIPs        []string `json:"tailscale_ips,omitempty"`
	ServeActive         bool     `json:"serve_active"`
	ServePort           int      `json:"serve_port,omitempty"`
	ServeURL            string   `json:"serve_url,omitempty"`
	ServeTarget         string   `json:"serve_target,omitempty"`
	ServeConflict       string   `json:"serve_conflict,omitempty"`
	SecurityBlockReason string   `json:"security_block_reason,omitempty"`
	Error               string   `json:"error,omitempty"`
}

// TailscaleServeToggleRequest enables or disables `tailscale serve` for this
// control plane on the private tailnet.
type TailscaleServeToggleRequest struct {
	Enabled bool `json:"enabled"`
	Port    int  `json:"port,omitempty"`
}

// NodeReachabilityResponse describes how remote worker nodes can reach this
// control plane, including detected LAN/Tailscale candidate URLs and any
// loopback-only binding warning.
type NodeReachabilityResponse struct {
	ListenAddr     string                   `json:"listen_addr"`
	LoopbackOnly   bool                     `json:"loopback_only"`
	PublicURL      string                   `json:"public_url,omitempty"`
	RecommendedURL string                   `json:"recommended_url"`
	CandidateURLs  []string                 `json:"candidate_urls,omitempty"`
	Warning        string                   `json:"warning,omitempty"`
	Remediation    string                   `json:"remediation,omitempty"`
	Tailscale      *TailscaleStatusResponse `json:"tailscale,omitempty"`
}

// WorkerProvisionAPIRequest requests installation/setup of runtimes or host components on a worker.
type WorkerProvisionAPIRequest struct {
	Components        []string `json:"components"`
	InstallBaseImages bool     `json:"install_base_images,omitempty"`
	ImageMode         string   `json:"image_mode,omitempty"`
}

// WorkerProvisionAPIResponse is returned when a worker provisioning operation is queued.
type WorkerProvisionAPIResponse struct {
	OperationID string   `json:"operation_id"`
	WorkerID    string   `json:"worker_id"`
	Status      string   `json:"status"`
	Components  []string `json:"components"`
}

// WorkerProfileUpdateRequest configures desired-state runtimes and auto-provisioning on a worker.
type WorkerProfileUpdateRequest struct {
	DesiredRuntimes []string `json:"desired_runtimes"`
	AutoProvision   *bool    `json:"auto_provision,omitempty"`
	ConvergeNow     bool     `json:"converge_now,omitempty"`
}

// WorkerConvergeResponse reports the result of a desired-state convergence check on a worker.
type WorkerConvergeResponse struct {
	WorkerID        string   `json:"worker_id"`
	Status          string   `json:"status"` // "converged", "provisioning", "missing_components", "skipped"
	DesiredRuntimes []string `json:"desired_runtimes,omitempty"`
	Missing         []string `json:"missing,omitempty"`
	OperationID     string   `json:"operation_id,omitempty"`
	Message         string   `json:"message,omitempty"`
}

// WorkerDecommissionRequest rolls back / decommissions an enrolled worker node
// on both the control plane and (optionally) the remote worker host.
type WorkerDecommissionRequest struct {
	UninstallHost bool `json:"uninstall_host,omitempty"`
	KeepData      bool `json:"keep_data,omitempty"`
	RemoveRecord  bool `json:"remove_record,omitempty"`
}

// WorkerDecommissionResponse summarizes a worker rollback/decommission action.
type WorkerDecommissionResponse struct {
	WorkerID             string `json:"worker_id"`
	Status               string `json:"status"` // "decommissioned", "revoked"
	HostUninstalled      bool   `json:"host_uninstalled"`
	HostError            string `json:"host_error,omitempty"`
	RecordRemoved        bool   `json:"record_removed"`
	LocalRollbackCommand string `json:"local_rollback_command,omitempty"`
}

// NodeJoinRequest exchanges an invite token for a unique per-node bearer credential.
type NodeJoinRequest struct {
	Token        string                       `json:"token"`
	Name         string                       `json:"name,omitempty"`
	Arch         string                       `json:"arch,omitempty"`
	AgentVersion string                       `json:"agent_version,omitempty"`
	Runtimes     map[string]RuntimeCapability `json:"runtimes,omitempty"`
	Capabilities map[string]interface{}       `json:"capabilities,omitempty"`
	WGPublicKey  string                       `json:"wg_public_key,omitempty"`
	WGEndpoint   string                       `json:"wg_endpoint,omitempty"`
}

// NodeJoinResponse returns the one-time per-node bearer credential and control-plane endpoints.
type NodeJoinResponse struct {
	NodeID          string   `json:"node_id"`
	Name            string   `json:"name"`
	PoolID          string   `json:"pool_id"`
	Credential      string   `json:"credential"`
	ControlPlaneURL string   `json:"control_plane_url"`
	WSURL           string   `json:"ws_url"`
	Runtimes        []string `json:"runtimes,omitempty"`
}

// ProjectEnvRecord describes a cached, content-addressed project environment artifact.
type ProjectEnvRecord struct {
	ID          string `json:"id"`
	OwnerID     string `json:"owner_id,omitempty"`
	ProjectName string `json:"project_name"`
	EnvHash     string `json:"env_hash"`
	Runtime     string `json:"runtime"`
	Arch        string `json:"arch"`
	ArtifactRef string `json:"artifact_ref,omitempty"`
	SpecJSON    string `json:"spec_json"`
	SizeBytes   int64  `json:"size_bytes"`
	Status      string `json:"status"`
	LastUsedAt  string `json:"last_used_at"`
	CreatedAt   string `json:"created_at"`
}

// ProjectEnvResolveRequest resolves a project environment cache entry and optional warm VM lease.
type ProjectEnvResolveRequest struct {
	ProjectName string `json:"project_name"`
	ProjectKey  string `json:"project_key,omitempty"`
	EnvHash     string `json:"env_hash"`
	Runtime     string `json:"runtime,omitempty"`
	Arch        string `json:"arch,omitempty"`
	SpecJSON    string `json:"spec_json,omitempty"`
	Lifecycle   string `json:"lifecycle,omitempty"`
	Fresh       bool   `json:"fresh,omitempty"`
}

// ProjectEnvResolveResponse reports cache hit status and warm VM lease acquisition for a resolve request.
type ProjectEnvResolveResponse struct {
	Environment            ProjectEnvRecord `json:"environment"`
	CacheHit               bool             `json:"cache_hit"`
	WarmVMID               string           `json:"warm_vm_id,omitempty"`
	LeaseAcquired          bool             `json:"lease_acquired"`
	LeaseToken             string           `json:"lease_token,omitempty"`
	EphemeralCloneRequired bool             `json:"ephemeral_clone_required"`
	TargetArch             string           `json:"target_arch"`
}

// ProjectEnvReleaseLeaseRequest releases a previously acquired warm project VM lease.
type ProjectEnvReleaseLeaseRequest struct {
	ProjectKey string `json:"project_key"`
	LeaseToken string `json:"lease_token"`
}

// ProjectEnvReadyRequest marks a project environment artifact as ready (or updates its status).
type ProjectEnvReadyRequest struct {
	ArtifactRef string `json:"artifact_ref,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	Status      string `json:"status,omitempty"`
}

// ProjectEnvPruneRequest configures TTL and LRU cache eviction for project environments.
type ProjectEnvPruneRequest struct {
	MaxCacheGB float64 `json:"max_cache_gb,omitempty"`
	TTLHours   int     `json:"ttl_hours,omitempty"`
}

// ProjectEnvPruneResponse summarizes the project environments evicted by a prune operation.
type ProjectEnvPruneResponse struct {
	PrunedCount int      `json:"pruned_count"`
	FreedBytes  int64    `json:"freed_bytes"`
	PrunedIDs   []string `json:"pruned_ids"`
}
