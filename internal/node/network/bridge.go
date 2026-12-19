package network

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/vishvananda/netlink"
)

const (
	// IsolatedBridgeName is the default host bridge for isolated sandboxes.
	// Ports attached to this bridge have Linux bridge_slave isolated mode enabled.
	IsolatedBridgeName = "cmpbr-iso"

	// MaxLinuxIfNameLen is Linux IFNAMSIZ - 1 (15 characters).
	MaxLinuxIfNameLen = 15

	defaultGatewayMAC = "02:6d:66:00:10:00"
	defaultProcRoot   = "/proc"
)

// BridgeManager manages Linux bridges, TAP devices, and bridge slave isolation using Netlink.
type BridgeManager struct {
	procRoot string
}

// NewBridgeManager creates a BridgeManager using the system /proc filesystem.
func NewBridgeManager() *BridgeManager {
	return &BridgeManager{procRoot: defaultProcRoot}
}

func (bm *BridgeManager) effectiveProcRoot() string {
	if bm != nil && bm.procRoot != "" {
		return bm.procRoot
	}
	return defaultProcRoot
}

// shortHex returns the first n lowercase hex characters of SHA-256(id).
func shortHex(id string, n int) string {
	h := sha256.Sum256([]byte(id))
	full := hex.EncodeToString(h[:])
	if n >= len(full) {
		return full
	}
	if n <= 0 {
		return ""
	}
	return full[:n]
}

// BridgeName returns the canonical Linux bridge name for a given 24-bit VNI.
// Format: "cmpbr-<6-hex>" (12 chars, IFNAMSIZ safe).
func BridgeName(vni uint32) string {
	return fmt.Sprintf("cmpbr-%06x", vni&0xFFFFFF)
}

// TAPName returns the deterministic IFNAMSIZ-safe TAP device name for a sandbox ID.
// Format: "cmptap-<8-hex>" (15 chars max).
func TAPName(id string) string {
	return "cmptap-" + shortHex(id, 8)
}

// VethName returns the deterministic IFNAMSIZ-safe veth device name for a sandbox ID.
// Format: "cmpveth-<7-hex>" (15 chars max).
func VethName(id string) string {
	return "cmpveth-" + shortHex(id, 7)
}

func validateIfName(ifName string) error {
	if ifName == "" {
		return errors.New("interface name cannot be empty")
	}
	if len(ifName) > MaxLinuxIfNameLen {
		return fmt.Errorf("interface name %q exceeds IFNAMSIZ limit (%d)", ifName, MaxLinuxIfNameLen)
	}
	if strings.ContainsAny(ifName, "/\\\x00 \t\r\n") || ifName == "." || ifName == ".." {
		return fmt.Errorf("invalid interface name %q", ifName)
	}
	return nil
}

// disableIPv6 writes "1\n" to <procRoot>/sys/net/ipv6/conf/<ifName>/disable_ipv6.
// Missing sysctl files (e.g. kernels booted with ipv6.disable=1) are ignored.
func disableIPv6At(procRoot, ifName string) error {
	if err := validateIfName(ifName); err != nil {
		return err
	}
	sysctlPath := filepath.Join(procRoot, "sys", "net", "ipv6", "conf", ifName, "disable_ipv6")
	if err := os.WriteFile(sysctlPath, []byte("1\n"), 0o644); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to disable IPv6 on %s (%s): %w", ifName, sysctlPath, err)
	}
	return nil
}

func (bm *BridgeManager) disableIPv6(ifName string) error {
	return disableIPv6At(bm.effectiveProcRoot(), ifName)
}

// EnsureIsolatedBridge provisions or reuses the isolated-by-default bridge (cmpbr-iso),
// disables IPv6 on it, assigns gatewayCIDR, and brings it UP.
func (bm *BridgeManager) EnsureIsolatedBridge(gatewayCIDR string) error {
	_, err := bm.ensureBridgeWithCIDR(IsolatedBridgeName, gatewayCIDR)
	return err
}

