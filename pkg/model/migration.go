package model

import "time"

// MigrationStrategy selects how a Sandbox is transferred between nodes.
type MigrationStrategy string

const (
	MigrationStrategyCold    MigrationStrategy = "Cold"
	MigrationStrategyPreCopy MigrationStrategy = "PreCopy"
)

// Migration coordinates moving a Sandbox and its state from a source node to a target node.
type Migration struct {
	ObjectMeta
	Spec   MigrationSpec   `json:"spec"`
	Status MigrationStatus `json:"status"`
}

// MigrationSpec declares the desired target and strategy for migrating a Sandbox.
type MigrationSpec struct {
	SandboxID    string            `json:"sandbox_id"`
	TargetNodeID string            `json:"target_node_id,omitempty"`
	TargetPoolID string            `json:"target_pool_id,omitempty"`
	Strategy     MigrationStrategy `json:"strategy"`
	StartAfter   *time.Time        `json:"start_after,omitempty"`
}

// MigrationStatus reports observed transfer progress and lifecycle state of a Migration.
type MigrationStatus struct {
	Phase              string      `json:"phase,omitempty"`
	SourceNodeID       string      `json:"source_node_id,omitempty"`
	TargetNodeID       string      `json:"target_node_id,omitempty"`
	TargetClaimID      string      `json:"target_claim_id,omitempty"`
	BytesTransferred   int64       `json:"bytes_transferred"`
	TotalBytes         int64       `json:"total_bytes"`
	ObservedGeneration int64       `json:"observed_generation"`
	Conditions         []Condition `json:"conditions,omitempty"`
	StartedAt          *time.Time  `json:"started_at,omitempty"`
	FinishedAt         *time.Time  `json:"finished_at,omitempty"`
}
