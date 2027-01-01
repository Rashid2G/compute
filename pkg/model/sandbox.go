package model

import "time"

// DesiredState declares the target lifecycle state for a Sandbox.
type DesiredState string

const (
	DesiredStateRunning   DesiredState = "Running"
	DesiredStateStopped   DesiredState = "Stopped"
	DesiredStateSuspended DesiredState = "Suspended"
)

// RuntimeKind selects the isolation runtime executing a Sandbox.
type RuntimeKind string

const (
	RuntimeFirecracker RuntimeKind = "firecracker"
	RuntimeQEMU        RuntimeKind = "qemu"
	RuntimePodman      RuntimeKind = "podman"
)

// Sandbox is the fundamental isolated workload object.
type Sandbox struct {
	ObjectMeta
	Spec    SandboxSpec     `json:"spec"`
	Binding *SandboxBinding `json:"binding,omitempty"`
	Status  SandboxStatus   `json:"status"`
}

// ResourceRequirements declares requested (scheduled) and limit resources.
type ResourceRequirements struct {
	Requests ResourceVector `json:"requests"`
	Limits   ResourceVector `json:"limits"`
}

// PortSpec describes an exposed port mapping on a sandbox network interface.
type PortSpec struct {
	Name          string `json:"name,omitempty"`
	ContainerPort int    `json:"container_port"`
	HostPort      int    `json:"host_port,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
}

// SandboxNetworkRef attaches a sandbox to a declarative Network.
type SandboxNetworkRef struct {
	NetworkID   string     `json:"network_id"`
	StaticIP    string     `json:"static_ip,omitempty"`
	ExposePorts []PortSpec `json:"expose_ports,omitempty"`
}

// SandboxVolumeRef attaches a declarative Volume to a sandbox mount path.
type SandboxVolumeRef struct {
	VolumeID  string `json:"volume_id"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// PlacementSpec constrains where the scheduler may bind a sandbox.
type PlacementSpec struct {
	PoolID             string            `json:"pool_id,omitempty"`
	NodeID             string            `json:"node_id,omitempty"`
	NodeSelector       map[string]string `json:"node_selector,omitempty"`
	Tolerations        []Toleration      `json:"tolerations,omitempty"`
	AntiAffinityLabels map[string]string `json:"anti_affinity_labels,omitempty"`
}

// SandboxSpec declares the desired configuration of a Sandbox.
type SandboxSpec struct {
	DesiredState  DesiredState         `json:"desired_state"`
	Runtime       RuntimeKind          `json:"runtime"`
	ImageRef      string               `json:"image_ref"`
	Resources     ResourceRequirements `json:"resources"`
	Networks      []SandboxNetworkRef  `json:"networks,omitempty"`
	Volumes       []SandboxVolumeRef   `json:"volumes,omitempty"`
	SSHKeyVersion int64                `json:"ssh_key_version,omitempty"`
	EnvSecretRef  string               `json:"env_secret_ref,omitempty"`
	StartupScript string               `json:"startup_script,omitempty"`
	Placement     PlacementSpec        `json:"placement,omitempty"`
	RestartPolicy string               `json:"restart_policy,omitempty"`
	TTLSeconds    int                  `json:"ttl_seconds,omitempty"`
	Protected     bool                 `json:"protected,omitempty"`
}

// SandboxBinding records the scheduler's authoritative assignment of a sandbox to a node.
type SandboxBinding struct {
	NodeID  string    `json:"node_id"`
	BoundAt time.Time `json:"bound_at"`
	Epoch   int64     `json:"epoch"`
}

// SandboxEndpoints exposes network addresses and access URLs for a running sandbox.
type SandboxEndpoints struct {
	OverlayIP   string   `json:"overlay_ip,omitempty"`
	MAC         string   `json:"mac,omitempty"`
	Gateway     string   `json:"gateway,omitempty"`
	SSHHost     string   `json:"ssh_host,omitempty"`
	SSHPort     int      `json:"ssh_port,omitempty"`
	IngressURLs []string `json:"ingress_urls,omitempty"`
}

// SandboxStatus reports observed execution state for a Sandbox.
type SandboxStatus struct {
	Phase              string           `json:"phase,omitempty"`
	ObservedGeneration int64            `json:"observed_generation"`
	Conditions         []Condition      `json:"conditions,omitempty"`
	Endpoints          SandboxEndpoints `json:"endpoints,omitempty"`
	Reason             string           `json:"reason,omitempty"`
	Message            string           `json:"message,omitempty"`
	StartedAt          *time.Time       `json:"started_at,omitempty"`
	StoppedAt          *time.Time       `json:"stopped_at,omitempty"`
}
