package nftables

import (
	"bytes"
	"fmt"
	"net"
	"os/exec"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const (
	// InetTableName is the single inet nftables table owned by Compute.
	InetTableName = "compute"
	// BridgeTableName is the single bridge nftables table owned by Compute.
	BridgeTableName = "compute_l2"

	// IsolatedBridgeName is the default isolated-by-default host bridge.
	IsolatedBridgeName = "cmpbr-iso"
	// BridgePrefix is the canonical prefix for all Compute bridges.
	BridgePrefix = "cmpbr-"
	// TAPPrefix is the canonical prefix for Firecracker TAP interfaces.
	TAPPrefix = "cmptap-"
	// VethPrefix is the canonical prefix for container/sandbox veth interfaces.
	VethPrefix = "cmpveth-"

	// WireGuardInterface is the default cross-node L3 WireGuard interface.
	WireGuardInterface = "wg-compute"
	// WireGuardTCPMSS is the TCP MSS clamp value for WireGuard transit (1420 MTU - 40).
	WireGuardTCPMSS uint16 = 1380

	// ethertypeIPv6 is the IEEE 802.3 EtherType for IPv6.
	ethertypeIPv6 uint16 = 0x86dd
	// tcpFlagSYN is the TCP SYN flag bit (RFC 9293).
	tcpFlagSYN byte = 0x02
	// tcpOptMaxSeg is TCP option kind 2 (Maximum Segment Size).
	tcpOptMaxSeg uint8 = 2
	// icmpTypeEchoRequest is ICMPv4 Echo Request type 8.
	icmpTypeEchoRequest byte = 8
	// ifNameSize matches Linux IFNAMSIZ (16 bytes).
	ifNameSize = 16
)

// DefaultEgressDenyCIDRs blocks sandbox egress to private, loopback, link-local,
// and CGNAT address spaces over non-peer internet routes.
var DefaultEgressDenyCIDRs = []string{
	"169.254.0.0/16",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"127.0.0.0/8",
}

// NetworkPolicy describes per-network L3 policy on a Compute bridge.
type NetworkPolicy struct {
	BridgeName             string
	GatewayIP              string
	SubnetCIDR             string
	NATEnabled             bool
	Airgapped              bool
	AllowPeers             bool
	EgressFirewallDisabled bool
	BlockHostBridgePorts   *bool
}

// GuestRule describes a sandbox host-side interface (cmptap-* or cmpveth-*)
// for L2 anti-spoofing and optional per-port peer filtering in table bridge compute_l2.
type GuestRule struct {
	IfName         string
	IP             string
	MAC            string
	BridgeName     string
	RestrictPeers  bool
	AllowedPeerIfs []string
}

// FirewallConfig is the complete desired ruleset state for atomic nftables reconciliation.
type FirewallConfig struct {
	Networks         []NetworkPolicy
	Guests           []GuestRule
	EgressAllowCIDRs []string
	EgressDenyCIDRs  []string
	BlockedPublicIPs []string
	WGInterface      string
	TCPMSS           uint16
}

func (c FirewallConfig) effectiveEgressDenyCIDRs() []string {
	if len(c.EgressDenyCIDRs) > 0 {
		return c.EgressDenyCIDRs
	}
	return DefaultEgressDenyCIDRs
}

func (c FirewallConfig) effectiveWGInterface() string {
	if c.WGInterface != "" {
		return c.WGInterface
	}
	return WireGuardInterface
}

func (c FirewallConfig) effectiveTCPMSS() uint16 {
	if c.TCPMSS > 0 {
		return c.TCPMSS
	}
	return WireGuardTCPMSS
}

// Firewall manages kernel nftables tables (table inet compute + table bridge compute_l2).
type Firewall struct {
	conn *nftables.Conn
}

// NewFirewall opens a netlink connection to kernel nftables.
func NewFirewall() (*Firewall, error) {
	conn, err := nftables.New()
	if err != nil {
		return nil, fmt.Errorf("failed to open nftables netlink connection: %w", err)
	}
	return &Firewall{conn: conn}, nil
}

// ifNameExactExprs appends expressions matching exact interface name (iifname or oifname).
func ifNameExactExprs(key expr.MetaKey, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(name + "\x00")},
	}
}

// ifNameNotExactExprs appends expressions matching interface name != name.
func ifNameNotExactExprs(key expr.MetaKey, name string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: []byte(name + "\x00")},
	}
}

