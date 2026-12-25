package api

import (
	"time"

	"github.com/Rashid2G/compute/pkg/model"
)

// SetupStepStatus represents the state of a single post-startup setup step.
type SetupStepStatus struct {
	Name        string     `json:"name"`
	Status      string     `json:"status"` // pending, running, done, failed, skipped
	Detail      string     `json:"detail,omitempty"`
	Error       string     `json:"error,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// SetupStatus describes the daemon's post-startup bootstrap status.
type SetupStatus struct {
	State       string            `json:"state"` // pending, running, ready, failed, skipped
	Mode        string            `json:"mode"`  // auto, download, prebuilt, build, none
	DataDir     string            `json:"data_dir"`
	ImagesDir   string            `json:"images_dir"`
	VMsDir      string            `json:"vms_dir"`
	DBPath      string            `json:"db_path"`
	SSHKeyPath  string            `json:"ssh_key_path,omitempty"`
	StartedAt   *time.Time        `json:"started_at,omitempty"`
	CompletedAt *time.Time        `json:"completed_at,omitempty"`
	Error       string            `json:"error,omitempty"`
	Steps       []SetupStepStatus `json:"steps"`
	Logs        []string          `json:"logs,omitempty"`
}

// HealthResponse reports basic control-plane liveness.
type HealthResponse struct {
	Status    string    `json:"status"`
	Timestamp time.Time `json:"timestamp"`
}

// ReadyCheck reports the result of a single readiness dependency check.
type ReadyCheck struct {
	Name      string `json:"name"`
	OK        bool   `json:"ok"`
	Message   string `json:"message,omitempty"`
	LatencyMs int64  `json:"latency_ms,omitempty"`
}

// ReadyResponse reports control-plane readiness across critical subsystems.
type ReadyResponse struct {
	Ready     bool         `json:"ready"`
	Status    string       `json:"status"`
	Checks    []ReadyCheck `json:"checks,omitempty"`
	Timestamp time.Time    `json:"timestamp"`
}

// VersionInfo describes the running daemon build and API version.
type VersionInfo struct {
	Version    string `json:"version"`
	GitCommit  string `json:"git_commit,omitempty"`
	BuildDate  string `json:"build_date,omitempty"`
	GoVersion  string `json:"go_version,omitempty"`
	Platform   string `json:"platform,omitempty"`
	APIVersion string `json:"api_version"`
}

// ClusterCapabilitiesResponse summarizes runtimes and features available in the cluster.
type ClusterCapabilitiesResponse struct {
	Runtimes          []model.RuntimeCapability `json:"runtimes"`
	NodesTotal        int                       `json:"nodes_total"`
	NodesReady        int                       `json:"nodes_ready"`
	SupportsWireGuard bool                      `json:"supports_wireguard"`
	SupportsOverlay   bool                      `json:"supports_overlay"`
	Features          []string                  `json:"features,omitempty"`
}
