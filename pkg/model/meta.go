package model

import (
	"encoding/json"
	"strings"
	"time"
)

// ObjectKind identifies the resource type of a declarative Compute object.
type ObjectKind string

const (
	KindNode             ObjectKind = "Node"
	KindNodeLease        ObjectKind = "NodeLease"
	KindSandbox          ObjectKind = "Sandbox"
	KindJob              ObjectKind = "Job"
	KindNetwork          ObjectKind = "Network"
	KindNetworkEndpoint  ObjectKind = "NetworkEndpoint"
	KindVolume           ObjectKind = "Volume"
	KindVolumeAttachment ObjectKind = "VolumeAttachment"
	KindVolumeSnapshot   ObjectKind = "VolumeSnapshot"
	KindArtifact         ObjectKind = "Artifact"
	KindMigration        ObjectKind = "Migration"
	KindIngressRoute     ObjectKind = "IngressRoute"
	KindPortForward      ObjectKind = "PortForward"

	KindTenant     ObjectKind = "Tenant"
	KindUser       ObjectKind = "User"
	KindAPIKey     ObjectKind = "APIKey"
	KindNodeToken  ObjectKind = "NodeToken"
	KindAuditEvent ObjectKind = "AuditEvent"
)

// Common finalizer keys used by controllers and node agents to ensure safe cleanup.
const (
	FinalizerSandboxCleanup  = "compute.io/sandbox-cleanup"
	FinalizerNetworkCleanup  = "compute.io/network-cleanup"
	FinalizerVolumeInUse     = "compute.io/volume-in-use"
	FinalizerStorageCleanup  = "compute.io/storage-cleanup"
	FinalizerMigrationSource = "compute.io/migration-source"
	FinalizerArtifactCleanup = "compute.io/artifact-cleanup"
)

// ObjectMeta holds metadata common to every first-class Compute object.
type ObjectMeta struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	TenantID        string            `json:"tenant_id"`
	Labels          map[string]string `json:"labels,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	Generation      int64             `json:"generation"`
	ResourceVersion int64             `json:"resource_version"`
	Finalizers      []string          `json:"finalizers,omitempty"`
	DeletionTime    *time.Time        `json:"deletion_time,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// HasFinalizer reports whether the named finalizer is present on the object.
func (m *ObjectMeta) HasFinalizer(name string) bool {
	if m == nil {
		return false
	}
	for _, f := range m.Finalizers {
		if f == name {
			return true
		}
	}
	return false
}

// AddFinalizer appends the named finalizer if it is non-empty and not already present.
func (m *ObjectMeta) AddFinalizer(name string) {
	if m == nil || strings.TrimSpace(name) == "" || m.HasFinalizer(name) {
		return
	}
	m.Finalizers = append(m.Finalizers, name)
}

// RemoveFinalizer removes the named finalizer if present and reports whether it was removed.
func (m *ObjectMeta) RemoveFinalizer(name string) bool {
	if m == nil || len(m.Finalizers) == 0 {
		return false
	}
	for i, f := range m.Finalizers {
		if f == name {
			m.Finalizers = append(m.Finalizers[:i], m.Finalizers[i+1:]...)
			return true
		}
	}
	return false
}

// IsDeleting reports whether deletion has been requested for this object.
func (m *ObjectMeta) IsDeleting() bool {
	return m != nil && m.DeletionTime != nil && !m.DeletionTime.IsZero()
}

// ResourceVector quantifies compute, memory, storage, and I/O resources.
type ResourceVector struct {
	MilliVCPU int64 `json:"milli_vcpu"`
	MemoryMB  int64 `json:"memory_mb"`
	DiskMB    int64 `json:"disk_mb"`
	IOPS      int64 `json:"iops,omitempty"`
	NetMbps   int64 `json:"net_mbps,omitempty"`
	GPUs      int64 `json:"gpus,omitempty"`
}

// Add returns the component-wise sum of r and other.
func (r ResourceVector) Add(other ResourceVector) ResourceVector {
	return ResourceVector{
		MilliVCPU: r.MilliVCPU + other.MilliVCPU,
		MemoryMB:  r.MemoryMB + other.MemoryMB,
		DiskMB:    r.DiskMB + other.DiskMB,
		IOPS:      r.IOPS + other.IOPS,
		NetMbps:   r.NetMbps + other.NetMbps,
		GPUs:      r.GPUs + other.GPUs,
	}
}