// ifNamePrefixExprs appends expressions matching interface name prefix (e.g. "cmpbr-").
func ifNamePrefixExprs(key expr.MetaKey, prefix string) []expr.Any {
	mask := make([]byte, ifNameSize)
	data := make([]byte, ifNameSize)
	for i := 0; i < len(prefix) && i < ifNameSize; i++ {
		mask[i] = 0xff
		data[i] = prefix[i]
	}
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            ifNameSize,
			Mask:           mask,
			Xor:            make([]byte, ifNameSize),
		},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: data},
	}
}

func ipSrcCIDRExprs(cidr string) ([]expr.Any, bool) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, false
	}
	ip4 := ipNet.IP.To4()
	if ip4 == nil || len(ipNet.Mask) != 4 {
		return nil, false
	}
	masked := make([]byte, 4)
	for i := 0; i < 4; i++ {
		masked[i] = ip4[i] & ipNet.Mask[i]
	}
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           []byte(ipNet.Mask),
			Xor:            make([]byte, 4),
		},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: masked},
	}, true
}

func ctStateEstablishedRelatedExprs() []expr.Any {
	mask := binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED)
	zero := binaryutil.NativeEndian.PutUint32(0)
	return []expr.Any{
		&expr.Ct{Register: 1, SourceRegister: false, Key: expr.CtKeySTATE},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           mask,
			Xor:            zero,
		},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: zero},
	}
}

func ipDestCIDRExprs(cidr string) ([]expr.Any, bool) {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, false
	}
	ip4 := ipNet.IP.To4()
	if ip4 == nil || len(ipNet.Mask) != 4 {
		return nil, false
	}
	masked := make([]byte, 4)
	for i := 0; i < 4; i++ {
		masked[i] = ip4[i] & ipNet.Mask[i]
	}
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           []byte(ipNet.Mask),
			Xor:            make([]byte, 4),
		},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: masked},
	}, true
}

func tcpMSSClampRule(table *nftables.Table, chain *nftables.Chain, dirKey expr.MetaKey, wgIface string, mss uint16) *nftables.Rule {
	mssBytes := binaryutil.BigEndian.PutUint16(mss)
	exprs := append([]expr.Any{}, ifNameExactExprs(dirKey, wgIface)...)
	exprs = append(exprs,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
		// TCP flags byte is at transport header offset 13; check SYN bit.
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 13, Len: 1},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            1,
			Mask:           []byte{tcpFlagSYN},
			Xor:            []byte{0x00},
		},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{tcpFlagSYN}},
		// Read TCP option MAXSEG (kind 2, offset 2, len 2) into reg 1.
		&expr.Exthdr{
			DestRegister: 1,
			Type:         tcpOptMaxSeg,
			Offset:       2,
			Len:          2,
			Op:           expr.ExthdrOpTcpopt,
		},
		&expr.Cmp{Op: expr.CmpOpGt, Register: 1, Data: mssBytes},
		// Rewrite TCP MAXSEG option to mss.
		&expr.Immediate{Register: 1, Data: mssBytes},
		&expr.Exthdr{
			SourceRegister: 1,
			Type:           tcpOptMaxSeg,
			Offset:         2,
			Len:            2,
			Op:             expr.ExthdrOpTcpopt,
		},
	)
	return &nftables.Rule{
		Table: table,
		Chain: chain,
		Exprs: exprs,
	}
}

