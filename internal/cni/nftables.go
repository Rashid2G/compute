package cni

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/Rashid2G/compute/pkg/model"
)

const (
	// InetTableName is the single inet nftables table owned by internal/cni.
	InetTableName = "compute_cni"
	// BridgeTableName is the single bridge nftables table owned by internal/cni
	// for L2 MAC/IP anti-spoofing and L2 peer isolation.
	BridgeTableName = "compute_cni_l2"

	// IMDSHostCIDR is the cloud instance metadata service IPv4 host CIDR.
	IMDSHostCIDR = "169.254.169.254/32"
	// LinkLocalCIDR covers link-local addresses including IMDS.
	LinkLocalCIDR = "169.254.0.0/16"
)

// RFC1918CIDRs are the private IPv4 LAN ranges blocked by default unless AllowLAN is true.
var RFC1918CIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
}

// WireGuardMeshSubnetCIDR is the control-plane/node WireGuard mesh IP subnet.
const WireGuardMeshSubnetCIDR = "10.244.0.0/16"

// EndpointPolicy declares L2/L3 policy attributes for a sandbox attachment
// across Firecracker (cmptap-*), QEMU (cmptap-*), and Podman (cmpveth-*).
type EndpointPolicy struct {
	SandboxID  string
	NetworkID  string
	BridgeName string
	IfName     string
	IP         string
	MAC        string
	Runtime    model.RuntimeKind
}

// NetworkPolicy declares per-network bridge and egress firewall policy.
type NetworkPolicy struct {
	NetworkID    string
	VNI          uint32
	BridgeName   string
	CIDR         string
	GatewayIP    string
	Mode         model.NetworkMode
	EgressPolicy model.EgressPolicy
}

// PortForwardPolicy declares an L4 DNAT port-forward into a sandbox endpoint.
type PortForwardPolicy struct {
	ID         string
	Protocol   string // "tcp" or "udp"
	ListenPort int
	EndpointIP string
	TargetPort int
	Public     bool
}

// PolicyState is the complete declarative input to BuildRuleset and Firewall.Apply.
type PolicyState struct {
	Endpoints       []EndpointPolicy
	Networks        []NetworkPolicy
	PortForwards    []PortForwardPolicy
	HostUplinkIface string
	WireGuardIface  string
	WireGuardTCPMSS uint16
}

func (s PolicyState) effectiveWGInterface() string {
	if strings.TrimSpace(s.WireGuardIface) != "" {
		return strings.TrimSpace(s.WireGuardIface)
	}
	return WireGuardInterfaceName
}

func (s PolicyState) effectiveTCPMSS() uint16 {
	if s.WireGuardTCPMSS > 0 {
		return s.WireGuardTCPMSS
	}
	return WireGuardDefaultTCPMSS
}

// RuleKind categorizes compiled rules for deterministic inspection and testing.
type RuleKind string

const (
	RuleKindL2AntiSpoofMAC   RuleKind = "l2_antispoof_mac"
	RuleKindL2DropIPv6       RuleKind = "l2_drop_ipv6"
	RuleKindL2EtherAllowlist RuleKind = "l2_ether_allowlist"
	RuleKindL2DropRogueDHCP  RuleKind = "l2_drop_rogue_dhcp"
	RuleKindL2AllowDHCP      RuleKind = "l2_allow_dhcp"
	RuleKindL2AntiSpoofIP    RuleKind = "l2_antispoof_ip"
	RuleKindL2AntiSpoofARPM  RuleKind = "l2_antispoof_arp_mac"
	RuleKindL2AntiSpoofARPI  RuleKind = "l2_antispoof_arp_ip"
	RuleKindL2PeerIsolated   RuleKind = "l2_peer_isolated_drop"

	RuleKindInputEstRel     RuleKind = "input_established_related"
	RuleKindInputDHCP       RuleKind = "input_allow_dhcp"
	RuleKindInputGatewayDNS RuleKind = "input_allow_gateway_dns"
	RuleKindInputICMP       RuleKind = "input_allow_gateway_icmp"
	RuleKindInputDropHost   RuleKind = "input_drop_host_ports"
	RuleKindInputDropWG     RuleKind = "input_drop_wg_sandbox"

	RuleKindForwardEstRel       RuleKind = "forward_established_related"
	RuleKindForwardMSSClamp     RuleKind = "forward_wg_mss_clamp"
	RuleKindForwardDNATAllow    RuleKind = "forward_dnat_allow"
	RuleKindForwardPeerIsolated RuleKind = "forward_peer_isolated_drop"
	RuleKindForwardPeerShared   RuleKind = "forward_peer_shared_accept"
	RuleKindForwardWGOverlay    RuleKind = "forward_wg_overlay_accept"
	RuleKindForwardWGDrop       RuleKind = "forward_wg_drop"
	RuleKindForwardCrossBrDrop  RuleKind = "forward_cross_bridge_drop"
	RuleKindForwardIPv6Drop     RuleKind = "forward_ipv6_drop"
	RuleKindForwardAllowCIDR    RuleKind = "forward_allow_cidr"
	RuleKindForwardIMDSDrop     RuleKind = "forward_imds_drop"
	RuleKindForwardRFC1918Drop  RuleKind = "forward_rfc1918_drop"
	RuleKindForwardLoopbackDrop RuleKind = "forward_loopback_drop"
	RuleKindForwardNoInternet   RuleKind = "forward_no_internet_drop"

	RuleKindNATDNAT       RuleKind = "nat_dnat"
	RuleKindNATMasquerade RuleKind = "nat_masquerade"
)