// Sub returns the component-wise difference r - other.
func (r ResourceVector) Sub(other ResourceVector) ResourceVector {
	return ResourceVector{
		MilliVCPU: r.MilliVCPU - other.MilliVCPU,
		MemoryMB:  r.MemoryMB - other.MemoryMB,
		DiskMB:    r.DiskMB - other.DiskMB,
		IOPS:      r.IOPS - other.IOPS,
		NetMbps:   r.NetMbps - other.NetMbps,
		GPUs:      r.GPUs - other.GPUs,
	}
}

// HasNegative reports whether any component of r is negative.
func (r ResourceVector) HasNegative() bool {
	return r.MilliVCPU < 0 ||
		r.MemoryMB < 0 ||
		r.DiskMB < 0 ||
		r.IOPS < 0 ||
		r.NetMbps < 0 ||
		r.GPUs < 0
}

// FitsIn reports whether every component of r is non-negative and less than or equal to avail.
func (r ResourceVector) FitsIn(avail ResourceVector) bool {
	if r.HasNegative() || avail.HasNegative() {
		return false
	}
	return r.MilliVCPU <= avail.MilliVCPU &&
		r.MemoryMB <= avail.MemoryMB &&
		r.DiskMB <= avail.DiskMB &&
		r.IOPS <= avail.IOPS &&
		r.NetMbps <= avail.NetMbps &&
		r.GPUs <= avail.GPUs
}

// ClampNonNegative replaces any negative component with zero.
func (r ResourceVector) ClampNonNegative() ResourceVector {
	if r.MilliVCPU < 0 {
		r.MilliVCPU = 0
	}
	if r.MemoryMB < 0 {
		r.MemoryMB = 0
	}
	if r.DiskMB < 0 {
		r.DiskMB = 0
	}
	if r.IOPS < 0 {
		r.IOPS = 0
	}
	if r.NetMbps < 0 {
		r.NetMbps = 0
	}
	if r.GPUs < 0 {
		r.GPUs = 0
	}
	return r
}

// IsZero reports whether all components of r are zero.
func (r ResourceVector) IsZero() bool {
	return r.MilliVCPU == 0 &&
		r.MemoryMB == 0 &&
		r.DiskMB == 0 &&
		r.IOPS == 0 &&
		r.NetMbps == 0 &&
		r.GPUs == 0
}

// Standard Condition status values.
const (
	ConditionTrue    = "True"
	ConditionFalse   = "False"
	ConditionUnknown = "Unknown"
)

// Condition describes the latest observed state of a particular aspect of an object.
type Condition struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	Message            string    `json:"message,omitempty"`
	ObservedGeneration int64     `json:"observed_generation"`
	LastTransitionTime time.Time `json:"last_transition_time"`
}

// SetCondition inserts or updates a condition by Type in conds.
// LastTransitionTime is updated only when the condition is new or its Status changes.
// It returns true if the condition list was modified.
func SetCondition(conds *[]Condition, c Condition) bool {
	if conds == nil || strings.TrimSpace(c.Type) == "" {
		return false
	}
	now := c.LastTransitionTime
	if now.IsZero() {
		now = time.Now().UTC()
	}
	for i := range *conds {
		existing := &(*conds)[i]
		if existing.Type != c.Type {
			continue
		}
		if existing.Status == c.Status &&
			existing.Reason == c.Reason &&
			existing.Message == c.Message &&
			existing.ObservedGeneration == c.ObservedGeneration {
			return false
		}
		if existing.Status != c.Status {
			existing.LastTransitionTime = now
		}
		existing.Status = c.Status
		existing.Reason = c.Reason
		existing.Message = c.Message
		existing.ObservedGeneration = c.ObservedGeneration
		return true
	}
	c.LastTransitionTime = now
	*conds = append(*conds, c)
	return true
}

// WatchEventType classifies events emitted by the store WatchBroker.
type WatchEventType string

const (
	WatchEventAdded    WatchEventType = "ADDED"
	WatchEventModified WatchEventType = "MODIFIED"
	WatchEventDeleted  WatchEventType = "DELETED"
	WatchEventBookmark WatchEventType = "BOOKMARK"
	WatchEventClosed   WatchEventType = "CLOSED"
)

// WatchEvent represents a single versioned state transition for an object.
type WatchEvent struct {
	Type            WatchEventType  `json:"type"`
	Kind            ObjectKind      `json:"kind"`
	ResourceVersion int64           `json:"resource_version"`
	Object          json.RawMessage `json:"object,omitempty"`
	ObjectID        string          `json:"object_id,omitempty"`
	TenantID        string          `json:"tenant_id,omitempty"`
	NodeID          string          `json:"node_id,omitempty"`
}