// BuildInetForwardRules builds the complete forward chain rules for table inet compute:
//  1. Hairpin drop on cmpbr-iso (closes L3 hairpin bypass).
//  2. Per-network airgap drops (iifname <br> oifname != <br> drop, and symmetric inbound).
//  3. TCP MSS clamp (default 1380) for WireGuard cross-node transit (wg-compute).
//  4. Intra-bridge and WireGuard peer accepts for non-airgapped named cmpbr-<hex> bridges.
//  5. Strict inter-network isolation catch-all (iifname "cmpbr-*" oifname "cmpbr-*" drop).
//  6. Default egress deny CIDRs for outbound internet traffic from cmpbr-*.
func BuildInetForwardRules(table *nftables.Table, chain *nftables.Chain, cfg FirewallConfig) []*nftables.Rule {
	var rules []*nftables.Rule
	wgIface := cfg.effectiveWGInterface()
	mss := cfg.effectiveTCPMSS()

	// 1. Close L3 hairpin bypass on isolated bridge.
	hairpinExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, IsolatedBridgeName)...)
	hairpinExprs = append(hairpinExprs, ifNameExactExprs(expr.MetaKeyOIFNAME, IsolatedBridgeName)...)
	hairpinExprs = append(hairpinExprs, &expr.Verdict{Kind: expr.VerdictDrop})
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: hairpinExprs})

	// 2. Per-network airgap rules (egress_mode: none).
	for _, nw := range cfg.Networks {
		if !nw.Airgapped || nw.BridgeName == "" {
			continue
		}
		outExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
		outExprs = append(outExprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
		outExprs = append(outExprs, &expr.Verdict{Kind: expr.VerdictDrop})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: outExprs})

		inExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
		inExprs = append(inExprs, ifNameNotExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
		inExprs = append(inExprs, &expr.Verdict{Kind: expr.VerdictDrop})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: inExprs})
	}

	// 3. Clamp TCP MSS before any WireGuard accept rules terminate evaluation.
	rules = append(rules,
		tcpMSSClampRule(table, chain, expr.MetaKeyOIFNAME, wgIface, mss),
		tcpMSSClampRule(table, chain, expr.MetaKeyIIFNAME, wgIface, mss),
	)

	// 4. Allow intra-bridge traffic on named cmpbr-<hex> bridges and WireGuard peer routes
	// for non-airgapped bridges. Note: cmpbr-iso never permits intra-bridge or WG peer transit.
	for _, nw := range cfg.Networks {
		if nw.BridgeName == "" || nw.BridgeName == IsolatedBridgeName || !nw.AllowPeers {
			continue
		}
		intraExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
		intraExprs = append(intraExprs, ifNameExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
		intraExprs = append(intraExprs, &expr.Verdict{Kind: expr.VerdictAccept})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: intraExprs})

		if !nw.Airgapped {
			wgOutExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
			wgOutExprs = append(wgOutExprs, ifNameExactExprs(expr.MetaKeyOIFNAME, wgIface)...)
			wgOutExprs = append(wgOutExprs, &expr.Verdict{Kind: expr.VerdictAccept})
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: wgOutExprs})

			wgInExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, wgIface)...)
			wgInExprs = append(wgInExprs, ifNameExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
			wgInExprs = append(wgInExprs, &expr.Verdict{Kind: expr.VerdictAccept})
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: wgInExprs})
		}
	}

	// 5. Strict inter-network isolation catch-all: any remaining cmpbr-* -> cmpbr-*
	// traffic is cross-bridge (or cmpbr-iso hairpin) and must be dropped.
	crossExprs := append([]expr.Any{}, ifNamePrefixExprs(expr.MetaKeyIIFNAME, BridgePrefix)...)
	crossExprs = append(crossExprs, ifNamePrefixExprs(expr.MetaKeyOIFNAME, BridgePrefix)...)
	crossExprs = append(crossExprs, &expr.Verdict{Kind: expr.VerdictDrop})
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: crossExprs})

	// 6. Default egress deny CIDRs for outbound internet traffic from cmpbr-*.
	for _, cidr := range cfg.EgressAllowCIDRs {
		cidrExprs, ok := ipDestCIDRExprs(cidr)
		if !ok {
			continue
		}
		exprs := append([]expr.Any{}, ifNamePrefixExprs(expr.MetaKeyIIFNAME, BridgePrefix)...)
		exprs = append(exprs, cidrExprs...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}
	for _, cidr := range cfg.effectiveEgressDenyCIDRs() {
		cidrExprs, ok := ipDestCIDRExprs(cidr)
		if !ok {
			continue
		}
		exprs := append([]expr.Any{}, ifNamePrefixExprs(expr.MetaKeyIIFNAME, BridgePrefix)...)
		exprs = append(exprs, cidrExprs...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}

	// 7. Custom (non-cmpbr-*) bridges managed by Compute (e.g. mft3br0, ce2ebr0).
	for _, nw := range cfg.Networks {
		if nw.BridgeName == "" || strings.HasPrefix(nw.BridgeName, BridgePrefix) {
			continue
		}
		// Allow established/related return traffic back onto the bridge.
		retExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
		retExprs = append(retExprs, ctStateEstablishedRelatedExprs()...)
		retExprs = append(retExprs, &expr.Verdict{Kind: expr.VerdictAccept})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: retExprs})

		// Per-VM public IP blocks (public_ip=false): drop off-bridge egress/ingress.
		for _, blocked := range cfg.BlockedPublicIPs {
			ip4 := net.ParseIP(strings.TrimSpace(blocked)).To4()
			if ip4 == nil {
				continue
			}
			outDrop := append([]expr.Any{}, ifNameNotExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
			outDrop = append(outDrop,
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictDrop},
			)
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: outDrop})

			inDrop := append([]expr.Any{}, ifNameNotExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
			inDrop = append(inDrop,
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ip4},
				&expr.Verdict{Kind: expr.VerdictDrop},
			)
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: inDrop})
		}

		if !nw.EgressFirewallDisabled && !nw.Airgapped {
			for _, cidr := range cfg.EgressAllowCIDRs {
				cidrExprs, ok := ipDestCIDRExprs(cidr)
				if !ok {
					continue
				}
				exprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
				exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
				exprs = append(exprs, cidrExprs...)
				exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})
				rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
			}
			for _, cidr := range cfg.effectiveEgressDenyCIDRs() {
				cidrExprs, ok := ipDestCIDRExprs(cidr)
				if !ok {
					continue
				}
				exprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
				exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
				exprs = append(exprs, cidrExprs...)
				exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})
				rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
			}
		}
	}

	return rules
}