// EnsureNetworkBridge provisions or reuses the named per-network bridge cmpbr-<vni>,
// disables IPv6 on it, assigns gatewayCIDR, and brings it UP.
func (bm *BridgeManager) EnsureNetworkBridge(vni uint32, gatewayCIDR string) (string, error) {
	brName := BridgeName(vni)
	if _, err := bm.ensureBridgeWithCIDR(brName, gatewayCIDR); err != nil {
		return "", err
	}
	return brName, nil
}

func (bm *BridgeManager) ensureBridgeWithCIDR(bridgeName, gatewayCIDR string) (*netlink.Bridge, error) {
	if err := validateIfName(bridgeName); err != nil {
		return nil, err
	}
	addr, err := netlink.ParseAddr(gatewayCIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid gateway CIDR %q: %w", gatewayCIDR, err)
	}
	if addr.IP.To4() == nil {
		return nil, fmt.Errorf("gateway CIDR %q must be IPv4", gatewayCIDR)
	}

	var br *netlink.Bridge
	var created bool

	link, err := netlink.LinkByName(bridgeName)
	if err == nil {
		existing, ok := link.(*netlink.Bridge)
		if !ok {
			return nil, fmt.Errorf("interface %s exists but is not a bridge", bridgeName)
		}
		br = existing
	} else {
		hwAddr, macErr := net.ParseMAC(defaultGatewayMAC)
		if macErr != nil {
			return nil, fmt.Errorf("invalid default gateway MAC: %w", macErr)
		}
		br = &netlink.Bridge{
			LinkAttrs: netlink.LinkAttrs{
				Name:         bridgeName,
				HardwareAddr: hwAddr,
			},
		}
		if err := netlink.LinkAdd(br); err != nil {
			return nil, fmt.Errorf("failed to create bridge %s: %w", bridgeName, err)
		}
		created = true
	}

	cleanup := func() {
		if created {
			_ = netlink.LinkDel(br)
		}
	}

	if err := bm.disableIPv6(bridgeName); err != nil {
		cleanup()
		return nil, err
	}

	if err := ensureBridgeAddr(br, addr); err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to assign gateway CIDR %s to bridge %s: %w", gatewayCIDR, bridgeName, err)
	}

	if err := netlink.LinkSetUp(br); err != nil {
		cleanup()
		return nil, fmt.Errorf("failed to bring bridge %s up: %w", bridgeName, err)
	}

	return br, nil
}

func ensureBridgeAddr(br *netlink.Bridge, desired *netlink.Addr) error {
	addrs, err := netlink.AddrList(br, netlink.FAMILY_V4)
	if err == nil {
		for _, existing := range addrs {
			if existing.IPNet != nil && desired.IPNet != nil &&
				existing.IPNet.IP.Equal(desired.IPNet.IP) &&
				existing.IPNet.Mask.String() == desired.IPNet.Mask.String() {
				return nil
			}
		}
	}
	return netlink.AddrReplace(br, desired)
}

// EnsureVPCBridge provisions or reuses a per-VPC Linux bridge.
func (bm *BridgeManager) EnsureVPCBridge(bridgeName string, gatewayIP string, prefixLen int, gatewayMAC string) (*netlink.Bridge, error) {
	if err := validateIfName(bridgeName); err != nil {
		return nil, err
	}
	link, err := netlink.LinkByName(bridgeName)
	if err == nil {
		if br, ok := link.(*netlink.Bridge); ok {
			_ = bm.disableIPv6(bridgeName)
			return br, nil
		}
		return nil, fmt.Errorf("interface %s exists but is not a bridge", bridgeName)
	}

	hwAddr, err := net.ParseMAC(gatewayMAC)
	if err != nil {
		hwAddr = net.HardwareAddr{0x02, 0x6d, 0x66, 0x00, 0x10, 0x00}
	}

	br := &netlink.Bridge{
		LinkAttrs: netlink.LinkAttrs{
			Name:         bridgeName,
			HardwareAddr: hwAddr,
		},
	}

	if err := netlink.LinkAdd(br); err != nil {
		return nil, fmt.Errorf("failed to create bridge %s: %w", bridgeName, err)
	}

	if err := bm.disableIPv6(bridgeName); err != nil {
		_ = netlink.LinkDel(br)
		return nil, err
	}

	ipNet := &net.IPNet{
		IP:   net.ParseIP(gatewayIP),
		Mask: net.CIDRMask(prefixLen, 32),
	}
	addr := &netlink.Addr{IPNet: ipNet}
	if err := netlink.AddrAdd(br, addr); err != nil {
		_ = netlink.LinkDel(br)
		return nil, fmt.Errorf("failed to assign gateway IP %s to bridge: %w", gatewayIP, err)
	}

	if err := netlink.LinkSetUp(br); err != nil {
		_ = netlink.LinkDel(br)
		return nil, fmt.Errorf("failed to bring bridge up: %w", err)
	}

	return br, nil
}

