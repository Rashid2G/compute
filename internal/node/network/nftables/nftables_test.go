package nftables

import (
	"bytes"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

func hasVerdict(r *nftables.Rule, kind expr.VerdictKind) bool {
	for _, e := range r.Exprs {
		if v, ok := e.(*expr.Verdict); ok && v.Kind == kind {
			return true
		}
	}
	return false
}

func hasMetaCmp(r *nftables.Rule, key expr.MetaKey, op expr.CmpOp, want []byte) bool {
	for i := 0; i+1 < len(r.Exprs); i++ {
		m, okM := r.Exprs[i].(*expr.Meta)
		c, okC := r.Exprs[i+1].(*expr.Cmp)
		if okM && okC && m.Key == key && c.Op == op && bytes.Equal(c.Data, want) {
			return true
		}
	}
	return false
}

func hasMetaPrefixCmp(r *nftables.Rule, key expr.MetaKey, prefix string) bool {
	wantData := make([]byte, ifNameSize)
	wantMask := make([]byte, ifNameSize)
	for i := 0; i < len(prefix) && i < ifNameSize; i++ {
		wantData[i] = prefix[i]
		wantMask[i] = 0xff
	}
	for i := 0; i+2 < len(r.Exprs); i++ {
		m, okM := r.Exprs[i].(*expr.Meta)
		b, okB := r.Exprs[i+1].(*expr.Bitwise)
		c, okC := r.Exprs[i+2].(*expr.Cmp)
		if okM && okB && okC && m.Key == key &&
			bytes.Equal(b.Mask, wantMask) && c.Op == expr.CmpOpEq && bytes.Equal(c.Data, wantData) {
			return true
		}
	}
	return false
}

func hasPayloadCmp(r *nftables.Rule, base expr.PayloadBase, offset, length uint32, op expr.CmpOp, want []byte) bool {
	for i := 0; i+1 < len(r.Exprs); i++ {
		p, okP := r.Exprs[i].(*expr.Payload)
		c, okC := r.Exprs[i+1].(*expr.Cmp)
		if okP && okC && p.Base == base && p.Offset == offset && p.Len == length && c.Op == op && bytes.Equal(c.Data, want) {
			return true
		}
	}
	return false
}

func hasPayloadCIDRCmp(r *nftables.Rule, offset uint32, cidr string) bool {
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return false
	}
	ip4 := ipNet.IP.To4()
	masked := make([]byte, 4)
	for i := 0; i < 4; i++ {
		masked[i] = ip4[i] & ipNet.Mask[i]
	}
	for i := 0; i+2 < len(r.Exprs); i++ {
		p, okP := r.Exprs[i].(*expr.Payload)
		b, okB := r.Exprs[i+1].(*expr.Bitwise)
		c, okC := r.Exprs[i+2].(*expr.Cmp)
		if okP && okB && okC &&
			p.Base == expr.PayloadBaseNetworkHeader && p.Offset == offset && p.Len == 4 &&
			bytes.Equal(b.Mask, ipNet.Mask) && c.Op == expr.CmpOpEq && bytes.Equal(c.Data, masked) {
			return true
		}
	}
	return false
}

