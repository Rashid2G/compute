//go:build linux

package cni

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

type defaultNetlinkClient struct{}

func (defaultNetlinkClient) EnsureBridge(vni uint32, gatewayCIDR string, mtu int) (string, error) {
	brName := BridgeName(vni)
	if mtu <= 0 {
		mtu = DefaultBridgeMTU
	}

	var gwAddr *netlink.Addr
	if strings.TrimSpace(gatewayCIDR) != "" {
		parsed, err := netlink.ParseAddr(strings.TrimSpace(gatewayCIDR))
		if err != nil {
			return "", fmt.Errorf("cni: invalid bridge gateway CIDR %q: %w", gatewayCIDR, err)
		}
		gwAddr = parsed
	}

	link, err := netlink.LinkByName(brName)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return "", fmt.Errorf("cni: lookup bridge %s: %w", brName, err)
		}
		br := &netlink.Bridge{
			LinkAttrs: netlink.LinkAttrs{
				Name: brName,
				MTU:  mtu,
			},
		}
		if addErr := netlink.LinkAdd(br); addErr != nil {
			return "", fmt.Errorf("cni: create bridge %s: %w", brName, addErr)
		}
		link, err = netlink.LinkByName(brName)
		if err != nil {
			return "", fmt.Errorf("cni: lookup created bridge %s: %w", brName, err)
		}
	}

	if err := netlink.LinkSetMTU(link, mtu); err != nil {
		return "", fmt.Errorf("cni: set MTU %d on bridge %s: %w", mtu, brName, err)
	}

	// Disable STP via sysfs (pure file write, zero shell-out).
	stpPath := filepath.Join("/sys/class/net", brName, "bridge", "stp_state")
	if _, statErr := os.Stat(stpPath); statErr == nil {
		if writeErr := os.WriteFile(stpPath, []byte("0\n"), 0o644); writeErr != nil {
			return "", fmt.Errorf("cni: disable STP on bridge %s: %w", brName, writeErr)
		}
	}

	if gwAddr != nil {
		if err := netlink.AddrReplace(link, gwAddr); err != nil {
			return "", fmt.Errorf("cni: assign gateway %s to bridge %s: %w", gatewayCIDR, brName, err)
		}
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return "", fmt.Errorf("cni: bring bridge %s up: %w", brName, err)
	}

	// Disable IPv6 on compute bridges to prevent link-local/SLAAC leaks.
	disableIPv6Path := filepath.Join("/proc/sys/net/ipv6/conf", brName, "disable_ipv6")
	if _, statErr := os.Stat(disableIPv6Path); statErr == nil {
		_ = os.WriteFile(disableIPv6Path, []byte("1\n"), 0o644)
	}

	// Enable proxy_arp on the bridge so sandboxes in a shared subnet can reach
	// remote peers across the WireGuard overlay via host /32 routes.
	proxyARPPath := filepath.Join("/proc/sys/net/ipv4/conf", brName, "proxy_arp")
	if _, statErr := os.Stat(proxyARPPath); statErr == nil {
		_ = os.WriteFile(proxyARPPath, []byte("1\n"), 0o644)
	}

	return brName, nil
}

func (c defaultNetlinkClient) DeleteBridge(vni uint32) error {
	return c.DeleteInterface(BridgeName(vni))
}

func (defaultNetlinkClient) EnsureTAP(sandboxID, bridgeName string, mtu int) (string, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return "", errors.New("cni: sandboxID is required for TAP")
	}
	if strings.TrimSpace(bridgeName) == "" {
		return "", errors.New("cni: bridgeName is required for TAP")
	}

	bridge, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return "", fmt.Errorf("cni: lookup bridge %s for TAP: %w", bridgeName, err)
	}

	tapName := TAPName(sandboxID)
	created := false
	link, err := netlink.LinkByName(tapName)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return "", fmt.Errorf("cni: lookup TAP %s: %w", tapName, err)
		}
		tap := &netlink.Tuntap{
			LinkAttrs: netlink.LinkAttrs{
				Name: tapName,
			},
			Mode:  netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_DEFAULTS | netlink.TUNTAP_NO_PI,
		}
		if addErr := netlink.LinkAdd(tap); addErr != nil {
			return "", fmt.Errorf("cni: create TAP %s: %w", tapName, addErr)
		}
		created = true
		link, err = netlink.LinkByName(tapName)
		if err != nil {
			return "", fmt.Errorf("cni: lookup created TAP %s: %w", tapName, err)
		}
	}
	cleanup := created
	defer func() {
		if cleanup && link != nil {
			_ = netlink.LinkDel(link)
		}
	}()

	if mtu > 0 {
		if err := netlink.LinkSetMTU(link, mtu); err != nil {
			return "", fmt.Errorf("cni: set MTU %d on TAP %s: %w", mtu, tapName, err)
		}
	}
	if err := netlink.LinkSetMaster(link, bridge); err != nil {
		return "", fmt.Errorf("cni: attach TAP %s to bridge %s: %w", tapName, bridgeName, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return "", fmt.Errorf("cni: bring TAP %s up: %w", tapName, err)
	}

	cleanup = false
	return tapName, nil
}

