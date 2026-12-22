//go:build linux

package podman

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	goruntime "runtime"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"github.com/Rashid2G/compute/internal/runtime"
)

var defaultIPv4Route = &net.IPNet{
	IP:   net.IPv4zero,
	Mask: net.CIDRMask(0, 32),
}

type linuxNetNSManager struct{}

// NewNetNSManager returns the Linux netlink/netns implementation of NetNSManager.
func NewNetNSManager() NetNSManager {
	return &linuxNetNSManager{}
}

// CreateAndAttach creates a named network namespace at /var/run/netns/cmp-<shortID>,
// attaches a veth pair (cmpveth-<shortID> on host bridge <-> eth0 inside netns),
// configures MAC/MTU/IPv4 CIDR/default route inside the netns, and brings both ends UP.
// Any partial state is cleaned up on error.
func (m *linuxNetNSManager) CreateAndAttach(ctx context.Context, sandboxID string, netCfg runtime.NetAttachment) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err := validateSandboxID(sandboxID); err != nil {
		return "", "", err
	}
	parsed, err := parseNetConfig(netCfg)
	if err != nil {
		return "", "", err
	}

	bridgeLink, err := netlink.LinkByName(parsed.bridgeName)
	if err != nil {
		return "", "", fmt.Errorf("lookup bridge %q: %w", parsed.bridgeName, err)
	}
	if _, ok := bridgeLink.(*netlink.Bridge); !ok {
		return "", "", fmt.Errorf("%w: interface %q is not a Linux bridge", runtime.ErrInvalidSpec, parsed.bridgeName)
	}

	nsName := NetNSName(sandboxID)
	nsPath := NetNSPath(sandboxID)
	hostVeth := HostVethName(sandboxID)
	peerTemp := PeerTempName(sandboxID)

	if err := os.MkdirAll(NetNSBaseDir, 0o755); err != nil {
		return "", "", fmt.Errorf("ensure netns dir %s: %w", NetNSBaseDir, err)
	}

	// Best-effort cleanup of any stale state for idempotent retries.
	_ = m.Cleanup(ctx, sandboxID, hostVeth)
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = m.Cleanup(context.WithoutCancel(ctx), sandboxID, hostVeth)
		}
	}()

	// Lock the current OS thread while manipulating network namespaces so we
	// always restore the caller's original namespace before returning.
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	origNS, err := netns.Get()
	if err != nil {
		return "", "", fmt.Errorf("get current netns: %w", err)
	}
	defer func() {
		_ = netns.Set(origNS)
		_ = origNS.Close()
	}()

	newNS, err := netns.NewNamed(nsName)
	if err != nil {
		return "", "", fmt.Errorf("create named netns %q: %w", nsName, err)
	}
	defer func() {
		_ = newNS.Close()
	}()

	// Restore host netns before creating the veth pair and attaching to the host bridge.
	if err := netns.Set(origNS); err != nil {
		return "", "", fmt.Errorf("restore host netns: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return "", "", err
	}

	// Remove any leftover temp peer name in host netns before creating the pair.
	if stalePeer, pErr := netlink.LinkByName(peerTemp); pErr == nil {
		_ = netlink.LinkDel(stalePeer)
	}

	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{
			Name: hostVeth,
		},
		PeerName: peerTemp,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return "", "", fmt.Errorf("create veth pair (%s <-> %s): %w", hostVeth, peerTemp, err)
	}

	hostLink, err := netlink.LinkByName(hostVeth)
	if err != nil {
		return "", "", fmt.Errorf("lookup host veth %q: %w", hostVeth, err)
	}
	if parsed.mtu > 0 {
		if err := netlink.LinkSetMTU(hostLink, parsed.mtu); err != nil {
			return "", "", fmt.Errorf("set MTU %d on %q: %w", parsed.mtu, hostVeth, err)
		}
	}
	if err := netlink.LinkSetMaster(hostLink, bridgeLink); err != nil {
		return "", "", fmt.Errorf("enslave %q to bridge %q: %w", hostVeth, parsed.bridgeName, err)
	}
	if parsed.bridgeName == "cmpbr-iso" {
		if err := netlink.LinkSetIsolated(hostLink, true); err != nil {
			return "", "", fmt.Errorf("enable bridge port isolation on %q: %w", hostVeth, err)
		}
	}
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+hostVeth+"/disable_ipv6", []byte("1\n"), 0o644)
	if err := netlink.LinkSetUp(hostLink); err != nil {
		return "", "", fmt.Errorf("bring host veth %q up: %w", hostVeth, err)
	}

	peerLink, err := netlink.LinkByName(peerTemp)
	if err != nil {
		return "", "", fmt.Errorf("lookup peer veth %q: %w", peerTemp, err)
	}
	if err := netlink.LinkSetNsFd(peerLink, int(newNS)); err != nil {
		return "", "", fmt.Errorf("move peer %q into netns %q: %w", peerTemp, nsName, err)
	}

	nsHandle, err := netlink.NewHandleAt(newNS)
	if err != nil {
		return "", "", fmt.Errorf("open netlink handle in netns %q: %w", nsName, err)
	}
	defer nsHandle.Delete()

	// Bring loopback UP inside the container netns.
	if loLink, loErr := nsHandle.LinkByName("lo"); loErr == nil {
		if err := nsHandle.LinkSetUp(loLink); err != nil {
			return "", "", fmt.Errorf("bring loopback up in netns %q: %w", nsName, err)
		}
	}

	guestLink, err := nsHandle.LinkByName(peerTemp)
	if err != nil {
		return "", "", fmt.Errorf("lookup peer %q inside netns %q: %w", peerTemp, nsName, err)
	}
	if err := nsHandle.LinkSetName(guestLink, GuestIfaceName); err != nil {
		return "", "", fmt.Errorf("rename %q to %q in netns %q: %w", peerTemp, GuestIfaceName, nsName, err)
	}

	// Re-fetch after rename to ensure attributes reflect the final interface name.
	guestLink, err = nsHandle.LinkByName(GuestIfaceName)
	if err != nil {
		return "", "", fmt.Errorf("lookup %q inside netns %q: %w", GuestIfaceName, nsName, err)
	}
	if parsed.mac != nil {
		if err := nsHandle.LinkSetHardwareAddr(guestLink, parsed.mac); err != nil {
			return "", "", fmt.Errorf("set MAC %s on %q in netns %q: %w", parsed.mac, GuestIfaceName, nsName, err)
		}
	}
	if parsed.mtu > 0 {
		if err := nsHandle.LinkSetMTU(guestLink, parsed.mtu); err != nil {
			return "", "", fmt.Errorf("set MTU %d on %q in netns %q: %w", parsed.mtu, GuestIfaceName, nsName, err)
		}
	}
	if parsed.ipNet != nil {
		if err := nsHandle.AddrAdd(guestLink, &netlink.Addr{IPNet: parsed.ipNet}); err != nil {
			return "", "", fmt.Errorf("assign IP %s to %q in netns %q: %w", parsed.ipNet, GuestIfaceName, nsName, err)
		}
	}
	if err := nsHandle.LinkSetUp(guestLink); err != nil {
		return "", "", fmt.Errorf("bring %q up in netns %q: %w", GuestIfaceName, nsName, err)
	}
	if parsed.gateway != nil {
		route := &netlink.Route{
			LinkIndex: guestLink.Attrs().Index,
			Dst:       defaultIPv4Route,
			Gw:        parsed.gateway,
		}
		if err := nsHandle.RouteAdd(route); err != nil {
			return "", "", fmt.Errorf("add default route via %s in netns %q: %w", parsed.gateway, nsName, err)
		}
	}

	cleanupOnErr = false
	return nsPath, hostVeth, nil
}

