// Package api defines the clean, declarative REST and WebSocket API contracts
// for Compute, referencing first-class resource types from pkg/model.
package api

import (
	"encoding/json"
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

// APIVersion is the current wire contract version prefix.
const APIVersion = "v1"

// --- Generic & Typed List Responses ---

// NodeList returns a versioned list of Node objects.
type NodeList struct {
	Items           []model.Node `json:"items"`
	ResourceVersion int64        `json:"resource_version"`
	Total           int          `json:"total"`
}

// SandboxList returns a versioned list of Sandbox objects.
type SandboxList struct {
	Items           []model.Sandbox `json:"items"`
	ResourceVersion int64           `json:"resource_version"`
	Total           int             `json:"total"`
}

// JobList returns a versioned list of Job objects.
type JobList struct {
	Items           []model.Job `json:"items"`
	ResourceVersion int64       `json:"resource_version"`
	Total           int         `json:"total"`
}

// NetworkList returns a versioned list of Network objects.
type NetworkList struct {
	Items           []model.Network `json:"items"`
	ResourceVersion int64           `json:"resource_version"`
	Total           int             `json:"total"`
}

// NetworkEndpointList returns a versioned list of NetworkEndpoint objects.
type NetworkEndpointList struct {
	Items           []model.NetworkEndpoint `json:"items"`
	ResourceVersion int64                   `json:"resource_version"`
	Total           int                     `json:"total"`
}

// VolumeList returns a versioned list of Volume objects.
type VolumeList struct {
	Items           []model.Volume `json:"items"`
	ResourceVersion int64          `json:"resource_version"`
	Total           int            `json:"total"`
}

// VolumeAttachmentList returns a versioned list of VolumeAttachment objects.
type VolumeAttachmentList struct {
	Items           []model.VolumeAttachment `json:"items"`
	ResourceVersion int64                    `json:"resource_version"`
	Total           int                      `json:"total"`
}

// VolumeSnapshotList returns a versioned list of VolumeSnapshot objects.
type VolumeSnapshotList struct {
	Items           []model.VolumeSnapshot `json:"items"`
	ResourceVersion int64                  `json:"resource_version"`
	Total           int                    `json:"total"`
}

// ArtifactList returns a versioned list of Artifact objects.
type ArtifactList struct {
	Items           []model.Artifact `json:"items"`
	ResourceVersion int64            `json:"resource_version"`
	Total           int              `json:"total"`
}

// MigrationList returns a versioned list of Migration objects.
type MigrationList struct {
	Items           []model.Migration `json:"items"`
	ResourceVersion int64             `json:"resource_version"`
	Total           int               `json:"total"`
}

// IngressRouteList returns a versioned list of IngressRoute objects.
type IngressRouteList struct {
	Items           []model.IngressRoute `json:"items"`
	ResourceVersion int64                `json:"resource_version"`
	Total           int                  `json:"total"`
}

// PortForwardList returns a versioned list of PortForward objects.
type PortForwardList struct {
	Items           []model.PortForward `json:"items"`
	ResourceVersion int64               `json:"resource_version"`
	Total           int                 `json:"total"`
}

// TenantList returns a versioned list of Tenant objects.
type TenantList struct {
	Items           []model.Tenant `json:"items"`
	ResourceVersion int64          `json:"resource_version"`
	Total           int            `json:"total"`
}

// UserList returns a versioned list of User objects.
type UserList struct {
	Items           []model.User `json:"items"`
	ResourceVersion int64        `json:"resource_version"`
	Total           int          `json:"total"`
}

// APIKeyList returns a versioned list of APIKey objects.
type APIKeyList struct {
	Items           []model.APIKey `json:"items"`
	ResourceVersion int64          `json:"resource_version"`
	Total           int            `json:"total"`
}

// NodeTokenList returns a versioned list of NodeToken objects.
type NodeTokenList struct {
	Items           []model.NodeToken `json:"items"`
	ResourceVersion int64             `json:"resource_version"`
	Total           int               `json:"total"`
}

// AuditEventList returns a versioned list of AuditEvent objects.
type AuditEventList struct {
	Items           []model.AuditEvent `json:"items"`
	ResourceVersion int64              `json:"resource_version"`
	Total           int                `json:"total"`
}

// --- Common Action / Watch / Overview Contracts ---

// ActionResponse acknowledges an imperative action or state transition.
type ActionResponse struct {
	OK              bool   `json:"ok"`
	Action          string `json:"action"`
	ResourceID      string `json:"resource_id,omitempty"`
	ResourceVersion int64  `json:"resource_version,omitempty"`
	Message         string `json:"message,omitempty"`
}

// WatchFrame delivers a single versioned watch event over WebSocket or SSE.
type WatchFrame struct {
	Type            model.WatchEventType `json:"type"`
	Kind            model.ObjectKind     `json:"kind"`
	ResourceVersion int64                `json:"resource_version"`
	Object          json.RawMessage      `json:"object,omitempty"`
	ObjectID        string               `json:"object_id,omitempty"`
	TenantID        string               `json:"tenant_id,omitempty"`
	NodeID          string               `json:"node_id,omitempty"`
}

// ClusterOverview aggregates cluster-wide resource counts and capacity vectors.
type ClusterOverview struct {
	NodesTotal       int                  `json:"nodes_total"`
	NodesReady       int                  `json:"nodes_ready"`
	SandboxesTotal   int                  `json:"sandboxes_total"`
	SandboxesRunning int                  `json:"sandboxes_running"`
	JobsActive       int                  `json:"jobs_active"`
	NetworksTotal    int                  `json:"networks_total"`
	VolumesTotal     int                  `json:"volumes_total"`
	ArtifactsTotal   int                  `json:"artifacts_total"`
	MigrationsActive int                  `json:"migrations_active"`
	Capacity         model.ResourceVector `json:"capacity"`
	Allocatable      model.ResourceVector `json:"allocatable"`
	Allocated        model.ResourceVector `json:"allocated"`
	ActualUsage      model.ResourceVector `json:"actual_usage"`
	ResourceVersion  int64                `json:"resource_version"`
}

// --- Sandbox Requests & Interactive Streams ---

// CreateSandboxRequest creates a new declarative Sandbox.
type CreateSandboxRequest struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.SandboxSpec `json:"spec"`
}