func TestBuildBridgeL2PreroutingRules_AntiSpoofAndEtherType(t *testing.T) {
	table := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	chain := &nftables.Chain{Name: "prerouting", Table: table}
	guests := []GuestRule{
		{IfName: "cmptap-a1b2c3d4", IP: "10.64.1.2", MAC: "06:00:ac:10:00:02", BridgeName: "cmpbr-001000"},
		{IfName: "cmpveth-1234567", IP: "10.64.1.3", MAC: "06:00:ac:10:00:03", BridgeName: "cmpbr-001000"},
	}

	rules, err := BuildBridgeL2PreroutingRules(table, chain, guests)
	if err != nil {
		t.Fatalf("BuildBridgeL2PreroutingRules failed: %v", err)
	}
	// 8 rules per guest interface.
	if len(rules) != 16 {
		t.Fatalf("expected 16 rules (8 per guest), got %d", len(rules))
	}

	for gIdx, g := range guests {
		base := gIdx * 8
		mac, _ := net.ParseMAC(g.MAC)
		ip := net.ParseIP(g.IP).To4()
		iif := []byte(g.IfName + "\x00")

		// Rule 0: source MAC != guest MAC -> drop
		r0 := rules[base+0]
		if !hasMetaCmp(r0, expr.MetaKeyIIFNAME, expr.CmpOpEq, iif) ||
			!hasPayloadCmp(r0, expr.PayloadBaseLLHeader, 6, 6, expr.CmpOpNeq, mac) ||
			!hasVerdict(r0, expr.VerdictDrop) {
			t.Errorf("[%s] rule 0 (src MAC check) mismatch", g.IfName)
		}

		// Rule 1: explicit IPv6 (0x86dd) drop
		r1 := rules[base+1]
		if !hasPayloadCmp(r1, expr.PayloadBaseLLHeader, 12, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(0x86dd)) ||
			!hasVerdict(r1, expr.VerdictDrop) {
			t.Errorf("[%s] rule 1 (IPv6 0x86dd drop) mismatch", g.IfName)
		}

		// Rule 2: EtherType allowlist (!= 0x0800 && != 0x0806 -> drop)
		r2 := rules[base+2]
		var hasNotIPv4, hasNotARP bool
		for _, e := range r2.Exprs {
			if c, ok := e.(*expr.Cmp); ok && c.Op == expr.CmpOpNeq {
				if bytes.Equal(c.Data, binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)) {
					hasNotIPv4 = true
				}
				if bytes.Equal(c.Data, binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)) {
					hasNotARP = true
				}
			}
		}
		if !hasNotIPv4 || !hasNotARP || !hasVerdict(r2, expr.VerdictDrop) {
			t.Errorf("[%s] rule 2 (EtherType allowlist) mismatch: !ipv4=%v !arp=%v", g.IfName, hasNotIPv4, hasNotARP)
		}

		// Rule 3: rogue DHCP server UDP sport 67 -> drop (must check EtherType 0x0800!)
		r3 := rules[base+3]
		if !hasPayloadCmp(r3, expr.PayloadBaseLLHeader, 12, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)) ||
			!hasPayloadCmp(r3, expr.PayloadBaseNetworkHeader, 9, 1, expr.CmpOpEq, []byte{unix.IPPROTO_UDP}) ||
			!hasPayloadCmp(r3, expr.PayloadBaseTransportHeader, 0, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(67)) ||
			!hasVerdict(r3, expr.VerdictDrop) {
			t.Errorf("[%s] rule 3 (rogue DHCP sport 67 drop) mismatch", g.IfName)
		}

		// Rule 4: DHCP client exemption (0.0.0.0 -> 255.255.255.255, UDP 68 -> 67) -> accept
		r4 := rules[base+4]
		if !hasPayloadCmp(r4, expr.PayloadBaseNetworkHeader, 12, 4, expr.CmpOpEq, []byte{0, 0, 0, 0}) ||
			!hasPayloadCmp(r4, expr.PayloadBaseNetworkHeader, 16, 4, expr.CmpOpEq, []byte{255, 255, 255, 255}) ||
			!hasPayloadCmp(r4, expr.PayloadBaseTransportHeader, 0, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(68)) ||
			!hasPayloadCmp(r4, expr.PayloadBaseTransportHeader, 2, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(67)) ||
			!hasVerdict(r4, expr.VerdictAccept) {
			t.Errorf("[%s] rule 4 (DHCP 0.0.0.0 client exemption) mismatch", g.IfName)
		}

		// Rule 5: IPv4 src IP != guest IP -> drop
		r5 := rules[base+5]
		if !hasPayloadCmp(r5, expr.PayloadBaseLLHeader, 12, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(unix.ETH_P_IP)) ||
			!hasPayloadCmp(r5, expr.PayloadBaseNetworkHeader, 12, 4, expr.CmpOpNeq, ip) ||
			!hasVerdict(r5, expr.VerdictDrop) {
			t.Errorf("[%s] rule 5 (IPv4 src IP anti-spoof) mismatch", g.IfName)
		}

		// Rule 6: ARP sender MAC (offset 8, len 6) != guest MAC -> drop
		r6 := rules[base+6]
		if !hasPayloadCmp(r6, expr.PayloadBaseLLHeader, 12, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)) ||
			!hasPayloadCmp(r6, expr.PayloadBaseNetworkHeader, 8, 6, expr.CmpOpNeq, mac) ||
			!hasVerdict(r6, expr.VerdictDrop) {
			t.Errorf("[%s] rule 6 (ARP sender MAC offset 8 len 6) mismatch", g.IfName)
		}

		// Rule 7: ARP sender IP (offset 14, len 4) != guest IP -> drop
		r7 := rules[base+7]
		if !hasPayloadCmp(r7, expr.PayloadBaseLLHeader, 12, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(unix.ETH_P_ARP)) ||
			!hasPayloadCmp(r7, expr.PayloadBaseNetworkHeader, 14, 4, expr.CmpOpNeq, ip) ||
			!hasVerdict(r7, expr.VerdictDrop) {
			t.Errorf("[%s] rule 7 (ARP sender IP offset 14 len 4) mismatch", g.IfName)
		}
	}
}

