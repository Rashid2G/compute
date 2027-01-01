package nodelink

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"github.com/Rashid2G/compute/pkg/model"
)

// StreamType identifies the purpose and wire protocol of a multiplexed yamux stream.
type StreamType string

const (
	// StreamControl carries bidirectional length-prefixed JSON control frames for
	// node registration, scoped ListSnapshot/Watch, NodeLease renewal, ReportStatus,
	// and RemoveFinalizer.
	StreamControl StreamType = "control"
	// StreamExec carries raw binary multiplexed exec frames (zero base64).
	StreamExec StreamType = "exec"
	// StreamConsole carries raw binary PTY console frames (zero base64).
	StreamConsole StreamType = "console"
	// StreamTunnel carries a raw bidirectional TCP byte stream to a sandbox endpoint.
	StreamTunnel StreamType = "tunnel"
	// StreamDiskTransfer carries raw binary sparse/chunked disk transfer data for Migration.
	StreamDiskTransfer StreamType = "disk_transfer"
)

// FrameType identifies the payload kind in raw binary StreamExec and StreamConsole frames.
type FrameType uint8

const (
	FrameStdin  FrameType = 1
	FrameStdout FrameType = 2
	FrameStderr FrameType = 3
	FrameResize FrameType = 4
	FrameExit   FrameType = 5
	FrameError  FrameType = 6
)

const (
	// MaxHeaderSize bounds the JSON StreamHeader size at stream start.
	MaxHeaderSize = 64 * 1024 // 64 KiB
	// MaxControlFrameSize bounds a single JSON control envelope frame.
	MaxControlFrameSize = 16 * 1024 * 1024 // 16 MiB
	// MaxBinaryFrameSize bounds a single raw binary exec/console frame payload.
	MaxBinaryFrameSize = 16 * 1024 * 1024 // 16 MiB
)

var (
	// ErrInvalidHeader is returned when a stream header is malformed or exceeds MaxHeaderSize.
	ErrInvalidHeader = errors.New("nodelink: invalid stream header")
	// ErrInvalidFrame is returned when a binary or control frame is malformed or exceeds limits.
	ErrInvalidFrame = errors.New("nodelink: invalid frame")
	// ErrNodeNotConnected is returned when attempting to open a stream to a disconnected node.
	ErrNodeNotConnected = errors.New("nodelink: node not connected")
	// ErrTunnelSSRF is returned when a tunnel target fails SSRF or endpoint ownership checks.
	ErrTunnelSSRF = errors.New("nodelink: tunnel target rejected by SSRF policy")
	// ErrUnauthorized is returned when a node request or connection is not authorized.
	ErrUnauthorized = errors.New("nodelink: unauthorized")
	// ErrHubClosed is returned when operating on a closed Hub.
	ErrHubClosed = errors.New("nodelink: hub closed")
	// ErrClientClosed is returned when operating on a closed Client.
	ErrClientClosed = errors.New("nodelink: client closed")
)

