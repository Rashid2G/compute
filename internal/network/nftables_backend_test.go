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
