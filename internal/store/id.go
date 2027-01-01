package store

import (
	"crypto/rand"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/Rashid2G/compute/pkg/model"
)

// Prefixes for time-sortable ULIDs across all Compute resources.
const (
	PrefixSandbox          = "sbx"
	PrefixNode             = "nod"
	PrefixNodeLease        = "nls"
	PrefixJob              = "job"
	PrefixNetwork          = "net"
	PrefixNetworkEndpoint  = "nep"
	PrefixVolume           = "vol"
	PrefixVolumeAttachment = "vat"
	PrefixVolumeSnapshot   = "vsn"
	PrefixArtifact         = "art"
	PrefixMigration        = "mig"
	PrefixIngressRoute     = "ing"
	PrefixPortForward      = "pfd"
	PrefixTenant           = "tnt"
	PrefixUser             = "usr"
	PrefixAPIKey           = "key"
	PrefixNodeToken        = "ntk"
	PrefixAudit            = "aud"
	PrefixSession          = "ses"
)

var (
	ulidMu      sync.Mutex
	ulidEntropy = ulid.Monotonic(rand.Reader, 0)
)

// NewID generates a strictly monotonic time-sortable ULID with the given prefix: <prefix>_<ULID>.
func NewID(prefix string) string {
	ulidMu.Lock()
	defer ulidMu.Unlock()
	id := ulid.MustNew(ulid.Timestamp(time.Now().UTC()), ulidEntropy)
	if prefix == "" {
		return id.String()
	}
	return fmt.Sprintf("%s_%s", prefix, id.String())
}

// PrefixForKind returns the canonical ULID prefix for an ObjectKind.
func PrefixForKind(kind model.ObjectKind) string {
	switch kind {
	case model.KindSandbox:
		return PrefixSandbox
	case model.KindNode:
		return PrefixNode
	case model.KindNodeLease:
		return PrefixNodeLease
	case model.KindJob:
		return PrefixJob
	case model.KindNetwork:
		return PrefixNetwork
	case model.KindNetworkEndpoint:
		return PrefixNetworkEndpoint
	case model.KindVolume:
		return PrefixVolume
	case model.KindVolumeAttachment:
		return PrefixVolumeAttachment
	case model.KindVolumeSnapshot:
		return PrefixVolumeSnapshot
	case model.KindArtifact:
		return PrefixArtifact
	case model.KindMigration:
		return PrefixMigration
	case model.KindIngressRoute:
		return PrefixIngressRoute
	case model.KindPortForward:
		return PrefixPortForward
	case model.KindTenant:
		return PrefixTenant
	case model.KindUser:
		return PrefixUser
	case model.KindAPIKey:
		return PrefixAPIKey
	case model.KindNodeToken:
		return PrefixNodeToken
	case model.KindAuditEvent:
		return PrefixAudit
	default:
		return "obj"
	}
}

// NewIDForKind generates a new ULID with the canonical prefix for kind.
func NewIDForKind(kind model.ObjectKind) string {
	return NewID(PrefixForKind(kind))
}

func NewSandboxID() string          { return NewID(PrefixSandbox) }
func NewNodeID() string             { return NewID(PrefixNode) }
func NewNodeLeaseID() string        { return NewID(PrefixNodeLease) }
func NewJobID() string              { return NewID(PrefixJob) }
func NewNetworkID() string          { return NewID(PrefixNetwork) }
func NewNetworkEndpointID() string  { return NewID(PrefixNetworkEndpoint) }
func NewVolumeID() string           { return NewID(PrefixVolume) }
func NewVolumeAttachmentID() string { return NewID(PrefixVolumeAttachment) }
func NewVolumeSnapshotID() string   { return NewID(PrefixVolumeSnapshot) }
func NewArtifactID() string         { return NewID(PrefixArtifact) }
func NewMigrationID() string        { return NewID(PrefixMigration) }
func NewIngressRouteID() string     { return NewID(PrefixIngressRoute) }
func NewPortForwardID() string      { return NewID(PrefixPortForward) }
func NewTenantID() string           { return NewID(PrefixTenant) }
func NewUserID() string             { return NewID(PrefixUser) }
func NewAPIKeyID() string           { return NewID(PrefixAPIKey) }
func NewNodeTokenID() string        { return NewID(PrefixNodeToken) }
func NewAuditID() string            { return NewID(PrefixAudit) }
func NewSessionID() string          { return NewID(PrefixSession) }

// ValidateID verifies that id matches the expected prefix and valid ULID structure.
func ValidateID(id, expectedPrefix string) bool {
	parts := strings.Split(id, "_")
	if len(parts) != 2 || parts[0] != expectedPrefix {
		return false
	}
	_, err := ulid.Parse(parts[1])
	return err == nil
}