// StreamHeader is written as a 4-byte big-endian length prefix followed by JSON
// at the start of every yamux stream.
type StreamHeader struct {
	Type        StreamType        `json:"type"`
	SandboxID   string            `json:"sandbox_id,omitempty"`
	NetworkID   string            `json:"network_id,omitempty"`
	TargetIP    string            `json:"target_ip,omitempty"`
	TargetPort  int               `json:"target_port,omitempty"`
	MigrationID string            `json:"migration_id,omitempty"`
	VolumeID    string            `json:"volume_id,omitempty"`
	ArtifactID  string            `json:"artifact_id,omitempty"`
	Command     []string          `json:"command,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	User        string            `json:"user,omitempty"`
	WorkDir     string            `json:"work_dir,omitempty"`
	TTY         bool              `json:"tty,omitempty"`
	Rows        uint16            `json:"rows,omitempty"`
	Cols        uint16            `json:"cols,omitempty"`
}

// WriteStreamHeader writes a 4-byte big-endian length prefix and JSON-encoded StreamHeader.
func WriteStreamHeader(w io.Writer, hdr StreamHeader) error {
	if hdr.Type == "" {
		return fmt.Errorf("%w: empty stream type", ErrInvalidHeader)
	}
	data, err := json.Marshal(hdr)
	if err != nil {
		return fmt.Errorf("marshal stream header: %w", err)
	}
	if len(data) > MaxHeaderSize {
		return fmt.Errorf("%w: header length %d exceeds max %d", ErrInvalidHeader, len(data), MaxHeaderSize)
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	if err := writeAll(w, lenBuf[:]); err != nil {
		return err
	}
	return writeAll(w, data)
}

// ReadStreamHeader reads a 4-byte big-endian length prefix and JSON-encoded StreamHeader.
func ReadStreamHeader(r io.Reader) (StreamHeader, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return StreamHeader{}, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > MaxHeaderSize {
		return StreamHeader{}, fmt.Errorf("%w: invalid header length %d", ErrInvalidHeader, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return StreamHeader{}, err
	}
	var hdr StreamHeader
	if err := json.Unmarshal(buf, &hdr); err != nil {
		return StreamHeader{}, fmt.Errorf("%w: %v", ErrInvalidHeader, err)
	}
	if hdr.Type == "" {
		return StreamHeader{}, fmt.Errorf("%w: empty stream type", ErrInvalidHeader)
	}
	return hdr, nil
}

// WriteFrame writes a raw binary frame (1-byte FrameType + 4-byte big-endian length + payload).
// Arbitrary binary payloads are carried losslessly with zero base64 encoding.
func WriteFrame(w io.Writer, typ FrameType, payload []byte) error {
	if len(payload) > MaxBinaryFrameSize {
		return fmt.Errorf("%w: payload length %d exceeds max %d", ErrInvalidFrame, len(payload), MaxBinaryFrameSize)
	}
	var hdr [5]byte
	hdr[0] = byte(typ)
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)))
	if err := writeAll(w, hdr[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	return writeAll(w, payload)
}

// ReadFrame reads a raw binary frame (1-byte FrameType + 4-byte big-endian length + payload).
func ReadFrame(r io.Reader) (FrameType, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	typ := FrameType(hdr[0])
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxBinaryFrameSize {
		return 0, nil, fmt.Errorf("%w: frame length %d exceeds max %d", ErrInvalidFrame, n, MaxBinaryFrameSize)
	}
	if n == 0 {
		return typ, nil, nil
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

// EncodeResizePayload encodes PTY dimensions (rows, cols) into a 4-byte big-endian payload.
func EncodeResizePayload(rows, cols uint16) []byte {
	var b [4]byte
	binary.BigEndian.PutUint16(b[0:2], rows)
	binary.BigEndian.PutUint16(b[2:4], cols)
	return b[:]
}

// DecodeResizePayload decodes a 4-byte big-endian FrameResize payload into (rows, cols).
func DecodeResizePayload(b []byte) (rows, cols uint16, err error) {
	if len(b) != 4 {
		return 0, 0, fmt.Errorf("%w: resize payload must be 4 bytes, got %d", ErrInvalidFrame, len(b))
	}
	return binary.BigEndian.Uint16(b[0:2]), binary.BigEndian.Uint16(b[2:4]), nil
}

// WriteResizeFrame writes a FrameResize frame carrying (rows, cols).
func WriteResizeFrame(w io.Writer, rows, cols uint16) error {
	return WriteFrame(w, FrameResize, EncodeResizePayload(rows, cols))
}

// EncodeExitPayload encodes a process exit code into a 4-byte big-endian payload.
func EncodeExitPayload(exitCode int32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(exitCode))
	return b[:]
}

// DecodeExitPayload decodes a 4-byte big-endian FrameExit payload into an exit code.
func DecodeExitPayload(b []byte) (int32, error) {
	if len(b) != 4 {
		return 0, fmt.Errorf("%w: exit payload must be 4 bytes, got %d", ErrInvalidFrame, len(b))
	}
	return int32(binary.BigEndian.Uint32(b)), nil
}

// WriteExitFrame writes a FrameExit frame carrying exitCode.
func WriteExitFrame(w io.Writer, exitCode int32) error {
	return WriteFrame(w, FrameExit, EncodeExitPayload(exitCode))
}

// WriteErrorFrame writes a FrameError frame carrying an error message.
func WriteErrorFrame(w io.Writer, msg string) error {
	return WriteFrame(w, FrameError, []byte(msg))
}

// ControlOp identifies an RPC or server-push event on StreamControl.
type ControlOp string

const (
	OpRegister        ControlOp = "register"
	OpListSnapshot    ControlOp = "list_snapshot"
	OpWatch           ControlOp = "watch"
	OpWatchEvent      ControlOp = "watch_event"
	OpUnwatch         ControlOp = "unwatch"
	OpRenewLease      ControlOp = "renew_lease"
	OpReportStatus    ControlOp = "report_status"
	OpRemoveFinalizer ControlOp = "remove_finalizer"
	OpResponse        ControlOp = "response"
)

// ControlEnvelope is the length-prefixed JSON frame exchanged on StreamControl.
type ControlEnvelope struct {
	ID      string          `json:"id,omitempty"`
	Op      ControlOp       `json:"op"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   string          `json:"error,omitempty"`
	Code    string          `json:"code,omitempty"`
}