// RuleSpec is a pure, platform-independent representation of a single nftables rule.
type RuleSpec struct {
	Table         string
	Chain         string
	Kind          RuleKind
	Action        string // "accept", "drop", "dnat", "masquerade", "mss_clamp"
	InIface       string
	NotInIface    string
	OutIface      string
	NotOutIface   string
	SrcMAC        string
	SrcIP         string
	SrcCIDR       string
	NotSrcCIDR    string
	DstIP         string
	DstCIDR       string
	Protocol      string // "tcp", "udp", "icmp"
	SrcPort       uint16
	DstPort       uint16
	TargetIP      string
	TargetPort    uint16
	MSS           uint16
	MatchLocalDst bool
	MatchCTDNAT   bool
	Description   string
}

// Ruleset is the compiled declarative nftables policy across both Compute CNI tables.
type Ruleset struct {
	InetTable       string
	BridgeTable     string
	L2Prerouting    []RuleSpec
	L2Forward       []RuleSpec
	InetInput       []RuleSpec
	InetForward     []RuleSpec
	InetPrerouting  []RuleSpec
	InetPostrouting []RuleSpec
}

// Firewall applies PolicyState atomically to the kernel nftables subsystem.
type Firewall interface {
	Apply(state PolicyState) error
	FlushTable() error
}

// NewFirewall returns the platform nftables Firewall implementation.
func NewFirewall() (Firewall, error) {
	return newPlatformFirewall()
}

