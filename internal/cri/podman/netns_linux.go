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

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"

	"github.com/Rashid2G/compute/internal/cri"
)

var defaultIPv4Route = &net.IPNet{
	IP:   net.IPv4zero,
	Mask: net.CIDRMask(0, 32),
}

// NetNSAttacher attaches/detaches a CNI veth pair between a host bridge and a
// running container's network namespace so Podman sandboxes share the exact same
// nftables and WireGuard CNI policy as Firecracker and QEMU.
type NetNSAttacher interface {
	AttachToPID(ctx context.Context, sandboxID string, pid int, netCfg cri.NetworkAttachment) (hostVeth string, err error)
	Detach(ctx context.Context, hostVeth string) error
}

type linuxNetNSAttacher struct{}

// NewNetNSAttacher returns the Linux netlink/netns implementation.
func NewNetNSAttacher() NetNSAttacher {
	return &linuxNetNSAttacher{}
}

// formatIPWithMask combines a sandbox IP with the prefix length from networkCIDR,
// matching cni.formatIPWithMask (defaulting to /24 if networkCIDR is empty or invalid).
func formatIPWithMask(ipStr, networkCIDR string) string {
	ipStr = strings.TrimSpace(ipStr)
	if ipStr == "" {
		return ""
	}
	if strings.Contains(ipStr, "/") {
		return ipStr
	}
	if _, ipNet, err := net.ParseCIDR(strings.TrimSpace(networkCIDR)); err == nil {
		ones, _ := ipNet.Mask.Size()
		return fmt.Sprintf("%s/%d", ipStr, ones)
	}
	return ipStr + "/24"
}

func resolveContainerAddr(netCfg cri.NetworkAttachment) (string, error) {
	if ipStr := strings.TrimSpace(netCfg.IP); ipStr != "" {
		return formatIPWithMask(ipStr, netCfg.CIDR), nil
	}
	if cidrStr := strings.TrimSpace(netCfg.CIDR); cidrStr != "" {
		ip, ipNet, err := net.ParseCIDR(cidrStr)
		if err != nil {
			return "", fmt.Errorf("podman: invalid CIDR %q: %w", cidrStr, err)
		}
		ones, bits := ipNet.Mask.Size()
		// Avoid assigning a bare network address such as 10.100.0.0/24.
		if ip.Equal(ipNet.IP) && ones < bits-1 {
			return "", fmt.Errorf("%w: network CIDR %q has no sandbox IP", cri.ErrInvalidConfig, cidrStr)
		}
		return cidrStr, nil
	}
	return "", nil
}

func netnsHasConfiguredEth0(nsHandle *netlink.Handle, wantIP net.IP) bool {
	eth0, err := nsHandle.LinkByName("eth0")
	if err != nil || eth0.Attrs() == nil || eth0.Attrs().Flags&net.FlagUp == 0 {
		return false
	}
	if wantIP == nil {
		return true
	}
	addrs, err := nsHandle.AddrList(eth0, netlink.FAMILY_V4)
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if a.IP != nil && a.IP.Equal(wantIP) {
			return true
		}
	}
	return false
}