func TestBuildInetForwardRules(t *testing.T) {
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: InetTableName}
	chain := &nftables.Chain{Name: "forward", Table: table}
	cfg := FirewallConfig{
		Networks: []NetworkPolicy{
			{BridgeName: IsolatedBridgeName, GatewayIP: "10.64.0.1", AllowPeers: false},
			{BridgeName: "cmpbr-001000", GatewayIP: "10.64.1.1", AllowPeers: true, Airgapped: false},
			{BridgeName: "cmpbr-002000", GatewayIP: "10.64.2.1", AllowPeers: true, Airgapped: true},
		},
	}

	rules := BuildInetForwardRules(table, chain, cfg)

	var (
		hasHairpinDrop    bool
		hasCrossBridgeDrp bool
		hasAirgapOutDrop  bool
		hasAirgapInDrop   bool
		hasIntraNamed     bool
		hasWGOutAccept    bool
		hasWGInAccept     bool
		hasMSSClampOut    bool
		hasMSSClampIn     bool
		mssOutIdx         = -1
		wgAcceptIdx       = -1
	)
	deniedFound := make(map[string]bool)

	for i, r := range rules {
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-iso\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("cmpbr-iso\x00")) &&
			hasVerdict(r, expr.VerdictDrop) {
			hasHairpinDrop = true
		}
		if hasMetaPrefixCmp(r, expr.MetaKeyIIFNAME, BridgePrefix) &&
			hasMetaPrefixCmp(r, expr.MetaKeyOIFNAME, BridgePrefix) &&
			hasVerdict(r, expr.VerdictDrop) {
			hasCrossBridgeDrp = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-002000\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpNeq, []byte("cmpbr-002000\x00")) &&
			hasVerdict(r, expr.VerdictDrop) {
			hasAirgapOutDrop = true
		}
		if hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("cmpbr-002000\x00")) &&
			hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpNeq, []byte("cmpbr-002000\x00")) &&
			hasVerdict(r, expr.VerdictDrop) {
			hasAirgapInDrop = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasIntraNamed = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("wg-compute\x00")) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasWGOutAccept = true
			if wgAcceptIdx == -1 {
				wgAcceptIdx = i
			}
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("wg-compute\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasWGInAccept = true
		}
		// Check airgapped bridge is NEVER granted wg-compute accept.
		if (hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-002000\x00")) &&
			hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("wg-compute\x00"))) ||
			(hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-iso\x00")) &&
				hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("wg-compute\x00"))) {
			t.Errorf("unexpected wg-compute rule for airgapped or isolated bridge at index %d", i)
		}

		// TCP MSS clamp 1380 check.
		var hasExthdrRead, hasExthdrWrite, hasMSS1380 bool
		for _, e := range r.Exprs {
			if ex, ok := e.(*expr.Exthdr); ok && ex.Op == expr.ExthdrOpTcpopt && ex.Type == 2 && ex.Offset == 2 && ex.Len == 2 {
				if ex.DestRegister != 0 {
					hasExthdrRead = true
				}
				if ex.SourceRegister != 0 {
					hasExthdrWrite = true
				}
			}
			if imm, ok := e.(*expr.Immediate); ok && bytes.Equal(imm.Data, binaryutil.BigEndian.PutUint16(1380)) {
				hasMSS1380 = true
			}
		}
		if hasExthdrRead && hasExthdrWrite && hasMSS1380 {
			if hasMetaCmp(r, expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("wg-compute\x00")) {
				hasMSSClampOut = true
				mssOutIdx = i
			}
			if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("wg-compute\x00")) {
				hasMSSClampIn = true
			}
		}

		for _, cidr := range DefaultEgressDenyCIDRs {
			if hasMetaPrefixCmp(r, expr.MetaKeyIIFNAME, BridgePrefix) &&
				hasPayloadCIDRCmp(r, 16, cidr) &&
				hasVerdict(r, expr.VerdictDrop) {
				deniedFound[cidr] = true
			}
		}
	}

	if !hasHairpinDrop {
		t.Error("missing cmpbr-iso hairpin drop rule")
	}
	if !hasCrossBridgeDrp {
		t.Error("missing cross-bridge cmpbr-* drop rule")
	}
	if !hasAirgapOutDrop || !hasAirgapInDrop {
		t.Errorf("missing airgap drop rules: out=%v in=%v", hasAirgapOutDrop, hasAirgapInDrop)
	}
	if !hasIntraNamed {
		t.Error("missing intra-bridge accept rule for cmpbr-001000")
	}
	if !hasWGOutAccept || !hasWGInAccept {
		t.Errorf("missing wg-compute accept rules: out=%v in=%v", hasWGOutAccept, hasWGInAccept)
	}
	if !hasMSSClampOut || !hasMSSClampIn {
		t.Errorf("missing TCP MSS 1380 clamp rules: out=%v in=%v", hasMSSClampOut, hasMSSClampIn)
	}
	if mssOutIdx == -1 || wgAcceptIdx == -1 || mssOutIdx >= wgAcceptIdx {
		t.Errorf("TCP MSS clamp (idx %d) must precede wg-compute accept (idx %d)", mssOutIdx, wgAcceptIdx)
	}
	for _, cidr := range DefaultEgressDenyCIDRs {
		if !deniedFound[cidr] {
			t.Errorf("missing default egress deny rule for %s", cidr)
		}
	}
}

