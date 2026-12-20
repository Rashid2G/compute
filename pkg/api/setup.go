package api

import "time"

// SetupStepStatus represents the state of a single post-startup setup step.
type SetupStepStatus struct {
	Name        string     `json:"name"`
	Status      string     `json:"status"` // pending, running, done, failed, skipped
	Detail      string     `json:"detail,omitempty"`
	Error       string     `json:"error,omitempty"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// SetupStatus describes the daemon's post-startup bootstrap status (directories,
// host prerequisites, internal SSH key, base kernel, rootfs, and optional QEMU
// cloud image).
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