// BuildInetInputRules builds the host input guard chain rules for table inet compute:
// from cmpbr-* bridges (and managed custom bridges), allow established/related replies,
// DHCP (UDP 67/68), DNS (UDP/TCP 53) to bridge gateway, and ICMP echo-request to bridge
// gateway; drop all other guest-to-host packets.
func BuildInetInputRules(table *nftables.Table, chain *nftables.Chain, cfg FirewallConfig) []*nftables.Rule {
	var rules []*nftables.Rule

	// Allow return traffic for host-initiated connections (e.g. host SSH/HTTP to guests).
	estExprs := append([]expr.Any{}, ctStateEstablishedRelatedExprs()...)
	estExprs = append(estExprs, &expr.Verdict{Kind: expr.VerdictAccept})
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: estExprs})

	// Allow DHCP client traffic (UDP dport 67/68) from cmpbr-*.
	for _, port := range []uint16{67, 68} {
		exprs := append([]expr.Any{}, ifNamePrefixExprs(expr.MetaKeyIIFNAME, BridgePrefix)...)
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}

	// Allow DNS (UDP/TCP 53) and ICMP echo-request ONLY to each bridge's gateway IP.
	for _, nw := range cfg.Networks {
		gw := net.ParseIP(nw.GatewayIP).To4()
		if nw.BridgeName == "" || gw == nil {
			continue
		}
		if !strings.HasPrefix(nw.BridgeName, BridgePrefix) {
			for _, port := range []uint16{67, 68} {
				exprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
				exprs = append(exprs,
					&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
					&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
					&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(port)},
					&expr.Verdict{Kind: expr.VerdictAccept},
				)
				rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
			}
		}
		for _, proto := range []byte{unix.IPPROTO_UDP, unix.IPPROTO_TCP} {
			exprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
			exprs = append(exprs,
				&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: gw},
				&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
				&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
				&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(53)},
				&expr.Verdict{Kind: expr.VerdictAccept},
			)
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
		}

		icmpExprs := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
		icmpExprs = append(icmpExprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: gw},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_ICMP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{icmpTypeEchoRequest}},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: icmpExprs})

		blockHost := nw.BlockHostBridgePorts == nil || *nw.BlockHostBridgePorts
		if !strings.HasPrefix(nw.BridgeName, BridgePrefix) && blockHost {
			customDrop := append([]expr.Any{}, ifNameExactExprs(expr.MetaKeyIIFNAME, nw.BridgeName)...)
			customDrop = append(customDrop, &expr.Verdict{Kind: expr.VerdictDrop})
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: customDrop})
		}
	}

	// Default drop all other guest-to-host packets from cmpbr-*.
	dropExprs := append([]expr.Any{}, ifNamePrefixExprs(expr.MetaKeyIIFNAME, BridgePrefix)...)
	dropExprs = append(dropExprs, &expr.Verdict{Kind: expr.VerdictDrop})
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: dropExprs})

	return rules
}

// BuildInetPostroutingRules builds NAT masquerade rules for networks with NATEnabled=true.
func BuildInetPostroutingRules(table *nftables.Table, chain *nftables.Chain, cfg FirewallConfig) []*nftables.Rule {
	var rules []*nftables.Rule
	for _, nw := range cfg.Networks {
		if !nw.NATEnabled || nw.Airgapped || nw.BridgeName == "" || nw.SubnetCIDR == "" {
			continue
		}
		srcExprs, ok := ipSrcCIDRExprs(nw.SubnetCIDR)
		if !ok {
			continue
		}
		exprs := append([]expr.Any{}, srcExprs...)
		exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, nw.BridgeName)...)
		exprs = append(exprs, &expr.Masq{})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: exprs})
	}
	return rules
}