func TestBuildInetInputRules_HostGuard(t *testing.T) {
	table := &nftables.Table{Family: nftables.TableFamilyINet, Name: InetTableName}
	chain := &nftables.Chain{Name: "input", Table: table}
	cfg := FirewallConfig{
		Networks: []NetworkPolicy{
			{BridgeName: "cmpbr-001000", GatewayIP: "10.64.1.1"},
		},
	}

	rules := BuildInetInputRules(table, chain, cfg)
	gw := net.ParseIP("10.64.1.1").To4()

	var hasDHCP67, hasDHCP68, hasDNSUDP, hasDNSTCP, hasICMP, hasDefaultDrop bool
	for _, r := range rules {
		if hasMetaPrefixCmp(r, expr.MetaKeyIIFNAME, BridgePrefix) &&
			hasPayloadCmp(r, expr.PayloadBaseTransportHeader, 2, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(67)) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasDHCP67 = true
		}
		if hasMetaPrefixCmp(r, expr.MetaKeyIIFNAME, BridgePrefix) &&
			hasPayloadCmp(r, expr.PayloadBaseTransportHeader, 2, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(68)) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasDHCP68 = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasPayloadCmp(r, expr.PayloadBaseNetworkHeader, 16, 4, expr.CmpOpEq, gw) &&
			hasMetaCmp(r, expr.MetaKeyL4PROTO, expr.CmpOpEq, []byte{unix.IPPROTO_UDP}) &&
			hasPayloadCmp(r, expr.PayloadBaseTransportHeader, 2, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(53)) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasDNSUDP = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasPayloadCmp(r, expr.PayloadBaseNetworkHeader, 16, 4, expr.CmpOpEq, gw) &&
			hasMetaCmp(r, expr.MetaKeyL4PROTO, expr.CmpOpEq, []byte{unix.IPPROTO_TCP}) &&
			hasPayloadCmp(r, expr.PayloadBaseTransportHeader, 2, 2, expr.CmpOpEq, binaryutil.BigEndian.PutUint16(53)) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasDNSTCP = true
		}
		if hasMetaCmp(r, expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("cmpbr-001000\x00")) &&
			hasPayloadCmp(r, expr.PayloadBaseNetworkHeader, 16, 4, expr.CmpOpEq, gw) &&
			hasMetaCmp(r, expr.MetaKeyL4PROTO, expr.CmpOpEq, []byte{unix.IPPROTO_ICMP}) &&
			hasPayloadCmp(r, expr.PayloadBaseTransportHeader, 0, 1, expr.CmpOpEq, []byte{icmpTypeEchoRequest}) &&
			hasVerdict(r, expr.VerdictAccept) {
			hasICMP = true
		}
		if hasMetaPrefixCmp(r, expr.MetaKeyIIFNAME, BridgePrefix) && len(r.Exprs) == 4 && hasVerdict(r, expr.VerdictDrop) {
			hasDefaultDrop = true
		}
	}

	if !hasDHCP67 || !hasDHCP68 {
		t.Errorf("missing DHCP allow rules: 67=%v 68=%v", hasDHCP67, hasDHCP68)
	}
	if !hasDNSUDP || !hasDNSTCP {
		t.Errorf("missing DNS gateway allow rules: udp=%v tcp=%v", hasDNSUDP, hasDNSTCP)
	}
	if !hasICMP {
		t.Error("missing ICMP echo-request gateway allow rule")
	}
	if !hasDefaultDrop {
		t.Error("missing final cmpbr-* host input drop rule")
	}
}

