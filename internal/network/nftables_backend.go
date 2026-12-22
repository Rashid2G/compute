package network

import (
	"context"
	"log"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"

	nftfw "github.com/Rashid2G/compute/internal/node/network/nftables"
)

// NFTablesFirewall abstracts atomic nftables rule application for production and tests.
type NFTablesFirewall interface {
	ApplyAtomic(cfg nftfw.FirewallConfig) error
	HasDropForwardPolicy() bool
}

func legacyIptablesForced() bool {
	v := strings.TrimSpace(os.Getenv("COMPUTE_NETWORK_ALLOW_LEGACY_IPTABLES"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

func tryInitNFTables() (NFTablesFirewall, bool) {
	if legacyIptablesForced() {
		return nil, false
	}
	if _, err := exec.LookPath("nft"); err != nil {
		// Also probe standard sbin locations in case PATH omits /usr/sbin.
		found := false
		for _, p := range []string{"/usr/sbin/nft", "/sbin/nft", "/usr/bin/nft"} {
			if _, statErr := os.Stat(p); statErr == nil {
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	fw, err := nftfw.NewFirewall()
	if err != nil {
		return nil, false
	}
	if err := fw.Probe(); err != nil {
		return nil, false
	}
	return fw, true
}

// SetNFTablesFirewall overrides the nftables backend (primarily for unit tests).
func (m *Manager) SetNFTablesFirewall(fw NFTablesFirewall) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nftFw = fw
	m.useNFTables = fw != nil
}

// UsingNFTables reports whether this Manager reconciles firewall policy via atomic nftables.
func (m *Manager) UsingNFTables() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.useNFTables && m.nftFw != nil
}

func (m *Manager) buildNFTablesConfigLocked() nftfw.FirewallConfig {
	nw := nftfw.NetworkPolicy{
		BridgeName:             m.cfg.BridgeName,
		GatewayIP:              m.getGatewayIPLocked(),
		SubnetCIDR:             m.cfg.SubnetCIDR,
		NATEnabled:             m.cfg.Mode == ModeNAT,
		Airgapped:              m.cfg.Mode == ModeNoInternet || m.cfg.Mode == ModeAirgapped,
		AllowPeers:             false,
		EgressFirewallDisabled: !m.cfg.IsEgressFirewallEnabled(),
		BlockHostBridgePorts:   m.cfg.BlockHostBridgePorts,
	}

	networks := make([]nftfw.NetworkPolicy, 0, 1+len(m.managedNetworks))
	networks = append(networks, nw)

	managedBridges := make([]string, 0, len(m.managedNetworks))
	for br := range m.managedNetworks {
		managedBridges = append(managedBridges, br)
	}
	sort.Strings(managedBridges)
	for _, br := range managedBridges {
		mn := m.managedNetworks[br]
		airgapped := mn.EgressMode == "none" || m.cfg.Mode == ModeNoInternet || m.cfg.Mode == ModeAirgapped
		networks = append(networks, nftfw.NetworkPolicy{
			BridgeName:             mn.BridgeName,
			GatewayIP:              mn.GatewayIP,
			SubnetCIDR:             mn.CIDR,
			NATEnabled:             !airgapped && m.cfg.Mode == ModeNAT,
			Airgapped:              airgapped,
			AllowPeers:             true,
			EgressFirewallDisabled: !m.cfg.IsEgressFirewallEnabled(),
			BlockHostBridgePorts:   m.cfg.BlockHostBridgePorts,
		})
	}

	taps := make([]string, 0, len(m.isolationConfigs))
	for tap := range m.isolationConfigs {
		taps = append(taps, tap)
	}
	sort.Strings(taps)

	guests := make([]nftfw.GuestRule, 0, len(taps))
	blockedSet := make(map[string]struct{}, len(m.publicIPBlocked))
	for ip, blocked := range m.publicIPBlocked {
		if blocked && net.ParseIP(ip) != nil {
			blockedSet[ip] = struct{}{}
		}
	}
	for _, tap := range taps {
		cfg := m.isolationConfigs[tap]
		if cfg.IPAddress != "" && cfg.IPAddress != "dhcp" {
			if isNoInternet(cfg) {
				blockedSet[cfg.IPAddress] = struct{}{}
			}
			if cfg.MACAddress != "" {
				if _, err := net.ParseMAC(cfg.MACAddress); err == nil && net.ParseIP(cfg.IPAddress) != nil {
					br := cfg.BridgeName
					if br == "" {
						br = m.cfg.BridgeName
					}
					_, isManagedNet := m.managedNetworks[br]
					restrictPeers := !isManagedNet && !isPortIsolated(cfg)
					var allowedPeers []string
					if restrictPeers && len(cfg.AllowedPeerTAPs) > 0 {
						allowedPeers = append([]string(nil), cfg.AllowedPeerTAPs...)
						sort.Strings(allowedPeers)
					}
					guests = append(guests, nftfw.GuestRule{
						IfName:         cfg.TAPDevice,
						IP:             cfg.IPAddress,
						MAC:            cfg.MACAddress,
						BridgeName:     br,
						RestrictPeers:  restrictPeers,
						AllowedPeerIfs: allowedPeers,
					})
				}
			}
		}
	}

	blockedIPs := make([]string, 0, len(blockedSet))
	for ip := range blockedSet {
		blockedIPs = append(blockedIPs, ip)
	}
	sort.Strings(blockedIPs)

	return nftfw.FirewallConfig{
		Networks:         networks,
		Guests:           guests,
		EgressAllowCIDRs: append([]string(nil), m.cfg.EgressAllowCIDRs...),
		EgressDenyCIDRs:  m.cfg.EffectiveEgressDenyCIDRs(),
		BlockedPublicIPs: blockedIPs,
	}
}

func (m *Manager) reconcileNFTablesLocked(ctx context.Context) error {
	if !m.useNFTables || m.nftFw == nil {
		return nil
	}
	if !m.legacyCleaned {
		m.legacyCleaned = true
		_ = nftfw.TeardownLegacyBridgeRules(m.cfg.BridgeName, func(name string, args ...string) ([]byte, error) {
			return m.runner.Run(ctx, name, args...)
		})
	}
	cfg := m.buildNFTablesConfigLocked()
	if err := m.nftFw.ApplyAtomic(cfg); err != nil {
		return err
	}
	// On Docker hosts where another table (ip filter FORWARD) enforces policy DROP,
	// ensure a pair of idempotent bridge-level pass-through rules so packets
	// accepted by `table inet compute` are not dropped by Docker's FORWARD policy.
	if m.nftFw.HasDropForwardPolicy() {
		for _, nw := range cfg.Networks {
			if nw.BridgeName != "" {
				m.ensureDockerForwardPassthroughForBridgeLocked(ctx, nw.BridgeName)
			}
		}
	}
	return nil
}

func (m *Manager) ensureDockerForwardPassthroughForBridgeLocked(ctx context.Context, bridgeName string) {
	chain := "FORWARD"
	if _, err := m.runner.Run(ctx, "iptables", "-n", "-L", "DOCKER-USER"); err == nil {
		chain = "DOCKER-USER"
	}
	if _, err := m.runner.Run(ctx, "iptables", "-C", chain, "-i", bridgeName, "-j", "ACCEPT"); err != nil {
		if _, addErr := m.runner.Run(ctx, "iptables", "-I", chain, "1", "-i", bridgeName, "-j", "ACCEPT"); addErr != nil {
			log.Printf("[WARN] nftables docker passthrough (%s -i %s): %v", chain, bridgeName, addErr)
		}
	}
	if _, err := m.runner.Run(ctx, "iptables", "-C", chain, "-o", bridgeName, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"); err != nil {
		if _, addErr := m.runner.Run(ctx, "iptables", "-I", chain, "1", "-o", bridgeName, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"); addErr != nil {
			log.Printf("[WARN] nftables docker passthrough (%s -o %s): %v", chain, bridgeName, addErr)
		}
	}
}