// BuildBridgeL2PreroutingRules builds L2 anti-spoofing and EtherType allowlist rules
// for table bridge compute_l2 prerouting across unified guest interfaces (cmptap-*, cmpveth-*).
func BuildBridgeL2PreroutingRules(table *nftables.Table, chain *nftables.Chain, guests []GuestRule) ([]*nftables.Rule, error) {
	var rules []*nftables.Rule

	for _, g := range guests {
		guestRules, err := buildGuestAntiSpoofRules(table, chain, g.IfName, g.IP, g.MAC)
		if err != nil {
			return nil, err
		}
		rules = append(rules, guestRules...)
	}

	return rules, nil
}

func buildGuestAntiSpoofRules(table *nftables.Table, chain *nftables.Chain, ifName, assignedIP, assignedMAC string) ([]*nftables.Rule, error) {
	mac, err := net.ParseMAC(assignedMAC)
	if err != nil || len(mac) != 6 {
		return nil, fmt.Errorf("invalid MAC %q for %s", assignedMAC, ifName)
	}
	ip := net.ParseIP(assignedIP).To4()
	if ip == nil {
		return nil, fmt.Errorf("invalid IPv4 address %q for %s", assignedIP, ifName)
	}
	if ifName == "" {
		return nil, fmt.Errorf("guest interface name cannot be empty")
	}

	iif := ifNameExactExprs(expr.MetaKeyIIFNAME, ifName)
	var rules []*nftables.Rule

	// 1. Source MAC check: drop if ether saddr != guest MAC.
	r1 := append([]expr.Any{}, iif...)
	r1 = append(r1,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 6, Len: 6},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: mac},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r1})

	// 2. Explicitly drop IPv6 (0x86dd) frames.
	r2 := append([]expr.Any{}, iif...)
	r2 = append(r2,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(ethertypeIPv6)},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r2})

	// 3. EtherType allowlist: allow ONLY IPv4 (0x0800) and ARP (0x0806); drop all others.
	r3 := append([]expr.Any{}, iif...)
	r3 = append(r3,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r3})

	// 4. IPv4: drop rogue guest DHCP server packets (UDP sport 67).
	r4 := append([]expr.Any{}, iif...)
	r4 = append(r4,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 9, Len: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(67)},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r4})

	// 5. IPv4: exempt DHCP client discover/request (0.0.0.0 -> 255.255.255.255, UDP 68 -> 67).
	r5 := append([]expr.Any{}, iif...)
	r5 = append(r5,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0, 0, 0, 0}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{255, 255, 255, 255}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 9, Len: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(68)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(67)},
		&expr.Verdict{Kind: expr.VerdictAccept},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r5})

	// 6. IPv4: drop any other packet whose source IP != guest allocated IPv4.
	r6 := append([]expr.Any{}, iif...)
	r6 = append(r6,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ip},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r6})

	// 7. ARP: verify sender MAC (offset 8, len 6) == guest MAC.
	r7 := append([]expr.Any{}, iif...)
	r7 = append(r7,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 8, Len: 6},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: mac},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r7})

	// 8. ARP: verify sender IP (offset 14, len 4) == guest IPv4.
	r8 := append([]expr.Any{}, iif...)
	r8 = append(r8,
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 14, Len: 4},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ip},
		&expr.Verdict{Kind: expr.VerdictDrop},
	)
	rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: r8})

	return rules, nil
}

// BuildBridgeL2ForwardRules builds L2 peer-isolation rules in table bridge compute_l2 forward.
// For guests on a shared default bridge with RestrictPeers=true (e.g. account-mode VMs),
// only frames forwarded to AllowedPeerIfs are accepted; all other cross-port L2 frames
// from that guest are dropped, preventing cross-tenant L2 communication.
func BuildBridgeL2ForwardRules(table *nftables.Table, chain *nftables.Chain, guests []GuestRule) []*nftables.Rule {
	var rules []*nftables.Rule
	for _, g := range guests {
		if !g.RestrictPeers || g.IfName == "" {
			continue
		}
		iif := ifNameExactExprs(expr.MetaKeyIIFNAME, g.IfName)
		for _, peerIf := range g.AllowedPeerIfs {
			if peerIf == "" || peerIf == g.IfName {
				continue
			}
			allow := append([]expr.Any{}, iif...)
			allow = append(allow, ifNameExactExprs(expr.MetaKeyOIFNAME, peerIf)...)
			allow = append(allow, &expr.Verdict{Kind: expr.VerdictAccept})
			rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: allow})
		}
		drop := append([]expr.Any{}, iif...)
		drop = append(drop, &expr.Verdict{Kind: expr.VerdictDrop})
		rules = append(rules, &nftables.Rule{Table: table, Chain: chain, Exprs: drop})
	}
	return rules
}

