package firecracker

// MachineConfig defines vCPU and memory allocation
type MachineConfig struct {
	VCPUCount   int    `json:"vcpu_count"`
	MemSizeMiB  int    `json:"mem_size_mib"`
	Smt         bool   `json:"smt,omitempty"`
	CPUTemplate string `json:"cpu_template,omitempty"`
}

// TokenBucket defines a Firecracker rate-limiter token bucket.
type TokenBucket struct {
	Size         int64 `json:"size"`
	OneTimeBurst int64 `json:"one_time_burst,omitempty"`
	RefillTime   int64 `json:"refill_time"` // milliseconds
}

// RateLimiter defines bandwidth and/or ops rate limits for Firecracker drives and NICs.
type RateLimiter struct {
	Bandwidth *TokenBucket `json:"bandwidth,omitempty"`
	Ops       *TokenBucket `json:"ops,omitempty"`
}

// EntropyDevice configures the Firecracker virtio-rng entropy device.
type EntropyDevice struct{}

// BalloonConfig configures the Firecracker virtio-balloon memory device.
type BalloonConfig struct {
	AmountMiB             int  `json:"amount_mib"`
	DeflateOnOOM          bool `json:"deflate_on_oom"`
	StatsPollingIntervals int  `json:"stats_polling_interval_s,omitempty"`
}

// BootSource defines kernel and boot parameters
type BootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

// Drive defines disk storage for Firecracker
type Drive struct {
	DriveID      string       `json:"drive_id"`
	PathOnHost   string       `json:"path_on_host"`
	IsRootDevice bool         `json:"is_root_device"`
	IsReadOnly   bool         `json:"is_read_only"`
	RateLimiter  *RateLimiter `json:"rate_limiter,omitempty"`
}

// NetworkInterface configures guest NIC connected to a host TAP device
type NetworkInterface struct {
	IfaceID       string       `json:"iface_id"`
	GuestMAC      string       `json:"guest_mac"`
	HostDevName   string       `json:"host_dev_name"`
	RxRateLimiter *RateLimiter `json:"rx_rate_limiter,omitempty"`
	TxRateLimiter *RateLimiter `json:"tx_rate_limiter,omitempty"`
}

// Action defines instance actions like InstanceStart
type Action struct {
	ActionType string `json:"action_type"`
}

// VMState defines pause/resume state
type VMState struct {
	State string `json:"state"` // "Paused" or "Resumed"
}

// SnapshotCreateParams parameters for creating a full snapshot
type SnapshotCreateParams struct {
	SnapshotType string `json:"snapshot_type"` // "Full" or "Diff"
	SnapshotPath string `json:"snapshot_path"`
	MemFilePath  string `json:"mem_file_path"`
}

// NetworkOverride remaps a snapshot network interface to a new host TAP device on restore.
type NetworkOverride struct {
	IfaceID     string `json:"iface_id"`
	HostDevName string `json:"host_dev_name"`
}

// VsockOverride remaps the snapshot virtio-vsock host UDS path on restore.
type VsockOverride struct {
	UdsPath string `json:"uds_path"`
}

// SnapshotLoadParams parameters for loading a snapshot
type SnapshotLoadParams struct {
	SnapshotPath        string            `json:"snapshot_path"`
	MemFilePath         string            `json:"mem_file_path"`
	EnableDiffSnapshots bool              `json:"enable_diff_snapshots,omitempty"`
	ResumeVM            bool              `json:"resume_vm"`
	NetworkOverrides    []NetworkOverride `json:"network_overrides,omitempty"`
	VsockOverride       *VsockOverride    `json:"vsock_override,omitempty"`
}

// VsockConfig defines virtio-vsock device configuration for Firecracker API
type VsockConfig struct {
	VsockID  string `json:"vsock_id"`
	GuestCID uint32 `json:"guest_cid"`
	UdsPath  string `json:"uds_path"`
}