// BulkItemError reports a per-item failure within a bulk operation.
type BulkItemError struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Error string `json:"error"`
}

// BulkCreateSandboxesRequest creates multiple declarative Sandboxes named <name_prefix>-1 .. <name_prefix>-<count>.
type BulkCreateSandboxesRequest struct {
	NamePrefix  string            `json:"name_prefix"`
	Count       int               `json:"count"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.SandboxSpec `json:"spec"`
}

// BulkCreateSandboxesResponse returns created Sandboxes and any per-item errors.
type BulkCreateSandboxesResponse struct {
	Created []model.Sandbox `json:"created"`
	Errors  []BulkItemError `json:"errors,omitempty"`
}

// BulkSandboxActionRequest applies a lifecycle action to multiple Sandboxes.
type BulkSandboxActionRequest struct {
	Action     string   `json:"action"`
	SandboxIDs []string `json:"sandbox_ids"`
}

// BulkSandboxActionResponse returns the succeeded Sandbox IDs and any per-item errors.
type BulkSandboxActionResponse struct {
	Action    string          `json:"action"`
	Succeeded []string        `json:"succeeded"`
	Errors    []BulkItemError `json:"errors,omitempty"`
}

// UpdateSandboxRequest patches metadata or spec of an existing Sandbox.
type UpdateSandboxRequest struct {
	Name            *string            `json:"name,omitempty"`
	Labels          map[string]string  `json:"labels,omitempty"`
	Annotations     map[string]string  `json:"annotations,omitempty"`
	Spec            *model.SandboxSpec `json:"spec,omitempty"`
	ResourceVersion *int64             `json:"resource_version,omitempty"`
}

// ExecRequest executes a command inside a running Sandbox.
type ExecRequest struct {
	Command    []string          `json:"command"`
	Env        map[string]string `json:"env,omitempty"`
	WorkDir    string            `json:"work_dir,omitempty"`
	User       string            `json:"user,omitempty"`
	Stdin      []byte            `json:"stdin,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
	TTY        bool              `json:"tty,omitempty"`
	Rows       int               `json:"rows,omitempty"`
	Cols       int               `json:"cols,omitempty"`
}

// ExecResponse captures the result of a non-streaming command execution.
type ExecResponse struct {
	ExitCode   int    `json:"exit_code"`
	Stdout     []byte `json:"stdout,omitempty"`
	Stderr     []byte `json:"stderr,omitempty"`
	TimedOut   bool   `json:"timed_out,omitempty"`
	DurationMs int64  `json:"duration_ms,omitempty"`
}

// ConsoleResizeMessage notifies an interactive PTY stream of terminal dimension changes.
type ConsoleResizeMessage struct {
	Rows int `json:"rows"`
	Cols int `json:"cols"`
}

// --- Job Requests ---

// CreateJobRequest creates a new declarative Job.
type CreateJobRequest struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.JobSpec     `json:"spec"`
}

// --- Network Requests ---

// CreateNetworkRequest creates a new declarative Network.
type CreateNetworkRequest struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.NetworkSpec `json:"spec"`
}

