package model

// ArtifactKind identifies the format of a content-addressed Artifact.
type ArtifactKind string

const (
	ArtifactKindRootFSExt4 ArtifactKind = "rootfs-ext4"
	ArtifactKindQCOW2      ArtifactKind = "qcow2"
	ArtifactKindOCITar     ArtifactKind = "oci-tar"
	ArtifactKindKernel     ArtifactKind = "kernel"
	ArtifactKindSnapshot   ArtifactKind = "snapshot"
)

// Artifact represents a content-addressed image, kernel, archive, or snapshot blob.
type Artifact struct {
	ObjectMeta
	Spec   ArtifactSpec   `json:"spec"`
	Status ArtifactStatus `json:"status"`
}

// ArtifactSpec declares immutable identity, format, and chunking metadata for an Artifact.
type ArtifactSpec struct {
	Digest      string       `json:"digest"`
	Kind        ArtifactKind `json:"kind"`
	Arch        string       `json:"arch,omitempty"`
	SizeBytes   int64        `json:"size_bytes"`
	ChunkSize   int64        `json:"chunk_size,omitempty"`
	ChunkHashes []string     `json:"chunk_hashes,omitempty"`
	Visibility  string       `json:"visibility,omitempty"`
	SourceURL   string       `json:"source_url,omitempty"`
	BuildJobID  string       `json:"build_job_id,omitempty"`
}

// ArtifactStatus reports availability and node cache placement for an Artifact.
type ArtifactStatus struct {
	Phase       string      `json:"phase,omitempty"`
	CachedNodes []string    `json:"cached_nodes,omitempty"`
	Conditions  []Condition `json:"conditions,omitempty"`
}
