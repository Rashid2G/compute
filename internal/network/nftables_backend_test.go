package network

import (
	"context"
	"errors"
	"strings"
	"testing"

	nftfw "github.com/Rashid2G/compute/internal/node/network/nftables"
)

type fakeNFTFirewall struct {
	configs         []nftfw.FirewallConfig
	dropForwardHost bool
}

func (f *fakeNFTFirewall) ApplyAtomic(cfg nftfw.FirewallConfig) error {
	f.configs = append(f.configs, cfg)
	return nil
}

func (f *fakeNFTFirewall) HasDropForwardPolicy() bool {
	return f.dropForwardHost
}

type trackingRunner struct {
	cmds    []string
	present map[string]bool
}

func (r *trackingRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	full := name + " " + strings.Join(args, " ")
	r.cmds = append(r.cmds, full)
	if name == "iptables" && len(args) > 0 {
		// Simulate -C (check), -A/-I (insert), -D (delete)
		if args[0] == "-C" || (len(args) > 2 && args[0] == "-t" && args[2] == "-C") {
			key := strings.Replace(full, " -C ", " ", 1)
			if r.present[key] {
				return []byte{}, nil
			}
			return []byte("iptables: No chain/target/match by that name."), errors.New("exit 1")
		}
		if args[0] == "-A" || args[0] == "-I" {
			key := strings.Replace(strings.Replace(full, " -A ", " ", 1), " -I ", " ", 1)
			r.present[key] = true
		} else if len(args) > 2 && args[0] == "-t" && (args[2] == "-A" || args[2] == "-I") {
			key := strings.Replace(strings.Replace(full, " -A ", " ", 1), " -I ", " ", 1)
			r.present[key] = true
		} else if args[0] == "-D" {
			key := strings.Replace(full, " -D ", " ", 1)
			if !r.present[key] {
				return []byte("iptables: Bad rule (does a matching rule exist in that chain?)."), errors.New("exit 1")
			}
			delete(r.present, key)
		}
	}
	return []byte{}, nil
}

func TestManager_NFTablesBackendLifecycleAndCleanup(t *testing.T) {
	runner := &trackingRunner{present: map[string]bool{}}
	cfg := DefaultNATConfig()
	cfg.BridgeName = "ce2ebr0"
	cfg.BridgeIP = "172.20.0.1/24"
	cfg.SubnetCIDR = "172.20.0.0/24"
	cfg.GatewayIP = "172.20.0.1"

	mgr, err := NewManager(cfg, runner)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fw := &fakeNFTFirewall{}
	mgr.SetNFTablesFirewall(fw)
	if !mgr.UsingNFTables() {
		t.Fatalf("expected UsingNFTables() = true")
	}

	ctx := context.Background()
	if err := mgr.EnsureNetwork(ctx); err != nil {
		t.Fatalf("EnsureNetwork: %v", err)
	}
	if len(fw.configs) != 1 || len(fw.configs[0].Networks) != 1 || fw.configs[0].Networks[0].BridgeName != "ce2ebr0" || !fw.configs[0].Networks[0].NATEnabled {
		t.Fatalf("unexpected initial nftables config: %+v", fw.configs)
	}

	// Ensure no legacy iptables FORWARD/POSTROUTING rules were installed (only legacy teardown -D/-F/-X).
	for _, c := range runner.cmds {
		if strings.HasPrefix(c, "iptables -A") || strings.HasPrefix(c, "iptables -I") || strings.HasPrefix(c, "iptables -t nat -A") {
			t.Fatalf("unexpected legacy iptables write while nftables active: %s", c)
		}
	}

	// Add a guest and block its public IP, then clean up on delete.
	iso := IsolationConfig{
		TAPDevice:  "mftap-abc12345",
		IPAddress:  "172.20.0.2",
		MACAddress: "06:00:ac:14:00:02",
	}
	if err := mgr.ApplyAntiSpoofAndIsolation(ctx, iso); err != nil {
		t.Fatalf("ApplyAntiSpoofAndIsolation: %v", err)
	}
	if err := mgr.ConfigureVMPublicIP(ctx, iso.IPAddress, iso.TAPDevice, false); err != nil {
		t.Fatalf("ConfigureVMPublicIP(false): %v", err)
	}
	last := fw.configs[len(fw.configs)-1]
	if len(last.Guests) != 1 || last.Guests[0].IfName != iso.TAPDevice {
		t.Fatalf("expected 1 guest in nftables config, got %+v", last.Guests)
	}
	if len(last.BlockedPublicIPs) != 1 || last.BlockedPublicIPs[0] != "172.20.0.2" {
		t.Fatalf("expected 1 blocked IP in nftables config, got %+v", last.BlockedPublicIPs)
	}

	// Cleanup on VM delete removes both guest and blocked IP atomically.
	if err := mgr.CleanupVMPublicIP(ctx, iso.IPAddress, iso.TAPDevice); err != nil {
		t.Fatalf("CleanupVMPublicIP: %v", err)
	}
	if err := mgr.RemoveTAP(ctx, iso.TAPDevice); err != nil {
		t.Fatalf("RemoveTAP: %v", err)
	}
	final := fw.configs[len(fw.configs)-1]
	if len(final.Guests) != 0 || len(final.BlockedPublicIPs) != 0 {
		t.Fatalf("expected empty guests and blocked IPs after cleanup, got guests=%+v blocked=%+v", final.Guests, final.BlockedPublicIPs)
	}
}