// ApplyAtomic atomically replaces table inet compute and table bridge compute_l2
// in a single netlink transaction.
func (f *Firewall) ApplyAtomic(cfg FirewallConfig) error {
	tableInet := &nftables.Table{
		Family: nftables.TableFamilyINet,
		Name:   InetTableName,
	}
	tableBridge := &nftables.Table{
		Family: nftables.TableFamilyBridge,
		Name:   BridgeTableName,
	}

	// Build guest rules before mutating the connection batch so validation errors
	// leave the pending batch clean.
	bridgePrerouting := &nftables.Chain{
		Name:     "prerouting",
		Table:    tableBridge,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityFilter,
	}
	l2Rules, err := BuildBridgeL2PreroutingRules(tableBridge, bridgePrerouting, cfg.Guests)
	if err != nil {
		return err
	}

	// AddTable + DelTable + AddTable is an atomic idempotent table replace in nf_tables.
	f.conn.AddTable(tableInet)
	f.conn.DelTable(tableInet)
	f.conn.AddTable(tableInet)

	inetInput := f.conn.AddChain(&nftables.Chain{
		Name:     "input",
		Table:    tableInet,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
	})
	inetForward := f.conn.AddChain(&nftables.Chain{
		Name:     "forward",
		Table:    tableInet,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	})

	for _, r := range BuildInetInputRules(tableInet, inetInput, cfg) {
		f.conn.AddRule(r)
	}
	for _, r := range BuildInetForwardRules(tableInet, inetForward, cfg) {
		f.conn.AddRule(r)
	}

	natRules := BuildInetPostroutingRules(tableInet, nil, cfg)
	if len(natRules) > 0 {
		inetPostrouting := f.conn.AddChain(&nftables.Chain{
			Name:     "postrouting",
			Table:    tableInet,
			Type:     nftables.ChainTypeNAT,
			Hooknum:  nftables.ChainHookPostrouting,
			Priority: nftables.ChainPriorityNATSource,
		})
		for _, r := range natRules {
			r.Chain = inetPostrouting
			f.conn.AddRule(r)
		}
	}

	f.conn.AddTable(tableBridge)
	f.conn.DelTable(tableBridge)
	f.conn.AddTable(tableBridge)
	f.conn.AddChain(bridgePrerouting)

	for _, r := range l2Rules {
		f.conn.AddRule(r)
	}

	bridgeForward := &nftables.Chain{
		Name:     "forward",
		Table:    tableBridge,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	}
	l2ForwardRules := BuildBridgeL2ForwardRules(tableBridge, bridgeForward, cfg.Guests)
	if len(l2ForwardRules) > 0 {
		f.conn.AddChain(bridgeForward)
		for _, r := range l2ForwardRules {
			f.conn.AddRule(r)
		}
	}

	return f.conn.Flush()
}

// Probe verifies kernel nftables netlink support is available and usable.
func (f *Firewall) Probe() error {
	_, err := f.conn.ListTables()
	return err
}

// HasDropForwardPolicy reports whether another table (such as Docker's ip filter FORWARD)
// enforces a default DROP policy on the IPv4 forward hook.
func (f *Firewall) HasDropForwardPolicy() bool {
	chains, err := f.conn.ListChainsOfTableFamily(nftables.TableFamilyIPv4)
	if err != nil {
		return false
	}
	for _, ch := range chains {
		if ch == nil || ch.Table == nil || ch.Table.Name == InetTableName {
			continue
		}
		if ch.Hooknum != nil && *ch.Hooknum == *nftables.ChainHookForward &&
			ch.Policy != nil && *ch.Policy == nftables.ChainPolicyDrop {
			return true
		}
	}
	return false
}

// EnsureBaseChains provisions the compute inet table and standard filter chains.
func (f *Firewall) EnsureBaseChains() error {
	table := f.conn.AddTable(&nftables.Table{
		Family: nftables.TableFamilyINet,
		Name:   InetTableName,
	})
	f.conn.AddChain(&nftables.Chain{
		Name:     "input",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
	})
	f.conn.AddChain(&nftables.Chain{
		Name:     "forward",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	})
	return f.conn.Flush()
}

