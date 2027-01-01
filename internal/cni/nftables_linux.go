//go:build linux

package cni

import (
	"fmt"
	"net"
	"strings"
	"sync"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const (
	ethertypeIPv6       uint16 = 0x86dd
	tcpFlagSYN          byte   = 0x02
	tcpOptMaxSeg        uint8  = 2
	icmpTypeEchoRequest byte   = 8
	ifNameSize                 = 16
	ctStatusDstNAT      uint32 = 0x20
)

type linuxFirewall struct {
	mu   sync.Mutex
	conn *nftables.Conn
}

func newPlatformFirewall() (Firewall, error) {
	conn, err := nftables.New()
	if err != nil {
		return nil, fmt.Errorf("cni: open nftables netlink connection: %w", err)
	}
	return &linuxFirewall{conn: conn}, nil
}

// Apply atomically replaces table inet compute_cni and table bridge compute_cni_l2
// in a single netlink transaction (conn.Flush()), never touching Docker, Tailscale,
// or any unrelated host nftables tables.
func (f *linuxFirewall) Apply(state PolicyState) error {
	rs, err := BuildRuleset(state)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	wgIface := state.effectiveWGInterface()

	tableInet := &nftables.Table{
		Family: nftables.TableFamilyINet,
		Name:   InetTableName,
	}
	tableBridge := &nftables.Table{
		Family: nftables.TableFamilyBridge,
		Name:   BridgeTableName,
	}

	// Compile all rules before mutating the netlink batch so any error leaves
	// the pending batch untouched.
	inetInputChain := &nftables.Chain{
		Name:     "input",
		Table:    tableInet,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookInput,
		Priority: nftables.ChainPriorityFilter,
	}
	inetForwardChain := &nftables.Chain{
		Name:     "forward",
		Table:    tableInet,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	}
	inetPreroutingChain := &nftables.Chain{
		Name:     "prerouting",
		Table:    tableInet,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityNATDest,
	}
	inetPostroutingChain := &nftables.Chain{
		Name:     "postrouting",
		Table:    tableInet,
		Type:     nftables.ChainTypeNAT,
		Hooknum:  nftables.ChainHookPostrouting,
		Priority: nftables.ChainPriorityNATSource,
	}
	bridgePreroutingChain := &nftables.Chain{
		Name:     "prerouting",
		Table:    tableBridge,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookPrerouting,
		Priority: nftables.ChainPriorityFilter,
	}
	bridgeForwardChain := &nftables.Chain{
		Name:     "forward",
		Table:    tableBridge,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: nftables.ChainPriorityFilter,
	}

	inputRules, err := compileRules(tableInet, inetInputChain, rs.InetInput, wgIface)
	if err != nil {
		return err
	}
	forwardRules, err := compileRules(tableInet, inetForwardChain, rs.InetForward, wgIface)
	if err != nil {
		return err
	}
	preroutingRules, err := compileRules(tableInet, inetPreroutingChain, rs.InetPrerouting, wgIface)
	if err != nil {
		return err
	}
	postroutingRules, err := compileRules(tableInet, inetPostroutingChain, rs.InetPostrouting, wgIface)
	if err != nil {
		return err
	}
	l2PreroutingRules, err := compileRules(tableBridge, bridgePreroutingChain, rs.L2Prerouting, wgIface)
	if err != nil {
		return err
	}
	l2ForwardRules, err := compileRules(tableBridge, bridgeForwardChain, rs.L2Forward, wgIface)
	if err != nil {
		return err
	}

	// Atomic idempotent table replacement: AddTable + DelTable + AddTable.
	f.conn.AddTable(tableInet)
	f.conn.DelTable(tableInet)
	f.conn.AddTable(tableInet)

	f.conn.AddChain(inetInputChain)
	for _, r := range inputRules {
		f.conn.AddRule(r)
	}

	f.conn.AddChain(inetForwardChain)
	for _, r := range forwardRules {
		f.conn.AddRule(r)
	}

	if len(preroutingRules) > 0 {
		f.conn.AddChain(inetPreroutingChain)
		for _, r := range preroutingRules {
			f.conn.AddRule(r)
		}
	}

	if len(postroutingRules) > 0 {
		f.conn.AddChain(inetPostroutingChain)
		for _, r := range postroutingRules {
			f.conn.AddRule(r)
		}
	}

	f.conn.AddTable(tableBridge)
	f.conn.DelTable(tableBridge)
	f.conn.AddTable(tableBridge)

	f.conn.AddChain(bridgePreroutingChain)
	for _, r := range l2PreroutingRules {
		f.conn.AddRule(r)
	}

	if len(l2ForwardRules) > 0 {
		f.conn.AddChain(bridgeForwardChain)
		for _, r := range l2ForwardRules {
			f.conn.AddRule(r)
		}
	}

	if err := f.conn.Flush(); err != nil {
		return fmt.Errorf("cni: atomic nftables flush: %w", err)
	}
	return nil
}

// FlushTable removes only table inet compute_cni and table bridge compute_cni_l2.
func (f *linuxFirewall) FlushTable() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	tableBridge := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	tableInet := &nftables.Table{Family: nftables.TableFamilyINet, Name: InetTableName}
	f.conn.AddTable(tableBridge)
	f.conn.DelTable(tableBridge)
	f.conn.AddTable(tableInet)
	f.conn.DelTable(tableInet)
	if err := f.conn.Flush(); err != nil {
		return fmt.Errorf("cni: flush nftables tables: %w", err)
	}
	return nil
}