func TestManager_LegacyIptablesIdempotentAndCleanup(t *testing.T) {
	runner := &trackingRunner{present: map[string]bool{}}
	cfg := DefaultNATConfig()
	cfg.BridgeName = "ce2ebr0"
	cfg.BridgeIP = "172.20.0.1/24"
	cfg.SubnetCIDR = "172.20.0.0/24"
	cfg.GatewayIP = "172.20.0.1"

	mgr, err := NewManager(cfg, runner)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx := context.Background()

	// Call EnsureNetwork multiple times; RELATED,ESTABLISHED must only be inserted ONCE.
	for i := 0; i < 4; i++ {
		if err := mgr.EnsureNetwork(ctx); err != nil {
			t.Fatalf("EnsureNetwork #%d: %v", i, err)
		}
	}
	relInserts := 0
	for _, c := range runner.cmds {
		if strings.Contains(c, "-I FORWARD -o ce2ebr0 -m state --state RELATED,ESTABLISHED -j ACCEPT") {
			relInserts++
		}
	}
	if relInserts != 1 {
		t.Fatalf("expected RELATED,ESTABLISHED inserted exactly once across 4 EnsureNetwork calls, got %d", relInserts)
	}

	// ConfigureVMPublicIP(false) adds DROP rules, and CleanupVMPublicIP removes them without re-adding DROP.
	if err := mgr.ConfigureVMPublicIP(ctx, "172.20.0.9", "mftap-deadbeef", false); err != nil {
		t.Fatalf("ConfigureVMPublicIP: %v", err)
	}
	beforeCleanup := len(runner.cmds)
	if err := mgr.CleanupVMPublicIP(ctx, "172.20.0.9", "mftap-deadbeef"); err != nil {
		t.Fatalf("CleanupVMPublicIP: %v", err)
	}
	for _, c := range runner.cmds[beforeCleanup:] {
		if strings.Contains(c, " -I ") || strings.Contains(c, " -A ") {
			t.Fatalf("CleanupVMPublicIP must never insert rules, saw: %s", c)
		}
	}
}

