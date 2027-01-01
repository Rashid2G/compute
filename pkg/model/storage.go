package model

import "time"

// Volume is a persistent storage object that can be attached to sandboxes.
type Volume struct {
	ObjectMeta
	Spec    VolumeSpec     `json:"spec"`
	Binding *VolumeBinding `json:"binding,omitempty"`
	Status  VolumeStatus   `json:"status"`
}

// VolumeSpec declares desired storage class, size, affinity, and source for a Volume.
type VolumeSpec struct {
	StorageClass     string `json:"storage_class,omitempty"`
	SizeMB           int64  `json:"size_mb"`
	NodeAffinity     string `json:"node_affinity,omitempty"`
	SourceSnapshotID string `json:"source_snapshot_id,omitempty"`
	SourceArtifactID string `json:"source_artifact_id,omitempty"`
	ReadOnly         bool   `json:"read_only,omitempty"`
}

// VolumeBinding records the node and driver backing a provisioned Volume.
type VolumeBinding struct {
	NodeID     string    `json:"node_id"`
	Driver     string    `json:"driver,omitempty"`
	DevicePath string    `json:"device_path,omitempty"`
	BoundAt    time.Time `json:"bound_at"`
}

// VolumeStatus reports observed provisioning state for a Volume.
type VolumeStatus struct {
	Phase              string      `json:"phase,omitempty"`
	ActualSizeMB       int64       `json:"actual_size_mb"`
	ObservedGeneration int64       `json:"observed_generation"`
	Conditions         []Condition `json:"conditions,omitempty"`
}

// VolumeAttachment associates a Volume with a Sandbox on a specific node.
type VolumeAttachment struct {
	ObjectMeta
	Spec   VolumeAttachmentSpec   `json:"spec"`
	Status VolumeAttachmentStatus `json:"status"`
}

// VolumeAttachmentSpec declares the desired attachment of a Volume to a Sandbox.
type VolumeAttachmentSpec struct {
	VolumeID  string `json:"volume_id"`
	SandboxID string `json:"sandbox_id"`
	NodeID    string `json:"node_id"`
	MountPath string `json:"mount_path"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

// VolumeAttachmentStatus reports whether the attachment has been realized on the host.
type VolumeAttachmentStatus struct {
	Attached   bool        `json:"attached"`
	Conditions []Condition `json:"conditions,omitempty"`
}

// VolumeSnapshot represents a point-in-time snapshot of a Volume.
type VolumeSnapshot struct {
	ObjectMeta
	Spec   VolumeSnapshotSpec   `json:"spec"`
	Status VolumeSnapshotStatus `json:"status"`
}

// VolumeSnapshotSpec declares the source volume and node for a snapshot.
type VolumeSnapshotSpec struct {
	VolumeID    string `json:"volume_id"`
	NodeID      string `json:"node_id,omitempty"`
	Description string `json:"description,omitempty"`
}

// VolumeSnapshotStatus reports observed creation progress and digest of a snapshot.
type VolumeSnapshotStatus struct {
	Phase      string      `json:"phase,omitempty"`
	SizeMB     int64       `json:"size_mb"`
	Digest     string      `json:"digest,omitempty"`
	ArtifactID string      `json:"artifact_id,omitempty"`
	Conditions []Condition `json:"conditions,omitempty"`
}
