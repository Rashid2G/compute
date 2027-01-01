package model

import "time"

// TaintEffect defines how a node taint affects scheduling decisions.
type TaintEffect string

const (
	TaintEffectNoSchedule       TaintEffect = "NoSchedule"
	TaintEffectPreferNoSchedule TaintEffect = "PreferNoSchedule"
	TaintEffectNoExecute        TaintEffect = "NoExecute"
)

// Taint repels sandboxes unless they declare a matching Toleration.
type Taint struct {
	Key    string      `json:"key"`
	Value  string      `json:"value,omitempty"`
	Effect TaintEffect `json:"effect"`
}

// Toleration allows a sandbox to schedule onto a node with matching taints.
type Toleration struct {
	Key      string      `json:"key,omitempty"`
	Operator string      `json:"operator,omitempty"`
	Value    string      `json:"value,omitempty"`
	Effect   TaintEffect `json:"effect,omitempty"`
}

// Node represents a compute host running the uniform node agent.
type Node struct {
	ObjectMeta
	Spec   NodeSpec   `json:"spec"`
	Status NodeStatus `json:"status"`
}

// NodeSpec declares administrator-desired configuration for a node.
type NodeSpec struct {
	PoolID          string            `json:"pool_id,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	Taints          []Taint           `json:"taints,omitempty"`
	Unschedulable   bool              `json:"unschedulable,omitempty"`
	DesiredRuntimes []RuntimeKind     `json:"desired_runtimes,omitempty"`
	ResourceCaps    *ResourceVector   `json:"resource_caps,omitempty"`
}

// RuntimeCapability describes the availability and features of a runtime on a node.
type RuntimeCapability struct {
	Name              RuntimeKind `json:"name"`
	Available         bool        `json:"available"`
	Version           string      `json:"version,omitempty"`
	SupportsPause     bool        `json:"supports_pause,omitempty"`
	SupportsHibernate bool        `json:"supports_hibernate,omitempty"`
	SupportsDiskQuota bool        `json:"supports_disk_quota,omitempty"`
	SupportsSnapshots bool        `json:"supports_snapshots,omitempty"`
	Details           string      `json:"details,omitempty"`
}

// NodeStatus reports observed state, capacity, and capabilities of a node.
type NodeStatus struct {
	Phase             string              `json:"phase,omitempty"`
	Conditions        []Condition         `json:"conditions,omitempty"`
	Capacity          ResourceVector      `json:"capacity"`
	Allocatable       ResourceVector      `json:"allocatable"`
	Allocated         ResourceVector      `json:"allocated"`
	ActualUsage       ResourceVector      `json:"actual_usage"`
	Runtimes          []RuntimeCapability `json:"runtimes,omitempty"`
	WireGuardPubKey   string              `json:"wireguard_pub_key,omitempty"`
	WireGuardEndpoint string              `json:"wireguard_endpoint,omitempty"`
	Arch              string              `json:"arch,omitempty"`
	OS                string              `json:"os,omitempty"`
	KernelVersion     string              `json:"kernel_version,omitempty"`
	AgentVersion      string              `json:"agent_version,omitempty"`
	Hostname          string              `json:"hostname,omitempty"`
	IPAddress         string              `json:"ip_address,omitempty"`
}

// NodeLease is a lightweight periodic liveness record for a node.
type NodeLease struct {
	ObjectMeta
	Spec NodeLeaseSpec `json:"spec"`
}

// NodeLeaseSpec holds the ownership and timing fields of a NodeLease.
type NodeLeaseSpec struct {
	NodeID           string    `json:"node_id"`
	HolderID         string    `json:"holder_id"`
	LeaseDurationSec int       `json:"lease_duration_sec"`
	RenewTime        time.Time `json:"renew_time"`
	Transitions      int64     `json:"transitions"`
}