// AttachSlave attaches an existing interface (e.g. TAP or veth) to bridgeName and sets
// Linux bridge_slave isolated mode. Ports attached to cmpbr-iso should always use isolated=true.
func (bm *BridgeManager) AttachSlave(bridgeName, ifName string, isolated bool) error {
	if err := validateIfName(bridgeName); err != nil {
		return err
	}
	if err := validateIfName(ifName); err != nil {
		return err
	}

	brLink, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return fmt.Errorf("bridge %s not found: %w", bridgeName, err)
	}
	br, ok := brLink.(*netlink.Bridge)
	if !ok {
		return fmt.Errorf("interface %s is not a bridge", bridgeName)
	}

	slave, err := netlink.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("slave interface %s not found: %w", ifName, err)
	}

	if err := netlink.LinkSetMaster(slave, br); err != nil {
		return fmt.Errorf("failed to enslave %s to bridge %s: %w", ifName, bridgeName, err)
	}

	// Enforce isolated port mode for cmpbr-iso even if caller passed false.
	enforceIsolated := isolated || bridgeName == IsolatedBridgeName
	if err := netlink.LinkSetIsolated(slave, enforceIsolated); err != nil {
		return fmt.Errorf("failed to set bridge_slave isolated=%v on %s: %w", enforceIsolated, ifName, err)
	}

	return nil
}

// CreateTAP creates a TAP interface, sets its owner UID, and enslaves it to the VPC bridge.
// When attaching to cmpbr-iso, Linux bridge_slave isolated mode is automatically enabled.
func (bm *BridgeManager) CreateTAP(tapName string, ownerUID int, bridge *netlink.Bridge) (*netlink.Tuntap, error) {
	if err := validateIfName(tapName); err != nil {
		return nil, err
	}
	// If existing TAP, clean up first
	if link, err := netlink.LinkByName(tapName); err == nil {
		_ = netlink.LinkDel(link)
	}

	tap := &netlink.Tuntap{
		LinkAttrs: netlink.LinkAttrs{
			Name:   tapName,
			TxQLen: 1000,
		},
		Mode:  netlink.TUNTAP_MODE_TAP,
		Owner: uint32(ownerUID),
	}

	if err := netlink.LinkAdd(tap); err != nil {
		return nil, fmt.Errorf("failed to create TAP device %s: %w", tapName, err)
	}

	if bridge != nil {
		if err := netlink.LinkSetMaster(tap, bridge); err != nil {
			_ = netlink.LinkDel(tap)
			return nil, fmt.Errorf("failed to enslave TAP %s to bridge %s: %w", tapName, bridge.Name, err)
		}
		if bridge.Name == IsolatedBridgeName {
			if err := netlink.LinkSetIsolated(tap, true); err != nil {
				_ = netlink.LinkDel(tap)
				return nil, fmt.Errorf("failed to set bridge_slave isolated on TAP %s: %w", tapName, err)
			}
		}
	}

	if err := netlink.LinkSetUp(tap); err != nil {
		_ = netlink.LinkDel(tap)
		return nil, fmt.Errorf("failed to bring TAP %s up: %w", tapName, err)
	}

	return tap, nil
}

// DeleteTAP deletes the specified TAP interface.
func (bm *BridgeManager) DeleteTAP(tapName string) error {
	link, err := netlink.LinkByName(tapName)
	if err != nil {
		return nil // Already gone
	}
	return netlink.LinkDel(link)
}

// DeleteBridge deletes the specified bridge interface.
func (bm *BridgeManager) DeleteBridge(bridgeName string) error {
	link, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return nil
	}
	return netlink.LinkDel(link)
}