func (c defaultNetlinkClient) EnsureVethPair(sandboxID, bridgeName string, netnsPID int, ipCIDR, gateway, mac string, mtu int) (string, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return "", errors.New("cni: sandboxID is required for veth pair")
	}
	if strings.TrimSpace(bridgeName) == "" {
		return "", errors.New("cni: bridgeName is required for veth pair")
	}
	if netnsPID <= 0 {
		return "", fmt.Errorf("cni: invalid netnsPID %d", netnsPID)
	}

	addr, err := netlink.ParseAddr(strings.TrimSpace(ipCIDR))
	if err != nil {
		return "", fmt.Errorf("cni: invalid veth IP CIDR %q: %w", ipCIDR, err)
	}

	var gwIP net.IP
	if strings.TrimSpace(gateway) != "" {
		gwIP = net.ParseIP(strings.TrimSpace(gateway))
		if gwIP == nil {
			return "", fmt.Errorf("cni: invalid veth gateway %q", gateway)
		}
	}

	var hwAddr net.HardwareAddr
	if strings.TrimSpace(mac) != "" {
		parsedMAC, macErr := net.ParseMAC(strings.TrimSpace(mac))
		if macErr != nil {
			return "", fmt.Errorf("cni: invalid veth MAC %q: %w", mac, macErr)
		}
		hwAddr = parsedMAC
	}

	bridge, err := netlink.LinkByName(bridgeName)
	if err != nil {
		return "", fmt.Errorf("cni: lookup bridge %s for veth: %w", bridgeName, err)
	}

	hostVeth := VethName(sandboxID)
	tmpPeer := "cpeer-" + ShortID(sandboxID, 8)
	if mtu <= 0 {
		mtu = DefaultBridgeMTU
	}

	targetNS, err := netns.GetFromPid(netnsPID)
	if err != nil {
		return "", fmt.Errorf("cni: open netns for pid %d: %w", netnsPID, err)
	}
	defer targetNS.Close()

	// Idempotency fast-path: if hostVeth already exists, is attached to bridge and UP,
	// and the container netns already has eth0 UP with the expected IP, leave it intact.
	if existing, lookupErr := netlink.LinkByName(hostVeth); lookupErr == nil {
		if existing.Attrs() != nil &&
			existing.Attrs().MasterIndex == bridge.Attrs().Index &&
			existing.Attrs().Flags&net.FlagUp != 0 &&
			containerHasConfiguredEth0(targetNS, addr) {
			return hostVeth, nil
		}
	}

	// Remove any stale host-side veth with the same name so recreation is clean.
	_ = c.DeleteInterface(hostVeth)

	veth := &netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{
			Name: hostVeth,
			MTU:  mtu,
		},
		PeerName: tmpPeer,
	}
	if err := netlink.LinkAdd(veth); err != nil {
		return "", fmt.Errorf("cni: create veth pair %s/%s: %w", hostVeth, tmpPeer, err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = c.DeleteInterface(hostVeth)
		}
	}()

	hostLink, err := netlink.LinkByName(hostVeth)
	if err != nil {
		return "", fmt.Errorf("cni: lookup host veth %s: %w", hostVeth, err)
	}
	if err := netlink.LinkSetMaster(hostLink, bridge); err != nil {
		return "", fmt.Errorf("cni: attach veth %s to bridge %s: %w", hostVeth, bridgeName, err)
	}
	if err := netlink.LinkSetMTU(hostLink, mtu); err != nil {
		return "", fmt.Errorf("cni: set MTU %d on host veth %s: %w", mtu, hostVeth, err)
	}
	if err := netlink.LinkSetUp(hostLink); err != nil {
		return "", fmt.Errorf("cni: bring host veth %s up: %w", hostVeth, err)
	}

	peerLink, err := netlink.LinkByName(tmpPeer)
	if err != nil {
		return "", fmt.Errorf("cni: lookup peer veth %s: %w", tmpPeer, err)
	}

	if err := netlink.LinkSetNsFd(peerLink, int(targetNS)); err != nil {
		return "", fmt.Errorf("cni: move peer %s into pid %d netns: %w", tmpPeer, netnsPID, err)
	}

	if err := configureContainerNetns(targetNS, tmpPeer, addr, gwIP, hwAddr, mtu); err != nil {
		return "", err
	}

	cleanup = false
	return hostVeth, nil
}