func (a *linuxNetNSAttacher) AttachToPID(ctx context.Context, sandboxID string, pid int, netCfg cri.NetworkAttachment) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if pid <= 0 {
		return "", fmt.Errorf("%w: invalid container pid %d", cri.ErrInvalidConfig, pid)
	}
	bridgeName := strings.TrimSpace(netCfg.BridgeName)
	if bridgeName == "" {
		return "", nil
	}

	addrStr, err := resolveContainerAddr(netCfg)
	if err != nil {
		return "", err
	}
	var wantAddr *netlink.Addr
	if addrStr != "" {
		ip, ipNet, pErr := net.ParseCIDR(addrStr)
		if pErr != nil {
			return "", fmt.Errorf("podman: invalid sandbox address %q: %w", addrStr, pErr)
		}
		ipNet.IP = ip
		wantAddr = &netlink.Addr{IPNet: ipNet}
	}

	bridgeLink, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return "", fmt.Errorf("podman: lookup bridge %q: %w", bridgeName, err)
	}

	hostVeth := strings.TrimSpace(netCfg.VethName)
	if hostVeth == "" {
		hostVeth = HostVethName(sandboxID)
	}
	peerTemp := "p" + hostVeth
	if len(peerTemp) > 15 {
		peerTemp = peerTemp[:15]
	}

	targetNS, err := netns.GetFromPid(pid)
	if err != nil {
		return "", fmt.Errorf("podman: open container netns for pid %d: %w", pid, err)
	}
	defer targetNS.Close()

	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	nsHandle, err := netlink.NewHandleAt(targetNS)
	if err != nil {
		return "", fmt.Errorf("podman: open netlink handle in pid %d netns: %w", pid, err)
	}
	defer nsHandle.Delete()

	// Idempotency fast-path: if hostVeth already exists, is attached to bridge and UP,
	// and the container netns already has eth0 UP with the expected IP, leave it intact.
	if existing, lookupErr := netlink.LinkByName(hostVeth); lookupErr == nil {
		var wantIP net.IP
		if wantAddr != nil && wantAddr.IPNet != nil {
			wantIP = wantAddr.IPNet.IP
		}
		if existing.Attrs() != nil &&
			existing.Attrs().MasterIndex == bridgeLink.Attrs().Index &&
			existing.Attrs().Flags&net.FlagUp != 0 &&
			netnsHasConfiguredEth0(nsHandle, wantIP) {
			return hostVeth, nil
		}
	}

	// Best-effort cleanup of stale veth.
	_ = a.Detach(ctx, hostVeth)
	if stale, err := netlink.LinkByName(peerTemp); err == nil {
		_ = netlink.LinkDel(stale)
	}

	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: hostVeth},
		PeerName:  peerTemp,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return "", fmt.Errorf("podman: create veth pair %s <-> %s: %w", hostVeth, peerTemp, err)
	}

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = a.Detach(context.WithoutCancel(ctx), hostVeth)
		}
	}()

	hostLink, err := netlink.LinkByName(hostVeth)
	if err != nil {
		return "", fmt.Errorf("podman: lookup host veth %q: %w", hostVeth, err)
	}
	if netCfg.MTU > 0 {
		if err := netlink.LinkSetMTU(hostLink, netCfg.MTU); err != nil {
			return "", fmt.Errorf("podman: set MTU on %q: %w", hostVeth, err)
		}
	}
	if err := netlink.LinkSetMaster(hostLink, bridgeLink); err != nil {
		return "", fmt.Errorf("podman: attach %q to bridge %q: %w", hostVeth, bridgeName, err)
	}
	if err := netlink.LinkSetUp(hostLink); err != nil {
		return "", fmt.Errorf("podman: bring %q up: %w", hostVeth, err)
	}

	peerLink, err := netlink.LinkByName(peerTemp)
	if err != nil {
		return "", fmt.Errorf("podman: lookup peer %q: %w", peerTemp, err)
	}
	if err := netlink.LinkSetNsFd(peerLink, int(targetNS)); err != nil {
		return "", fmt.Errorf("podman: move peer %q to pid %d netns: %w", peerTemp, pid, err)
	}

	if lo, loErr := nsHandle.LinkByName("lo"); loErr == nil {
		_ = nsHandle.LinkSetUp(lo)
	}

	// Clean any stale eth0 inside container netns before renaming peerTemp.
	if oldEth0, oldErr := nsHandle.LinkByName("eth0"); oldErr == nil {
		_ = nsHandle.LinkDel(oldEth0)
	}

	guestLink, err := nsHandle.LinkByName(peerTemp)
	if err != nil {
		return "", fmt.Errorf("podman: lookup peer %q in container netns: %w", peerTemp, err)
	}
	if err := nsHandle.LinkSetName(guestLink, "eth0"); err != nil {
		return "", fmt.Errorf("podman: rename %q to eth0: %w", peerTemp, err)
	}
	guestLink, err = nsHandle.LinkByName("eth0")
	if err != nil {
		return "", err
	}

	if macStr := strings.TrimSpace(netCfg.MAC); macStr != "" {
		if mac, mErr := net.ParseMAC(macStr); mErr == nil {
			_ = nsHandle.LinkSetHardwareAddr(guestLink, mac)
		}
	}
	if netCfg.MTU > 0 {
		_ = nsHandle.LinkSetMTU(guestLink, netCfg.MTU)
	}
	if wantAddr != nil {
		if err := nsHandle.AddrReplace(guestLink, wantAddr); err != nil {
			return "", fmt.Errorf("podman: assign IP %s in container netns: %w", addrStr, err)
		}
	}
	if err := nsHandle.LinkSetUp(guestLink); err != nil {
		return "", fmt.Errorf("podman: bring eth0 up in container netns: %w", err)
	}
	if gwStr := strings.TrimSpace(netCfg.Gateway); gwStr != "" {
		if gw := net.ParseIP(gwStr); gw != nil {
			if err := nsHandle.RouteReplace(&netlink.Route{
				LinkIndex: guestLink.Attrs().Index,
				Dst:       defaultIPv4Route,
				Gw:        gw,
			}); err != nil {
				return "", fmt.Errorf("podman: add default route via %s: %w", gwStr, err)
			}
		}
	}

	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+hostVeth+"/disable_ipv6", []byte("1\n"), 0o644)
	cleanupOnErr = false
	return hostVeth, nil
}

func (a *linuxNetNSAttacher) Detach(_ context.Context, hostVeth string) error {
	name := strings.TrimSpace(hostVeth)
	if name == "" {
		return nil
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return err
	}
	return netlink.LinkDel(link)
}