func compileRules(table *nftables.Table, chain *nftables.Chain, specs []RuleSpec, wgIface string) ([]*nftables.Rule, error) {
	out := make([]*nftables.Rule, 0, len(specs))
	for _, sp := range specs {
		r, err := compileRule(table, chain, sp, wgIface)
		if err != nil {
			return nil, err
		}
		if r != nil {
			out = append(out, r)
		}
	}
	return out, nil
}

func compileRule(table *nftables.Table, chain *nftables.Chain, sp RuleSpec, wgIface string) (*nftables.Rule, error) {
	var exprs []expr.Any

	switch sp.Kind {
	case RuleKindL2AntiSpoofMAC:
		mac, err := net.ParseMAC(sp.SrcMAC)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("cni: invalid MAC %q", sp.SrcMAC)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 6, Len: 6},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: mac},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2DropIPv6:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(ethertypeIPv6)},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2EtherAllowlist:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2DropRogueDHCP:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 9, Len: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.SrcPort)},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2AllowDHCP:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{0, 0, 0, 0}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{255, 255, 255, 255}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 9, Len: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 0, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.SrcPort)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.DstPort)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)

	case RuleKindL2AntiSpoofIP:
		ip4 := net.ParseIP(sp.SrcIP).To4()
		if ip4 == nil {
			return nil, fmt.Errorf("cni: invalid IPv4 %q", sp.SrcIP)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ip4},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2AntiSpoofARPM:
		mac, err := net.ParseMAC(sp.SrcMAC)
		if err != nil || len(mac) != 6 {
			return nil, fmt.Errorf("cni: invalid ARP MAC %q", sp.SrcMAC)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 8, Len: 6},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: mac},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2AntiSpoofARPI:
		ip4 := net.ParseIP(sp.SrcIP).To4()
		if ip4 == nil {
			return nil, fmt.Errorf("cni: invalid ARP IPv4 %q", sp.SrcIP)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseLLHeader, Offset: 12, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 14, Len: 4},
			&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: ip4},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindL2PeerIsolated:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindInputEstRel, RuleKindForwardEstRel:
		exprs = append(exprs, ctStateEstablishedRelatedExprs()...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})

	case RuleKindInputDHCP:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_UDP}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.DstPort)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)

	case RuleKindInputGatewayDNS:
		gw := net.ParseIP(sp.DstIP).To4()
		if gw == nil {
			return nil, fmt.Errorf("cni: invalid gateway IP %q", sp.DstIP)
		}
		proto := l4ProtoByte(sp.Protocol)
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: gw},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.DstPort)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)

	case RuleKindInputICMP:
		gw := net.ParseIP(sp.DstIP).To4()
		if gw == nil {
			return nil, fmt.Errorf("cni: invalid ICMP gateway IP %q", sp.DstIP)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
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

	case RuleKindInputDropHost:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindInputDropWG:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		if sp.NotSrcCIDR != "" {
			cidrExprs, ok := ipCIDRExprsOp(sp.NotSrcCIDR, 12, expr.CmpOpNeq)
			if !ok {
				return nil, fmt.Errorf("cni: invalid WG input NotSrcCIDR %q", sp.NotSrcCIDR)
			}
			exprs = append(exprs, cidrExprs...)
		} else if sp.SrcCIDR != "" {
			cidrExprs, ok := ipSrcCIDRExprs(sp.SrcCIDR)
			if !ok {
				return nil, fmt.Errorf("cni: invalid WG input SrcCIDR %q", sp.SrcCIDR)
			}
			exprs = append(exprs, cidrExprs...)
		}
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindForwardMSSClamp:
		dirKey := expr.MetaKeyOIFNAME
		iface := sp.OutIface
		if sp.InIface != "" {
			dirKey = expr.MetaKeyIIFNAME
			iface = sp.InIface
		}
		return tcpMSSClampRule(table, chain, dirKey, iface, sp.MSS), nil

	case RuleKindForwardDNATAllow:
		dstIP := net.ParseIP(sp.DstIP).To4()
		if dstIP == nil {
			return nil, fmt.Errorf("cni: invalid DNAT forward dst IP %q", sp.DstIP)
		}
		proto := l4ProtoByte(sp.Protocol)
		if sp.InIface != "" {
			exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		}
		if sp.NotInIface != "" {
			exprs = append(exprs, ifNameNotExprs(expr.MetaKeyIIFNAME, sp.NotInIface)...)
		}
		if sp.MatchCTDNAT {
			exprs = append(exprs, ctStatusDNATExprs()...)
		}
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 16, Len: 4},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: dstIP},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.DstPort)},
			&expr.Verdict{Kind: expr.VerdictAccept},
		)

	case RuleKindForwardPeerIsolated, RuleKindForwardCrossBrDrop, RuleKindForwardWGDrop:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, ifNameExprs(expr.MetaKeyOIFNAME, sp.OutIface)...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindForwardIPv6Drop:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV6}},
			&expr.Verdict{Kind: expr.VerdictDrop},
		)

	case RuleKindForwardPeerShared, RuleKindForwardWGOverlay:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, ifNameExprs(expr.MetaKeyOIFNAME, sp.OutIface)...)
		if sp.SrcCIDR != "" {
			srcExprs, ok := ipSrcCIDRExprs(sp.SrcCIDR)
			if !ok {
				return nil, fmt.Errorf("cni: invalid source CIDR %q", sp.SrcCIDR)
			}
			exprs = append(exprs, srcExprs...)
		}
		if sp.DstCIDR != "" {
			cidrExprs, ok := ipDestCIDRExprs(sp.DstCIDR)
			if !ok {
				return nil, fmt.Errorf("cni: invalid destination CIDR %q", sp.DstCIDR)
			}
			exprs = append(exprs, cidrExprs...)
		}
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})

	case RuleKindForwardAllowCIDR:
		cidrExprs, ok := ipDestCIDRExprs(sp.DstCIDR)
		if !ok {
			return nil, fmt.Errorf("cni: invalid allow CIDR %q", sp.DstCIDR)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, cidrExprs...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictAccept})

	case RuleKindForwardIMDSDrop, RuleKindForwardRFC1918Drop, RuleKindForwardLoopbackDrop:
		cidrExprs, ok := ipDestCIDRExprs(sp.DstCIDR)
		if !ok {
			return nil, fmt.Errorf("cni: invalid deny CIDR %q", sp.DstCIDR)
		}
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		exprs = append(exprs, cidrExprs...)
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindForwardNoInternet:
		exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		if sp.NotOutIface != "" {
			exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, sp.NotOutIface)...)
		}
		exprs = append(exprs, &expr.Verdict{Kind: expr.VerdictDrop})

	case RuleKindNATDNAT:
		targetIP := net.ParseIP(sp.TargetIP).To4()
		if targetIP == nil {
			return nil, fmt.Errorf("cni: invalid DNAT target IP %q", sp.TargetIP)
		}
		proto := l4ProtoByte(sp.Protocol)
		if sp.InIface != "" {
			exprs = append(exprs, ifNameExprs(expr.MetaKeyIIFNAME, sp.InIface)...)
		}
		if sp.NotInIface != "" {
			exprs = append(exprs, ifNameNotExprs(expr.MetaKeyIIFNAME, sp.NotInIface)...)
		}
		if sp.MatchLocalDst {
			exprs = append(exprs,
				&expr.Fib{
					Register:       1,
					FlagDADDR:      true,
					ResultADDRTYPE: true,
				},
				&expr.Cmp{
					Op:       expr.CmpOpEq,
					Register: 1,
					Data:     binaryutil.NativeEndian.PutUint32(unix.RTN_LOCAL),
				},
			)
		}
		exprs = append(exprs,
			&expr.Meta{Key: expr.MetaKeyNFPROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.NFPROTO_IPV4}},
			&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{proto}},
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 2, Len: 2},
			&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.BigEndian.PutUint16(sp.DstPort)},
			&expr.Immediate{Register: 1, Data: targetIP},
			&expr.Immediate{Register: 2, Data: binaryutil.BigEndian.PutUint16(sp.TargetPort)},
			&expr.NAT{
				Type:        expr.NATTypeDestNAT,
				Family:      unix.NFPROTO_IPV4,
				RegAddrMin:  1,
				RegProtoMin: 2,
			},
		)

	case RuleKindNATMasquerade:
		srcExprs, ok := ipSrcCIDRExprs(sp.SrcCIDR)
		if !ok {
			return nil, fmt.Errorf("cni: invalid masquerade source CIDR %q", sp.SrcCIDR)
		}
		exprs = append(exprs, srcExprs...)
		if sp.OutIface != "" {
			exprs = append(exprs, ifNameExprs(expr.MetaKeyOIFNAME, sp.OutIface)...)
		} else {
			if sp.NotOutIface != "" {
				exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, sp.NotOutIface)...)
			}
			if wgIface != "" {
				exprs = append(exprs, ifNameNotExactExprs(expr.MetaKeyOIFNAME, wgIface)...)
			}
		}
		exprs = append(exprs, &expr.Masq{})

	default:
		return nil, fmt.Errorf("cni: unsupported rule kind %q", sp.Kind)
	}

	return &nftables.Rule{Table: table, Chain: chain, Exprs: exprs}, nil
}