func containerHasConfiguredEth0(targetNS netns.NsHandle, wantAddr *netlink.Addr) bool {
	okCh := make(chan bool, 1)
	go func() {
		runtime.LockOSThread()
		restored := true
		defer func() {
			// Only unlock the OS thread if we successfully restored the host netns;
			// otherwise leave it locked so the Go runtime discards the poisoned thread.
			if restored {
				runtime.UnlockOSThread()
			}
		}()

		origNS, err := netns.Get()
		if err != nil {
			okCh <- false
			return
		}
		defer func() {
			if setErr := netns.Set(origNS); setErr != nil {
				restored = false
			}
			_ = origNS.Close()
		}()

		if err := netns.Set(targetNS); err != nil {
			okCh <- false
			return
		}

		eth0, err := netlink.LinkByName("eth0")
		if err != nil || eth0.Attrs() == nil || eth0.Attrs().Flags&net.FlagUp == 0 {
			okCh <- false
			return
		}
		addrs, err := netlink.AddrList(eth0, netlink.FAMILY_V4)
		if err != nil {
			okCh <- false
			return
		}
		for _, a := range addrs {
			if a.IP != nil && wantAddr.IP != nil && a.IP.Equal(wantAddr.IP) {
				okCh <- true
				return
			}
		}
		okCh <- false
	}()
	return <-okCh
}

func configureContainerNetns(targetNS netns.NsHandle, tmpPeer string, addr *netlink.Addr, gwIP net.IP, hwAddr net.HardwareAddr, mtu int) error {
	errCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		restored := true
		defer func() {
			if restored {
				runtime.UnlockOSThread()
			}
		}()

		origNS, err := netns.Get()
		if err != nil {
			errCh <- fmt.Errorf("cni: capture host netns: %w", err)
			return
		}
		defer func() {
			if setErr := netns.Set(origNS); setErr != nil {
				restored = false
			}
			_ = origNS.Close()
		}()

		if err := netns.Set(targetNS); err != nil {
			errCh <- fmt.Errorf("cni: enter container netns: %w", err)
			return
		}

		// Clean any stale eth0 inside container netns before renaming tmpPeer.
		if oldEth0, oldErr := netlink.LinkByName("eth0"); oldErr == nil {
			_ = netlink.LinkDel(oldEth0)
		}

		peer, err := netlink.LinkByName(tmpPeer)
		if err != nil {
			errCh <- fmt.Errorf("cni: lookup peer %s in container netns: %w", tmpPeer, err)
			return
		}

		if err := netlink.LinkSetName(peer, "eth0"); err != nil {
			errCh <- fmt.Errorf("cni: rename peer %s to eth0: %w", tmpPeer, err)
			return
		}
		peer, err = netlink.LinkByName("eth0")
		if err != nil {
			errCh <- fmt.Errorf("cni: lookup eth0 in container netns: %w", err)
			return
		}

		if len(hwAddr) > 0 {
			if err := netlink.LinkSetHardwareAddr(peer, hwAddr); err != nil {
				errCh <- fmt.Errorf("cni: set MAC %s on eth0: %w", hwAddr, err)
				return
			}
		}
		if mtu > 0 {
			if err := netlink.LinkSetMTU(peer, mtu); err != nil {
				errCh <- fmt.Errorf("cni: set MTU %d on eth0: %w", mtu, err)
				return
			}
		}
		if err := netlink.AddrReplace(peer, addr); err != nil {
			errCh <- fmt.Errorf("cni: assign %s to eth0: %w", addr, err)
			return
		}
		if err := netlink.LinkSetUp(peer); err != nil {
			errCh <- fmt.Errorf("cni: bring eth0 up: %w", err)
			return
		}
		if lo, loErr := netlink.LinkByName("lo"); loErr == nil {
			_ = netlink.LinkSetUp(lo)
		}
		if gwIP != nil {
			route := &netlink.Route{
				LinkIndex: peer.Attrs().Index,
				Gw:        gwIP,
			}
			if err := netlink.RouteReplace(route); err != nil {
				errCh <- fmt.Errorf("cni: install default route via %s in container netns: %w", gwIP, err)
				return
			}
		}
		errCh <- nil
	}()
	return <-errCh
}

func (defaultNetlinkClient) DeleteInterface(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("cni: lookup interface %s: %w", name, err)
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("cni: delete interface %s: %w", name, err)
	}
	return nil
}

func (defaultNetlinkClient) ListComputeInterfaces() ([]string, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("cni: list host interfaces: %w", err)
	}
	var out []string
	for _, l := range links {
		if l == nil || l.Attrs() == nil {
			continue
		}
		name := l.Attrs().Name
		if IsComputeInterface(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}