func TestTeardownLegacyRules(t *testing.T) {
	var calls []string
	runner := func(name string, args ...string) error {
		calls = append(calls, name+" "+strings.Join(args, " "))
		// Simulate missing legacy chains and binaries.
		return errors.New("not found")
	}

	if err := TeardownLegacyRules(runner); err != nil {
		t.Fatalf("TeardownLegacyRules must not fail when legacy rules/binaries are absent: %v", err)
	}

	joined := strings.Join(calls, "\n")
	for _, want := range []string{
		"iptables",
		"ebtables",
		"arptables",
		"COMPUTE_EGRESS",
		"COMPUTE_HOST_IN",
		"COMPUTE_ISO_FWD",
		"COMPUTE_ISO_IN",
		"COMPUTE_ISO_OUT",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected teardown command containing %q, got:\n%s", want, joined)
		}
	}
}

func TestTeardownLegacyBridgeRules(t *testing.T) {
	var deleted []string
	var flushed []string
	runner := func(name string, args ...string) ([]byte, error) {
		cmd := name + " " + strings.Join(args, " ")
		if name == "iptables" && len(args) >= 3 && args[0] == "-w" && args[1] == "-S" {
			switch args[2] {
			case "INPUT":
				return []byte(strings.Join([]string{
					"-P INPUT ACCEPT",
					"-A INPUT -i mft3br0 -j COMPUTE_HOST_IN",
					"-A INPUT -j ts-input",
				}, "\n")), nil
			case "FORWARD":
				return []byte(strings.Join([]string{
					"-P FORWARD ACCEPT",
					"-A FORWARD -i mft3br0 ! -o mft3br0 -j COMPUTE_EGRESS",
					"-A FORWARD -d 169.254.0.0/16 -i mft3br0 -j DROP",
					"-A FORWARD -s 172.16.0.2/32 ! -o mft3br0 -j DROP",
					"-A FORWARD -d 172.16.0.2/32 ! -i mft3br0 -j DROP",
					"-A FORWARD -i mftap-abc123 -o mftap-+ -j DROP",
					"-A FORWARD -o mft3br0 -m state --state RELATED,ESTABLISHED -j ACCEPT",
					"-A FORWARD -j DOCKER-USER",
					"-A FORWARD -i docker0 ! -o docker0 -j ACCEPT",
					"-A FORWARD -j ts-forward",
				}, "\n")), nil
			}
		}
		if name == "iptables" && len(args) >= 5 && args[0] == "-w" && args[1] == "-t" && args[2] == "nat" && args[3] == "-S" && args[4] == "POSTROUTING" {
			return []byte(strings.Join([]string{
				"-P POSTROUTING ACCEPT",
				"-A POSTROUTING -s 172.17.0.0/16 ! -o docker0 -j MASQUERADE",
				"-A POSTROUTING -j ts-postrouting",
				"-A POSTROUTING -s 172.16.0.0/16 ! -o mft3br0 -j MASQUERADE",
			}, "\n")), nil
		}
		if strings.Contains(cmd, " -D ") {
			deleted = append(deleted, cmd)
		}
		if strings.Contains(cmd, " -X ") {
			flushed = append(flushed, cmd)
		}
		return nil, nil
	}

	if err := TeardownLegacyBridgeRules("mft3br0", runner); err != nil {
		t.Fatalf("TeardownLegacyBridgeRules failed: %v", err)
	}

	deletedJoined := strings.Join(deleted, "\n")
	for _, want := range []string{
		"iptables -w -D INPUT -i mft3br0 -j COMPUTE_HOST_IN",
		"iptables -w -D FORWARD -i mft3br0 ! -o mft3br0 -j COMPUTE_EGRESS",
		"iptables -w -D FORWARD -d 169.254.0.0/16 -i mft3br0 -j DROP",
		"iptables -w -D FORWARD -s 172.16.0.2/32 ! -o mft3br0 -j DROP",
		"iptables -w -D FORWARD -d 172.16.0.2/32 ! -i mft3br0 -j DROP",
		"iptables -w -D FORWARD -i mftap-abc123 -o mftap-+ -j DROP",
		"iptables -w -D FORWARD -o mft3br0 -m state --state RELATED,ESTABLISHED -j ACCEPT",
		"iptables -w -t nat -D POSTROUTING -s 172.16.0.0/16 ! -o mft3br0 -j MASQUERADE",
	} {
		if !strings.Contains(deletedJoined, want) {
			t.Errorf("expected delete command %q, got:\n%s", want, deletedJoined)
		}
	}

	for _, forbidden := range []string{"docker0", "DOCKER-USER", "ts-input", "ts-forward", "ts-postrouting"} {
		if strings.Contains(deletedJoined, forbidden) {
			t.Errorf("TeardownLegacyBridgeRules must not delete unrelated rule containing %q; got:\n%s", forbidden, deletedJoined)
		}
	}

	flushedJoined := strings.Join(flushed, "\n")
	for _, chain := range []string{"COMPUTE_EGRESS", "COMPUTE_HOST_IN"} {
		if !strings.Contains(flushedJoined, chain) {
			t.Errorf("expected legacy chain %q to be removed, got:\n%s", chain, flushedJoined)
		}
	}
}

