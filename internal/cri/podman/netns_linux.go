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

	targetNS, err := netns.GetFromPid(pid)
	if err != nil {
		return "", fmt.Errorf("podman: open container netns for pid %d: %w", pid, err)
	}
	defer targetNS.Close()

	peerLink, err := netlink.LinkByName(peerTemp)
	if err != nil {
		return "", fmt.Errorf("podman: lookup peer %q: %w", peerTemp, err)
	}
	if err := netlink.LinkSetNsFd(peerLink, int(targetNS)); err != nil {
		return "", fmt.Errorf("podman: move peer %q to pid %d netns: %w", peerTemp, pid, err)
	}

	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()

	nsHandle, err := netlink.NewHandleAt(targetNS)
	if err != nil {
		return "", fmt.Errorf("podman: open netlink handle in pid %d netns: %w", pid, err)
	}
	defer nsHandle.Delete()

	if lo, loErr := nsHandle.LinkByName("lo"); loErr == nil {
		_ = nsHandle.LinkSetUp(lo)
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
	addrStr := strings.TrimSpace(netCfg.CIDR)
	if addrStr == "" && strings.TrimSpace(netCfg.IP) != "" {
		addrStr = strings.TrimSpace(netCfg.IP) + "/24"
	}
	if addrStr != "" {
		if ip, ipNet, pErr := net.ParseCIDR(addrStr); pErr == nil {
			ipNet.IP = ip
			if err := nsHandle.AddrAdd(guestLink, &netlink.Addr{IPNet: ipNet}); err != nil {
				return "", fmt.Errorf("podman: assign IP %s in container netns: %w", addrStr, err)
			}
		}
	}
	if err := nsHandle.LinkSetUp(guestLink); err != nil {
		return "", fmt.Errorf("podman: bring eth0 up in container netns: %w", err)
	}
	if gwStr := strings.TrimSpace(netCfg.Gateway); gwStr != "" {
		if gw := net.ParseIP(gwStr); gw != nil {
			if err := nsHandle.RouteAdd(&netlink.Route{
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