// WriteControlEnvelope writes a 4-byte big-endian length-prefixed JSON ControlEnvelope.
func WriteControlEnvelope(w io.Writer, env ControlEnvelope) error {
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal control envelope: %w", err)
	}
	if len(data) > MaxControlFrameSize {
		return fmt.Errorf("%w: control frame length %d exceeds max %d", ErrInvalidFrame, len(data), MaxControlFrameSize)
	}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
	if err := writeAll(w, lenBuf[:]); err != nil {
		return err
	}
	return writeAll(w, data)
}

// ReadControlEnvelope reads a 4-byte big-endian length-prefixed JSON ControlEnvelope.
func ReadControlEnvelope(r io.Reader) (ControlEnvelope, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return ControlEnvelope{}, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > MaxControlFrameSize {
		return ControlEnvelope{}, fmt.Errorf("%w: invalid control frame length %d", ErrInvalidFrame, n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return ControlEnvelope{}, err
	}
	var env ControlEnvelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return ControlEnvelope{}, fmt.Errorf("%w: %v", ErrInvalidFrame, err)
	}
	return env, nil
}

// RegisterRequest registers or updates a Node on StreamControl.
type RegisterRequest struct {
	Node model.Node `json:"node"`
}

// RegisterResponse returns the persisted Node, current global ResourceVersion,
// and an optional durable per-node credential token minted on enrollment.
type RegisterResponse struct {
	Node      model.Node `json:"node"`
	LatestRV  int64      `json:"latest_rv"`
	NodeToken string     `json:"node_token,omitempty"`
}

// ListSnapshotRequest requests a node-scoped snapshot of desired objects.
type ListSnapshotRequest struct {
	Kinds           []model.ObjectKind `json:"kinds,omitempty"`
	IncludeDeleting bool               `json:"include_deleting,omitempty"`
}

// ListSnapshotResponse returns the snapshot objects grouped by ObjectKind and a consistent RV.
type ListSnapshotResponse struct {
	Items           map[model.ObjectKind][]json.RawMessage `json:"items"`
	ResourceVersion int64                                  `json:"resource_version"`
}

// WatchRequest subscribes to node-scoped watch events with ResourceVersion > SinceRV.
type WatchRequest struct {
	Kinds   []model.ObjectKind `json:"kinds,omitempty"`
	SinceRV int64              `json:"since_rv"`
}

// WatchEventPayload wraps a single WatchEvent pushed from Hub to Client on StreamControl.
type WatchEventPayload struct {
	Event model.WatchEvent `json:"event"`
}