// --- Volume / Storage Requests ---

// CreateVolumeRequest creates a new persistent Volume.
type CreateVolumeRequest struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.VolumeSpec  `json:"spec"`
}

// ResizeVolumeRequest updates the requested capacity of an existing Volume.
type ResizeVolumeRequest struct {
	SizeMB          int64  `json:"size_mb"`
	ResourceVersion *int64 `json:"resource_version,omitempty"`
}

// CreateVolumeSnapshotRequest creates a point-in-time snapshot of a Volume.
type CreateVolumeSnapshotRequest struct {
	Name        string            `json:"name"`
	VolumeID    string            `json:"volume_id"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

// AttachVolumeRequest attaches a Volume to a Sandbox.
type AttachVolumeRequest struct {
	VolumeID  string `json:"volume_id"`
	SandboxID string `json:"sandbox_id"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// --- Artifact Requests ---

// CreateArtifactRequest registers a new content-addressed Artifact.
type CreateArtifactRequest struct {
	Name        string             `json:"name"`
	Labels      map[string]string  `json:"labels,omitempty"`
	Annotations map[string]string  `json:"annotations,omitempty"`
	Spec        model.ArtifactSpec `json:"spec"`
}

// --- Migration Requests ---

// CreateMigrationRequest schedules a Sandbox migration.
type CreateMigrationRequest struct {
	Name        string              `json:"name"`
	Labels      map[string]string   `json:"labels,omitempty"`
	Annotations map[string]string   `json:"annotations,omitempty"`
	Spec        model.MigrationSpec `json:"spec"`
}

// --- Ingress & PortForward Requests ---

// CreateIngressRouteRequest creates a declarative HTTP/HTTPS IngressRoute.
type CreateIngressRouteRequest struct {
	Name        string                 `json:"name"`
	Labels      map[string]string      `json:"labels,omitempty"`
	Annotations map[string]string      `json:"annotations,omitempty"`
	Spec        model.IngressRouteSpec `json:"spec"`
}

// CreatePortForwardRequest creates a declarative L4 PortForward rule.
type CreatePortForwardRequest struct {
	Name        string                `json:"name"`
	Labels      map[string]string     `json:"labels,omitempty"`
	Annotations map[string]string     `json:"annotations,omitempty"`
	Spec        model.PortForwardSpec `json:"spec"`
}

// --- Node & Enrollment Requests ---

// UpdateNodeRequest patches labels, annotations, or scheduling spec on a Node.
type UpdateNodeRequest struct {
	Labels          map[string]string `json:"labels,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Spec            *model.NodeSpec   `json:"spec,omitempty"`
	ResourceVersion *int64            `json:"resource_version,omitempty"`
}

// CreateNodeTokenRequest mints a node enrollment token for joining compute-worker nodes.
type CreateNodeTokenRequest struct {
	Name       string            `json:"name"`
	PoolID     string            `json:"pool_id,omitempty"`
	NodeLabels map[string]string `json:"node_labels,omitempty"`
	SingleUse  bool              `json:"single_use,omitempty"`
	TTLSeconds int               `json:"ttl_seconds,omitempty"`
}

// CreateNodeTokenResponse returns the created NodeToken metadata and its one-time secret.
type CreateNodeTokenResponse struct {
	Token  model.NodeToken `json:"token"`
	Secret string          `json:"secret"`
}

// --- Auth / Tenant / User / APIKey Requests ---

// CreateTenantRequest creates a new Tenant with quotas and fair-queue weight.
type CreateTenantRequest struct {
	Name        string            `json:"name"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Spec        model.TenantSpec  `json:"spec"`
}

// CreateUserRequest creates a new User account within a Tenant.
type CreateUserRequest struct {
	Name     string            `json:"name"`
	Email    string            `json:"email"`
	Username string            `json:"username"`
	Password string            `json:"password"`
	Role     string            `json:"role"`
	TenantID string            `json:"tenant_id,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// LoginRequest authenticates a user by username and password.
type LoginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// LoginResponse returns an issued session token and the authenticated User.
type LoginResponse struct {
	Token     string     `json:"token"`
	ExpiresAt time.Time  `json:"expires_at"`
	User      model.User `json:"user"`
}

// CreateAPIKeyRequest mints a scoped API key for programmatic access.
type CreateAPIKeyRequest struct {
	Name       string            `json:"name"`
	Scopes     []string          `json:"scopes,omitempty"`
	TTLSeconds int               `json:"ttl_seconds,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
}

// CreateAPIKeyResponse returns the created APIKey metadata and its one-time secret.
type CreateAPIKeyResponse struct {
	APIKey model.APIKey `json:"api_key"`
	Secret string       `json:"secret"`
}