func l4ProtoByte(proto string) byte {
	if strings.EqualFold(proto, "udp") {
		return unix.IPPROTO_UDP
	}
	return unix.IPPROTO_TCP
}

func ifNameExprs(key expr.MetaKey, name string) []expr.Any {
	if strings.HasSuffix(name, "*") {
		return ifNamePrefixExprsOp(key, strings.TrimSuffix(name, "*"), expr.CmpOpEq)
	}
	if len(name) > MaxIfNameLen {
		name = name[:MaxIfNameLen]
	}
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte(name + "\x00")},
	}
}

func ifNameNotExprs(key expr.MetaKey, name string) []expr.Any {
	if strings.HasSuffix(name, "*") {
		return ifNamePrefixExprsOp(key, strings.TrimSuffix(name, "*"), expr.CmpOpNeq)
	}
	return ifNameNotExactExprs(key, name)
}

func ifNameNotExactExprs(key expr.MetaKey, name string) []expr.Any {
	if len(name) > MaxIfNameLen {
		name = name[:MaxIfNameLen]
	}
	return []expr.Any{
		&expr.Meta{Key: key, Register: 1},
		&expr.Cmp{Op: expr.CmpOpNeq, Register: 1, Data: []byte(name + "\x00")},
	}
}

func ifNamePrefixExprsOp(key expr.MetaKey, prefix string, op expr.CmpOp) []expr.Any {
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
		&expr.Cmp{Op: op, Register: 1, Data: data},
	}
}