// RenewLeaseRequest renews the calling node's NodeLease.
type RenewLeaseRequest struct {
	NodeID           string `json:"node_id,omitempty"`
	HolderID         string `json:"holder_id,omitempty"`
	LeaseDurationSec int    `json:"lease_duration_sec,omitempty"`
}

// RenewLeaseResponse returns the updated NodeLease.
type RenewLeaseResponse struct {
	Lease model.NodeLease `json:"lease"`
}

// ReportStatusRequest updates Status and Phase on a resource under OCC.
type ReportStatusRequest struct {
	Kind       model.ObjectKind `json:"kind"`
	ID         string           `json:"id"`
	ExpectedRV int64            `json:"expected_rv"`
	Status     json.RawMessage  `json:"status"`
	Phase      string           `json:"phase,omitempty"`
}

// ReportStatusResponse returns the newly assigned ResourceVersion.
type ReportStatusResponse struct {
	ResourceVersion int64 `json:"resource_version"`
}

// RemoveFinalizerRequest removes a named finalizer from a resource under OCC.
type RemoveFinalizerRequest struct {
	Kind       model.ObjectKind `json:"kind"`
	ID         string           `json:"id"`
	ExpectedRV int64            `json:"expected_rv"`
	Finalizer  string           `json:"finalizer"`
}

// RemoveFinalizerResponse returns the newly assigned ResourceVersion.
type RemoveFinalizerResponse struct {
	ResourceVersion int64 `json:"resource_version"`
}

// DefaultNodeWatchKinds returns the default set of ObjectKinds relevant to a node agent.
func DefaultNodeWatchKinds() []model.ObjectKind {
	return []model.ObjectKind{
		model.KindNode,
		model.KindSandbox,
		model.KindNetwork,
		model.KindNetworkEndpoint,
		model.KindVolume,
		model.KindVolumeAttachment,
		model.KindVolumeSnapshot,
		model.KindPortForward,
		model.KindArtifact,
	}
}

// ValidateTunnelTarget enforces SSRF hardening for StreamTunnel requests.
// It rejects invalid/unspecified/loopback (127.0.0.0/8, ::1), link-local/IMDS
// (169.254.0.0/16, fe80::/10), multicast, and any IP not in allowedIPs (the
// allocated NetworkEndpoints for sandboxID on the target node).
func ValidateTunnelTarget(sandboxID, targetIP string, targetPort int, allowedIPs []string) error {
	if strings.TrimSpace(sandboxID) == "" {
		return fmt.Errorf("%w: empty sandbox_id", ErrTunnelSSRF)
	}
	if targetPort < 1 || targetPort > 65535 {
		return fmt.Errorf("%w: invalid target_port %d", ErrTunnelSSRF, targetPort)
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(targetIP))
	if err != nil {
		return fmt.Errorf("%w: invalid target_ip %q", ErrTunnelSSRF, targetIP)
	}
	// Reject IPv6 zone identifiers and canonicalize IPv4-mapped IPv6 addresses.
	if addr.Zone() != "" {
		return fmt.Errorf("%w: target_ip %q must not contain zone", ErrTunnelSSRF, targetIP)
	}
	addr = addr.Unmap()

	if addr.IsUnspecified() {
		return fmt.Errorf("%w: unspecified IP %s rejected", ErrTunnelSSRF, addr)
	}
	if addr.IsLoopback() {
		return fmt.Errorf("%w: loopback IP %s rejected", ErrTunnelSSRF, addr)
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return fmt.Errorf("%w: link-local/IMDS IP %s rejected", ErrTunnelSSRF, addr)
	}
	if addr.IsMulticast() {
		return fmt.Errorf("%w: multicast IP %s rejected", ErrTunnelSSRF, addr)
	}

	for _, raw := range allowedIPs {
		allowed, parseErr := netip.ParseAddr(strings.TrimSpace(raw))
		if parseErr != nil || allowed.Zone() != "" {
			continue
		}
		if allowed.Unmap() == addr {
			return nil
		}
	}
	return fmt.Errorf("%w: target_ip %s is not an allocated endpoint for sandbox %s", ErrTunnelSSRF, addr, sandboxID)
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
