package model

import "time"

// Job executes a bounded command inside an ephemeral Sandbox and optionally produces an Artifact.
type Job struct {
	ObjectMeta
	Spec   JobSpec   `json:"spec"`
	Status JobStatus `json:"status"`
}

// ArtifactBuildSpec describes an output artifact produced by a Job.
type ArtifactBuildSpec struct {
	Name       string       `json:"name"`
	Kind       ArtifactKind `json:"kind"`
	Arch       string       `json:"arch,omitempty"`
	Visibility string       `json:"visibility,omitempty"`
}

// JobSpec declares the desired execution parameters for a Job.
type JobSpec struct {
	Template       SandboxSpec        `json:"template"`
	Command        []string           `json:"command,omitempty"`
	Env            map[string]string  `json:"env,omitempty"`
	Retries        int                `json:"retries,omitempty"`
	TimeoutSec     int                `json:"timeout_sec,omitempty"`
	OutputArtifact *ArtifactBuildSpec `json:"output_artifact,omitempty"`
}

// JobStatus reports observed execution progress and outcome for a Job.
type JobStatus struct {
	Phase           string      `json:"phase,omitempty"`
	Attempts        int         `json:"attempts"`
	ActiveSandboxID string      `json:"active_sandbox_id,omitempty"`
	ExitCode        *int        `json:"exit_code,omitempty"`
	ArtifactID      string      `json:"artifact_id,omitempty"`
	Conditions      []Condition `json:"conditions,omitempty"`
	StartedAt       *time.Time  `json:"started_at,omitempty"`
	FinishedAt      *time.Time  `json:"finished_at,omitempty"`
}
