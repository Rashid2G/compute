// Package podman implements the runtime.Driver interface backed by rootful
// Podman containers with pre-created named network namespaces.
package podman

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"

	"github.com/Rashid2G/compute/internal/runtime"
)

const (
	// NetNSBaseDir is the directory where named network namespaces are bind-mounted.
	NetNSBaseDir = "/var/run/netns"
	// NetNSPrefix is the name prefix for Compute-managed network namespaces.
	NetNSPrefix = "cmp-"
	// VethPrefix is the host-side veth interface prefix (8 chars + 7 hex = 15 chars <= IFNAMSIZ-1).
	VethPrefix = "cmpveth-"
	// PeerTempPrefix is the temporary guest-side veth prefix before moving into the netns and renaming to eth0.
	PeerTempPrefix = "cmpeth-"
	// GuestIfaceName is the interface name configured inside the container netns.
	GuestIfaceName = "eth0"
)

// NetNSManager provisions and tears down pre-created named network namespaces
// and bridge-attached veth pairs for rootful Podman sandboxes.
type NetNSManager interface {
	CreateAndAttach(ctx context.Context, sandboxID string, netCfg runtime.NetAttachment) (netnsPath string, hostVeth string, err error)
	Cleanup(ctx context.Context, sandboxID string, hostVeth string) error
}

// ShortID returns a deterministic 7-character lowercase hex identifier derived from sandboxID.
// Keeping this at 7 characters guarantees host veth names ("cmpveth-" + shortID) fit within
// Linux's 15-character IFNAMSIZ limit.
func ShortID(sandboxID string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(sandboxID)))
	return hex.EncodeToString(h[:])[:7]
}

// NetNSName returns the named network namespace name for sandboxID (e.g. "cmp-a1b2c3d").
func NetNSName(sandboxID string) string {
	return NetNSPrefix + ShortID(sandboxID)
}

// NetNSPath returns the full bind-mount path for sandboxID's network namespace.
func NetNSPath(sandboxID string) string {
	return filepath.Join(NetNSBaseDir, NetNSName(sandboxID))
}

// HostVethName returns the deterministic host-side veth interface name for sandboxID.
func HostVethName(sandboxID string) string {
	return VethPrefix + ShortID(sandboxID)
}

// PeerTempName returns the temporary peer veth name used before moving it into the sandbox netns.
func PeerTempName(sandboxID string) string {
	return PeerTempPrefix + ShortID(sandboxID)
}

type parsedNetConfig struct {
	bridgeName string
	ipNet      *net.IPNet
	gateway    net.IP
	mac        net.HardwareAddr
	mtu        int
}

func parseNetConfig(cfg runtime.NetAttachment) (parsedNetConfig, error) {
	p := parsedNetConfig{
		bridgeName: strings.TrimSpace(cfg.BridgeName),
		mtu:        cfg.MTU,
	}
	if p.bridgeName == "" {
		return p, fmt.Errorf("%w: bridge_name is required for netns attachment", runtime.ErrInvalidSpec)
	}
	if p.mtu < 0 {
		return p, fmt.Errorf("%w: mtu must be >= 0, got %d", runtime.ErrInvalidSpec, p.mtu)
	}

	if macStr := strings.TrimSpace(cfg.MAC); macStr != "" {
		mac, err := net.ParseMAC(macStr)
		if err != nil {
			return p, fmt.Errorf("%w: invalid MAC %q: %v", runtime.ErrInvalidSpec, macStr, err)
		}
		p.mac = mac
	}

	if cidrStr := strings.TrimSpace(cfg.CIDR); cidrStr != "" {
		ip, ipNet, err := net.ParseCIDR(cidrStr)
		if err != nil {
			return p, fmt.Errorf("%w: invalid CIDR %q: %v", runtime.ErrInvalidSpec, cidrStr, err)
		}
		ip4 := ip.To4()
		if ip4 == nil {
			return p, fmt.Errorf("%w: CIDR %q must be IPv4", runtime.ErrInvalidSpec, cidrStr)
		}
		p.ipNet = &net.IPNet{IP: ip4, Mask: ipNet.Mask}
	} else if ipStr := strings.TrimSpace(cfg.IP); ipStr != "" {
		ip := net.ParseIP(ipStr).To4()
		if ip == nil {
			return p, fmt.Errorf("%w: invalid IPv4 address %q", runtime.ErrInvalidSpec, ipStr)
		}
		p.ipNet = &net.IPNet{IP: ip, Mask: net.CIDRMask(24, 32)}
	}

	if gwStr := strings.TrimSpace(cfg.Gateway); gwStr != "" {
		gw := net.ParseIP(gwStr).To4()
		if gw == nil {
			return p, fmt.Errorf("%w: invalid IPv4 gateway %q", runtime.ErrInvalidSpec, gwStr)
		}
		p.gateway = gw
	}

	return p, nil
}

// errNetNSUnsupported is returned on non-Linux hosts where Linux netns/veth APIs are unavailable.
var errNetNSUnsupported = errors.New("linux network namespaces are not supported on this platform")