// ApplyAntiSpoofRules appends L2 anti-spoofing rules for a single guest interface
// to table bridge compute_l2 prerouting.
func (f *Firewall) ApplyAntiSpoofRules(ifName, assignedIP, assignedMAC string) error {
	table := &nftables.Table{
		Family: nftables.TableFamilyBridge,
		Name:   BridgeTableName,
	}
	chain := &nftables.Chain{
		Name:     "prerouting",
		Table:    table,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityFilter,
	}

	rules, err := buildGuestAntiSpoofRules(table, chain, ifName, assignedIP, assignedMAC)
	if err != nil {
		return err
	}

	f.conn.AddTable(table)
	f.conn.AddChain(chain)
	for _, r := range rules {
		f.conn.AddRule(r)
	}
	return f.conn.Flush()
}

// RemoveRulesForTAP removes all L2 anti-spoofing rules associated with ifName.
func (f *Firewall) RemoveRulesForTAP(ifName string) error {
	needle := []byte(ifName + "\x00")
	rawNeedle := []byte(ifName)

	tableBridge := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	chainPrerouting := &nftables.Chain{Name: "prerouting", Table: tableBridge}

	rules, err := f.conn.GetRules(tableBridge, chainPrerouting)
	if err == nil {
		for _, r := range rules {
			for _, e := range r.Exprs {
				if cmp, ok := e.(*expr.Cmp); ok && (bytes.Equal(cmp.Data, needle) || bytes.Equal(cmp.Data, rawNeedle)) {
					_ = f.conn.DelRule(r)
					break
				}
			}
		}
	}
	return f.conn.Flush()
}

// Flush removes both Compute nftables tables (inet compute and bridge compute_l2).
func (f *Firewall) Flush() error {
	tableBridge := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	tableInet := &nftables.Table{Family: nftables.TableFamilyINet, Name: InetTableName}
	f.conn.AddTable(tableBridge)
	f.conn.DelTable(tableBridge)
	f.conn.AddTable(tableInet)
	f.conn.DelTable(tableInet)
	return f.conn.Flush()
}

// TeardownLegacyBridgeRules removes legacy Compute iptables rules that reference
// bridgeName, Compute TAP interfaces (mftap-*, cmptap-*), or legacy Compute chains
// (COMPUTE_EGRESS, COMPUTE_HOST_IN, COMPUTE_ISO_*) from filter INPUT/FORWARD and
// nat POSTROUTING, then flushes and deletes all legacy Compute chains.
// Unrelated host rules (such as Docker or Tailscale) are preserved.
func TeardownLegacyBridgeRules(bridgeName string, runner func(name string, args ...string) ([]byte, error)) error {
	if runner == nil {
		runner = func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).CombinedOutput()
		}
	}

	bridgeName = strings.TrimSpace(bridgeName)

	type chainSpec struct {
		table string
		chain string
	}
	specs := []chainSpec{
		{table: "filter", chain: "INPUT"},
		{table: "filter", chain: "FORWARD"},
		{table: "nat", chain: "POSTROUTING"},
	}

	for _, spec := range specs {
		listArgs := []string{"-w", "-S", spec.chain}
		if spec.table != "filter" {
			listArgs = []string{"-w", "-t", spec.table, "-S", spec.chain}
		}
		out, err := runner("iptables", listArgs...)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "-A ") {
				continue
			}
			tokens := strings.Fields(line)
			if len(tokens) < 3 || tokens[1] != spec.chain {
				continue
			}
			if !shouldRemoveLegacyIptablesRule(spec.table, spec.chain, tokens, bridgeName) {
				continue
			}
			delArgs := make([]string, 0, len(tokens)+3)
			delArgs = append(delArgs, "-w")
			if spec.table != "filter" {
				delArgs = append(delArgs, "-t", spec.table)
			}
			delArgs = append(delArgs, "-D")
			delArgs = append(delArgs, tokens[1:]...)
			_, _ = runner("iptables", delArgs...)
		}
	}

	return TeardownLegacyRules(func(name string, args ...string) error {
		_, err := runner(name, args...)
		return err
	})
}

func shouldRemoveLegacyIptablesRule(table, chain string, tokens []string, bridgeName string) bool {
	hasBridgeIface := false
	hasComputeTAP := false
	hasLegacyChainJump := false
	hasMasquerade := false

	for i := 2; i < len(tokens); i++ {
		switch tokens[i] {
		case "-j":
			if i+1 < len(tokens) {
				target := tokens[i+1]
				switch target {
				case "COMPUTE_EGRESS", "COMPUTE_HOST_IN", "COMPUTE_ISO_FWD", "COMPUTE_ISO_IN", "COMPUTE_ISO_OUT":
					hasLegacyChainJump = true
				case "MASQUERADE":
					hasMasquerade = true
				}
				i++
			}
		case "-i", "-o":
			if i+1 < len(tokens) {
				iface := tokens[i+1]
				if bridgeName != "" && iface == bridgeName {
					hasBridgeIface = true
				}
				if strings.HasPrefix(iface, "mftap-") || strings.HasPrefix(iface, TAPPrefix) {
					hasComputeTAP = true
				}
				i++
			}
		}
	}

	if table == "nat" {
		return chain == "POSTROUTING" && hasMasquerade && hasBridgeIface
	}
	return hasLegacyChainJump || hasBridgeIface || hasComputeTAP
}