// BuildRuleset validates state and compiles it into a deterministic Ruleset
// scoped exclusively to table inet compute_cni and table bridge compute_cni_l2.
func BuildRuleset(state PolicyState) (*Ruleset, error) {
	wgIface := state.effectiveWGInterface()
	mss := state.effectiveTCPMSS()
	uplink := strings.TrimSpace(state.HostUplinkIface)

	networks := make([]NetworkPolicy, len(state.Networks))
	copy(networks, state.Networks)
	sort.Slice(networks, func(i, j int) bool {
		if networks[i].BridgeName != networks[j].BridgeName {
			return networks[i].BridgeName < networks[j].BridgeName
		}
		return networks[i].VNI < networks[j].VNI
	})

	netByBridge := make(map[string]NetworkPolicy, len(networks))
	for i := range networks {
		if networks[i].BridgeName == "" && networks[i].VNI > 0 {
			networks[i].BridgeName = BridgeName(networks[i].VNI)
		}
		if networks[i].BridgeName == "" {
			return nil, fmt.Errorf("cni: network %q has empty bridge name and zero VNI", networks[i].NetworkID)
		}
		if networks[i].CIDR != "" {
			if _, _, err := net.ParseCIDR(networks[i].CIDR); err != nil {
				return nil, fmt.Errorf("cni: network %q invalid CIDR %q: %w", networks[i].NetworkID, networks[i].CIDR, err)
			}
		}
		if networks[i].GatewayIP != "" && net.ParseIP(networks[i].GatewayIP).To4() == nil {
			return nil, fmt.Errorf("cni: network %q invalid gateway IPv4 %q", networks[i].NetworkID, networks[i].GatewayIP)
		}
		netByBridge[networks[i].BridgeName] = networks[i]
	}

	endpoints := make([]EndpointPolicy, len(state.Endpoints))
	copy(endpoints, state.Endpoints)
	sort.Slice(endpoints, func(i, j int) bool {
		return endpoints[i].IfName < endpoints[j].IfName
	})

	pfs := make([]PortForwardPolicy, len(state.PortForwards))
	copy(pfs, state.PortForwards)
	sort.Slice(pfs, func(i, j int) bool {
		if pfs[i].Protocol != pfs[j].Protocol {
			return pfs[i].Protocol < pfs[j].Protocol
		}
		if pfs[i].ListenPort != pfs[j].ListenPort {
			return pfs[i].ListenPort < pfs[j].ListenPort
		}
		return pfs[i].EndpointIP < pfs[j].EndpointIP
	})

	rs := &Ruleset{
		InetTable:   InetTableName,
		BridgeTable: BridgeTableName,
	}

	// 1. Bridge L2 prerouting (MAC + IPv4 + ARP anti-spoof) and L2 forward (Isolated peer drop).
	for _, ep := range endpoints {
		if strings.TrimSpace(ep.IfName) == "" {
			return nil, fmt.Errorf("cni: endpoint for sandbox %q has empty interface name", ep.SandboxID)
		}
		mac, err := net.ParseMAC(strings.TrimSpace(ep.MAC))
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("cni: endpoint %s has invalid MAC %q", ep.IfName, ep.MAC)
		}
		ip4 := net.ParseIP(strings.TrimSpace(ep.IP)).To4()
		if ip4 == nil {
			return nil, fmt.Errorf("cni: endpoint %s has invalid IPv4 %q", ep.IfName, ep.IP)
		}
		normMAC := mac.String()
		normIP := ip4.String()

		rs.L2Prerouting = append(rs.L2Prerouting,
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2AntiSpoofMAC, Action: "drop",
				InIface: ep.IfName, SrcMAC: normMAC,
				Description: fmt.Sprintf("drop non-%s source MAC on %s", normMAC, ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2DropIPv6, Action: "drop",
				InIface: ep.IfName, Description: fmt.Sprintf("drop IPv6 frames on %s", ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2EtherAllowlist, Action: "drop",
				InIface: ep.IfName, Description: fmt.Sprintf("allow only IPv4 and ARP EtherTypes on %s", ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2DropRogueDHCP, Action: "drop",
				InIface: ep.IfName, Protocol: "udp", SrcPort: 67,
				Description: fmt.Sprintf("drop rogue DHCP server replies on %s", ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2AllowDHCP, Action: "accept",
				InIface: ep.IfName, Protocol: "udp", SrcPort: 68, DstPort: 67,
				Description: fmt.Sprintf("allow DHCP client discovery on %s", ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2AntiSpoofIP, Action: "drop",
				InIface: ep.IfName, SrcIP: normIP,
				Description: fmt.Sprintf("drop non-%s source IPv4 on %s", normIP, ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2AntiSpoofARPM, Action: "drop",
				InIface: ep.IfName, SrcMAC: normMAC,
				Description: fmt.Sprintf("drop spoofed ARP sender MAC on %s", ep.IfName),
			},
			RuleSpec{
				Table: BridgeTableName, Chain: "prerouting", Kind: RuleKindL2AntiSpoofARPI, Action: "drop",
				InIface: ep.IfName, SrcIP: normIP,
				Description: fmt.Sprintf("drop spoofed ARP sender IP on %s", ep.IfName),
			},
		)

		if nw, ok := netByBridge[ep.BridgeName]; ok && (nw.Mode == "" || nw.Mode == model.NetworkModeIsolated) {
			rs.L2Forward = append(rs.L2Forward, RuleSpec{
				Table: BridgeTableName, Chain: "forward", Kind: RuleKindL2PeerIsolated, Action: "drop",
				InIface:     ep.IfName,
				Description: fmt.Sprintf("drop L2 peer forwarding from isolated endpoint %s", ep.IfName),
			})
		}
	}

	// 2. Inet input chain: protect host bridge daemon ports while permitting DHCP, gateway DNS, and ICMP.
	rs.InetInput = append(rs.InetInput, RuleSpec{
		Table: InetTableName, Chain: "input", Kind: RuleKindInputEstRel, Action: "accept",
		Description: "accept established/related host input traffic",
	})
	for _, port := range []uint16{67, 68} {
		rs.InetInput = append(rs.InetInput, RuleSpec{
			Table: InetTableName, Chain: "input", Kind: RuleKindInputDHCP, Action: "accept",
			InIface: BridgePrefix + "*", Protocol: "udp", DstPort: port,
			Description: fmt.Sprintf("allow DHCP UDP/%d from compute bridges", port),
		})
	}
	for _, nw := range networks {
		if nw.GatewayIP == "" {
			continue
		}
		for _, proto := range []string{"udp", "tcp"} {
			rs.InetInput = append(rs.InetInput, RuleSpec{
				Table: InetTableName, Chain: "input", Kind: RuleKindInputGatewayDNS, Action: "accept",
				InIface: nw.BridgeName, DstIP: nw.GatewayIP, Protocol: proto, DstPort: 53,
				Description: fmt.Sprintf("allow %s/53 DNS to gateway %s on %s", proto, nw.GatewayIP, nw.BridgeName),
			})
		}
		rs.InetInput = append(rs.InetInput, RuleSpec{
			Table: InetTableName, Chain: "input", Kind: RuleKindInputICMP, Action: "accept",
			InIface: nw.BridgeName, DstIP: nw.GatewayIP, Protocol: "icmp",
			Description: fmt.Sprintf("allow ICMP echo to gateway %s on %s", nw.GatewayIP, nw.BridgeName),
		})
	}
	rs.InetInput = append(rs.InetInput,
		RuleSpec{
			Table: InetTableName, Chain: "input", Kind: RuleKindInputDropHost, Action: "drop",
			InIface:     BridgePrefix + "*",
			Description: "drop all other guest-to-host packets on compute bridges",
		},
		RuleSpec{
			Table: InetTableName, Chain: "input", Kind: RuleKindInputDropWG, Action: "drop",
			InIface:     wgIface,
			NotSrcCIDR:  WireGuardMeshSubnetCIDR,
			Description: fmt.Sprintf("drop non-mesh sandbox traffic arriving on %s from reaching host ports", wgIface),
		},
	)

	// 3. Inet prerouting (DNAT port-forwards) and forward allow rules.
	// MSS clamping MUST precede established/related accept so SYN-ACK packets are clamped.
	rs.InetForward = append(rs.InetForward,
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardMSSClamp, Action: "mss_clamp",
			OutIface: wgIface, Protocol: "tcp", MSS: mss,
			Description: fmt.Sprintf("clamp outbound TCP MSS to %d on %s", mss, wgIface),
		},
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardMSSClamp, Action: "mss_clamp",
			InIface: wgIface, Protocol: "tcp", MSS: mss,
			Description: fmt.Sprintf("clamp inbound TCP MSS to %d on %s", mss, wgIface),
		},
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardEstRel, Action: "accept",
			Description: "accept established/related forwarded traffic",
		},
	)

	for _, pf := range pfs {
		proto := strings.ToLower(strings.TrimSpace(pf.Protocol))
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" {
			return nil, fmt.Errorf("cni: port forward %q invalid protocol %q", pf.ID, pf.Protocol)
		}
		if pf.ListenPort <= 0 || pf.ListenPort > 65535 || pf.TargetPort <= 0 || pf.TargetPort > 65535 {
			return nil, fmt.Errorf("cni: port forward %q invalid ports %d -> %d", pf.ID, pf.ListenPort, pf.TargetPort)
		}
		targetIP := net.ParseIP(strings.TrimSpace(pf.EndpointIP)).To4()
		if targetIP == nil {
			return nil, fmt.Errorf("cni: port forward %q invalid endpoint IP %q", pf.ID, pf.EndpointIP)
		}
		dnatRule := RuleSpec{
			Table: InetTableName, Chain: "prerouting", Kind: RuleKindNATDNAT, Action: "dnat",
			Protocol: proto, DstPort: uint16(pf.ListenPort),
			TargetIP: targetIP.String(), TargetPort: uint16(pf.TargetPort),
			MatchLocalDst: true,
			Description:   fmt.Sprintf("DNAT local %s/%d -> %s:%d", proto, pf.ListenPort, targetIP, pf.TargetPort),
		}
		if !pf.Public {
			dnatRule.InIface = "lo"
		} else {
			dnatRule.NotInIface = BridgePrefix + "*"
		}
		rs.InetPrerouting = append(rs.InetPrerouting, dnatRule)

		fwdAllow := RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardDNATAllow, Action: "accept",
			Protocol: proto, DstIP: targetIP.String(), DstPort: uint16(pf.TargetPort),
			NotInIface:  BridgePrefix + "*",
			MatchCTDNAT: true,
			Description: fmt.Sprintf("allow DNAT forwarded %s traffic to %s:%d", proto, targetIP, pf.TargetPort),
		}
		if !pf.Public {
			fwdAllow.InIface = "lo"
		}
		rs.InetForward = append(rs.InetForward, fwdAllow)
	}

	// 4. Per-network peer isolation and overlay forwarding.
	for _, nw := range networks {
		mode := nw.Mode
		if mode == "" {
			mode = model.NetworkModeIsolated
		}
		switch mode {
		case model.NetworkModeIsolated:
			rs.InetForward = append(rs.InetForward, RuleSpec{
				Table: InetTableName, Chain: "forward", Kind: RuleKindForwardPeerIsolated, Action: "drop",
				InIface: nw.BridgeName, OutIface: nw.BridgeName,
				Description: fmt.Sprintf("drop inter-sandbox L3 hairpin on isolated bridge %s", nw.BridgeName),
			})
		case model.NetworkModeShared:
			// Shared: intra-node bridge forwarding only (no WireGuard overlay transit).
			rs.InetForward = append(rs.InetForward, RuleSpec{
				Table: InetTableName, Chain: "forward", Kind: RuleKindForwardPeerShared, Action: "accept",
				InIface: nw.BridgeName, OutIface: nw.BridgeName, DstCIDR: nw.CIDR,
				Description: fmt.Sprintf("allow intra-network forwarding on %s (%s)", nw.BridgeName, nw.CIDR),
			})
		case model.NetworkModeOverlay:
			// Overlay: intra-network forwarding + CIDR-scoped WireGuard overlay transit.
			rs.InetForward = append(rs.InetForward,
				RuleSpec{
					Table: InetTableName, Chain: "forward", Kind: RuleKindForwardPeerShared, Action: "accept",
					InIface: nw.BridgeName, OutIface: nw.BridgeName, DstCIDR: nw.CIDR,
					Description: fmt.Sprintf("allow intra-network forwarding on %s (%s)", nw.BridgeName, nw.CIDR),
				},
			)
			if nw.CIDR != "" {
				rs.InetForward = append(rs.InetForward,
					RuleSpec{
						Table: InetTableName, Chain: "forward", Kind: RuleKindForwardWGOverlay, Action: "accept",
						InIface: nw.BridgeName, OutIface: wgIface, SrcCIDR: nw.CIDR, DstCIDR: nw.CIDR,
						Description: fmt.Sprintf("allow CIDR-scoped overlay egress %s (%s) -> %s", nw.BridgeName, nw.CIDR, wgIface),
					},
					RuleSpec{
						Table: InetTableName, Chain: "forward", Kind: RuleKindForwardWGOverlay, Action: "accept",
						InIface: wgIface, OutIface: nw.BridgeName, SrcCIDR: nw.CIDR, DstCIDR: nw.CIDR,
						Description: fmt.Sprintf("allow CIDR-scoped overlay ingress %s -> %s (%s)", wgIface, nw.BridgeName, nw.CIDR),
					},
				)
			}
		}
	}

	// 5. Strict cross-bridge and non-overlay WireGuard isolation catch-alls.
	rs.InetForward = append(rs.InetForward,
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardCrossBrDrop, Action: "drop",
			InIface: BridgePrefix + "*", OutIface: BridgePrefix + "*",
			Description: "drop cross-bridge forwarding between compute networks",
		},
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardWGDrop, Action: "drop",
			InIface: BridgePrefix + "*", OutIface: wgIface,
			Description: fmt.Sprintf("drop unauthorized bridge -> %s forwarding", wgIface),
		},
		RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardWGDrop, Action: "drop",
			InIface: wgIface, OutIface: BridgePrefix + "*",
			Description: fmt.Sprintf("drop unauthorized %s -> bridge forwarding", wgIface),
		},
	)

	// 6. Per-network egress firewall (IPv6 drop, Loopback, IMDS, AllowedCIDRs, RFC1918/CGNAT, AllowInternet) & Postrouting Masquerade.
	for _, nw := range networks {
		// Defense-in-depth: drop forwarded IPv6 packets from compute bridges.
		rs.InetForward = append(rs.InetForward, RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardIPv6Drop, Action: "drop",
			InIface:     nw.BridgeName,
			Description: fmt.Sprintf("block IPv6 forwarding from %s", nw.BridgeName),
		})

		// Loopback 127.0.0.0/8 is ALWAYS blocked regardless of AllowLAN or AllowedCIDRs.
		rs.InetForward = append(rs.InetForward, RuleSpec{
			Table: InetTableName, Chain: "forward", Kind: RuleKindForwardLoopbackDrop, Action: "drop",
			InIface: nw.BridgeName, DstCIDR: "127.0.0.0/8",
			Description: fmt.Sprintf("block loopback 127.0.0.0/8 from %s", nw.BridgeName),
		})

		// IMDS/link-local drops MUST precede AllowedCIDRs so 0.0.0.0/0 cannot bypass AllowIMDS=false.
		if !nw.EgressPolicy.AllowIMDS {
			rs.InetForward = append(rs.InetForward,
				RuleSpec{
					Table: InetTableName, Chain: "forward", Kind: RuleKindForwardIMDSDrop, Action: "drop",
					InIface: nw.BridgeName, DstCIDR: IMDSHostCIDR,
					Description: fmt.Sprintf("block IMDS %s from %s", IMDSHostCIDR, nw.BridgeName),
				},
				RuleSpec{
					Table: InetTableName, Chain: "forward", Kind: RuleKindForwardIMDSDrop, Action: "drop",
					InIface: nw.BridgeName, DstCIDR: LinkLocalCIDR,
					Description: fmt.Sprintf("block link-local %s from %s", LinkLocalCIDR, nw.BridgeName),
				},
			)
		}

		for _, cidr := range nw.EgressPolicy.AllowedCIDRs {
			cidr = strings.TrimSpace(cidr)
			if cidr == "" {
				continue
			}
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return nil, fmt.Errorf("cni: network %q invalid allowed CIDR %q: %w", nw.NetworkID, cidr, err)
			}
			rs.InetForward = append(rs.InetForward, RuleSpec{
				Table: InetTableName, Chain: "forward", Kind: RuleKindForwardAllowCIDR, Action: "accept",
				InIface: nw.BridgeName, DstCIDR: cidr,
				Description: fmt.Sprintf("allow egress from %s to %s", nw.BridgeName, cidr),
			})
		}

		if !nw.EgressPolicy.AllowLAN {
			for _, lanCIDR := range RFC1918CIDRs {
				rs.InetForward = append(rs.InetForward, RuleSpec{
					Table: InetTableName, Chain: "forward", Kind: RuleKindForwardRFC1918Drop, Action: "drop",
					InIface: nw.BridgeName, DstCIDR: lanCIDR,
					Description: fmt.Sprintf("block private/LAN %s from %s", lanCIDR, nw.BridgeName),
				})
			}
		}

		if !nw.EgressPolicy.AllowInternet {
			rs.InetForward = append(rs.InetForward, RuleSpec{
				Table: InetTableName, Chain: "forward", Kind: RuleKindForwardNoInternet, Action: "drop",
				InIface: nw.BridgeName, NotOutIface: nw.BridgeName,
				Description: fmt.Sprintf("drop internet egress from %s (allow_internet=false)", nw.BridgeName),
			})
			continue
		}

		if nw.CIDR != "" {
			rs.InetPostrouting = append(rs.InetPostrouting, RuleSpec{
				Table: InetTableName, Chain: "postrouting", Kind: RuleKindNATMasquerade, Action: "masquerade",
				SrcCIDR: nw.CIDR, OutIface: uplink, NotOutIface: nw.BridgeName,
				Description: fmt.Sprintf("masquerade outbound internet traffic for %s (%s)", nw.BridgeName, nw.CIDR),
			})
		}
	}

	return rs, nil
}
