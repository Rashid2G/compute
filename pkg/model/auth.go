package model

import "time"

// Tenant isolates quotas, scheduling weights, and resources for a group of users.
type Tenant struct {
	ObjectMeta
	Spec   TenantSpec   `json:"spec"`
	Status TenantStatus `json:"status"`
}

// TenantSpec declares resource quotas and fair-queue weight for a Tenant.
type TenantSpec struct {
	Quota        ResourceVector `json:"quota"`
	MaxSandboxes int            `json:"max_sandboxes,omitempty"`
	MaxNetworks  int            `json:"max_networks,omitempty"`
	MaxVolumes   int            `json:"max_volumes,omitempty"`
	Weight       int            `json:"weight,omitempty"`
}

// TenantStatus reports observed resource usage for a Tenant.
type TenantStatus struct {
	Usage        ResourceVector `json:"usage"`
	SandboxCount int            `json:"sandbox_count"`
}

// User represents an authenticated human or service identity.
type User struct {
	ObjectMeta
	Email        string `json:"email"`
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash,omitempty"`
	Role         string `json:"role"`
	Disabled     bool   `json:"disabled,omitempty"`
}

// APIKey authenticates programmatic API access for a User within a Tenant.
type APIKey struct {
	ObjectMeta
	UserID     string     `json:"user_id"`
	KeyHash    string     `json:"key_hash,omitempty"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

// NodeToken authorizes a compute-worker node to enroll with the control plane.
type NodeToken struct {
	ObjectMeta
	TokenHash    string            `json:"token_hash,omitempty"`
	PoolID       string            `json:"pool_id,omitempty"`
	Labels       map[string]string `json:"node_labels,omitempty"`
	SingleUse    bool              `json:"single_use,omitempty"`
	ExpiresAt    time.Time         `json:"expires_at"`
	UsedByNodeID string            `json:"used_by_node_id,omitempty"`
}

// AuditEvent records a security-relevant or state-mutating action.
type AuditEvent struct {
	ID           string         `json:"id"`
	TenantID     string         `json:"tenant_id"`
	ActorID      string         `json:"actor_id"`
	Action       string         `json:"action"`
	ResourceKind ObjectKind     `json:"resource_kind"`
	ResourceID   string         `json:"resource_id"`
	Result       string         `json:"result"`
	Details      map[string]any `json:"details,omitempty"`
	RemoteAddr   string         `json:"remote_addr,omitempty"`
	CreatedAt    time.Time      `json:"created_at"`
}