// TeardownLegacyRules removes legacy iptables/ebtables/arptables chains and jump rules
// (COMPUTE_EGRESS, COMPUTE_HOST_IN, COMPUTE_ISO_*) during cutover to atomic nftables.
// Missing binaries, chains, or rules are ignored so startup succeeds on clean hosts.
func TeardownLegacyRules(runner func(name string, args ...string) error) error {
	if runner == nil {
		runner = func(name string, args ...string) error {
			return exec.Command(name, args...).Run()
		}
	}

	commands := []struct {
		name string
		args []string
	}{
		// iptables: detach jumps, flush, and delete legacy chains
		{"iptables", []string{"-w", "-D", "FORWARD", "-j", "COMPUTE_EGRESS"}},
		{"iptables", []string{"-w", "-F", "COMPUTE_EGRESS"}},
		{"iptables", []string{"-w", "-X", "COMPUTE_EGRESS"}},
		{"iptables", []string{"-w", "-D", "INPUT", "-j", "COMPUTE_HOST_IN"}},
		{"iptables", []string{"-w", "-F", "COMPUTE_HOST_IN"}},
		{"iptables", []string{"-w", "-X", "COMPUTE_HOST_IN"}},
		{"iptables", []string{"-w", "-D", "FORWARD", "-j", "COMPUTE_ISO_FWD"}},
		{"iptables", []string{"-w", "-F", "COMPUTE_ISO_FWD"}},
		{"iptables", []string{"-w", "-X", "COMPUTE_ISO_FWD"}},
		{"iptables", []string{"-w", "-D", "INPUT", "-j", "COMPUTE_ISO_IN"}},
		{"iptables", []string{"-w", "-F", "COMPUTE_ISO_IN"}},
		{"iptables", []string{"-w", "-X", "COMPUTE_ISO_IN"}},
		{"iptables", []string{"-w", "-D", "OUTPUT", "-j", "COMPUTE_ISO_OUT"}},
		{"iptables", []string{"-w", "-F", "COMPUTE_ISO_OUT"}},
		{"iptables", []string{"-w", "-X", "COMPUTE_ISO_OUT"}},

		// ebtables: detach jumps, flush, and delete legacy isolation chains
		{"ebtables", []string{"-D", "FORWARD", "-j", "COMPUTE_ISO_FWD"}},
		{"ebtables", []string{"-F", "COMPUTE_ISO_FWD"}},
		{"ebtables", []string{"-X", "COMPUTE_ISO_FWD"}},
		{"ebtables", []string{"-D", "INPUT", "-j", "COMPUTE_ISO_IN"}},
		{"ebtables", []string{"-F", "COMPUTE_ISO_IN"}},
		{"ebtables", []string{"-X", "COMPUTE_ISO_IN"}},
		{"ebtables", []string{"-D", "OUTPUT", "-j", "COMPUTE_ISO_OUT"}},
		{"ebtables", []string{"-F", "COMPUTE_ISO_OUT"}},
		{"ebtables", []string{"-X", "COMPUTE_ISO_OUT"}},

		// arptables: detach jumps, flush, and delete legacy isolation chains
		{"arptables", []string{"-D", "FORWARD", "-j", "COMPUTE_ISO_FWD"}},
		{"arptables", []string{"-F", "COMPUTE_ISO_FWD"}},
		{"arptables", []string{"-X", "COMPUTE_ISO_FWD"}},
		{"arptables", []string{"-D", "INPUT", "-j", "COMPUTE_ISO_IN"}},
		{"arptables", []string{"-F", "COMPUTE_ISO_IN"}},
		{"arptables", []string{"-X", "COMPUTE_ISO_IN"}},
		{"arptables", []string{"-D", "OUTPUT", "-j", "COMPUTE_ISO_OUT"}},
		{"arptables", []string{"-F", "COMPUTE_ISO_OUT"}},
		{"arptables", []string{"-X", "COMPUTE_ISO_OUT"}},
	}

	for _, cmd := range commands {
		// Best-effort cleanup: ignore missing binaries, chains, or rules.
		_ = runner(cmd.name, cmd.args...)
	}

	return nil
}