func TestFirewall_ApplyAtomicIntegration(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("skipping nftables test requiring root/CAP_NET_ADMIN privileges")
	}

	fw, err := NewFirewall()
	if err != nil {
		t.Fatalf("NewFirewall failed: %v", err)
	}
	defer fw.Flush()

	err = fw.ApplyAtomic(FirewallConfig{
		Networks: []NetworkPolicy{
			{BridgeName: IsolatedBridgeName, GatewayIP: "10.64.0.1"},
			{BridgeName: "cmpbr-001000", GatewayIP: "10.64.1.1", AllowPeers: true},
		},
		Guests: []GuestRule{
			{IfName: "cmptap-deadbeef", IP: "10.64.1.2", MAC: "06:00:ac:10:00:02", BridgeName: "cmpbr-001000"},
		},
	})
	if err != nil {
		t.Fatalf("ApplyAtomic failed: %v", err)
	}
}

func TestBuildBridgeL2ForwardRules_CrossTenantIsolation(t *testing.T) {
	table := &nftables.Table{Family: nftables.TableFamilyBridge, Name: BridgeTableName}
	chain := &nftables.Chain{Name: "forward", Table: table}

	rules := BuildBridgeL2ForwardRules(table, chain, []GuestRule{
		{
			IfName:         "mftap-a1",
			IP:             "172.16.0.2",
			MAC:            "06:00:ac:10:00:02",
			RestrictPeers:  true,
			AllowedPeerIfs: []string{"mftap-a2"},
		},
		{
			IfName:        "mftap-sub1",
			IP:            "10.64.0.2",
			MAC:           "02:00:01:00:00:02",
			RestrictPeers: false,
		},
	})

	if len(rules) != 2 {
		t.Fatalf("expected 2 bridge forward rules (1 allow + 1 drop for mftap-a1), got %d", len(rules))
	}
	if !hasMetaCmp(rules[0], expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("mftap-a1\x00")) ||
		!hasMetaCmp(rules[0], expr.MetaKeyOIFNAME, expr.CmpOpEq, []byte("mftap-a2\x00")) ||
		!hasVerdict(rules[0], expr.VerdictAccept) {
		t.Fatalf("expected first rule to accept mftap-a1 -> mftap-a2")
	}
	if !hasMetaCmp(rules[1], expr.MetaKeyIIFNAME, expr.CmpOpEq, []byte("mftap-a1\x00")) ||
		!hasVerdict(rules[1], expr.VerdictDrop) {
		t.Fatalf("expected second rule to drop other bridge-forwarded frames from mftap-a1")
	}
}