func ctStatusDNATExprs() []expr.Any {
	mask := binaryutil.NativeEndian.PutUint32(ctStatusDstNAT)
	zero := binaryutil.NativeEndian.PutUint32(0)
	return []expr.Any{
		&expr.Ct{Register: 1, SourceRegister: false, Key: expr.CtKeySTATUS},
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

func ipSrcCIDRExprs(cidr string) ([]expr.Any, bool) {
	return ipCIDRExprs(cidr, 12)
}

func ipDestCIDRExprs(cidr string) ([]expr.Any, bool) {
	return ipCIDRExprs(cidr, 16)
}

func ipCIDRExprs(cidr string, offset uint32) ([]expr.Any, bool) {
	return ipCIDRExprsOp(cidr, offset, expr.CmpOpEq)
}

func ipCIDRExprsOp(cidr string, offset uint32, op expr.CmpOp) ([]expr.Any, bool) {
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
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            4,
			Mask:           []byte(ipNet.Mask),
			Xor:            make([]byte, 4),
		},
		&expr.Cmp{Op: op, Register: 1, Data: masked},
	}, true
}

func tcpMSSClampRule(table *nftables.Table, chain *nftables.Chain, dirKey expr.MetaKey, wgIface string, mss uint16) *nftables.Rule {
	mssBytes := binaryutil.BigEndian.PutUint16(mss)
	exprs := append([]expr.Any{}, ifNameExprs(dirKey, wgIface)...)
	exprs = append(exprs,
		&expr.Meta{Key: expr.MetaKeyL4PROTO, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{unix.IPPROTO_TCP}},
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseTransportHeader, Offset: 13, Len: 1},
		&expr.Bitwise{
			SourceRegister: 1,
			DestRegister:   1,
			Len:            1,
			Mask:           []byte{tcpFlagSYN},
			Xor:            []byte{0x00},
		},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: []byte{tcpFlagSYN}},
		&expr.Exthdr{
			DestRegister: 1,
			Type:         tcpOptMaxSeg,
			Offset:       2,
			Len:          2,
			Op:           expr.ExthdrOpTcpopt,
		},
		&expr.Cmp{Op: expr.CmpOpGt, Register: 1, Data: mssBytes},
		&expr.Immediate{Register: 1, Data: mssBytes},
		&expr.Exthdr{
			SourceRegister: 1,
			Type:           tcpOptMaxSeg,
			Offset:         2,
			Len:            2,
			Op:             expr.ExthdrOpTcpopt,
		},
	)
	return &nftables.Rule{Table: table, Chain: chain, Exprs: exprs}
}
