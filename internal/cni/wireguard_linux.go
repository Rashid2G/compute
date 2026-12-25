//go:build linux

package cni

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
)

type linuxWireGuardBackend struct{}

func newPlatformWireGuardBackend() WireGuardBackend {
	return linuxWireGuardBackend{}
}

func (linuxWireGuardBackend) EnsureDevice(cfg WireGuardConfig) error {
	iface := cfg.InterfaceName

	link, err := netlink.LinkByName(iface)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("cni: lookup wireguard link %s: %w", iface, err)
		}
		wgLink := &netlink.Wireguard{
			LinkAttrs: netlink.LinkAttrs{
				Name: iface,
				MTU:  cfg.MTU,
			},
		}
		if addErr := netlink.LinkAdd(wgLink); addErr != nil {
			return fmt.Errorf("cni: create wireguard link %s: %w", iface, addErr)
		}
		link, err = netlink.LinkByName(iface)
		if err != nil {
			return fmt.Errorf("cni: lookup created wireguard link %s: %w", iface, err)
		}
	}

	if cfg.MTU > 0 {
		if err := netlink.LinkSetMTU(link, cfg.MTU); err != nil {
			return fmt.Errorf("cni: set wireguard MTU %d on %s: %w", cfg.MTU, iface, err)
		}
	}

	if strings.TrimSpace(cfg.AddressCIDR) != "" {
		addr, err := netlink.ParseAddr(strings.TrimSpace(cfg.AddressCIDR))
		if err != nil {
			return fmt.Errorf("cni: parse wireguard address %q: %w", cfg.AddressCIDR, err)
		}
		if err := netlink.AddrReplace(link, addr); err != nil {
			return fmt.Errorf("cni: assign wireguard address %s on %s: %w", cfg.AddressCIDR, iface, err)
		}
	}

	// Configure private key via stdin (/dev/stdin) so key material never touches disk or argv.
	args := []string{"set", iface, "listen-port", strconv.Itoa(cfg.ListenPort), "private-key", "/dev/stdin"}
	cmd := exec.Command("wg", args...)
	cmd.Stdin = bytes.NewBufferString(cfg.PrivateKey + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("cni: wg set %s failed: %w (%s)", iface, err, strings.TrimSpace(string(out)))
	}

	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("cni: bring wireguard link %s up: %w", iface, err)
	}
	return nil
}

func (linuxWireGuardBackend) UpsertPeer(iface string, peer WireGuardPeer) error {
	args := []string{"set", iface, "peer", peer.PublicKey}
	if peer.Endpoint != "" {
		args = append(args, "endpoint", peer.Endpoint)
	}
	if secs := int(peer.PersistentKeepalive.Seconds()); secs > 0 {
		args = append(args, "persistent-keepalive", strconv.Itoa(secs))
	}
	if len(peer.AllowedIPs) > 0 {
		args = append(args, "allowed-ips", strings.Join(peer.AllowedIPs, ","))
	}
	cmd := exec.Command("wg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("cni: wg upsert peer %s: %w (%s)", peer.PublicKey, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxWireGuardBackend) RemovePeer(iface, publicKey string) error {
	cmd := exec.Command("wg", "set", iface, "peer", publicKey, "remove")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("cni: wg remove peer %s: %w (%s)", publicKey, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (linuxWireGuardBackend) ReplaceRoute(iface, cidr string) error {
	link, err := netlink.LinkByName(iface)
	if err != nil {
		return fmt.Errorf("cni: lookup %s for route %s: %w", iface, cidr, err)
	}
	_, dst, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("cni: parse route CIDR %q: %w", cidr, err)
	}
	route := &netlink.Route{
		LinkIndex: link.Attrs().Index,
		Dst:       dst,
	}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("cni: replace route %s dev %s: %w", cidr, iface, err)
	}
	return nil
}

func (linuxWireGuardBackend) DeleteRoute(iface, cidr string) error {
	link, err := netlink.LinkByName(iface)
	if err != nil {
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		return fmt.Errorf("cni: lookup %s for delete route %s: %w", iface, cidr, err)
	}
	_, dst, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("cni: parse route CIDR %q: %w", cidr, err)
	}
	route := &netlink.Route{
		LinkIndex: link.Attrs().Index,
		Dst:       dst,
	}
	if err := netlink.RouteDel(route); err != nil && !errors.Is(err, netlink.ErrDumpInterrupted) {
		// Ignore ESRCH (route already absent).
		if strings.Contains(err.Error(), "no such process") {
			return nil
		}
		return fmt.Errorf("cni: delete route %s dev %s: %w", cidr, iface, err)
	}
	return nil
}

func (linuxWireGuardBackend) DeleteDevice(iface string) error {
	return DeleteInterface(iface)
}
