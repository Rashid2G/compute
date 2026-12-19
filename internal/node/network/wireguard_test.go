package network

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestWireGuardController_EnsureInterface(t *testing.T) {
	var cmds []string
	runner := func(name string, args ...string) error {
		cmd := name + " " + strings.Join(args, " ")
		cmds = append(cmds, cmd)
		if cmd == "ip link show dev wg-compute" {
			return errors.New("does not exist")
		}
		return nil
	}

	ctrl := NewWireGuardController(WireGuardConfig{
		PrivateKeyPath: "/etc/compute/wg.key",
		AddressCIDR:    "10.250.0.1/32",
	}, runner)

	if ctrl.InterfaceName() != "wg-compute" || ctrl.MTU() != 1420 || ctrl.ListenPort() != 51820 {
		t.Fatalf("unexpected defaults: iface=%s mtu=%d port=%d", ctrl.InterfaceName(), ctrl.MTU(), ctrl.ListenPort())
	}

	if err := ctrl.EnsureInterface(); err != nil {
		t.Fatalf("EnsureInterface failed: %v", err)
	}

	want := []string{
		"ip link show dev wg-compute",
		"ip link add dev wg-compute type wireguard",
		"ip link set dev wg-compute mtu 1420",
		"ip addr replace 10.250.0.1/32 dev wg-compute",
		"wg set wg-compute listen-port 51820 private-key /etc/compute/wg.key",
		"ip link set dev wg-compute up",
	}
	if !slices.Equal(cmds, want) {
		t.Fatalf("command mismatch:\ngot:  %q\nwant: %q", cmds, want)
	}
}

func TestWireGuardController_SyncPeersAndPrune(t *testing.T) {
	var cmds []string
	runner := func(name string, args ...string) error {
		cmds = append(cmds, name+" "+strings.Join(args, " "))
		return nil
	}

	ctrl := NewWireGuardController(WireGuardConfig{}, runner)

	// 1. Add two remote peers with strictly /32 sandbox host routes.
	peers1 := []WGPeer{
		{
			PublicKey:           "peer-key-1",
			Endpoint:            "203.0.113.10:51820",
			AllowedIPs:          []string{"10.64.1.20/32", "10.64.1.10/32"},
			PersistentKeepalive: 25,
		},
		{
			PublicKey:  "peer-key-2",
			Endpoint:   "203.0.113.20:51820",
			AllowedIPs: []string{"10.64.2.5/32"},
		},
	}
	if err := ctrl.SyncPeers(peers1); err != nil {
		t.Fatalf("SyncPeers initial failed: %v", err)
	}

	for _, want := range []string{
		"wg set wg-compute peer peer-key-1 endpoint 203.0.113.10:51820 persistent-keepalive 25 allowed-ips 10.64.1.10/32,10.64.1.20/32",
		"wg set wg-compute peer peer-key-2 endpoint 203.0.113.20:51820 allowed-ips 10.64.2.5/32",
		"ip route replace 10.64.1.10/32 dev wg-compute",
		"ip route replace 10.64.1.20/32 dev wg-compute",
		"ip route replace 10.64.2.5/32 dev wg-compute",
	} {
		if !slices.Contains(cmds, want) {
			t.Errorf("missing expected command %q in %q", want, cmds)
		}
	}

	// Ensure zero VXLAN/FDB/L2 commands.
	for _, cmd := range cmds {
		if strings.Contains(cmd, "vxlan") || strings.Contains(cmd, "fdb") || strings.Contains(cmd, "bridge") {
			t.Errorf("unexpected L2/VXLAN command emitted: %q", cmd)
		}
	}

	// 2. Remove peer-key-2 and drop 10.64.1.20/32 from peer-key-1.
	cmds = nil
	peers2 := []WGPeer{
		{
			PublicKey:           "peer-key-1",
			Endpoint:            "203.0.113.10:51820",
			AllowedIPs:          []string{"10.64.1.10/32"},
			PersistentKeepalive: 25,
		},
	}
	if err := ctrl.SyncPeers(peers2); err != nil {
		t.Fatalf("SyncPeers prune failed: %v", err)
	}

	for _, want := range []string{
		"wg set wg-compute peer peer-key-2 remove",
		"wg set wg-compute peer peer-key-1 endpoint 203.0.113.10:51820 persistent-keepalive 25 allowed-ips 10.64.1.10/32",
		"ip route del 10.64.1.20/32 dev wg-compute",
		"ip route del 10.64.2.5/32 dev wg-compute",
	} {
		if !slices.Contains(cmds, want) {
			t.Errorf("missing expected prune command %q in %q", want, cmds)
		}
	}
}

func TestWireGuardController_RejectsNonHostRoutes(t *testing.T) {
	ctrl := NewWireGuardController(WireGuardConfig{}, func(string, ...string) error {
		t.Fatal("runner must not be called for invalid AllowedIPs")
		return nil
	})

	for _, bad := range []string{"10.64.1.0/24", "0.0.0.0/0", "fd00::1/128", "10.64.1.5", ""} {
		err := ctrl.SyncPeers([]WGPeer{{
			PublicKey:  "peer-bad",
			AllowedIPs: []string{bad},
		}})
		if err == nil {
			t.Errorf("expected error for non-/32 AllowedIP %q", bad)
		}
	}
}
