package cni

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// BridgePrefix is the canonical prefix for Compute Linux bridges.
	BridgePrefix = "cmpbr-"
	// TAPPrefix is the canonical prefix for Firecracker and QEMU TAP devices.
	TAPPrefix = "cmptap-"
	// VethPrefix is the canonical prefix for Podman host-side veth devices.
	VethPrefix = "cmpveth-"
	// MaxIfNameLen is the maximum Linux interface name length (IFNAMSIZ - 1).
	MaxIfNameLen = 15
	// DefaultBridgeMTU is the default MTU for Compute bridges and sandbox NICs.
	DefaultBridgeMTU = 1500
)

// ErrUnsupportedPlatform is returned when Linux-specific netlink or nftables
// operations are invoked on a non-Linux host.
var ErrUnsupportedPlatform = errors.New("cni: operation requires linux")

// NetlinkClient abstracts pure netlink/netns host interface operations so
// Manager can be tested without kernel privileges.
type NetlinkClient interface {
	EnsureBridge(vni uint32, gatewayCIDR string, mtu int) (string, error)
	DeleteBridge(vni uint32) error
	EnsureTAP(sandboxID, bridgeName string, mtu int) (string, error)
	EnsureVethPair(sandboxID, bridgeName string, netnsPID int, ipCIDR, gateway, mac string, mtu int) (hostVeth string, err error)
	DeleteInterface(name string) error
	ListComputeInterfaces() ([]string, error)
}

// ShortID returns a deterministic lowercase hexadecimal identifier of exactly
// length characters derived from the SHA-256 digest of id.
func ShortID(id string, length int) string {
	if length <= 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(id)))
	encoded := hex.EncodeToString(sum[:])
	if length >= len(encoded) {
		return encoded
	}
	return encoded[:length]
}

// BridgeName returns the deterministic Linux bridge name for a VNI.
// The returned name is guaranteed to be <= MaxIfNameLen (15) characters.
func BridgeName(vni uint32) string {
	if vni <= 999_999_999 {
		return fmt.Sprintf("%s%d", BridgePrefix, vni)
	}
	return fmt.Sprintf("%s%x", BridgePrefix, vni)
}

// TAPName returns the deterministic Linux TAP interface name for a sandbox.
// Format: cmptap-<8-hex> (15 chars, <= IFNAMSIZ-1).
func TAPName(sandboxID string) string {
	return TAPPrefix + ShortID(sandboxID, MaxIfNameLen-len(TAPPrefix))
}

// VethName returns the deterministic host-side Linux veth interface name for a sandbox.
// Format: cmpveth-<7-hex> (15 chars, <= IFNAMSIZ-1).
func VethName(sandboxID string) string {
	return VethPrefix + ShortID(sandboxID, MaxIfNameLen-len(VethPrefix))
}

// IsComputeInterface reports whether name is a Compute-managed bridge, TAP, or veth.
func IsComputeInterface(name string) bool {
	return strings.HasPrefix(name, BridgePrefix) ||
		strings.HasPrefix(name, TAPPrefix) ||
		strings.HasPrefix(name, VethPrefix)
}

// NewNetlinkClient returns the default platform NetlinkClient.
func NewNetlinkClient() NetlinkClient {
	return defaultNetlinkClient{}
}

// EnsureBridge creates or updates the Linux bridge cmpbr-<vni> with gatewayCIDR,
// UP state, and STP disabled.
func EnsureBridge(vni uint32, gatewayCIDR string, mtu int) (string, error) {
	return defaultNetlinkClient{}.EnsureBridge(vni, gatewayCIDR, mtu)
}

// DeleteBridge deletes cmpbr-<vni> if present.
func DeleteBridge(vni uint32) error {
	return defaultNetlinkClient{}.DeleteBridge(vni)
}

// EnsureTAP creates or updates cmptap-<shortID> attached to bridgeName.
func EnsureTAP(sandboxID, bridgeName string, mtu int) (string, error) {
	return defaultNetlinkClient{}.EnsureTAP(sandboxID, bridgeName, mtu)
}

// EnsureVethPair creates cmpveth-<shortID> attached to bridgeName on the host
// and moves its peer as eth0 into netnsPID with ipCIDR, MAC, and default route.
func EnsureVethPair(sandboxID, bridgeName string, netnsPID int, ipCIDR, gateway, mac string, mtu int) (string, error) {
	return defaultNetlinkClient{}.EnsureVethPair(sandboxID, bridgeName, netnsPID, ipCIDR, gateway, mac, mtu)
}

// DeleteInterface removes a host network interface by name (idempotent if absent).
func DeleteInterface(name string) error {
	return defaultNetlinkClient{}.DeleteInterface(name)
}

// ListComputeInterfaces returns all host interfaces matching cmpbr-*, cmptap-*, or cmpveth-*.
func ListComputeInterfaces() ([]string, error) {
	return defaultNetlinkClient{}.ListComputeInterfaces()
}