func TestManager_ManagedNetworkAndCrossTenantAccountIsolation(t *testing.T) {
	runner := &trackingRunner{present: map[string]bool{}}
	cfg := DefaultNATConfig()
	cfg.BridgeName = "mft3br0"
	cfg.BridgeIP = "172.16.0.1/16"
	cfg.SubnetCIDR = "172.16.0.0/16"
	cfg.GatewayIP = "172.16.0.1"

	mgr, err := NewManager(cfg, runner)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	fw := &fakeNFTFirewall{dropForwardHost: true}
	mgr.SetNFTablesFirewall(fw)

	ctx := context.Background()
	br, err := mgr.EnsureManagedNetwork(ctx, ManagedNetwork{
		ID:         "net_1",
		Name:       "subnet1",
		VNI:        1,
		CIDR:       "10.64.0.0/24",
		GatewayIP:  "10.64.0.1",
		EgressMode: "nat",
		DNSEnabled: true,
	})
	if err != nil {
		t.Fatalf("EnsureManagedNetwork: %v", err)
	}
	if br != "cmpbr-000001" {
		t.Fatalf("expected bridge cmpbr-000001, got %q", br)
	}

	// Verify nftables config includes both default bridge and cmpbr-000001 with AllowPeers=true & NATEnabled=true.
	last := fw.configs[len(fw.configs)-1]
	if len(last.Networks) != 2 {
		t.Fatalf("expected 2 networks in nftables config, got %d: %+v", len(last.Networks), last.Networks)
	}
	var foundManaged bool
	for _, n := range last.Networks {
		if n.BridgeName == "cmpbr-000001" {
			foundManaged = true
			if !n.AllowPeers || !n.NATEnabled || n.Airgapped || n.GatewayIP != "10.64.0.1" || n.SubnetCIDR != "10.64.0.0/24" {
				t.Fatalf("unexpected managed NetworkPolicy: %+v", n)
			}
		}
	}
	if !foundManaged {
		t.Fatalf("managed network policy not found in %+v", last.Networks)
	}

	// Attach a VM on the shared subnet (should NOT have RestrictPeers=true) and
	// an account-mode VM on the default bridge (MUST have RestrictPeers=true with its peer list).
	if err := mgr.SetupTAPOnBridge(ctx, "mftap-sub1", br); err != nil {
		t.Fatalf("SetupTAPOnBridge: %v", err)
	}
	if err := mgr.ApplyAntiSpoofAndIsolation(ctx, IsolationConfig{
		TAPDevice:        "mftap-sub1",
		BridgeName:       br,
		IPAddress:        "10.64.0.6",
		MACAddress:       "02:00:01:aa:bb:cc",
		Isolated:         false,
		AllowSameAccount: true,
	}); err != nil {
		t.Fatalf("ApplyAntiSpoofAndIsolation (shared subnet): %v", err)
	}
	if err := mgr.ApplyAntiSpoofAndIsolation(ctx, IsolationConfig{
		TAPDevice:        "mftap-acct1",
		IPAddress:        "172.16.0.10",
		MACAddress:       "06:00:ac:10:00:0a",
		Isolated:         false,
		AllowSameAccount: true,
		AllowedPeerTAPs:  []string{"mftap-acct2"},
	}); err != nil {
		t.Fatalf("ApplyAntiSpoofAndIsolation (account mode 1): %v", err)
	}
	// Applying account-mode isolation for acct2 must NOT scrub acct2 from acct1's AllowedPeerIfs.
	if err := mgr.ApplyAntiSpoofAndIsolation(ctx, IsolationConfig{
		TAPDevice:        "mftap-acct2",
		IPAddress:        "172.16.0.11",
		MACAddress:       "06:00:ac:10:00:0b",
		Isolated:         false,
		AllowSameAccount: true,
		AllowedPeerTAPs:  []string{"mftap-acct1"},
	}); err != nil {
		t.Fatalf("ApplyAntiSpoofAndIsolation (account mode 2): %v", err)
	}

	last = fw.configs[len(fw.configs)-1]
	var subGuest, acctGuest, acctGuest2 *nftfw.GuestRule
	for i := range last.Guests {
		g := &last.Guests[i]
		switch g.IfName {
		case "mftap-sub1":
			subGuest = g
		case "mftap-acct1":
			acctGuest = g
		case "mftap-acct2":
			acctGuest2 = g
		}
	}
	if subGuest == nil || subGuest.BridgeName != "cmpbr-000001" || subGuest.RestrictPeers {
		t.Fatalf("unexpected shared-subnet GuestRule: %+v", subGuest)
	}
	if acctGuest == nil || acctGuest.BridgeName != "mft3br0" || !acctGuest.RestrictPeers || len(acctGuest.AllowedPeerIfs) != 1 || acctGuest.AllowedPeerIfs[0] != "mftap-acct2" {
		t.Fatalf("unexpected account-mode GuestRule 1: %+v", acctGuest)
	}
	if acctGuest2 == nil || acctGuest2.BridgeName != "mft3br0" || !acctGuest2.RestrictPeers || len(acctGuest2.AllowedPeerIfs) != 1 || acctGuest2.AllowedPeerIfs[0] != "mftap-acct1" {
		t.Fatalf("unexpected account-mode GuestRule 2: %+v", acctGuest2)
	}

	// Teardown removes cmpbr-000001 from nftables config and deletes the bridge.
	if err := mgr.RemoveManagedNetwork(ctx, 1, "net_1"); err != nil {
		t.Fatalf("RemoveManagedNetwork: %v", err)
	}
	final := fw.configs[len(fw.configs)-1]
	if len(final.Networks) != 1 || final.Networks[0].BridgeName != "mft3br0" {
		t.Fatalf("expected only default bridge after RemoveManagedNetwork, got %+v", final.Networks)
	}
}