// Cleanup unmounts and removes /var/run/netns/cmp-<shortID> and deletes the host-side veth.
// It is idempotent and ignores already-absent resources.
func (m *linuxNetNSManager) Cleanup(_ context.Context, sandboxID string, hostVeth string) error {
	var errs []error

	vethName := strings.TrimSpace(hostVeth)
	if vethName == "" && strings.TrimSpace(sandboxID) != "" {
		vethName = HostVethName(sandboxID)
	}
	if vethName != "" {
		if link, err := netlink.LinkByName(vethName); err == nil {
			if delErr := netlink.LinkDel(link); delErr != nil && !isLinkNotFound(delErr) {
				errs = append(errs, fmt.Errorf("delete veth %q: %w", vethName, delErr))
			}
		} else if !isLinkNotFound(err) {
			errs = append(errs, fmt.Errorf("lookup veth %q: %w", vethName, err))
		}
	}

	if strings.TrimSpace(sandboxID) != "" {
		nsPath := NetNSPath(sandboxID)
		if err := syscall.Unmount(nsPath, syscall.MNT_DETACH); err != nil &&
			!errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOENT) {
			errs = append(errs, fmt.Errorf("unmount netns %q: %w", nsPath, err))
		}
		if err := os.Remove(nsPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove netns file %q: %w", nsPath, err))
		}
	}

	return errors.Join(errs...)
}

func isLinkNotFound(err error) bool {
	var notFound netlink.LinkNotFoundError
	return errors.As(err, &notFound)
}
